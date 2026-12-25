package connect

// An exit whose own internet is broken: it takes and acknowledges every
// packet, and nothing comes back from any destination. No link, carrier or
// acknowledgement timer sees it, only the silence verdicts. The tests measure
// what the user waits for, traffic through another exit, on Wi-Fi and on the
// cellular profiles, and what a tcp keepalive the exit answers by itself does
// to that wait. A real multi client over in-process providers (the rerace
// harness) in synctest time.

import (
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The links the tests run on: ordinary Wi-Fi and the cellular profiles.
func brokenExitTestLinks() []cellularLinkProfile {
	return append([]cellularLinkProfile{{
		name:              "wi-fi",
		rtt:               30 * time.Millisecond,
		rttJitter:         10 * time.Millisecond,
		downBitsPerSecond: 100 * 1000 * 1000,
		upBitsPerSecond:   20 * 1000 * 1000,
		mtu:               1400,
		queue:             200 * time.Millisecond,
	}}, cellularProfiles()...)
}

// A window of the exit "a", which breaks, and the healthy exit "b".
type brokenExitFixture struct {
	*reraceHarness
	profile cellularLinkProfile
	a       *multiClientChannel
	b       *multiClientChannel
	broken  atomic.Bool
}

func newBrokenExitFixture(t *testing.T, profile cellularLinkProfile, seed uint64) *brokenExitFixture {
	t.Helper()
	f := &brokenExitFixture{profile: profile}
	f.reraceHarness, _ = newCellularWindowHarness(t, profile, seed, []reraceExitSpec{
		{
			name:           "a",
			tier:           0,
			clientSettings: linkOutageTestAppGapTimeouts,
			answer: func(*IpPath) reraceAnswer {
				if f.broken.Load() {
					return reraceSilent
				}
				return reraceAccept
			},
			respond: func(path *IpPath, payload []byte) [][]byte {
				if !f.broken.Load() {
					return nil
				}
				// the provider's nat takes the bytes for its upstream socket
				return [][]byte{brokenExitTestAck(path, uint32(len(payload)))}
			},
		},
		{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
	}, cellularAppWindowSettings(2))
	f.a, f.b = f.channel("a"), f.channel("b")
	return f
}

// The provider's own acknowledgement of byteCount bytes from the segment on.
func brokenExitTestAck(segment *IpPath, byteCount uint32) []byte {
	return reraceTcpPacket(segment.Reverse(), tcpFlagAck, reraceServerIsn+1, segment.SequenceNumber+byteCount, nil)
}

func (self *brokenExitFixture) connectOn(channel *multiClientChannel, path *IpPath) {
	self.t.Helper()
	if _, _, ok := self.connect(path); !ok || self.boundTo(path) != channel {
		self.t.Fatalf("%s: the flow did not connect through %s", self.profile.name, exitStallName(self.reraceHarness, channel))
	}
}

// Sends the app's keepalive on the flow, which sent one byteCount of data,
// and has the exit answer it, as a provider's nat does.
func (self *brokenExitFixture) keepAlive(path *IpPath, byteCount uint32) {
	self.t.Helper()
	self.send(reraceTcpPacket(path, tcpFlagAck, path.SequenceNumber+byteCount, reraceServerIsn+1, nil))
	segment := *path
	segment.SequenceNumber = path.SequenceNumber + byteCount
	self.exit("a").sendTo(self.a.ClientId(), brokenExitTestAck(&segment, 1))
}

// Whether the app got an answer to the flow's datagrams after at.
func (self *brokenExitFixture) answeredAfter(path *IpPath, at time.Time) bool {
	delivered := self.delivered(path)
	return len(delivered) != 0 && delivered[len(delivered)-1].at.After(at)
}

// Runs a page load across the break: "a" carries two quic connections that
// keep asking, one tcp connection with a request in flight and an idle one,
// which the app keeps alive every keepAliveInterval if that is set. The page
// opens another connection every 5 s, which asks "a" first; the exit's
// acknowledgements of those are what the verdict needs, as quic is sent
// without. The rest of the page loads through "b" throughout, so the device's
// link is seen to work. Returns how long after the break the tcp connection
// had its reset, a reconnect its first answer, and both quic connections
// theirs; limit when they had not.
func brokenExitRecovery(t *testing.T, f *brokenExitFixture, keepAliveInterval time.Duration, limit time.Duration) time.Duration {
	t.Helper()
	exchange := cellularExchangeBound(f.profile)
	quics := []*IpPath{reraceUdpFlow(4, 1, 45001), reraceUdpFlow(4, 2, 45002)}
	for _, quic := range quics {
		f.send(ipOosUdpPacket(quic, []byte("quic")))
		f.sleep(exchange)
		if f.boundTo(quic) != f.a || len(f.delivered(quic)) == 0 {
			t.Fatalf("%s: a quic connection did not open through the exit", f.profile.name)
		}
	}
	tcp, idle := exitStallFlow(3, 45003, 443), exitStallFlow(4, 45004, 443)
	f.connectOn(f.a, tcp)
	f.connectOn(f.a, idle)
	const request = "request"
	cellularEcho(t, f.reraceHarness, f.profile, idle, 0, []byte(request))

	f.broken.Store(true)
	start := time.Now()
	f.send(reraceSegment(tcp, 0, []byte(request)))
	// a new connection does not wait for a verdict: its third SYN leaves the
	// exit, or its fourth when the second one restarted the wait
	page := exitStallFlow(5, 45005, 443)
	synCount, connected, ok := f.connect(page)
	if !ok || f.boundTo(page) != f.b || reraceSynSchedule[3]+exchange < connected {
		t.Fatalf("%s: a new connection took %d SYNs and %s (ok %t), want one through the healthy exit by the SYN at %s",
			f.profile.name, synCount, connected, ok, reraceSynSchedule[3])
	}

	const step = 250 * time.Millisecond
	const openInterval = 5 * time.Second
	var reconnect, opening *IpPath
	openedAt, openedCount, openingSynCount := start, 0, 0
	offset := uint32(0)
	askedAt, keptAt := time.Time{}, start
	for elapsed := time.Since(start); elapsed < limit; elapsed = time.Since(start) {
		if time.Second <= time.Since(askedAt) {
			askedAt = time.Now()
			f.send(reraceSegment(page, offset, []byte(request)))
			offset += uint32(len(request))
			for _, quic := range quics {
				f.send(ipOosUdpPacket(quic, []byte("quic")))
			}
		}
		if openInterval <= time.Since(openedAt) {
			openedAt = time.Now()
			openedCount, openingSynCount = openedCount+1, 0
			opening = exitStallFlow(5+openedCount, 45100+openedCount, 443)
		}
		if opening != nil && openingSynCount < 3 && reraceSynSchedule[openingSynCount] <= time.Since(openedAt) {
			if _, ok := f.synAck(opening); !ok {
				f.syn(opening)
				openingSynCount += 1
			}
		}
		if 0 < keepAliveInterval && keepAliveInterval <= time.Since(keptAt) && f.boundTo(idle) == f.a {
			keptAt = time.Now()
			f.keepAlive(idle, uint32(len(request)))
		}
		if reconnect == nil && exitStallResetDelivered(f.reraceHarness, tcp) {
			reconnect = exitStallFlow(3, 45006, 443)
			if synCount, _, ok := f.connect(reconnect); !ok || f.boundTo(reconnect) != f.b {
				t.Fatalf("%s: the reconnect took %d SYNs (ok %t), want one through the healthy exit", f.profile.name, synCount, ok)
			}
		}
		if reconnect != nil && f.answeredAfter(quics[0], start.Add(exchange)) && f.answeredAfter(quics[1], start.Add(exchange)) {
			return time.Since(start)
		}
		f.sleep(step)
	}
	return limit
}

// The longest a page may wait for another exit: the exit's last delivery, its
// acknowledgement of the request, leaves the stats window, the verdict is
// judged at the next poll, and the reconnect and the moved quic connections
// have their first answer an exchange later.
func brokenExitRecoveryBound(f *brokenExitFixture) time.Duration {
	settings := f.a.settings
	return settings.StatsWindowDuration + settings.StatsWindowBucketDuration + 2*settings.BlackholePollInterval +
		4*cellularExchangeBound(f.profile)
}

func brokenExitTest(t *testing.T, test func(t *testing.T, f *brokenExitFixture)) {
	t.Helper()
	for _, profile := range brokenExitTestLinks() {
		for _, seed := range cellularSeeds {
			t.Run(fmt.Sprintf("%s, seed %d", profile.name, seed), func(t *testing.T) {
				GetMessagePoolAggregateStats()
				synctest.Test(t, func(t *testing.T) {
					test(t, newBrokenExitFixture(t, profile, seed))
				})
			})
		}
	}
}

// What a user waits for when the exit under a loading page breaks: a new
// connection is on another exit within seconds, and the open ones are once the
// exit's last delivery has left the stats window.
func TestPageMovesOffAnExitWhoseInternetBreaks(t *testing.T) {
	brokenExitTest(t, func(t *testing.T, f *brokenExitFixture) {
		bound := brokenExitRecoveryBound(f)
		elapsed := brokenExitRecovery(t, f, 0, 2*time.Minute)
		t.Logf("%s: the page was on the healthy exit after %s, bound %s", f.profile.name, elapsed, bound)
		if bound < elapsed {
			t.Errorf("BROKEN_EXIT: %s: the open connections waited %s for another exit, want at most %s", f.profile.name, elapsed, bound)
		}
	})
}

// Root cause: a provider answers a tcp keepalive itself, and the answer
// counted as a delivery. One idle connection with a keepalive every 15 s
// ended the broken exit's silence each time, and neither silence verdict ever
// fired. The page now waits no longer than without the idle connection.
func TestKeepAliveAnswersDoNotHoldAPageOnAnExitWhoseInternetBreaks(t *testing.T) {
	brokenExitTest(t, func(t *testing.T, f *brokenExitFixture) {
		bound := brokenExitRecoveryBound(f)
		elapsed := brokenExitRecovery(t, f, 15*time.Second, 2*time.Minute)
		t.Logf("%s: the page was on the healthy exit after %s, bound %s", f.profile.name, elapsed, bound)
		if bound < elapsed {
			t.Errorf("KEEPALIVE_ANSWER: %s: the open connections waited %s for another exit, want at most %s", f.profile.name, elapsed, bound)
		}
	})
}

// The answers keep an exit that carries only idle connections: it is asked
// nothing, so it is neither convicted nor warned.
func TestIdleConnectionsWithKeepAlivesKeepTheirExit(t *testing.T) {
	brokenExitTest(t, func(t *testing.T, f *brokenExitFixture) {
		flows := []*IpPath{exitStallFlow(1, 45101, 443), exitStallFlow(2, 45102, 443), exitStallFlow(3, 45103, 443)}
		for _, flow := range flows {
			f.connectOn(f.a, flow)
			cellularEcho(t, f.reraceHarness, f.profile, flow, 0, []byte("request"))
		}
		for start := time.Now(); time.Since(start) < 5*time.Minute; f.sleep(15 * time.Second) {
			for _, flow := range flows {
				f.keepAlive(flow, uint32(len("request")))
			}
			if f.a.IsDone() || f.a.isQuarantined() || f.a.isWarning() {
				t.Fatalf("%s: the exit left selection %s into the idle time (done %t, quarantined %t)",
					f.profile.name, time.Since(start), f.a.IsDone(), f.a.isQuarantined())
			}
		}
		for _, flow := range flows {
			if f.boundTo(flow) != f.a || exitStallResetDelivered(f.reraceHarness, flow) {
				t.Errorf("%s: an idle connection lost its exit", f.profile.name)
			}
		}
	})
}

// What each empty acknowledgement tells the channel. The answer to a
// keepalive is no delivery, once for each keepalive; every other one is, the
// acknowledgement of new data while a keepalive is unanswered among them.
func TestOnlyTheAnswerToAKeepAliveIsNoDelivery(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		harness := newReraceHarness(t, []reraceExitSpec{{name: "a"}}, nil)
		a := harness.channel("a")
		path := reraceFlow(4, 1, 45201)
		if _, _, ok := harness.connect(path); !ok {
			t.Fatal("the flow never connected")
		}
		harness.send(reraceSegment(path, 0, []byte("request")))
		next := path.SequenceNumber + 1 + uint32(len("request"))
		keepAlive := reraceTcpPacket(path, tcpFlagAck, next-1, reraceServerIsn+1, nil)
		acknowledgement := func(ackNumber uint32) []byte {
			return reraceTcpPacket(path.Reverse(), tcpFlagAck, reraceServerIsn+1, ackNumber, nil)
		}
		snapshot := func() (deliveries int, byteCount ByteCount) {
			a.stateLock.Lock()
			defer a.stateLock.Unlock()
			return a.packetStats.receiveAckCount, a.packetStats.receiveAckByteCount
		}
		for _, step := range []struct {
			name      string
			send      []byte
			receive   []byte
			delivered bool
		}{
			{name: "an acknowledgement with no keepalive sent", receive: acknowledgement(next), delivered: true},
			{name: "the app's own acknowledgement asks for none", send: reraceTcpPacket(path, tcpFlagAck, next, reraceServerIsn+1, nil), receive: acknowledgement(next), delivered: true},
			{name: "the answer to a keepalive", send: keepAlive, receive: acknowledgement(next), delivered: false},
			{name: "a second acknowledgement of one keepalive", receive: acknowledgement(next), delivered: true},
			{name: "new data acknowledged before the keepalive", send: keepAlive, receive: acknowledgement(next + 100), delivered: true},
			{name: "the late answer to it", receive: acknowledgement(next), delivered: false},
		} {
			if step.send != nil {
				harness.send(step.send)
			}
			deliveries, byteCount := snapshot()
			harness.inject("a", step.receive)
			nextDeliveries, nextByteCount := snapshot()
			if got := nextDeliveries-deliveries == 1; got != step.delivered || nextByteCount-byteCount != ByteCount(len(step.receive)) {
				t.Errorf("KEEPALIVE_STEP: %s: a delivery %t of %d bytes, want %t of %d", step.name, got, nextByteCount-byteCount, step.delivered, len(step.receive))
			}
		}
	})
}

// A channel remembers a bounded number of keepalives, whatever number of
// connections sends them and however few are answered.
func TestKeepAlivesRememberedAreBounded(t *testing.T) {
	channel := &multiClientChannel{}
	for i := range 10 * keepAliveSendMaxCount {
		path := reraceFlow(4, 1, 45301+i)
		channel.noteKeepAliveSend(path)
		channel.noteKeepAliveSend(path)
		if count := channel.keepAlives.count.Load(); count != int32(min(i+1, keepAliveSendMaxCount)) {
			t.Fatalf("%d keepalives remembered after %d connections", count, i+1)
		}
	}
}

// What a channel remembers its keepalives in is counted in the flows' ledger
// from the first one until the channel ends, whatever the ledger holds, and does
// not give way as the stats do. A channel that has ended remembers none.
func TestKeepAlivesRememberedAreCountedUntilTheExitEnds(t *testing.T) {
	budget := NewTransferMemoryBudget(1)
	settings := DefaultMultiClientSettings()
	settings.FlowMemoryBudget = budget
	channel := &multiClientChannel{settings: settings}
	requireCounted := func(when string, want ByteCount) {
		t.Helper()
		if counted := budget.CountedByteCount(); counted != want {
			t.Fatalf("KEEPALIVES_NOT_COUNTED: %s the flows' ledger counts %d bytes, want %d", when, counted, want)
		}
	}
	requireCounted("before a keepalive", 0)
	for i := range 2 * keepAliveSendMaxCount {
		channel.noteKeepAliveSend(reraceFlow(4, 1, 45301+i))
		requireCounted("with keepalives remembered", keepAliveSendsByteCount)
	}
	channel.releaseRetained(keepAliveSendsByteCount)
	requireCounted("after the stats gave way", keepAliveSendsByteCount)
	channel.endWindowStatsMemory()
	requireCounted("after the channel ended", 0)

	ended := &multiClientChannel{settings: settings}
	ended.endWindowStatsMemory()
	ended.noteKeepAliveSend(reraceFlow(4, 1, 45301))
	requireCounted("after an ended channel's keepalive", 0)
	if ended.keepAlives.sends != nil {
		t.Fatal("an ended channel remembers a keepalive that nothing counts")
	}
}

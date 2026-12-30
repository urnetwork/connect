package connect

// ip_remote_multi_client_queued_ack_test.go -- an app window's exit whose
// acknowledgements queue behind its own download on a very slow downlink
// (transfer_peer_progress.go).
//
// On a very poor link (0.5 Mbit/s, an 800 ms round trip, 8% bursty loss) a
// provider's download put about a minute of data in the queues toward the
// phone, and the provider's acknowledgements of the window's sends waited
// behind it. The window's send sequence closed on its lifetime with "Send
// sequence closed.", the multi client removed the exit (reason=send) and reset
// every flow on it, 50-70 s into every very-poor run, while the provider had
// received every one of those sends and the phone kept receiving and
// acknowledging the download (cellular-1210 §4.4). The tests run a real multi
// client over in-process providers (the rerace harness) through a device link
// whose downlink serializes the providers' frames at 8 KiB/s, the very-poor
// runs' measured goodput, in synctest time. Every id and address is synthetic.

import (
	"bytes"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The very-poor profile's round trip (cellular-1210 repro §3).
const queuedAckTestRtt = 800 * time.Millisecond

// The very-poor runs' measured goodput toward the phone, about 0.06 Mbit/s.
const queuedAckTestDownlinkByteRate = 8 * 1024

// The request that makes exit "a" answer with a download, and the download:
// 320 packets of 1000 bytes, about 40 s on the downlink.
var queuedAckTestRequest = []byte("download")

const (
	queuedAckTestResponsePacketCount     = 320
	queuedAckTestResponsePacketByteCount = 1000
)

// Exit "a" answers the request with the download and echoes anything else.
func queuedAckTestRespond(path *IpPath, payload []byte) [][]byte {
	if !bytes.Equal(payload, queuedAckTestRequest) {
		return nil
	}
	responses := make([][]byte, 0, queuedAckTestResponsePacketCount)
	offset := reraceServerIsn + 1
	for range queuedAckTestResponsePacketCount {
		responses = append(responses, reraceTcpPacket(
			path.Reverse(),
			tcpFlagAck|tcpFlagPsh,
			offset,
			path.SequenceNumber+uint32(len(payload)),
			make([]byte, queuedAckTestResponsePacketByteCount),
		))
		offset += queuedAckTestResponsePacketByteCount
	}
	return responses
}

// How many of the download's packets reached the app.
func queuedAckTestDownloadCount(harness *reraceHarness, path *IpPath) int {
	count := 0
	for _, packet := range harness.delivered(path) {
		parsed, payload, err := ParseIpPathWithPayload(packet.packet)
		if err == nil && !parsed.Rst && len(payload) == queuedAckTestResponsePacketByteCount {
			count += 1
		}
	}
	return count
}

// Three exits with the app's window timers behind the slow downlink: the
// flows land on "a", which answers the request with the download; "b" and "c"
// are idle siblings.
func queuedAckTestHarness(t *testing.T) (*reraceHarness, *reraceDeviceLink) {
	t.Helper()
	link := newReraceDeviceLink(queuedAckTestRtt)
	link.downlinkByteRate = queuedAckTestDownlinkByteRate
	harness := newReraceHarnessWithLink(t, []reraceExitSpec{
		{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts, respond: queuedAckTestRespond},
		{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		{name: "c", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
	}, linkOutageTestAppWindowSettings(), nil, link)
	return harness, link
}

// The root cause: the app requests a download through "a" and keeps sending,
// as a browser's tcp stack acknowledges and asks for more. The download fills
// the downlink for about 40 s, then the provider's resends of the download,
// sent before the app's acknowledgements reached it, fill it for about 30 s
// more, and every acknowledgement "a" sends for the app's later sends waits
// behind both while the app receives the download in order and acknowledges
// it throughout. Main ended "a"'s send sequence on its lifetime, "Send
// sequence closed.", removed the exit and reset the flow. The window renews
// the lifetime from what arrives from the exit: the exit stays, the flow gets
// no reset, and the whole download arrives.
func TestAppWindowExitSurvivesAcksQueuedBehindItsDownload(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		harness, _ := queuedAckTestHarness(t)
		before := linkOutageTestChannels(harness)
		tcp := exitStallFlow(1, 47001, 443)
		if _, _, ok := harness.connect(tcp); !ok {
			t.Fatal("the tcp flow never connected")
		}
		a := harness.channel("a")
		if harness.boundTo(tcp) != a {
			t.Fatalf("the flow is on %s, want the best-ranked exit", exitStallName(harness, harness.boundTo(tcp)))
		}
		start := time.Now()
		harness.send(reraceSegment(tcp, 0, queuedAckTestRequest))
		offset := uint32(len(queuedAckTestRequest))
		// the app keeps sending while the download arrives, and a while after
		for time.Since(start) < 75*time.Second {
			harness.sleep(time.Second)
			harness.send(reraceSegment(tcp, offset, []byte("more")))
			offset += uint32(len("more"))
		}
		harness.sleep(15 * time.Second)

		after := linkOutageTestChannels(harness)
		for _, name := range []string{"a", "b", "c"} {
			if after[name] != before[name] || before[name].IsDone() {
				_, err := before[name].WindowStats()
				t.Errorf("exit %s's channel ended while its acknowledgements queued behind the download: %v", name, err)
			}
		}
		if exitStallResetDelivered(harness, tcp) {
			t.Error("the app got a reset for the flow while it received the download")
		}
		if got := harness.boundTo(tcp); got != a {
			t.Errorf("the flow is on %s after the download, want its exit", exitStallName(harness, got))
		}
		if count := queuedAckTestDownloadCount(harness, tcp); count != queuedAckTestResponsePacketCount {
			t.Errorf("%d of the download's %d packets reached the app", count, queuedAckTestResponsePacketCount)
		}
	})
}

// The fast drop is kept: once the download and the provider's resends have
// drained from the downlink, the provider of "a" is gone (it takes the app's
// sends and answers nothing) while a sibling returns the app's keepalives, so
// the link delivers. "a" leaves within the short lifetime of the app's first
// send after the provider went, and its flow gets the reset that lets the app
// reconnect elsewhere.
func TestAppWindowExitWhoseProviderIsGoneAfterADownloadLeavesAtTheShortLifetime(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(queuedAckTestRtt)
		link.downlinkByteRate = queuedAckTestDownlinkByteRate
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		}, exitStallWindowSettings(2, func(settings *MultiClientSettings) {
			settings.AckTimeout = linkOutageTestAckTimeout
			settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
		}), nil, link)
		b := harness.channel("b")
		// the tunnel keeps receiving through the sibling
		keepalive := exitStallKeepalivePath()
		harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
		harness.sleep(2 * queuedAckTestRtt)
		if harness.boundTo(keepalive) != b || len(harness.delivered(keepalive)) == 0 {
			t.Fatal("the keepalive flow is not answered through the sibling")
		}

		hold := newReraceProviderHold()
		exitA := harness.addExit(reraceExitSpec{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts, respond: queuedAckTestRespond, providerHold: hold})
		t.Cleanup(func() { hold.set(false) })
		harness.waitForExits(2)
		a := harness.channel("a")
		tcp := exitStallFlow(1, 47101, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the best-ranked exit")
		}

		start := time.Now()
		harness.send(reraceSegment(tcp, 0, queuedAckTestRequest))
		for queuedAckTestDownloadCount(harness, tcp) < queuedAckTestResponsePacketCount || 0 < exitA.downlinkQueued.Load() {
			if 3*time.Minute < time.Since(start) {
				t.Fatalf("%d of the download's packets arrived and %d frames from the exit were still on the downlink after %s", queuedAckTestDownloadCount(harness, tcp), exitA.downlinkQueued.Load(), time.Since(start))
			}
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(time.Second)
		}
		if exitStallChannel(harness, "a") != a {
			_, err := a.WindowStats()
			t.Fatalf("the exit left during its download: %v", err)
		}

		// the provider is gone: it takes the app's sends and answers nothing
		hold.set(true)
		holdStart := time.Now()
		offset := uint32(len(queuedAckTestRequest))
		for time.Since(holdStart) < linkOutageTestWarmAckTimeout-time.Second {
			harness.send(reraceSegment(tcp, offset, []byte("more")))
			offset += uint32(len("more"))
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(500 * time.Millisecond)
		}
		if exitStallChannel(harness, "a") != a {
			_, err := a.WindowStats()
			t.Fatalf("the exit left %s after its provider went, before the short lifetime: %v", time.Since(holdStart), err)
		}
		for time.Since(holdStart) < linkOutageTestWarmAckTimeout+exitStallTestSettle {
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(100 * time.Millisecond)
		}
		if exitStallChannel(harness, "a") != nil {
			t.Fatalf("the exit was still in its window %s after its provider went, while the link delivered", time.Since(holdStart))
		}
		if exitStallChannel(harness, "b") != b {
			t.Error("the healthy sibling left its window")
		}
		if !exitStallResetDelivered(harness, tcp) {
			t.Error("the app got no reset for the tcp flow of the gone exit")
		}
	})
}

// Bursty loss takes every copy of one send for 20 s while the app's later
// sends reach "a", which acknowledges each selectively and holds it behind the
// hole, and a sibling returns the app's keepalives, so the link delivers. Main
// ended "a"'s send sequence 12 s after the lost send, the short lifetime of a
// delivering link, removed the exit and reset the flow. The window renews the
// lifetime from the selective acknowledgements: the exit stays, the flow gets
// no reset, and once a copy of the lost send gets through, "a" delivers it and
// everything after it in order.
func TestAppWindowExitSurvivesOneSendLostRepeatedlyWhileLaterSendsAreAcknowledged(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		lost := []byte("lost-send")
		var lossUntilNanos atomic.Int64
		link := newReraceDeviceLink(queuedAckTestRtt)
		link.uplinkLoss = func(frame []byte) bool {
			return time.Now().UnixNano() < lossUntilNanos.Load() && bytes.Contains(frame, lost)
		}
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		}, exitStallWindowSettings(2, func(settings *MultiClientSettings) {
			settings.AckTimeout = linkOutageTestAckTimeout
			settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
		}), nil, link)
		b := harness.channel("b")
		// the tunnel keeps receiving through the sibling
		keepalive := exitStallKeepalivePath()
		harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
		harness.sleep(2 * queuedAckTestRtt)
		if harness.boundTo(keepalive) != b || len(harness.delivered(keepalive)) == 0 {
			t.Fatal("the keepalive flow is not answered through the sibling")
		}
		exitA := harness.addExit(reraceExitSpec{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts})
		harness.waitForExits(2)
		a := harness.channel("a")
		tcp := exitStallFlow(1, 47201, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the best-ranked exit")
		}

		lossStart := time.Now()
		lossUntilNanos.Store(lossStart.Add(20 * time.Second).UnixNano())
		harness.send(reraceSegment(tcp, 0, lost))
		offset := uint32(len(lost))
		later := []byte("later-send")
		for time.Since(lossStart) < 40*time.Second {
			harness.send(reraceSegment(tcp, offset, later))
			offset += uint32(len(later))
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(time.Second)
		}

		if exitStallChannel(harness, "a") != a {
			_, err := a.WindowStats()
			t.Fatalf("the exit left while one send was lost and the later ones were acknowledged: %v", err)
		}
		if exitStallChannel(harness, "b") != b {
			t.Error("the healthy sibling left its window")
		}
		if exitStallResetDelivered(harness, tcp) {
			t.Error("the app got a reset for the flow while its exit acknowledged its sends")
		}
		sends := [][]byte{}
		for _, packet := range exitA.received(tcp) {
			if 0 < len(packet.payload) {
				sends = append(sends, packet.payload)
			}
		}
		if len(sends) == 0 || !bytes.Equal(sends[0], lost) {
			t.Fatalf("the exit did not deliver the lost send first once a copy got through (%d sends)", len(sends))
		}
		if got := len(sends); got < 30 {
			t.Errorf("the exit delivered %d of the app's sends, want the lost one and every later one", got)
		}
	})
}

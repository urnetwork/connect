// A flow pinned to one exit is a measurement, judged like a provider probe
// (ip_remote_multi_client_exit_pin.go). The composed tests run a real multi
// client over in-process providers (newReraceHarness) in a synctest bubble.
package connect

import (
	"net"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The sdk speed check's flow to the exit at index: from the probe source
// 198.18.0.1 to 198.18.1.(index+1):8080, inside the synthetic speed range.
func measurementTestPath(sourcePort int, index int) *IpPath {
	return &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IPv4(198, 18, 0, 1).To4(),
		SourcePort:      sourcePort,
		DestinationIp:   net.IPv4(198, 18, 1, byte(1+index)).To4(),
		DestinationPort: 8080,
		SequenceNumber:  uint32(500000 + sourcePort),
		Syn:             true,
	}
}

func measurementTestSpeedRange(path *IpPath) bool {
	addr, ok := netip.AddrFromSlice(path.DestinationIp)
	return ok && netip.MustParsePrefix("198.18.0.0/15").Contains(addr.Unmap())
}

// Pins the path's destination to the named exit, as the speed check does.
func measurementTestPin(h *reraceHarness, path *IpPath, name string) func() {
	addr, _ := netip.AddrFromSlice(path.DestinationIp)
	return h.multiClient.PinDestinationExit(addr, h.exit(name).destination.Tail())
}

// The app's SYNs on the Linux schedule until the speed download's 8 s
// timeout, then nothing: the download measured nothing and was given up.
func measurementTestAbandonedConnect(h *reraceHarness, path *IpPath) {
	start := time.Now()
	for _, offset := range reraceSynSchedule {
		if 8*time.Second <= offset {
			break
		}
		h.sleep(start.Add(offset).Sub(time.Now()))
		if _, answered := h.synAck(path); answered || 0 < len(h.delivered(path)) {
			// the app's connect ended: answered or refused
			return
		}
		h.syn(path)
	}
	h.sleep(start.Add(8 * time.Second).Sub(time.Now()))
}

// The channel's lifetime send and receive evidence.
type measurementTestEvidence struct {
	sendSynCount        int
	sendNackCount       int
	sendAckByteCount    ByteCount
	receiveAckByteCount ByteCount
	receiveSynCount     int
	unansweredSyn       bool
}

func measurementTestEvidenceOf(client *multiClientChannel) measurementTestEvidence {
	client.stateLock.Lock()
	defer client.stateLock.Unlock()
	stats := client.packetStats
	return measurementTestEvidence{
		sendSynCount:        stats.sendSynCount,
		sendNackCount:       stats.sendNackCount,
		sendAckByteCount:    stats.sendAckByteCount,
		receiveAckByteCount: stats.receiveAckByteCount,
		receiveSynCount:     stats.receiveSynCount,
		unansweredSyn:       !stats.firstUnansweredSendSynTime.IsZero() || client.connectSynPending != nil,
	}
}

// The verdict removals the harness logged.
func measurementTestRemovals(h *reraceHarness) []string {
	return h.log.linesWith("event=removal")
}

// An idle working exit whose provider refuses the synthetic speed range (a
// provider too old to serve it), or does not answer it, is not removed by the
// speed check's flow to it. Before, the refused flow's SYNs were booked as
// connect evidence and the exit was convicted "no-receive-syn" from one SYN
// 30 s later (device stall 2026-12-08: four removals during the speed
// check's re-test); the silent flow had it quarantined and removed at 1m30s.
// The app that asked hears the refusal at once.
func TestMeasurementRefusedOrUnansweredKeepsTheIdleExit(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	for _, c := range []struct {
		name   string
		answer reraceAnswer
	}{
		{"refused", reraceSignal},
		{"unanswered", reraceSilent},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newReraceHarness(t, []reraceExitSpec{
					{name: "a", tier: 1},
					{name: "b", tier: 0, answer: func(path *IpPath) reraceAnswer {
						if measurementTestSpeedRange(path) {
							return c.answer
						}
						return reraceAccept
					}},
					{name: "c", tier: 1},
				}, nil)
				b := h.exit("b")
				channel := h.channel("b")
				speed := measurementTestPath(41001, 1)
				unpin := measurementTestPin(h, speed, "b")
				measurementTestAbandonedConnect(h, speed)
				unpin()
				if len(b.syns(speed)) == 0 {
					t.Fatal("the measurement never reached its exit")
				}
				if c.answer == reraceSignal {
					// one SYN: the app heard the refusal and stopped
					if len(b.syns(speed)) != 1 || len(h.delivered(speed)) == 0 {
						t.Fatalf("refused measurement: %d SYNs reached the exit and the app heard %d packets, want one SYN and the refusal",
							len(b.syns(speed)), len(h.delivered(speed)))
					}
				}
				if evidence := measurementTestEvidenceOf(channel); evidence.sendSynCount != 0 || evidence.sendNackCount != 0 || evidence.unansweredSyn {
					t.Fatalf("the measurement left evidence against the exit: %+v", evidence)
				}

				h.sleep(2 * time.Minute)
				if removals := measurementTestRemovals(h); len(removals) != 0 {
					t.Fatalf("the measurement removed an exit: %s", strings.Join(removals, "; "))
				}
				if channel.IsDone() || h.channel("b") != channel || b.evaluations.Load() != 1 {
					t.Fatalf("the working exit was replaced: done=%t evaluations=%d", channel.IsDone(), b.evaluations.Load())
				}
			})
		})
	}
}

// What the exit answers the measurement counts as delivery, and the
// measurement books no connect or outstanding-send evidence: its SYN-ACK and
// the echo of its request are received, and the peer's acknowledgements of
// its sends are delivered sends.
func TestMeasurementAnswerCountsAsDelivery(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 1},
			{name: "b", tier: 0},
		}, nil)
		channel := h.channel("b")
		before := measurementTestEvidenceOf(channel)
		speed := measurementTestPath(41002, 1)
		unpin := measurementTestPin(h, speed, "b")
		defer unpin()
		if _, _, ok := h.connect(speed); !ok {
			t.Fatal("the measurement did not connect")
		}
		request := []byte("GET /download/4194304 HTTP/1.1\r\nHost: speed\r\nConnection: close\r\n\r\n")
		h.send(reraceSegment(speed, 0, request))
		h.sleep(time.Second)
		if len(h.delivered(speed)) < 2 {
			t.Fatalf("the app received %d packets of the measurement, want its SYN-ACK and the echo", len(h.delivered(speed)))
		}

		after := measurementTestEvidenceOf(channel)
		if after.receiveSynCount <= before.receiveSynCount || after.receiveAckByteCount <= before.receiveAckByteCount {
			t.Fatalf("the exit's answers did not count as delivery: before %+v after %+v", before, after)
		}
		if after.sendAckByteCount <= before.sendAckByteCount {
			t.Fatalf("the peer's acknowledgements of the measurement did not count as delivered sends: before %+v after %+v", before, after)
		}
		if after.sendSynCount != before.sendSynCount || after.sendNackCount != 0 || after.unansweredSyn {
			t.Fatalf("the measurement was booked as connect or outstanding-send evidence: before %+v after %+v", before, after)
		}
		if removals := measurementTestRemovals(h); len(removals) != 0 {
			t.Fatalf("an exit was removed: %s", strings.Join(removals, "; "))
		}
	})
}

// The user's traffic still convicts a dead exit while the speed check
// measures it: the exit answers nothing of the user's, refuses the synthetic
// range, and is removed for the user's unanswered connects to two
// destinations as before.
func TestMeasurementLeavesRealTrafficEvidence(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 1},
			{name: "b", tier: 0},
		}, nil)
		b := h.exit("b")
		channel := h.channel("b")
		// b dies: it answers nothing of the user's from now on, and refuses
		// the speed check's flow
		b.answer = func(path *IpPath) reraceAnswer {
			if measurementTestSpeedRange(path) {
				return reraceSignal
			}
			return reraceSilent
		}
		speed := measurementTestPath(41003, 1)
		unpin := measurementTestPin(h, speed, "b")
		// the user's connects to two destinations: one destination's silence
		// convicts no exit (TestNoReceiveSynSparesAWorkingExitForOneDestination)
		real := reraceFlow(4, 0, 42003)
		other := reraceFlow(4, 1, 42004)
		h.syn(real)
		h.syn(other)
		if len(b.syns(real)) != 1 || len(b.syns(other)) != 1 {
			t.Fatalf("the user's connects did not race the dead best-tier exit: %d and %d SYNs reached it", len(b.syns(real)), len(b.syns(other)))
		}
		measurementTestAbandonedConnect(h, speed)
		unpin()

		h.sleep(2 * time.Minute)
		if !channel.IsDone() {
			t.Fatalf("the dead exit survived its unanswered user connect: %+v", measurementTestEvidenceOf(channel))
		}
		removals := measurementTestRemovals(h)
		if len(removals) == 0 || !strings.Contains(strings.Join(removals, " "), "Blackhole") {
			t.Fatalf("the dead exit was not convicted: %v", removals)
		}
	})
}

// A pinned flow's connect retried as a new generation (an affinity renewal)
// still leaves through its pinned exit alone, and stays a measurement. Before,
// the renewal's flow forgot the pin: its SYNs raced the best tier, so the
// speed check measured another exit, and were booked as connect evidence.
func TestPinnedFlowRenewalKeepsItsExit(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0},
			{name: "b", tier: 1, answer: func(path *IpPath) reraceAnswer {
				if measurementTestSpeedRange(path) {
					return reraceSilent
				}
				return reraceAccept
			}},
		}, nil)
		a, b := h.exit("a"), h.exit("b")
		speed := measurementTestPath(41004, 0)
		unpin := measurementTestPin(h, speed, "b")
		defer unpin()
		measurementTestAbandonedConnect(h, speed)
		if len(a.syns(speed)) != 0 || len(b.syns(speed)) < 2 {
			t.Fatalf("the pinned connect's SYNs: %d left through the best tier, %d through the pinned exit; want none and every one",
				len(a.syns(speed)), len(b.syns(speed)))
		}
		if update := h.update(speed); update == nil || !update.exitPinned {
			t.Fatal("the flow's current generation is not pinned to its exit")
		}
		if evidence := measurementTestEvidenceOf(h.channel("b")); evidence.sendSynCount != 0 || evidence.unansweredSyn {
			t.Fatalf("the renewed measurement was booked as connect evidence: %+v", evidence)
		}
	})
}

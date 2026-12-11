package connect

// ip_remote_multi_client_carrier_silence_test.go -- a window client's carrier
// that a silent NAT rebind black-holes is re-dialed before any exit is judged
// on it (ip_remote_multi_client_carrier_silence.go).
//
// A carrier NAT rebind the device never reports leaves every platform
// connection registered and dead. Every build lost its download 16-26 s after
// such a rebind, before the transport's 30 s read deadline re-dialed, while
// new connections worked again after about 22 s (cellular-1210 §4.2). The
// tests run a real multi client over in-process providers (the rerace harness)
// through a device link at a 1.5 s round trip that delivers the platform's
// heartbeats, in synctest time. Every id and address is synthetic.

import (
	"testing"
	"testing/synctest"
	"time"
)

// The download's pace on the poor link, about 0.25 Mbit/s.
const carrierSilenceTestDownlinkByteRate = 32 * 1024

// The root cause: four seconds into a download through "a", a rebind the
// device never reports black-holes every carrier, heartbeats included, while
// the app keeps acknowledging what arrived. Main kept judging "a" on the dead
// carrier: its send sequence closed, the multi client removed the exit and
// reset the flow. The window holds its exit timers and verdicts once the
// carrier is silent and re-dials it: the download resumes on the new carrier
// and completes on the same exit with no reset.
func TestAppWindowDownloadSurvivesASilentNatRebindByRedialingItsCarrier(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		link.downlinkByteRate = carrierSilenceTestDownlinkByteRate
		link.heartbeatInterval = carrierHeartbeatTestInterval
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts, respond: queuedAckTestRespond},
			{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
			{name: "c", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		}, linkOutageTestAppWindowSettings(), nil, link)
		a := harness.channel("a")
		tcp := exitStallFlow(1, 46201, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the best-ranked exit")
		}

		start := time.Now()
		harness.send(reraceSegment(tcp, 0, queuedAckTestRequest))
		offset := uint32(len(queuedAckTestRequest))
		rebound := false
		for queuedAckTestDownloadCount(harness, tcp) < queuedAckTestResponsePacketCount {
			if 90*time.Second < time.Since(start) {
				break
			}
			if !rebound && 4*time.Second <= time.Since(start) {
				if count := queuedAckTestDownloadCount(harness, tcp); count == 0 || queuedAckTestResponsePacketCount <= count {
					t.Fatalf("%d of the download's packets had arrived at the rebind, want it under way", count)
				}
				link.rebind()
				rebound = true
			}
			harness.sleep(time.Second)
			harness.send(reraceSegment(tcp, offset, []byte("more")))
			offset += uint32(len("more"))
		}

		t.Logf("%d of the download's packets arrived in %s", queuedAckTestDownloadCount(harness, tcp), time.Since(start))
		if exitStallChannel(harness, "a") != a || a.IsDone() {
			_, err := a.WindowStats()
			t.Fatalf("the exit left after a silent rebind of the device's carrier: %v", err)
		}
		if exitStallResetDelivered(harness, tcp) {
			t.Error("the app got a reset for the flow after a silent rebind")
		}
		if got := harness.boundTo(tcp); got != a {
			t.Errorf("the flow is on %s after the rebind, want its exit", exitStallName(harness, got))
		}
		if count := queuedAckTestDownloadCount(harness, tcp); count != queuedAckTestResponsePacketCount {
			t.Errorf("%d of the download's %d packets reached the app in %s", count, queuedAckTestResponsePacketCount, time.Since(start))
		}
	})
}

// The hold does not keep a gone exit: a rebind black-holes the carrier while
// the provider of the only exit is gone too. The window re-dials the silent
// carrier, the new carrier reads the heartbeats, and the exit, which answers
// nothing on it, leaves within the short lifetime of the new carrier's first
// heartbeat, never before the re-dial.
func TestOneExitWindowDeadProviderBehindASilentRebindLeavesAtTheShortLifetimeAfterTheRedial(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		harness := carrierHeartbeatTestHarness(t, hold)
		link := harness.generator.link
		t.Cleanup(func() { hold.set(false) })
		a := harness.channel("a")
		tcp := exitStallFlow(1, 46301, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the exit")
		}
		harness.sleep(3 * carrierHeartbeatTestInterval)

		hold.set(true)
		link.rebind()
		rebindStart := time.Now()
		offset := uint32(0)
		for exitStallChannel(harness, "a") == a && !a.IsDone() && time.Since(rebindStart) < time.Minute {
			harness.send(reraceSegment(tcp, offset, []byte("segment")))
			offset += uint32(len("segment"))
			harness.sleep(500 * time.Millisecond)
		}
		elapsed := time.Since(rebindStart)
		t.Logf("the exit left %s after the rebind", elapsed)
		// silent from the run break, re-dialed at the silence timeout, then
		// the short lifetime from the new carrier's first heartbeat
		settings := DefaultMultiClientSettings()
		bound := settings.CarrierSilenceTimeout + carrierHeartbeatTestInterval + linkOutageTestWarmAckTimeout + 2*linkOutageTestRtt
		if exitStallChannel(harness, "a") == a && !a.IsDone() {
			t.Fatalf("the exit was still in its window %s after its provider went behind a rebind", elapsed)
		}
		if bound < elapsed {
			t.Errorf("the exit left %s after its provider went behind a rebind, want within %s", elapsed, bound)
		}
		if elapsed < settings.CarrierSilenceTimeout {
			t.Errorf("the exit left %s after the rebind, before the window re-dialed its carrier", elapsed)
		}
		if !exitStallResetDelivered(harness, tcp) {
			t.Error("the app got no reset for the tcp flow of the gone exit")
		}
	})
}

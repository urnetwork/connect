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
	"sync/atomic"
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

// Counts the re-dials a channel asks for.
type carrierSilenceTestRedial struct {
	redials atomic.Int64
}

func (self *carrierSilenceTestRedial) RedialClientCarrier(client *Client) bool {
	self.redials.Add(1)
	return true
}

// A bare window channel at the defaults, over a carrier that is up and has just
// read, as its health loop sees it.
func carrierSilenceTestChannel(t *testing.T) (*multiClientChannel, *carrierSilenceTestRedial) {
	t.Helper()
	settings := DefaultMultiClientSettings()
	client := &Client{
		settings:     DefaultClientSettings(),
		routeManager: NewRouteManager(t.Context(), "carrier-silence-test"),
	}
	client.routeManager.carrierReceiveRunBreak = settings.CarrierReceiveRunBreak
	client.routeManager.UpdateTransport(NewSendGatewayTransport(), []Route{make(chan []byte)})
	client.routeManager.noteCarrierReceive()
	redial := &carrierSilenceTestRedial{}
	channel := &multiClientChannel{
		settings:      settings,
		client:        client,
		carrierRedial: redial,
		log:           NewNoopLogger(),
	}
	return channel, redial
}

// Runs the health loop's passes over d and returns how far into it the first
// re-dial was asked for, or zero.
func carrierSilenceTestPasses(channel *multiClientChannel, redial *carrierSilenceTestRedial, freshSince time.Time, watch *carrierSilenceWatch, d time.Duration) time.Duration {
	start := time.Now()
	redials := redial.redials.Load()
	for time.Since(start) < d {
		time.Sleep(channel.settings.BlackholePollInterval)
		channel.watchCarrierSilence(time.Now(), freshSince, watch)
		if redials < redial.redials.Load() {
			return time.Since(start)
		}
	}
	return 0
}

// The loop re-dials a silence it watches once, at the silence timeout, and the
// silence's end is where the no-send-ack verdict counts from.
func TestCarrierSilenceIsRedialedOnceAtTheSilenceTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, redial := carrierSilenceTestChannel(t)
		settings := channel.settings
		var watch carrierSilenceWatch
		redialedAt := carrierSilenceTestPasses(channel, redial, time.Time{}, &watch, 2*settings.CarrierSilenceTimeout)
		if redialedAt < settings.CarrierSilenceTimeout || settings.CarrierSilenceTimeout+settings.BlackholePollInterval < redialedAt {
			t.Fatalf("re-dialed %s into the silence, want at %s", redialedAt, settings.CarrierSilenceTimeout)
		}
		carrierSilenceTestPasses(channel, redial, time.Time{}, &watch, settings.CarrierSilenceTimeout)
		if n := redial.redials.Load(); n != 1 {
			t.Errorf("re-dialed one silence %d times, want once", n)
		}

		channel.client.routeManager.noteCarrierReceive()
		now := time.Now()
		if channel.watchCarrierSilence(now, time.Time{}, &watch) {
			t.Fatal("the carrier is silent after it read")
		}
		if !watch.endedAt.Equal(now) {
			t.Errorf("the silence ended at %s, want the pass that saw the read", watch.endedAt.Sub(now))
		}
	})
}

// The root cause of a re-dial on every wake: the host sleeps a minute, so the
// first pass after the wake finds a minute of silence on a connection that was
// only asleep and has not read yet. Re-dialing it there, and again once the
// loop has watched the silence for a few passes before the connection's first
// heartbeats land, is the churn the scheduler pause detector exists to avoid.
// The loop re-dials no silence it has not watched for the silence timeout's
// span past the run break, nor one shorter than the silence timeout since the
// resume.
func TestCarrierSilenceSpanningASuspendIsNotRedialedWhenTheConnectionReadsAfterTheWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, redial := carrierSilenceTestChannel(t)
		var watch carrierSilenceWatch
		// the host sleeps: neither the loop nor the reader runs
		time.Sleep(time.Minute)
		if !channel.watchCarrierSilence(time.Now(), time.Time{}, &watch) {
			t.Fatal("a carrier that read nothing for a minute is not silent")
		}
		if n := redial.redials.Load(); n != 0 {
			t.Fatalf("re-dialed %d times on the first pass after the wake", n)
		}
		// the pause detector rebases the multi client to the resume, and the
		// connection reads its first heartbeats two heartbeats after the wake
		resume := time.Now()
		if redialedAt := carrierSilenceTestPasses(channel, redial, resume, &watch, 2*carrierHeartbeatTestInterval); 0 < redialedAt {
			t.Fatalf("re-dialed %s after the wake, before the connection read again", redialedAt)
		}
		channel.client.routeManager.noteCarrierReceive()
		if channel.watchCarrierSilence(time.Now(), resume, &watch) {
			t.Error("the carrier is silent after it read")
		}
	})
}

// The guard keeps the recovery: a connection that died while the host slept
// is re-dialed at the silence timeout after the resume.
func TestCarrierSilenceSpanningASuspendIsRedialedAtTheSilenceTimeoutAfterTheResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, redial := carrierSilenceTestChannel(t)
		settings := channel.settings
		var watch carrierSilenceWatch
		time.Sleep(time.Minute)
		channel.watchCarrierSilence(time.Now(), time.Time{}, &watch)
		resume := time.Now()
		redialedAt := carrierSilenceTestPasses(channel, redial, resume, &watch, 2*settings.CarrierSilenceTimeout)
		if redialedAt < settings.CarrierSilenceTimeout || settings.CarrierSilenceTimeout+settings.BlackholePollInterval < redialedAt {
			t.Errorf("re-dialed %s after the resume, want at %s", redialedAt, settings.CarrierSilenceTimeout)
		}
	})
}

package connect

// ip_remote_multi_client_carrier_heartbeat_test.go -- a window client's
// carrier that reads the platform's heartbeats shows the device's link
// delivers (transfer_route_carrier_receive.go).
//
// The exit timers took their short bounds only while the tunnel received
// return traffic. With one exit, as a Fixed IP window has, or on an idle
// tunnel, a provider that is gone left nothing to read, so it kept its exit for
// the full 30 s lifetime: the Fixed IP failover went from 10+12 s to 10+30 s.
// The tests run a real multi client over in-process providers (the rerace
// harness) through a device link at a 1.5 s round trip that delivers the
// platform's heartbeats every 5 s, in synctest time. Every id and address is
// synthetic.

import (
	"testing"
	"testing/synctest"
	"time"
)

// The platform's heartbeats follow the transport's pings
// (PlatformTransportSettings.PingTimeout).
const carrierHeartbeatTestInterval = 5 * time.Second

// One exit, as a Fixed IP window has, with the app's exit timers, behind a
// device link that delivers the platform's heartbeats.
func carrierHeartbeatTestHarness(t *testing.T, hold *reraceProviderHold) *reraceHarness {
	t.Helper()
	link := newReraceDeviceLink(linkOutageTestRtt)
	link.heartbeatInterval = carrierHeartbeatTestInterval
	return newReraceHarnessWithLink(t, []reraceExitSpec{
		{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts, providerHold: hold},
	}, exitStallWindowSettings(1, func(settings *MultiClientSettings) {
		settings.AckTimeout = linkOutageTestAckTimeout
		settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
	}), nil, link)
}

// The root cause: the only exit's provider is gone while the device's link is
// healthy, its heartbeats arriving. Nothing else comes back, so main read the
// link as silent and kept the exit for the full 30 s lifetime. The carrier's
// heartbeats show the link delivers: the exit leaves at the short 12 s
// lifetime of the app's first send after the provider went, and its tcp flow
// gets the reset that lets the app reconnect elsewhere.
func TestOneExitWindowDeadProviderLeavesAtTheShortLifetimeWhileHeartbeatsArrive(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		harness := carrierHeartbeatTestHarness(t, hold)
		t.Cleanup(func() { hold.set(false) })
		a := harness.channel("a")
		tcp := exitStallFlow(1, 46001, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the exit")
		}
		// the idle tunnel: nothing but the heartbeats arrives for a while
		harness.sleep(3 * carrierHeartbeatTestInterval)

		// the provider takes every packet from here and answers nothing
		hold.set(true)
		holdStart := time.Now()
		offset := uint32(0)
		for time.Since(holdStart) < linkOutageTestWarmAckTimeout-time.Second {
			harness.send(reraceSegment(tcp, offset, []byte("segment")))
			offset += uint32(len("segment"))
			harness.sleep(500 * time.Millisecond)
		}
		if exitStallChannel(harness, "a") != a {
			_, err := a.WindowStats()
			t.Fatalf("the exit left %s after its provider went, before the short lifetime: %v", time.Since(holdStart), err)
		}
		harness.sleep(time.Second + exitStallTestSettle)
		if exitStallChannel(harness, "a") == a && !a.IsDone() {
			t.Fatalf("the exit was still in its window %s after its provider went, while the heartbeats arrived", time.Since(holdStart))
		}
		if !exitStallResetDelivered(harness, tcp) {
			t.Error("the app got no reset for the tcp flow of the gone exit")
		}
	})
}

// The heartbeats do not make an outage of the device's own link look like a
// gone provider. The link goes black both ways for 20 s while the app keeps
// sending through the only exit, so no heartbeat arrives and the app's sends
// outlive the short lifetime inside the outage. The carrier no longer reads,
// the exit keeps its full lifetime, and after the outage it delivers the
// flow's sends with no reset.
func TestOneExitWindowKeepsItsExitThroughALinkOutageWhenHeartbeatsStop(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		harness := carrierHeartbeatTestHarness(t, nil)
		link := harness.generator.link
		a := harness.channel("a")
		tcp := exitStallFlow(1, 46101, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the exit")
		}
		harness.sleep(3 * carrierHeartbeatTestInterval)

		link.setBlackout(true)
		blackoutStart := time.Now()
		offset := uint32(0)
		for time.Since(blackoutStart) < 20*time.Second {
			harness.send(reraceSegment(tcp, offset, []byte("segment")))
			offset += uint32(len("segment"))
			harness.sleep(time.Second)
		}
		link.setBlackout(false)
		lit := time.Now()
		harness.sleep(5 * linkOutageTestRtt)

		if exitStallChannel(harness, "a") != a || a.IsDone() {
			_, err := a.WindowStats()
			t.Fatalf("the exit left during a 20 s outage of the device's link: %v", err)
		}
		if exitStallResetDelivered(harness, tcp) {
			t.Error("the app got a reset for the flow through an outage of its own link")
		}
		delivered := 0
		for _, packet := range harness.exit("a").received(tcp) {
			if 0 < len(packet.payload) && !packet.at.Before(lit) {
				delivered += 1
			}
		}
		if delivered == 0 {
			t.Error("the exit delivered none of the flow's sends after the outage")
		}
	})
}

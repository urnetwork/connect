package connect

import (
	"context"
	"slices"
	"testing"
	"time"
)

// An activation offers the webrtc carrier only while the operator can reach the
// extender's client through the platform (EXTENDER.md G3, S8). Posts went out as
// soon as the listeners were bound, ahead of the client's connection, and the
// operator refused the webrtc test of each in a moment: a host behind nat, which no
// other test accepts, waited a day for its next post.

// The platform connection of a fixture's client.
type testActivateSignaling struct {
	connected *MonitorValue[bool]
}

func newTestActivateSignaling() *testActivateSignaling {
	return &testActivateSignaling{connected: NewMonitorValue(false)}
}

func (self *testActivateSignaling) configure(settings *ExtenderActivatorSettings) {
	settings.WebRtcSignaling = func() (bool, <-chan struct{}) {
		return self.connected.Get()
	}
}

// The operator's words for a webrtc test it could not relay an offer for, after the
// tcp test of a host behind nat (server extenderProbeStepRun.refusal,
// ErrExtenderWebRtcClientNotConnected).
const testActivateNotConnectedRefusal = testActivateUnreachableRefusal +
	"; the webrtc carrier failed after 0.1 s: exchange extender offer: the extender's client is not connected to" +
	" the exchange, which the webrtc carrier signals through"

func testActivateWithWebRtc(fixture *testActivatorFixture) {
	fixture.carriers = []string{ExtenderCarrierTcp, ExtenderCarrierQuic, ExtenderCarrierWebRtc}
}

// Every family's first post waits for the client's connection and offers webrtc.
func TestExtenderActivatorWaitsForTheWebRtcSignaling(t *testing.T) {
	signaling := newTestActivateSignaling()
	fixture := newTestActivatorFixtureWithPrepare(t, testActivateWithWebRtc, func(settings *ExtenderActivatorSettings) {
		signaling.configure(settings)
		settings.WebRtcSignalingTimeout = 10 * time.Minute
	})
	fixture.waitPass()
	fixture.step(time.Minute)
	fixture.step(time.Minute)
	fixture.expectFamilyPostCounts("before the client connected", 0, 0)

	signaling.connected.Set(true)
	for _, ipVersion := range []int{4, 6} {
		post := fixture.waitPost()
		if post.ipVersion != ipVersion || !slices.Contains(post.args.Carriers, ExtenderCarrierWebRtc) {
			t.Fatalf("post = v%d with %v, expected v%d with webrtc", post.ipVersion, post.args.Carriers, ipVersion)
		}
		fixture.waitActivation()
	}
	fixture.step(time.Minute)
	fixture.expectFamilyPostCounts("after the client connected", 1, 1)
}

// A host behind nat whose client takes longer to connect than the wait is posted
// without webrtc and refused, which holds a private family for the day. The
// connection makes the family due at once: its webrtc test never ran.
func TestExtenderActivatorPostsAgainWhenTheWebRtcSignalingConnectsLate(t *testing.T) {
	signaling := newTestActivateSignaling()
	fixture := newTestActivatorFixtureWithPrepare(t, func(fixture *testActivatorFixture) {
		testActivateWithWebRtc(fixture)
		fixture.operator.setRefusal(testActivateUnreachableRefusal)
	}, func(settings *ExtenderActivatorSettings) {
		signaling.configure(settings)
		settings.WebRtcSignalingTimeout = 2 * time.Minute
		settings.IpVersionPublic = func(ipVersion int) bool { return false }
	})
	fixture.waitPass()
	fixture.step(time.Minute)
	fixture.expectFamilyPostCounts("within the wait", 0, 0)
	fixture.step(time.Minute)
	for _, ipVersion := range []int{4, 6} {
		post := fixture.waitPost()
		if post.ipVersion != ipVersion || slices.Contains(post.args.Carriers, ExtenderCarrierWebRtc) {
			t.Fatalf("post = v%d with %v, expected v%d without webrtc", post.ipVersion, post.args.Carriers, ipVersion)
		}
	}
	fixture.waitFamilies("refused on tcp", func(family *ExtenderFamilyActivationStatus) bool {
		return family.LastRefused
	})
	// the hold is the day's
	fixture.step(time.Hour)
	fixture.step(time.Minute)
	fixture.expectFamilyPostCounts("with the client not connected", 1, 1)

	fixture.operator.setRefusal("")
	signaling.connected.Set(true)
	for range 2 {
		if post := fixture.waitPost(); !slices.Contains(post.args.Carriers, ExtenderCarrierWebRtc) {
			t.Fatalf("v%d posted %v, expected webrtc", post.ipVersion, post.args.Carriers)
		}
		fixture.waitActivation()
	}
	fixture.step(time.Minute)
	fixture.expectFamilyPostCounts("after the client connected", 2, 2)
}

// A family the operator accepted on tcp while the client was not connected owes
// nothing for webrtc, which the operator tests only where tcp fails; and a refusal
// that names its wait keeps it.
func TestExtenderActivatorSignalingPostsOnlyWhatItOwes(t *testing.T) {
	signaling := newTestActivateSignaling()
	fixture := newTestActivatorFixtureWithPrepare(t, func(fixture *testActivatorFixture) {
		testActivateWithWebRtc(fixture)
		fixture.operator.setFamilyRefusal(6, "the operator is busy")
		fixture.operator.setRetryAfterSeconds(50 * 60)
	}, func(settings *ExtenderActivatorSettings) {
		signaling.configure(settings)
		settings.WebRtcSignalingTimeout = -1
	})
	fixture.waitFirstPass()
	fixture.waitActivation()
	fixture.step(time.Minute)
	signaling.connected.Set(true)
	// a change of the carriers looks for one the accepted post left off
	fixture.activator.CarriersChanged()
	fixture.step(6 * time.Minute)
	fixture.step(6 * time.Minute)
	fixture.expectFamilyPostCounts("after the client connected", 1, 1)
}

// With webrtc alone there is nothing to post before the client connects, however
// long that takes, and the status says so.
func TestExtenderActivatorHoldsWebRtcAloneForItsSignaling(t *testing.T) {
	signaling := newTestActivateSignaling()
	fixture := newTestActivatorFixtureWithPrepare(t, func(fixture *testActivatorFixture) {
		fixture.carriers = []string{ExtenderCarrierWebRtc}
	}, signaling.configure)
	fixture.waitHeldForCarrier()
	for _, ipVersion := range []int{4, 6} {
		if status := fixture.activator.Status().Family(ipVersion); status.LastError != extenderActivateNoSignalingMessage ||
			!status.LastActivationTime.IsZero() {
			t.Fatalf("v%d status = %+v", ipVersion, status)
		}
	}
	fixture.step(time.Hour)
	fixture.step(time.Hour)
	fixture.expectFamilyPostCounts("before the client connected", 0, 0)

	// at once, with none of a returned carrier's spread
	connectTime := fixture.clock.Now()
	signaling.connected.Set(true)
	for _, ipVersion := range []int{4, 6} {
		if post := fixture.waitPost(); post.ipVersion != ipVersion || !post.postTime.Equal(connectTime) {
			t.Fatalf("post = v%d at %s, expected v%d at %s", post.ipVersion, post.postTime, ipVersion, connectTime)
		}
		fixture.waitActivation()
	}
}

// The operator may not know the client's connection yet when the first post comes.
// Its refusal says so, and holds a private family on the backoff, not for the day.
func TestExtenderActivatorRetriesARefusalForItsSignaling(t *testing.T) {
	passHolds := newTestActivatePassHolds()
	fixture := newTestActivatorFixtureWithPrepare(t, func(fixture *testActivatorFixture) {
		testActivateWithWebRtc(fixture)
		fixture.operator.setRefusal(testActivateNotConnectedRefusal)
		fixture.operator.setProbeSteps([]*ExtenderActivateProbeStep{
			{Name: ExtenderCarrierTcp, Outcome: "timeout"},
			{Name: ExtenderCarrierWebRtc, Outcome: "error"},
		})
	}, func(settings *ExtenderActivatorSettings) {
		settings.ApiUrlV6 = ""
		settings.IpVersionPublic = func(ipVersion int) bool { return false }
		passHolds.configure(settings)
	})
	fixture.waitPost()
	if hold := passHolds.next(t, "the refusal"); hold != 10*time.Minute {
		t.Fatalf("the loop holds the private family %s, expected 10m0s", hold)
	}
}

// The signaling of a client's manager is connected while the client has a route,
// and one that is no client's always is.
func TestWebRtcManagerExtenderCarrierSignalingFollowsTheClientsRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewClientWithDefaults(ctx, NewId(), NewNoContractClientOob())
	defer client.Close()

	connected, change := client.WebRtcManager().ExtenderCarrierSignaling()
	if connected || change == nil {
		t.Fatalf("connected = %t with no route", connected)
	}
	transport := NewSendGatewayTransport()
	client.RouteManager().UpdateTransport(transport, []Route{make(chan []byte)})
	select {
	case <-change:
	default:
		t.Fatal("the first route did not close the channel")
	}
	connected, change = client.WebRtcManager().ExtenderCarrierSignaling()
	if !connected {
		t.Fatal("not connected with a route")
	}
	client.RouteManager().RemoveTransport(transport)
	select {
	case <-change:
	default:
		t.Fatal("the last route's end did not close the channel")
	}
	if connected, _ := client.WebRtcManager().ExtenderCarrierSignaling(); connected {
		t.Fatal("connected after the last route's end")
	}

	manager, _ := newTestSignalBridge().newManager(t, ctx, nil)
	if connected, change := manager.ExtenderCarrierSignaling(); !connected || change != nil {
		t.Fatalf("a manager of no client is connected = %t", connected)
	}
}

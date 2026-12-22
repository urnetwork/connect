package connect

// The exit timers' rule (Client.exitTimerDeadline, transfer_link_evidence.go)
// on fixed evidence, and the multi client's evidence
// (RemoteUserNatMultiClient.linkEvidence) as its stamps and rebases move. The
// window tests in ip_remote_multi_client_link_outage_test.go run the same
// rule end to end.

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A client with just what the exit timers read: its settings, with evidence
// when given, and a route manager, with a carrier registered when up.
func linkEvidenceTestClient(t *testing.T, evidence *linkEvidence, up bool) *Client {
	t.Helper()
	settings := DefaultClientSettings()
	if evidence != nil {
		settings.linkEvidence = func(now time.Time) linkEvidence {
			return *evidence
		}
	}
	client := &Client{
		settings:     settings,
		routeManager: NewRouteManager(t.Context(), "link-evidence-test"),
	}
	if up {
		client.routeManager.UpdateTransport(NewSendGatewayTransport(), []Route{make(chan []byte)})
	}
	return client
}

// A client whose owner gives no evidence keeps the wall-time timer it always
// had, carrier or not: a provider's, a server's and a bare fixture's clients.
func TestExitTimerWithoutLinkEvidenceRunsOnWallTime(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	now := anchor.Add(time.Hour)
	for _, up := range []bool{true, false} {
		client := linkEvidenceTestClient(t, nil, up)
		if got, want := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, now), anchor.Add(30*time.Second); !got.Equal(want) {
			t.Errorf("carrier up %t: deadline %s, want %s", up, got.Sub(anchor), want.Sub(anchor))
		}
	}
	var nilClient *Client
	if got, want := nilClient.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, now), anchor.Add(30*time.Second); !got.Equal(want) {
		t.Errorf("nil client: deadline %s, want %s", got.Sub(anchor), want.Sub(anchor))
	}
}

// Before the short bound passes there is nothing to judge: the deadline is
// that bound, and no evidence is read.
func TestExitTimerBeforeItsShortBoundReadsNoEvidence(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	read := 0
	client := linkEvidenceTestClient(t, nil, true)
	client.settings.linkEvidence = func(now time.Time) linkEvidence {
		read += 1
		return linkEvidence{}
	}
	if got, want := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, anchor.Add(11*time.Second)), anchor.Add(12*time.Second); !got.Equal(want) {
		t.Errorf("deadline %s, want %s", got.Sub(anchor), want.Sub(anchor))
	}
	if read != 0 {
		t.Errorf("the evidence was read %d times before the short bound", read)
	}
}

// The root cause, at the rule: while the client's own carrier is down the
// timer does not end, however long the exit has been silent. It is judged
// again a short bound later.
func TestExitTimerHoldsWhileOurCarrierIsDown(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	now := anchor.Add(45 * time.Second)
	client := linkEvidenceTestClient(t, &linkEvidence{warm: true, warmSince: anchor.Add(-time.Hour)}, false)
	if got, want := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, now), now.Add(12*time.Second); !got.Equal(want) {
		t.Errorf("deadline %s, want held to %s", got.Sub(anchor), want.Sub(anchor))
	}
}

// A carrier that came back starts a fresh epoch: the timer counts from its
// return, not from the anchor before the outage.
func TestExitTimerCountsFromOurCarriersReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		anchor := time.Now()
		client := linkEvidenceTestClient(t, &linkEvidence{}, false)
		time.Sleep(40 * time.Second)
		client.routeManager.UpdateTransport(NewSendGatewayTransport(), []Route{make(chan []byte)})
		returned := time.Now()
		now := returned.Add(time.Second)
		if got, want := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, now), returned.Add(30*time.Second); !got.Equal(want) {
			t.Errorf("deadline %s, want %s", got.Sub(anchor), want.Sub(anchor))
		}
	})
}

// The owner's rebase (a network change, a resume, the end of a tunnel-wide
// silence) restarts the timer the same way.
func TestExitTimerCountsFromTheOwnersRebase(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	freshSince := anchor.Add(8 * time.Second)
	client := linkEvidenceTestClient(t, &linkEvidence{freshSince: freshSince}, true)
	// a carrier up since long before keeps the owner's later rebase
	client.routeManager.carrierUpSinceNanos.Store(anchor.Add(-time.Hour).UnixNano())
	if got, want := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, anchor.Add(31*time.Second)), freshSince.Add(30*time.Second); !got.Equal(want) {
		t.Errorf("deadline %s, want %s", got.Sub(anchor), want.Sub(anchor))
	}
}

// A host suspended a moment ago holds the timer like an empty route set.
func TestExitTimerHoldsWhileTheOwnerIsSilent(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	now := anchor.Add(45 * time.Second)
	client := linkEvidenceTestClient(t, &linkEvidence{silent: true}, true)
	if got, want := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, now), now.Add(12*time.Second); !got.Equal(want) {
		t.Errorf("deadline %s, want held to %s", got.Sub(anchor), want.Sub(anchor))
	}
}

// The short bound applies only while the link delivers: warm, an exit's
// silence is its own and ends it at 12 s; cold, nothing shows the link
// works, and the exit gets its full 30 s.
func TestExitTimerTakesItsShortBoundOnlyWhileWarm(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	now := anchor.Add(13 * time.Second)
	for _, c := range []struct {
		warm bool
		want time.Duration
	}{
		{warm: true, want: 12 * time.Second},
		{warm: false, want: 30 * time.Second},
	} {
		client := linkEvidenceTestClient(t, &linkEvidence{warm: c.warm, warmSince: anchor.Add(-time.Hour)}, true)
		client.routeManager.carrierUpSinceNanos.Store(anchor.Add(-time.Hour).UnixNano())
		if got := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, now); !got.Equal(anchor.Add(c.want)) {
			t.Errorf("warm %t: deadline %s, want %s", c.warm, got.Sub(anchor), c.want)
		}
	}
}

// The short bound counts from the start of the tunnel's current run of
// return traffic, never past the full bound: an exit that came through a
// silence of ours gets its short bound after the link returned, and is not
// judged on traffic that resumed a moment ago.
func TestExitTimerCountsItsShortBoundFromTheWarmRun(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	for _, c := range []struct {
		warmSince time.Duration
		want      time.Duration
	}{
		{warmSince: 12 * time.Second, want: 24 * time.Second},
		// never past the full bound
		{warmSince: 25 * time.Second, want: 30 * time.Second},
	} {
		client := linkEvidenceTestClient(t, &linkEvidence{warm: true, warmSince: anchor.Add(c.warmSince)}, true)
		client.routeManager.carrierUpSinceNanos.Store(anchor.Add(-time.Hour).UnixNano())
		if got := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, anchor.Add(13*time.Second)); !got.Equal(anchor.Add(c.want)) {
			t.Errorf("warm since %s: deadline %s, want %s", c.warmSince, got.Sub(anchor), c.want)
		}
	}
}

// The short bound counts from the last moment the system had no room for the
// client's packets, never past the full bound: an exit cannot answer what did not
// leave the device, and one that is gone still leaves within its full bound,
// however often a packet is refused. Without a refusal nothing moves.
func TestExitTimerCountsItsShortBoundFromTheLastRefusal(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	for _, c := range []struct {
		// zero for never
		refusedAt time.Duration
		want      time.Duration
	}{
		{want: 12 * time.Second},
		{refusedAt: -time.Second, want: 12 * time.Second},
		{refusedAt: 8 * time.Second, want: 20 * time.Second},
		{refusedAt: 25 * time.Second, want: 30 * time.Second},
	} {
		client := linkEvidenceTestClient(t, &linkEvidence{warm: true, warmSince: anchor.Add(-time.Hour)}, true)
		client.routeManager.carrierUpSinceNanos.Store(anchor.Add(-time.Hour).UnixNano())
		if c.refusedAt != 0 {
			client.routeManager.carriersRefusedNanos.Store(anchor.Add(c.refusedAt).UnixNano())
		}
		if got := client.exitTimerDeadline(anchor, 30*time.Second, 12*time.Second, anchor.Add(13*time.Second)); !got.Equal(anchor.Add(c.want)) {
			t.Errorf("refused at %s: deadline %s, want %s", c.refusedAt, got.Sub(anchor), c.want)
		}
	}
}

// No short bound, or one at or past the full bound, leaves the full bound,
// with the guard: what a hosted device's windows run.
func TestExitTimerWithoutAShortBoundKeepsTheFullBound(t *testing.T) {
	anchor := time.Unix(1700000000, 0)
	for _, warmTimeout := range []time.Duration{0, -time.Second, 30 * time.Second, time.Minute} {
		client := linkEvidenceTestClient(t, &linkEvidence{warm: true, warmSince: anchor.Add(-time.Hour)}, true)
		client.routeManager.carrierUpSinceNanos.Store(anchor.Add(-time.Hour).UnixNano())
		if got := client.exitTimerDeadline(anchor, 30*time.Second, warmTimeout, anchor.Add(31*time.Second)); !got.Equal(anchor.Add(30 * time.Second)) {
			t.Errorf("short bound %s: deadline %s, want 30s", warmTimeout, got.Sub(anchor))
		}
	}
}

// The route manager's carrier epoch: up since the set last turned non-empty,
// kept across an overlapping swap, zero while empty, new after a gap.
func TestRouteManagerCarrierUpSinceFollowsTheTransportSet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		routeManager := NewRouteManager(t.Context(), "carrier-up-test")
		if !routeManager.CarrierUpSince().IsZero() {
			t.Fatal("an empty route set reads as up")
		}
		first := NewSendGatewayTransport()
		routeManager.UpdateTransport(first, []Route{make(chan []byte)})
		up := time.Now()
		if got := routeManager.CarrierUpSince(); !got.Equal(up) {
			t.Fatalf("up since %s, want %s", got, up)
		}
		time.Sleep(time.Second)
		second := NewSendGatewayTransport()
		routeManager.UpdateTransport(second, []Route{make(chan []byte)})
		routeManager.RemoveTransport(first)
		if got := routeManager.CarrierUpSince(); !got.Equal(up) {
			t.Fatalf("an overlapping swap moved the epoch to %s", got)
		}
		routeManager.RemoveTransport(second)
		if !routeManager.CarrierUpSince().IsZero() {
			t.Fatal("an emptied route set reads as up")
		}
		time.Sleep(time.Second)
		routeManager.UpdateTransport(first, []Route{make(chan []byte)})
		if got := routeManager.CarrierUpSince(); !got.Equal(time.Now()) {
			t.Fatalf("the carrier's return did not start a new epoch: %s", got)
		}
	})
}

// The multi client's evidence: warm while return traffic arrived within the
// freshness bar, since the first arrival after a longer break; fresh since a
// network change; silent while a resume's recovery window is open.
func TestMultiClientLinkEvidenceFollowsIngressChangesAndPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultMultiClientSettings()
		multiClient := &RemoteUserNatMultiClient{
			ctx:      context.Background(),
			settings: settings,
		}
		if evidence := multiClient.linkEvidence(time.Now()); evidence.warm || evidence.silent || !evidence.freshSince.IsZero() {
			t.Fatalf("a tunnel that received nothing reads %+v", evidence)
		}

		multiClient.stampUplinkIngress()
		runStart := time.Now()
		for range 8 {
			time.Sleep(time.Second)
			multiClient.stampUplinkIngress()
		}
		evidence := multiClient.linkEvidence(time.Now())
		if !evidence.warm || !evidence.warmSince.Equal(runStart) {
			t.Fatalf("a run of ingress since %s reads warm %t since %s", runStart, evidence.warm, evidence.warmSince)
		}

		// a break longer than the freshness bar ends the run
		time.Sleep(settings.UplinkStalenessGate + time.Second)
		if evidence := multiClient.linkEvidence(time.Now()); evidence.warm {
			t.Fatal("the tunnel reads warm after a break longer than the freshness bar")
		}
		multiClient.stampUplinkIngress()
		if evidence := multiClient.linkEvidence(time.Now()); !evidence.warm || !evidence.warmSince.Equal(time.Now()) {
			t.Fatalf("the run after the break reads warm %t since %s", evidence.warm, evidence.warmSince)
		}

		multiClient.NotifyNetworkChanged()
		if evidence := multiClient.linkEvidence(time.Now()); !evidence.freshSince.Equal(time.Now()) {
			t.Fatalf("a network change reads fresh since %s", evidence.freshSince)
		}

		time.Sleep(time.Minute)
		multiClient.notifySchedulerPause(time.Minute)
		resumed := time.Now()
		if evidence := multiClient.linkEvidence(time.Now()); !evidence.silent || !evidence.freshSince.Equal(resumed) {
			t.Fatalf("a resume reads silent %t, fresh since %s", evidence.silent, evidence.freshSince)
		}
		time.Sleep(settings.SchedulerPauseRecoveryTimeout)
		if evidence := multiClient.linkEvidence(time.Now()); evidence.silent {
			t.Fatal("the link reads silent past the resume's recovery window")
		}
	})
}

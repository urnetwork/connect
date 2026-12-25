package connect

// A window candidate whose own carrier registered late is not blamed for an
// unanswered evaluation (candidateLinkLate, cellular-1210 §2.2). A candidate
// whose carrier never registered was already not blamed (d712d027); one whose
// carrier registered a few seconds before its 30 s ping deadline, as a phone's
// does when its carrier budget frees late or its dial is slow, sent its
// provider too little to be answered, and the provider was cooled off for
// EvaluationFailureCooloff all the same. The tests run a real multi client
// over in-process providers (the rerace harness) in synctest time; the
// provider holds every answer, so the ping is unanswered at its deadline
// whenever the carrier came up. Every id is synthetic.

import (
	"testing"
	"testing/synctest"
	"time"
)

// Whether the quality window's cool-off leaves the exit's provider out.
func lateCarrierTestCooledOff(harness *reraceHarness, exit *reraceExit) bool {
	window := harness.multiClient.windows[WindowTypeQuality]
	excluded := map[MultiHopId]bool{}
	window.cooloff.addExclusions(excluded, time.Now(), window.cooloffTimeout())
	return excluded[exit.destination]
}

// Builds a window over a healthy exit, then offers it an exit whose provider
// answers nothing and whose candidates' carriers register registerDelay after
// they are built, and lets the window evaluate it for a minute: past the
// first candidate's 30 s ping deadline.
func lateCarrierTestEvaluate(t *testing.T, registerDelay time.Duration) (*reraceHarness, *reraceExit) {
	t.Helper()
	harness := newReraceHarness(t, []reraceExitSpec{{name: "healthy", tier: 3}}, exitStallWindowSettings(2, nil))
	hold := newReraceProviderHold()
	hold.set(true)
	t.Cleanup(func() { hold.set(false) })
	silent := harness.addExit(reraceExitSpec{
		name:                 "silent",
		tier:                 0,
		providerHold:         hold,
		carrierRegisterDelay: registerDelay,
	})
	harness.sleep(time.Minute)
	if silent.evaluations.Load() == 0 {
		t.Fatal("the window never evaluated the exit")
	}
	return harness, silent
}

// The root cause: the candidate's carrier registers 25 s into its 30 s ping
// budget and the ping is unanswered at the deadline. The provider had 5 s of
// a carrier, less than the half of the budget a fair evaluation needs
// (EvaluationMinCarrierShare): the failure is local, logged as such, and the
// provider is not cooled off.
func TestEvaluationCarrierRegisteredLateIsNotProviderFailure(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		harness, silent := lateCarrierTestEvaluate(t, 25*time.Second)
		if lateCarrierTestCooledOff(harness, silent) {
			t.Error("the provider was cooled off for an evaluation whose carrier registered 5 s before its deadline")
		}
		if lines := harness.log.linesWith("[multi]evaluation carrier registered late"); len(lines) == 0 {
			t.Error("the late carrier was not logged as a local failure")
		}
		if lines := harness.log.linesWith("[multi]evaluation ping timeout"); len(lines) != 0 {
			t.Errorf("the late carrier was logged as a provider timeout: %v", lines)
		}
	})
}

// Guard: a carrier up for 25 s of the 30 s budget gave the provider a fair
// evaluation, and its silence still cools it off. Passes before and after the
// change.
func TestEvaluationCarrierRegisteredInTimeSilentProviderIsCooledOff(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		harness, silent := lateCarrierTestEvaluate(t, 5*time.Second)
		if !lateCarrierTestCooledOff(harness, silent) {
			t.Error("a provider silent through a fair evaluation was not cooled off")
		}
		if lines := harness.log.linesWith("[multi]evaluation carrier registered late"); len(lines) != 0 {
			t.Errorf("a carrier up for 25 s of the budget was logged as late: %v", lines)
		}
	})
}

// A generator with the API generator's carrier witness, answering as set.
type lateCarrierTestWitness struct {
	testingEmptyMultiClientGenerator
	mayHaveConnected bool
}

func (self *lateCarrierTestWitness) ClientMayHaveConnected(client *Client) bool {
	return self.mayHaveConnected
}

// The rule on fixed evidence, at a 30 s ping budget and the default half of
// it: the candidate's carrier and the device's link at the deadline decide
// whether its provider had a fair evaluation.
func TestCandidateLinkLateReasons(t *testing.T) {
	deadline := time.Unix(1700000000, 0)
	for _, c := range []struct {
		name string
		// how long the carrier has been up at the deadline; negative is down
		carrierUp        time.Duration
		mayHaveConnected bool
		// how long before the deadline the system last had no room for the
		// candidate's packets, zero for never
		refused time.Duration
		// how long before the deadline the device last had no memory to open
		// an answer of the provider, zero for never
		unopened time.Duration
		evidence *linkEvidence
		share    float64
		want     string
	}{
		{name: "a fair evaluation", carrierUp: 20 * time.Second, share: 0.5, want: ""},
		{name: "a carrier up for 5 s", carrierUp: 5 * time.Second, share: 0.5, want: "carrier registered late"},
		{name: "a carrier lost", carrierUp: -1, mayHaveConnected: true, share: 0.5, want: "carrier lost"},
		{name: "a carrier that never registered", carrierUp: -1, share: 0.5, want: ""},
		{name: "a tunnel-wide silence", carrierUp: 20 * time.Second, evidence: &linkEvidence{stale: true}, share: 0.5, want: "device link silent"},
		{name: "a resume", carrierUp: 20 * time.Second, evidence: &linkEvidence{silent: true}, share: 0.5, want: "device link silent"},
		{name: "a network change 10 s before", carrierUp: 20 * time.Second, evidence: &linkEvidence{freshSince: deadline.Add(-10 * time.Second)}, share: 0.5, want: "device link silent"},
		{name: "a network change 20 s before", carrierUp: 20 * time.Second, evidence: &linkEvidence{freshSince: deadline.Add(-20 * time.Second)}, share: 0.5, want: ""},
		{name: "a packet refused 10 s before", carrierUp: 20 * time.Second, refused: 10 * time.Second, share: 0.5, want: "device had no room to send"},
		{name: "a packet refused 20 s before", carrierUp: 25 * time.Second, refused: 20 * time.Second, share: 0.5, want: ""},
		{name: "an answer unopened 10 s before", carrierUp: 25 * time.Second, unopened: 10 * time.Second, share: 0.5, want: "device had no memory to receive"},
		{name: "an answer unopened 20 s before", carrierUp: 25 * time.Second, unopened: 20 * time.Second, share: 0.5, want: ""},
		{name: "no share", carrierUp: time.Second, share: 0, want: ""},
	} {
		settings := DefaultMultiClientSettings()
		settings.PingTimeout = 30 * time.Second
		settings.EvaluationMinCarrierShare = c.share
		window := &multiClientWindow{
			settings:  settings,
			generator: &lateCarrierTestWitness{mayHaveConnected: c.mayHaveConnected},
		}
		if c.evidence != nil {
			evidence := *c.evidence
			window.linkEvidenceFunc = func(now time.Time) linkEvidence {
				return evidence
			}
		}
		routeManager := NewRouteManager(t.Context(), "late-carrier-test")
		if 0 <= c.carrierUp {
			routeManager.carrierUpSinceTime.Store(deadline.Add(-c.carrierUp))
		}
		if 0 < c.refused {
			routeManager.carriersRefusedTime.Store(int64(monotonicTimeOf(deadline.Add(-c.refused))))
		}
		channel := &multiClientChannel{client: &Client{routeManager: routeManager}, args: &multiClientChannelArgs{
			providerEvaluation: &providerEvaluationAttempt{},
		}}
		if 0 < c.unopened {
			channel.args.providerEvaluation.receiveRefusedTime.Store(int64(monotonicTimeOf(deadline.Add(-c.unopened))))
		}
		if got := window.candidateLinkLate(channel, deadline.Add(-settings.PingTimeout), deadline); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

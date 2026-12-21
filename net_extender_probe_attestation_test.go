package connect

import (
	"crypto/ed25519"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every provider of a process attests its own pings (GEOMAP §2.5, B5): the
// first in the network client's probe pass, every other through the paced
// runner (ExtenderProbeAttestation), each under its own key and through its
// own reporter, with the runner's probes bounded for the whole client however
// many providers it serves.

// One wait the runner asked for, and the channel the test fires to end it.
type testAttestationWait struct {
	wait time.Duration
	fire chan time.Time
}

// Hands every wait of the runner to the test, which ends it by firing it.
func newTestAttestationAfter() (func(wait time.Duration) <-chan time.Time, chan testAttestationWait) {
	waits := make(chan testAttestationWait)
	return func(wait time.Duration) <-chan time.Time {
		fire := make(chan time.Time, 1)
		waits <- testAttestationWait{wait: wait, fire: fire}
		return fire
	}, waits
}

// The next wait the runner asks for.
func testNextAttestationWait(t *testing.T, waits chan testAttestationWait) testAttestationWait {
	t.Helper()
	select {
	case wait := <-waits:
		return wait
	case <-time.After(10 * time.Second):
		t.Fatal("the runner asked for no wait")
		return testAttestationWait{}
	}
}

// Every attested probe of every ip, by the client id that signed it, out of
// the reports, each checked against the signer's own key.
func testReportedPingers(
	t *testing.T,
	reports []*ExtenderPingReport,
	keys map[string][]byte,
	clientPublicKeys map[string]ed25519.PublicKey,
) map[string]map[string]int {
	t.Helper()
	ipPingerCounts := map[string]map[string]int{}
	for _, report := range reports {
		attestation, err := report.Proto()
		if err != nil {
			t.Fatal(err)
		}
		publicKey, ok := clientPublicKeys[report.PingerClientId]
		if !ok {
			t.Fatalf("a report names %s, which is no provider of the client", report.PingerClientId)
		}
		if !VerifyExtenderProbeAttestation(publicKey, attestation) {
			t.Fatalf("a claim of %s does not verify under its own key", report.PingerClientId)
		}
		for ip, key := range keys {
			if hex.EncodeToString(key) == report.TargetExtenderPublicKeyHex {
				if ipPingerCounts[ip] == nil {
					ipPingerCounts[ip] = map[string]int{}
				}
				ipPingerCounts[ip][report.PingerClientId] += 1
			}
		}
	}
	return ipPingerCounts
}

// Two providers on one network client both appear in the ping reports of every
// extender of the window, each under its own client id and signed with its own
// key: the first from the probe pass, the second from the runner the pass
// wakes once it has measured.
func TestExtenderNetworkClientAttestsEveryProvider(t *testing.T) {
	probes := &testLatencyProbes{
		outcomes: map[string][]ExtenderPingOutcome{
			"192.0.2.10": {ExtenderPingCosigned},
			"192.0.2.11": {ExtenderPingCosigned},
		},
	}
	networkClient, _, keys := newTestReportingProbeClient(t, probes, "192.0.2.10", "192.0.2.11")
	// the runner's pacing interval passes at once; any longer wait holds
	networkClient.settings.ProbeAfter = func(wait time.Duration) <-chan time.Time {
		if wait == networkClient.settings.AttestorProbeInterval {
			fire := make(chan time.Time, 1)
			fire <- time.Time{}
			return fire
		}
		return nil
	}
	posts := newTestPingPosts()
	reporter := newTestPingReporter(t, posts, func(settings *ExtenderPingReporterSettings) {
		settings.MaxBatchCount = 1
		settings.FlushTimeout = 10 * time.Millisecond
	})
	firstAttestor, firstPublicKey := newTestProbeAttestor(t)
	secondAttestor, secondPublicKey := newTestProbeAttestor(t)
	if !networkClient.AddProbeAttestor(firstAttestor, reporter) || !networkClient.AddProbeAttestor(secondAttestor, reporter) {
		t.Fatal("a provider was not installed")
	}
	if attestors := networkClient.ProbeAttestors(); !slices.Equal(attestors, []*ExtenderProbeAttestor{firstAttestor, secondAttestor}) {
		t.Fatalf("the client attests %v, expected both providers in order", attestors)
	}
	if attestor, _ := networkClient.ProbeAttestor(); attestor != firstAttestor {
		t.Fatal("the pass does not attest as the first provider")
	}

	networkClient.probePass()

	// two probes of each extender by each provider
	reports := posts.waitForReports(t, 8)
	ipPingerCounts := testReportedPingers(t, reports, keys, map[string]ed25519.PublicKey{
		firstAttestor.ClientId.String():  firstPublicKey,
		secondAttestor.ClientId.String(): secondPublicKey,
	})
	for _, ip := range []string{"192.0.2.10", "192.0.2.11"} {
		pingerCounts := ipPingerCounts[ip]
		if pingerCounts[firstAttestor.ClientId.String()] != 2 || pingerCounts[secondAttestor.ClientId.String()] != 2 || len(pingerCounts) != 2 {
			t.Fatalf("%s was reported by %v, expected two pings of each provider", ip, pingerCounts)
		}
	}
}

// The runner's probes are bounded for the whole client however many
// providers it serves: one candidate probe, ProbeCountPerExtender probes, per
// ProbeInterval, the runner waiting the whole interval after each. Eight
// providers with a window of four take 32 candidate probes, one per interval,
// each provider attesting each extender of the window once, and then nothing
// until the refresh.
func TestExtenderProbeAttestationIsPacedForTheWholeClient(t *testing.T) {
	ips := []string{"192.0.2.10", "192.0.2.11", "192.0.2.12", "192.0.2.13"}
	probes := &testLatencyProbes{outcomes: map[string][]ExtenderPingOutcome{}}
	for _, ip := range ips {
		probes.outcomes[ip] = []ExtenderPingOutcome{ExtenderPingCosigned}
	}
	networkClient, directory, keys := newTestReportingProbeClient(t, probes, ips...)
	for i, ip := range ips {
		directory.RecordLatency(testCandidateByIp(t, directory, ip).Ip, time.Duration(10+i)*time.Millisecond, false)
	}

	settings := ExtenderProbeAttestationSettingsFor(networkClient.settings)
	after, waits := newTestAttestationAfter()
	settings.After = after
	probeAttestation := NewExtenderProbeAttestation(t.Context(), directory, nil, settings)
	t.Cleanup(probeAttestation.Close)
	// nothing to attest as yet: the runner idles
	if wait := testNextAttestationWait(t, waits); wait.wait != settings.IdleTimeout {
		t.Fatalf("with no provider the runner waits %s, expected the idle %s", wait.wait, settings.IdleTimeout)
	}

	posts := newTestPingPosts()
	reporter := newTestPingReporter(t, posts, func(reporterSettings *ExtenderPingReporterSettings) {
		reporterSettings.MaxBatchCount = 64
		reporterSettings.FlushTimeout = 10 * time.Millisecond
	})
	const attestorCount = 8
	clientPublicKeys := map[string]ed25519.PublicKey{}
	for range attestorCount {
		attestor, publicKey := newTestProbeAttestor(t)
		clientPublicKeys[attestor.ClientId.String()] = publicKey
		if !probeAttestation.Add(attestor, reporter) {
			t.Fatal("a provider was not added")
		}
	}

	candidateProbeCount := attestorCount * len(ips)
	for i := 1; i <= candidateProbeCount; i += 1 {
		wait := testNextAttestationWait(t, waits)
		if wait.wait != settings.ProbeInterval {
			t.Fatalf("after candidate probe %d the runner waits %s, expected the interval %s", i, wait.wait, settings.ProbeInterval)
		}
		// exactly one candidate probe since the last interval, whatever the
		// number of providers
		if count := probeAttestation.ProbeCount(); count != i {
			t.Fatalf("by interval %d the runner made %d candidate probes, expected %d", i, count, i)
		}
		if calls := probes.callsValue(); len(calls) != i*settings.ProbeCountPerExtender {
			t.Fatalf("by interval %d the runner made %d probes, expected %d", i, len(calls), i*settings.ProbeCountPerExtender)
		}
		wait.fire <- time.Time{}
	}
	// every window attested: nothing is due until the refresh
	wait := testNextAttestationWait(t, waits)
	if wait.wait != settings.RefreshTimeout {
		t.Fatalf("with every window attested the runner waits %s, expected the refresh %s", wait.wait, settings.RefreshTimeout)
	}
	if count := probeAttestation.ProbeCount(); count != candidateProbeCount {
		t.Fatalf("the runner made %d candidate probes, expected %d", count, candidateProbeCount)
	}

	reports := posts.waitForReports(t, candidateProbeCount*settings.ProbeCountPerExtender)
	ipPingerCounts := testReportedPingers(t, reports, keys, clientPublicKeys)
	for _, ip := range ips {
		if len(ipPingerCounts[ip]) != attestorCount {
			t.Fatalf("%s was reported by %d providers, expected %d", ip, len(ipPingerCounts[ip]), attestorCount)
		}
		for clientId, count := range ipPingerCounts[ip] {
			if count != settings.ProbeCountPerExtender {
				t.Fatalf("%s was reported %d times by %s, expected %d", ip, count, clientId, settings.ProbeCountPerExtender)
			}
		}
	}
}

// A provider attests an extender again after RetryTimeout when the target did
// not co-sign, and after RefreshTimeout when it did; the window is the closest
// WindowCount extenders measured.
func TestExtenderProbeAttestationRetriesWhatWasNotCosigned(t *testing.T) {
	ips := []string{"192.0.2.10", "192.0.2.11", "192.0.2.12"}
	probes := &testLatencyProbes{
		outcomes: map[string][]ExtenderPingOutcome{
			"192.0.2.10": {ExtenderPingCosigned},
			"192.0.2.11": {ExtenderPingRejected},
			"192.0.2.12": {ExtenderPingCosigned},
		},
	}
	networkClient, directory, _ := newTestReportingProbeClient(t, probes, ips...)
	clock := newTestClock()
	directory.settings.Now = clock.Now
	// the third is the farthest, outside a window of two
	for i, ip := range ips {
		directory.RecordLatency(testCandidateByIp(t, directory, ip).Ip, time.Duration(10+10*i)*time.Millisecond, false)
	}
	settings := ExtenderProbeAttestationSettingsFor(networkClient.settings)
	settings.Now = clock.Now
	settings.WindowCount = 2
	settings.ProbeInterval = 0
	// driven step by step: the loop never runs
	probeAttestation := NewExtenderProbeAttestation(t.Context(), directory, nil, settings)
	t.Cleanup(probeAttestation.Close)
	reporter := newTestPingReporter(t, newTestPingPosts(), nil)
	attestor, _ := newTestProbeAttestor(t)
	probeAttestation.Add(attestor, reporter)

	probedIps := func(from int) []string {
		ips := []string{}
		for _, call := range probes.callsValue()[from:] {
			ip, _, _ := strings.Cut(call, "/")
			if !slices.Contains(ips, ip) {
				ips = append(ips, ip)
			}
		}
		slices.Sort(ips)
		return ips
	}
	step := func() bool {
		probed, _, _ := probeAttestation.attestNext()
		return probed
	}
	if !step() || !step() || step() {
		t.Fatal("the window of two was not attested in two steps")
	}
	if ips := probedIps(0); !slices.Equal(ips, []string{"192.0.2.10", "192.0.2.11"}) {
		t.Fatalf("attested %v, expected the closest two", ips)
	}

	// the refusal comes due after the retry, the co-signed one only after the
	// refresh
	before := len(probes.callsValue())
	clock.advance(settings.RetryTimeout)
	if !step() || step() {
		t.Fatal("the refused extender did not come due alone after the retry")
	}
	if ips := probedIps(before); !slices.Equal(ips, []string{"192.0.2.11"}) {
		t.Fatalf("after the retry attested %v, expected the refused one alone", ips)
	}
	before = len(probes.callsValue())
	clock.advance(settings.RefreshTimeout)
	// the pass measures again within the samples' life
	for i, ip := range ips {
		directory.RecordLatency(testCandidateByIp(t, directory, ip).Ip, time.Duration(10+10*i)*time.Millisecond, false)
	}
	if !step() || !step() || step() {
		t.Fatal("the window did not come due after the refresh")
	}
	if ips := probedIps(before); !slices.Equal(ips, []string{"192.0.2.10", "192.0.2.11"}) {
		t.Fatalf("after the refresh attested %v, expected the window", ips)
	}
}

// A pass that attests as a new first provider attests the window itself: the
// co-signed marks of the provider before speak for that provider, not for the
// next. Before, a provider that replaced another found every sample marked
// co-signed and attested nothing until the samples aged out.
func TestExtenderNetworkClientNewFirstProviderAttestsItsWindow(t *testing.T) {
	probes := &testLatencyProbes{
		outcomes: map[string][]ExtenderPingOutcome{
			"192.0.2.10": {ExtenderPingCosigned},
			"192.0.2.11": {ExtenderPingCosigned},
		},
	}
	networkClient, _, _ := newTestReportingProbeClient(t, probes, "192.0.2.10", "192.0.2.11")
	reporter := newTestPingReporter(t, newTestPingPosts(), nil)
	earlier, _ := newTestProbeAttestor(t)
	later, _ := newTestProbeAttestor(t)

	networkClient.SetProbeAttestor(earlier, reporter)
	networkClient.probePass()
	before := len(probes.callsValue())
	networkClient.SetProbeAttestor(later, reporter)
	networkClient.probePass()

	probes.stateLock.Lock()
	attestors := slices.Clone(probes.attestors[before:])
	probes.stateLock.Unlock()
	if len(attestors) != 4 || slices.ContainsFunc(attestors, func(attestor *ExtenderProbeAttestor) bool {
		return attestor != later
	}) {
		t.Fatalf("the later provider's pass made %d probes, expected two of each extender as the later provider", len(attestors))
	}
}

// A runner whose window has no extender measured yet -- a provider that starts
// before the pass has measured, or a runner over another space's directory,
// which no pass wakes -- looks again after WindowTimeout, not after the idle
// wait of a runner with no provider, and attests once the window is there.
func TestExtenderProbeAttestationLooksAgainForAWindow(t *testing.T) {
	probes := &testLatencyProbes{
		outcomes: map[string][]ExtenderPingOutcome{
			"192.0.2.10": {ExtenderPingCosigned},
		},
	}
	networkClient, directory, _ := newTestReportingProbeClient(t, probes, "192.0.2.10")
	settings := ExtenderProbeAttestationSettingsFor(networkClient.settings)
	after, waits := newTestAttestationAfter()
	settings.After = after
	probeAttestation := NewExtenderProbeAttestation(t.Context(), directory, nil, settings)
	t.Cleanup(probeAttestation.Close)
	if wait := testNextAttestationWait(t, waits); wait.wait != settings.IdleTimeout {
		t.Fatalf("with no provider the runner waits %s, expected the idle %s", wait.wait, settings.IdleTimeout)
	}
	reporter := newTestPingReporter(t, newTestPingPosts(), nil)
	attestor, _ := newTestProbeAttestor(t)
	probeAttestation.Add(attestor, reporter)
	wait := testNextAttestationWait(t, waits)
	if wait.wait != settings.WindowTimeout {
		t.Fatalf("with no window the runner waits %s, expected %s", wait.wait, settings.WindowTimeout)
	}
	directory.RecordLatency(testCandidateByIp(t, directory, "192.0.2.10").Ip, 10*time.Millisecond, false)
	wait.fire <- time.Time{}
	if wait := testNextAttestationWait(t, waits); wait.wait != settings.ProbeInterval || probeAttestation.ProbeCount() != 1 {
		t.Fatalf("once the window was there the runner waits %s after %d probes, expected one probe", wait.wait, probeAttestation.ProbeCount())
	}
}

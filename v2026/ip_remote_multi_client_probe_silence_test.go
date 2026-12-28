package connect

// Tests for the provider-churn placement compensation (ProbeSilenceWarnStreak).
//
// The field capture that motivates the mechanism (2026-08-04): providers on
// consumer devices went completely silent mid-session -- 0 of 127 probe
// answers including the dns resolution stage, repeated for 25+ minutes --
// while sitting in the window classified healthy, because a flowless corpse's
// idle stats look fine. Each one stayed selectable until real app traffic
// bound to it and ate the ~10-30s of dead syns that convicts. The streak
// warns the corpse out of new-flow placement in between; removal stays
// traffic-based and probes stay non-punitive for qualification.

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Total silence counts a strike per pass; one answer clears the streak even
// though these are the same probe passes that qualification reads. Driven
// through probeExit itself so the recording sites cannot drift from the
// mechanism.
func TestProbeSilenceStreakCountsAndClears(t *testing.T) {
	parent, client, _ := probeTestParent(t)

	// two passes that time out unanswered, with nothing resolved: silence
	for want := 1; want <= 2; want++ {
		result := parent.probeExit(client, []probeTarget{probeTestTarget()}, 200*time.Millisecond, 0)
		if result.Sent != 1 || result.Answered != 0 {
			t.Fatalf("silent pass %d = %d/%d answered, want 0/1", want, result.Answered, result.Sent)
		}
		if got := client.probeSilentStreak(); got != want {
			t.Errorf("streak after silent pass %d = %d, want %d", want, got, want)
		}
	}

	// an answered pass is proof of life and clears the streak
	resultCh := make(chan probeResult, 1)
	go func() {
		resultCh <- parent.probeExit(client, []probeTarget{probeTestTarget()}, 5*time.Second, 0)
	}()
	update := waitForProbeFlow(t, parent)
	ingressPath, packet := probeTestSynAck(t, update.probe.ipPath, 0x5150)
	parent.clientReceivePacket(client, TransferPath{}, protocol.ProvideMode_Public, TransportTypeUnknown, ingressPath, packet)
	select {
	case result := <-resultCh:
		if result.Answered != 1 {
			t.Fatalf("answered pass = %d answered, want 1", result.Answered)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("probeExit did not return after the answer landed")
	}
	if got := client.probeSilentStreak(); got != 0 {
		t.Errorf("streak after an answered pass = %d, want 0", got)
	}
}

// A pass with zero stage-B answers but a positive resolution count is NOT
// silence: the provider demonstrably carried dns answers back, so the device
// is on the network even if every health host refused the probe source.
// Counting it would warn exactly the provider the probe line's dns= field was
// added to exonerate.
func TestProbeSilenceResolvedCountsAsLife(t *testing.T) {
	parent, client, _ := probeTestParent(t)

	client.recordProbeSilence()
	client.recordProbeSilence()
	if got := client.probeSilentStreak(); got != 2 {
		t.Fatalf("setup streak = %d, want 2", got)
	}

	result := parent.probeExit(client, []probeTarget{probeTestTarget()}, 200*time.Millisecond, 3)
	if result.Answered != 0 || result.Resolved != 3 {
		t.Fatalf("pass = %d answered resolved=%d, want 0 answered resolved=3", result.Answered, result.Resolved)
	}
	if got := client.probeSilentStreak(); got != 0 {
		t.Errorf("streak after a resolved-only pass = %d, want 0: dns answers are proof of life", got)
	}
}

// The order of a silent pass and return traffic is the one they came in when the
// wall clock is set back between them. The pass was stamped in unix nanos: traffic
// after it left the exit warned until the clock had caught up, and traffic before
// it cleared a silence that came later.
func TestProbeSilenceKeepsItsOrderAfterTheWallClockIsSetBack(t *testing.T) {
	client := &multiClientChannel{settings: DefaultMultiClientSettings()}
	receive := func(at time.Time) {
		client.stateLock.Lock()
		defer client.stateLock.Unlock()
		client.lastReceiveAckTime = at
	}

	client.recordProbeSilence()
	client.recordProbeSilence()
	hostClock := newTestHostClock(t)
	hostClock.setBack(time.Hour)
	hostClock.awake(time.Minute)
	receive(hostClock.Now())
	if got := client.probeSilentStreak(); got != 0 {
		t.Errorf("streak after traffic that came after the silence = %d, want 0", got)
	}

	// received before the clock was set back to what time.Now reads
	hostClock = newTestHostClock(t)
	hostClock.setBack(-time.Hour)
	receive(hostClock.Now())
	client.recordProbeSilence()
	if got := client.probeSilentStreak(); got != 1 {
		t.Errorf("streak with traffic from before the silence = %d, want 1", got)
	}
}

// Return traffic newer than the latest silent pass acquits the streak without
// waiting for the prober to come back around; return traffic older than the
// silence does not, because the silence is the newer evidence.
func TestProbeSilenceStreakReceiveAcquittal(t *testing.T) {
	client := &multiClientChannel{settings: DefaultMultiClientSettings()}

	// a receive OLDER than the silence must not acquit
	client.stateLock.Lock()
	client.lastReceiveAckTime = time.Now().Add(-time.Minute)
	client.stateLock.Unlock()
	client.recordProbeSilence()
	client.recordProbeSilence()
	if got := client.probeSilentStreak(); got != 2 {
		t.Errorf("streak with a stale receive = %d, want 2: old return traffic does not outrank new silence", got)
	}

	// a receive NEWER than the silence acquits, durably. The sleep is not
	// timing slack: equal timestamps deliberately keep the streak (silence
	// wins ties), and the windows wall clock ticks coarsely enough that
	// back-to-back stamps land on one tick. Real return traffic arrives
	// seconds after a probe pass, never on its completion tick.
	time.Sleep(20 * time.Millisecond)
	client.stateLock.Lock()
	client.lastReceiveAckTime = time.Now()
	client.stateLock.Unlock()
	if got := client.probeSilentStreak(); got != 0 {
		t.Errorf("streak after fresh return traffic = %d, want 0", got)
	}
	if got := client.probeSilentStreak(); got != 0 {
		t.Errorf("streak on re-read = %d, want 0: the acquittal must persist", got)
	}

	// and silence recorded after the acquittal counts again from zero
	client.recordProbeSilence()
	if got := client.probeSilentStreak(); got != 1 {
		t.Errorf("streak after new silence = %d, want 1", got)
	}
}

// The streak must actually be consulted at the resize warning site with the
// right shape, or the whole signal does nothing. Unit isolation of the resize
// pass is impractical, so pin the call site the way TestResizeWarnsOnDialStarved
// does. The ordering assertion is load-bearing: the silent branch must come
// AFTER the quarantine branch, or a quarantined exit that is also probe-silent
// skips the bench-time migration hand-off its flows depend on.
func TestResizeWarnsOnProbeSilence(t *testing.T) {
	source, err := readSource("ip_remote_multi_client.go")
	if err != nil {
		t.Fatal(err)
	}
	body, ok := functionBody(source, "func (self *multiClientWindow) resize()")
	if !ok {
		t.Fatal("could not find resize")
	}
	collapsed := strings.Join(strings.Fields(body), " ")

	if !strings.Contains(collapsed, "silenceStreak <= client.probeSilentStreak() && 1 < len(clientStats)") {
		t.Error("resize does not gate the silence warning on the streak AND on having somewhere else to go; a probe-silent corpse keeps attracting new flows, or the sole exit warns itself into a dead end")
	}
	if !strings.Contains(collapsed,
		"previousCause, causeChanged := client.setWarning(true, warnSilent) "+
			"self.logWarnTransition(client, previousCause, causeChanged, stats) "+
			"warnClient(client, stats)") {
		t.Error("the silence branch must warn (setWarning(true, warnSilent) + warnClient) so the size math backfills a replacement; keepClient would leave the corpse counted as capacity")
	}
	quarantineAt := strings.Index(collapsed, "client.isQuarantined()")
	silentAt := strings.Index(collapsed, "client.setWarning(true, warnSilent)")
	if quarantineAt == -1 || silentAt == -1 || silentAt < quarantineAt {
		t.Error("the silence branch must come after the quarantine branch, or a quarantined probe-silent exit skips the bench-time migration hand-off")
	}

	// the log grammar and the developer screen both read the cause string
	if got := warnSilent.String(); got != "silent" {
		t.Errorf("warnSilent.String() = %q, want \"silent\"", got)
	}
	// and the compensation exists in the field, where the corpses are
	if got := DefaultMultiClientSettings().ProbeSilenceWarnStreak; got != 2 {
		t.Errorf("default ProbeSilenceWarnStreak = %d, want 2", got)
	}
}

// A pass without an answer is a strike only if the exit's carrier delivered for
// the whole of it: in one run of reads from before the first question until
// after it. A carrier that records no reads leaves it to the other exits' return
// traffic.
func TestProbeSilenceCountsOnlyWhileTheCarrierDelivers(t *testing.T) {
	const passTimeout = 4 * time.Second
	carrier := NewSendGatewayTransport()
	up := func(routeManager *RouteManager) {
		routeManager.UpdateTransport(carrier, []Route{make(chan []byte)})
	}
	read := func(parent *RemoteUserNatMultiClient, routeManager *RouteManager) {
		routeManager.noteCarrierReceive()
	}
	otherExit := func(parent *RemoteUserNatMultiClient, routeManager *RouteManager) {
		parent.stampUplinkIngress()
	}
	nothing := func(parent *RemoteUserNatMultiClient, routeManager *RouteManager) {}
	for _, c := range []struct {
		name string
		// whether the carrier records its reads, as a platform transport does
		recordsReads bool
		// how long nothing arrives before each pass
		quiet time.Duration
		// runs halfway into each pass
		during func(parent *RemoteUserNatMultiClient, routeManager *RouteManager)
		want   int
	}{
		{name: "the carrier reads on", recordsReads: true, quiet: time.Second, during: read, want: 2},
		{name: "nothing arrives", recordsReads: true, quiet: time.Second, during: nothing},
		{
			name:         "another exit's traffic returns and the carrier reads nothing",
			recordsReads: true,
			quiet:        time.Second,
			during:       otherExit,
		},
		{
			name:         "the carrier stays registered, dead, and reads again during the pass",
			recordsReads: true,
			quiet:        DefaultMultiClientSettings().CarrierReceiveRunBreak + time.Second,
			during:       read,
		},
		{
			name:         "the carrier is re-dialed during the pass and reads",
			recordsReads: true,
			quiet:        time.Second,
			during: func(parent *RemoteUserNatMultiClient, routeManager *RouteManager) {
				routeManager.RemoveTransport(carrier)
				up(routeManager)
				routeManager.noteCarrierReceive()
			},
		},
		{
			name:         "the carrier reads and then goes down",
			recordsReads: true,
			quiet:        time.Second,
			during: func(parent *RemoteUserNatMultiClient, routeManager *RouteManager) {
				routeManager.noteCarrierReceive()
				routeManager.RemoveTransport(carrier)
				time.AfterFunc(passTimeout, func() { up(routeManager) })
			},
		},
		{name: "a carrier without a record, another exit's traffic returns", quiet: time.Second, during: otherExit, want: 2},
		{name: "a carrier without a record, nothing arrives", quiet: time.Second, during: nothing},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, client, _ := probeTestParent(t)
				routeManager := NewRouteManager(t.Context(), "probe-silence-test")
				routeManager.carrierReceiveRunBreak = parent.settings.CarrierReceiveRunBreak
				client.client = &Client{settings: DefaultClientSettings(), routeManager: routeManager}
				client.uplinkLastIngressFunc = parent.uplinkLastIngress
				up(routeManager)
				time.Sleep(time.Second)
				if c.recordsReads {
					routeManager.noteCarrierReceive()
				}
				parent.stampUplinkIngress()

				for range 2 {
					time.Sleep(c.quiet)
					halfway := time.AfterFunc(passTimeout/2, func() { c.during(parent, routeManager) })
					result := parent.probeExit(client, []probeTarget{probeTestTarget()}, passTimeout, 0)
					halfway.Stop()
					if result.Sent != 1 || result.Answered != 0 {
						t.Fatalf("the pass had %d of %d questions answered, want 0 of 1", result.Answered, result.Sent)
					}
					time.Sleep(passTimeout)
				}
				if got := client.probeSilentStreak(); got != c.want {
					t.Errorf("streak after two silent passes = %d, want %d", got, c.want)
				}
			})
		})
	}
}

// The round trip of the wake tests' device link.
const probeSilenceTestRtt = 200 * time.Millisecond

// How long two stages of one pass take with every question unanswered, and a
// little more.
func probeSilenceTestPass() time.Duration {
	return 2*DefaultMultiClientSettings().ProbeTimeout + time.Second
}

// The app's window of three idle exits, whose providers answer qualification
// probes, over link with the platform's heartbeats. A fourth provider is there
// for any exit the window replaces. ackTimeout is the lifetime of an
// unacknowledged send, and warmAckTimeout the one while the link delivers.
func probeSilenceTestHarness(
	t *testing.T,
	link *reraceDeviceLink,
	holdB *reraceProviderHold,
	ackTimeout time.Duration,
	warmAckTimeout time.Duration,
) *reraceHarness {
	t.Helper()
	link.heartbeatInterval = carrierHeartbeatTestInterval
	harness := newReraceHarnessWithLink(t, []reraceExitSpec{
		{name: "a", clientSettings: linkOutageTestAppGapTimeouts, answerProbes: true},
		{name: "b", clientSettings: linkOutageTestAppGapTimeouts, answerProbes: true, providerHold: holdB},
		{name: "c", clientSettings: linkOutageTestAppGapTimeouts, answerProbes: true},
	}, exitStallWindowSettings(3, func(settings *MultiClientSettings) {
		settings.AckTimeout = ackTimeout
		settings.WarmAckTimeout = warmAckTimeout
		settings.ProviderProbe = true
	}), nil, link)
	harness.addExit(reraceExitSpec{name: "d", clientSettings: linkOutageTestAppGapTimeouts, answerProbes: true})
	// the passes at the window's start, and their answers
	harness.sleep(2 * probeSilenceTestPass())
	return harness
}

// The root cause: the device wakes twice in a short time, and each time the
// app asks every exit while the link is down. Both passes were counted against
// every exit, so the next resize pass warned the whole window, and it made new
// exits in place of ones that nothing was wrong with. The window keeps its
// exits, and none of them is warned.
func TestWakeProbesWhileTheDeviceLinkIsDownKeepTheWindow(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(link *reraceDeviceLink, down bool)
	}{
		{name: "the carriers are gone", set: func(link *reraceDeviceLink, down bool) { link.setRoutesDown(down) }},
		{name: "the carriers stay registered", set: func(link *reraceDeviceLink, down bool) { link.setBlackout(down) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				link := newReraceDeviceLink(probeSilenceTestRtt)
				harness := probeSilenceTestHarness(t, link, nil, linkOutageTestAckTimeout, linkOutageTestWarmAckTimeout)
				channels := linkOutageTestChannels(harness)
				for name, channel := range channels {
					if channel == nil || channel.isWarning() || channel.probeSilentStreak() != 0 {
						t.Fatalf("exit %s is not healthy before the link goes down", name)
					}
				}
				check := func(when string) {
					for name, channel := range channels {
						if got := channel.probeSilentStreak(); got != 0 {
							t.Errorf("%s, exit %s has %d silent passes, want none: the link was down", when, name, got)
						}
						if channel.isWarning() {
							t.Errorf("%s, exit %s is warned", when, name)
						}
						if exitStallChannel(harness, name) != channel {
							t.Errorf("%s, exit %s left the window", when, name)
						}
					}
				}

				c.set(link, true)
				for wake := range 2 {
					if scheduled := harness.multiClient.ProbeAllExits(); scheduled != len(channels) {
						t.Fatalf("wake %d asks %d exits, want %d", wake+1, scheduled, len(channels))
					}
					harness.sleep(probeSilenceTestPass())
				}
				// the next resize pass
				harness.sleep(DefaultMultiClientSettings().WindowResizeTimeout)
				check("with the link down")

				c.set(link, false)
				harness.sleep(2 * DefaultMultiClientSettings().WindowResizeTimeout)
				check("with the link back")
				if exitStallChannel(harness, "d") != nil {
					t.Error("the window made a new exit after an outage of the device's own link")
				}
			})
		})
	}
}

// A provider that is gone on a working link is still warned after two passes,
// by the heartbeats alone when no other exit is asked, and the window replaces
// it.
func TestProbeSilenceOfAGoneProviderOnAWorkingLinkIsWarned(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		t.Cleanup(func() { hold.set(false) })
		// the questions themselves go unacknowledged too: a lifetime past the
		// test's end leaves the exit to the passes
		harness := probeSilenceTestHarness(t, newReraceDeviceLink(probeSilenceTestRtt), hold, 10*time.Minute, 10*time.Minute)
		b := exitStallChannel(harness, "b")
		if b == nil || b.isWarning() {
			t.Fatal("exit b is not healthy before its provider goes")
		}

		hold.set(true)
		streak := DefaultMultiClientSettings().ProbeSilenceWarnStreak
		for range streak {
			result := harness.multiClient.probeProviderPass(b, nil)
			if result.Sent == 0 || result.Answered != 0 {
				t.Fatalf("the pass had %d of %d questions answered, want none of some", result.Answered, result.Sent)
			}
		}
		if got := b.probeSilentStreak(); got != streak {
			t.Fatalf("streak after %d silent passes = %d", streak, got)
		}
		harness.sleep(DefaultMultiClientSettings().WindowResizeTimeout)
		if !b.isWarning() && !b.IsDone() {
			t.Error("an exit whose provider is gone is not warned")
		}
		for _, name := range []string{"a", "c"} {
			if channel := exitStallChannel(harness, name); channel == nil || channel.isWarning() {
				t.Errorf("exit %s, whose provider answers, is warned or gone", name)
			}
		}
	})
}

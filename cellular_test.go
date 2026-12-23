package connect

// cellular_test.go -- the cellular suite: the client's timeouts, fallbacks
// and stall rules over a real slow cell connection, so that none of them
// regresses again (owner, 2026-12-11: "We should have tests for those cases
// that represent a real slow cell connection, so that the timeouts don't
// regress"). Every TestCellular test runs the real client path in process, in
// synctest time, over the deterministic link of cellular_link_model_test.go,
// on the poor LTE and the very poor profiles, and asserts one invariant that
// broke in the field (cellular-1210):
//
//   - a window's exits ride out a 9 s fade and a handover's 14 s no-route
//     outage: no channel ends and no flow is reset, while a provider that is
//     gone on a link that delivers still leaves at the short bound
//     (TestCellularExitsRideOutAFade, TestCellularExitsRideOutANoRouteOutage,
//     TestCellularGoneProviderLeavesAtTheShortBound);
//   - no provider is blamed or cooled off when the device's own carrier
//     registered late (TestCellularLateCarrierBlamesNoProvider);
//   - after a handover the OS reports, the flow is back within a bound
//     (TestCellularHandoverRecoversWithinItsBudget), and so is a provider's
//     Pack the outage lost, though too few Packs follow it to prove the gap
//     (TestCellularHandoverRecoversAProviderPackTheOutageLost);
//   - a radio that slept wakes without a verdict against any exit
//     (TestCellularSleepingRadioWakesWithoutAVerdict);
//   - time to connect and to the first byte stay within their budgets
//     (TestCellularTimeToConnectAndFirstByteWithinBudget,
//     TestCellularPlatformTransportConnectsWithinBudget);
//   - with udp blocked, h1 alone connects without extra delay
//     (TestCellularUdpBlockedH1ConnectsWithoutExtraDelay);
//   - a refused dial (429 with Retry-After, as a carrier NAT's shared
//     address meets the platform's admission limit) is a wait, not a stall
//     (TestCellularRefusedDialWaitsItsRetryAfter);
//   - a steady slow link raises no "Poor signal", and a real deep queue does
//     (TestCellularSteadySlowDownloadRaisesNoPoorSignal,
//     TestCellularDeepRadioQueueRaisesPoorSignal);
//   - an upload's return stream moves past every loss, however many
//     acknowledgements passed the hole (TestCellularUploadReturnMovesPastEveryLoss).
//
// The window cases are here, the platform transport's in
// cellular_transport_test.go, the delay signal's in cellular_delay_test.go and
// the upload's in cellular_upload_test.go.
//
// A change to a client timeout, fallback or stall rule must pass this suite
// (CODESTYLE.md, Tests). A case for a rule still in flight is added with its
// fix: see the pending section at the end of this file.

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The seeds every case runs, each a different draw of the same link. Fixed,
// and a seed's draws are keyed by what each packet is and the train it leaves
// in, so every run of a case meets the same losses for the same packets in the
// same trains, in whatever order the bubble's goroutines run
// (cellular_link_model_test.go, Determinism).
var cellularSeeds = []uint64{1, 2}

// The app windows' exit timers (sdk app_window_exit_timers.go): connect's
// full bounds, and the apps' short ones while the link delivers.
func cellularAppWindowSettings(exitCount int) func(*MultiClientSettings) {
	return exitStallWindowSettings(exitCount, func(settings *MultiClientSettings) {
		settings.AckTimeout = linkOutageTestAckTimeout
		settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
	})
}

// A rerace harness whose window clients reach their providers over a
// cellular link of the profile and seed. Call inside the bubble.
func newCellularWindowHarness(
	t *testing.T,
	profile cellularLinkProfile,
	seed uint64,
	specs []reraceExitSpec,
	configure func(*MultiClientSettings),
) (*reraceHarness, *cellularFrameLink) {
	t.Helper()
	link := newCellularFrameLink(newCellularLink(t.Context(), profile, seed))
	harness := newReraceHarnessWithLink(t, specs, configure, nil, link.reraceDeviceLink)
	return harness, link
}

// The three exits of an app window: the flows land on "a", the best rank;
// "b" and "c" are idle siblings.
func cellularThreeExits() []reraceExitSpec {
	return []reraceExitSpec{
		{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts},
		{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		{name: "c", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
	}
}

// How long one exchange through the link may take on the profile: a few
// round trips at the far edge of the jitter, and the retransmission timeout
// of one lost segment each way.
func cellularExchangeBound(profile cellularLinkProfile) time.Duration {
	return 3*(profile.rtt+profile.rttJitter) + 2*profile.retransmitTimeout()
}

// Sends one data segment of the flow and waits for the provider's echo,
// which lands with the exit's head ack for the segment. Returns when it
// landed.
func cellularEcho(t *testing.T, harness *reraceHarness, profile cellularLinkProfile, path *IpPath, offset uint32, payload []byte) time.Time {
	t.Helper()
	echoes := linkOutageTestEchoCount(harness, path)
	harness.send(reraceSegment(path, offset, payload))
	bound := cellularExchangeBound(profile)
	deadline := time.Now().Add(bound)
	for linkOutageTestEchoCount(harness, path) == echoes {
		if deadline.Before(time.Now()) {
			t.Fatalf("%s: no echo of the segment within %s", profile.name, bound)
		}
		harness.sleep(10 * time.Millisecond)
	}
	delivered := []reraceAppPacket{}
	for _, packet := range harness.delivered(path) {
		if parsed, err := ParseIpPath(packet.packet); err == nil && !parsed.Syn && !parsed.Rst {
			delivered = append(delivered, packet)
		}
	}
	return delivered[echoes].at
}

// Connects a tcp flow on the best-ranked exit "a" and echoes its first
// segment: the flow, its channel, and when the exit's head last advanced.
func cellularFlowOnA(t *testing.T, harness *reraceHarness, profile cellularLinkProfile, sourcePort int) (*IpPath, *multiClientChannel, time.Time) {
	t.Helper()
	tcp := exitStallFlow(1, sourcePort, 443)
	if _, _, ok := harness.connect(tcp); !ok {
		t.Fatalf("%s: the tcp flow never connected", profile.name)
	}
	a := harness.channel("a")
	if harness.boundTo(tcp) != a {
		t.Fatalf("%s: the flow is on %s, want the best-ranked exit", profile.name, exitStallName(harness, harness.boundTo(tcp)))
	}
	return tcp, a, cellularEcho(t, harness, profile, tcp, 0, []byte("first"))
}

// Leaves one segment of the flow outstanding as the device's outage begins:
// the segment goes out a round trip after the head last advanced, and the
// outage begins a quarter round trip later, with the segment still on the
// air.
func cellularSegmentIntoOutage(harness *reraceHarness, profile cellularLinkProfile, tcp *IpPath, start time.Time, beginOutage func()) {
	harness.sleep(time.Until(start.Add(profile.rtt)))
	harness.send(reraceSegment(tcp, uint32(len("first")), []byte("second")))
	harness.sleep(profile.rtt / 4)
	beginOutage()
}

// A fade: the device's link loses everything both ways for 9 s, and every
// route stays registered, so no carrier, route or network change tells the
// client. The flow's outstanding segment crosses only once tcp sends it again
// after the fade. The app windows' former 12 s send-ack lifetime ended the
// exit's channel first, with the reset of every tcp flow on it
// (cellular-1210 §2.3); the window gives an exit that nothing shows is silent
// on its own its full 30 s, and the exit carries the flow on.
func TestCellularExitsRideOutAFade(t *testing.T) {
	for _, profile := range cellularProfiles() {
		for _, seed := range cellularSeeds {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				harness, link := newCellularWindowHarness(t, profile, seed, cellularThreeExits(), cellularAppWindowSettings(3))
				t.Cleanup(func() { link.setBlackout(false) })
				before := linkOutageTestChannels(harness)
				tcp, a, start := cellularFlowOnA(t, harness, profile, 44001)
				cellularSegmentIntoOutage(harness, profile, tcp, start, func() { link.setBlackout(true) })
				harness.sleep(9 * time.Second)
				link.setBlackout(false)
				harness.sleep(time.Until(start.Add(45 * time.Second)))
				linkOutageTestAssertSurvived(t, harness, before, tcp, a, fmt.Sprintf("a 9 s fade on %s, seed %d", profile.name, seed))
			})
		}
	}
}

// A handover's re-dial: every window client's connection ends and its route
// set is empty for 14 s. The former 12 s lifetime counted the outage against
// the exit and ended its channel before the carrier was back; the window does
// not count the time its own carrier is down, and the exit carries the flow
// on once the Transfer resends what the ended connection lost.
func TestCellularExitsRideOutANoRouteOutage(t *testing.T) {
	for _, profile := range cellularProfiles() {
		for _, seed := range cellularSeeds {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				harness, link := newCellularWindowHarness(t, profile, seed, cellularThreeExits(), cellularAppWindowSettings(3))
				t.Cleanup(func() { link.setRoutesDown(false) })
				before := linkOutageTestChannels(harness)
				tcp, a, start := cellularFlowOnA(t, harness, profile, 44002)
				cellularSegmentIntoOutage(harness, profile, tcp, start, func() { link.setRoutesDown(true) })
				for _, channel := range before {
					if channel.hasActiveTransport() {
						t.Fatalf("%s: the outage left a window client a route", profile.name)
					}
				}
				harness.sleep(14 * time.Second)
				link.setRoutesDown(false)
				harness.sleep(time.Until(start.Add(50 * time.Second)))
				linkOutageTestAssertSurvived(t, harness, before, tcp, a, fmt.Sprintf("a 14 s outage with no route on %s, seed %d", profile.name, seed))
			})
		}
	}
}

// The fast drop is kept on a cellular link: a provider that is gone while
// the device's link delivers leaves at the apps' short 12 s lifetime. The
// exit takes every packet from the hold on and acknowledges none, while a
// sibling returns the app's keepalives, so the tunnel receives throughout. The
// exit is still in its window a second before the bound, and is gone, with
// the reset its tcp flow needs to reconnect elsewhere, within a round trip
// after it.
func TestCellularGoneProviderLeavesAtTheShortBound(t *testing.T) {
	for _, profile := range cellularProfiles() {
		for _, seed := range cellularSeeds {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				harness, _ := newCellularWindowHarness(t, profile, seed, []reraceExitSpec{
					{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
				}, cellularAppWindowSettings(2))
				b := harness.channel("b")
				keepalive := exitStallKeepalivePath()
				harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
				harness.sleep(cellularExchangeBound(profile))
				if harness.boundTo(keepalive) != b || len(harness.delivered(keepalive)) == 0 {
					t.Fatalf("%s: the keepalive flow is not answered through the sibling", profile.name)
				}

				hold := newReraceProviderHold()
				harness.addExit(reraceExitSpec{name: "a", tier: 0, providerHold: hold, clientSettings: linkOutageTestAppGapTimeouts})
				t.Cleanup(func() { hold.set(false) })
				harness.waitForExits(2)
				a := harness.channel("a")
				tcp := exitStallFlow(1, 45001, 443)
				if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
					t.Fatalf("%s: the tcp flow did not connect through the best-ranked exit", profile.name)
				}

				// the exit takes every packet from here and acknowledges none
				hold.set(true)
				holdStart := time.Now()
				offset := uint32(0)
				for time.Since(holdStart) < linkOutageTestWarmAckTimeout-time.Second {
					harness.send(reraceSegment(tcp, offset, []byte("segment")))
					offset += uint32(len("segment"))
					harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
					harness.sleep(500 * time.Millisecond)
				}
				if exitStallChannel(harness, "a") != a {
					_, err := a.WindowStats()
					t.Fatalf("%s: the exit left %s after it stopped acking, before the 12 s lifetime: %v", profile.name, time.Since(holdStart), err)
				}
				bound := linkOutageTestWarmAckTimeout + profile.rtt + profile.rttJitter
				for time.Since(holdStart) < bound {
					harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
					harness.sleep(100 * time.Millisecond)
				}
				if exitStallChannel(harness, "a") != nil {
					t.Fatalf("%s: the exit was still in its window %s after it stopped acking, while the tunnel received", profile.name, time.Since(holdStart))
				}
				if exitStallChannel(harness, "b") != b {
					t.Errorf("%s: the healthy sibling left its window", profile.name)
				}
				if !exitStallResetDelivered(harness, tcp) {
					t.Errorf("%s: the app got no reset for the tcp flow of the gone exit", profile.name)
				}
			})
		}
	}
}

// A window over a healthy exit is offered one whose provider answers
// nothing, and whose candidates' carriers register registerDelay after they
// are built, as a phone's do when the dial over a slow link or the carrier
// budget holds them. The window evaluates it for a minute, past the first
// candidate's 30 s ping deadline.
func cellularLateCarrierEvaluate(t *testing.T, profile cellularLinkProfile, seed uint64, registerDelay time.Duration) (*reraceHarness, *reraceExit) {
	t.Helper()
	harness, _ := newCellularWindowHarness(t, profile, seed, []reraceExitSpec{{name: "healthy", tier: 3}}, exitStallWindowSettings(2, nil))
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
		t.Fatalf("%s: the window never evaluated the exit", profile.name)
	}
	return harness, silent
}

// The device's own carrier registered late: 25 s into the candidate's 30 s
// ping budget, as a dial over a very poor link does. The provider had 5 s of
// a carrier, which crossed the link at the profile's round trip, and the
// unanswered ping is the device's failure, not the provider's: nothing is
// cooled off, and the log names the late carrier (cellular-1210 §2.2). A
// carrier up for 25 s of the budget still gives a silent provider its
// verdict.
func TestCellularLateCarrierBlamesNoProvider(t *testing.T) {
	for _, profile := range cellularProfiles() {
		for _, seed := range cellularSeeds {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				harness, silent := cellularLateCarrierEvaluate(t, profile, seed, 25*time.Second)
				if lateCarrierTestCooledOff(harness, silent) {
					t.Errorf("%s, seed %d: the provider was cooled off for an evaluation whose carrier registered 5 s before its deadline", profile.name, seed)
				}
				if lines := harness.log.linesWith("[multi]evaluation carrier registered late"); len(lines) == 0 {
					t.Errorf("%s, seed %d: the late carrier was not logged as a local failure", profile.name, seed)
				}
				if lines := harness.log.linesWith("[multi]evaluation ping timeout"); len(lines) != 0 {
					t.Errorf("%s, seed %d: the late carrier was logged as a provider timeout: %v", profile.name, seed, lines)
				}
			})
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				harness, silent := cellularLateCarrierEvaluate(t, profile, seed, 5*time.Second)
				if !lateCarrierTestCooledOff(harness, silent) {
					t.Errorf("%s, seed %d: a provider silent through a fair evaluation was not cooled off", profile.name, seed)
				}
			})
		}
	}
}

// The handover's re-dial before a carrier is back: the new network's attach
// and the h1 dial over the link, tcp, tls and the upgrade.
func cellularHandoverRedial(profile cellularLinkProfile) time.Duration {
	return 2*time.Second + 3*profile.rtt
}

// How long after its carrier is back the flow's next segment is answered,
// at most, after a handover the OS reports: the window's network change
// restarts the exit's timers and the Transfer's resend of what the ended
// connection lost, and the segment crosses behind it.
func cellularHandoverRecoveryBudget(profile cellularLinkProfile) time.Duration {
	return cellularExchangeBound(profile) + 2*time.Second
}

// A handover the OS reports: the old network's connections end as the device
// leaves it (NotifyNetworkChanged), the carriers re-dial on the new network,
// and the network change lands again as they are back, with the flow's
// segment that the ended connection lost still outstanding. The app's next
// segment is answered within the recovery budget, and the exit carries the
// flow on, with no channel ended and no reset.
func TestCellularHandoverRecoversWithinItsBudget(t *testing.T) {
	for _, profile := range cellularProfiles() {
		for _, seed := range cellularSeeds {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				harness, link := newCellularWindowHarness(t, profile, seed, cellularThreeExits(), cellularAppWindowSettings(3))
				t.Cleanup(func() { link.setRoutesDown(false) })
				before := linkOutageTestChannels(harness)
				tcp, a, start := cellularFlowOnA(t, harness, profile, 44003)
				cellularSegmentIntoOutage(harness, profile, tcp, start, func() {
					link.setRoutesDown(true)
					harness.multiClient.NotifyNetworkChanged()
				})
				harness.sleep(cellularHandoverRedial(profile))
				link.setRoutesDown(false)
				harness.multiClient.NotifyNetworkChanged()
				back := time.Now()
				offset := uint32(len("first") + len("second"))
				answered := cellularEcho(t, harness, profile, tcp, offset, []byte("third"))
				if recovery, budget := answered.Sub(back), cellularHandoverRecoveryBudget(profile); budget < recovery {
					t.Errorf("%s, seed %d: the flow's next segment was answered %s after the carriers were back, budget %s", profile.name, seed, recovery, budget)
				}
				harness.sleep(time.Until(back.Add(30 * time.Second)))
				linkOutageTestAssertSurvived(t, harness, before, tcp, a, fmt.Sprintf("a handover on %s, seed %d", profile.name, seed))
				if echoes := linkOutageTestEchoCount(harness, tcp); echoes != 3 {
					t.Errorf("%s, seed %d: %d of the flow's 3 echoes reached the app", profile.name, seed, echoes)
				}
			})
		}
	}
}

// The provider's writes of the Packs that carry payload, each passed on to
// the source client unchanged and in order: when the provider wrote the Pack,
// and when it wrote each resend of it. Safe for concurrent use.
type cellularProviderWrites struct {
	payload []byte

	stateLock sync.Mutex
	writes    []time.Time
	// closes and is replaced at every write
	changed chan struct{}
}

func newCellularProviderWrites(payload []byte) *cellularProviderWrites {
	return &cellularProviderWrites{
		payload: payload,
		changed: make(chan struct{}),
	}
}

// Implements reraceProviderRelay.
func (self *cellularProviderWrites) relay(ctx context.Context, provider <-chan []byte, source chan<- []byte) {
	for {
		select {
		case <-ctx.Done():
			return
		case frame := <-provider:
			if bytes.Contains(frame, self.payload) {
				func() {
					self.stateLock.Lock()
					defer self.stateLock.Unlock()
					self.writes = append(self.writes, time.Now())
					close(self.changed)
					self.changed = make(chan struct{})
				}()
			}
			select {
			case <-ctx.Done():
				MessagePoolReturn(frame)
				return
			case source <- frame:
			}
		}
	}
}

// The writes so far, and a channel that closes at the next one.
func (self *cellularProviderWrites) snapshot() ([]time.Time, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.writes), self.changed
}

// A handover loses a Pack the provider wrote toward the device, and every
// resend of it until the carriers are back, each resend a doubled wait after
// the last. The app's next segment is then answered with one Pack, too few
// later Packs to prove the gap by Transfer's three later deliveries
// (SendBufferSettings.SelectiveAckGapThreshold). The lost packet, and the
// answer behind it, still reach the app within the handover's recovery budget
// once the carriers are back: the device's network change tells the provider
// that it wrote the Pack toward the device's old path, so one later delivery
// proves the Pack lost (SendBufferSettings.PeerNetworkChangeGapThreshold).
// Before, the Pack waited out the provider's next resend, and the outage here
// ends just after a resend whose next is at least the budget away, or the
// longest resend interval away, the worst phase a handover can meet. The
// providers stand for other devices, so none of them hears the device's
// network change itself. The link draws no random loss, so the outage makes
// the only hole and every run meets the same exchange.
func TestCellularHandoverRecoversAProviderPackTheOutageLost(t *testing.T) {
	for _, base := range cellularProfiles() {
		profile := base.withoutRandomLoss()
		for _, seed := range cellularSeeds {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				payload := []byte("written into the outage")
				writes := newCellularProviderWrites(payload)
				specs := cellularThreeExits()
				for i := range specs {
					specs[i].providerSettings = func(settings *ClientSettings) {
						settings.SkipNetworkQualityListener = true
					}
				}
				specs[0].providerRelay = writes
				harness, link := newCellularWindowHarness(t, profile, seed, specs, cellularAppWindowSettings(3))
				t.Cleanup(func() { link.setRoutesDown(false) })
				before := linkOutageTestChannels(harness)
				tcp, a, _ := cellularFlowOnA(t, harness, profile, 44005)
				// the acknowledgements of the first exchange are in
				harness.sleep(cellularExchangeBound(profile))
				budget := cellularHandoverRecoveryBudget(profile)

				link.setRoutesDown(true)
				harness.multiClient.NotifyNetworkChanged()
				harness.inject("a", reraceTcpPacket(
					tcp.Reverse(),
					tcpFlagAck|tcpFlagPsh,
					reraceServerIsn+1,
					tcp.SequenceNumber+1+uint32(len("first")),
					payload,
				))
				// a resend after a wait of at least half the budget backs off
				// to at least the budget, or to the longest resend interval
				outageEnd := time.Now().Add(time.Minute)
				for {
					written, changed := writes.snapshot()
					if n := len(written); 2 <= n && budget/2 <= written[n-1].Sub(written[n-2]) {
						break
					}
					select {
					case <-changed:
					case <-time.After(time.Until(outageEnd)):
						t.Fatalf("%s, seed %d: the provider wrote the Pack %d times in a minute of outage", profile.name, seed, len(written))
					}
				}
				// the outage takes the resend just written, and then ends
				harness.sleep(time.Millisecond)
				link.setRoutesDown(false)
				harness.multiClient.NotifyNetworkChanged()
				back := time.Now()
				harness.send(reraceSegment(tcp, uint32(len("first")), []byte("second")))

				deadline := back.Add(time.Minute)
				var arrived time.Time
				for arrived.IsZero() {
					for _, packet := range harness.delivered(tcp) {
						if _, packetPayload, err := ParseIpPathWithPayload(packet.packet); err == nil && bytes.Equal(packetPayload, payload) {
							arrived = packet.at
						}
					}
					if arrived.IsZero() {
						if deadline.Before(time.Now()) {
							t.Fatalf("%s, seed %d: the provider's packet the outage lost never reached the app", profile.name, seed)
						}
						harness.sleep(10 * time.Millisecond)
					}
				}
				if recovery := arrived.Sub(back); budget < recovery {
					t.Errorf("%s, seed %d: the provider's packet the outage lost reached the app %s after the carriers were back, budget %s", profile.name, seed, recovery, budget)
				} else {
					t.Logf("%s, seed %d: the provider's packet the outage lost reached the app %s after the carriers were back, budget %s", profile.name, seed, recovery, budget)
				}
				harness.sleep(time.Until(back.Add(30 * time.Second)))
				linkOutageTestAssertSurvived(t, harness, before, tcp, a, fmt.Sprintf("a handover that lost a provider's Pack on %s, seed %d", profile.name, seed))
				if echoes := linkOutageTestEchoCount(harness, tcp); echoes != 3 {
					t.Errorf("%s, seed %d: %d of the flow's 3 provider packets reached the app", profile.name, seed, echoes)
				}
			})
		}
	}
}

// A radio that sleeps after 5 s idle wakes in 1-2 s for its next packet. A
// window left idle for two minutes keeps every exit and cools no provider
// off, though its idle traffic meets the wake-ups: its idle pings wait 40 s
// for an answer, which a wake-up delays by at most 2 s. A new flow whose SYN
// is the first packet after the radio fell asleep connects within the connect
// bound and the wake-up.
func TestCellularSleepingRadioWakesWithoutAVerdict(t *testing.T) {
	for _, base := range cellularProfiles() {
		profile := base.withRadioWake()
		for _, seed := range cellularSeeds {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				harness, link := newCellularWindowHarness(t, profile, seed, cellularThreeExits(), cellularAppWindowSettings(3))
				before := linkOutageTestChannels(harness)
				harness.sleep(2 * time.Minute)
				for _, name := range []string{"a", "b", "c"} {
					if exitStallChannel(harness, name) != before[name] {
						_, err := before[name].WindowStats()
						t.Errorf("%s, seed %d: exit %s left its window while idle: %v", profile.name, seed, name, err)
					}
					if lateCarrierTestCooledOff(harness, harness.exit(name)) {
						t.Errorf("%s, seed %d: exit %s's provider was cooled off while idle", profile.name, seed, name)
					}
				}
				radio := func() (time.Time, uint64) {
					link.model.stateLock.Lock()
					defer link.model.stateLock.Unlock()
					return link.model.radioActiveAt, link.model.wakeCount
				}
				if _, wakes := radio(); wakes < 2 {
					t.Errorf("%s, seed %d: the radio woke %d times in two idle minutes, so it never slept", profile.name, seed, wakes)
				}
				// the SYN is the first packet after the radio fell asleep
				for {
					activeAt, _ := radio()
					if profile.wakeIdle < time.Since(activeAt) {
						break
					}
					harness.sleep(100 * time.Millisecond)
				}
				_, wakesBefore := radio()
				tcp := exitStallFlow(1, 44004, 443)
				_, elapsed, ok := harness.connect(tcp)
				if bound := cellularExchangeBound(profile) + profile.wakeMax; !ok || bound < elapsed {
					t.Errorf("%s, seed %d: a new flow after the idle connected %t after %s, want within %s", profile.name, seed, ok, elapsed, bound)
				}
				if _, wakes := radio(); wakes == wakesBefore {
					t.Errorf("%s, seed %d: the new flow's SYN found the radio awake", profile.name, seed)
				}
			})
		}
	}
}

// The budgets of a window's time to connect and to the first byte over a
// link: their medians over cellularBudgetSeeds and their limits on each seed.
type cellularFirstByteBudget struct {
	profile         cellularLinkProfile
	connectMedian   time.Duration
	connectLimit    time.Duration
	firstByteMedian time.Duration
	firstByteLimit  time.Duration
}

// Measured on 2026-12-11 over 60 seeds: on poor LTE, time to connect a
// median 0.83 s (p95 1.3 s, at most 1.8 s) and to the first byte a median
// 1.9 s (p95 2.9 s, at most 5.5 s); on very poor, a median 2.1 s (p95 6.1 s,
// at most 10 s) and 5.5 s (p95 11 s, at most 12.2 s). On very poor the median
// of 16 seeds then strayed by a second from run to run, as the order of a
// window's frames moved their draws. Since a frame's draws are keyed by what
// it carries (2026-12-12), the very poor median of the 16 seeds over 20 runs
// is 3.05-3.08 s to connect and 5.7-6.2 s to the first byte, which the
// frames' order still moves by moving their arrivals. Each median budget is
// about 1.5 to 2 times its measure, and each limit about twice the worst
// seed's.
func cellularFirstByteBudgets() []cellularFirstByteBudget {
	return []cellularFirstByteBudget{
		{
			profile:         cellularPoorLte(),
			connectMedian:   1500 * time.Millisecond,
			connectLimit:    5 * time.Second,
			firstByteMedian: 3500 * time.Millisecond,
			firstByteLimit:  12 * time.Second,
		},
		{
			profile:         cellularVeryPoor(),
			connectMedian:   5 * time.Second,
			connectLimit:    20 * time.Second,
			firstByteMedian: 10 * time.Second,
			firstByteLimit:  25 * time.Second,
		},
	}
}

// A window starts on a device whose link to the platform is cellular: its
// clients' frames cross the link as their h1 streams do
// (cellularLink.relayFrames), and their contract requests and grants cross
// it on the api's open connection (cellularLink.controlRoundTrip), while the
// provider sits on a good link 150 ms from its resident
// (fresh_route_first_exchange_test.go). Its time to connect, until its first
// provider is active, and to the first byte, the first flow's response from
// the window's start, are within the link's budgets, as the median of the
// seeds and on each seed. The platform transport's own dial comes before
// both (TestCellularPlatformTransportConnectsWithinBudget).
func TestCellularTimeToConnectAndFirstByteWithinBudget(t *testing.T) {
	for _, budget := range cellularFirstByteBudgets() {
		connects := []time.Duration{}
		firstBytes := []time.Duration{}
		for _, seed := range cellularBudgetSeeds {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				link := newCellularLink(t.Context(), budget.profile, seed)
				result := runFreshRouteFirstExchange(t, freshRouteSettings{
					providerControlDelay: 300 * time.Millisecond,
					windowLink:           link.relayFrames,
					windowControl:        link.controlRoundTrip,
					budget:               budget.firstByteLimit,
				})
				firstByte := result.admission + result.exchange
				if !result.answered || budget.connectLimit < result.admission || budget.firstByteLimit < firstByte {
					t.Errorf("%s, seed %d: connected in %s, limit %s, and the first byte answered %t in %s, limit %s", budget.profile.name, seed, result.admission, budget.connectLimit, result.answered, firstByte, budget.firstByteLimit)
				}
				connects = append(connects, result.admission)
				firstBytes = append(firstBytes, firstByte)
			})
		}
		connect := cellularMedian(connects)
		firstByte := cellularMedian(firstBytes)
		if budget.connectMedian < connect || budget.firstByteMedian < firstByte {
			t.Errorf("%s: connected in a median %s, budget %s, and the first byte in a median %s, budget %s", budget.profile.name, connect, budget.connectMedian, firstByte, budget.firstByteMedian)
		}
		t.Logf("%s: connected in a median %s, at most %s; first byte in a median %s, at most %s", budget.profile.name, connect, slices.Max(connects), firstByte, slices.Max(firstBytes))
	}
}

// Pending: the cases of the cellular-1210 fixes that landed on main
// alongside this suite, each to be added here as a TestCellular test over
// the profiles above. A fix still in flight adds its case in the change that
// lands it on main, and none before:
//
//   - h3 start timing and refusal holds (connect b436d104): with udp fine,
//     an Auto transport on a slow link starts no QUIC dial while its first
//     h1 dial is inside its budget, no lower mode carries a message once h1
//     is back (code-suspects §2.5), and a dial that waits out a refusal reads
//     PlatformTransportStateRefused (§2.7);
//   - a very poor link's long download keeps its exit (connect 27a043e6): no
//     removal with reason=send while the acknowledgements advance (repro.md
//     §4.4);
//   - a silent NAT rebind the OS never reports (connect ced2aa7c, 66c20149):
//     the transport replaces its connection before the window's verdict
//     removes the exit and resets its flows, and heartbeat evidence holds the
//     exit meanwhile (repro.md §4.2, cellularLink.rebind). The link model
//     first needs the platform's heartbeats and the carrier's reads
//     (RouteManager.noteCarrierReceive): without them no carrier here is
//     ever silent;
//
// Landed on the server (fc3d38534): an app's start behind a carrier NAT's
// shared address meets no 429 from the platform's control limits
// (code-suspects §2.8). Its scenario is the server's
// TestRouteHttpPostQuantumStartsOfFifteenPhonesBehindOneAddressAreNotRefused
// (nginx/route_http_shared_address_test.go); the device's side of a refusal
// is TestCellularRefusedDialWaitsItsRetryAfter.

// On a slow cell link every exit stays silent for longer than a second connect
// waits (cellularFirstByteBudgets), so a client that did not ask for one keeps
// its site's exit and its tunnel's 2 s stagger. Only a host on a data center's
// link sets the waits.
func TestCellularDefaultsSendNoSecondConnectThroughAnotherExit(t *testing.T) {
	if wait := DefaultMultiClientSettings().SecondConnectWait; wait != 0 {
		t.Errorf("a silent exit loses the site's next connect after %s by default", wait)
	}
	if settings := DefaultTunSettings(); settings.SecondConnectWait != 0 || settings.DialRaceTimeout < 2*time.Second {
		t.Errorf("a tunnel's second connect leaves %s after the first packet and %s after the dial by default, want the 2 s stagger alone",
			settings.SecondConnectWait, settings.DialRaceTimeout)
	}
}

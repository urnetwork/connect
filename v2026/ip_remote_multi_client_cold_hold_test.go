// The cold hold (see ip_remote_multi_client_cold_hold.go). The composed tests
// run a real multi client over in-process providers in a synctest bubble,
// shaped as a Pro hosted device's: a strict 5/5/5 quality window and a fixed
// speed window of one, with spares. The host's record of user traffic is the
// test's; the device sends nothing unless a test sends for it.
//
// Each window client the device builds is, on the platform, a registration
// plus an opening contract on each of its send sequences and the provider's
// return contracts: on Main on 2026-12-17 about three contracts in a window
// client's first two and a half minutes. These tests count the window clients
// a device mints and builds; the contracts follow them.
package connect

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The host's record of user traffic on the device, as the proxy service keeps
// it: false until the device's first relayed byte, then true for good.
type coldHoldTestHost struct {
	carried atomic.Bool
}

func (self *coldHoldTestHost) userTrafficCarried() bool {
	return self.carried.Load()
}

// The device's first user traffic, as the host records and signals it.
func (self *coldHoldTestHost) firstTraffic(h *reraceHarness) {
	self.carried.Store(true)
	h.multiClient.NoteUserActivity()
}

// The rerace generator with the discovery demand counts, whose providers the
// speed window draws as well as the quality window: the rerace providers rank
// for the quality window alone. Optionally holds the first client build for
// firstClientDelay, as a lead candidate whose evaluation is slow.
type coldHoldTestGenerator struct {
	*discoveryDemandTestGenerator
	firstClientDelay time.Duration
	clientBuilds     atomic.Int32
}

func newColdHoldTestGenerator(rerace *reraceGenerator) *coldHoldTestGenerator {
	return &coldHoldTestGenerator{
		discoveryDemandTestGenerator: &discoveryDemandTestGenerator{
			reraceGenerator:  rerace,
			retired:          map[Id]int{},
			emptyEntered:     make(chan struct{}),
			emptyRelease:     make(chan struct{}),
			availableEntered: make(chan struct{}),
			availableRelease: make(chan struct{}),
		},
	}
}

func (self *coldHoldTestGenerator) NextDestinations(count int, exclude []MultiHopId, rank string) (map[MultiHopId]DestinationStats, error) {
	return self.discoveryDemandTestGenerator.NextDestinations(count, exclude, WindowTypeQuality.RankMode())
}

func (self *coldHoldTestGenerator) NextDestinationsWithIpFamily(count int, exclude []MultiHopId, rank string, family IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	return self.discoveryDemandTestGenerator.NextDestinationsWithIpFamily(count, exclude, WindowTypeQuality.RankMode(), family)
}

func (self *coldHoldTestGenerator) NextDestinationsWithIpFamilyContext(ctx context.Context, count int, exclude []MultiHopId, rank string, family IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	return self.discoveryDemandTestGenerator.NextDestinationsWithIpFamilyContext(ctx, count, exclude, WindowTypeQuality.RankMode(), family)
}

func (self *coldHoldTestGenerator) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, settings *ClientSettings) (*Client, error) {
	if self.clientBuilds.Add(1) == 1 && 0 < self.firstClientDelay {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(self.firstClientDelay):
		}
	}
	return self.discoveryDemandTestGenerator.NewClient(ctx, args, settings)
}

// A hosted Pro device's windows over seven providers: a strict 5/5/5 quality
// window and a speed window of one. A nil host keeps no record of user
// traffic, as an app does. The harness returns at once, before any window
// formed; its start is the multi client's. Must run inside a synctest bubble.
func newColdHoldTestHarness(
	t *testing.T,
	host *coldHoldTestHost,
	link *reraceDeviceLink,
	configure ...func(*MultiClientSettings),
) (*reraceHarness, *coldHoldTestGenerator) {
	t.Helper()
	specs := []reraceExitSpec{{name: "a"}, {name: "b"}, {name: "c"}, {name: "d"}, {name: "e"}, {name: "f"}, {name: "g"}}
	return newColdHoldTestHarnessOverExits(t, specs, host, link, configure...)
}

// The same device over the given providers.
func newColdHoldTestHarnessOverExits(
	t *testing.T,
	specs []reraceExitSpec,
	host *coldHoldTestHost,
	link *reraceDeviceLink,
	configure ...func(*MultiClientSettings),
) (*reraceHarness, *coldHoldTestGenerator) {
	t.Helper()
	var generator *coldHoldTestGenerator
	h := newReraceHarnessFormingExits(t, specs, func(settings *MultiClientSettings) {
		settings.WindowSizes[WindowTypeQuality] = WindowSizeSettings{WindowSizeMin: 5, WindowSizeMax: 5, WindowSizeHardMax: 5, WindowSizeReconnectScale: 1}
		settings.WindowSizes[WindowTypeSpeed] = WindowSizeSettings{WindowSizeMin: 1, WindowSizeMax: 1, WindowSizeHardMax: 1, FixedWindowSize: 1, WindowSizeReconnectScale: 1}
		settings.StrictWindowSizeHardMax, settings.StandingReserve, settings.EvaluationPoolMultiple = true, false, 1
		settings.StrictWindowHandover = true
		if host != nil {
			settings.UserTrafficCarried = host.userTrafficCarried
		}
		for _, configureSettings := range configure {
			configureSettings(settings)
		}
	}, func(rerace *reraceGenerator) MultiClientGenerator {
		generator = newColdHoldTestGenerator(rerace)
		return generator
	}, link, 0)
	return h, generator
}

// The window's exits that take new flows.
func coldHoldTestExits(h *reraceHarness, windowType WindowType) int {
	_, selectableCount := strictHandoverTestCounts(h.multiClient.windows[windowType])
	return selectableCount
}

// The device's exits that take new flows, in every normal window.
func coldHoldTestDeviceExits(h *reraceHarness) int {
	return coldHoldTestExits(h, WindowTypeQuality) + coldHoldTestExits(h, WindowTypeSpeed)
}

// Polls in 10 ms steps of the bubble's clock until the device holds an exit,
// and returns how long after `start` it did, or `limit` when it did not.
func coldHoldTestFirstExit(h *reraceHarness, start time.Time, limit time.Duration) time.Duration {
	for coldHoldTestDeviceExits(h) == 0 {
		if limit <= time.Since(start) {
			return limit
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(start)
}

// The defect, as hosted devices ran until the cold hold: with no record of
// user traffic, a new device's windows form in full before anyone uses it,
// one window client for each exit of each window, and an app's still do.
func TestDeviceWindowsFormInFullWithoutTheHostsTrafficRecord(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		h, generator := newColdHoldTestHarness(t, nil, nil)
		h.sleep(2 * time.Minute)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeQuality), 5)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeSpeed), 1)
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 6)
	})
}

// The root cause of the hosted devices that carried nothing (server
// docs/DB-GROWTH-1217.md, L1): a device that never carries user traffic built
// every exit of its windows, each a window client with its contracts. With the
// host's record of user traffic, such a device builds one window client and
// one exit between its windows, however long it stays open: the hedge does
// not build, since the device holds an exit. Its first user traffic expands
// every window to its target at once, within one expansion, not at the next
// resize interval.
func TestColdDeviceWindowsHoldOneExitUntilTheFirstUserTraffic(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		host := &coldHoldTestHost{}
		h, generator := newColdHoldTestHarness(t, host, nil)
		h.sleep(2 * time.Minute)
		quality, speed := coldHoldTestExits(h, WindowTypeQuality), coldHoldTestExits(h, WindowTypeSpeed)
		_, _, mints, _ := generator.counts()
		if quality != 1 || speed != 0 || mints != 1 || generator.clientBuilds.Load() != 1 {
			t.Fatalf("a device that carried no traffic holds %d quality and %d speed exits from %d mints and %d client builds, want 1, 0, 1 and 1", quality, speed, mints, generator.clientBuilds.Load())
		}
		if !h.multiClient.windows[WindowTypeQuality].coldHoldWake.Load() {
			t.Fatal("the cold window does not wait for the device's first user traffic")
		}

		// upkeep through the device is not user traffic to the host: the
		// windows stay held
		h.syn(reraceFlow(4, 0, 42000))
		h.sleep(time.Minute)
		_, _, mintsAfterUpkeep, _ := generator.counts()
		AssertEqual(t, mintsAfterUpkeep, 1)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeQuality), 1)

		host.firstTraffic(h)
		h.sleep(2 * time.Second)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeQuality), 5)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeSpeed), 1)
		_, _, mintsAfter, _ := generator.counts()
		AssertEqual(t, mintsAfter, 6)
	})
}

// A cold device whose lead candidate is slow does not wait out its
// evaluation: once ColdHoldHedgeTimeout has passed with no exit, the other
// window builds one, which carries the first request. The hedge is the only
// extra window client; the slow candidate joins when it answers.
func TestColdDeviceHedgesASlowLeadCandidate(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		host := &coldHoldTestHost{}
		var generator *coldHoldTestGenerator
		start := time.Now()
		h := newReraceHarnessFormingExits(t, []reraceExitSpec{{name: "a"}, {name: "b"}, {name: "c"}, {name: "d"}, {name: "e"}, {name: "f"}, {name: "g"}}, func(settings *MultiClientSettings) {
			settings.WindowSizes[WindowTypeQuality] = WindowSizeSettings{WindowSizeMin: 5, WindowSizeMax: 5, WindowSizeHardMax: 5, WindowSizeReconnectScale: 1}
			settings.WindowSizes[WindowTypeSpeed] = WindowSizeSettings{WindowSizeMin: 1, WindowSizeMax: 1, WindowSizeHardMax: 1, FixedWindowSize: 1, WindowSizeReconnectScale: 1}
			settings.StrictWindowSizeHardMax, settings.StandingReserve, settings.EvaluationPoolMultiple = true, false, 1
			settings.StrictWindowHandover = true
			settings.UserTrafficCarried = host.userTrafficCarried
		}, func(rerace *reraceGenerator) MultiClientGenerator {
			generator = newColdHoldTestGenerator(rerace)
			// the lead's candidate answers after 20 s
			generator.firstClientDelay = 20 * time.Second
			return generator
		}, nil, 0)

		hedgeTimeout := DefaultMultiClientSettings().ColdHoldHedgeTimeout
		firstExit := coldHoldTestFirstExit(h, start, time.Minute)
		if firstExit < hedgeTimeout || hedgeTimeout+time.Second < firstExit {
			t.Fatalf("the cold device's first exit came after %s, want the hedge's, from %s to %s", firstExit, hedgeTimeout, hedgeTimeout+time.Second)
		}
		AssertEqual(t, coldHoldTestExits(h, WindowTypeSpeed), 1)

		h.sleep(2 * time.Minute)
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 2)
		if exits := coldHoldTestDeviceExits(h); exits < 1 || 2 < exits {
			t.Fatalf("the cold device holds %d exits after its slow candidate answered, want the hedge's and at most the lead's", exits)
		}
	})
}

// The hedge does not try the provider that just failed the lead again while
// others are listed: a cold device tries it once at most before its first exit.
func TestColdDeviceHedgesWithAProviderThatDidNotFailTheLead(t *testing.T) {
	GetMessagePoolAggregateStats()
	leadFailedCount := 0
	// the order of a listing is random: without the lead's failures, one device
	// in four has the failing provider first in its lead's and in its hedge's
	for range 48 {
		synctest.Test(t, func(t *testing.T) {
			host := &coldHoldTestHost{}
			start := time.Now()
			// listed two at a time, the failing one always among them. Its
			// evaluation fails at once, well within ColdHoldHedgeTimeout: the
			// lead has given it up when the hedge lists
			specs := []reraceExitSpec{{name: "fails", failEvaluations: 1000}, {name: "a"}, {name: "b"}, {name: "c"}}
			h := newReraceHarnessFormingExits(t, specs, func(settings *MultiClientSettings) {
				settings.WindowSizes[WindowTypeQuality] = WindowSizeSettings{WindowSizeMin: 5, WindowSizeMax: 5, WindowSizeHardMax: 5, WindowSizeReconnectScale: 1}
				settings.WindowSizes[WindowTypeSpeed] = WindowSizeSettings{WindowSizeMin: 1, WindowSizeMax: 1, WindowSizeHardMax: 1, FixedWindowSize: 1, WindowSizeReconnectScale: 1}
				settings.StrictWindowSizeHardMax, settings.StandingReserve, settings.EvaluationPoolMultiple = true, false, 1
				settings.StrictWindowHandover = true
				settings.WindowExpandBlockCount = 2
				settings.UserTrafficCarried = host.userTrafficCarried
			}, func(rerace *reraceGenerator) MultiClientGenerator {
				return newColdHoldTestGenerator(rerace)
			}, nil, 0)
			if firstExit := coldHoldTestFirstExit(h, start, time.Minute); time.Minute <= firstExit {
				t.Fatal("the cold device has no exit after a minute")
			}
			switch tryCount := h.exit("fails").evaluations.Load(); tryCount {
			case 0:
			case 1:
				leadFailedCount += 1
			default:
				t.Fatalf("the cold device tried the provider that failed %d times before its first exit, want once", tryCount)
			}
		})
	}
	if leadFailedCount == 0 {
		t.Fatal("no device tried the failing provider first: the test does not reach the hedge")
	}
}

// Only a held window of a device without an exit puts what failed another
// window last. It refuses nothing, and one asked for by name keeps its place.
func TestColdHoldFailedLastOrdersOnlyTheFirstExitsListing(t *testing.T) {
	window := newBalanceHoldTestWindow(&balanceHoldFixedProbeGenerator{}, false)
	a, b, c := NewId(), NewId(), NewId()
	failed := map[Id]bool{b: true}
	exitHeld := false
	window.coldHoldHooks.Store(&windowColdHoldHooks{
		exitHeld:       func() bool { return exitHeld },
		providerFailed: func(clientId Id) bool { return failed[clientId] },
	})
	listed := []enumeratedDestination{}
	for _, clientId := range []Id{b, a, c} {
		listed = append(listed, enumeratedDestination{destination: RequireMultiHopId(clientId)})
	}
	requireOrder := func(what string, want ...Id) {
		t.Helper()
		got := []Id{}
		for _, enumerated := range window.coldHoldFailedLast(listed) {
			got = append(got, enumerated.destination.Tail())
		}
		AssertEqual(t, len(got), len(want))
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: %v, want %v", what, got, want)
			}
		}
	}
	requireOrder("a window that is not held", b, a, c)
	window.coldHoldTarget.Store(2)
	requireOrder("a held window", a, c, b)
	exitHeld = true
	requireOrder("the device holds an exit", b, a, c)
	exitHeld = false
	listed[0].recentExit = true
	requireOrder("the one that failed is asked for by name", b, a, c)
	listed[0].recentExit = false
	failed[a], failed[c] = true, true
	requireOrder("all failed", b, a, c)
	AssertEqual(t, listed[0].destination.Tail(), b)
}

// The hold needs the host's record and a normal discovery window: an app (no
// record), a fixed destination (a hosted proxy pinned to one exit), the
// limited window and a profile's inactive window are never held. Held, the
// lead window builds one exit and the other none until its hedge is due, when
// it builds one if the device still holds none. The device's first traffic
// ends the hold, and the host's signal wakes a held window.
func TestColdHoldNeedsTheHostsRecordAndANormalDiscoveryWindow(t *testing.T) {
	now := time.Now()
	host := &coldHoldTestHost{}
	window := newBalanceHoldTestWindow(&balanceHoldFixedProbeGenerator{}, false)
	window.coldHoldSince = now

	if window.coldHoldPlan(now, false, false, true).held {
		t.Fatal("a window without the host's record of user traffic is held")
	}

	window.settings.UserTrafficCarried = host.userTrafficCarried
	if window.coldHoldPlan(now, true, false, true).held {
		t.Fatal("a fixed destination is held")
	}
	if window.coldHoldPlan(now, false, true, true).held {
		t.Fatal("a profile's inactive window is held")
	}
	window.windowType = WindowTypeLimited
	if window.coldHoldPlan(now, false, false, false).held {
		t.Fatal("the limited window is held")
	}
	window.windowType = WindowTypeQuality

	lead := window.coldHoldPlan(now, false, false, true)
	if !lead.held || lead.target != 1 || !lead.hedgeTime.IsZero() {
		t.Fatalf("the cold lead window is held %t at %d with a hedge at %s, want one exit and no hedge", lead.held, lead.target, lead.hedgeTime)
	}
	if target, minimum := lead.targets(5, 5); target != 1 || minimum != 1 {
		t.Fatalf("the cold lead window's target and minimum are %d and %d, want 1 and 1", target, minimum)
	}
	if !window.coldHoldWake.Load() {
		t.Fatal("the held window does not wait for the host's signal")
	}
	window.wakeColdHold()
	if window.coldHoldWake.Load() {
		t.Fatal("the host's signal left the window waiting")
	}

	hedgeTimeout := window.settings.ColdHoldHedgeTimeout
	other := window.coldHoldPlan(now, false, false, false)
	if !other.held || other.target != 0 || !other.hedgeTime.Equal(now.Add(hedgeTimeout)) {
		t.Fatalf("the cold window beside the lead is held %t at %d with a hedge at %s, want none until %s", other.held, other.target, other.hedgeTime, now.Add(hedgeTimeout))
	}
	hedge := window.coldHoldPlan(now.Add(hedgeTimeout), false, false, false)
	if !hedge.held || hedge.target != 1 || !hedge.hedgeTime.IsZero() {
		t.Fatalf("the cold window beside the lead is held %t at %d with a hedge at %s once its hedge is due, want one exit", hedge.held, hedge.target, hedge.hedgeTime)
	}
	exitHeld := true
	window.coldHoldHooks.Store(&windowColdHoldHooks{exitHeld: func() bool { return exitHeld }})
	if held := window.coldHoldPlan(now.Add(hedgeTimeout), false, false, false); !held.held || held.target != 0 || !held.hedgeTime.IsZero() {
		t.Fatalf("the cold window beside the lead is held %t at %d with a hedge at %s while the device holds an exit, want none", held.held, held.target, held.hedgeTime)
	}
	window.settings.ColdHoldHedgeTimeout = 0
	exitHeld = false
	if held := window.coldHoldPlan(now.Add(time.Hour), false, false, false); !held.held || held.target != 0 {
		t.Fatalf("with no hedge the cold window beside the lead is held %t at %d, want none", held.held, held.target)
	}

	host.carried.Store(true)
	if window.coldHoldPlan(now, false, false, true).held {
		t.Fatal("a device that carried user traffic is held")
	}
	if window.coldHoldWake.Load() {
		t.Fatal("a window no longer held still waits for the host's signal")
	}
	if target, minimum := (windowColdHold{}).targets(5, 5); target != 5 || minimum != 5 {
		t.Fatalf("an unheld window's target and minimum are %d and %d, want 5 and 5", target, minimum)
	}
}

// Apps keep no record of user traffic, and the hedge's default is a second.
func TestColdHoldDefaults(t *testing.T) {
	settings := DefaultMultiClientSettings()
	if settings.UserTrafficCarried != nil {
		t.Fatal("the default settings hold a cold device's windows")
	}
	AssertEqual(t, settings.ColdHoldHedgeTimeout, time.Second)
}

// A cold hosted device's first exit over a slow cellular link, with the cold
// hold and with the full windows it replaces, over the budget seeds: the
// added first-request latency. The device's window clients reach their
// providers over the link (cellular_link_model_test.go). With the hold, the
// first exit is one candidate's, or the hedge's after ColdHoldHedgeTimeout;
// without, the first of the full windows' candidates. Each profile's median
// with the hold stays within the full windows' median plus the hedge timeout,
// and every seed within the profile's connect limit.
func TestCellularColdHostedDeviceFirstExitWithinBudget(t *testing.T) {
	for _, budget := range cellularFirstByteBudgets() {
		firstExit := func(host *coldHoldTestHost) []time.Duration {
			firstExits := []time.Duration{}
			for _, seed := range cellularBudgetSeeds {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					link := newCellularFrameLink(newCellularLink(t.Context(), budget.profile, seed))
					start := time.Now()
					h, _ := newColdHoldTestHarness(t, host, link.reraceDeviceLink)
					firstExits = append(firstExits, coldHoldTestFirstExit(h, start, time.Minute))
				})
			}
			return firstExits
		}
		cold := firstExit(&coldHoldTestHost{})
		full := firstExit(nil)
		coldMedian, fullMedian := cellularMedian(cold), cellularMedian(full)
		t.Logf("%s: first exit with the cold hold a median %s, at most %s; with full windows a median %s, at most %s; added at the median %s", budget.profile.name, coldMedian, slices.Max(cold), fullMedian, slices.Max(full), coldMedian-fullMedian)
		if fullMedian+DefaultMultiClientSettings().ColdHoldHedgeTimeout < coldMedian {
			t.Errorf("%s: the cold hold's first exit came at a median %s, more than the hedge timeout after the full windows' %s", budget.profile.name, coldMedian, fullMedian)
		}
		for i, coldExit := range cold {
			if budget.connectLimit < coldExit {
				t.Errorf("%s, seed %d: the cold hold's first exit came after %s, limit %s", budget.profile.name, cellularBudgetSeeds[i], coldExit, budget.connectLimit)
			}
		}
	}
}

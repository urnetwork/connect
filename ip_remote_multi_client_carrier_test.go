// The windows' shares of a phone's platform carriers
// (ip_remote_multi_client_carrier.go; device stall 2026-12-08).
package connect

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The S21 numbers: 16 carriers, 3 held by the provider, so 13 for windows
// configured for quality 10, speed 2 and limited 10.
const (
	carrierTestBudgetCount   = 16
	carrierTestProviderCount = 3
	carrierTestCapacity      = carrierTestBudgetCount - carrierTestProviderCount
	carrierTestReserve       = 2
)

func carrierTestSettings(capacity int) *MultiClientSettings {
	settings := DefaultMultiClientSettings()
	settings.WindowCarrierCapacity = capacity
	settings.WindowCarrierCandidateReserve = carrierTestReserve
	settings.WindowCarrierPriority = []WindowType{WindowTypeSpeed, WindowTypeQuality}
	return settings
}

// The windows' states as their resize passes publish them on the phone.
func carrierTestStates(qualityMembers int, speedMembers int, limitedMembers int) map[WindowType]windowCarrierState {
	return map[WindowType]windowCarrierState{
		WindowTypeQuality: {active: true, members: qualityMembers, minSize: 10, hardMax: 10},
		WindowTypeSpeed:   {active: true, members: speedMembers, minSize: 2, hardMax: 2},
		WindowTypeLimited: {active: true, members: limitedMembers, minSize: 10, hardMax: 10},
	}
}

// The default settings carry the reserve and the order, and no capacity.
func TestWindowCarrierSettingsDefaults(t *testing.T) {
	settings := DefaultMultiClientSettings()
	if settings.WindowCarrierCapacity != 0 {
		t.Errorf("default capacity=%d, want 0 (unbounded until the owner counts its carriers)", settings.WindowCarrierCapacity)
	}
	if settings.WindowCarrierCandidateReserve != 2 {
		t.Errorf("default candidate reserve=%d, want 2", settings.WindowCarrierCandidateReserve)
	}
	if len(settings.WindowCarrierPriority) != 2 || settings.WindowCarrierPriority[0] != WindowTypeSpeed || settings.WindowCarrierPriority[1] != WindowTypeQuality {
		t.Errorf("default priority=%v, want speed then quality", settings.WindowCarrierPriority)
	}
	// every call builds its own order
	settings.WindowCarrierPriority[0] = WindowTypeLimited
	if DefaultMultiClientSettings().WindowCarrierPriority[0] != WindowTypeSpeed {
		t.Error("the default priority is shared between settings")
	}
}

// The S21 shape: the 11 member carriers go to speed's 2 first, then 9 to
// quality, whose minimum falls to its share, and none are left for the
// limited window. That is the owner's choice (2026-12-08, "Keep it"): on a
// phone of 48 MiB and up that provides, the limited window gets only the
// leftover, none, and the reserve stays 2. Without the provider's carriers quality takes its 10 and the
// limited window the 2 left.
func TestWindowCarrierAllocationS21Shape(t *testing.T) {
	priority := []WindowType{WindowTypeSpeed, WindowTypeQuality}
	allocation := allocateWindowCarriers(carrierTestCapacity, carrierTestReserve, priority, carrierTestStates(0, 0, 0))
	if allocation.minimum[WindowTypeSpeed] != 2 || allocation.maximum[WindowTypeSpeed] != 2 {
		t.Errorf("speed share min=%d max=%d, want 2 and 2", allocation.minimum[WindowTypeSpeed], allocation.maximum[WindowTypeSpeed])
	}
	if allocation.minimum[WindowTypeQuality] != 9 || allocation.maximum[WindowTypeQuality] != 9 {
		t.Errorf("quality share min=%d max=%d, want 9 and 9", allocation.minimum[WindowTypeQuality], allocation.maximum[WindowTypeQuality])
	}
	if allocation.leftover != 0 {
		t.Errorf("limited leftover=%d, want 0", allocation.leftover)
	}

	allocation = allocateWindowCarriers(carrierTestBudgetCount, carrierTestReserve, priority, carrierTestStates(0, 0, 0))
	if allocation.minimum[WindowTypeQuality] != 10 || allocation.maximum[WindowTypeQuality] != 10 || allocation.leftover != 2 {
		t.Errorf("not providing: quality min=%d max=%d leftover=%d, want 10, 10 and 2",
			allocation.minimum[WindowTypeQuality], allocation.maximum[WindowTypeQuality], allocation.leftover)
	}

	// a capacity at or below the reserve still gives a member its carrier:
	// speed's, so the windows can reach Connected
	for _, capacity := range []int{1, 2} {
		allocation = allocateWindowCarriers(capacity, carrierTestReserve, priority, carrierTestStates(0, 0, 0))
		if allocation.minimum[WindowTypeSpeed] != 1 || allocation.maximum[WindowTypeSpeed] != 1 ||
			allocation.maximum[WindowTypeQuality] != 0 || allocation.leftover != 0 {
			t.Errorf("capacity %d: shares min=%v max=%v leftover=%d, want speed's one member carrier and nothing else",
				capacity, allocation.minimum, allocation.maximum, allocation.leftover)
		}
	}
	if allocation = allocateWindowCarriers(0, carrierTestReserve, priority, carrierTestStates(0, 0, 0)); allocation.maximum[WindowTypeSpeed] != 0 {
		t.Errorf("capacity 0: speed share %d, want none", allocation.maximum[WindowTypeSpeed])
	}

	// an inactive window (a fixed window profile picked the other) takes no share
	states := carrierTestStates(0, 0, 0)
	states[WindowTypeSpeed] = windowCarrierState{active: false, minSize: 2, hardMax: 2}
	allocation = allocateWindowCarriers(carrierTestCapacity, carrierTestReserve, priority, states)
	if _, ok := allocation.minimum[WindowTypeSpeed]; ok || allocation.maximum[WindowTypeQuality] != 10 || allocation.leftover != 1 {
		t.Errorf("inactive speed: shares=%v quality max=%d leftover=%d, want no speed share, 10 and 1",
			allocation.minimum, allocation.maximum[WindowTypeQuality], allocation.leftover)
	}
}

// Grants count carriers for windows the way the windows take them: one per
// client built, whose members are then published.
func carrierTestGrant(t *testing.T, policy *windowCarrierPolicy, windowType WindowType, count int) []func() {
	t.Helper()
	releases := []func(){}
	for range count {
		release, granted := policy.tryAcquire(windowType)
		if !granted {
			t.Fatalf("%v was refused carrier %d of %d", windowType, len(releases)+1, count)
		}
		releases = append(releases, release)
	}
	return releases
}

// The candidate reserve holds: the members the shares allow never take the
// last two carriers, a listed window's candidates may use them, and the limited
// window's never do.
func TestWindowCarrierReserveHolds(t *testing.T) {
	policy := newWindowCarrierPolicy(carrierTestSettings(carrierTestCapacity))
	policy.publish(WindowTypeSpeed, windowCarrierState{active: true, members: 0, minSize: 2, hardMax: 2})
	policy.publish(WindowTypeQuality, windowCarrierState{active: true, members: 0, minSize: 10, hardMax: 10})
	policy.publish(WindowTypeLimited, windowCarrierState{active: true, members: 0, minSize: 10, hardMax: 10})
	// the windows fill to their shares: speed 2, quality 9
	carrierTestGrant(t, policy, WindowTypeSpeed, 2)
	carrierTestGrant(t, policy, WindowTypeQuality, 9)
	policy.publish(WindowTypeSpeed, windowCarrierState{active: true, members: 2, minSize: 2, hardMax: 2})
	policy.publish(WindowTypeQuality, windowCarrierState{active: true, members: 9, minSize: 10, hardMax: 10})

	members := 0
	for _, windowType := range []WindowType{WindowTypeSpeed, WindowTypeQuality, WindowTypeLimited} {
		ceiling, bounded := policy.memberCeiling(windowType)
		if !bounded {
			t.Fatalf("%v members are not bounded under a capacity", windowType)
		}
		members += ceiling
	}
	if carrierTestCapacity-carrierTestReserve < members {
		t.Fatalf("the shares let members hold %d carriers, more than %d", members, carrierTestCapacity-carrierTestReserve)
	}

	// the limited window may not take a reserved carrier
	if _, granted := policy.tryAcquire(WindowTypeLimited); granted {
		t.Fatal("the limited window took a carrier reserved for candidates")
	}
	// quality's replacement candidates evaluate on the reserve: two, no more
	releases := carrierTestGrant(t, policy, WindowTypeQuality, carrierTestReserve)
	if _, granted := policy.tryAcquire(WindowTypeQuality); granted {
		t.Fatal("a candidate was granted a carrier beyond the capacity")
	}
	// a finished candidate's carrier returns to the reserve, once however
	// often it is released
	releases[0]()
	releases[0]()
	if held, _ := policy.heldSnapshot(); held[WindowTypeQuality] != 9+1 {
		t.Fatalf("quality holds %d carriers after one release, want 10 (9 members and one candidate)", held[WindowTypeQuality])
	}
	if _, granted := policy.tryAcquire(WindowTypeSpeed); !granted {
		t.Fatal("a released carrier was not granted to the next candidate")
	}
}

// Speed and quality below their minimums take free carriers ahead of the
// limited window, speed first, and the limited window's ceiling shrinks so its
// collapse gives its excess exits up to them. The windows start from the
// stall's distribution, which they reached with no capacity, and the owner then
// sets one.
func TestWindowCarrierPriority(t *testing.T) {
	policy := newWindowCarrierPolicy(carrierTestSettings(0))
	qualityReleases := carrierTestGrant(t, policy, WindowTypeQuality, 6)
	limitedReleases := carrierTestGrant(t, policy, WindowTypeLimited, 7)
	policy.publish(WindowTypeSpeed, windowCarrierState{active: true, members: 0, minSize: 2, hardMax: 2})
	policy.publish(WindowTypeQuality, windowCarrierState{active: true, members: 6, minSize: 10, hardMax: 10})
	policy.publish(WindowTypeLimited, windowCarrierState{active: true, members: 7, minSize: 10, hardMax: 10})
	policy.setCapacity(carrierTestCapacity)
	_ = qualityReleases

	// the limited window must give up every exit: speed's 2 and quality's 9
	// leave it none
	if ceiling, bounded := policy.memberCeiling(WindowTypeLimited); !bounded || ceiling != 0 {
		t.Fatalf("limited ceiling=%d bounded=%t, want 0 while speed and quality are below their minimums", ceiling, bounded)
	}
	for _, windowType := range []WindowType{WindowTypeSpeed, WindowTypeQuality, WindowTypeLimited} {
		if _, granted := policy.tryAcquire(windowType); granted {
			t.Fatalf("%v was granted a carrier while all 13 are held", windowType)
		}
	}

	// the limited window's collapse frees two exits
	limitedReleases[0]()
	limitedReleases[1]()
	policy.publish(WindowTypeLimited, windowCarrierState{active: true, members: 5, minSize: 10, hardMax: 10})
	// the limited window may not retake them while speed needs them
	if _, granted := policy.tryAcquire(WindowTypeLimited); granted {
		t.Fatal("the limited window retook a carrier speed needs")
	}
	// nor quality, behind speed, while speed's two are unmet
	if _, granted := policy.tryAcquire(WindowTypeQuality); granted {
		t.Fatal("quality took a carrier ahead of speed below its minimum")
	}
	carrierTestGrant(t, policy, WindowTypeSpeed, 2)
	// speed's candidates hold the two: none left
	if _, granted := policy.tryAcquire(WindowTypeQuality); granted {
		t.Fatal("a carrier was granted beyond the capacity")
	}

	// the limited window collapses the rest: quality's turn, to its share
	for _, release := range limitedReleases[2:] {
		release()
	}
	policy.publish(WindowTypeLimited, windowCarrierState{active: true, members: 0, minSize: 10, hardMax: 10})
	if _, granted := policy.tryAcquire(WindowTypeLimited); granted {
		t.Fatal("the limited window took a carrier while quality is below its minimum")
	}
	carrierTestGrant(t, policy, WindowTypeQuality, 3)
	if held, _ := policy.heldSnapshot(); held[WindowTypeQuality] != 9 || held[WindowTypeSpeed] != 2 || held[WindowTypeLimited] != 0 {
		t.Fatalf("held=%v, want speed 2, quality 9 and limited 0", held)
	}
}

// Without a capacity nothing is capped or refused, and the grants are still
// counted, so a capacity set later starts from what the windows hold.
func TestWindowCarrierWithoutCapacityIsUnbounded(t *testing.T) {
	policy := newWindowCarrierPolicy(carrierTestSettings(0))
	policy.publish(WindowTypeQuality, windowCarrierState{active: true, members: 0, minSize: 10, hardMax: 10})
	size := WindowSizeSettings{WindowSizeMin: 10, WindowSizeMax: 10, WindowSizeHardMax: 10}
	if got := policy.capWindowSize(WindowTypeQuality, size); got != size {
		t.Fatalf("an unbounded policy capped the size to %+v", got)
	}
	if _, bounded := policy.memberCeiling(WindowTypeLimited); bounded {
		t.Fatal("an unbounded policy bounds the members")
	}
	for range 20 {
		if _, granted := policy.tryAcquire(WindowTypeLimited); !granted {
			t.Fatal("an unbounded policy refused a carrier")
		}
	}
	policy.setCapacity(carrierTestCapacity)
	if _, granted := policy.tryAcquire(WindowTypeSpeed); granted {
		t.Fatal("a capacity set after 20 grants granted a 21st beyond it")
	}

	// the multi client reports what its owner set
	multiClient := &RemoteUserNatMultiClient{carrierPolicy: newWindowCarrierPolicy(carrierTestSettings(carrierTestCapacity))}
	if multiClient.WindowCarrierCapacity() != carrierTestCapacity {
		t.Fatalf("capacity %d, want %d", multiClient.WindowCarrierCapacity(), carrierTestCapacity)
	}
	multiClient.SetWindowCarrierCapacity(0)
	if multiClient.WindowCarrierCapacity() != 0 || (&RemoteUserNatMultiClient{}).WindowCarrierCapacity() != 0 {
		t.Fatal("a removed capacity, or a multi client with no policy, reports a bound")
	}
}

// A candidate's evaluation clock starts when its carrier is assigned. While
// every carrier is held, the pass builds no client, so nothing is evaluated,
// cooled off or counted; once a carrier frees, the next pass builds the
// candidate and evaluates it with its whole ping budget, though its args
// waited longer than that budget for the carrier. Before the change the
// candidate's client was built at once and its clock ran while its transport
// waited.
func TestWindowCarrierEvaluationClockStartsAtCarrierAssignment(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		fixture := newMultiClientExpandLifecycleFixture(t)
		fixture.window.beforeExpandPingResultForTest = nil
		fixture.window.afterExpandPingResultForTest = nil
		fixture.window.settings.PingTimeout = 2 * time.Second
		fixture.window.settings.WindowExpandTimeout = time.Second
		fixture.window.settings.WindowClientSetupTimeout = 3 * time.Second

		// one carrier, held by another window
		policy := newWindowCarrierPolicy(carrierTestSettings(1))
		fixture.window.carrierPolicy = policy
		releaseHeld, granted := policy.tryAcquire(WindowTypeSpeed)
		if !granted {
			t.Fatal("the other window could not take the only carrier")
		}

		generator := fixture.window.generator.(*multiClientExpandLifecycleGenerator).TestMultiClientGenerator
		newClient := generator.newClient
		var builtAt []time.Time
		var builtLock sync.Mutex
		generator.newClient = func(ctx context.Context, args *MultiClientGeneratorClientArgs, settings *ClientSettings) (*Client, error) {
			builtLock.Lock()
			builtAt = append(builtAt, time.Now())
			builtLock.Unlock()
			return newClient(ctx, args, settings)
		}
		built := func() []time.Time {
			builtLock.Lock()
			defer builtLock.Unlock()
			return slices.Clone(builtAt)
		}

		started := time.Now()
		if got := fixture.result(t, fixture.start()); got != 0 {
			t.Fatalf("a pass with no carrier admitted %d", got)
		}
		synctest.Wait()
		if 0 < len(built()) {
			t.Fatalf("a candidate's client was built at %s with no carrier assigned", built()[0].Sub(started))
		}
		if counts := fixture.window.failures.counts(time.Now()); counts != [windowFailureClassCount]int{} {
			t.Fatalf("a candidate with no carrier was counted as a failure: %v", counts)
		}
		excluded := map[MultiHopId]bool{}
		if 0 < fixture.window.cooloff.addExclusions(excluded, time.Now(), fixture.window.cooloffTimeout()) {
			t.Fatal("a candidate with no carrier cooled its provider off")
		}

		// the candidate waits three ping budgets for its carrier (inside the
		// fixture's ten-second safety context)
		time.Sleep(3 * fixture.window.settings.PingTimeout)
		assignedAt := time.Now()
		releaseHeld()

		if got := fixture.result(t, fixture.start()); got != 1 {
			t.Fatalf("the candidate built once its carrier was assigned admitted %d, want 1", got)
		}
		if got := built(); len(got) != 1 || got[0].Before(assignedAt) {
			t.Fatalf("candidate clients built at %v, want one at or after the carrier was assigned (%s)", got, assignedAt.Sub(started))
		}
		if got := fixture.window.failures.counts(time.Now())[windowFailureProvider]; got != 0 {
			t.Fatalf("provider failures=%d after an evaluation clocked from its carrier, want 0", got)
		}
		if held, _ := policy.heldSnapshot(); held[WindowTypeQuality] != 1 {
			t.Fatalf("the admitted member holds %d carriers, want 1", held[WindowTypeQuality])
		}
	})
}

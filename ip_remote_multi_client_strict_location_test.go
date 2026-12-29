package connect

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A platform with providers in the requested location (here) and in its region
// (nearby): it answers a location with the providers there it was not told to
// exclude, else, unless the request is strict, with the region's, each marked
// with its level. A provider asked for by name is answered with no level.
func testingNearbyPlatform(here []MultiHopId, nearby []MultiHopId) func(args *FindProviders2Args) (*FindProviders2Result, error) {
	return func(args *FindProviders2Args) (*FindProviders2Result, error) {
		excluded := map[Id]bool{}
		for _, clientId := range args.ExcludeClientIds {
			excluded[clientId] = true
		}
		result := &FindProviders2Result{Providers: []*FindProvidersProvider{}}
		if named := testingNamedClientIds(args); 0 < len(named) {
			for clientId := range named {
				if !excluded[clientId] {
					result.Providers = append(result.Providers, &FindProvidersProvider{ClientId: clientId})
				}
			}
			return result, nil
		}
		for _, destination := range here {
			if !excluded[destination.Tail()] {
				result.Providers = append(result.Providers, &FindProvidersProvider{ClientId: destination.Tail()})
			}
		}
		if len(result.Providers) == 0 && !args.Strict {
			for _, destination := range nearby {
				if !excluded[destination.Tail()] {
					result.Providers = append(result.Providers, &FindProvidersProvider{
						ClientId: destination.Tail(),
						Match:    string(LocationMatchRegion),
					})
				}
			}
		}
		return result, nil
	}
}

func testingLocationSpecs() []*ProviderSpec {
	locationId := NewId()
	return []*ProviderSpec{{LocationId: &locationId}}
}

// Every request the generator makes is strict while the user opted out of
// nearby locations: discovery on every path, the confirmation of a restored
// exit, an exit asked for by name and a Fixed IP backup's place. Otherwise none
// names the field, so its body is what a client before the option sends.
func TestStrictLocationRidesEveryRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	restored := RequireMultiHopId(NewId())
	discovered := RequireMultiHopId(NewId())
	fixture := newModernConfirmFixture(
		t,
		ctx,
		testingLocationSpecs(),
		[]*WindowClientIdentity{testingRestoredIdentity(restored, "synthetic-restored")},
		testingNearbyPlatform([]MultiHopId{discovered}, nil),
	)
	fixture.generator.SetPostQuantumEncryption(true)

	for _, strict := range []bool{false, true, false} {
		fixture.generator.SetExitFilter(ExitFilter{Strict: strict})
		for _, call := range testingEveryDiscoveryCall(ctx, fixture.generator, nil) {
			destinations, err := call()
			AssertEqual(t, err, nil)
			AssertEqual(t, testingDestinationSet(destinations), map[MultiHopId]bool{restored: true, discovered: true})
		}
		if _, err := fixture.generator.NextDestinationsForClientId(discovered.Tail(), nil, "quality"); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.generator.NextDestinationsForSpecs(testingLocationSpecs(), 1, nil, "quality"); err != nil {
			t.Fatal(err)
		}

		confirms, others := fixture.takeRequests()
		// seven discoveries, each with its confirmation; the exit asked for by
		// name reads as a confirmation too
		AssertEqual(t, len(confirms), 8)
		AssertEqual(t, len(others), 8)
		for _, request := range append(confirms, others...) {
			body, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			value, sent := fields["strict"]
			if sent != strict || strict && value != true {
				t.Fatalf("strict=%t: a request sent strict=%v (sent %t): %s", strict, value, sent, body)
			}
		}
	}
}

// An answer to a request from before the opt-out names providers of the
// region. The generator leaves them out, as it leaves out a provider excluded
// while its request was out.
func TestStrictLocationLeavesOutTheAnswerToAnEarlierRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	nearby := RequireMultiHopId(NewId())
	platform := testingNearbyPlatform(nil, []MultiHopId{nearby})
	var fixture *modernConfirmFixture
	optOut := false
	fixture = newModernConfirmFixture(t, ctx, testingLocationSpecs(), nil, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		result, err := platform(args)
		if optOut {
			// the user opts out while the answer is on its way
			fixture.generator.SetExitFilter(ExitFilter{Strict: true})
		}
		return result, err
	})
	calls := append(
		testingEveryDiscoveryCall(ctx, fixture.generator, nil),
		func() (map[MultiHopId]DestinationStats, error) {
			return fixture.generator.NextDestinationsForSpecs(testingLocationSpecs(), 1, nil, "quality")
		},
	)
	for i, call := range calls {
		fixture.generator.SetExitFilter(ExitFilter{})
		optOut = false
		destinations, err := call()
		AssertEqual(t, err, nil)
		if destinations[nearby].LocationMatch != LocationMatchRegion {
			t.Fatalf("call %d: with nearby locations: %v", i, destinations)
		}

		optOut = true
		destinations, err = call()
		AssertEqual(t, err, nil)
		if len(destinations) != 0 {
			t.Fatalf("call %d: an exit outside the location was handed out after the opt-out: %v", i, destinations)
		}
	}
}

// An exit the window lost is asked for again by name, and the answer to a name
// says nothing of the location the user chose. The exit keeps the level
// discovery found it at, with the identity recorded for it, so it still
// counts as nearby, and it does not come back once the user opted out.
func TestExitAskedForByNameKeepsItsLocationMatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	nearby := RequireMultiHopId(NewId())
	fixture := newModernConfirmFixture(t, ctx, testingLocationSpecs(), nil, testingNearbyPlatform(nil, []MultiHopId{nearby}))
	if _, err := fixture.generator.NextDestinationsContext(ctx, 1, nil, "quality"); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		destinations, err := fixture.generator.NextDestinationsForClientId(nearby.Tail(), nil, "quality")
		AssertEqual(t, err, nil)
		AssertEqual(t, testingDestinationSet(destinations), map[MultiHopId]bool{nearby: true})
		AssertEqual(t, destinations[nearby].LocationMatch, LocationMatchRegion)
	}

	args, err := fixture.generator.NewClientArgsForDestinationContext(ctx, nearby)
	AssertEqual(t, err, nil)
	identity := func() *WindowClientIdentity {
		fixture.generator.identityState.mutex.Lock()
		defer fixture.generator.identityState.mutex.Unlock()
		return fixture.generator.identityState.live[args.ClientId]
	}()
	if identity == nil || identity.LocationMatch != LocationMatchRegion {
		t.Fatalf("the exit's identity lost where it was found: %+v", identity)
	}
	fixture.generator.RemoveClientArgs(args)

	fixture.generator.SetExitFilter(ExitFilter{Strict: true})
	destinations, err := fixture.generator.NextDestinationsForClientId(nearby.Tail(), nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, len(destinations), 0)
}

// The process restarts with exits in the location and outside it, and resumes
// both. Allowed, the one outside is still known to be. After the opt-out, made
// before the restart or while the process was down, it is not resumed.
func TestStrictLocationForgetsARestoredExitOutsideTheLocation(t *testing.T) {
	for _, postQuantum := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		here := RequireMultiHopId(NewId())
		nearby := RequireMultiHopId(NewId())
		nearbyIdentity := testingRestoredIdentity(nearby, "synthetic-nearby")
		nearbyIdentity.LocationMatch = LocationMatchRegion
		fixture := newModernConfirmFixture(
			t,
			ctx,
			testingLocationSpecs(),
			[]*WindowClientIdentity{testingRestoredIdentity(here, "synthetic-here"), nearbyIdentity},
			testingNearbyPlatform(nil, nil),
		)
		fixture.generator.SetPostQuantumEncryption(postQuantum)

		destinations, err := fixture.generator.NextDestinationsContext(ctx, 2, nil, "quality")
		AssertEqual(t, err, nil)
		AssertEqual(t, testingDestinationSet(destinations), map[MultiHopId]bool{here: true, nearby: true})
		AssertEqual(t, destinations[here].LocationMatch, LocationMatchExact)
		AssertEqual(t, destinations[nearby].LocationMatch, LocationMatchRegion)

		fixture.generator.SetExitFilter(ExitFilter{Strict: true})
		destinations, err = fixture.generator.NextDestinationsContext(ctx, 2, nil, "quality")
		AssertEqual(t, err, nil)
		AssertEqual(t, testingDestinationSet(destinations), map[MultiHopId]bool{here: true})
		AssertEqual(t, testingRestoredDestinationSet(fixture.generator), map[MultiHopId]bool{here: true})
	}
}

// The test providers of a window, some of them outside the requested location:
// those named nearby are listed with the region's level, and not at all while
// the generator is strict.
type nearbyTestGenerator struct {
	*removedProviderPublicGenerator
	nearbyNames map[string]bool
	// the quality window's listings, announced as each is answered
	listed chan struct{}

	strictLock sync.Mutex
	strict     bool
}

func newNearbyTestGenerator(inner *reraceGenerator, nearbyNames ...string) *nearbyTestGenerator {
	generator := &nearbyTestGenerator{
		removedProviderPublicGenerator: newRemovedProviderPublicGenerator(inner),
		nearbyNames:                    map[string]bool{},
		listed:                         make(chan struct{}, 1),
	}
	for _, name := range nearbyNames {
		generator.nearbyNames[name] = true
	}
	return generator
}

func (self *nearbyTestGenerator) setStrict(strict bool) {
	self.strictLock.Lock()
	defer self.strictLock.Unlock()
	self.strict = strict
}

// Implements multiClientGeneratorStrictLocation.
func (self *nearbyTestGenerator) refusesLocationMatch(locationMatch LocationMatch) bool {
	self.strictLock.Lock()
	defer self.strictLock.Unlock()
	return self.strict && locationMatch != LocationMatchExact
}

func (self *nearbyTestGenerator) located(rankMode string, destinations map[MultiHopId]DestinationStats) map[MultiHopId]DestinationStats {
	if rankMode == WindowTypeQuality.RankMode() {
		defer func() {
			select {
			case self.listed <- struct{}{}:
			default:
			}
		}()
	}
	for _, exit := range self.reraceGenerator.exitList() {
		stats, listed := destinations[exit.destination]
		if !listed || !self.nearbyNames[exit.name] {
			continue
		}
		if self.refusesLocationMatch(LocationMatchRegion) {
			delete(destinations, exit.destination)
			continue
		}
		stats.LocationMatch = LocationMatchRegion
		destinations[exit.destination] = stats
	}
	return destinations
}

func (self *nearbyTestGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	destinations, err := self.removedProviderPublicGenerator.NextDestinations(count, excludeDestinations, rankMode)
	return self.located(rankMode, destinations), err
}

func (self *nearbyTestGenerator) NextDestinationsWithIpFamily(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	destinations, err := self.removedProviderPublicGenerator.NextDestinationsWithIpFamily(count, excludeDestinations, rankMode, ipFamily)
	return self.located(rankMode, destinations), err
}

// The quality window's exit of this name is want, the same client and not one
// dialed since, or there is none for nil.
func requireStrictLocationExit(t *testing.T, harness *reraceHarness, name string, want *multiClientChannel) {
	t.Helper()
	switch got := exitStallChannel(harness, name); {
	case got == want:
	case got == nil:
		t.Fatalf("the window has no exit %s", name)
	case want == nil:
		t.Fatalf("the window has the exit %s", name)
	default:
		t.Fatalf("the window has another client of the exit %s", name)
	}
}

// The user opts out while the connection uses an exit in the location and one
// outside it: the one outside leaves at once and stays out, and the other
// keeps its place. Allowed again, the window asks at once, whatever its empty
// passes put its next search off by, and the exit outside is back.
func TestStrictLocationEndsTheExitsOutsideTheLocationOnly(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var generator *nearbyTestGenerator
		harness := newReraceHarnessWithGenerator(t, []reraceExitSpec{
			{name: "here", tier: 0},
			{name: "nearby", tier: 1},
		}, exitStallWindowSettings(2, nil), func(inner *reraceGenerator) MultiClientGenerator {
			generator = newNearbyTestGenerator(inner, "nearby")
			return generator
		})
		here := harness.channel("here")
		nearby := harness.channel("nearby")
		AssertEqual(t, here.args.LocationMatch, LocationMatchExact)
		AssertEqual(t, nearby.args.LocationMatch, LocationMatchRegion)

		// nothing leaves while nearby locations are allowed
		harness.multiClient.SyncStrictLocation()
		harness.sleep(time.Second)
		requireStrictLocationExit(t, harness, "here", here)
		requireStrictLocationExit(t, harness, "nearby", nearby)

		generator.setStrict(true)
		harness.multiClient.SyncStrictLocation()
		if !nearby.IsDone() {
			t.Fatal("the exit outside the location goes on after the opt-out")
		}
		harness.sleep(time.Second)
		requireStrictLocationExit(t, harness, "nearby", nil)
		requireStrictLocationExit(t, harness, "here", here)
		harness.sleep(time.Minute)
		requireStrictLocationExit(t, harness, "nearby", nil)
		requireStrictLocationExit(t, harness, "here", here)

		// the window's next search is put off by a minute at least
		window := harness.multiClient.windows[WindowTypeQuality]
		for range 8 {
			window.noteDiscoveryExpandUnproductive(time.Now())
		}
		generator.setStrict(false)
		harness.multiClient.SyncStrictLocation()
		harness.sleep(30 * time.Second)
		back := exitStallChannel(harness, "nearby")
		if back == nil {
			t.Fatal("the window did not ask again once nearby locations were allowed")
		}
		AssertEqual(t, back.args.LocationMatch, LocationMatchRegion)
		requireStrictLocationExit(t, harness, "here", here)
	})
}

// The user allows nearby locations again while the window searches. The search
// has its answer already, from before, so it asks again, instead of waiting out
// its time and the backoff after it.
func TestNearbyLocationsAllowedAgainReachTheSearchInProgress(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var generator *nearbyTestGenerator
		harness := newReraceHarnessWithGenerator(t, []reraceExitSpec{
			{name: "here", tier: 0},
		}, exitStallWindowSettings(2, nil), func(inner *reraceGenerator) MultiClientGenerator {
			generator = newNearbyTestGenerator(inner, "nearby")
			generator.setStrict(true)
			return generator
		})
		here := harness.channel("here")
		harness.addExit(reraceExitSpec{name: "nearby", tier: 1})
		// a listing from before the exit was there may be announced still
		select {
		case <-generator.listed:
		default:
		}
		select {
		case <-generator.listed:
		case <-time.After(2 * time.Minute):
			t.Fatal("the window never searched for a second exit")
		}
		synctest.Wait()
		requireStrictLocationExit(t, harness, "nearby", nil)

		generator.setStrict(false)
		harness.multiClient.SyncStrictLocation()
		harness.sleep(5 * time.Second)
		nearby := exitStallChannel(harness, "nearby")
		if nearby == nil {
			t.Fatal("the search in progress did not ask again once nearby locations were allowed")
		}
		AssertEqual(t, nearby.args.LocationMatch, LocationMatchRegion)
		requireStrictLocationExit(t, harness, "here", here)
	})
}

// A candidate outside the location is listed, and its identity is on its way,
// when the user opts out: the window does not build it.
func TestStrictLocationRefusesACandidateListedBeforeIt(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var generator *nearbyTestGenerator
		harness := newReraceHarnessWithGenerator(t, []reraceExitSpec{
			{name: "here", tier: 0},
		}, exitStallWindowSettings(2, nil), func(inner *reraceGenerator) MultiClientGenerator {
			generator = newNearbyTestGenerator(inner, "nearby")
			return generator
		})
		here := harness.channel("here")
		release := generator.holdMints()
		nearbyId := harness.addExit(reraceExitSpec{name: "nearby", tier: 1}).provider.ClientId()
		select {
		case clientId := <-generator.minting:
			AssertEqual(t, clientId, nearbyId)
		case <-time.After(2 * time.Minute):
			t.Fatal("the window never listed the provider")
		}

		generator.setStrict(true)
		harness.multiClient.SyncStrictLocation()
		release()
		harness.sleep(time.Minute)
		for done := false; !done; {
			select {
			case clientId := <-generator.built:
				if clientId == nearbyId {
					t.Fatal("a candidate outside the location was built after the opt-out")
				}
			default:
				done = true
			}
		}
		requireStrictLocationExit(t, harness, "nearby", nil)
		requireStrictLocationExit(t, harness, "here", here)
	})
}

// A candidate outside the location is being evaluated when the user opts out,
// and its answer lands after: the window does not install it.
func TestStrictLocationRefusesACandidateInEvaluation(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var generator *nearbyTestGenerator
		harness := newReraceHarnessWithGenerator(t, []reraceExitSpec{
			{name: "here", tier: 0},
		}, exitStallWindowSettings(2, nil), func(inner *reraceGenerator) MultiClientGenerator {
			generator = newNearbyTestGenerator(inner, "nearby")
			return generator
		})
		here := harness.channel("here")
		hold := newReraceProviderHold()
		hold.set(true)
		t.Cleanup(func() { hold.set(false) })
		nearbyId := harness.addExit(reraceExitSpec{name: "nearby", tier: 1, providerHold: hold}).provider.ClientId()
		watchdog := time.After(2 * time.Minute)
		for building := true; building; {
			select {
			case clientId := <-generator.built:
				building = clientId != nearbyId
			case <-watchdog:
				t.Fatal("the window never built a candidate for the provider")
			}
		}
		synctest.Wait()
		requireStrictLocationExit(t, harness, "nearby", nil)

		generator.setStrict(true)
		harness.multiClient.SyncStrictLocation()
		hold.set(false)
		harness.sleep(time.Second)
		requireStrictLocationExit(t, harness, "nearby", nil)
		harness.sleep(time.Minute)
		requireStrictLocationExit(t, harness, "nearby", nil)
		requireStrictLocationExit(t, harness, "here", here)
	})
}

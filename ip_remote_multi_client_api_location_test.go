package connect

import (
	"context"
	"testing"
	"time"
)

func testingProviderLocation(city string) *ProviderLocation {
	return &ProviderLocation{
		Country:     "Testland",
		CountryCode: "tl",
		Region:      "North",
		City:        city,
		CityCoordinates: &LocationCoordinates{
			Lat: 12.5,
			Lon: -45.25,
		},
	}
}

// A restored identity's destination bypasses discovery, and its stats carry
// the location saved with the identity, so the provider shows where it is at
// once after a restart (owner, 2026-12-07: providers read "Location unknown"
// after a restart). An identity saved without one, and a fixed destination,
// stay unknown.
func TestRestoredIdentityShowsItsSavedLocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fixedClientId := NewId()
	saved := testingProviderLocation("Savedville")
	located := &WindowClientIdentity{
		ClientId:    NewId(),
		ByJwt:       "synthetic-restored-token",
		InstanceId:  NewId(),
		Destination: RequireMultiHopId(NewId()),
		Location:    saved,
	}
	older := &WindowClientIdentity{
		ClientId:    NewId(),
		ByJwt:       "synthetic-older-token",
		InstanceId:  NewId(),
		Destination: RequireMultiHopId(NewId()),
	}
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{ClientId: &fixedClientId}, {BestAvailable: true}}, []*WindowClientIdentity{located, older}, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{}}, nil
	})
	destinations, err := fixture.generator.NextDestinationsContext(ctx, 3, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, destinations, map[MultiHopId]DestinationStats{
		RequireMultiHopId(fixedClientId): {undiscovered: true},
		located.Destination:              {Location: saved, undiscovered: true},
		older.Destination:                {undiscovered: true},
	})
}

// After an update of the app an exit an earlier version stored is still the
// one the window dials, and it still shows where it is.
func TestExitAndItsLocationStayAfterAnUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	stored := testingRestoredIdentity(RequireMultiHopId(NewId()), "synthetic-restored-token")
	stored.ProvideSecretKeys = nil
	stored.Location = testingProviderLocation("Savedville")
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{BestAvailable: true}}, []*WindowClientIdentity{stored}, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{}}, nil
	})
	destinations, err := fixture.generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, destinations, map[MultiHopId]DestinationStats{
		stored.Destination: {Location: stored.Location, undiscovered: true},
	})
	args, err := fixture.generator.NewClientArgsForDestinationContext(ctx, stored.Destination)
	AssertEqual(t, err, nil)

	state := fixture.generator.identityState
	state.mutex.Lock()
	defer state.mutex.Unlock()
	identities := state.snapshotWithLock()
	if len(identities) != 1 || identities[0].ClientId != args.ClientId {
		t.Fatalf("%d clients recorded, want the one dialed", len(identities))
	}
	AssertEqual(t, identities[0].Destination, stored.Destination)
	AssertEqual(t, identities[0].Location, stored.Location)
}

// With post-quantum encryption the platform's confirmation answers each
// restored and fixed provider's location, fresher than a saved one, and the
// destinations take it.
func TestConfirmedDestinationsTakeTheConfirmationsLocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fixedClientId := NewId()
	restored := &WindowClientIdentity{
		ClientId:    NewId(),
		ByJwt:       "synthetic-restored-token",
		InstanceId:  NewId(),
		Destination: RequireMultiHopId(NewId()),
		Location:    testingProviderLocation("Savedville"),
	}
	fresh := testingProviderLocation("Freshtown")
	fixedLocation := testingProviderLocation("Peerburg")
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{ClientId: &fixedClientId}}, []*WindowClientIdentity{restored}, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		if !testingModernConfirmRequest(args) {
			return &FindProviders2Result{Providers: []*FindProvidersProvider{}}, nil
		}
		return &FindProviders2Result{Providers: []*FindProvidersProvider{
			{ClientId: restored.Destination.Tail(), Location: fresh},
			{ClientId: fixedClientId, Location: fixedLocation},
		}}, nil
	})
	fixture.generator.SetPostQuantumEncryption(true)
	destinations, err := fixture.generator.NextDestinationsContext(ctx, 2, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, destinations, map[MultiHopId]DestinationStats{
		RequireMultiHopId(fixedClientId): {Location: fixedLocation, undiscovered: true},
		restored.Destination:             {Location: fresh, undiscovered: true},
	})
}

// An identity recorded for a discovered destination keeps the location
// discovery answered, so the store saves it for a restart.
func TestRecordedIdentityKeepsTheDiscoveredLocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	providerClientId := NewId()
	discovered := testingProviderLocation("Foundcity")
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{BestAvailable: true}}, nil, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{
			{ClientId: providerClientId, Location: discovered},
		}}, nil
	})
	store := &fakeIdentityStore{}
	fixture.generator.SetIdentityStore(store)
	destinations, err := fixture.generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	destination := RequireMultiHopId(providerClientId)
	AssertEqual(t, destinations[destination].Location, discovered)

	args, err := fixture.generator.NewClientArgsForDestinationContext(ctx, destination)
	AssertEqual(t, err, nil)
	waitForPersisted(t, store, "the recorded identity with its location", func(identities []*WindowClientIdentity) bool {
		for _, identity := range identities {
			if identity.ClientId == args.ClientId {
				return identity.Destination == destination && identity.Location == discovered
			}
		}
		return false
	})
}

// An identity that is reused for another destination is recorded with that
// one's location, or with none when none is known, so the store never saves the
// place of the provider it was minted for.
func TestReusedIdentityTakesItsNewDestinationsLocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	first := RequireMultiHopId(NewId())
	second := RequireMultiHopId(NewId())
	unlocated := RequireMultiHopId(NewId())
	locations := map[MultiHopId]*ProviderLocation{
		first:  testingProviderLocation("Firstville"),
		second: testingProviderLocation("Secondville"),
	}
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{BestAvailable: true}}, nil, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		result := &FindProviders2Result{}
		for _, destination := range []MultiHopId{first, second, unlocated} {
			result.Providers = append(result.Providers, &FindProvidersProvider{ClientId: destination.Tail(), Location: locations[destination]})
		}
		return result, nil
	})
	store := &fakeIdentityStore{}
	fixture.generator.SetIdentityStore(store)
	_, err := fixture.generator.NextDestinationsContext(ctx, 3, nil, "quality")
	AssertEqual(t, err, nil)

	args, err := fixture.generator.NewClientArgsForDestinationContext(ctx, first)
	AssertEqual(t, err, nil)
	for _, destination := range []MultiHopId{second, unlocated} {
		if !fixture.generator.parkIdentity(args, true, nil) {
			t.Fatal("the identity was not parked")
		}
		reused, err := fixture.generator.NewClientArgsForDestinationContext(ctx, destination)
		AssertEqual(t, err, nil)
		AssertEqual(t, reused.ClientId, args.ClientId)
		waitForPersisted(t, store, "the reused identity with its new destination's location", func(identities []*WindowClientIdentity) bool {
			for _, identity := range identities {
				if identity.ClientId == args.ClientId {
					return identity.Destination == destination && identity.Location == locations[destination]
				}
			}
			return false
		})
		args = reused
	}
}

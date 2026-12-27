package connect

import (
	"context"
	"testing"
	"time"
)

// The location the platform answers for a provider it located only to its
// country: the country's id and name again where the region and the city go
// (device finding, 2026-12-08: a provider read "United States, United States,
// United States"). Its region coordinates are the country's centroid.
func testingCountryOnlyLocation(countryLocationId Id) *ProviderLocation {
	return &ProviderLocation{
		Country:           "Testland",
		CountryCode:       "tl",
		Region:            "Testland",
		City:              "Testland",
		CountryLocationId: &countryLocationId,
		RegionLocationId:  &countryLocationId,
		CityLocationId:    &countryLocationId,
		RegionCoordinates: &LocationCoordinates{Lat: 12.5, Lon: -45.25},
	}
}

// The same provider as the apps show it: just the country, where it plots.
func testingCountryLocation(countryLocationId Id) *ProviderLocation {
	return &ProviderLocation{
		Country:           "Testland",
		CountryCode:       "tl",
		CountryLocationId: &countryLocationId,
		RegionCoordinates: &LocationCoordinates{Lat: 12.5, Lon: -45.25},
	}
}

// Discovery's answer names a provider located only to its country with the
// country again as its region and city, and one located only to its region
// with the country as its city. The destinations, whose location every
// provider event of the window carries, name only the places the platform
// knows. A provider located to its city keeps all three.
func TestDiscoveredLocationNamesOnlyTheKnownPlaces(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	countryLocationId := NewId()
	regionLocationId := NewId()
	cityLocationId := NewId()
	countryOnly := NewId()
	regionOnly := NewId()
	cityLevel := NewId()
	cityLocation := &ProviderLocation{
		Country:           "Testland",
		CountryCode:       "tl",
		Region:            "North",
		City:              "Foundcity",
		CountryLocationId: &countryLocationId,
		RegionLocationId:  &regionLocationId,
		CityLocationId:    &cityLocationId,
		CityCoordinates:   &LocationCoordinates{Lat: 12.5, Lon: -45.25},
	}
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{BestAvailable: true}}, nil, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{
			{ClientId: countryOnly, Location: testingCountryOnlyLocation(countryLocationId)},
			{ClientId: regionOnly, Location: &ProviderLocation{
				Country:           "Testland",
				CountryCode:       "tl",
				Region:            "North",
				City:              "Testland",
				CountryLocationId: &countryLocationId,
				RegionLocationId:  &regionLocationId,
				CityLocationId:    &countryLocationId,
			}},
			{ClientId: cityLevel, Location: cityLocation},
		}}, nil
	})
	destinations, err := fixture.generator.NextDestinationsContext(ctx, 3, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, destinations[RequireMultiHopId(countryOnly)].Location, testingCountryLocation(countryLocationId))
	AssertEqual(t, destinations[RequireMultiHopId(regionOnly)].Location, &ProviderLocation{
		Country:           "Testland",
		CountryCode:       "tl",
		Region:            "North",
		CountryLocationId: &countryLocationId,
		RegionLocationId:  &regionLocationId,
	})
	AssertEqual(t, destinations[RequireMultiHopId(cityLevel)].Location, cityLocation)
}

// The identity recorded for a provider located only to its country saves just
// the country, so the provider resumed after a restart shows just the country.
func TestRecordedIdentitySavesOnlyTheKnownPlaces(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	countryLocationId := NewId()
	providerClientId := NewId()
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{BestAvailable: true}}, nil, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{
			{ClientId: providerClientId, Location: testingCountryOnlyLocation(countryLocationId)},
		}}, nil
	})
	store := &fakeIdentityStore{}
	fixture.generator.SetIdentityStore(store)
	destination := RequireMultiHopId(providerClientId)
	_, err := fixture.generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	args, err := fixture.generator.NewClientArgsForDestinationContext(ctx, destination)
	AssertEqual(t, err, nil)
	var recorded *WindowClientIdentity
	waitForPersisted(t, store, "the recorded identity", func(identities []*WindowClientIdentity) bool {
		for _, identity := range identities {
			if identity.ClientId == args.ClientId {
				recorded = identity
				return true
			}
		}
		return false
	})
	if recorded.Destination != destination || recorded.Location == nil ||
		!testingProviderLocationsEqual(recorded.Location, testingCountryLocation(countryLocationId)) {
		t.Fatalf("the recorded identity saved the location %+v", recorded.Location)
	}
}

// An identity an earlier version saved with the platform's answer as it was,
// the country again as its region and city, restores with just the country.
func TestRestoredIdentityShowsOnlyTheKnownPlaces(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	countryLocationId := NewId()
	restored := &WindowClientIdentity{
		ClientId:    NewId(),
		ByJwt:       "synthetic-restored-token",
		InstanceId:  NewId(),
		Destination: RequireMultiHopId(NewId()),
		Location:    testingCountryOnlyLocation(countryLocationId),
	}
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{BestAvailable: true}}, []*WindowClientIdentity{restored}, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{}}, nil
	})
	destinations, err := fixture.generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, destinations, map[MultiHopId]DestinationStats{
		restored.Destination: {Location: testingCountryLocation(countryLocationId), undiscovered: true},
	})
}

// With post-quantum encryption the confirmation's answer names a restored and
// a fixed provider, each located only to its country, with the country again
// as its region and city. The destinations show just the country.
func TestConfirmedLocationShowsOnlyTheKnownPlaces(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	countryLocationId := NewId()
	fixedClientId := NewId()
	restored := &WindowClientIdentity{
		ClientId:    NewId(),
		ByJwt:       "synthetic-restored-token",
		InstanceId:  NewId(),
		Destination: RequireMultiHopId(NewId()),
	}
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{ClientId: &fixedClientId}}, []*WindowClientIdentity{restored}, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		if !testingModernConfirmRequest(args) {
			return &FindProviders2Result{Providers: []*FindProvidersProvider{}}, nil
		}
		return &FindProviders2Result{Providers: []*FindProvidersProvider{
			{ClientId: restored.Destination.Tail(), Location: testingCountryOnlyLocation(countryLocationId)},
			{ClientId: fixedClientId, Location: testingCountryOnlyLocation(countryLocationId)},
		}}, nil
	})
	fixture.generator.SetPostQuantumEncryption(true)
	destinations, err := fixture.generator.NextDestinationsContext(ctx, 2, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, destinations, map[MultiHopId]DestinationStats{
		RequireMultiHopId(fixedClientId): {Location: testingCountryLocation(countryLocationId), undiscovered: true},
		restored.Destination:             {Location: testingCountryLocation(countryLocationId), undiscovered: true},
	})
}

// A location that repeats no place is the location itself: the answer's own
// value, not a copy.
func TestLocationWithoutRepeatedPlacesKeepsAKnownLocation(t *testing.T) {
	countryLocationId := NewId()
	regionLocationId := NewId()
	cityLocationId := NewId()
	known := &ProviderLocation{
		Country:           "Testland",
		CountryCode:       "tl",
		Region:            "North",
		City:              "Foundcity",
		CountryLocationId: &countryLocationId,
		RegionLocationId:  &regionLocationId,
		CityLocationId:    &cityLocationId,
	}
	if known.withoutRepeatedPlaces() != known {
		t.Fatal("a location that repeats no place was copied")
	}
	if (*ProviderLocation)(nil).withoutRepeatedPlaces() != nil {
		t.Fatal("no location became one")
	}
	answered := testingCountryOnlyLocation(countryLocationId)
	answered.withoutRepeatedPlaces()
	AssertEqual(t, answered, testingCountryOnlyLocation(countryLocationId))
}

func testingProviderLocationsEqual(a *ProviderLocation, b *ProviderLocation) bool {
	return a.Country == b.Country && a.CountryCode == b.CountryCode &&
		a.Region == b.Region && a.City == b.City &&
		testingIdsEqual(a.CountryLocationId, b.CountryLocationId) &&
		testingIdsEqual(a.RegionLocationId, b.RegionLocationId) &&
		testingIdsEqual(a.CityLocationId, b.CityLocationId) &&
		testingCoordinatesEqual(a.RegionCoordinates, b.RegionCoordinates) &&
		testingCoordinatesEqual(a.CityCoordinates, b.CityCoordinates)
}

func testingIdsEqual(a *Id, b *Id) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func testingCoordinatesEqual(a *LocationCoordinates, b *LocationCoordinates) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

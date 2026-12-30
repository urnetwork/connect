package connect

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	mathrand "math/rand/v2"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The path weight of EXTENDER.md E8: the owner's ratio of the direct distance
// from this client to the platform over the two-hop distance through an
// extender, where its points come from, its fallbacks, and the weighted
// selection of the strategy's extender dialers it biases. Every point is
// synthetic or a country's table point; nothing waits on time, and the one
// random draw is a seeded generator's.

const testPathWeightTolerance = 1e-9

func testPathPoint(lat float64, lon float64) *LocationCoordinates {
	return &LocationCoordinates{Lat: lat, Lon: lon}
}

// On the path the ratio is 1: an extender at this client, one at the
// platform, and ones between them on the great circle that joins them -- here a
// meridian, which is a great circle.
func TestExtenderPathWeightIsOneOnThePath(t *testing.T) {
	client := LocationCoordinates{Lat: 10, Lon: 20}
	platform := LocationCoordinates{Lat: 50, Lon: 20}
	for _, extender := range []LocationCoordinates{
		client,
		platform,
		{Lat: 30, Lon: 20},
		{Lat: 49.9, Lon: 20},
	} {
		if weight := extenderPathWeight(client, extender, platform); testPathWeightTolerance < math.Abs(weight-1) {
			t.Errorf("weight at %+v = %v, expected 1 on the path", extender, weight)
		}
	}
}

// Off the path the ratio is the direct distance over the two hops. On the
// equator a distance is the angle between two longitudes, so the ratios are
// exact: with this client at 0 and the platform at 60 east, an extender at 60
// west makes the hops 60 and 120 degrees, 60/180; the north pole makes them 90
// and 90. A detour further from the path weighs less.
func TestExtenderPathWeightFallsForADetour(t *testing.T) {
	client := LocationCoordinates{Lat: 0, Lon: 0}
	platform := LocationCoordinates{Lat: 0, Lon: 60}
	cases := []struct {
		extender LocationCoordinates
		weight   float64
	}{
		{extender: LocationCoordinates{Lat: 0, Lon: -30}, weight: 60.0 / (30 + 90)},
		{extender: LocationCoordinates{Lat: 0, Lon: -60}, weight: 60.0 / (60 + 120)},
		{extender: LocationCoordinates{Lat: 0, Lon: 90}, weight: 60.0 / (90 + 30)},
		{extender: LocationCoordinates{Lat: 0, Lon: 120}, weight: 60.0 / (120 + 60)},
		{extender: LocationCoordinates{Lat: 90, Lon: 0}, weight: 60.0 / (90 + 90)},
	}
	for _, c := range cases {
		weight := extenderPathWeight(client, c.extender, platform)
		if testPathWeightTolerance < math.Abs(weight-c.weight) {
			t.Errorf("weight at %+v = %v, expected %v", c.extender, weight, c.weight)
		}
		if 1 <= weight {
			t.Errorf("weight at %+v = %v, expected a detour below 1", c.extender, weight)
		}
	}

	near := extenderPathWeight(client, LocationCoordinates{Lat: 10, Lon: 30}, platform)
	far := extenderPathWeight(client, LocationCoordinates{Lat: 40, Lon: 30}, platform)
	if !(far < near && near < 1) {
		t.Errorf("near detour %v, far detour %v: expected far < near < 1", near, far)
	}
}

// This client, the extender and the platform at one place make the two-hop
// distance zero, and the ratio, 0/0, is taken as on the path rather than left
// undefined.
func TestExtenderPathWeightIsOneAtOnePlace(t *testing.T) {
	place := LocationCoordinates{Lat: 37.5, Lon: -122}
	if weight := extenderPathWeight(place, place, place); weight != 1 {
		t.Fatalf("weight = %v, expected 1 for a zero two-hop distance", weight)
	}
}

// With no point for this client or for the platform there is no path, and
// every weight is 1: the selection is what it was.
func TestExtenderPathWeightsWithoutAClientOrPlatformPointAreOne(t *testing.T) {
	locations := map[netip.Addr]*LocationCoordinates{
		netip.MustParseAddr("192.0.2.1"): testPathPoint(0, 30),
		netip.MustParseAddr("192.0.2.2"): testPathPoint(0, -60),
		netip.MustParseAddr("192.0.2.3"): nil,
	}
	cases := []struct {
		name     string
		client   *LocationCoordinates
		platform *LocationCoordinates
	}{
		{name: "no client point", client: nil, platform: testPathPoint(0, 60)},
		{name: "no platform point", client: testPathPoint(0, 0), platform: nil},
		{name: "neither", client: nil, platform: nil},
	}
	for _, c := range cases {
		weights, biased := extenderPathWeights(c.client, c.platform, locations)
		if biased {
			t.Errorf("%s: the weights carry a direction, expected none", c.name)
		}
		for ip := range locations {
			if weights[ip] != 1 {
				t.Errorf("%s: weight of %s = %v, expected 1", c.name, ip, weights[ip])
			}
		}
	}
}

// The weights of one selection are normalized to the best placed extender's,
// which keeps 1, so the others keep the owner's ratio to it; an extender with
// no point takes the mean of the known ones, neither preferred nor passed over
// against them; and with no known extender every weight is 1.
func TestExtenderPathWeightsNormalizeAndWeighTheUnknownAsTheMean(t *testing.T) {
	client := testPathPoint(0, 0)
	platform := testPathPoint(0, 60)
	half := netip.MustParseAddr("192.0.2.1")
	third := netip.MustParseAddr("192.0.2.2")
	unknown := netip.MustParseAddr("192.0.2.3")
	weights, biased := extenderPathWeights(client, platform, map[netip.Addr]*LocationCoordinates{
		// raw 1/2 and 1/3: normalized 1 and 2/3
		half:    testPathPoint(0, -30),
		third:   testPathPoint(0, -60),
		unknown: nil,
	})
	if !biased {
		t.Error("the weights carry no direction, expected one")
	}
	expected := map[netip.Addr]float64{
		half:    1,
		third:   2.0 / 3,
		unknown: (1 + 2.0/3) / 2,
	}
	for ip, weight := range expected {
		if 1e-6 < math.Abs(float64(weights[ip])-weight) {
			t.Errorf("weight of %s = %v, expected %v", ip, weights[ip], weight)
		}
	}

	weights, biased = extenderPathWeights(client, platform, map[netip.Addr]*LocationCoordinates{
		half:    nil,
		unknown: nil,
	})
	if biased {
		t.Error("the weights carry a direction with no known extender, expected none")
	}
	for _, ip := range []netip.Addr{half, unknown} {
		if weights[ip] != 1 {
			t.Errorf("weight of %s = %v, expected 1 with no known extender", ip, weights[ip])
		}
	}
}

// With this client at the platform every extender away from it is a full
// detour, weight 0, and there is no direction to prefer: every weight is 1.
// One extender there too is on the path and leads the rest.
func TestExtenderPathWeightsWithTheClientAtThePlatform(t *testing.T) {
	place := testPathPoint(10, 10)
	away := netip.MustParseAddr("192.0.2.1")
	elsewhere := netip.MustParseAddr("192.0.2.2")
	weights, biased := extenderPathWeights(place, place, map[netip.Addr]*LocationCoordinates{
		away:      testPathPoint(10, 40),
		elsewhere: testPathPoint(-20, 10),
	})
	if biased {
		t.Error("the weights carry a direction with the client at the platform, expected none")
	}
	for ip, weight := range weights {
		if weight != 1 {
			t.Errorf("weight of %s = %v, expected 1 with no direction to prefer", ip, weight)
		}
	}

	there := netip.MustParseAddr("192.0.2.3")
	weights, biased = extenderPathWeights(place, place, map[netip.Addr]*LocationCoordinates{
		away:  testPathPoint(10, 40),
		there: testPathPoint(10, 10),
	})
	if !biased {
		t.Error("the weights carry no direction with an extender at the platform, expected one")
	}
	if weights[there] != 1 || weights[away] != 0 {
		t.Errorf("weights there %v, away %v: expected 1 and 0", weights[there], weights[away])
	}
}

// A point the operator gives that is not a wgs84 point is none.
func TestExtenderValidCoordinatesRefusesWhatIsNotAPoint(t *testing.T) {
	valid := []*LocationCoordinates{
		testPathPoint(0, 0),
		testPathPoint(-90, -180),
		testPathPoint(90, 180),
	}
	for _, coordinates := range valid {
		if extenderValidCoordinates(coordinates) == nil {
			t.Errorf("%+v refused, expected a point", *coordinates)
		}
	}
	invalid := []*LocationCoordinates{
		nil,
		testPathPoint(90.5, 0),
		testPathPoint(0, -180.5),
		testPathPoint(math.NaN(), 0),
		testPathPoint(0, math.Inf(1)),
	}
	for _, coordinates := range invalid {
		if extenderValidCoordinates(coordinates) != nil {
			t.Errorf("%v taken as a point", coordinates)
		}
	}
}

// Every point of the country table is a wgs84 point, under a lower case
// two-letter code, and a code the table lacks, or one that is not a code, has
// no point.
func TestExtenderCountryPointsAreWellFormed(t *testing.T) {
	for countryCode, point := range extenderCountryPoints() {
		if NormalizeSpoofCountryCode(countryCode) != countryCode {
			t.Errorf("code %q is not a lower case two-letter code", countryCode)
		}
		if extenderValidCoordinates(&point) == nil {
			t.Errorf("point of %s %+v is not a wgs84 point", countryCode, point)
		}
	}
	if point := extenderCountryPoint(" RU "); point == nil || *point != extenderCountryPoints()["ru"] {
		t.Errorf("point of RU = %v, expected the table's ru", point)
	}
	for _, countryCode := range []string{"", "aq", "zz", "rus"} {
		if point := extenderCountryPoint(countryCode); point != nil {
			t.Errorf("point of %q = %+v, expected none", countryCode, *point)
		}
	}
}

// A signed record whose country is `countryCode`.
func signTestPathRecord(
	t *testing.T,
	rootPrivateKey ed25519.PrivateKey,
	clock *testClock,
	countryCode string,
	addresses ...*protocol.ExtenderAddress,
) *protocol.ExtenderRecord {
	t.Helper()
	body := &protocol.ExtenderRecordBody{
		PublicKey:    newTestExtenderKey(t),
		Addresses:    addresses,
		TcpPort:      443,
		UdpPort:      443,
		DnsPort:      53,
		DnsTld:       "x.example.",
		CountryCode:  countryCode,
		IssueTimeMs:  uint64(clock.Now().UnixMilli()),
		ExpireTimeMs: uint64(clock.Now().Add(14 * 24 * time.Hour).UnixMilli()),
		NetworkHost:  testExtenderNetworkHost,
	}
	record, err := SignExtenderRecord(rootPrivateKey, body)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// The extenders of the directory tests, by country, and an unverified one.
var (
	testPathRuIp         = netip.MustParseAddr("192.0.2.10")
	testPathFiIp         = netip.MustParseAddr("192.0.2.11")
	testPathJpIp         = netip.MustParseAddr("192.0.2.12")
	testPathBrIp         = netip.MustParseAddr("192.0.2.13")
	testPathUnverifiedIp = netip.MustParseAddr("192.0.2.20")
	testPathIps          = []netip.Addr{testPathRuIp, testPathFiIp, testPathJpIp, testPathBrIp, testPathUnverifiedIp}
	// a synthetic platform on the north american west coast, and two points
	// for this client in the west and in the east of one country
	testPathPlatform   = testPathPoint(37.5, -122)
	testPathClientWest = testPathPoint(55.8, 37.6)
	testPathClientEast = testPathPoint(43.1, 131.9)
)

// Applies a record in each of ru, fi, jp and br, and a manual address no
// record verifies.
func applyTestPathRecords(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
	t.Helper()
	for _, entry := range []struct {
		ip          netip.Addr
		countryCode string
	}{
		{ip: testPathRuIp, countryCode: "ru"},
		{ip: testPathFiIp, countryCode: "fi"},
		{ip: testPathJpIp, countryCode: "jp"},
		{ip: testPathBrIp, countryCode: "br"},
	} {
		record := signTestPathRecord(t, rootPrivateKey, clock, entry.countryCode, testExtenderAddress(entry.ip.String()))
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
	}
	directory.AddBootstrap(testPathUnverifiedIp, ExtenderSourceManual)
}

// The weights the pure computation gives for this client at `client`, the
// platform at testPathPlatform, the extenders at their countries' points, the
// one in `domesticCountryCode` with the client and the unverified one nowhere.
func expectedTestPathWeights(client *LocationCoordinates, domesticCountryCode string) map[netip.Addr]float32 {
	place := func(countryCode string) *LocationCoordinates {
		if countryCode == domesticCountryCode {
			return client
		}
		return extenderCountryPoint(countryCode)
	}
	weights, _ := extenderPathWeights(client, testPathPlatform, map[netip.Addr]*LocationCoordinates{
		testPathRuIp:         place("ru"),
		testPathFiIp:         place("fi"),
		testPathJpIp:         place("jp"),
		testPathBrIp:         place("br"),
		testPathUnverifiedIp: nil,
	})
	return weights
}

func requireTestPathWeights(t *testing.T, what string, weights map[netip.Addr]float32, expected map[netip.Addr]float32) {
	t.Helper()
	for _, ip := range testPathIps {
		if 1e-6 < math.Abs(float64(weights[ip]-expected[ip])) {
			t.Errorf("%s: weight of %s = %v, expected %v", what, ip, weights[ip], expected[ip])
		}
	}
}

// The directory places each extender at its record's country's point, one in
// this client's own country with the client, and an unverified one nowhere,
// which weighs as the mean; this client is placed by the operator's hint. A
// domestic extender is on the path, and from the west of the country the one
// next door is nearly so, the far east less, the far south least. From the
// east of the same country, by the hint's own coordinates, the far east is
// the nearer path.
func TestExtenderDirectoryPathWeightsPlaceTheExtendersByTheirCountry(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	applyTestPathRecords(t, directory, rootPrivateKey, clock)

	directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)
	weights := directory.PathWeights(testPathIps)
	requireTestPathWeights(t, "west", weights, expectedTestPathWeights(testPathClientWest, "ru"))
	if weights[testPathRuIp] != 1 {
		t.Errorf("domestic weight = %v, expected 1 on the path", weights[testPathRuIp])
	}
	if !(weights[testPathFiIp] > weights[testPathJpIp] && weights[testPathJpIp] > weights[testPathBrIp] && 0 < weights[testPathBrIp]) {
		t.Errorf("weights fi %v, jp %v, br %v: expected fi > jp > br > 0 from the west", weights[testPathFiIp], weights[testPathJpIp], weights[testPathBrIp])
	}
	known := (weights[testPathRuIp] + weights[testPathFiIp] + weights[testPathJpIp] + weights[testPathBrIp]) / 4
	if 1e-6 < math.Abs(float64(weights[testPathUnverifiedIp]-known)) {
		t.Errorf("unverified weight = %v, expected the mean of the known, %v", weights[testPathUnverifiedIp], known)
	}

	directory.SetLocationHint("ru", testPathClientEast, nil)
	weights = directory.PathWeights(testPathIps)
	requireTestPathWeights(t, "east", weights, expectedTestPathWeights(testPathClientEast, "ru"))
	if !(weights[testPathJpIp] > weights[testPathFiIp]) {
		t.Errorf("weights jp %v, fi %v: expected the far east nearer the path from the east", weights[testPathJpIp], weights[testPathFiIp])
	}
}

// This client is placed with the precedence of the spoof country: the hint
// while it is current, at its own coordinates or else its country's point;
// else the network country the host reports, at the hint's coordinates when
// the hint, within its max age, is of that country; else the hint's last
// answer within its max age; else nowhere, which is no bias. With no platform
// point there is no bias either.
func TestExtenderDirectoryPathWeightsPlaceTheClientByTheHint(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	applyTestPathRecords(t, directory, rootPrivateKey, clock)
	noBias := map[netip.Addr]float32{}
	for _, ip := range testPathIps {
		noBias[ip] = 1
	}

	// no hint at all: nowhere
	requireTestPathWeights(t, "no hint", directory.PathWeights(testPathIps), noBias)

	// a country without coordinates, and no platform yet: no bias
	directory.SetCountryHint("ru")
	requireTestPathWeights(t, "no platform", directory.PathWeights(testPathIps), noBias)

	// the platform, and the hint's own coordinates
	directory.SetLocationHint("ru", testPathClientEast, testPathPlatform)
	requireTestPathWeights(t, "current hint", directory.PathWeights(testPathIps), expectedTestPathWeights(testPathClientEast, "ru"))

	// an answer of the country alone places the client at its point, not at
	// an earlier answer's coordinates
	directory.SetLocationHint("ru", nil, nil)
	ruPoint := extenderCountryPoint("ru")
	requireTestPathWeights(t, "hint without coordinates", directory.PathWeights(testPathIps), expectedTestPathWeights(ruPoint, "ru"))

	directory.SetLocationHint("ru", testPathClientEast, nil)
	directory.ExpireCountryHint()
	// stale, and the host reports another country: that country's point
	setTestNetworkCountryCode(t, "jp")
	requireTestPathWeights(t, "network country", directory.PathWeights(testPathIps), expectedTestPathWeights(extenderCountryPoint("jp"), "jp"))
	// stale, and the host reports the hint's own country: the hint's point
	setTestNetworkCountryCode(t, "ru")
	requireTestPathWeights(t, "network country of the hint", directory.PathWeights(testPathIps), expectedTestPathWeights(testPathClientEast, "ru"))
	// stale, and no report: the hint's last answer
	setTestNetworkCountryCode(t, "")
	requireTestPathWeights(t, "stale hint", directory.PathWeights(testPathIps), expectedTestPathWeights(testPathClientEast, "ru"))
	// past its max age: nowhere
	clock.advance(directory.settings.CountryHintMaxAge)
	requireTestPathWeights(t, "expired hint", directory.PathWeights(testPathIps), noBias)
}

// The store keeps the platform's point and not this client's coordinates: the
// country section is the country and its time and nothing more, as before, so
// a restart places this client at the stored country's point and still has
// the platform. A reset forgets both.
func TestExtenderDirectoryStoresThePlatformButNotTheClientCoordinates(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
	})
	applyTestPathRecords(t, directory, rootPrivateKey, clock)
	directory.SetLocationHint("ru", testPathClientEast, testPathPlatform)
	requireTestPathWeights(t, "before the restart", directory.PathWeights(testPathIps), expectedTestPathWeights(testPathClientEast, "ru"))
	directory.Close()

	_, stateBytes := store.counts()
	envelopeFieldValues := map[string]json.RawMessage{}
	if err := json.Unmarshal(stateBytes, &envelopeFieldValues); err != nil {
		t.Fatal(err)
	}
	countryHintFieldValues := map[string]any{}
	if err := json.Unmarshal(envelopeFieldValues["country_hint"], &countryHintFieldValues); err != nil {
		t.Fatalf("country section %s: %s", envelopeFieldValues["country_hint"], err)
	}
	if keys := slices.Sorted(maps.Keys(countryHintFieldValues)); !slices.Equal(keys, []string{"country_code", "time_ms", "version"}) {
		t.Errorf("country section fields = %v, expected the country and its time alone", keys)
	}
	platformHint := &extenderDirectoryStorePlatformHint{}
	if err := json.Unmarshal(envelopeFieldValues["platform_hint"], platformHint); err != nil {
		t.Fatalf("platform section %s: %s", envelopeFieldValues["platform_hint"], err)
	}
	if platformHint.Version != extenderDirectoryStorePlatformHintVersion || platformHint.Coordinates == nil || *platformHint.Coordinates != *testPathPlatform {
		t.Errorf("platform section = %s, expected the platform's point", envelopeFieldValues["platform_hint"])
	}

	directory = newTestCountryStoreDirectory(t, clock, store)
	requireTestPathWeights(t, "after the restart", directory.PathWeights(testPathIps), expectedTestPathWeights(extenderCountryPoint("ru"), "ru"))

	directory.Reset(nil)
	for ip, weight := range directory.PathWeights(testPathIps) {
		if weight != 1 {
			t.Errorf("after a reset: weight of %s = %v, expected 1", ip, weight)
		}
	}
}

// A platform section this build cannot use leaves no platform, and the rest of
// the store loads.
func TestExtenderDirectoryIgnoresAnUnusableStoredPlatform(t *testing.T) {
	setTestNetworkCountryCode(t, "ru")
	clock := newTestClock()
	for _, platformHintJson := range []string{
		`{"version":2,"coordinates":{"lat":37.5,"lon":-122}}`,
		`{"version":1,"coordinates":{"lat":137.5,"lon":-122}}`,
		`{"version":1}`,
		`"not an object"`,
	} {
		store := newTestExtenderDirectoryStore()
		store.stateBytes = []byte(fmt.Sprintf(
			`{"version":%d,"records":[],"addresses":[{"ip":"192.0.2.120","source":"manual"}],"platform_hint":%s}`,
			ExtenderDirectoryStoreVersion,
			platformHintJson,
		))
		directory := newTestCountryStoreDirectory(t, clock, store)
		if snapshot := directory.Snapshot(); len(snapshot.Entries) != 1 {
			t.Errorf("%s: %d entries loaded, expected the address beside the section", platformHintJson, len(snapshot.Entries))
		}
		// the client has a point (the network country) and the platform none
		if func() bool {
			directory.stateLock.Lock()
			defer directory.stateLock.Unlock()
			return directory.platformCoordinates != nil
		}() {
			t.Errorf("%s: loaded a platform, expected none", platformHintJson)
		}
	}
}

// The network client gives the directory the hint's two points with its
// country, and a later answer of another country never keeps the earlier
// answer's coordinates.
func TestExtenderNetworkClientAppliesTheHintPoints(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	applyTestPathRecords(t, directory, rootPrivateKey, clock)
	networkClient := newTestBareExtenderNetworkClient(t, directory)
	answer := &ExtenderHintResult{
		ContinentCode:       "AS",
		CountryCode:         "ru",
		Coordinates:         testPathClientEast,
		PlatformCoordinates: testPathPlatform,
	}
	networkClient.settings.Hint = func(ctx context.Context) (*ExtenderHintResult, error) {
		copied := *answer
		return &copied, nil
	}
	if !networkClient.refreshHint() {
		t.Fatal("the hint read did not complete")
	}
	requireTestPathWeights(t, "first answer", directory.PathWeights(testPathIps), expectedTestPathWeights(testPathClientEast, "ru"))

	answer = &ExtenderHintResult{ContinentCode: "AS", CountryCode: "jp"}
	if !networkClient.refreshHint() {
		t.Fatal("the hint read did not complete")
	}
	requireTestPathWeights(t, "second answer", directory.PathWeights(testPathIps), expectedTestPathWeights(extenderCountryPoint("jp"), "jp"))
}

// The hint read takes the two points from the operator's answer, drops one
// that is not a wgs84 point, and has none from an operator that predates them.
func TestGetExtenderHintReadsThePoints(t *testing.T) {
	answers := []struct {
		body        string
		coordinates *LocationCoordinates
		platform    *LocationCoordinates
	}{
		{
			body:        `{"continent_code":"as","country_code":"RU","coordinates":{"lat":43.1,"lon":131.9},"platform_coordinates":{"lat":37.5,"lon":-122}}`,
			coordinates: testPathPoint(43.1, 131.9),
			platform:    testPathPoint(37.5, -122),
		},
		{
			body: `{"continent_code":"AS","country_code":"ru","coordinates":{"lat":91,"lon":0},"platform_coordinates":{"lat":0,"lon":181}}`,
		},
		{
			body: `{"continent_code":"AS","country_code":"ru"}`,
		},
	}
	for _, answer := range answers {
		server := newFamilyHttptestServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, answer.body)
		}))
		settings := DefaultClientStrategySettings()
		settings.GetPreferredRouteHedgeDelay = 0
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		clientStrategy := NewClientStrategy(ctx, settings)
		result, err := GetExtenderHint(ctx, clientStrategy, server.URL)
		clientStrategy.Close()
		cancel()
		server.Close()
		if err != nil {
			t.Fatalf("%s: %s", answer.body, err)
		}
		if result.ContinentCode != "AS" || result.CountryCode != "ru" {
			t.Errorf("%s: place %q %q, expected AS ru", answer.body, result.ContinentCode, result.CountryCode)
		}
		if !extenderTestSamePoint(result.Coordinates, answer.coordinates) {
			t.Errorf("%s: coordinates %v, expected %v", answer.body, result.Coordinates, answer.coordinates)
		}
		if !extenderTestSamePoint(result.PlatformCoordinates, answer.platform) {
			t.Errorf("%s: platform %v, expected %v", answer.body, result.PlatformCoordinates, answer.platform)
		}
	}
}

func extenderTestSamePoint(a *LocationCoordinates, b *LocationCoordinates) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// The selection the path weight biases (parallelEval orders the strategy's
// dialers with WeightedShuffle over dialerWeightsSnapshot): with the operator's
// points, the extender next door to this client on its path to the platform is
// taken first more often than the one far off it, in proportion to their path
// weights; without them, as often. The weights are the strategy's own and the
// shuffle is the production one, drawn by a generator with a fixed seed, so the
// counts are the same in every run (CODESTYLE.md "Randomness": a deterministic
// generator belongs in a test).
func TestClientStrategyPathWeightBiasesTheExtenderChoice(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	clientStrategy, directory, rootPrivateKey := newTestExtenderStrategy(t, clock, nil)
	onPathIp := netip.MustParseAddr("192.0.2.30")
	detourIp := netip.MustParseAddr("192.0.2.31")
	for _, entry := range []struct {
		ip          netip.Addr
		countryCode string
	}{
		{ip: onPathIp, countryCode: "fi"},
		{ip: detourIp, countryCode: "br"},
	} {
		record := signTestPathRecord(t, rootPrivateKey, clock, entry.countryCode, testExtenderAddress(entry.ip.String(), ExtenderCarrierTcp))
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
	}
	if expandedDialers := clientStrategy.expandExtenderDialers(); len(expandedDialers) != 2 {
		t.Fatalf("dialers = %d, expected one per address", len(expandedDialers))
	}

	const drawCount = 20000
	// how often each extender is drawn first among the extender dialers, and
	// the weights it was drawn by
	draw := func() (map[netip.Addr]int, map[netip.Addr]float32) {
		weights, _, _ := clientStrategy.dialerWeightsSnapshot(false)
		extenderWeights := map[*clientDialer]float32{}
		ipWeights := map[netip.Addr]float32{}
		for dialer, weight := range weights {
			if dialer.extenderConfig != nil {
				extenderWeights[dialer] = weight
				ipWeights[dialer.extenderConfig.Ip] = weight
			}
		}
		if len(extenderWeights) != 2 {
			t.Fatalf("weighed extender dialers = %d, expected 2", len(extenderWeights))
		}
		random := mathrand.New(mathrand.NewPCG(1129, 217))
		counts := map[netip.Addr]int{}
		for range drawCount {
			dialers := slices.Collect(maps.Keys(extenderWeights))
			// a fixed start, so the seed alone decides the draw
			slices.SortFunc(dialers, func(a *clientDialer, b *clientDialer) int {
				return a.extenderConfig.Ip.Compare(b.extenderConfig.Ip)
			})
			weightedShuffleWithEntropy(dialers, extenderWeights, 0, random)
			counts[dialers[0].extenderConfig.Ip] += 1
		}
		return counts, ipWeights
	}

	counts, ipWeights := draw()
	if ipWeights[onPathIp] != ipWeights[detourIp] {
		t.Fatalf("weights %v and %v without the operator's points, expected them alike", ipWeights[onPathIp], ipWeights[detourIp])
	}
	if share := float64(counts[onPathIp]) / drawCount; 0.02 < math.Abs(share-0.5) {
		t.Errorf("on-path share = %v without the operator's points, expected about 1/2", share)
	}

	directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)
	counts, ipWeights = draw()
	pathWeights := directory.PathWeights([]netip.Addr{onPathIp, detourIp})
	if !(pathWeights[onPathIp] == 1 && pathWeights[detourIp] < 0.7) {
		t.Fatalf("path weights on-path %v, detour %v: expected 1 and a detour well below", pathWeights[onPathIp], pathWeights[detourIp])
	}
	// each dialer's weight is its delivery weight times its path weight
	if 1e-6 < math.Abs(float64(ipWeights[detourIp]/ipWeights[onPathIp]-pathWeights[detourIp])) {
		t.Errorf("weight ratio %v, expected the path weight ratio %v", ipWeights[detourIp]/ipWeights[onPathIp], pathWeights[detourIp])
	}
	expectedShare := float64(pathWeights[onPathIp]) / float64(pathWeights[onPathIp]+pathWeights[detourIp])
	share := float64(counts[onPathIp]) / drawCount
	if 0.015 < math.Abs(share-expectedShare) {
		t.Errorf("on-path share = %v, expected %v, its share of the path weights", share, expectedShare)
	}
	if counts[onPathIp] <= counts[detourIp] {
		t.Errorf("on-path drawn first %d times, detour %d: expected the on-path more often", counts[onPathIp], counts[detourIp])
	}
}

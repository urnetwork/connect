package connect

// The manifest a bundled borrow list carries (net_extender_borrow_manifest.go):
// what the loader reads from it, and what a list without a usable one is. The
// lists are synthetic .example names encoded in the test; nothing here touches
// a network or the bundled resource.

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

var testBorrowMeasuredAt = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// A complete measured list: one name in use, one staged, one retiring.
func testMeasuredBorrowList(countryCode string) *ExtenderBorrowList {
	return &ExtenderBorrowList{
		CountryCode:               countryCode,
		Version:                   3,
		Measured:                  true,
		MeasuredAt:                testBorrowMeasuredAt,
		MaxMeasurementAge:         30 * 24 * time.Hour,
		RevalidationInterval:      4 * time.Hour,
		CompatibleVersionsBack:    2,
		CompatibleVersionsForward: 1,
		Names: []ExtenderBorrowName{
			{Name: "current.example"},
			{Name: "staged.example", SelectableFromVersion: 4},
			{Name: "retiring.example", SelectableUntilVersion: 3},
		},
	}
}

func encodeBorrowListForTest(t *testing.T, borrowList *ExtenderBorrowList, relayVantageCount int) []byte {
	t.Helper()
	resource, err := EncodeExtenderBorrowListResource(borrowList, relayVantageCount)
	if err != nil {
		t.Fatal(err)
	}
	return resource
}

// Bundles resources as the country lists and returns the list of countryCode as
// a client reads it.
func bundledBorrowListForTest(t *testing.T, countryCode string, resource []byte) *ExtenderBorrowList {
	t.Helper()
	t.Cleanup(setBorrowCountryResourcesForTest(fstest.MapFS{
		BorrowResourcePath(countryCode): &fstest.MapFile{Data: resource},
	}))
	for _, borrowList := range ExtenderCamouflageBorrowLists() {
		if borrowList.CountryCode == countryCode {
			return borrowList
		}
	}
	t.Fatalf("no list for %q", countryCode)
	return nil
}

// Puts a manifest in place of the bundled global list's and returns that one.
func swapBorrowManifestForTest(manifest *extenderBorrowManifest) *extenderBorrowManifest {
	borrowDomainsStateLock.Lock()
	defer borrowDomainsStateLock.Unlock()
	previous := borrowManifestValue
	borrowManifestValue = manifest
	return previous
}

// Everything the rollout reads of a list survives the resource: its version,
// its measurement, its intervals and the versions that select each name.
func TestBundledBorrowListCarriesItsManifest(t *testing.T) {
	want := testMeasuredBorrowList("zz")
	got := bundledBorrowListForTest(t, "zz", encodeBorrowListForTest(t, want, 2))
	if !got.Measured || got.Version != want.Version || !got.MeasuredAt.Equal(want.MeasuredAt) ||
		got.MaxMeasurementAge != want.MaxMeasurementAge || got.RevalidationInterval != want.RevalidationInterval ||
		got.CompatibleVersionsBack != want.CompatibleVersionsBack || got.CompatibleVersionsForward != want.CompatibleVersionsForward {
		t.Fatalf("list = %+v, expected %+v", got, want)
	}
	if !slices.Equal(got.Names, want.Names) {
		t.Fatalf("names = %+v, expected %+v", got.Names, want.Names)
	}
	if names := got.SelectableNames(got.Version); !slices.Equal(names, []string{"current.example"}) {
		t.Fatalf("selectable names = %v", names)
	}
}

// The global list and a country's keep their own manifests.
func TestBorrowListManifestsStayWithTheirLists(t *testing.T) {
	first, second := testMeasuredBorrowList("yy"), testMeasuredBorrowList("zz")
	second.Version = 7
	t.Cleanup(setBorrowCountryResourcesForTest(fstest.MapFS{
		BorrowResourcePath("yy"): &fstest.MapFile{Data: encodeBorrowListForTest(t, first, 1)},
		BorrowResourcePath("zz"): &fstest.MapFile{Data: encodeBorrowListForTest(t, second, 1)},
	}))
	versions := map[string]int{}
	for _, borrowList := range ExtenderCamouflageBorrowLists() {
		versions[borrowList.CountryCode] = borrowList.Version
	}
	if versions["yy"] != 3 || versions["zz"] != 7 {
		t.Fatalf("versions = %v", versions)
	}
}

// Names installed by a test hook never take the bundled resource's manifest,
// and the restore brings that manifest back.
func TestInstalledBorrowDomainsAreUnmeasured(t *testing.T) {
	BorrowDomains()
	bundled := &extenderBorrowManifest{Version: 5, RelayVantages: 1}
	previous := swapBorrowManifestForTest(bundled)
	t.Cleanup(func() { swapBorrowManifestForTest(previous) })
	restore := setBorrowDomainsForTest([]string{"installed.example"})
	defer func() {
		restore()
		if restored := swapBorrowManifestForTest(bundled); restored != bundled {
			t.Errorf("the restore left the manifest %+v", restored)
		}
	}()
	borrowList := ExtenderCamouflageBorrowListForCountry("")
	if borrowList.Measured || borrowList.Version != 0 || len(borrowList.Names) != 1 {
		t.Fatalf("list = %+v", borrowList)
	}
}

// A build that predates the manifest reads the same names from the resource:
// the manifest is a comment to the plain list decoder.
func TestBorrowListManifestIsACommentToThePlainDecoder(t *testing.T) {
	names, err := DecodeSpoofDomainsResource(encodeBorrowListForTest(t, testMeasuredBorrowList(""), 1))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"current.example", "staged.example", "retiring.example"}) {
		t.Fatalf("names = %v", names)
	}
}

// A list whose manifest is missing, of a later format, malformed, or without a
// measurement from an extender's own place keeps its names and is unmeasured, so
// it never makes a client claim the capability.
func TestBorrowListWithoutAUsableManifestIsUnmeasured(t *testing.T) {
	const names = "\ncurrent.example\n"
	valid := `{"format":1,"version":3,"measured_at":"2026-03-01T12:00:00Z","max_age_seconds":86400,"relay_vantages":1}`
	cases := map[string]string{
		"no manifest":              names,
		"not json":                 extenderBorrowManifestPrefix + "{" + names,
		"later format":             extenderBorrowManifestPrefix + strings.Replace(valid, `"format":1`, `"format":2`, 1) + names,
		"no version":               extenderBorrowManifestPrefix + strings.Replace(valid, `"version":3`, `"version":0`, 1) + names,
		"version past the bound":   extenderBorrowManifestPrefix + strings.Replace(valid, `"version":3`, `"version":9000000000000000000`, 1) + names,
		"compatible back too far":  extenderBorrowManifestPrefix + strings.Replace(valid, `}`, `,"compatible_back":9000000000000000000}`, 1) + names,
		"compatible on too far":    extenderBorrowManifestPrefix + strings.Replace(valid, `}`, `,"compatible_forward":9000000000000000000}`, 1) + names,
		"no measurement time":      extenderBorrowManifestPrefix + strings.Replace(valid, `"measured_at":"2026-03-01T12:00:00Z",`, "", 1) + names,
		"no maximum age":           extenderBorrowManifestPrefix + strings.Replace(valid, `"max_age_seconds":86400`, `"max_age_seconds":0`, 1) + names,
		"central measurement only": extenderBorrowManifestPrefix + strings.Replace(valid, `"relay_vantages":1`, `"relay_vantages":0`, 1) + names,
		"window of another name":   extenderBorrowManifestPrefix + strings.Replace(valid, `}`, `,"windows":{"other.example":{"from":4}}}`, 1) + names,
		"window that never opens":  extenderBorrowManifestPrefix + strings.Replace(valid, `}`, `,"windows":{"current.example":{"from":4,"until":4}}}`, 1) + names,
		"manifest after a name":    "current.example\n" + extenderBorrowManifestPrefix + valid + "\n",
		"manifest past the bound":  extenderBorrowManifestPrefix + strings.Replace(valid, `}`, `,"note":"`+strings.Repeat("x", extenderBorrowManifestMaxByteCount)+`"}`, 1) + names,
	}
	for label, plainText := range cases {
		t.Run(label, func(t *testing.T) {
			resource, err := EncodeSpoofDomainsResource([]string{strings.TrimSuffix(plainText, "\n")})
			if err != nil {
				t.Fatal(err)
			}
			borrowList := bundledBorrowListForTest(t, "zz", resource)
			if borrowList.Measured || borrowList.Version != 0 {
				t.Fatalf("list = %+v, expected unmeasured", borrowList)
			}
			if selectable := borrowList.SelectableNames(0); !slices.Equal(selectable, []string{"current.example"}) {
				t.Fatalf("selectable names = %v", selectable)
			}
			if readiness := extenderTcpCamouflageReadinessAt(nil, "zz", testBorrowMeasuredAt); readiness.Capable {
				t.Fatalf("readiness = %+v", readiness)
			}
		})
	}
	// the same text with nothing wrong is measured, so each case fails for its
	// own reason
	resource, err := EncodeSpoofDomainsResource([]string{extenderBorrowManifestPrefix + valid + strings.TrimSuffix(names, "\n")})
	if err != nil {
		t.Fatal(err)
	}
	if borrowList := bundledBorrowListForTest(t, "zz", resource); !borrowList.Measured || borrowList.Version != 3 {
		t.Fatalf("list = %+v, expected measured", borrowList)
	}
}

// A resource cut off behind its manifest has no names, and its manifest does not
// count: the list is unmeasured, for a country and for the global list.
func TestBorrowListCutOffBehindItsManifestIsUnmeasured(t *testing.T) {
	plain := testMeasuredBorrowList("zz")
	// no name has a window, which a list without names would fail on its own
	for i := range plain.Names {
		plain.Names[i].SelectableFromVersion = 0
		plain.Names[i].SelectableUntilVersion = 0
	}
	whole := encodeBorrowListForTest(t, plain, 1)
	if borrowList := bundledBorrowListForTest(t, "zz", whole); !borrowList.Measured || len(borrowList.Names) != len(plain.Names) {
		t.Fatalf("whole list = %+v, expected measured", borrowList)
	}
	// the end of the compressed stream, behind everything it holds
	resource := whole[:len(whole)-4]
	if borrowList := bundledBorrowListForTest(t, "zz", resource); borrowList.Measured || borrowList.Version != 0 || len(borrowList.Names) != 0 {
		t.Errorf("country list = %+v, expected no names and unmeasured", borrowList)
	}

	resources := fstest.MapFS{BorrowResourcePath(""): &fstest.MapFile{Data: resource}}
	names, manifest := readExtenderBorrowResource(resources, BorrowResourcePath(""))
	if borrowList := newExtenderBorrowList("", names, manifest); borrowList.Measured || borrowList.Version != 0 || len(borrowList.Names) != 0 {
		t.Errorf("global list = %+v, expected no names and unmeasured", borrowList)
	}
}

// A client claims the capability from a bundled list until the measurement
// passes its maximum age, and not after.
func TestBundledBorrowListGoesStale(t *testing.T) {
	want := testMeasuredBorrowList("zz")
	bundledBorrowListForTest(t, "zz", encodeBorrowListForTest(t, want, 1))
	lastTime := want.MeasuredAt.Add(want.MaxMeasurementAge)
	if readiness := extenderTcpCamouflageReadinessAt(nil, "zz", lastTime); !readiness.Capable || readiness.BorrowListVersion != want.Version {
		t.Fatalf("readiness at the maximum age = %+v", readiness)
	}
	if readiness := extenderTcpCamouflageReadinessAt(nil, "zz", lastTime.Add(time.Second)); readiness.Capable ||
		readiness.Reason != ExtenderTcpCamouflageReadyBorrowListStale {
		t.Fatalf("readiness past the maximum age = %+v", readiness)
	}
}

// The encoder refuses a list the loader would not read back as it was given.
func TestEncodeBorrowListResourceRefusesWhatItCannotCarry(t *testing.T) {
	cases := map[string]func(borrowList *ExtenderBorrowList){
		"no version":          func(borrowList *ExtenderBorrowList) { borrowList.Version = 0 },
		"no maximum age":      func(borrowList *ExtenderBorrowList) { borrowList.MaxMeasurementAge = 0 },
		"no measurement time": func(borrowList *ExtenderBorrowList) { borrowList.MeasuredAt = time.Time{} },
		"no name":             func(borrowList *ExtenderBorrowList) { borrowList.Names = nil },
		"not measured":        func(borrowList *ExtenderBorrowList) { borrowList.Measured = false },
		"measured in the future": func(borrowList *ExtenderBorrowList) {
			borrowList.MeasuredAt = time.Now().Add(24 * time.Hour)
		},
		"a repeated name": func(borrowList *ExtenderBorrowList) {
			borrowList.Names = append(borrowList.Names, ExtenderBorrowName{Name: "Current.example."})
		},
		"a name that is not one": func(borrowList *ExtenderBorrowList) { borrowList.Names[0].Name = "two words.example" },
	}
	for label, change := range cases {
		borrowList := testMeasuredBorrowList("")
		change(borrowList)
		if _, err := EncodeExtenderBorrowListResource(borrowList, 1); err == nil {
			t.Errorf("%s: encoded", label)
		}
	}
}

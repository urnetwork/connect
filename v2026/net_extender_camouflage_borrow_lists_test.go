package connect

// The borrow lists a camouflaged dial selects its front name from
// (net_extender_camouflage_select.go): what a selection allocates, and the
// test hooks and copies around the shared lists. Synthetic .example names only;
// nothing here touches a network.

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"slices"
	"testing"
	"testing/fstest"
)

// Two-letter country codes in order from "aa", none of them "zz".
func extenderBorrowListsTestCountryCodes(count int) []string {
	countryCodes := []string{}
	for index := range count {
		countryCodes = append(countryCodes, string([]byte{'a' + byte(index/26), 'a' + byte(index%26)}))
	}
	return countryCodes
}

// The synthetic names of one list: the global list's for "".
func extenderBorrowListsTestNames(countryCode string) []string {
	names := []string{}
	for index := range 16 {
		if countryCode == "" {
			names = append(names, fmt.Sprintf("front-%02d.example", index))
		} else {
			names = append(names, fmt.Sprintf("front-%s-%02d.example", countryCode, index))
		}
	}
	return names
}

// Installs the synthetic global list and the lists of countryCodes in place of
// the source's lists, and returns the restore.
func installExtenderBorrowListsForTest(t *testing.T, countryCodes []string) func() {
	t.Helper()
	borrowLists := []*ExtenderBorrowList{unversionedExtenderBorrowList("", extenderBorrowListsTestNames(""))}
	for _, countryCode := range countryCodes {
		borrowLists = append(borrowLists, unversionedExtenderBorrowList(countryCode, extenderBorrowListsTestNames(countryCode)))
	}
	return setExtenderCamouflageBorrowListsForTest(borrowLists)
}

// Bundles the synthetic global list and the lists of countryCodes as the
// borrow resources the default source reads, and returns the restore.
func bundleExtenderBorrowListsForTest(t *testing.T, countryCodes []string) func() {
	t.Helper()
	restoreDomains := setBorrowDomainsForTest(extenderBorrowListsTestNames(""))
	resources := fstest.MapFS{}
	for _, countryCode := range countryCodes {
		resource, err := EncodeSpoofDomainsResource(extenderBorrowListsTestNames(countryCode))
		if err != nil {
			t.Fatal(err)
		}
		resources[BorrowResourcePath(countryCode)] = &fstest.MapFile{Data: resource}
	}
	restoreResources := setBorrowCountryResourcesForTest(resources)
	return func() {
		restoreResources()
		restoreDomains()
	}
}

// A camouflaged dial fronts its attempt with a name of one borrow list, its
// country's or the global one, and built and copied every bundled list to find
// it: the global list, each country's list read from the resources, and a
// copy of each, on every dial. A selection allocates for the list it selects
// and nothing for the lists it passes over: beside 64 other country lists, a
// dial allocates no more than with its own list alone, in a country with a
// list and in one without, whether the lists are the bundled resources or
// installed in their place. ExtenderCamouflageBorrowListForCountry allocates
// the copy it returns, the list and its names, and nothing more.
func TestExtenderCamouflageFrontNameAllocatesNothingForOtherLists(t *testing.T) {
	// the list and its names
	const listCopyAllocs = 2
	identityKey := bytes.Repeat([]byte{0x42}, ed25519.PublicKeySize)
	countryCodes := extenderBorrowListsTestCountryCodes(64)
	listCountryCode := countryCodes[len(countryCodes)-1]

	measure := func(label string, extenderConfig *ExtenderConfig, wantNames []string) (dialAllocs float64, copyAllocs float64) {
		t.Helper()
		if frontName := extenderCamouflageFrontName(extenderConfig); !slices.Contains(wantNames, frontName) {
			t.Fatalf("%s: the front name %q is not of the dial's list", label, frontName)
		}
		dialAllocs = testing.AllocsPerRun(200, func() {
			extenderCamouflageFrontName(extenderConfig)
		})
		copyAllocs = testing.AllocsPerRun(200, func() {
			ExtenderCamouflageBorrowListForCountry(extenderConfig.CamouflageCountryCode)
		})
		return dialAllocs, copyAllocs
	}

	sources := []struct {
		label   string
		install func(t *testing.T, countryCodes []string) func()
	}{
		{label: "installed", install: installExtenderBorrowListsForTest},
		{label: "bundled", install: bundleExtenderBorrowListsForTest},
	}
	for _, source := range sources {
		for _, dialCountryCode := range []string{"zz", listCountryCode} {
			label := fmt.Sprintf("%s lists, a dial in %q", source.label, dialCountryCode)
			extenderConfig := &ExtenderConfig{PublicKey: identityKey, CamouflageCountryCode: dialCountryCode}
			wantNames := extenderBorrowListsTestNames("")
			aloneCountryCodes := []string{}
			if dialCountryCode == listCountryCode {
				wantNames = extenderBorrowListsTestNames(listCountryCode)
				aloneCountryCodes = []string{listCountryCode}
			}
			aloneDialAllocs, _ := func() (float64, float64) {
				restore := source.install(t, aloneCountryCodes)
				defer restore()
				return measure(label+" alone", extenderConfig, wantNames)
			}()
			besideDialAllocs, besideCopyAllocs := func() (float64, float64) {
				restore := source.install(t, countryCodes)
				defer restore()
				return measure(label+" beside the others", extenderConfig, wantNames)
			}()
			t.Logf("%s: the front name allocates %.0f times beside %d country lists, %.0f with its list alone; the list's copy %.0f", label, besideDialAllocs, len(countryCodes), aloneDialAllocs, besideCopyAllocs)
			if aloneDialAllocs < besideDialAllocs {
				t.Errorf("%s: the front name allocates %.0f times beside %d country lists, more than the %.0f with its list alone", label, besideDialAllocs, len(countryCodes), aloneDialAllocs)
			}
			if listCopyAllocs < besideCopyAllocs {
				t.Errorf("%s: the list's copy allocates %.0f times beside %d country lists, more than the %d of the list and its names", label, besideCopyAllocs, len(countryCodes), listCopyAllocs)
			}
		}
	}
}

// The test hooks reach a selection however the lists are kept: a list a test
// installs is what the next selection reads, and its restore puts back what
// was read before. The lists the exported functions return are copies: a
// caller that changes one changes no later selection.
func TestExtenderCamouflageBorrowListsFollowTheTestHooks(t *testing.T) {
	identityKey := bytes.Repeat([]byte{0x42}, ed25519.PublicKeySize)
	frontName := func(countryCode string) string {
		return extenderCamouflageFrontName(&ExtenderConfig{PublicKey: identityKey, CamouflageCountryCode: countryCode})
	}
	// a restore the test has not reached runs at its end
	restoreOnce := func(restore func()) func() {
		restored := false
		t.Cleanup(func() {
			if !restored {
				restore()
			}
		})
		return func() {
			restored = true
			restore()
		}
	}
	bundledNames := ExtenderCamouflageBorrowListForCountry("zz").SelectableNames(0)
	bundledFrontName := frontName("zz")

	restoreDomains := restoreOnce(setBorrowDomainsForTest([]string{"hook-global.example"}))
	if got := frontName("zz"); got != "hook-global.example" {
		t.Fatalf("installed global list: front name %q", got)
	}
	resource, err := EncodeSpoofDomainsResource([]string{"hook-country.example"})
	if err != nil {
		t.Fatal(err)
	}
	restoreResources := restoreOnce(setBorrowCountryResourcesForTest(fstest.MapFS{
		BorrowResourcePath("zz"): &fstest.MapFile{Data: resource},
	}))
	if got := frontName("zz"); got != "hook-country.example" {
		t.Fatalf("installed country list: front name %q", got)
	}
	if got := frontName("yy"); got != "hook-global.example" {
		t.Fatalf("installed country list, another country: front name %q", got)
	}

	restoreInstalled := restoreOnce(setExtenderCamouflageBorrowListsForTest([]*ExtenderBorrowList{
		unversionedExtenderBorrowList("", []string{"hook-installed.example"}),
	}))
	if got := frontName("zz"); got != "hook-installed.example" {
		t.Fatalf("installed lists: front name %q", got)
	}
	// a caller's change to a copy reaches no later selection
	ExtenderCamouflageBorrowListForCountry("zz").Names[0].Name = "changed.example"
	ExtenderCamouflageBorrowLists()[0].Names[0].Name = "changed.example"
	if got := frontName("zz"); got != "hook-installed.example" {
		t.Fatalf("installed lists after a caller changed its copies: front name %q", got)
	}
	restoreInstalled()
	if got := frontName("zz"); got != "hook-country.example" {
		t.Fatalf("installed lists restored: front name %q", got)
	}

	restoreResources()
	if got := frontName("zz"); got != "hook-global.example" {
		t.Fatalf("country list restored: front name %q", got)
	}
	restoreDomains()
	if got := ExtenderCamouflageBorrowListForCountry("zz").SelectableNames(0); !slices.Equal(got, bundledNames) {
		t.Fatalf("global list restored: names %v, want the bundled %v", got, bundledNames)
	}
	if got := frontName("zz"); got != bundledFrontName {
		t.Fatalf("global list restored: front name %q, want the bundled %q", got, bundledFrontName)
	}
}

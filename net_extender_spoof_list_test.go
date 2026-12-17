package connect

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// The first index where two lists differ, or -1. Reports positions only, so a
// failure prints no bundled name.
func spoofDomainListMismatch(a []string, b []string) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	if len(a) != len(b) {
		return min(len(a), len(b))
	}
	return -1
}

// The packed list holds what the parsed list holds, in order, for plain text
// with comments, blank lines, case, padding and duplicates.
func TestSpoofDomainListIsTheParsedList(t *testing.T) {
	plainText := []byte(strings.Join([]string{
		"# synthetic spoof list",
		"one.example",
		"  Two.Example  ",
		"",
		"three.example # a trailing comment",
		"ONE.example",
		"four.example",
		"\tfive.example\t",
	}, "\n"))
	resource, err := EncodeSpoofDomainsResource(ParseSpoofDomains(plainText))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := DecodeSpoofDomainsResource(resource)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(parsed, []string{"one.example", "two.example", "three.example", "four.example", "five.example"}) {
		t.Fatalf("the parsed list is %v", parsed)
	}
	list, err := decodeSpoofDomainList(resource)
	if err != nil {
		t.Fatal(err)
	}
	if list.count() != len(parsed) {
		t.Fatalf("the packed list has %d domains, the parsed list %d", list.count(), len(parsed))
	}
	for i, spoofDomain := range parsed {
		if list.domain(i) != spoofDomain {
			t.Fatalf("packed domain %d is %q, want %q", i, list.domain(i), spoofDomain)
		}
	}
	if !slices.Equal(list.domains(), parsed) {
		t.Fatal("the packed list's domains are not the parsed list")
	}
	if empty := newSpoofDomainList(nil); empty.count() != 0 || len(empty.domains()) != 0 {
		t.Fatal("an empty list has domains")
	}
}

// The bundled list reads the same packed as parsed, through SpoofDomains, and
// each call returns a copy the caller may change.
func TestSpoofDomainsBundledListIsTheParsedList(t *testing.T) {
	parsed, err := DecodeSpoofDomainsResource(extenderSpoofResource())
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) == 0 {
		t.Fatal("the bundled list is empty")
	}
	spoofDomains := SpoofDomains()
	if i := spoofDomainListMismatch(spoofDomains, parsed); 0 <= i {
		t.Fatalf("SpoofDomains differs from the parsed bundled list at %d (%d and %d domains)", i, len(spoofDomains), len(parsed))
	}
	spoofDomains[0] = "changed.example"
	if i := spoofDomainListMismatch(SpoofDomains(), parsed); 0 <= i {
		t.Fatal("changing a returned list changed the next one")
	}
}

// A list whose text passes 64 KiB keeps 4-byte offsets and reads the same.
func TestSpoofDomainListPastUint16Offsets(t *testing.T) {
	spoofDomains := []string{}
	for i := 0; i < 5000; i += 1 {
		spoofDomains = append(spoofDomains, fmt.Sprintf("host-%05d.wide.example", i))
	}
	list := newSpoofDomainList(spoofDomains)
	if list.ends != nil || len(list.wideEnds) != len(spoofDomains) || len(list.text) <= 64*1024 {
		t.Fatalf("a %d-byte text kept %d narrow and %d wide offsets", len(list.text), len(list.ends), len(list.wideEnds))
	}
	if !slices.Equal(list.domains(), spoofDomains) {
		t.Fatal("the wide list's domains differ")
	}
}

// What a list keeps: its text and an offset per domain. The bundled list held
// a string header per domain (16 bytes) over the whole decompressed text
// (newlines, comments and duplicates included); it keeps the domains' bytes
// and 2 bytes per domain. Reading a domain allocates nothing.
func TestSpoofDomainListRetainedBytes(t *testing.T) {
	plainText, err := spoofDomainsResourcePlainText(extenderSpoofResource())
	if err != nil {
		t.Fatal(err)
	}
	parsed := ParseSpoofDomains(plainText)
	list := newSpoofDomainList(parsed)

	textByteCount := 0
	for _, spoofDomain := range parsed {
		textByteCount += len(spoofDomain)
	}
	if len(list.text) != textByteCount || list.wideEnds != nil || len(list.ends) != len(parsed) || cap(list.ends) != len(parsed) {
		t.Fatalf(
			"the bundled list keeps %d text bytes, %d narrow and %d wide offsets (cap %d), want %d bytes and %d narrow",
			len(list.text), len(list.ends), len(list.wideEnds), cap(list.ends), textByteCount, len(parsed),
		)
	}
	packed := len(list.text) + 2*cap(list.ends) + int(unsafe.Sizeof(*list))
	// the parsed list's strings are slices of one copy of the plain text
	unpacked := len(plainText) + cap(parsed)*int(unsafe.Sizeof(""))
	t.Logf(
		"bundled list: %d domains, %d text bytes; packed %d bytes, parsed %d (text %d + %d headers)",
		len(parsed), textByteCount, packed, unpacked, len(plainText), cap(parsed),
	)
	if unpacked-packed < 14*len(parsed) {
		t.Fatalf("the packed list keeps %d bytes, the parsed list %d: want at least 14 bytes less a domain", packed, unpacked)
	}

	allocs := testing.AllocsPerRun(100, func() {
		for i := range list.count() {
			_ = list.domain(i)
		}
	})
	if allocs != 0 {
		t.Fatalf("reading the domains allocated %.0f times", allocs)
	}
}

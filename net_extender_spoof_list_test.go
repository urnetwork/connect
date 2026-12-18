package connect

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unsafe"
)

// The bundled global list in its resource form, read whole. A copy, which the
// decode no longer makes (decodeSpoofDomainListFile reads it in place).
func extenderSpoofResource() []byte {
	resource, _ := extenderSpoofResources.ReadFile(SpoofResourcePath(""))
	return resource
}

// Unmasks and decompresses the resource form into its plain text, whole, as
// the decode did before it streamed.
func spoofDomainsResourcePlainText(resource []byte) ([]byte, error) {
	if len(resource) < extenderSpoofMaskByteCount {
		return nil, fmt.Errorf("spoof resource is %d bytes, expected at least %d", len(resource), extenderSpoofMaskByteCount)
	}
	mask := resource[0:extenderSpoofMaskByteCount]
	maskedBytes := resource[extenderSpoofMaskByteCount:]
	compressedBytes := make([]byte, len(maskedBytes))
	for i, b := range maskedBytes {
		compressedBytes[i] = b ^ mask[i%extenderSpoofMaskByteCount]
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressedBytes))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

// The plain text normalized as ParseSpoofDomains did before the builder: a
// string per line and a map of the domains. The reference the builder must
// match on every input.
func referenceParseSpoofDomains(plainText []byte) []string {
	spoofDomains := []string{}
	visited := map[string]bool{}
	for _, line := range strings.Split(string(plainText), "\n") {
		if i := strings.IndexByte(line, '#'); 0 <= i {
			line = line[0:i]
		}
		spoofDomain := strings.ToLower(strings.TrimSpace(line))
		if spoofDomain == "" || visited[spoofDomain] {
			continue
		}
		visited[spoofDomain] = true
		spoofDomains = append(spoofDomains, spoofDomain)
	}
	return spoofDomains
}

// Plain texts that reach every branch of the normalization: comments where a
// line starts and inside it, blank and whitespace-only lines, carriage
// returns, vertical tabs and form feeds, case, duplicates by case and by
// padding, unicode spaces and letters, invalid utf-8, a last line with no
// newline, a line longer than a read of the decode, and nothing at all.
func spoofDomainsNormalizationCases() [][]byte {
	longLine := strings.Repeat("Long-Label.", 120) + "example"
	return [][]byte{
		nil,
		[]byte(""),
		[]byte("\n\n\n"),
		[]byte("one.example"),
		[]byte("# only a comment"),
		[]byte("#one.example\n  # indented comment\none.example#trailing\n"),
		[]byte("One.Example\r\none.example\r\n\tTWO.example\v\f\n two.example \n"),
		[]byte("  \t \n\r\nthree.example\n\n"),
		[]byte("inner space.example\ninner  space.example\nINNER SPACE.EXAMPLE\n"),
		[]byte("\u00a0nbsp.example\u00a0\n\u0085nel.example\nnbsp.example\n"),
		[]byte("\u00c4rger.example\n\u00e4rger.example\n\u0130stanbul.example\n\u0131stanbul.example\n"),
		[]byte("bad\xffutf8.example\nbad\xfeutf8.example\n\xc3\n"),
		[]byte(longLine + "\n" + strings.ToUpper(longLine) + "# comment\n" + longLine),
	}
}

// The builder normalizes every plain text exactly as the string-and-map parse
// did, whether it is written at once (ParseSpoofDomains) or decoded from its
// resource a read at a time, and the packed list is the parsed list.
func TestSpoofDomainListBuilderNormalizesAsTheReferenceParse(t *testing.T) {
	for i, plainText := range spoofDomainsNormalizationCases() {
		expected := referenceParseSpoofDomains(plainText)
		if parsed := ParseSpoofDomains(plainText); !slices.Equal(parsed, expected) {
			t.Errorf("case %d: parsed %q, expected %q", i, parsed, expected)
		}
		// the resource of the plain text as it is: the encoder adds a newline
		// after each line it is given
		resource, err := EncodeSpoofDomainsResource([]string{string(plainText)})
		if err != nil {
			t.Fatal(err)
		}
		list, err := decodeSpoofDomainList(resource)
		if err != nil {
			t.Fatal(err)
		}
		if decoded := list.domains(); !slices.Equal(decoded, expected) {
			t.Errorf("case %d: decoded %q, expected %q", i, decoded, expected)
		}
		// a builder made for no domains at all grows to the same list
		lines := &spoofDomainLines{}
		builder := newSpoofDomainListBuilder(0, 0)
		for j := range plainText {
			lines.write(plainText[j:j+1], builder.add)
		}
		lines.end(builder.add)
		if grown := builder.done().domains(); !slices.Equal(grown, expected) {
			t.Errorf("case %d: written a byte at a time %q, expected %q", i, grown, expected)
		}
	}
}

// A resource decodes the same from a file system as from its bytes, read in
// place where the file can be read at an offset and whole where it cannot, and
// a resource that is short, not gzip, or cut off fails as before.
func TestSpoofDomainListDecodesFromAFile(t *testing.T) {
	spoofDomains := []string{}
	for i := range 2000 {
		spoofDomains = append(spoofDomains, fmt.Sprintf("host-%04d.file.example", i))
	}
	resource, err := EncodeSpoofDomainsResource(spoofDomains)
	if err != nil {
		t.Fatal(err)
	}
	resources := fstest.MapFS{"list.bin": &fstest.MapFile{Data: resource}}
	list, err := decodeSpoofDomainListFile(resources, "list.bin")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(list.domains(), spoofDomains) {
		t.Fatal("the file decoded to another list")
	}
	// a file system whose files cannot be read at an offset
	list, err = decodeSpoofDomainListFile(readOnlySpoofResources{resources: resources}, "list.bin")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(list.domains(), spoofDomains) {
		t.Fatal("the file read whole decoded to another list")
	}
	if _, err := decodeSpoofDomainListFile(resources, "missing.bin"); err == nil {
		t.Fatal("a missing file decoded")
	}
	for _, broken := range [][]byte{
		resource[0 : extenderSpoofMaskByteCount-1],
		resource[0:extenderSpoofMaskByteCount],
		append(slices.Clone(resource[0:extenderSpoofMaskByteCount]), []byte("not a gzip stream")...),
		resource[0 : len(resource)-4],
	} {
		if _, err := decodeSpoofDomainList(broken); err == nil {
			t.Errorf("a broken resource of %d bytes decoded", len(broken))
		}
	}
}

// A file system whose files hide every method but those of fs.File.
type readOnlySpoofResources struct {
	resources fstest.MapFS
}

func (self readOnlySpoofResources) Open(name string) (fs.File, error) {
	file, err := self.resources.Open(name)
	if err != nil {
		return nil, err
	}
	return readOnlySpoofResourceFile{file: file}, nil
}

type readOnlySpoofResourceFile struct {
	file fs.File
}

func (self readOnlySpoofResourceFile) Stat() (fs.FileInfo, error) {
	return self.file.Stat()
}

func (self readOnlySpoofResourceFile) Read(p []byte) (int, error) {
	return self.file.Read(p)
}

func (self readOnlySpoofResourceFile) Close() error {
	return self.file.Close()
}

// A draw is one of the list's names, every name can be drawn, an empty or nil
// list draws "", and a draw allocates nothing.
func TestSpoofDomainListRandomDrawsFromTheList(t *testing.T) {
	spoofDomains := []string{"one.example", "two.example", "three.example"}
	list := newSpoofDomainList(spoofDomains)
	drawn := map[string]bool{}
	for range 1000 {
		spoofDomain := list.random()
		if !slices.Contains(spoofDomains, spoofDomain) {
			t.Fatalf("drew %q, which the list does not hold", spoofDomain)
		}
		drawn[spoofDomain] = true
	}
	if len(drawn) != len(spoofDomains) {
		t.Fatalf("1000 draws drew %d of the %d names", len(drawn), len(spoofDomains))
	}
	var nilList *spoofDomainList
	if newSpoofDomainList(nil).random() != "" || nilList.random() != "" {
		t.Fatal("an empty list drew a name")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = list.random()
	}); allocs != 0 {
		t.Fatalf("a draw allocated %.0f times", allocs)
	}
}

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

// The bundled list reads the same packed as parsed by the reference parse,
// through SpoofDomains, and each call returns a copy the caller may change.
func TestSpoofDomainsBundledListIsTheParsedList(t *testing.T) {
	plainText, err := spoofDomainsResourcePlainText(extenderSpoofResource())
	if err != nil {
		t.Fatal(err)
	}
	parsed := referenceParseSpoofDomains(plainText)
	if decoded, err := DecodeSpoofDomainsResource(extenderSpoofResource()); err != nil {
		t.Fatal(err)
	} else if i := spoofDomainListMismatch(decoded, parsed); 0 <= i {
		t.Fatalf("the decoded bundled list differs from the parsed one at %d (%d and %d domains)", i, len(decoded), len(parsed))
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

// A list whose text passes 64 KiB decodes to 4-byte offsets, and a builder
// made for less than it is given grows its table and widens its offsets to
// the same list.
func TestSpoofDomainListBuilderPastUint16Offsets(t *testing.T) {
	spoofDomains := []string{}
	textByteCount := 0
	for i := 0; i < 5000; i += 1 {
		spoofDomain := fmt.Sprintf("host-%05d.wide.example", i)
		spoofDomains = append(spoofDomains, spoofDomain)
		textByteCount += len(spoofDomain)
	}
	resource, err := EncodeSpoofDomainsResource(append(slices.Clone(spoofDomains), spoofDomains[0:100]...))
	if err != nil {
		t.Fatal(err)
	}
	list, err := decodeSpoofDomainList(resource)
	if err != nil {
		t.Fatal(err)
	}
	if list.ends != nil || len(list.wideEnds) != len(spoofDomains) || len(list.text) != textByteCount {
		t.Fatalf("a %d-byte text decoded to %d narrow and %d wide offsets", len(list.text), len(list.ends), len(list.wideEnds))
	}
	if !slices.Equal(list.domains(), spoofDomains) {
		t.Fatal("the decoded wide list's domains differ")
	}

	builder := newSpoofDomainListBuilder(16, 2)
	for _, spoofDomain := range append(slices.Clone(spoofDomains), spoofDomains[0:100]...) {
		builder.add([]byte(spoofDomain))
	}
	grown := builder.done()
	if grown.ends != nil || len(grown.wideEnds) != len(spoofDomains) {
		t.Fatalf("a grown builder kept %d narrow and %d wide offsets", len(grown.ends), len(grown.wideEnds))
	}
	if !slices.Equal(grown.domains(), spoofDomains) {
		t.Fatal("the grown list's domains differ")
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

package connect

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"embed"
	"fmt"
	"io"
	"io/fs"
	"math"
	mathrand "math/rand/v2"
	"path"
	"strings"
	"sync"
	"unicode/utf8"
)

// The bundled spoof domain list (EXTENDER.md A10).
//
// A client dial fronts an extender with one of these names, so the names must
// not appear in the binary as plain strings where a scanner can lift the whole
// list out of a shipped app. The list is therefore carried as a gzip stream
// masked with a repeating key stored in the same resource, decoded once on
// first use. Masking is obfuscation, not secrecy: anyone who runs the code can
// recover the list, which is expected, since a probe can also discover any one
// name by connecting.
//
// The content is an operator decision, rebuilt with scripts/extender_spoof. A
// resource that decodes to nothing leaves every dial with no outer name at all
// rather than the operator's, which is the deliberate fallback of A10, so a
// list that is missing or unreadable degrades instead of leaking.

// The resource is `mask || xor(gzip(one domain per line), repeat(mask))`.
const extenderSpoofMaskByteCount = 8

// A country may have a list of its own (SpoofDomainsForCountry), bundled as
// `res/extender_spoof_<cc>.bin` in the same form. It is for a network that
// routes only the names of its own country -- a whitelist-only mobile network
// -- where the names of the global list are refused on sight. A dial takes the
// list of the country its directory places it in
// (ExtenderDirectory.SpoofCountryCode), and the global list when that country
// has none. No country list is bundled yet: what a country's network lets
// through has to be measured before its list can be written.
//
// The global list and every country list are embedded as one set of files and
// read by name, so the global resource is not embedded a second time.
//
//go:embed res/extender_spoof*.bin
var extenderSpoofResources embed.FS

var (
	spoofDomainsOnce      sync.Once
	spoofDomainsStateLock sync.Mutex
	spoofDomainsValues    *spoofDomainList
	// the files the country lists are read from: the embedded resources,
	// unless a test installed others
	spoofCountryResources fs.FS = extenderSpoofResources
	// the decoded country lists by country code, read on first use. A country
	// with no resource, or one that does not decode, holds an empty list, so
	// it is looked up once
	spoofCountryDomainsValues = map[string]*spoofDomainList{}
)

// A decoded domain list as it stays in memory: the domains back to back in
// one string, and the end offset of each, sliced on demand. The global list is
// held for the whole process, and a string header per domain cost 16 bytes,
// more than most domains: an end offset costs 2 bytes while the text fits in
// 64 KiB, 4 beyond. Immutable once made, so safe for concurrent use, and
// shared: a dial draws from it (random) rather than from a copy.
type spoofDomainList struct {
	text string
	// one of the two holds an end offset per domain: ends when text fits in
	// a uint16 offset, wideEnds otherwise (or when the bound a builder was
	// made with did not)
	ends     []uint16
	wideEnds []uint32
}

// Packs spoofDomains, in order.
func newSpoofDomainList(spoofDomains []string) *spoofDomainList {
	textByteCount := 0
	for _, spoofDomain := range spoofDomains {
		textByteCount += len(spoofDomain)
	}
	var text strings.Builder
	text.Grow(textByteCount)
	list := &spoofDomainList{}
	if textByteCount <= math.MaxUint16 {
		list.ends = make([]uint16, len(spoofDomains))
	} else {
		list.wideEnds = make([]uint32, len(spoofDomains))
	}
	for i, spoofDomain := range spoofDomains {
		text.WriteString(spoofDomain)
		if list.ends != nil {
			list.ends[i] = uint16(text.Len())
		} else {
			list.wideEnds[i] = uint32(text.Len())
		}
	}
	list.text = text.String()
	return list
}

// The number of domains.
func (self *spoofDomainList) count() int {
	if self.wideEnds != nil {
		return len(self.wideEnds)
	}
	return len(self.ends)
}

// The end offset of domain i in text.
func (self *spoofDomainList) end(i int) int {
	if self.wideEnds != nil {
		return int(self.wideEnds[i])
	}
	return int(self.ends[i])
}

// Domain i, a slice of the shared text.
func (self *spoofDomainList) domain(i int) string {
	start := 0
	if 0 < i {
		start = self.end(i - 1)
	}
	return self.text[start:self.end(i)]
}

// The domains as a new slice the caller may keep. The strings share the
// list's text.
func (self *spoofDomainList) domains() []string {
	spoofDomains := make([]string, self.count())
	for i := range spoofDomains {
		spoofDomains[i] = self.domain(i)
	}
	return spoofDomains
}

// One domain drawn at random, a slice of the shared text, and "" for an empty
// or nil list. A dial draws its outer name with it (A10) rather than from a
// copy of the list, so a draw allocates nothing.
func (self *spoofDomainList) random() string {
	if self == nil {
		return ""
	}
	count := self.count()
	if count == 0 {
		return ""
	}
	return self.domain(mathrand.IntN(count))
}

// Splits plain text into the domains of its lines as ParseSpoofDomains reads
// them: one domain per line, `#` comments and blank lines dropped, trimmed,
// lowercased. Plain text may be written in pieces that end anywhere: the line
// being read is kept in line, which grows to the longest line and no more.
type spoofDomainLines struct {
	line []byte
	// whether a `#` has ended the domain of the line being read
	comment bool
}

// Reads plain text, passing on the domain of each line it ends.
func (self *spoofDomainLines) write(plainText []byte, domain func([]byte)) {
	for 0 < len(plainText) {
		line := plainText
		i := bytes.IndexByte(plainText, '\n')
		if 0 <= i {
			line = plainText[0:i]
		}
		if !self.comment {
			if j := bytes.IndexByte(line, '#'); 0 <= j {
				line = line[0:j]
				self.comment = true
			}
			self.line = append(self.line, line...)
		}
		if i < 0 {
			return
		}
		self.end(domain)
		plainText = plainText[i+1:]
	}
}

// Ends the line being read, at its newline or at the end of the text, and
// passes on its domain unless it has none. The domain is valid only for the
// call.
func (self *spoofDomainLines) end(domain func([]byte)) {
	if spoofDomain := normalizeSpoofDomainLine(self.line); 0 < len(spoofDomain) {
		domain(spoofDomain)
	}
	self.line = self.line[0:0]
	self.comment = false
}

// The domain of one line with its comment cut, trimmed and lowercased exactly
// as strings.TrimSpace and strings.ToLower do. A line of ascii is normalized
// in place: the bytes TrimSpace trims from ascii, and the letters ToLower
// changes in it. Any other line goes through those functions (unicode spaces
// and letters, invalid utf-8), at the cost of a copy.
func normalizeSpoofDomainLine(line []byte) []byte {
	for _, b := range line {
		if utf8.RuneSelf <= b {
			return []byte(strings.ToLower(strings.TrimSpace(string(line))))
		}
	}
	isSpace := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r'
	}
	start, end := 0, len(line)
	for start < end && isSpace(line[start]) {
		start += 1
	}
	for start < end && isSpace(line[end-1]) {
		end -= 1
	}
	spoofDomain := line[start:end]
	for i, b := range spoofDomain {
		if 'A' <= b && b <= 'Z' {
			spoofDomain[i] = b + ('a' - 'A')
		}
	}
	return spoofDomain
}

// Packs domains one at a time, in first-seen order and without duplicates,
// into the list it builds: the text written once, and an offset per domain,
// narrow while the text fits them. Duplicates are found with slots, an open
// addressing table of the domains by hash, each slot the index of a domain
// plus one (0 is empty), compared in full on a hash match. So nothing is
// allocated per domain -- no string, no map entry -- and nothing is copied
// out at the end.
//
// The buffers are sized up front from the bounds the builder is made with: a
// decode counts them exactly in its first pass, so the list keeps no spare
// bytes but those of duplicates. A bound that is passed costs a grown buffer,
// never a wrong list.
type spoofDomainListBuilder struct {
	text strings.Builder
	// the list built: text is set when it is done
	list  spoofDomainList
	slots []uint32
}

// A builder for at most textByteCount bytes of domains in at most domainCount
// domains.
func newSpoofDomainListBuilder(textByteCount int, domainCount int) *spoofDomainListBuilder {
	builder := &spoofDomainListBuilder{
		slots: make([]uint32, spoofDomainSlotCount(domainCount)),
	}
	builder.text.Grow(textByteCount)
	if textByteCount <= math.MaxUint16 {
		builder.list.ends = make([]uint16, 0, domainCount)
	} else {
		builder.list.wideEnds = make([]uint32, 0, domainCount)
	}
	return builder
}

// The slots for domainCount domains: a power of two, at least twice the
// count, so a probe always ends at an empty slot.
func spoofDomainSlotCount(domainCount int) int {
	slotCount := 1
	for slotCount < 2*domainCount {
		slotCount *= 2
	}
	return slotCount
}

// The 32-bit fnv-1a hash of a domain.
func spoofDomainHash[D string | []byte](spoofDomain D) uint32 {
	hash := uint32(2166136261)
	for i := 0; i < len(spoofDomain); i += 1 {
		hash ^= uint32(spoofDomain[i])
		hash *= 16777619
	}
	return hash
}

// Keeps a domain, exactly as given, unless it is one already kept.
func (self *spoofDomainListBuilder) add(spoofDomain []byte) {
	count := self.list.count()
	if len(self.slots) < 2*(count+1) {
		// past the bound the builder was made with
		text := self.text.String()
		slots := make([]uint32, max(2*len(self.slots), spoofDomainSlotCount(count+1)))
		mask := uint32(len(slots) - 1)
		for i := range count {
			j := spoofDomainHash(self.domain(text, i)) & mask
			for slots[j] != 0 {
				j = (j + 1) & mask
			}
			slots[j] = uint32(i + 1)
		}
		self.slots = slots
	}
	text := self.text.String()
	mask := uint32(len(self.slots) - 1)
	j := spoofDomainHash(spoofDomain) & mask
	for ; self.slots[j] != 0; j = (j + 1) & mask {
		if self.domain(text, int(self.slots[j]-1)) == string(spoofDomain) {
			return
		}
	}
	self.slots[j] = uint32(count + 1)
	self.text.Write(spoofDomain)
	if self.list.ends != nil && math.MaxUint16 < self.text.Len() {
		// past the bound the builder was made with
		self.list.wideEnds = make([]uint32, count, max(count+1, cap(self.list.ends)))
		for i, end := range self.list.ends {
			self.list.wideEnds[i] = uint32(end)
		}
		self.list.ends = nil
	}
	if self.list.ends != nil {
		self.list.ends = append(self.list.ends, uint16(self.text.Len()))
	} else {
		self.list.wideEnds = append(self.list.wideEnds, uint32(self.text.Len()))
	}
}

// Domain i of the domains kept, in text, the text written so far.
func (self *spoofDomainListBuilder) domain(text string, i int) string {
	start := 0
	if 0 < i {
		start = self.list.end(i - 1)
	}
	return text[start:self.list.end(i)]
}

// The list kept. The builder is done with.
func (self *spoofDomainListBuilder) done() *spoofDomainList {
	list := self.list
	list.text = self.text.String()
	return &list
}

// The read buffer of a resource decode (spoofResourceReader). A fixed cost of
// the decoder, not a tunable: it changes only how many reads a decode makes.
const spoofResourceBufferByteCount = 512

// The compressed stream of a resource, unmasked as the decompressor reads it,
// through a fixed buffer, so the resource is never copied whole. It reads
// byte by byte (flate.Reader), so the decompressor reads it as it is rather
// than through a bufio.Reader of its own.
type spoofResourceReader struct {
	resource          io.ReaderAt
	resourceByteCount int64
	mask              [extenderSpoofMaskByteCount]byte
	// the resource offset of the next byte to buffer
	offset int64
	buffer [spoofResourceBufferByteCount]byte
	// the buffered bytes not yet read are buffer[start:end]
	start int
	end   int
}

// Rewinds to the start of the compressed stream.
func (self *spoofResourceReader) reset() {
	self.offset = extenderSpoofMaskByteCount
	self.start = 0
	self.end = 0
}

// Buffers the next bytes of the resource, unmasked.
func (self *spoofResourceReader) fill() error {
	remainingByteCount := self.resourceByteCount - self.offset
	if remainingByteCount <= 0 {
		return io.EOF
	}
	buffer := self.buffer[0:min(int64(len(self.buffer)), remainingByteCount)]
	n, err := self.resource.ReadAt(buffer, self.offset)
	if n < len(buffer) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	// the mask repeats from the first byte after it
	maskOffset := self.offset - extenderSpoofMaskByteCount
	for i := range buffer {
		buffer[i] ^= self.mask[(maskOffset+int64(i))%extenderSpoofMaskByteCount]
	}
	self.offset += int64(n)
	self.start = 0
	self.end = n
	return nil
}

// The next byte of the unmasked stream (io.ByteReader).
func (self *spoofResourceReader) ReadByte() (byte, error) {
	if self.start == self.end {
		if err := self.fill(); err != nil {
			return 0, err
		}
	}
	b := self.buffer[self.start]
	self.start += 1
	return b, nil
}

// The next bytes of the unmasked stream, at most those buffered (io.Reader).
func (self *spoofResourceReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if self.start == self.end {
		if err := self.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, self.buffer[self.start:self.end])
	self.start += n
	return n, nil
}

// Decodes a resource into its packed list.
func decodeSpoofDomainList(resource []byte) (*spoofDomainList, error) {
	return decodeSpoofDomainListAt(bytes.NewReader(resource), int64(len(resource)))
}

// Decodes the resource at resourcePath. A file that can be read at an offset
// -- an embedded one, or one of the file systems tests install -- is read in
// place, so the resource is not copied; any other is read whole first.
func decodeSpoofDomainListFile(resources fs.FS, resourcePath string) (*spoofDomainList, error) {
	file, err := resources.Open(resourcePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if resource, ok := file.(io.ReaderAt); ok {
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		return decodeSpoofDomainListAt(resource, info.Size())
	}
	resourceBytes, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	return decodeSpoofDomainList(resourceBytes)
}

// Decodes a resource of resourceByteCount bytes straight into its packed list,
// in two passes over its compressed stream: the first counts the bytes and
// the domains of its lines (spoofDomainLines), and the second writes each
// domain into a builder sized by them (spoofDomainListBuilder). The decode
// keeps no copy of the resource, of the compressed stream or of the plain
// text, and no string or map entry per line. What it allocates is bounded by
// the resource: the decompressor, whose 32 KiB window the second pass reuses,
// a read buffer, a buffer of the longest line, the table of slots (at most
// four 4-byte slots a domain), and the list it returns, which is exactly its
// text and an offset per domain unless the resource repeats a domain.
//
// A gzip stream carries its plain size in its trailer, but only modulo 4 GiB
// and only for its last member, so the first pass counts rather than trusting
// it. A list past 2 GiB is refused: its offsets would not fit an int on a
// 32-bit platform.
func decodeSpoofDomainListAt(resource io.ReaderAt, resourceByteCount int64) (*spoofDomainList, error) {
	if resourceByteCount < extenderSpoofMaskByteCount {
		return nil, fmt.Errorf("spoof resource is %d bytes, expected at least %d", resourceByteCount, extenderSpoofMaskByteCount)
	}
	reader := &spoofResourceReader{
		resource:          resource,
		resourceByteCount: resourceByteCount,
	}
	if n, err := resource.ReadAt(reader.mask[:], 0); n < len(reader.mask) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	reader.reset()
	gzipReader, err := gzip.NewReader(reader)
	if err != nil {
		return nil, err
	}
	defer gzipReader.Close()
	chunk := make([]byte, spoofResourceBufferByteCount)
	lines := &spoofDomainLines{}
	readLines := func(domain func([]byte)) error {
		for {
			n, err := gzipReader.Read(chunk)
			lines.write(chunk[0:n], domain)
			if err == io.EOF {
				lines.end(domain)
				return nil
			}
			if err != nil {
				return err
			}
		}
	}

	textByteCount := int64(0)
	domainCount := 0
	err = readLines(func(spoofDomain []byte) {
		textByteCount += int64(len(spoofDomain))
		domainCount += 1
	})
	if err != nil {
		return nil, err
	}
	if math.MaxInt32 < textByteCount {
		return nil, fmt.Errorf("spoof resource list passes %d bytes", math.MaxInt32)
	}

	reader.reset()
	if err := gzipReader.Reset(reader); err != nil {
		return nil, err
	}
	builder := newSpoofDomainListBuilder(int(textByteCount), domainCount)
	if err := readLines(builder.add); err != nil {
		return nil, err
	}
	return builder.done(), nil
}

// The bundled global list, decoded on first use and then shared. An
// unreadable resource yields an empty list rather than failing a dial: a
// missing spoof list only disables random discovery.
func globalSpoofDomains() *spoofDomainList {
	spoofDomainsOnce.Do(func() {
		spoofDomains, err := decodeSpoofDomainListFile(extenderSpoofResources, SpoofResourcePath(""))
		if err != nil {
			spoofDomains = newSpoofDomainList(nil)
		}
		spoofDomainsStateLock.Lock()
		defer spoofDomainsStateLock.Unlock()
		if spoofDomainsValues == nil {
			spoofDomainsValues = spoofDomains
		}
	})
	spoofDomainsStateLock.Lock()
	defer spoofDomainsStateLock.Unlock()
	return spoofDomainsValues
}

// The bundled spoof domain list (globalSpoofDomains). The result is a copy
// the caller may keep.
func SpoofDomains() []string {
	return globalSpoofDomains().domains()
}

// Installs a synthetic list in place of the bundled one and returns the
// restore. Tests use it so no real domain appears in the repository.
func setSpoofDomainsForTest(spoofDomains []string) func() {
	// load the bundled list first, so the restore puts the real list back and
	// a later SpoofDomains does not overwrite the override. Taking the once
	// with nothing loaded would save a nil previous and leave every caller
	// after the restore with an empty list, for the rest of the process
	globalSpoofDomains()
	spoofDomainsStateLock.Lock()
	defer spoofDomainsStateLock.Unlock()
	previousSpoofDomains := spoofDomainsValues
	spoofDomainsValues = newSpoofDomainList(spoofDomains)
	return func() {
		spoofDomainsStateLock.Lock()
		defer spoofDomainsStateLock.Unlock()
		spoofDomainsValues = previousSpoofDomains
	}
}

// The resource path of a country's list, `res/extender_spoof_<cc>.bin`, and
// of the global list, `res/extender_spoof.bin`, for a code that does not
// normalize. The generator writes to it and the embedded set is read by it, so
// the two cannot name a list differently.
func SpoofResourcePath(countryCode string) string {
	if countryCode = NormalizeSpoofCountryCode(countryCode); countryCode != "" {
		return fmt.Sprintf("res/extender_spoof_%s.bin", countryCode)
	}
	return "res/extender_spoof.bin"
}

// The lower case ISO 3166-1 alpha-2 form a country's list is named by, and ""
// for anything that is not two letters: an empty or malformed code is the
// global list, never part of a file name.
func NormalizeSpoofCountryCode(countryCode string) string {
	countryCode = strings.ToLower(strings.TrimSpace(countryCode))
	if len(countryCode) != 2 {
		return ""
	}
	for i := 0; i < len(countryCode); i += 1 {
		if countryCode[i] < 'a' || 'z' < countryCode[i] {
			return ""
		}
	}
	return countryCode
}

// The spoof list of one country: its own bundled list when it has one, and
// the global list (SpoofDomains) otherwise -- for a country with no list, for
// an empty or malformed code, and for a country list that is empty or does
// not decode, since an empty country list would leave a dial with no outer
// name where the global list has one. The result is a copy the caller may
// keep; a dial that needs one name draws it with RandomSpoofDomainForCountry.
func SpoofDomainsForCountry(countryCode string) []string {
	spoofDomains, _ := spoofDomainsForCountry(countryCode)
	return spoofDomains.domains()
}

// One name drawn at random from the list SpoofDomainsForCountry answers, and
// "" when that list is empty: the outer name of one dial (A10), drawn from the
// shared list without copying it.
func RandomSpoofDomainForCountry(countryCode string) string {
	spoofDomains, _ := spoofDomainsForCountry(countryCode)
	return spoofDomains.random()
}

// The list SpoofDomainsForCountry answers, shared rather than copied, and the
// country whose list it is: the normalized code for a country's own list, ""
// for the global list. Two countries that both fall back answer the same "",
// which is what lets a strategy tell a change of list from a change of
// country.
func spoofDomainsForCountry(countryCode string) (*spoofDomainList, string) {
	if countryCode = NormalizeSpoofCountryCode(countryCode); countryCode != "" {
		if spoofDomains := countrySpoofDomains(countryCode); 0 < spoofDomains.count() {
			return spoofDomains, countryCode
		}
	}
	return globalSpoofDomains(), ""
}

// A country's bundled list, decoded on first use and then shared; empty when
// there is none. The code is already normalized.
func countrySpoofDomains(countryCode string) *spoofDomainList {
	spoofDomainsStateLock.Lock()
	defer spoofDomainsStateLock.Unlock()

	spoofDomains, ok := spoofCountryDomainsValues[countryCode]
	if !ok {
		spoofDomains = newSpoofDomainList(nil)
		if decodedSpoofDomains, err := decodeSpoofDomainListFile(spoofCountryResources, SpoofResourcePath(countryCode)); err == nil {
			spoofDomains = decodedSpoofDomains
		}
		spoofCountryDomainsValues[countryCode] = spoofDomains
	}
	return spoofDomains
}

// The countries with a bundled list, in order.
func spoofCountryCodes() []string {
	resources := func() fs.FS {
		spoofDomainsStateLock.Lock()
		defer spoofDomainsStateLock.Unlock()
		return spoofCountryResources
	}()
	resourceDir := path.Dir(SpoofResourcePath(""))
	entries, err := fs.ReadDir(resources, resourceDir)
	if err != nil {
		return []string{}
	}
	countryCodes := []string{}
	for _, entry := range entries {
		countryCode := strings.TrimSuffix(strings.TrimPrefix(entry.Name(), "extender_spoof_"), ".bin")
		// only the name the path function gives a country is a country list;
		// the global resource normalizes to no country at all
		if countryCode == "" || NormalizeSpoofCountryCode(countryCode) != countryCode ||
			path.Join(resourceDir, entry.Name()) != SpoofResourcePath(countryCode) {
			continue
		}
		countryCodes = append(countryCodes, countryCode)
	}
	return countryCodes
}

// Every bundled name: the global list, then each country's list in country
// order, deduplicated. An extender proxies the real site of any of them (A5),
// so a prober that replays the name a client of any country fronted with sees
// that site rather than a refusal, wherever the extender runs. The lists are
// merged by a builder (spoofDomainListBuilder), so no map holds every name,
// and with no country list bundled the global list is the answer.
func AllSpoofDomains() []string {
	spoofDomainLists := []*spoofDomainList{globalSpoofDomains()}
	for _, countryCode := range spoofCountryCodes() {
		spoofDomainLists = append(spoofDomainLists, countrySpoofDomains(countryCode))
	}
	if len(spoofDomainLists) == 1 {
		return spoofDomainLists[0].domains()
	}
	textByteCount := 0
	domainCount := 0
	for _, spoofDomains := range spoofDomainLists {
		textByteCount += len(spoofDomains.text)
		domainCount += spoofDomains.count()
	}
	builder := newSpoofDomainListBuilder(textByteCount, domainCount)
	// each name through one buffer, which grows to the longest
	spoofDomain := []byte{}
	for _, spoofDomains := range spoofDomainLists {
		for i := range spoofDomains.count() {
			spoofDomain = append(spoofDomain[0:0], spoofDomains.domain(i)...)
			builder.add(spoofDomain)
		}
	}
	return builder.done().domains()
}

// Installs other files in place of the embedded country lists and returns the
// restore. A test writes a country's resource with EncodeSpoofDomainsResource
// and reads it back through SpoofDomainsForCountry, so no real domain appears
// in the repository. The global list is not read from them;
// setSpoofDomainsForTest replaces that one.
func setSpoofCountryResourcesForTest(resources fs.FS) func() {
	spoofDomainsStateLock.Lock()
	defer spoofDomainsStateLock.Unlock()
	previousResources := spoofCountryResources
	previousSpoofDomainsValues := spoofCountryDomainsValues
	spoofCountryResources = resources
	spoofCountryDomainsValues = map[string]*spoofDomainList{}
	return func() {
		spoofDomainsStateLock.Lock()
		defer spoofDomainsStateLock.Unlock()
		spoofCountryResources = previousResources
		spoofCountryDomainsValues = previousSpoofDomainsValues
	}
}

// Normalizes the plain text form: one domain per line, `#` comments and blank
// lines dropped, trimmed, lowercased, deduplicated in first-seen order
// (spoofDomainListBuilder, which the resource decode writes the same way).
func ParseSpoofDomains(plainText []byte) []string {
	// counted first, as a decode counts, so the builder is sized exactly
	lines := &spoofDomainLines{}
	textByteCount := 0
	domainCount := 0
	count := func(spoofDomain []byte) {
		textByteCount += len(spoofDomain)
		domainCount += 1
	}
	lines.write(plainText, count)
	lines.end(count)
	builder := newSpoofDomainListBuilder(textByteCount, domainCount)
	lines.write(plainText, builder.add)
	lines.end(builder.add)
	return builder.done().domains()
}

// Builds the embedded resource from a domain list. The generator command uses
// it; tests use it with the decoder to pin the round trip.
func EncodeSpoofDomainsResource(spoofDomains []string) ([]byte, error) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	for _, spoofDomain := range spoofDomains {
		if _, err := writer.Write([]byte(spoofDomain + "\n")); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}

	mask := make([]byte, extenderSpoofMaskByteCount)
	if _, err := rand.Read(mask); err != nil {
		return nil, err
	}
	compressedBytes := compressed.Bytes()
	resource := make([]byte, extenderSpoofMaskByteCount+len(compressedBytes))
	copy(resource[0:extenderSpoofMaskByteCount], mask)
	for i, b := range compressedBytes {
		resource[extenderSpoofMaskByteCount+i] = b ^ mask[i%extenderSpoofMaskByteCount]
	}
	return resource, nil
}

// Recovers the domain list from the embedded resource form
// (decodeSpoofDomainList).
func DecodeSpoofDomainsResource(resource []byte) ([]string, error) {
	spoofDomains, err := decodeSpoofDomainList(resource)
	if err != nil {
		return nil, err
	}
	return spoofDomains.domains(), nil
}

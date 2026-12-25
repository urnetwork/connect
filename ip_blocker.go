package connect

// this interface is a configurable blocker for both hostnames (dns) and ips (routing)
// it is meant to be able to turn on and off and internally tune dynamically by the user
// it pulls community data sets to serve as default best data sets in ip_blocker_block.go, similar to ip_security_block.go
// ip address subnets are stored the the same way in both
// hostnames are stored as peppered SHA256 hashes, using the pepper of their data set,
// which is regenerated on each update
// the hostname check for a.b.c will check SHA256(a.b.c) exactly, then check SHA256(basename(a.b.c, 0)),
// which is the basename plus 0 extra subdomain fragments. Then it will check SHA256(basename(a.b.c, 1)),
// etc until it comes back to the exact hostname. In this way the number of hash generations and lookups depends
// on the number of fragments in the hostname. This also means a blocked hostname always blocks all its subdomains.
// the embedded data set is the fallback: while the blocker is enabled, a verified network update can
// replace it (ip_blocker_update.go). each lookup reads one data set, so a swap is atomic for every lookup.

import (
	"crypto/sha256"
	"errors"
	"net/netip"
	"sync/atomic"
)

type Blocker interface {
	BlockHost(host string) bool
	BlockIp(ip netip.Addr) bool
	Enabled() bool
	SetEnabled(enabled bool)
}

// blockerPepperLen is the length of the generated pepper. the pepper is
// regenerated on every data set update, after the community lists are
// fetched, which prevents crafting upstream list entries that collide with a
// legitimate hostname in the truncated hash space (and rotates any accidental
// collision). it is not secrecy: the hash form keeps the plain text list out
// of the source and binary, but membership is testable by anyone.
const blockerPepperLen = 32

// blockerMaxHostLen is the maximum hostname length (rfc 1035)
const blockerMaxHostLen = 253

// blockerHostRecordLen is the byte length of one hostname fingerprint: the
// leading bytes, big endian, of SHA256(pepper || hostname). it is a size /
// collision tradeoff, and must match the generator's hostRecordLen. At 6 bytes
// a random hostname collides with an entry in a 160k-entry table with
// p ≈ 160e3/2^48 ≈ 6e-10 per probe (a few probes
// per lookup). the pepper is regenerated on every data set update, so even that
// vanishing chance is transient rather than a permanently mis-blocked domain.
const blockerHostRecordLen = 6

// The leading hash byte selects a bucket; only the remaining five bytes are
// stored per record. All 48 fingerprint bits still participate in matching.
const blockerHostTailLen = blockerHostRecordLen - 1
const blockerHostBucketBytes = 257 * 4

// The version of the embedded data set: its generation time, unix seconds. The
// generated ip_blocker_block.go sets it from its init. A data file generated
// before versions existed leaves it 0, which orders below every update.
var blockerEmbeddedVersion int64

// One immutable data set: the generated tables of ip_blocker_block.go, or a
// verified network update of them (ip_blocker_update.go). Strings slice one
// read-only backing, so a data set is replaced whole and never changed in
// place.
type blockerTables struct {
	// the generation time, unix seconds. 0 is unknown and orders below every
	// update
	version int64

	pepper string

	hostData    string
	hostCount   int
	hostBuckets string

	prefixData  string
	prefixCount int

	prefix6Data  string
	prefix6Count int

	// the heap bytes the strings keep alive: a network update's file, or 0
	// for the embedded tables, which are read-only data of the binary
	heldByteCount int64
}

// dataBlocker is the default `Blocker` over packed, read-only data tables
// (the generated community data sets in ip_blocker_block.go, or a verified
// update of them). the hostname table is searched with peppered hashes
// assembled in a stack buffer, and the ip tables use the same packed range
// format and searches (ip_util.go) as the security tables, so lookups allocate
// nothing on the ascii hot path. Lookups and SetEnabled are safe for
// concurrent use; at most one `BlockerUpdater` replaces the tables.
type dataBlocker struct {
	// read on every lookup without a lock. SetEnabled writes it inside the
	// update of enabledValue, so the two always agree
	enabled atomic.Bool
	// the enabled state with its change notification, for the updater
	enabledValue *MonitorValue[bool]

	// each lookup loads the data set once
	tables atomic.Pointer[blockerTables]
}

// NewBlockerWithDefaults returns a `Blocker` over the generated default
// community data sets (ip_blocker_block.go, regenerate with blocker/main.go).
// the blocker starts disabled; the owner seeds the initial state.
func NewBlockerWithDefaults() Blocker {
	tables, err := newBlockerTables(
		blockerEmbeddedVersion,
		blockerPepper,
		blockerBlockedHostData, blockerBlockedHostCount,
		blockerBlockedHostBuckets,
		blockerBlockedPrefixData, blockerBlockedPrefixCount,
		blockerBlockedPrefix6Data, blockerBlockedPrefix6Count,
	)
	if err != nil {
		panic(err.Error())
	}
	return newBlockerWithTables(tables)
}

func newBlockerWithData(
	pepper string,
	hostData string, hostCount int,
	hostBuckets string,
	prefixData string, prefixCount int,
	prefix6Data string, prefix6Count int,
) *dataBlocker {
	tables, err := newBlockerTables(0, pepper, hostData, hostCount, hostBuckets, prefixData, prefixCount, prefix6Data, prefix6Count)
	if err != nil {
		panic(err.Error())
	}
	return newBlockerWithTables(tables)
}

func newBlockerWithTables(tables *blockerTables) *dataBlocker {
	blocker := &dataBlocker{
		enabledValue: NewMonitorValue(false),
	}
	blocker.tables.Store(tables)
	return blocker
}

// Checks the packed lengths and the bucket index, which every lookup relies on
// to stay in bounds. Record order is checked only for network data
// (checkBlockerTablesOrder); the embedded tables are pinned by
// TestBlockerGeneratedTables.
func newBlockerTables(
	version int64,
	pepper string,
	hostData string, hostCount int,
	hostBuckets string,
	prefixData string, prefixCount int,
	prefix6Data string, prefix6Count int,
) (*blockerTables, error) {
	if len(pepper) != blockerPepperLen {
		return nil, errors.New("blocker pepper must be exactly blockerPepperLen bytes")
	}
	if hostCount < 0 || len(hostData) != hostCount*blockerHostTailLen {
		return nil, errors.New("blocker host data length does not match the record count")
	}
	if len(hostBuckets) != blockerHostBucketBytes {
		return nil, errors.New("blocker host bucket index length is invalid")
	}
	previous := uint64(0)
	for i := 0; i <= 256; i++ {
		offset := beN(hostBuckets, i*4, 4)
		if offset < previous || uint64(hostCount) < offset || (i == 0 && offset != 0) || (i == 256 && offset != uint64(hostCount)) {
			return nil, errors.New("blocker host bucket offsets are invalid")
		}
		previous = offset
	}
	if prefixCount < 0 || len(prefixData) != prefixCount*8 {
		return nil, errors.New("blocker ipv4 data length does not match the record count")
	}
	if prefix6Count < 0 || len(prefix6Data) != prefix6Count*32 {
		return nil, errors.New("blocker ipv6 data length does not match the record count")
	}
	return &blockerTables{
		version:      version,
		pepper:       pepper,
		hostData:     hostData,
		hostCount:    hostCount,
		hostBuckets:  hostBuckets,
		prefixData:   prefixData,
		prefixCount:  prefixCount,
		prefix6Data:  prefix6Data,
		prefix6Count: prefix6Count,
	}, nil
}

// Checks what the binary searches assume: host tails strictly increase within
// each bucket, and ip ranges are ordered, with lo <= hi, and pairwise
// disjoint.
func checkBlockerTablesOrder(tables *blockerTables) error {
	for bucket := 0; bucket < 256; bucket++ {
		start := int(beN(tables.hostBuckets, bucket*4, 4))
		end := int(beN(tables.hostBuckets, (bucket+1)*4, 4))
		for i := start + 1; i < end; i++ {
			if beN(tables.hostData, i*blockerHostTailLen, blockerHostTailLen) <= beN(tables.hostData, (i-1)*blockerHostTailLen, blockerHostTailLen) {
				return errors.New("blocker host records are not strictly increasing")
			}
		}
	}
	var previousHi uint64
	for i := 0; i < tables.prefixCount; i++ {
		lo := beN(tables.prefixData, i*8, 4)
		hi := beN(tables.prefixData, i*8+4, 4)
		if hi < lo || (0 < i && lo <= previousHi) {
			return errors.New("blocker ipv4 ranges are not ordered and disjoint")
		}
		previousHi = hi
	}
	var previousHiHi, previousHiLo uint64
	for i := 0; i < tables.prefix6Count; i++ {
		o := i * 32
		loHi := be64(tables.prefix6Data, o)
		loLo := be64(tables.prefix6Data, o+8)
		hiHi := be64(tables.prefix6Data, o+16)
		hiLo := be64(tables.prefix6Data, o+24)
		if hiHi < loHi || (hiHi == loHi && hiLo < loLo) {
			return errors.New("blocker ipv6 ranges are not ordered and disjoint")
		}
		if 0 < i && (loHi < previousHiHi || (loHi == previousHiHi && loLo <= previousHiLo)) {
			return errors.New("blocker ipv6 ranges are not ordered and disjoint")
		}
		previousHiHi, previousHiLo = hiHi, hiLo
	}
	return nil
}

func (self *dataBlocker) Enabled() bool {
	return self.enabled.Load()
}

func (self *dataBlocker) SetEnabled(enabled bool) {
	self.enabledValue.Update(func(bool) bool {
		self.enabled.Store(enabled)
		return enabled
	})
}

// The version of the data set lookups use now.
func (self *dataBlocker) version() int64 {
	return self.tables.Load().version
}

// BlockHost reports whether the hostname or any of its parent domains is in
// the blocked set (a blocked hostname always blocks all its subdomains).
// the input is normalized the same way as the data set: one trailing dot
// stripped, ascii lower cased, unicode mapped to punycode. malformed inputs
// and ip literals return false. ascii lookups allocate nothing.
func (self *dataBlocker) BlockHost(host string) bool {
	if !self.enabled.Load() {
		return false
	}
	tables := self.tables.Load()
	if tables.hostCount == 0 {
		return false
	}

	n := len(host)
	if 0 < n && host[n-1] == '.' {
		host = host[:n-1]
		n -= 1
	}
	if n == 0 || blockerMaxHostLen < n || host[n-1] == '.' {
		return false
	}

	// normalize into a stack buffer: lower case ascii, reject bytes that can
	// never appear in a hostname, and validate the dot structure
	var nameBuf [blockerMaxHostLen]byte
	ascii := true
	digitsDotsOnly := true
	for i := 0; i < n; i += 1 {
		c := host[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c < '!' || c == 0x7f || c == ':' {
			// control, space, delete, or a port/ipv6 separator
			return false
		}
		if c == '.' && (i == 0 || host[i-1] == '.') {
			// leading dot or empty label
			return false
		}
		if c != '.' && (c < '0' || '9' < c) {
			digitsDotsOnly = false
		}
		if 0x80 <= c {
			ascii = false
		}
		nameBuf[i] = c
	}
	if digitsDotsOnly {
		// an ipv4 literal is not a hostname (ips are matched by BlockIp)
		return false
	}
	if !ascii {
		// unicode hostname: match the data set's punycode form (allocates; rare)
		punycode, err := Punycode(string(nameBuf[:n]))
		if err != nil || len(punycode) == 0 || blockerMaxHostLen < len(punycode) {
			return false
		}
		n = copy(nameBuf[:], punycode)
	}
	name := nameBuf[:n]

	var hashBuf [blockerPepperLen + blockerMaxHostLen]byte
	copy(hashBuf[:blockerPepperLen], tables.pepper)

	// the exact hostname first
	if tables.blockHash(&hashBuf, name) {
		return true
	}
	// then the basename (the two label suffix) plus 0, 1, ... extra subdomain
	// fragments, until it comes back to the exact hostname. one label
	// suffixes are not checked: the generator rejects public suffix entries.
	var dots [blockerMaxHostLen/2 + 1]int
	nd := 0
	for i := 0; i < n; i += 1 {
		if name[i] == '.' {
			dots[nd] = i
			nd += 1
		}
	}
	for j := nd - 2; 0 <= j; j -= 1 {
		if tables.blockHash(&hashBuf, name[dots[j]+1:]) {
			return true
		}
	}
	return false
}

// blockHash tests one candidate name against the hash table. hashBuf holds
// the pepper in its first blockerPepperLen bytes; the candidate is copied
// after it so the digest input is contiguous and stack resident.
func (self *blockerTables) blockHash(hashBuf *[blockerPepperLen + blockerMaxHostLen]byte, name []byte) bool {
	m := copy(hashBuf[blockerPepperLen:], name)
	sum := sha256.Sum256(hashBuf[:blockerPepperLen+m])
	// the leading blockerHostRecordLen digest bytes, big endian — the same
	// construction the generator packs (blocker/main.go hashHost)
	var key uint64
	for i := 0; i < blockerHostRecordLen; i += 1 {
		key = key<<8 | uint64(sum[i])
	}
	return self.containsHostHash(key)
}

func (self *blockerTables) containsHostHash(key uint64) bool {
	bucket := int(key >> (8 * blockerHostTailLen))
	start := int(beN(self.hostBuckets, bucket*4, 4))
	end := int(beN(self.hostBuckets, (bucket+1)*4, 4))
	tail := key & ((1 << (8 * blockerHostTailLen)) - 1)
	return searchHash(self.hostData[start*blockerHostTailLen:end*blockerHostTailLen], end-start, blockerHostTailLen, tail)
}

// Tests one fingerprint against the data set lookups use now.
func (self *dataBlocker) containsHostHash(key uint64) bool {
	return self.tables.Load().containsHostHash(key)
}

// BlockIp reports whether the address falls in a blocked range. the tables
// use the same packed range format and searches (ip_util.go) as the security
// tables.
func (self *dataBlocker) BlockIp(ip netip.Addr) bool {
	if !self.enabled.Load() {
		return false
	}
	tables := self.tables.Load()
	ip = ip.Unmap()
	if ip.Is4() {
		if tables.prefixCount == 0 {
			return false
		}
		b := ip.As4()
		u := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
		return searchRange4(tables.prefixData, tables.prefixCount, u)
	}
	if ip.Is6() {
		if tables.prefix6Count == 0 {
			return false
		}
		b := ip.As16()
		return searchRange6(
			tables.prefix6Data,
			tables.prefix6Count,
			uint64(b[0])<<56|uint64(b[1])<<48|uint64(b[2])<<40|uint64(b[3])<<32|
				uint64(b[4])<<24|uint64(b[5])<<16|uint64(b[6])<<8|uint64(b[7]),
			uint64(b[8])<<56|uint64(b[9])<<48|uint64(b[10])<<40|uint64(b[11])<<32|
				uint64(b[12])<<24|uint64(b[13])<<16|uint64(b[14])<<8|uint64(b[15]),
		)
	}
	// the zero Addr
	return false
}

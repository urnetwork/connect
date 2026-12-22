package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
	"unsafe"
)

// Network updates of the blocker data set (ip_blocker_update.go): the signed
// file, verification, no rollback, the size cap, the swap, the cache, and the
// updater's schedule and enabled gating. Keys here come from fixed test seeds
// and are never production keys; times come from an injected clock.

// a second data set's pepper: every generated data set has its own
const blockerUpdateTestPepper = "fedcba9876543210fedcba9876543210"

var blockerUpdateTestNow = time.Unix(1_800_000_000, 0)

func blockerUpdateTestKey(seed byte) (ed25519.PublicKey, ed25519.PrivateKey) {
	privateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	return privateKey.Public().(ed25519.PublicKey), privateKey
}

func blockerUpdateTestPayload(t *testing.T, version int64, pepper string, names []string, r4 [][2]uint32) []byte {
	t.Helper()
	hostData, _, hostBuckets := blockerTestHostTable(pepper, names)
	prefixData, _ := blockerTestPack4(r4)
	payload, err := EncodeBlockerUpdatePayload(&BlockerUpdateTables{
		Version:     version,
		Pepper:      pepper,
		HostBuckets: hostBuckets,
		HostData:    hostData,
		PrefixData:  prefixData,
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func blockerUpdateTestFile(t *testing.T, privateKey ed25519.PrivateKey, version int64, names []string, r4 [][2]uint32) []byte {
	t.Helper()
	signed, err := SignBlockerUpdate(blockerUpdateTestPayload(t, version, blockerUpdateTestPepper, names, r4), privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// An enabled blocker whose data set, the one it was built with, stands in for
// the embedded data set.
func blockerUpdateTestBlocker(t *testing.T, version int64, names []string, r4 [][2]uint32) *dataBlocker {
	t.Helper()
	hostData, hostCount, hostBuckets := blockerTestHostTable(blockerTestPepper, names)
	prefixData, prefixCount := blockerTestPack4(r4)
	tables, err := newBlockerTables(version, blockerTestPepper, hostData, hostCount, hostBuckets, prefixData, prefixCount, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	blocker := newBlockerWithTables(tables)
	blocker.SetEnabled(true)
	return blocker
}

// records the logs that always emit; verbose levels are off
type blockerUpdateTestLogger struct {
	Logger
	stateLock sync.Mutex
	messages  []string
}

func (self *blockerUpdateTestLogger) Infof(format string, args ...any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.messages = append(self.messages, fmt.Sprintf(format, args...))
}

func (self *blockerUpdateTestLogger) Warningf(format string, args ...any) {
	self.Infof(format, args...)
}

func (self *blockerUpdateTestLogger) Errorf(format string, args ...any) {
	self.Infof(format, args...)
}

func (self *blockerUpdateTestLogger) snapshot() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.messages)
}

// An updater that is not running, on a fixed clock with no jitter, trusting
// publicKey.
func blockerUpdateTestUpdater(t *testing.T, blocker *dataBlocker, publicKey ed25519.PublicKey, fetch BlockerUpdateFetchFunction) (*BlockerUpdater, *blockerUpdateTestLogger) {
	t.Helper()
	log := &blockerUpdateTestLogger{Logger: NewNoopLogger()}
	settings := DefaultBlockerUpdateSettings()
	settings.PublicKeys = []ed25519.PublicKey{publicKey}
	settings.Log = log
	updater := newBlockerUpdaterWithoutRun(context.Background(), blocker, fetch, t.TempDir(), settings)
	if updater == nil {
		t.Fatal("no updater for a trusted key and a storage directory")
	}
	t.Cleanup(updater.Close)
	updater.now = func() time.Time {
		return blockerUpdateTestNow
	}
	updater.randDuration = func(time.Duration) time.Duration {
		return 0
	}
	return updater, log
}

func blockerUpdateTestServe(file *[]byte) BlockerUpdateFetchFunction {
	return func(ctx context.Context, currentVersion int64) ([]byte, error) {
		return *file, nil
	}
}

func blockerUpdateTestCachePath(updater *BlockerUpdater) string {
	return filepath.Join(updater.storageDir, blockerUpdateCacheFileName)
}

func blockerUpdateTestAssertNoCache(t *testing.T, updater *BlockerUpdater) {
	t.Helper()
	if _, err := os.Stat(blockerUpdateTestCachePath(updater)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cache file present (%v), want none", err)
	}
}

// Only a file signed by a trusted key, whole and unmodified, verifies.
func TestBlockerUpdateSignature(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	otherPublicKey, otherPrivateKey := blockerUpdateTestKey(2)
	maxBytes := DefaultBlockerUpdateSettings().MaxFileBytes
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"network.example"}, nil)

	update, err := ParseBlockerUpdate(file, []ed25519.PublicKey{publicKey}, maxBytes)
	if err != nil {
		t.Fatalf("good signature refused: %v", err)
	}
	AssertEqual(t, int64(200), update.Version())
	// any one trusted key verifies, so a key can be rotated in
	if _, err := ParseBlockerUpdate(file, []ed25519.PublicKey{otherPublicKey, publicKey}, maxBytes); err != nil {
		t.Fatalf("good signature refused among two trusted keys: %v", err)
	}

	assertRefused := func(name string, data []byte, publicKeys []ed25519.PublicKey, want error) {
		t.Helper()
		_, err := ParseBlockerUpdate(data, publicKeys, maxBytes)
		if err == nil {
			t.Fatalf("%s: verified, want refused", name)
		}
		if want != nil && !errors.Is(err, want) {
			t.Fatalf("%s: refused with %v, want %v", name, err, want)
		}
	}
	assertRefused("wrong key", file, []ed25519.PublicKey{otherPublicKey}, errBlockerUpdateSignature)
	assertRefused("no trusted key", file, nil, errBlockerUpdateSignature)
	assertRefused("signed by an untrusted key",
		blockerUpdateTestFile(t, otherPrivateKey, 200, []string{"network.example"}, nil),
		[]ed25519.PublicKey{publicKey}, errBlockerUpdateSignature)

	badSignature := slices.Clone(file)
	badSignature[len(badSignature)-1] ^= 0x01
	assertRefused("bad signature", badSignature, []ed25519.PublicKey{publicKey}, errBlockerUpdateSignature)

	tamperedVersion := slices.Clone(file)
	binary.BigEndian.PutUint64(tamperedVersion[len(blockerUpdateMagic):], 900)
	assertRefused("version changed after signing", tamperedVersion, []ed25519.PublicKey{publicKey}, errBlockerUpdateSignature)

	tamperedData := slices.Clone(file)
	tamperedData[blockerUpdateHeaderLen+blockerHostBucketBytes] ^= 0x01
	assertRefused("data changed after signing", tamperedData, []ed25519.PublicKey{publicKey}, errBlockerUpdateSignature)

	for _, n := range []int{0, 1, len(blockerUpdateMagic), blockerUpdateHeaderLen, len(file) - ed25519.SignatureSize, len(file) - 1} {
		assertRefused(fmt.Sprintf("truncated to %d bytes", n), file[:n], []ed25519.PublicKey{publicKey}, nil)
	}
	assertRefused("one byte appended", append(slices.Clone(file), 0), []ed25519.PublicKey{publicKey}, nil)
}

// A trusted signature does not make a malformed data set acceptable: the
// counts must account for every byte and records must be in search order.
func TestBlockerUpdateSignedStructure(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	maxBytes := DefaultBlockerUpdateSettings().MaxFileBytes
	resign := func(payload []byte) []byte {
		return append(slices.Clone(payload), ed25519.Sign(privateKey, payload)...)
	}
	payload := blockerUpdateTestPayload(t, 200, blockerUpdateTestPepper, []string{"a.example", "b.example"}, [][2]uint32{{10, 20}, {30, 40}})

	countOffset := len(blockerUpdateMagic) + 8 + blockerPepperLen
	for name, mutate := range map[string]func([]byte){
		"host count too high":   func(p []byte) { binary.BigEndian.PutUint32(p[countOffset:], 3) },
		"v4 count too low":      func(p []byte) { binary.BigEndian.PutUint32(p[countOffset+4:], 1) },
		"v6 count without data": func(p []byte) { binary.BigEndian.PutUint32(p[countOffset+8:], 1) },
		"zero version":          func(p []byte) { binary.BigEndian.PutUint64(p[len(blockerUpdateMagic):], 0) },
		"negative version":      func(p []byte) { binary.BigEndian.PutUint64(p[len(blockerUpdateMagic):], 1<<63) },
		"bad magic":             func(p []byte) { p[0] = 'X' },
		"v4 ranges out of order": func(p []byte) {
			o := len(p) - 16
			copy(p[o:o+8], []byte{0, 0, 0, 30, 0, 0, 0, 40})
			copy(p[o+8:], []byte{0, 0, 0, 10, 0, 0, 0, 20})
		},
	} {
		mutated := slices.Clone(payload)
		mutate(mutated)
		if _, err := ParseBlockerUpdate(resign(mutated), []ed25519.PublicKey{publicKey}, maxBytes); !errors.Is(err, errBlockerUpdateMalformed) {
			t.Errorf("%s: %v, want malformed", name, err)
		}
		// and the signer refuses to sign it
		if _, err := SignBlockerUpdate(mutated, privateKey); err == nil {
			t.Errorf("%s: signed a malformed payload", name)
		}
	}
	// the generator never encodes an unordered or unversioned data set
	if _, err := EncodeBlockerUpdatePayload(&BlockerUpdateTables{
		Version:     0,
		Pepper:      blockerUpdateTestPepper,
		HostBuckets: strings.Repeat("\x00", blockerHostBucketBytes),
	}); err == nil {
		t.Fatal("encoded a data set with no version")
	}
	if _, err := SignBlockerUpdate(payload, privateKey[:10]); err == nil {
		t.Fatal("signed with a truncated private key")
	}
}

// The updater never replaces a data set with an older or equal version, from
// the network or from its cache, and names the version it holds to the server.
func TestBlockerUpdateRefusesRollback(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 200, []string{"embedded.example"}, nil)
	var served []byte
	var fetchVersions []int64
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, func(ctx context.Context, currentVersion int64) ([]byte, error) {
		fetchVersions = append(fetchVersions, currentVersion)
		return served, nil
	})

	for _, version := range []int64{150, 200} {
		served = blockerUpdateTestFile(t, privateKey, version, []string{"stale.example"}, nil)
		if err := updater.check(); err != nil {
			t.Fatalf("version %d: %v", version, err)
		}
		AssertEqual(t, int64(200), blocker.version())
		AssertEqual(t, true, blocker.BlockHost("embedded.example"))
		AssertEqual(t, false, blocker.BlockHost("stale.example"))
		blockerUpdateTestAssertNoCache(t, updater)
	}

	served = blockerUpdateTestFile(t, privateKey, 300, []string{"newer.example"}, nil)
	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, int64(300), blocker.version())
	// the applied version is the floor now
	served = blockerUpdateTestFile(t, privateKey, 250, []string{"stale.example"}, nil)
	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, int64(300), blocker.version())
	AssertEqual(t, true, blocker.BlockHost("newer.example"))
	AssertEqual(t, false, blocker.BlockHost("stale.example"))
	AssertEqual(t, []int64{200, 200, 200, 300}, fetchVersions)

	// a cached file older than the embedded data set (an app update brought
	// newer data) is dropped at load
	fresh := blockerUpdateTestBlocker(t, 400, []string{"embedded.example"}, nil)
	freshUpdater, _ := blockerUpdateTestUpdater(t, fresh, publicKey, blockerUpdateTestServe(&served))
	if err := os.WriteFile(blockerUpdateTestCachePath(freshUpdater), blockerUpdateTestFile(t, privateKey, 300, []string{"newer.example"}, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	freshUpdater.loadCache()
	AssertEqual(t, int64(400), fresh.version())
	AssertEqual(t, false, fresh.BlockHost("newer.example"))
	blockerUpdateTestAssertNoCache(t, freshUpdater)
}

// The size cap holds for a download and for the cache, at the exact boundary.
func TestBlockerUpdateSizeCap(t *testing.T) {
	AssertEqual(t, 2*1024*1024, DefaultBlockerUpdateSettings().MaxFileBytes)
	publicKey, privateKey := blockerUpdateTestKey(1)
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"network.example"}, nil)

	if _, err := ParseBlockerUpdate(file, []ed25519.PublicKey{publicKey}, len(file)); err != nil {
		t.Fatalf("a file at the cap refused: %v", err)
	}
	if _, err := ParseBlockerUpdate(file, []ed25519.PublicKey{publicKey}, len(file)-1); !errors.Is(err, errBlockerUpdateTooLarge) {
		t.Fatalf("a file over the cap: %v, want too large", err)
	}

	blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&file))
	updater.settings.MaxFileBytes = len(file) - 1
	if err := updater.check(); !errors.Is(err, errBlockerUpdateTooLarge) {
		t.Fatalf("download over the cap: %v, want too large", err)
	}
	AssertEqual(t, int64(100), blocker.version())
	blockerUpdateTestAssertNoCache(t, updater)

	// a download over the default cap, whatever it holds
	oversized := make([]byte, DefaultBlockerUpdateSettings().MaxFileBytes+1)
	copy(oversized, file)
	updater.settings.MaxFileBytes = DefaultBlockerUpdateSettings().MaxFileBytes
	if err := blockerUpdateTestServeAndCheck(updater, oversized); !errors.Is(err, errBlockerUpdateTooLarge) {
		t.Fatalf("oversized download: %v, want too large", err)
	}

	// a cached file over the cap is dropped without being applied
	updater.settings.MaxFileBytes = len(file) - 1
	if err := os.WriteFile(blockerUpdateTestCachePath(updater), file, 0o644); err != nil {
		t.Fatal(err)
	}
	updater.loadCache()
	AssertEqual(t, int64(100), blocker.version())
	AssertEqual(t, false, blocker.BlockHost("network.example"))
	blockerUpdateTestAssertNoCache(t, updater)
}

func blockerUpdateTestServeAndCheck(updater *BlockerUpdater, file []byte) error {
	updater.fetch = blockerUpdateTestServe(&file)
	return updater.check()
}

// counts the bytes a read returns
type blockerUpdateTestCountingReader struct {
	reader    io.Reader
	readCount int
}

func (self *blockerUpdateTestCountingReader) Read(p []byte) (int, error) {
	n, err := self.reader.Read(p)
	self.readCount += n
	return n, err
}

// A read sized from the file takes one buffer of the size and a byte, and
// stays right when the file grows or shrinks between its size and its read:
// all of it is read, and a file grown past the limit fails without a read
// past limit+1 bytes.
func TestBlockerUpdateReadWithLimit(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), 64)
	limit := 2 * len(content)
	for _, size := range []int{len(content), 0, len(content) / 3, len(content) - 1, len(content) + 1, 4 * len(content)} {
		data, err := readWithLimit(iotest.HalfReader(bytes.NewReader(content)), size, limit)
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(content, data) {
			t.Fatalf("size %d: read %d bytes, want the %d of the reader", size, len(data), len(content))
		}
		if size == len(content) {
			// the byte past the size saw the end
			AssertEqual(t, len(content)+1, cap(data))
		}
	}

	// grown past the limit: refused, reading at most limit+1 bytes
	grown := bytes.Repeat(content, 8)
	for _, size := range []int{len(content), limit, 0} {
		reader := &blockerUpdateTestCountingReader{reader: iotest.HalfReader(bytes.NewReader(grown))}
		if _, err := readWithLimit(reader, size, limit); !errors.Is(err, errBlockerUpdateTooLarge) {
			t.Fatalf("size %d, grown past the limit: %v, want too large", size, err)
		}
		if limit+1 < reader.readCount {
			t.Fatalf("size %d, grown past the limit: read %d bytes, want at most %d", size, reader.readCount, limit+1)
		}
	}
	// exactly at the limit
	data, err := readWithLimit(bytes.NewReader(grown[:limit]), len(content), limit)
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, limit, len(data))

	// a file over the limit fails on its size, and one at the limit reads
	// whole
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readFileWithLimit(path, len(content)-1); !errors.Is(err, errBlockerUpdateTooLarge) {
		t.Fatalf("a file over the limit: %v, want too large", err)
	}
	data, err = readFileWithLimit(path, len(content))
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, true, bytes.Equal(content, data))
	AssertEqual(t, len(content)+1, cap(data))
}

// The applied update's file is counted: 0 for the embedded data set, the
// fetched body or the cache read the data set slices once applied, and 0
// again when a disable releases it.
func TestBlockerUpdateHeldByteCount(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"network.example"}, nil)
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&file))
	AssertEqual(t, ByteCount(0), updater.HeldByteCount())

	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, int64(200), blocker.version())
	AssertEqual(t, ByteCount(cap(file)), updater.HeldByteCount())

	updater.release()
	AssertEqual(t, true, blocker.tables.Load() == updater.baseTables)
	AssertEqual(t, ByteCount(0), updater.HeldByteCount())

	// the cache read: the file and the byte that saw its end
	updater.loadCache()
	AssertEqual(t, int64(200), blocker.version())
	AssertEqual(t, ByteCount(len(file)+1), updater.HeldByteCount())

	// a check that keeps the data set adds nothing
	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, ByteCount(len(file)+1), updater.HeldByteCount())

	var noUpdater *BlockerUpdater
	AssertEqual(t, ByteCount(0), noUpdater.HeldByteCount())
}

// The data set slices the fetched body in place, unless the body's spare
// capacity is over MaxSpareByteCount: then it slices one copy of the body's
// length, and the body's capacity is not kept.
func TestBlockerUpdateSpareCapacity(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"network.example"}, nil)
	maxSpareByteCount := DefaultBlockerUpdateSettings().MaxSpareByteCount
	for _, spare := range []int{0, 1024, maxSpareByteCount, maxSpareByteCount + 1, 4 * maxSpareByteCount} {
		blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
		body := make([]byte, len(file), len(file)+spare)
		copy(body, file)
		updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&body))
		if err := updater.check(); err != nil {
			t.Fatalf("spare %d: %v", spare, err)
		}
		inPlace := unsafe.StringData(blocker.tables.Load().pepper) == &body[len(blockerUpdateMagic)+8]
		if spare <= updater.settings.MaxSpareByteCount {
			if !inPlace {
				t.Errorf("spare %d: the data set copied the body", spare)
			}
			AssertEqual(t, ByteCount(cap(body)), updater.HeldByteCount())
		} else {
			if inPlace {
				t.Errorf("spare %d: the data set keeps the body's spare capacity", spare)
			}
			if held := updater.HeldByteCount(); held < ByteCount(len(body)) || ByteCount(len(body)+updater.settings.MaxSpareByteCount) < held {
				t.Errorf("spare %d: holds %d bytes for a %d-byte body", spare, held, len(body))
			}
			// the copy is the data set's own
			clear(body)
		}
		AssertEqual(t, true, blocker.BlockHost("network.example"))
		AssertEqual(t, false, blocker.BlockHost("embedded.example"))
	}
}

// The exported parse and sign leave the caller's slice the caller's: a parsed
// data set is a copy that outlives a change to the file, and signing only
// reads the payload.
func TestBlockerUpdateParseAndSignLeaveTheCallerSlice(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	payload := blockerUpdateTestPayload(t, 200, blockerUpdateTestPepper, []string{"network.example"}, nil)
	original := slices.Clone(payload)
	file, err := SignBlockerUpdate(payload, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, true, bytes.Equal(original, payload))

	update, err := ParseBlockerUpdate(file, []ed25519.PublicKey{publicKey}, DefaultBlockerUpdateSettings().MaxFileBytes)
	if err != nil {
		t.Fatal(err)
	}
	clear(file)
	blocker := newBlockerWithTables(update.tables)
	blocker.SetEnabled(true)
	AssertEqual(t, int64(200), update.Version())
	AssertEqual(t, true, blocker.BlockHost("network.example"))
	AssertEqual(t, blockerUpdateTestPepper, update.tables.pepper)
}

// After a swap, a host or address only in the new list is blocked and one
// only in the old list is not; lookups on the new data set allocate nothing.
func TestBlockerUpdateSwapReplacesData(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	oldRanges := [][2]uint32{{blockerTestIp4("198.51.100.0"), blockerTestIp4("198.51.100.255")}}
	newRanges := [][2]uint32{{blockerTestIp4("203.0.113.0"), blockerTestIp4("203.0.113.255")}}
	blocker := blockerUpdateTestBlocker(t, 100, []string{"old-only.example", "both.example"}, oldRanges)
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"new-only.example", "both.example"}, newRanges)
	updater, log := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&file))

	AssertEqual(t, true, blocker.BlockHost("old-only.example"))
	AssertEqual(t, false, blocker.BlockHost("new-only.example"))
	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, int64(200), blocker.version())
	for host, want := range map[string]bool{
		"new-only.example":     true,
		"sub.new-only.example": true,
		"both.example":         true,
		"old-only.example":     false,
		"sub.old-only.example": false,
	} {
		if got := blocker.BlockHost(host); got != want {
			t.Errorf("BlockHost(%s) = %t after the swap, want %t", host, got, want)
		}
	}
	AssertEqual(t, true, blocker.BlockIp(netip.MustParseAddr("203.0.113.9")))
	AssertEqual(t, false, blocker.BlockIp(netip.MustParseAddr("198.51.100.9")))
	// the cache holds exactly the verified file
	cached, err := os.ReadFile(blockerUpdateTestCachePath(updater))
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, true, bytes.Equal(file, cached))
	AssertEqual(t, 0, len(log.snapshot()))

	addr := netip.MustParseAddr("203.0.113.9")
	if allocs := testing.AllocsPerRun(1000, func() {
		blockerTestSink = blocker.BlockHost("a.b.new-only.example") || blocker.BlockIp(addr)
	}); allocs != 0 {
		t.Fatalf("lookups on an updated data set allocated %v times per run, want 0", allocs)
	}
}

// Concurrent lookups during swaps each read one whole data set.
func TestBlockerUpdateSwapConcurrentLookups(t *testing.T) {
	_, privateKey := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, []string{"a.example"}, nil)
	update, err := ParseBlockerUpdate(blockerUpdateTestFile(t, privateKey, 200, []string{"b.example"}, nil), []ed25519.PublicKey{privateKey.Public().(ed25519.PublicKey)}, DefaultBlockerUpdateSettings().MaxFileBytes)
	if err != nil {
		t.Fatal(err)
	}
	base := blocker.tables.Load()
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				// exactly one of the two data sets answers each pair of
				// lookups through one load
				tables := blocker.tables.Load()
				if tables != base && tables != update.tables {
					t.Error("a lookup saw a data set that was never stored")
					return
				}
				_ = blocker.BlockHost("a.example")
				_ = blocker.BlockHost("b.example")
			}
		}()
	}
	for i := range 2000 {
		if i%2 == 0 {
			blocker.tables.Store(update.tables)
		} else {
			blocker.tables.Store(base)
		}
	}
	close(done)
	wg.Wait()
}

// A cached file that does not verify, or is cut short, falls back to the
// embedded data set and is removed; a good one applies.
func TestBlockerUpdateCorruptCacheFallsBack(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	_, otherPrivateKey := blockerUpdateTestKey(2)
	good := blockerUpdateTestFile(t, privateKey, 200, []string{"cached.example"}, nil)
	flipped := slices.Clone(good)
	flipped[len(flipped)/2] ^= 0x40

	for name, content := range map[string][]byte{
		"empty":            {},
		"garbage":          []byte("not a blocker update\n"),
		"truncated":        good[:len(good)-7],
		"flipped bit":      flipped,
		"another key":      blockerUpdateTestFile(t, otherPrivateKey, 200, []string{"cached.example"}, nil),
		"magic only":       []byte(blockerUpdateMagic),
		"header and zeros": append([]byte(blockerUpdateMagic), make([]byte, blockerUpdateHeaderLen+blockerHostBucketBytes+ed25519.SignatureSize)...),
	} {
		blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
		var served []byte
		updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&served))
		if err := os.WriteFile(blockerUpdateTestCachePath(updater), content, 0o644); err != nil {
			t.Fatal(err)
		}
		updater.loadCache()
		if blocker.tables.Load() != updater.baseTables || !blocker.BlockHost("embedded.example") || blocker.BlockHost("cached.example") {
			t.Errorf("%s: the blocker did not keep the embedded data set", name)
		}
		if _, err := os.Stat(blockerUpdateTestCachePath(updater)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the corrupt cache was kept", name)
		}
	}

	blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
	var served []byte
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&served))
	if err := os.WriteFile(blockerUpdateTestCachePath(updater), good, 0o644); err != nil {
		t.Fatal(err)
	}
	updater.loadCache()
	AssertEqual(t, int64(200), blocker.version())
	AssertEqual(t, true, blocker.BlockHost("cached.example"))
	AssertEqual(t, false, blocker.BlockHost("embedded.example"))
}

// Nothing published (404) or nothing newer (304) is a completed, quiet check
// on the daily schedule; a failure logs once and backs off.
func TestBlockerUpdateNotFoundIsQuiet(t *testing.T) {
	publicKey, _ := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
	var status int
	updater, log := blockerUpdateTestUpdater(t, blocker, publicKey, func(ctx context.Context, currentVersion int64) ([]byte, error) {
		return nil, &HttpStatusError{StatusCode: status, Status: http.StatusText(status)}
	})
	for _, status = range []int{http.StatusNotFound, http.StatusNotModified} {
		err := updater.check()
		if err != nil {
			t.Fatalf("%d: %v, want a completed check", status, err)
		}
		updater.scheduleNextCheck(err)
		AssertEqual(t, blockerUpdateTestNow.Add(updater.settings.CheckInterval), updater.nextCheckTime)
		AssertEqual(t, int64(100), blocker.version())
	}
	AssertEqual(t, 0, len(log.snapshot()))

	status = http.StatusInternalServerError
	err := updater.check()
	if err == nil {
		t.Fatal("a server error was a completed check")
	}
	updater.scheduleNextCheck(err)
	AssertEqual(t, blockerUpdateTestNow.Add(updater.settings.RetryTimeout), updater.nextCheckTime)
	AssertEqual(t, 1, len(log.snapshot()))
	blockerUpdateTestAssertNoCache(t, updater)
}

// A file stamped too far past this device's clock is refused, so a wrong
// build clock cannot set a floor that refuses every later update.
func TestBlockerUpdateRefusesFarFutureVersion(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, nil, nil)
	var served []byte
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&served))
	limit := blockerUpdateTestNow.Add(updater.settings.MaxFutureSkew).Unix()

	served = blockerUpdateTestFile(t, privateKey, limit+1, []string{"future.example"}, nil)
	if err := updater.check(); err == nil {
		t.Fatal("applied a version past the clock's limit")
	}
	AssertEqual(t, int64(100), blocker.version())
	blockerUpdateTestAssertNoCache(t, updater)

	served = blockerUpdateTestFile(t, privateKey, limit, []string{"future.example"}, nil)
	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, limit, blocker.version())
}

// When the cache cannot be written the swap does not happen.
func TestBlockerUpdateCacheWriteFailureKeepsData(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"network.example"}, nil)
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&file))
	// a regular file where the directory should be
	notDir := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	updater.storageDir = notDir
	if err := updater.check(); err == nil {
		t.Fatal("swapped without a cache")
	}
	AssertEqual(t, int64(100), blocker.version())
	AssertEqual(t, false, blocker.BlockHost("network.example"))
}

// Checks are daily plus jitter, failures back off to daily, and the schedule
// survives a restart through the storage directory.
func TestBlockerUpdateSchedule(t *testing.T) {
	publicKey, _ := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, nil, nil)
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, func(ctx context.Context, currentVersion int64) ([]byte, error) {
		return nil, errors.New("unused")
	})
	settings := updater.settings
	checkPath := filepath.Join(updater.storageDir, blockerUpdateCheckFileName)

	// nothing scheduled: the first check comes after the start jitter
	updater.randDuration = func(limit time.Duration) time.Duration {
		return limit / 2
	}
	AssertEqual(t, blockerUpdateTestNow.Add(settings.StartJitter/2), updater.loadNextCheckTime())

	// a completed check is a day away, plus jitter, and is kept
	updater.scheduleNextCheck(nil)
	want := blockerUpdateTestNow.Add(settings.CheckInterval + settings.CheckJitter/2)
	AssertEqual(t, want, updater.nextCheckTime)
	data, err := os.ReadFile(checkPath)
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, strconv.FormatInt(want.Unix(), 10)+"\n", string(data))
	AssertEqual(t, want, updater.loadNextCheckTime())

	// failures back off from the retry timeout, doubling to the interval
	updater.randDuration = func(time.Duration) time.Duration {
		return 0
	}
	for _, backoff := range []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		updater.scheduleNextCheck(errors.New("unreachable"))
		AssertEqual(t, blockerUpdateTestNow.Add(backoff), updater.nextCheckTime)
	}
	updater.scheduleNextCheck(nil)
	updater.scheduleNextCheck(errors.New("unreachable"))
	AssertEqual(t, blockerUpdateTestNow.Add(time.Hour), updater.nextCheckTime)

	// an overdue or unreadable schedule checks after the start jitter, and
	// one past the furthest schedule (the clock went back) is brought in
	for content, want := range map[string]time.Time{
		strconv.FormatInt(blockerUpdateTestNow.Add(-time.Hour).Unix(), 10): blockerUpdateTestNow,
		"not a time": blockerUpdateTestNow,
		strconv.FormatInt(blockerUpdateTestNow.Add(10*24*time.Hour).Unix(), 10):    blockerUpdateTestNow.Add(settings.CheckInterval + settings.CheckJitter),
		strconv.FormatInt(blockerUpdateTestNow.Add(3*time.Hour).Unix(), 10) + "\n": blockerUpdateTestNow.Add(3 * time.Hour),
	} {
		if err := os.WriteFile(checkPath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		AssertEqual(t, want, updater.loadNextCheckTime())
	}
}

// The updater follows the blocker's own enabled state: no fetch while it is
// disabled, a check on enable, the embedded data set again on disable, and on
// the next enable the cached file without another fetch before its schedule.
func TestBlockerUpdaterFollowsEnabled(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
	blocker.SetEnabled(false)
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"network.example"}, nil)
	fetches := make(chan bool, 8)
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, func(ctx context.Context, currentVersion int64) ([]byte, error) {
		fetches <- blocker.Enabled()
		return file, nil
	})
	waits := make(chan bool, 8)
	checks := make(chan error, 8)
	updater.waiting = func(enabled bool) {
		waits <- enabled
	}
	updater.checked = func(err error) {
		checks <- err
	}
	// the timeouts only bound a broken run; the barriers order the steps
	receiveBool := func(name string, c chan bool) bool {
		t.Helper()
		select {
		case value := <-c:
			return value
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s", name)
			return false
		}
	}
	go updater.run()

	AssertEqual(t, false, receiveBool("disabled wait", waits))
	AssertEqual(t, 0, len(fetches))

	blocker.SetEnabled(true)
	select {
	case err := <-checks:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no check")
	}
	AssertEqual(t, true, receiveBool("fetch", fetches))
	AssertEqual(t, true, receiveBool("enabled wait", waits))
	AssertEqual(t, true, blocker.BlockHost("network.example"))
	AssertEqual(t, false, blocker.BlockHost("embedded.example"))

	blocker.SetEnabled(false)
	AssertEqual(t, false, receiveBool("disabled wait", waits))
	AssertEqual(t, true, blocker.tables.Load() == updater.baseTables)

	blocker.SetEnabled(true)
	AssertEqual(t, true, receiveBool("enabled wait", waits))
	AssertEqual(t, int64(200), blocker.version())
	AssertEqual(t, true, blocker.BlockHost("network.example"))
	AssertEqual(t, 0, len(fetches))

	updater.Close()
	select {
	case <-updater.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the updater did not stop")
	}
}

// A stopped updater leaves the blocker the update it applied, and ReleaseUpdate
// gives it back: the blocker, still enabled, reads its embedded data set and
// holds no downloaded byte, and the cached file stays for the next updater.
// Root cause: nothing gave an update back but a disable, so a closed device's
// blocker held the file, up to 2 MiB, for as long as anything referenced the
// device.
func TestBlockerUpdaterReleaseUpdateGivesBackTheAppliedFile(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	blocker := blockerUpdateTestBlocker(t, 100, []string{"embedded.example"}, nil)
	file := blockerUpdateTestFile(t, privateKey, 200, []string{"network.example"}, nil)
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&file))
	checks := make(chan error, 8)
	updater.checked = func(err error) {
		checks <- err
	}
	go updater.run()
	select {
	case err := <-checks:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no check")
	}
	updater.Close()
	<-updater.Done()
	AssertEqual(t, true, blocker.BlockHost("network.example"))
	if held := updater.HeldByteCount(); held < ByteCount(len(file)) {
		t.Fatalf("the applied %d-byte file is counted as %d bytes", len(file), held)
	}

	updater.ReleaseUpdate()
	if held := updater.HeldByteCount(); held != 0 {
		t.Errorf("STOPPED_BLOCKER_UPDATE_HELD: the blocker holds %d bytes of the update, want none", held)
	}
	AssertEqual(t, true, blocker.tables.Load() == updater.baseTables)
	AssertEqual(t, true, blocker.Enabled())
	AssertEqual(t, true, blocker.BlockHost("embedded.example"))
	AssertEqual(t, false, blocker.BlockHost("network.example"))
	if _, err := os.Stat(blockerUpdateTestCachePath(updater)); err != nil {
		t.Errorf("the cached file went with the update: %v", err)
	}

	// a device that runs no updater
	var none *BlockerUpdater
	none.ReleaseUpdate()
}

// With no trusted key (the state until the production key is committed), no
// storage directory, disabled checks, no fetch or a blocker of another kind,
// no updater is built, so nothing is fetched or read.
func TestBlockerUpdaterInert(t *testing.T) {
	publicKey, _ := blockerUpdateTestKey(1)
	fetched := false
	fetch := func(ctx context.Context, currentVersion int64) ([]byte, error) {
		fetched = true
		return nil, nil
	}
	if len(BlockerUpdatePublicKeys()) == 0 {
		if updater := NewBlockerUpdater(context.Background(), NewBlockerWithDefaults(), fetch, t.TempDir(), DefaultBlockerUpdateSettings()); updater != nil {
			updater.Close()
			t.Fatal("an updater without a production key")
		}
	}
	trusted := func() *BlockerUpdateSettings {
		settings := DefaultBlockerUpdateSettings()
		settings.PublicKeys = []ed25519.PublicKey{publicKey}
		return settings
	}
	noKey := trusted()
	noKey.PublicKeys = nil
	noInterval := trusted()
	noInterval.CheckInterval = 0
	for name, updater := range map[string]*BlockerUpdater{
		"no key":          NewBlockerUpdater(context.Background(), NewBlockerWithDefaults(), fetch, t.TempDir(), noKey),
		"no settings":     NewBlockerUpdater(context.Background(), NewBlockerWithDefaults(), fetch, t.TempDir(), nil),
		"no storage":      NewBlockerUpdater(context.Background(), NewBlockerWithDefaults(), fetch, "", trusted()),
		"no interval":     NewBlockerUpdater(context.Background(), NewBlockerWithDefaults(), fetch, t.TempDir(), noInterval),
		"no fetch":        NewBlockerUpdater(context.Background(), NewBlockerWithDefaults(), nil, t.TempDir(), trusted()),
		"another blocker": NewBlockerUpdater(context.Background(), &blockActionConfigBlocker{}, fetch, t.TempDir(), trusted()),
	} {
		if updater != nil {
			updater.Close()
			t.Errorf("%s: built an updater", name)
		}
	}
	// a nil updater closes
	var updater *BlockerUpdater
	updater.Close()
	AssertEqual(t, false, fetched)
}

// The committed production key is empty (not made yet) or one Ed25519 key; a
// malformed value trusts nothing rather than failing at run time.
func TestBlockerUpdatePublicKeyHex(t *testing.T) {
	if blockerUpdatePublicKeyHex != "" {
		if keys := BlockerUpdatePublicKeys(); len(keys) != 1 || len(keys[0]) != ed25519.PublicKeySize {
			t.Fatalf("blockerUpdatePublicKeyHex is not one 64 hex character Ed25519 public key")
		}
	}
	publicKey, _ := blockerUpdateTestKey(1)
	AssertEqual(t, 1, len(parseBlockerUpdatePublicKeys(fmt.Sprintf("%x", []byte(publicKey)))))
	for _, malformed := range []string{"zz", "abcd", strings.Repeat("0", 66)} {
		AssertEqual(t, 0, len(parseBlockerUpdatePublicKeys(malformed)))
	}
}

// The default blocker carries the embedded data set's version.
func TestBlockerEmbeddedVersion(t *testing.T) {
	AssertEqual(t, blockerEmbeddedVersion, NewBlockerWithDefaults().(*dataBlocker).version())
}

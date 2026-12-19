package connect

// The blocker's tables in an app device (sdk device_local_blocker_update.go):
// the embedded data set is read-only data of the binary, so building the
// blocker allocates nothing and its lookups allocate nothing. While the user
// has the blocker on, the device's BlockerUpdater applies the cached network
// update at its start (loadCache) and replaces it about daily (check): it
// reads the whole signed file into memory, copies it into the string the
// tables slice, and keeps that copy while the blocker is on. Nothing charges
// either. These tests size the update as the embedded data set (182,025 host
// records, 0.9 MB), the size a nightly of the same feeds publishes; the
// settings admit up to MaxFileBytes (2 MiB).

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

// The signed update file of the embedded data set, one version newer.
func scratchDeviceBlockerUpdateFile(t *testing.T, privateKey ed25519.PrivateKey) []byte {
	t.Helper()
	payload, err := EncodeBlockerUpdatePayload(&BlockerUpdateTables{
		Version:     blockerEmbeddedVersion + 3600,
		Pepper:      blockerPepper,
		HostBuckets: blockerBlockedHostBuckets,
		HostData:    blockerBlockedHostData,
		PrefixData:  blockerBlockedPrefixData,
		Prefix6Data: blockerBlockedPrefix6Data,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := SignBlockerUpdate(payload, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// The embedded blocker, on, with an updater that trusts the test key and
// fetches with fetch.
func scratchDeviceBlockerUpdater(t *testing.T, publicKey ed25519.PublicKey, fetch BlockerUpdateFetchFunction) (*dataBlocker, *BlockerUpdater) {
	t.Helper()
	blocker := NewBlockerWithDefaults().(*dataBlocker)
	blocker.SetEnabled(true)
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, fetch)
	return blocker, updater
}

// A start with the blocker on and the update cached: loading the cache
// allocates the file read, the copy the tables slice and the check, and keeps
// the copy. What it allocates and what it keeps are at most what the load is
// charged, which is nothing.
func TestMemoryBoundScratchDeviceBlockerUpdateLoad(t *testing.T) {
	scratchDeviceSkipUnbounded(t, "the blocker update's cache load at a start with the blocker on, 10 runs: allocates 2.9 MiB (the "+
		"file read and its string copy) and keeps 0.88 to 0.89 MiB while the blocker is on; charged 0")
	if allocationsInFreshProcess(t) {
		return
	}
	publicKey, privateKey := blockerUpdateTestKey(7)
	file := scratchDeviceBlockerUpdateFile(t, privateKey)
	_, updater := scratchDeviceBlockerUpdater(t, publicKey, func(ctx context.Context, currentVersion int64) ([]byte, error) {
		return nil, errors.New("no fetch in this test")
	})
	if err := os.WriteFile(filepath.Join(updater.storageDir, blockerUpdateCacheFileName), file, 0o600); err != nil {
		t.Fatal(err)
	}
	file = nil

	before := scratchDeviceSettledHeap()
	updater.loadCache()
	after := scratchDeviceSettledHeap()
	if !updater.applied {
		t.Fatal("the cached update was not applied")
	}
	allocByteCount := int64(after.allocByteCount - before.allocByteCount)
	keptByteCount := int64(after.liveByteCount) - int64(before.liveByteCount)
	t.Logf("the cache load: allocated %d bytes in %d objects, kept %d", allocByteCount,
		after.allocObjectCount-before.allocObjectCount, keptByteCount)
	const chargedByteCount = 0
	if chargedByteCount < allocByteCount {
		t.Errorf("the cache load allocates %d bytes, charged %d", allocByteCount, chargedByteCount)
	}
	if chargedByteCount < keptByteCount {
		t.Errorf("the cache load keeps %d bytes, charged %d", keptByteCount, chargedByteCount)
	}
}

// The daily check with a newer update served: it allocates the copy the new
// tables slice and the cache file's write, and keeps the new copy in place of
// the old. What it allocates is at most what the check is charged, which is
// nothing (the fetched body is the fetch's, charged by the api's response
// ledger, and is not counted here).
func TestMemoryBoundScratchDeviceBlockerUpdateCheck(t *testing.T) {
	scratchDeviceSkipUnbounded(t, "the blocker update's daily check with a newer update, 10 runs: allocates 0.89 MiB beside the "+
		"fetched body (the tables' string copy) and keeps it; charged 0")
	if allocationsInFreshProcess(t) {
		return
	}
	publicKey, privateKey := blockerUpdateTestKey(7)
	file := scratchDeviceBlockerUpdateFile(t, privateKey)
	_, updater := scratchDeviceBlockerUpdater(t, publicKey, func(ctx context.Context, currentVersion int64) ([]byte, error) {
		return file, nil
	})

	before := scratchDeviceSettledHeap()
	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	after := scratchDeviceSettledHeap()
	if !updater.applied {
		t.Fatal("the served update was not applied")
	}
	allocByteCount := int64(after.allocByteCount - before.allocByteCount)
	keptByteCount := int64(after.liveByteCount) - int64(before.liveByteCount)
	t.Logf("the check: allocated %d bytes in %d objects beside the %d-byte body, kept %d", allocByteCount,
		after.allocObjectCount-before.allocObjectCount, len(file), keptByteCount)
	const chargedByteCount = 0
	if chargedByteCount < allocByteCount {
		t.Errorf("the check allocates %d bytes, charged %d", allocByteCount, chargedByteCount)
	}
}

// A packet's lookups on the applied update's tables, as on the embedded ones,
// allocate nothing: the hostname hash is built in a stack buffer and the
// searches read the string the tables slice.
func TestMemoryBoundScratchDeviceBlockerLookupsOnAnUpdateAllocateNothing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	publicKey, privateKey := blockerUpdateTestKey(7)
	file := scratchDeviceBlockerUpdateFile(t, privateKey)
	blocker, updater := scratchDeviceBlockerUpdater(t, publicKey, func(ctx context.Context, currentVersion int64) ([]byte, error) {
		return file, nil
	})
	embeddedTables := blocker.tables.Load()
	if err := updater.check(); err != nil {
		t.Fatal(err)
	}
	if blocker.tables.Load() == embeddedTables {
		t.Fatal("the update did not replace the embedded tables")
	}
	addr4 := netip.MustParseAddr("192.0.2.1")
	addr6 := netip.MustParseAddr("2001:db8::1")
	for name, lookup := range map[string]func(){
		"host":      func() { blockerTestSink = blocker.BlockHost("a.b.tracker.example.com") },
		"host miss": func() { blockerTestSink = blocker.BlockHost("unlisted.example.org") },
		"ip4":       func() { blockerTestSink = blocker.BlockIp(addr4) },
		"ip6":       func() { blockerTestSink = blocker.BlockIp(addr6) },
	} {
		if allocs := testing.AllocsPerRun(1000, lookup); allocs != 0 {
			t.Errorf("a %s lookup on the update allocates %v times, want 0", name, allocs)
		}
	}
}

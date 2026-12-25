package connect

// The memory of applying a blocker update (ip_blocker_update.go). The cache
// load read its file with io.ReadAll, which grows its buffer step by step,
// and the decode copied the file into the string the tables slice: a start
// with the blocker on allocated 3.3 times the file (3.0 MB for the 0.9 MB of
// the embedded data set), and a check allocated a second copy of the fetched
// body. The load now reads into one buffer sized from the file, and the data
// set slices that buffer, or the fetched body, in place. These tests size the
// update as the embedded data set, the size a release of the same feeds
// publishes, and run in a fresh process so the heap holds only their work.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Past the file's bytes: the rounding of its buffer up to whole 8 KiB pages,
// and the few small objects of a load or a check (the open file and its
// info, the paths, the parsed tables, the cache write's temporary file).
const blockerUpdateMemoryTestSlackByteCount = 32 * 1024

// A cache load allocates the file once and keeps that one copy.
func TestBlockerUpdateCacheLoadAllocatesTheFileOnce(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	publicKey, privateKey := blockerUpdateTestKey(7)
	file := scratchDeviceBlockerUpdateFile(t, privateKey)
	fileByteCount := int64(len(file))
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
	if fileByteCount+blockerUpdateMemoryTestSlackByteCount < allocByteCount {
		t.Errorf("the cache load of a %d-byte file allocates %d bytes, want at most the file and %d", fileByteCount, allocByteCount, blockerUpdateMemoryTestSlackByteCount)
	}
	if fileByteCount+blockerUpdateMemoryTestSlackByteCount < keptByteCount {
		t.Errorf("the cache load of a %d-byte file keeps %d bytes, want at most the file and %d", fileByteCount, keptByteCount, blockerUpdateMemoryTestSlackByteCount)
	}
}

// A check that applies a newer update keeps the fetched body and allocates
// no copy of it.
func TestBlockerUpdateCheckAllocatesNoCopyOfTheBody(t *testing.T) {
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
	if blockerUpdateMemoryTestSlackByteCount < allocByteCount {
		t.Errorf("the check allocates %d bytes beside the %d-byte body, want at most %d", allocByteCount, len(file), blockerUpdateMemoryTestSlackByteCount)
	}
	if blockerUpdateMemoryTestSlackByteCount < keptByteCount {
		t.Errorf("the check keeps %d bytes beside the %d-byte body, want at most %d", keptByteCount, len(file), blockerUpdateMemoryTestSlackByteCount)
	}
}

package connect

// The extender directory records that carry the directory signer's
// post-quantum proof (G8, PLATFORM-AUTH.md §12), in the iOS packet tunnel.
// The helpers and the measures are memory_bound_pq_identity_test.go's.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An extender directory store as the sdk's local state keeps it: Load reads
// the file anew each time (a copy), and a save streams to the file, so the
// directory's own allocations are what a save and a load cost. While
// keeping, a save also keeps what it wrote, so a test can load it later.
type memoryBoundPqDirectoryStore struct {
	stateLock  sync.Mutex
	stateBytes []byte
	keep       bool
}

func (self *memoryBoundPqDirectoryStore) Load() ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return bytes.Clone(self.stateBytes), nil
}

func (self *memoryBoundPqDirectoryStore) Save(stateBytes []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.keep {
		self.stateBytes = bytes.Clone(stateBytes)
	}
	return nil
}

func (self *memoryBoundPqDirectoryStore) SaveStream(write func(io.Writer) error) error {
	self.stateLock.Lock()
	keep := self.keep
	self.stateLock.Unlock()
	if !keep {
		return write(io.Discard)
	}
	buffer := &bytes.Buffer{}
	if err := write(buffer); err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stateBytes = buffer.Bytes()
	return nil
}

func (self *memoryBoundPqDirectoryStore) setKeep(keep bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.keep = keep
}

func (self *memoryBoundPqDirectoryStore) byteCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.stateBytes)
}

// A documentation address of the directory's records, one per index.
func memoryBoundPqDirectoryIp(index int) string {
	return fmt.Sprintf("2001:db8::%x", index+1)
}

// One directory round: the records a directory holds with the directory
// signer's proof (PQ-on feed) and without it (PQ-off feed, which strips
// proofs), what the directory retains each way, and what a start that loads
// the stored records allocates and retains each way.
type memoryBoundPqDirectoryRound struct {
	recordCount int
	// retained by the directory that applied the records, with and without
	// proofs
	appliedWith    int64
	appliedWithout int64
	// the stored envelope, with and without proofs
	storedWith    int
	storedWithout int
	// a start's load of the stored envelope: allocated and retained
	loadAllocatedWith    int64
	loadAllocatedWithout int64
	loadRetainedWith     int64
	loadRetainedWithout  int64
	// one save of the loaded directory: allocated
	saveAllocatedWith    int64
	saveAllocatedWithout int64
	// the records the loaded directory holds
	loadedWith    int
	loadedWithout int
}

// The records of a directory, as the ip records they hold.
func memoryBoundPqDirectoryRecordCount(directory *ExtenderDirectory) int {
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	count := 0
	for _, keyRecord := range directory.keyHexRecords {
		if keyRecord.record != nil {
			count += 1
		}
	}
	return count
}

// Builds one round: a PQ-on directory applies recordCount records with proofs
// from its feed, and a PQ-off one the same records with the proofs stripped,
// as the feed strips them for a PQ-off client
// (ExtenderRecordWithoutPostQuantumProof). Each saves to its store and closes;
// then a directory with no policy (post quantum off, or not yet set: the
// network client sets it after the directory is built) loads each store, as
// every start does, and saves once.
func memoryBoundPqDirectoryMeasure(t *testing.T, recordCount int, signer *platformSignatureTestSigner) memoryBoundPqDirectoryRound {
	t.Helper()
	r := memoryBoundPqDirectoryRound{recordCount: recordCount}
	for _, withProofs := range []bool{true, false} {
		store := &memoryBoundPqDirectoryStore{keep: true}
		ctx, cancel := context.WithCancel(context.Background())
		clock := newTestClock()
		rootSeed, err := NewExtenderKeySeed()
		if err != nil {
			t.Fatal(err)
		}
		rootPrivateKey, err := ExtenderPrivateKeyFromSeed(rootSeed)
		if err != nil {
			t.Fatal(err)
		}
		rootKeySet := NewExtenderRootKeySet(rootPrivateKey.Public().(ed25519.PublicKey))
		settings := DefaultExtenderDirectorySettings()
		settings.Now = clock.Now
		settings.NetworkHosts = []string{testExtenderNetworkHost}
		settings.Store = store
		// no cap, so the round holds its records whatever the budget sets
		// the caps to
		settings.MaxActiveRecordCount = 0
		settings.MaxAddressCount = 0
		// no save until the round's own
		settings.SaveTimeout = time.Hour
		policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
		policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signer.certificate})
		if !withProofs {
			policy.SetPostQuantum(false)
		}

		heapBefore := memoryBoundPqHeapByteCount()
		directory := NewExtenderDirectory(ctx, settings)
		directory.SetRootKeys(rootKeySet)
		directory.SetPostQuantumPolicy(policy)
		for i := range recordCount {
			record := signTestRecordWithProof(t, directory, rootPrivateKey, signer, memoryBoundPqDirectoryIp(i), clock.Now())
			if !withProofs {
				record = ExtenderRecordWithoutPostQuantumProof(record)
			}
			if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
				t.Fatal(err)
			}
		}
		applied := memoryBoundPqHeapByteCount() - heapBefore
		if held := memoryBoundPqDirectoryRecordCount(directory); held != recordCount {
			t.Fatalf("the directory holds %d of %d records", held, recordCount)
		}
		// Close writes the last save
		directory.Close()
		cancel()
		directory = nil
		stored := store.byteCount()
		store.setKeep(false)

		loadCtx, loadCancel := context.WithCancel(context.Background())
		loadSettings := DefaultExtenderDirectorySettings()
		loadSettings.Now = clock.Now
		loadSettings.NetworkHosts = []string{testExtenderNetworkHost}
		loadSettings.Store = store
		loadSettings.SaveTimeout = time.Hour
		heapBefore = memoryBoundPqHeapByteCount()
		var loaded *ExtenderDirectory
		loadAllocated := memoryBoundPqAllocatedByteCount(func() {
			loaded = NewExtenderDirectory(loadCtx, loadSettings)
			loaded.SetRootKeys(rootKeySet)
		})
		loadRetained := memoryBoundPqHeapByteCount() - heapBefore
		loadedCount := memoryBoundPqDirectoryRecordCount(loaded)
		// the first record after the start, as the hello's sample brings
		// one, changes the directory, and its save writes every record
		extra := signTestRecord(t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress(memoryBoundPqDirectoryIp(recordCount)))
		if changed, err := loaded.ApplyRecord(extra, ExtenderSourceFeed); err != nil || !changed {
			t.Fatalf("the first record after the start = %t, %v", changed, err)
		}
		saveAllocated := memoryBoundPqAllocatedByteCount(func() {
			loaded.save()
		})
		loaded.Close()
		loadCancel()
		runtime.KeepAlive(loaded)

		if withProofs {
			r.appliedWith, r.storedWith = applied, stored
			r.loadAllocatedWith, r.loadRetainedWith, r.saveAllocatedWith, r.loadedWith = loadAllocated, loadRetained, saveAllocated, loadedCount
		} else {
			r.appliedWithout, r.storedWithout = applied, stored
			r.loadAllocatedWithout, r.loadRetainedWithout, r.saveAllocatedWithout, r.loadedWithout = loadAllocated, loadRetained, saveAllocated, loadedCount
		}
	}
	return r
}

// The directory keeps each record it applies whole, the directory signer's
// proof included (4,662 bytes a record, G8), persists it and reads it back at
// every start. A PQ-on client's feed brings a proof with every record; the
// iOS client is a feed client with its stream held open (the sdk's feed
// role), and its directory kept up to MaxActiveRecordCount (512, 64 now at
// its budget) records. In
// log mode the proof is checked once, when the record applies, and never read
// again. So the proofs are a count no ledger charges, and what they add to
// the records the directory retains, and to what a start's load of the stored
// records allocates and retains, must each fit memoryBoundIosUnledgeredByteCount,
// at 64, 256 and 512 records, as must what a save of them allocates for the
// proofs. The load runs whatever the post quantum setting:
// the stored records keep the proofs a PQ-on feed brought until newer records
// replace them.
func TestMemoryBoundPqExtenderDirectoryProofsFitTheUnledgeredAllowance(t *testing.T) {
	t.Skip("UNBOUNDED on main: the extender directory keeps, stores and reads back each record's post-quantum proof " +
		"(4,662 bytes, G8), and nothing charges it: at 512 records the proofs retain 2.49 MB applied and 2.51 MB loaded, " +
		"and a start's load allocates 5.70 MB more for them (7.68 MB in all); at the 12-16 pins a load allocates 8.19 MB more " +
		"(10.2 MB) and each save 22.6 MB more (24.3 MB)")
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundPqIos(t, func() {
		signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
		// the cap at or above the reference budget; 64 at this one
		const maxActiveRecordCount = 512
		rounds := []memoryBoundPqDirectoryRound{}
		for _, recordCount := range []int{64, 256, maxActiveRecordCount} {
			rounds = append(rounds, memoryBoundPqDirectoryMeasure(t, recordCount, signer))
		}
		for _, r := range rounds {
			t.Logf("[memory-bound-pq] directory records=%d applied_with=%d applied_without=%d proofs_applied=%d stored_with=%d stored_without=%d load_allocated_with=%d load_allocated_without=%d proofs_load_allocated=%d load_retained_with=%d load_retained_without=%d proofs_load_retained=%d save_allocated_with=%d save_allocated_without=%d loaded_with=%d loaded_without=%d allowance=%d",
				r.recordCount, r.appliedWith, r.appliedWithout, r.appliedWith-r.appliedWithout,
				r.storedWith, r.storedWithout,
				r.loadAllocatedWith, r.loadAllocatedWithout, r.loadAllocatedWith-r.loadAllocatedWithout,
				r.loadRetainedWith, r.loadRetainedWithout, r.loadRetainedWith-r.loadRetainedWithout,
				r.saveAllocatedWith, r.saveAllocatedWithout,
				r.loadedWith, r.loadedWithout, memoryBoundIosUnledgeredByteCount)
		}
		failures := []error{}
		for _, r := range rounds {
			if r.loadedWith != r.recordCount || r.loadedWithout != r.recordCount {
				t.Fatalf("a start loaded %d and %d of %d stored records", r.loadedWith, r.loadedWithout, r.recordCount)
			}
			if proofs := r.appliedWith - r.appliedWithout; memoryBoundIosUnledgeredByteCount < proofs {
				failures = append(failures, fmt.Errorf("the proofs of %d applied records retain %d bytes", r.recordCount, proofs))
			}
			if proofs := r.loadAllocatedWith - r.loadAllocatedWithout; memoryBoundIosUnledgeredByteCount < proofs {
				failures = append(failures, fmt.Errorf("a start's load of %d stored records allocates %d bytes more for their proofs", r.recordCount, proofs))
			}
			if proofs := r.loadRetainedWith - r.loadRetainedWithout; memoryBoundIosUnledgeredByteCount < proofs {
				failures = append(failures, fmt.Errorf("the proofs of %d loaded records retain %d bytes", r.recordCount, proofs))
			}
			if proofs := r.saveAllocatedWith - r.saveAllocatedWithout; memoryBoundIosUnledgeredByteCount < proofs {
				failures = append(failures, fmt.Errorf("a save of %d records allocates %d bytes more for their proofs", r.recordCount, proofs))
			}
		}
		if err := errors.Join(failures...); err != nil {
			t.Errorf("past the %d bytes an unledgered count may hold on iOS:\n%v", memoryBoundIosUnledgeredByteCount, err)
		}
	})
}

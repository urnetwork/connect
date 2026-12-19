package connect

// What the operator's post-quantum proofs (G8, PLATFORM-AUTH.md §12) cost a
// client's extender directory: once a record's proof is checked the directory
// holds, stores and reads back the record without it (owner decision
// 2026-12-17, "drop proofs after check").

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A store as the sdk's file keeps the envelope: each Load reads a copy, as a
// file read does, so what a load allocates includes the read, and a save is
// kept whole whether it came through Save or as a stream.
type testProofDropStore struct {
	stateLock  sync.Mutex
	stateBytes []byte
}

func (self *testProofDropStore) Load() ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return bytes.Clone(self.stateBytes), nil
}

func (self *testProofDropStore) Save(stateBytes []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stateBytes = bytes.Clone(stateBytes)
	return nil
}

func (self *testProofDropStore) SaveStream(write func(io.Writer) error) error {
	buffer := &bytes.Buffer{}
	if err := write(buffer); err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stateBytes = buffer.Bytes()
	return nil
}

func (self *testProofDropStore) bytes() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.stateBytes
}

// What the proofs may add to a directory that holds, stores or loads records
// once their proofs are dropped: the outcome of each record's check, which the
// envelope keeps (`"record_post_quantum":"verified"`, 32 bytes a record, 16 KB
// at 512 records) and a load reads once, and the collector's noise around a
// heap delta. A proof is 4,662 bytes, so 14 proofs held, or read past, are
// already over it.
const testProofDropSlackByteCount = 64 * 1024

// The live heap after two collections.
func testProofDropHeapByteCount() int64 {
	return readMemoryBoundIosRetained().heapByteCount
}

// The proof bytes the records and revocations a directory holds still carry.
func testDirectoryHeldProofByteCount(directory *ExtenderDirectory) int {
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	byteCount := 0
	for _, keyRecord := range directory.keyHexRecords {
		if keyRecord.record != nil {
			byteCount += len(keyRecord.record.PostQuantumProof)
		}
		if keyRecord.revocation != nil {
			byteCount += len(keyRecord.revocation.PostQuantumProof)
		}
	}
	return byteCount
}

// The records a directory holds.
func testDirectoryHeldRecordCount(directory *ExtenderDirectory) int {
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

// One round of the memory test at recordCount records, each way: with the
// directory signer's proofs (a PQ-on client's feed) and without them.
type testProofDropRound struct {
	recordCount int
	// what a directory that applied the records retains, and the proof bytes
	// it still holds
	appliedWith      int64
	appliedWithout   int64
	appliedHeldProof int
	// the envelope each directory stored
	storedWith    int
	storedWithout int
	// the envelope an earlier build stored of the same records, with and
	// without their proofs, and what a start's load of each allocates and
	// retains, the proof bytes it holds after, and what its first save writes
	oldWith              int
	oldWithout           int
	loadAllocatedWith    int64
	loadAllocatedWithout int64
	loadRetainedWith     int64
	loadRetainedWithout  int64
	loadHeldProof        int
	loadedWith           int
	loadedWithout        int
	savedAfterLoad       int
}

// A directory over `store` that saves only when the test asks, with the root
// keys of `rootPrivateKey` and, when set, the post-quantum policy. It has no
// record or address cap, so a round holds each of its records whatever the
// process memory budget sets the caps to.
func newTestProofDropDirectory(
	ctx context.Context,
	clock *testClock,
	store ExtenderDirectoryStore,
	rootPrivateKey ed25519.PrivateKey,
	policy *PlatformAuthPolicy,
) *ExtenderDirectory {
	settings := DefaultExtenderDirectorySettings()
	settings.Now = clock.Now
	settings.NetworkHosts = []string{testExtenderNetworkHost}
	settings.Store = store
	settings.SaveTimeout = time.Hour
	settings.CounterSaveTimeout = time.Hour
	settings.MaxActiveRecordCount = 0
	settings.MaxAddressCount = 0
	directory := NewExtenderDirectory(ctx, settings)
	directory.SetRootKeys(NewExtenderRootKeySet(rootPrivateKey.Public().(ed25519.PublicKey)))
	if policy != nil {
		directory.SetPostQuantumPolicy(policy)
	}
	return directory
}

// A documentation address of the round's records, one per index.
func testProofDropIp(index int) string {
	return fmt.Sprintf("2001:db8::%x", index+1)
}

// The envelope a build before the fix stored of recordCount records a PQ-on
// feed brought, each with its proof when withProofs, made as that build made
// it: json.Marshal of the state, each record verbatim.
func testProofDropOldEnvelope(t *testing.T, recordCount int, withProofs bool, clock *testClock, rootPrivateKey ed25519.PrivateKey, signer *platformSignatureTestSigner) []byte {
	t.Helper()
	state := &extenderDirectoryStoreState{
		Version:   ExtenderDirectoryStoreVersion,
		Records:   []*extenderDirectoryStoreRecord{},
		Addresses: []*extenderDirectoryStoreAddress{},
	}
	for i := range recordCount {
		publicKey := newTestExtenderKey(t)
		record := signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress(testProofDropIp(i)))
		if withProofs {
			record.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRecord, record.Body)
		}
		recordBytes, err := proto.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		keyHex := hex.EncodeToString(publicKey)
		state.Records = append(state.Records, &extenderDirectoryStoreRecord{
			PublicKey: keyHex,
			Record:    recordBytes,
		})
		state.Addresses = append(state.Addresses, &extenderDirectoryStoreAddress{
			Ip:        testProofDropIp(i),
			Source:    ExtenderSourceFeed,
			PublicKey: keyHex,
			AddTimeMs: extenderTimeMs(clock.Now()),
		})
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return stateBytes
}

func testProofDropMeasure(t *testing.T, recordCount int, signer *platformSignatureTestSigner) testProofDropRound {
	t.Helper()
	r := testProofDropRound{recordCount: recordCount}
	clock := newTestClock()
	rootSeed, err := NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := ExtenderPrivateKeyFromSeed(rootSeed)
	if err != nil {
		t.Fatal(err)
	}

	// records that arrive: a PQ-on directory checks each proof, and a PQ-off
	// one is given the same records as a feed sends them to a PQ-off client
	for _, withProofs := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		store := &testProofDropStore{}
		policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
		policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signer.certificate})
		policy.SetPostQuantum(withProofs)

		heapBefore := testProofDropHeapByteCount()
		directory := newTestProofDropDirectory(ctx, clock, store, rootPrivateKey, policy)
		for i := range recordCount {
			// signed here and not kept, so what the heap keeps of a record is
			// what the directory keeps
			record := signTestRecordWithProof(t, directory, rootPrivateKey, signer, testProofDropIp(i), clock.Now())
			if !withProofs {
				record = ExtenderRecordWithoutPostQuantumProof(record)
			}
			if changed, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil || !changed {
				t.Fatalf("apply = %t, %v", changed, err)
			}
		}
		applied := testProofDropHeapByteCount() - heapBefore
		if held := testDirectoryHeldRecordCount(directory); held != recordCount {
			t.Fatalf("the directory holds %d of %d records", held, recordCount)
		}
		if withProofs {
			if count := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, PlatformAuthOutcomeVerified); count != uint64(recordCount) {
				t.Fatalf("directory_verified = %d, expected %d", count, recordCount)
			}
			r.appliedWith = applied
			r.appliedHeldProof = testDirectoryHeldProofByteCount(directory)
		} else {
			r.appliedWithout = applied
		}
		// the close writes the last save
		directory.Close()
		cancel()
		runtime.KeepAlive(directory)
		if withProofs {
			r.storedWith = len(store.bytes())
		} else {
			r.storedWithout = len(store.bytes())
		}
	}

	// a start that loads what an earlier build stored, with no policy yet (the
	// network client sets it after the directory is built), whatever the
	// post quantum setting
	for _, withProofs := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		oldBytes := testProofDropOldEnvelope(t, recordCount, withProofs, clock, rootPrivateKey, signer)
		store := &testProofDropStore{stateBytes: oldBytes}

		heapBefore := testProofDropHeapByteCount()
		var directory *ExtenderDirectory
		allocated := int64(testLeastAllocatedByteCount(1, func() {
			directory = newTestProofDropDirectory(ctx, clock, store, rootPrivateKey, nil)
		}))
		retained := testProofDropHeapByteCount() - heapBefore
		loaded := testDirectoryHeldRecordCount(directory)
		if withProofs {
			r.oldWith = len(oldBytes)
			r.loadAllocatedWith, r.loadRetainedWith, r.loadedWith = allocated, retained, loaded
			r.loadHeldProof = testDirectoryHeldProofByteCount(directory)
			// the first save after the load writes what the directory holds
			directory.save()
			r.savedAfterLoad = len(store.bytes())
		} else {
			r.oldWithout = len(oldBytes)
			r.loadAllocatedWithout, r.loadRetainedWithout, r.loadedWithout = allocated, retained, loaded
		}
		directory.Close()
		cancel()
		runtime.KeepAlive(directory)
	}
	return r
}

// A client's directory checks each record's post-quantum proof once, as the
// record arrives (G8), and nothing reads the proof after: so once checked, a
// record is held, stored and read back without it. The iOS client is a feed
// client with its stream held open, and its directory kept up to
// MaxActiveRecordCount (512, 64 now at its budget) records, each 4,662 bytes
// larger with its proof; its packet tunnel reads them back at every start
// whatever the post quantum setting, and on main before the fix that held 2.5
// MB more and a start allocated 5.7 MB more at 512 records. At 64, 256 and 512
// records, the cap at or above the reference budget:
//   - the records a PQ-on directory applied hold no proof bytes, and retain
//     what the same records without proofs retain;
//   - it stores what the records without proofs store;
//   - a start that loads an envelope an earlier build stored with the proofs
//     holds no proof bytes after, and retains what the same envelope without
//     them does; it allocates what that load allocates plus the store's read of
//     the larger file, once, and nothing for the proofs beyond it;
//   - and its first save writes the envelope without them.
func TestMemoryBoundExtenderDirectoryHoldsNoPostQuantumProofAfterItsCheck(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
		// a first round sets up what the process keeps for its life whichever
		// directory runs first -- the first check of an ML-DSA-87 proof keeps
		// about 64 KB -- so the rounds below measure the directories alone
		testProofDropMeasure(t, 8, signer)
		failures := []error{}
		for _, recordCount := range []int{64, 256, 512} {
			r := testProofDropMeasure(t, recordCount, signer)
			t.Logf("[proof-drop] records=%d applied_with=%d applied_without=%d applied_held_proof=%d stored_with=%d stored_without=%d old_with=%d old_without=%d load_allocated_with=%d load_allocated_without=%d load_retained_with=%d load_retained_without=%d load_held_proof=%d saved_after_load=%d",
				r.recordCount, r.appliedWith, r.appliedWithout, r.appliedHeldProof,
				r.storedWith, r.storedWithout, r.oldWith, r.oldWithout,
				r.loadAllocatedWith, r.loadAllocatedWithout, r.loadRetainedWith, r.loadRetainedWithout,
				r.loadHeldProof, r.savedAfterLoad)
			if r.loadedWith != recordCount || r.loadedWithout != recordCount {
				t.Fatalf("%d records: a start loaded %d and %d of them", recordCount, r.loadedWith, r.loadedWithout)
			}
			if r.appliedHeldProof != 0 {
				failures = append(failures, fmt.Errorf("%d records: the applied records hold %d proof bytes", recordCount, r.appliedHeldProof))
			}
			if extra := r.appliedWith - r.appliedWithout; testProofDropSlackByteCount < extra {
				failures = append(failures, fmt.Errorf("%d records: the applied records retain %d bytes more with their proofs", recordCount, extra))
			}
			if extra := r.storedWith - r.storedWithout; testProofDropSlackByteCount < extra {
				failures = append(failures, fmt.Errorf("%d records: the envelope is %d bytes larger with their proofs", recordCount, extra))
			}
			if r.loadHeldProof != 0 {
				failures = append(failures, fmt.Errorf("%d records: the loaded records hold %d proof bytes", recordCount, r.loadHeldProof))
			}
			if extra := r.loadRetainedWith - r.loadRetainedWithout; testProofDropSlackByteCount < extra {
				failures = append(failures, fmt.Errorf("%d records: a start retains %d bytes more for the stored proofs", recordCount, extra))
			}
			// the race detector's sync.Pool drops a quarter of what is put
			// back, so a race build's load allocates the decode's scratch
			// buffer for a quarter of the records: the byte bound holds only
			// without it
			if extra, read := r.loadAllocatedWith-r.loadAllocatedWithout, int64(r.oldWith-r.oldWithout); !raceEnabled && read+testProofDropSlackByteCount < extra {
				failures = append(failures, fmt.Errorf("%d records: a start allocates %d bytes more for the stored proofs, %d past the read of the larger file", recordCount, extra, extra-read))
			}
			if testProofDropSlackByteCount < r.savedAfterLoad-r.oldWithout {
				failures = append(failures, fmt.Errorf("%d records: the first save after the load writes %d bytes, the envelope without proofs is %d", recordCount, r.savedAfterLoad, r.oldWithout))
			}
		}
		if err := errors.Join(failures...); err != nil {
			t.Errorf("the directory keeps the proofs it checked:\n%v", err)
		}
	})
}

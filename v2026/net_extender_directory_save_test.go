package connect

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What a save costs and how often it runs (E1, owner decision 2026-12-16:
// "cheaper and rarer"). A counter change -- a dial outcome, a use, a limit, a
// latency sample -- re-encodes only the addresses and is written once per
// CounterSaveTimeout; any other change is written SaveTimeout after it lands,
// carrying the counter changes pending with it.

// A store that takes the envelope as a stream (ExtenderDirectoryStreamStore)
// and keeps only how much it was given, or the whole of it while `capture` is
// set, so that what a save allocates is the directory's alone.
type testExtenderDirectoryStreamStore struct {
	stateLock   sync.Mutex
	capture     bool
	stateBytes  []byte
	byteCount   int
	saveCount   int
	streamCount int
}

func (self *testExtenderDirectoryStreamStore) Load() ([]byte, error) {
	return nil, nil
}

func (self *testExtenderDirectoryStreamStore) Save(stateBytes []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.saveCount += 1
	self.byteCount = len(stateBytes)
	if self.capture {
		self.stateBytes = append([]byte(nil), stateBytes...)
	}
	return nil
}

func (self *testExtenderDirectoryStreamStore) SaveStream(write func(io.Writer) error) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.streamCount += 1
	self.byteCount = 0
	self.stateBytes = nil
	return write(self)
}

// The stream's writer, called under the state lock SaveStream holds.
func (self *testExtenderDirectoryStreamStore) Write(b []byte) (int, error) {
	self.byteCount += len(b)
	if self.capture {
		self.stateBytes = append(self.stateBytes, b...)
	}
	return len(b), nil
}

// The bytes the directory allocated over one call of `f`, the least of
// `count` calls, so an allocation elsewhere in the process during one of them
// does not count.
func testLeastAllocatedByteCount(count int, f func()) uint64 {
	var before runtime.MemStats
	var after runtime.MemStats
	var least uint64
	for i := range count {
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; i == 0 || allocated < least {
			least = allocated
		}
	}
	return least
}

// A counter change re-encodes the addresses and nothing else: what its save
// allocates is bounded whatever the size of the records the directory holds,
// while a record change re-encodes that record alone. The records are sized
// by their post-quantum proofs, which make a stored record about 5 KB in a
// directory that keeps them, an extender's (KeepPostQuantumProofs); here
// they are far larger, so a save that re-encoded them could not stay under the
// bound.
func TestExtenderDirectoryCounterSaveAllocatesForTheAddressesAlone(t *testing.T) {
	const recordCount = 16
	// what a counter save of 16 addresses may allocate: the address copies and
	// their json, one write buffer and the identities' index, which is a few
	// tens of KB
	const counterSaveByteCount = 128 * 1024
	for _, proofByteCount := range []int{16 * 1024, 256 * 1024} {
		clock := newTestClock()
		store := &testExtenderDirectoryStreamStore{}
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
			settings.Store = store
			// an extender's directory, which holds and stores the proofs its
			// feed serves
			settings.KeepPostQuantumProofs = true
		})
		signRecord := func(publicKey ed25519.PublicKey, ip netip.Addr, issueTime time.Time, fill byte) *protocol.ExtenderRecord {
			record := signTestRecord(
				t,
				rootPrivateKey,
				publicKey,
				issueTime,
				issueTime.Add(24*time.Hour),
				testExtenderAddress(ip.String()),
			)
			// the root signature covers the body alone, and no post-quantum
			// policy is set, so the proof is carried and stored unchecked
			record.PostQuantumProof = make([]byte, proofByteCount)
			for i := range record.PostQuantumProof {
				record.PostQuantumProof[i] = fill + byte(i)
			}
			return record
		}
		publicKeys := []ed25519.PublicKey{}
		ips := []netip.Addr{}
		for i := range recordCount {
			publicKey := newTestExtenderKey(t)
			ip := netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", 10+i))
			if _, err := directory.ApplyRecord(signRecord(publicKey, ip, clock.Now(), byte(i)), ExtenderSourceFeed); err != nil {
				t.Fatal(err)
			}
			publicKeys = append(publicKeys, publicKey)
			ips = append(ips, ip)
		}
		// the loop ends with one last save, which every record is in; the saves
		// below are this test's alone
		directory.endSaveLoop()

		counterSaveAllocated := testLeastAllocatedByteCount(5, func() {
			directory.RecordSuccess(ips[0], ExtenderConnectModeTcpTls)
			directory.save()
		})
		t.Logf("proofs of %d bytes: a counter save allocated %d bytes", proofByteCount, counterSaveAllocated)
		if counterSaveByteCount <= counterSaveAllocated {
			t.Fatalf(
				"proofs of %d bytes: a counter save allocated %d bytes, expected under %d whatever the records hold (%d records)",
				proofByteCount,
				counterSaveAllocated,
				counterSaveByteCount,
				recordCount,
			)
		}

		clock.advance(time.Minute)
		newerRecord := signRecord(publicKeys[0], ips[0], clock.Now(), 0xA5)
		newerRecordBytes, err := proto.Marshal(newerRecord)
		if err != nil {
			t.Fatal(err)
		}
		recordChangeAllocated := testLeastAllocatedByteCount(1, func() {
			if _, err := directory.ApplyRecord(newerRecord, ExtenderSourceFeed); err != nil {
				t.Fatal(err)
			}
			directory.save()
		})
		t.Logf(
			"proofs of %d bytes: a record change allocated %d bytes for an encoding of %d",
			proofByteCount,
			recordChangeAllocated,
			len(newerRecordBytes),
		)
		// the changed record is encoded again, and none of the others
		if recordChangeAllocated < uint64(len(newerRecordBytes)) ||
			uint64(len(newerRecordBytes)+counterSaveByteCount) <= recordChangeAllocated {
			t.Fatalf(
				"proofs of %d bytes: a record change allocated %d bytes, expected its record's encoding of %d bytes and under %d more",
				proofByteCount,
				recordChangeAllocated,
				len(newerRecordBytes),
				counterSaveByteCount,
			)
		}

		// and what was written holds the newer record
		func() {
			store.stateLock.Lock()
			defer store.stateLock.Unlock()
			store.capture = true
		}()
		directory.RecordSuccess(ips[0], ExtenderConnectModeTcpTls)
		directory.save()
		state := &extenderDirectoryStoreState{}
		func() {
			store.stateLock.Lock()
			defer store.stateLock.Unlock()
			if err := json.Unmarshal(store.stateBytes, state); err != nil {
				t.Fatal(err)
			}
		}()
		if len(state.Records) != recordCount {
			t.Fatalf("saved records = %d, expected %d", len(state.Records), recordCount)
		}
		found := false
		for _, storeRecord := range state.Records {
			record := &protocol.ExtenderRecord{}
			if err := proto.Unmarshal(storeRecord.Record, record); err != nil {
				t.Fatal(err)
			}
			if proto.Equal(record, newerRecord) {
				found = true
			}
		}
		if !found {
			t.Fatalf("proofs of %d bytes: the save after the record change does not hold the newer record", proofByteCount)
		}
	}
}

// The saves a stream of counter changes and then a record change produce: the
// counter changes inside one CounterSaveTimeout are one write, at the end of
// the window that began with the first of them, and a record change is
// written SaveTimeout after it lands, carrying the counter change pending
// before it. The window is the default, 30 seconds.
func TestExtenderDirectoryCounterChangesSaveOncePerWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newTestClock()
		store := newTestExtenderDirectoryStore()
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
			settings.Store = store
		})
		saveTimeout := directory.settings.SaveTimeout
		assertSaves := func(when string, expectSaveCount int) *extenderDirectoryStoreState {
			t.Helper()
			synctest.Wait()
			saveCount, stateBytes := store.counts()
			if saveCount != expectSaveCount {
				t.Fatalf("%s: saves = %d, expected %d", when, saveCount, expectSaveCount)
			}
			state := &extenderDirectoryStoreState{}
			if 0 < saveCount {
				if err := json.Unmarshal(stateBytes, state); err != nil {
					t.Fatal(err)
				}
			}
			return state
		}
		storedSuccessCount := func(state *extenderDirectoryStoreState, ip netip.Addr) int {
			t.Helper()
			for _, storeAddress := range state.Addresses {
				if storeAddress.Ip == ip.String() {
					return storeAddress.SuccessCount
				}
			}
			t.Fatalf("%s is not stored", ip)
			return 0
		}

		ip := netip.MustParseAddr("192.0.2.1")
		applyTestExpiringRecord(t, directory, rootPrivateKey, clock, ip.String(), 24*time.Hour)
		time.Sleep(saveTimeout)
		assertSaves("a record applied", 1)

		// one dial outcome a second for 29 seconds: the window that began with
		// the first is still open after the last
		for i := range 29 {
			directory.RecordSuccess(ip, ExtenderConnectModeTcpTls)
			time.Sleep(time.Second)
			assertSaves(fmt.Sprintf("%d dial outcomes", i+1), 1)
		}
		// 30 seconds after the first: one write, of all 29
		time.Sleep(time.Second)
		state := assertSaves("the window ended", 2)
		if successCount := storedSuccessCount(state, ip); successCount != 29 {
			t.Fatalf("stored success count = %d, expected 29", successCount)
		}

		// a record change inside the next window is not held for it
		directory.RecordSuccess(ip, ExtenderConnectModeTcpTls)
		time.Sleep(5 * time.Second)
		assertSaves("a dial outcome 5 seconds ago", 2)
		otherIp := netip.MustParseAddr("192.0.2.2")
		applyTestExpiringRecord(t, directory, rootPrivateKey, clock, otherIp.String(), 24*time.Hour)
		time.Sleep(saveTimeout)
		state = assertSaves("a record applied in a window", 3)
		if len(state.Records) != 2 {
			t.Fatalf("stored records = %d, expected 2", len(state.Records))
		}
		if successCount := storedSuccessCount(state, ip); successCount != 30 {
			t.Fatalf("stored success count = %d, expected the pending dial outcome written with the record", successCount)
		}

		// nothing is left to write
		time.Sleep(time.Hour)
		assertSaves("an hour later", 3)
	})
}

// Every change to what the store holds beyond the counters of known addresses
// is written SaveTimeout after it lands, even inside a window a counter change
// opened, and carries that counter change with it; a reset writes before it
// returns.
func TestExtenderDirectoryStructuralChangesSavePromptly(t *testing.T) {
	type structuralChange struct {
		name   string
		change func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock)
		// whether the change writes before it returns, rather than one save
		// timeout later
		synchronous bool
	}
	cases := []structuralChange{
		{
			name: "record",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				applyTestExpiringRecord(t, directory, rootPrivateKey, clock, "192.0.2.20", 24*time.Hour)
			},
		},
		{
			name: "revocation",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				revocation := signTestRevocation(t, rootPrivateKey, newTestExtenderKey(t), clock.Now())
				if _, err := directory.ApplyRevocation(revocation); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "bootstrap address",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				directory.AddBootstrap(netip.MustParseAddr("192.0.2.21"), ExtenderSourceDns)
			},
		},
		{
			name: "manual address",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				directory.AddManual(netip.MustParseAddr("192.0.2.22"))
			},
		},
		{
			name: "country hint",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				directory.SetCountryHint("de")
			},
		},
		{
			name: "platform hint",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				directory.SetLocationHint("", nil, &LocationCoordinates{Lat: 37.5, Lon: -122})
			},
		},
		{
			name: "address removed on a failure",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				ip := netip.MustParseAddr("192.0.2.23")
				func() {
					directory.stateLock.Lock()
					defer directory.stateLock.Unlock()
					// an address known for days that has never answered
					directory.ipAddresses[ip] = &extenderDirectoryAddress{
						ip:               ip,
						source:           ExtenderSourceDns,
						addTime:          clock.Now().Add(-48 * time.Hour),
						failureCount:     1,
						firstFailureTime: clock.Now().Add(-48 * time.Hour),
						lastFailureTime:  clock.Now().Add(-48 * time.Hour),
					}
				}()
				directory.RecordFailure(ip, ExtenderConnectModeTcpTls)
				if testDirectoryKnown(directory, ip) {
					t.Fatal("the failure did not remove the address")
				}
			},
		},
		{
			name: "expire",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				ip := netip.MustParseAddr("192.0.2.24")
				func() {
					directory.stateLock.Lock()
					defer directory.stateLock.Unlock()
					// an address known for days that has never answered, which
					// the removal policy takes at the next tick
					directory.ipAddresses[ip] = &extenderDirectoryAddress{
						ip:               ip,
						source:           ExtenderSourceDns,
						addTime:          clock.Now().Add(-48 * time.Hour),
						failureCount:     1,
						firstFailureTime: clock.Now().Add(-48 * time.Hour),
						lastFailureTime:  clock.Now().Add(-48 * time.Hour),
					}
				}()
				if !directory.Expire(clock.Now()) {
					t.Fatal("expire changed nothing")
				}
			},
		},
		{
			name: "reset",
			change: func(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) {
				directory.Reset(nil)
			},
			synchronous: true,
		},
	}
	for _, c := range cases {
		synctest.Test(t, func(t *testing.T) {
			clock := newTestClock()
			store := newTestExtenderDirectoryStore()
			directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
				settings.Store = store
			})
			saveTimeout := directory.settings.SaveTimeout
			assertSaves := func(when string, expectSaveCount int) []byte {
				t.Helper()
				synctest.Wait()
				saveCount, stateBytes := store.counts()
				if saveCount != expectSaveCount {
					t.Fatalf("%s: %s: saves = %d, expected %d", c.name, when, saveCount, expectSaveCount)
				}
				return stateBytes
			}

			ip := netip.MustParseAddr("192.0.2.1")
			applyTestExpiringRecord(t, directory, rootPrivateKey, clock, ip.String(), 24*time.Hour)
			time.Sleep(saveTimeout)
			assertSaves("the first record", 1)

			// a counter change opens a window, and the change lands 5 seconds in
			directory.RecordSuccess(ip, ExtenderConnectModeTcpTls)
			time.Sleep(5 * time.Second)
			assertSaves("a dial outcome", 1)
			c.change(t, directory, rootPrivateKey, clock)
			if !c.synchronous {
				assertSaves("the change landing", 1)
				time.Sleep(saveTimeout)
			}
			stateBytes := assertSaves("one save timeout after the change", 2)
			if c.synchronous {
				return
			}
			state := &extenderDirectoryStoreState{}
			if err := json.Unmarshal(stateBytes, state); err != nil {
				t.Fatal(err)
			}
			carried := false
			for _, storeAddress := range state.Addresses {
				if storeAddress.Ip == ip.String() && storeAddress.SuccessCount == 1 {
					carried = true
				}
			}
			if !carried {
				t.Fatalf("%s: the write did not carry the pending dial outcome", c.name)
			}
			time.Sleep(time.Hour)
			assertSaves("an hour later", 2)
		})
	}
}

// A change after the webrtc carrier is turned on or off is published, and so
// saved: the toggle publishes through the directory's version, so the next
// change's version is one the change monitor does not hold yet.
func TestExtenderDirectoryChangeAfterAWebRtcToggleIsPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newTestClock()
		store := newTestExtenderDirectoryStore()
		directory, _ := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
			settings.Store = store
		})
		for i, enabled := range []bool{true, false} {
			directory.SetWebRtcCarrierEnabled(enabled)
			_, notify := directory.ChangeMonitor().Get()
			directory.AddBootstrap(netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", 50+i)), ExtenderSourceDns)
			select {
			case <-notify:
			default:
				t.Fatalf("toggle %d: the address added after it was not published", i+1)
			}
			time.Sleep(directory.settings.SaveTimeout)
			synctest.Wait()
			_, stateBytes := store.counts()
			state := &extenderDirectoryStoreState{}
			if err := json.Unmarshal(stateBytes, state); err != nil {
				t.Fatal(err)
			}
			if len(state.Addresses) != i+1 {
				t.Fatalf("toggle %d: stored addresses = %d, expected the address added after it saved", i+1, len(state.Addresses))
			}
		}
	})
}

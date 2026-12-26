package connect

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"runtime/pprof"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What the heap can gain over a measure that is not what a directory holds:
// the channels its changes replace and the runtime's caches.
const testHeldForeignByteCount = 1024

// The least and the most bytes `measure` reads off the settled heap in five
// runs. What the directory keeps is in every run; the runtime gains or gives
// back a few KiB of its own in one run in ten. A run it starts a thread in does
// not count: the thread's 5 KiB are on the heap too.
func testSettledByteCounts(measure func() ByteCount) (least ByteCount, most ByteCount) {
	// the process's first read of its metrics makes their table, 9 KiB
	scratchDeviceSettledHeap()
	threadCreate := pprof.Lookup("threadcreate")
	byteCounts := []ByteCount{}
	for len(byteCounts) < 5 {
		threadCount := threadCreate.Count()
		byteCount := measure()
		if threadCreate.Count() == threadCount {
			byteCounts = append(byteCounts, byteCount)
		}
	}
	return slices.Min(byteCounts), slices.Max(byteCounts)
}

// Applies each TXT value as the bootstrap does.
func applyTestTxts(t *testing.T, directory *ExtenderDirectory, txts []string) {
	t.Helper()
	for _, txt := range txts {
		message, err := DecodeExtenderDnsRecord(txt)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := directory.ApplySource(message, ExtenderSourceDns); err != nil {
			t.Fatal(err)
		}
	}
}

// Holds the directory's count to a count of all it holds taken from nothing.
func checkTestHeldByteCount(t *testing.T, directory *ExtenderDirectory, step string) {
	t.Helper()
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	heldByteCount := directory.HeldByteCount()
	keyRecordsByteCount := ByteCount(0)
	for keyHex, keyRecord := range directory.keyHexRecords {
		if byteCount := keyRecord.byteCount(); keyRecord.heldByteCount != byteCount {
			t.Errorf("%s: %s is counted at %d bytes and holds %d", step, keyHex[:8], keyRecord.heldByteCount, byteCount)
		}
		keyRecordsByteCount += keyRecord.byteCount()
	}
	if directory.held.keyRecordsByteCount != keyRecordsByteCount {
		t.Errorf("%s: the records are counted at %d bytes and hold %d", step, directory.held.keyRecordsByteCount, keyRecordsByteCount)
	}
	addressTextsByteCount := ByteCount(0)
	for _, address := range directory.ipAddresses {
		if address.text != nil {
			addressTextsByteCount += address.text.byteCount()
		}
	}
	if directory.held.addressTextsByteCount != addressTextsByteCount {
		t.Errorf("%s: the texts are counted at %d bytes and hold %d", step, directory.held.addressTextsByteCount, addressTextsByteCount)
	}
	directory.settleHeldWithLock()
	if settledByteCount := directory.HeldByteCount(); heldByteCount != settledByteCount {
		t.Errorf("%s: %d bytes were published, and the directory holds %d", step, heldByteCount, settledByteCount)
	}
}

// The directory's count follows the heap: at the packet tunnel's budget, with
// a few records, at the active cap, and with eight times the cap applied
// through it, and without the caps, it covers what the directory keeps within
// an eighth over. The close gives back both.
func TestExtenderDirectoryHeldByteCountFollowsTheHeap(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	measure := func(name string, count int, configure func(settings *ExtenderDirectorySettings)) {
		var heldByteCount, closedByteCount ByteCount
		activeCount := 0
		closedKeptByteCounts := []ByteCount{}
		keptByteCount, mostKeptByteCount := testSettledByteCounts(func() ByteCount {
			clock := newTestClock()
			directory, rootPrivateKey := newTestExtenderDirectory(t, clock, configure)
			txts := []string{}
			for i := range count {
				txts = append(txts, testExtenderDnsRecordTxt(t, rootPrivateKey, clock, fmt.Sprintf("2001:db8::%x", i+1)))
			}
			emptyByteCount := directory.HeldByteCount()
			before := scratchDeviceSettledHeap()
			applyTestTxts(t, directory, txts)
			held := scratchDeviceSettledHeap()
			heldByteCount = directory.HeldByteCount() - emptyByteCount
			activeCount = directory.ActiveRecordCount()
			directory.Close()
			closed := scratchDeviceSettledHeap()
			closedByteCount = directory.HeldByteCount() - emptyByteCount
			runtime.KeepAlive(txts)
			runtime.KeepAlive(directory)
			closedKeptByteCounts = append(closedKeptByteCounts, ByteCount(closed.liveByteCount)-ByteCount(before.liveByteCount))
			return ByteCount(held.liveByteCount) - ByteCount(before.liveByteCount)
		})
		closedKeptByteCount := slices.Min(closedKeptByteCounts)
		t.Logf("%s: %d of %d records kept, %d bytes, counted %d (%+.1f%%); closed %d bytes, counted %d",
			name, activeCount, count, keptByteCount, heldByteCount,
			100*float64(heldByteCount-keptByteCount)/float64(keptByteCount),
			closedKeptByteCount, closedByteCount)
		if heldByteCount+testHeldForeignByteCount < keptByteCount {
			t.Errorf("%s: %d bytes are counted of the %d the directory keeps", name, heldByteCount, keptByteCount)
		}
		if 9*mostKeptByteCount < 8*heldByteCount {
			t.Errorf("%s: %d bytes are counted, more than an eighth over the %d the directory keeps", name, heldByteCount, mostKeptByteCount)
		}
		if testHeldForeignByteCount < closedKeptByteCount {
			t.Errorf("%s: the closed directory keeps %d bytes", name, closedKeptByteCount)
		}
		if 0 < closedByteCount {
			t.Errorf("%s: the closed directory counts %d bytes more than an empty one", name, closedByteCount)
		}
	}
	noCaps := func(settings *ExtenderDirectorySettings) {
		settings.MaxActiveRecordCount = 0
		settings.MaxAddressCount = 0
	}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		measure("8 records", 8, nil)
		measure("half the active cap", 32, nil)
		measure("the active cap", 64, nil)
		measure("eight times the active cap", 512, nil)
		measure("512 records and no cap", 512, noCaps)
	})
}

// A store that keeps nothing of a save, and loads the bytes it was made with.
type testDiscardDirectoryStore struct {
	stateBytes []byte
}

func (self *testDiscardDirectoryStore) Load() ([]byte, error) {
	return self.stateBytes, nil
}

func (self *testDiscardDirectoryStore) Save(stateBytes []byte) error {
	return nil
}

// The count follows the heap through a store: a save, whose encodings take the
// place of the messages' own bytes, and a load of what it wrote, within an
// eighth over.
func TestExtenderDirectoryHeldByteCountFollowsAStore(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const count = 128
	noCaps := func(settings *ExtenderDirectorySettings) {
		settings.MaxActiveRecordCount = 0
		settings.MaxAddressCount = 0
		settings.MaxRevokedRecordCount = 0
		settings.SaveTimeout = time.Hour
	}
	check := func(name string, keptByteCount ByteCount, mostKeptByteCount ByteCount, heldByteCount ByteCount) {
		t.Helper()
		t.Logf("%s: kept %d bytes, counted %d (%+.1f%%)",
			name, keptByteCount, heldByteCount, 100*float64(heldByteCount-keptByteCount)/float64(keptByteCount))
		if heldByteCount+testHeldForeignByteCount < keptByteCount {
			t.Errorf("%s: %d bytes are counted of the %d the directory keeps", name, heldByteCount, keptByteCount)
		}
		if 9*mostKeptByteCount < 8*heldByteCount {
			t.Errorf("%s: %d bytes are counted, more than an eighth over the %d the directory keeps", name, heldByteCount, mostKeptByteCount)
		}
	}

	var stateBytes []byte
	var heldByteCount ByteCount
	keptByteCount, mostKeptByteCount := testSettledByteCounts(func() ByteCount {
		clock := newTestClock()
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
			noCaps(settings)
			settings.Store = &testDiscardDirectoryStore{}
		})
		messageBytes := [][]byte{}
		add := func(message *protocol.ExtenderGossipMessage) {
			b, err := proto.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			messageBytes = append(messageBytes, b)
		}
		for i := range count {
			publicKey := newTestExtenderKey(t)
			add(&protocol.ExtenderGossipMessage{Message: &protocol.ExtenderGossipMessage_Record{
				Record: signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour),
					testExtenderAddress(fmt.Sprintf("2001:db8::%x", i+1))),
			}})
			if i%4 == 0 {
				add(&protocol.ExtenderGossipMessage{Message: &protocol.ExtenderGossipMessage_Revocation{
					Revocation: signTestRevocation(t, rootPrivateKey, publicKey, clock.Now().Add(time.Second)),
				}})
			}
		}
		emptyByteCount := directory.HeldByteCount()
		before := scratchDeviceSettledHeap()
		for _, b := range messageBytes {
			message := &protocol.ExtenderGossipMessage{}
			if err := proto.Unmarshal(b, message); err != nil {
				t.Fatal(err)
			}
			if _, err := directory.ApplySource(message, ExtenderSourceDns); err != nil {
				t.Fatal(err)
			}
		}
		directory.save()
		after := scratchDeviceSettledHeap()
		runtime.KeepAlive(messageBytes)
		heldByteCount = directory.HeldByteCount() - emptyByteCount

		store := newTestExtenderDirectoryStore()
		directory.settings.Store = store
		directory.AddBootstrap(netip.MustParseAddr("192.0.2.1"), ExtenderSourceDns)
		directory.save()
		_, stateBytes = store.counts()
		return ByteCount(after.liveByteCount) - ByteCount(before.liveByteCount)
	})
	check("saved", keptByteCount, mostKeptByteCount, heldByteCount)

	keptByteCount, mostKeptByteCount = testSettledByteCounts(func() ByteCount {
		settings := DefaultExtenderDirectorySettings()
		noCaps(settings)
		settings.Now = newTestClock().Now
		settings.NetworkHosts = []string{testExtenderNetworkHost}
		settings.Store = &testDiscardDirectoryStore{stateBytes: stateBytes}
		before := scratchDeviceSettledHeap()
		directory := NewExtenderDirectory(t.Context(), settings)
		after := scratchDeviceSettledHeap()
		defer directory.Close()
		if count := len(directory.keyHexRecords); count != 128 {
			t.Fatalf("%d identities loaded, expected 128", count)
		}
		heldByteCount = directory.HeldByteCount()
		return ByteCount(after.liveByteCount) - ByteCount(before.liveByteCount)
	})
	check("loaded", keptByteCount, mostKeptByteCount, heldByteCount)
}

// Entries that come and go one for one leave a map the directory holds with
// the entries it holds, and never more slots than twice them take.
func TestPutHeldEntryBoundsAChurnedMap(t *testing.T) {
	const heldCount = 64
	entries := map[int]int{}
	putCount := 0
	for i := range 100 * heldCount {
		putHeldEntry(&entries, &putCount, i, i)
		// a put of a held key takes no slot
		putHeldEntry(&entries, &putCount, i, -i)
		if heldCount < len(entries) {
			delete(entries, i-heldCount)
		}
		if putCount < len(entries) || 2*(heldCount+1) < putCount {
			t.Fatalf("after %d entries the map holds %d and counts %d put in it", i+1, len(entries), putCount)
		}
	}
	for i := 99 * heldCount; i < 100*heldCount; i += 1 {
		if value, ok := entries[i]; !ok || value != -i {
			t.Fatalf("entry %d is %d, held %t", i, value, ok)
		}
	}
	if len(entries) != heldCount {
		t.Errorf("the map holds %d entries, expected %d", len(entries), heldCount)
	}
}

// Every way the directory changes keeps the count what it holds: records
// applied, replaced, revoked, evicted and expired, a save that replaces their
// messages' bytes with its encodings, addresses added and removed, keys kept
// and vouched for, a root key change, a release forgotten, a reset, and a load,
// each before a snapshot and after it, whose texts the directory keeps.
func TestExtenderDirectoryHeldByteCountIsWhatARecountFinds(t *testing.T) {
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	configure := func(settings *ExtenderDirectorySettings) {
		settings.Store = store
		settings.MaxActiveRecordCount = 12
		settings.MaxAddressCount = 24
		settings.MaxRevokedRecordCount = 4
		settings.SaveTimeout = time.Hour
		newTestSnapshotTexts().configure(settings)
	}
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, configure)
	check := func(step string) {
		t.Helper()
		checkTestHeldByteCount(t, directory, step)
		directory.Snapshot()
		checkTestHeldByteCount(t, directory, step+", and a snapshot")
	}
	check("made")
	emptyByteCount := directory.HeldByteCount()

	_, release := directory.ServeProbePeers()
	directory.SetBlockEvidence(&ExtenderBlockEvidenceSettings{Enabled: true, MaxSuspectCount: 4, MaxWindow: time.Hour})
	// a subscriber that reads nothing, so each step below also settles what its
	// queue holds that the directory no longer does
	_, unsubscribeSlow := directory.Subscribe()
	defer unsubscribeSlow()
	publicKeys := []ed25519.PublicKey{}
	apply := func(publicKey ed25519.PublicKey, ips ...string) {
		t.Helper()
		addresses := []*protocol.ExtenderAddress{}
		for _, ip := range ips {
			addresses = append(addresses, testExtenderAddress(ip))
		}
		record := signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), addresses...)
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 20 {
		publicKeys = append(publicKeys, newTestExtenderKey(t))
		apply(publicKeys[i], fmt.Sprintf("192.0.2.%d", i+1), fmt.Sprintf("2001:db8::%x", i+1))
		check(fmt.Sprintf("record %d", i))
	}
	// less what the slow subscriber has queued
	fullByteCount := directory.HeldByteCount() - directory.queuedByteCount()

	directory.save()
	check("saved")
	clock.advance(time.Minute)
	for i := range 20 {
		apply(publicKeys[i], fmt.Sprintf("192.0.2.%d", i+1))
		check(fmt.Sprintf("record %d again", i))
	}
	directory.save()
	check("saved again")
	for i := 12; i < 20; i += 1 {
		revocation := signTestRevocation(t, rootPrivateKey, publicKeys[i], clock.Now().Add(time.Second))
		if _, err := directory.ApplyRevocationSource(revocation, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("revocation %d", i))
	}
	directory.save()
	check("revocations saved")

	ip := netip.MustParseAddr("192.0.2.200")
	directory.AddBootstrap(ip, ExtenderSourceDns)
	check("bootstrap")
	directory.AddManual(netip.MustParseAddr("192.0.2.201"))
	check("manual")
	directory.SetInUse(ip, 1)
	check("in use")
	directory.SetInUse(ip, -1)
	check("not in use")
	directory.KeepPublicKey(publicKeys[0])
	directory.KeepPublicKey(newTestExtenderKey(t))
	check("kept keys")
	for i := range 20 {
		directory.RecordSuccess(netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", i+1)), ExtenderConnectModeTcpTls)
		directory.RecordFailure(netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", i+1)), ExtenderConnectModeTcpTls)
		check(fmt.Sprintf("outcomes %d", i))
	}
	directory.BlockEvidenceLook(nil)
	check("evidence look")
	directory.BlockEvidencePathChanged()
	check("path changed")
	_, unsubscribe := directory.Subscribe()
	check("subscribed")
	unsubscribe()
	check("unsubscribed")
	release()
	check("probe peers released")
	directory.ForgetGatedRecords()
	check("gated forgotten")

	store.stateLock.Lock()
	stateBytes := store.stateBytes
	store.stateLock.Unlock()
	loaded, _ := newTestLoadedDirectory(t, clock, stateBytes)
	checkTestHeldByteCount(t, loaded, "loaded")
	if loaded.HeldByteCount() <= emptyByteCount {
		t.Errorf("the loaded directory counts %d bytes, no more than an empty one", loaded.HeldByteCount())
	}
	loaded.Close()
	checkTestHeldByteCount(t, loaded, "loaded and closed")

	directory.SetMaxActiveRecordCount(3)
	check("a smaller cap")
	clock.advance(48 * time.Hour)
	directory.Expire(clock.Now())
	check("expired")
	expiredByteCount := directory.HeldByteCount() - directory.queuedByteCount()
	if fullByteCount <= expiredByteCount {
		t.Errorf("%d bytes are counted after the records expired, and %d with them", expiredByteCount, fullByteCount)
	}
	apply(publicKeys[1], "192.0.2.2")
	otherRootPrivateKey, otherRootPublicKey := newTestRootKeyPair(t)
	directory.SetRootKeys(NewExtenderRootKeySet(otherRootPublicKey))
	check("other root keys")
	rootPrivateKey = otherRootPrivateKey
	clock.advance(time.Minute)
	apply(publicKeys[2], "192.0.2.3")
	apply(publicKeys[0], "192.0.2.1")
	check("under the other root key")
	directory.Reset(NewExtenderRootKeySet(otherRootPublicKey))
	check("reset")
	directory.Close()
	check("closed")
}

// The memory brake and a memory report read the count while the directory
// verifies every record it holds under its lock, so the count takes none.
func TestExtenderDirectoryHeldByteCountTakesNoLock(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	_, unsubscribe := directory.Subscribe()
	defer unsubscribe()
	record := signTestRecord(t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress("192.0.2.1"))
	if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
		t.Fatal(err)
	}
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	read := make(chan ByteCount, 1)
	go HandleError(func() {
		read <- directory.HeldByteCount()
	})
	select {
	case byteCount := <-read:
		if byteCount <= 0 {
			t.Errorf("an empty directory counts %d bytes", byteCount)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the count waits for the directory's lock")
	}
}

// A closed directory answers as an empty one and takes nothing more, and its
// last save holds what it held.
func TestExtenderDirectoryClosedHoldsNothing(t *testing.T) {
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
		settings.SaveTimeout = time.Hour
	})
	publicKey := newTestExtenderKey(t)
	record := signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress("192.0.2.1"))
	if _, err := directory.ApplyRecord(record, ExtenderSourceDns); err != nil {
		t.Fatal(err)
	}
	directory.Close()

	if count := directory.ActiveRecordCount(); count != 0 {
		t.Errorf("the closed directory holds %d records", count)
	}
	clock.advance(time.Minute)
	record = signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress("192.0.2.1"))
	if _, err := directory.ApplyRecord(record, ExtenderSourceDns); !errors.Is(err, errExtenderDirectoryClosed) {
		t.Errorf("a record applied to the closed directory: %v", err)
	}
	revocation := signTestRevocation(t, rootPrivateKey, publicKey, clock.Now())
	if _, err := directory.ApplyRevocationSource(revocation, ExtenderSourceDns); !errors.Is(err, errExtenderDirectoryClosed) {
		t.Errorf("a revocation applied to the closed directory: %v", err)
	}
	ip := netip.MustParseAddr("192.0.2.2")
	if directory.AddBootstrap(ip, ExtenderSourceDns) || directory.AddManual(ip) {
		t.Error("the closed directory took an address")
	}
	_, stateBytes := store.counts()
	loaded, _ := newTestLoadedDirectory(t, clock, stateBytes)
	if !loaded.IsActiveKey(publicKey) {
		t.Error("the last save does not hold the record")
	}
}

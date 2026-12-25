package connect

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net/netip"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The status reads the directory's snapshot on every change, so a snapshot
// makes no text that an earlier one made: the texts of an extender are made
// once and kept with it, and the order is taken from them.

// The addresses of a list of extenders, half of each family.
func testSnapshotIps(count int) []string {
	ips := []string{}
	for i := range count {
		if i%2 == 0 {
			ips = append(ips, fmt.Sprintf("192.0.2.%d", i/2+1))
		} else {
			ips = append(ips, fmt.Sprintf("2001:db8:%x::%x", i, i))
		}
	}
	return ips
}

// Makes the texts the status shows, and counts how often each is made.
type testSnapshotTexts struct {
	publicKeyHexCounts map[string]int
	ipCounts           map[string]int
}

func newTestSnapshotTexts() *testSnapshotTexts {
	return &testSnapshotTexts{
		publicKeyHexCounts: map[string]int{},
		ipCounts:           map[string]int{},
	}
}

func (self *testSnapshotTexts) publicKeyText(publicKey []byte) string {
	keyHex := hex.EncodeToString(publicKey)
	self.publicKeyHexCounts[keyHex] += 1
	return "key " + keyHex
}

func (self *testSnapshotTexts) ipColorHex(ip string) string {
	self.ipCounts[ip] += 1
	return "color " + ip
}

func (self *testSnapshotTexts) configure(settings *ExtenderDirectorySettings) {
	settings.PublicKeyText = self.publicKeyText
	settings.IpColorHex = self.ipColorHex
}

func applyTestSnapshotRecord(
	t *testing.T,
	directory *ExtenderDirectory,
	rootPrivateKey ed25519.PrivateKey,
	publicKey ed25519.PublicKey,
	issueTime time.Time,
	addresses ...*protocol.ExtenderAddress,
) {
	t.Helper()
	record := signTestRecord(t, rootPrivateKey, publicKey, issueTime, issueTime.Add(24*time.Hour), addresses...)
	if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
		t.Fatal(err)
	}
}

// 200 extenders read 50 times: each key and each address is written once, and
// an extender that changes is not written again. One that left and came back is
// a new entry, written once more.
func TestExtenderDirectorySnapshotMakesEachTextOnce(t *testing.T) {
	const count = 200
	const readCount = 50
	clock := newTestClock()
	texts := newTestSnapshotTexts()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, texts.configure)
	ips := testSnapshotIps(count)
	publicKeys := []ed25519.PublicKey{}
	for _, ip := range ips {
		publicKey := newTestExtenderKey(t)
		publicKeys = append(publicKeys, publicKey)
		applyTestSnapshotRecord(t, directory, rootPrivateKey, publicKey, clock.Now(), testExtenderAddress(ip))
	}
	if len(texts.publicKeyHexCounts) != 0 || len(texts.ipCounts) != 0 {
		t.Errorf("%d keys and %d addresses were written before a snapshot was read", len(texts.publicKeyHexCounts), len(texts.ipCounts))
	}

	version := directory.ChangeMonitor().Value()
	first := directory.Snapshot()
	if len(first.Entries) != count {
		t.Fatalf("%d entries, expected %d", len(first.Entries), count)
	}
	check := func(step string, publicKeyCount func(i int) int, ipCount func(i int) int) {
		t.Helper()
		for i, ip := range ips {
			if made := texts.publicKeyHexCounts[hex.EncodeToString(publicKeys[i])]; made != publicKeyCount(i) {
				t.Fatalf("%s: the key of %s was written %d times, expected %d", step, ip, made, publicKeyCount(i))
			}
			if made := texts.ipCounts[ip]; made != ipCount(i) {
				t.Fatalf("%s: the color of %s was made %d times, expected %d", step, ip, made, ipCount(i))
			}
		}
	}
	once := func(i int) int { return 1 }
	check("the first read", once, once)
	for range readCount - 1 {
		snapshot := directory.Snapshot()
		for i, entry := range snapshot.Entries {
			if kept := first.Entries[i]; entry.IpText != kept.IpText || unsafe.StringData(entry.IpText) != unsafe.StringData(kept.IpText) {
				t.Fatalf("the text of %s was made again", entry.Ip)
			}
		}
	}
	check("50 reads", once, once)
	if read := directory.ChangeMonitor().Value(); read != version {
		t.Errorf("the reads published version %d after %d", read, version)
	}

	// every extender changes: a new record, a dial, a connection
	clock.advance(time.Minute)
	for i, ip := range ips {
		applyTestSnapshotRecord(t, directory, rootPrivateKey, publicKeys[i], clock.Now(), testExtenderAddress(ip, ExtenderCarrierTcp))
		directory.RecordSuccess(netip.MustParseAddr(ip), ExtenderConnectModeTcpTls)
		directory.SetInUse(netip.MustParseAddr(ip), 1)
	}
	directory.Snapshot()
	check("a change of each", once, once)

	// the first extender leaves and comes back
	directory.Reset(directory.RootKeys())
	directory.Snapshot()
	clock.advance(time.Minute)
	applyTestSnapshotRecord(t, directory, rootPrivateKey, publicKeys[0], clock.Now(), testExtenderAddress(ips[0]))
	for range readCount {
		directory.Snapshot()
	}
	oneMoreForTheFirst := func(i int) int {
		if i == 0 {
			return 2
		}
		return 1
	}
	check("one that came back", oneMoreForTheFirst, oneMoreForTheFirst)
}

// A snapshot allocates for what it hands out and not for its order: for each
// extender its own copy of the key and of the carriers, and for the whole the
// snapshot, the entries and the list of them. With two texts for each
// comparison and a dial candidate for each entry, 200 extenders took 5,300.
func TestExtenderDirectorySnapshotOrderAllocatesNothing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, count := range []int{0, 50, 200, 400} {
		clock := newTestClock()
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, newTestSnapshotTexts().configure)
		for _, ip := range testSnapshotIps(count) {
			applyTestSnapshotRecord(t, directory, rootPrivateKey, newTestExtenderKey(t), clock.Now(), testExtenderAddress(ip))
		}
		directory.Snapshot()
		allocations := testing.AllocsPerRun(50, func() {
			directory.Snapshot()
		})
		t.Logf("%d extenders: %.0f objects a snapshot", count, allocations)
		if bound := float64(3 + 2*count); bound < allocations {
			t.Errorf("a snapshot of %d extenders makes %.0f objects, more than %.0f", count, allocations, bound)
		}
	}
}

// The snapshot as it was read before the texts were kept: every entry from the
// candidate of its address, ordered by the text of the address made at each
// comparison.
func testSnapshotFromCandidates(directory *ExtenderDirectory, texts *testSnapshotTexts) *ExtenderDirectorySnapshot {
	now := directory.settings.Now()
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	snapshot := &ExtenderDirectorySnapshot{Entries: []*ExtenderDirectoryEntry{}}
	for _, address := range directory.ipAddresses {
		candidate := directory.candidateWithLock(address, now)
		entry := &ExtenderDirectoryEntry{
			Ip:              address.ip,
			IpText:          address.ip.String(),
			ColorHex:        "color " + address.ip.String(),
			IpVersion:       addressIpVersion(address.ip),
			PublicKey:       candidate.PublicKey,
			Carriers:        candidate.Carriers,
			CountryCode:     candidate.CountryCode,
			ContinentCode:   candidate.ContinentCode,
			DirectoryTier:   candidate.DirectoryTier,
			Latency:         candidate.Latency,
			State:           directory.addressStateWithLock(address, now),
			Source:          address.source,
			LastSuccessTime: address.lastSuccessTime,
			LastFailureTime: address.lastFailureTime,
			SuccessCount:    address.successCount,
			FailureCount:    address.failureCount,
			InUse:           directory.ipInUseCounts[address.ip],
			LimitedUntil:    candidate.LimitedUntil,
		}
		if 0 < len(candidate.PublicKey) {
			entry.PublicKeyText = "key " + hex.EncodeToString(candidate.PublicKey)
		}
		if keyRecord := directory.keyHexRecords[address.publicKeyHex]; keyRecord != nil && keyRecord.recordBody != nil {
			if 0 < keyRecord.recordBody.ExpireTimeMs {
				entry.ExpireTime = time.UnixMilli(int64(keyRecord.recordBody.ExpireTimeMs))
			}
		}
		snapshot.Entries = append(snapshot.Entries, entry)
		snapshot.KnownCount += 1
		if 0 < entry.InUse {
			snapshot.InUseCount += 1
		}
		switch entry.State {
		case ExtenderStateActive, ExtenderStateUnverified:
			snapshot.ActiveCount += 1
		case ExtenderStateWarning:
			snapshot.WarningCount += 1
		case ExtenderStateHold:
			snapshot.HoldCount += 1
		}
	}
	slices.SortFunc(snapshot.Entries, func(a *ExtenderDirectoryEntry, b *ExtenderDirectoryEntry) int {
		return strings.Compare(a.Ip.String(), b.Ip.String())
	})
	return snapshot
}

// The order and the contents are what they were, with extenders of each family,
// texts that begin the same, with and without a key, and ones that come, change
// and go. The snapshot holds each at the state of its own time: a later change
// does not reach one already read, and what a reader does to one reaches no
// other.
func TestExtenderDirectorySnapshotReadsAsBeforeTheTextsWereKept(t *testing.T) {
	clock := newTestClock()
	texts := newTestSnapshotTexts()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		texts.configure(settings)
		settings.MaxExpiredRecordCount = 1
	})
	readSnapshots := []*ExtenderDirectorySnapshot{}
	readIps := [][]string{}
	check := func(step string, expectedIps ...string) {
		t.Helper()
		snapshot, expected := directory.Snapshot(), testSnapshotFromCandidates(directory, texts)
		ips := []string{}
		for i, entry := range snapshot.Entries {
			ips = append(ips, entry.Ip.String())
			if i < len(expected.Entries) && !reflect.DeepEqual(entry, expected.Entries[i]) {
				t.Errorf("%s: entry %d is\n%+v\nand was\n%+v", step, i, *entry, *expected.Entries[i])
			}
		}
		if !slices.Equal(ips, expectedIps) {
			t.Errorf("%s: the order is %v, expected %v", step, ips, expectedIps)
		}
		if !reflect.DeepEqual(snapshot, expected) {
			t.Errorf("%s: the snapshot is not what it was", step)
		}
		readSnapshots = append(readSnapshots, snapshot)
		readIps = append(readIps, ips)
	}
	check("empty")

	// without a key, in no order
	for _, ip := range []string{"192.0.2.2", "2001:db8::2", "192.0.2.100", "192.0.2.1", "192.0.2.10", "2001:db8::10", "2001:db8:1::1", "2001:db8::1"} {
		directory.AddBootstrap(netip.MustParseAddr(ip), ExtenderSourceDns)
	}
	directory.AddManual(netip.MustParseAddr("198.51.100.1"))
	unverifiedIps := []string{"192.0.2.1", "192.0.2.10", "192.0.2.100", "192.0.2.2", "198.51.100.1", "2001:db8:1::1", "2001:db8::1", "2001:db8::10", "2001:db8::2"}
	check("without keys", unverifiedIps...)

	// one key of both families, one of a family, one new address with carriers
	// of its own
	bothKey, singleKey, carriersKey := newTestExtenderKey(t), newTestExtenderKey(t), newTestExtenderKey(t)
	applyTestSnapshotRecord(t, directory, rootPrivateKey, bothKey, clock.Now(), testExtenderAddress("192.0.2.10"), testExtenderAddress("2001:db8::10"))
	applyTestSnapshotRecord(t, directory, rootPrivateKey, singleKey, clock.Now(), testExtenderAddress("192.0.2.2"))
	applyTestSnapshotRecord(t, directory, rootPrivateKey, carriersKey, clock.Now(),
		testExtenderAddress("192.0.2.11", ExtenderCarrierDns, "unknown", ExtenderCarrierWebRtc, ExtenderCarrierTcp))
	knownIps := []string{"192.0.2.1", "192.0.2.10", "192.0.2.100", "192.0.2.11", "192.0.2.2", "198.51.100.1", "2001:db8:1::1", "2001:db8::1", "2001:db8::10", "2001:db8::2"}
	check("with keys", knownIps...)

	// the webrtc carrier, which needs the record's id and a signaling path
	webRtcId := NewId()
	webRtcRecord, err := SignExtenderRecord(rootPrivateKey, &protocol.ExtenderRecordBody{
		PublicKey:      carriersKey,
		Addresses:      []*protocol.ExtenderAddress{testExtenderAddress("192.0.2.11", ExtenderCarrierWebRtc, ExtenderCarrierTcp)},
		TcpPort:        443,
		CountryCode:    "de",
		ContinentCode:  " eu",
		WebRtcClientId: webRtcId.Bytes(),
		IssueTimeMs:    uint64(clock.Now().Add(time.Second).UnixMilli()),
		ExpireTimeMs:   uint64(clock.Now().Add(48 * time.Hour).UnixMilli()),
		NetworkHost:    testExtenderNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := directory.ApplyRecord(webRtcRecord, ExtenderSourceFeed); err != nil {
		t.Fatal(err)
	}
	check("a record with webrtc", knownIps...)
	directory.SetWebRtcCarrierEnabled(true)
	check("webrtc on", knownIps...)

	// dials, connections, limits and latencies
	directory.RecordSuccess(netip.MustParseAddr("192.0.2.10"), ExtenderConnectModeTcpTls)
	directory.RecordFailure(netip.MustParseAddr("192.0.2.2"), ExtenderConnectModeTcpTls)
	directory.RecordFailure(netip.MustParseAddr("192.0.2.1"), ExtenderConnectModeTcpTls)
	directory.SetInUse(netip.MustParseAddr("2001:db8::10"), 2)
	directory.RecordLimited(netip.MustParseAddr("2001:db8::2"), time.Minute)
	directory.RecordLatency(netip.MustParseAddr("192.0.2.10"), 20*time.Millisecond, true)
	check("dialed", knownIps...)
	clock.advance(11 * time.Minute)
	check("the holds are over", knownIps...)

	// an address another key takes
	applyTestSnapshotRecord(t, directory, rootPrivateKey, singleKey, clock.Now(), testExtenderAddress("192.0.2.2"), testExtenderAddress("2001:db8::10"))
	check("an address of another key", knownIps...)
	if entry := testDirectoryEntry(t, directory, netip.MustParseAddr("2001:db8::10")); !bytes.Equal(entry.PublicKey, singleKey) {
		t.Errorf("the address is still %x's", entry.PublicKey)
	}

	// revoked, then expired and evicted beyond the one retained
	if _, err := directory.ApplyRevocation(signTestRevocation(t, rootPrivateKey, bothKey, clock.Now().Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	check("revoked", knownIps...)
	clock.advance(25 * time.Hour)
	check("expired", knownIps...)
	directory.Expire(clock.Now())
	check("evicted", testDirectoryIps(directory)...)
	if len(directory.Snapshot().Entries) >= len(knownIps) {
		t.Error("nothing was evicted")
	}

	directory.Reset(directory.RootKeys())
	check("reset")
	applyTestSnapshotRecord(t, directory, rootPrivateKey, singleKey, clock.Now().Add(time.Hour), testExtenderAddress("192.0.2.2"))
	check("one came back", "192.0.2.2")

	// a reader's own
	before := testSnapshotFromCandidates(directory, texts)
	own := directory.Snapshot().Entries[0]
	own.IpText, own.PublicKeyText, own.ColorHex = "", "", ""
	clear(own.PublicKey)
	clear(own.Carriers)
	if snapshot := directory.Snapshot(); !reflect.DeepEqual(snapshot, before) {
		t.Error("what a reader wrote to its snapshot reached another one")
	}
	for i, snapshot := range readSnapshots {
		ips := []string{}
		for _, entry := range snapshot.Entries {
			ips = append(ips, entry.IpText)
		}
		if !slices.Equal(ips, readIps[i]) {
			t.Errorf("snapshot %d reads %v after the later changes, and was %v", i, ips, readIps[i])
		}
	}
}

// Every known address, ordered by its text.
func testDirectoryIps(directory *ExtenderDirectory) []string {
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	ips := []string{}
	for ip := range directory.ipAddresses {
		ips = append(ips, ip.String())
	}
	slices.Sort(ips)
	return ips
}

// The texts are counted as the heap keeps them, and leave with their extenders:
// at the packet tunnel's budget and at the largest directory it allows, with
// texts of the size the status shows, the count covers what a first snapshot
// adds within an eighth over, and an empty directory keeps none.
func TestExtenderDirectoryHeldByteCountCountsTheSnapshotTexts(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		const count = 64
		var countedByteCount ByteCount
		keptByteCount, mostKeptByteCount := testSettledByteCounts(func() ByteCount {
			clock := newTestClock()
			directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
				// the length of the base58 of a key, and of a color
				settings.PublicKeyText = func(publicKey []byte) string {
					return hex.EncodeToString(publicKey)[:44]
				}
				settings.IpColorHex = func(ip string) string {
					return strings.Clone("aabbcc")
				}
			})
			for _, ip := range testSnapshotIps(count) {
				applyTestSnapshotRecord(t, directory, rootPrivateKey, newTestExtenderKey(t), clock.Now(), testExtenderAddress(ip))
			}
			heldByteCount := directory.HeldByteCount()
			before := scratchDeviceSettledHeap()
			directory.Snapshot()
			after := scratchDeviceSettledHeap()
			countedByteCount = directory.HeldByteCount() - heldByteCount
			directory.Reset(nil)
			directory.stateLock.Lock()
			textsByteCount := directory.held.addressTextsByteCount
			directory.stateLock.Unlock()
			if textsByteCount != 0 {
				t.Errorf("an empty directory counts %d bytes of texts", textsByteCount)
			}
			runtime.KeepAlive(directory)
			return ByteCount(after.liveByteCount) - ByteCount(before.liveByteCount)
		})
		t.Logf("the texts of %d extenders keep %d bytes, counted %d", count, keptByteCount, countedByteCount)
		if countedByteCount+testHeldForeignByteCount < keptByteCount {
			t.Errorf("%d bytes are counted of the %d the texts keep", countedByteCount, keptByteCount)
		}
		if 9*mostKeptByteCount < 8*(countedByteCount-testHeldForeignByteCount) {
			t.Errorf("%d bytes are counted, more than an eighth over the %d the texts keep", countedByteCount, mostKeptByteCount)
		}
	})
}

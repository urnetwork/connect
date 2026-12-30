//go:build !js

package connect

import (
	"crypto/ed25519"
	"net/netip"
	"runtime"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The vouched keys of the client directory (net_extender_directory_vouch.go,
// GEOMAP §2.4): a key whose record left for room alone stays admissible to a
// probe gate exactly as long as the record would have stayed active, and no
// key is admitted that the gate would have refused while the record was held.

// The continent of every record of a vouch test, which is the directory's
// hint: the cap evicts the records of the hinted continent oldest applied
// first, whatever order a rebuild of the index leaves them in.
const testVouchContinent = "EU"

// A directory whose active cap is one record and whose probe gate is served,
// and the gate's verifier. Every record is on the hinted continent, so each
// record applied evicts the one applied before it.
func newTestVouchDirectory(
	t *testing.T,
	clock *testClock,
	configure func(settings *ExtenderDirectorySettings),
) (*ExtenderDirectory, ed25519.PrivateKey, func(publicKey []byte) bool) {
	t.Helper()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxActiveRecordCount = 1
		if configure != nil {
			configure(settings)
		}
	})
	directory.SetContinentHint(testVouchContinent)
	verify, release := directory.ServeProbePeers()
	t.Cleanup(release)
	return directory, rootPrivateKey, verify
}

// Builds and signs one record of a vouch test, on the hinted continent.
func signTestVouchRecord(
	t *testing.T,
	rootPrivateKey ed25519.PrivateKey,
	extenderPublicKey ed25519.PublicKey,
	issueTime time.Time,
	expireTime time.Time,
	ip string,
) *protocol.ExtenderRecord {
	t.Helper()
	record, err := SignExtenderRecord(rootPrivateKey, &protocol.ExtenderRecordBody{
		PublicKey:     extenderPublicKey,
		Addresses:     []*protocol.ExtenderAddress{testExtenderAddress(ip)},
		TcpPort:       443,
		UdpPort:       443,
		DnsPort:       53,
		CountryCode:   "zz",
		ContinentCode: testVouchContinent,
		IssueTimeMs:   uint64(issueTime.UnixMilli()),
		ExpireTimeMs:  uint64(expireTime.UnixMilli()),
		NetworkHost:   testExtenderNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// The i-th address of a vouch test, in the v4 documentation range.
func testVouchIp(i int) string {
	return netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}).String()
}

// Applies one record, failing the test on an error.
func applyTestVouchRecord(t *testing.T, directory *ExtenderDirectory, record *protocol.ExtenderRecord) {
	t.Helper()
	if _, err := directory.ApplyRecord(record, ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
}

// Applies a peer's record, and then another record that makes the directory,
// at a cap of one, evict the peer's; fails the test unless it did.
func evictTestVouchPeer(
	t *testing.T,
	directory *ExtenderDirectory,
	rootPrivateKey ed25519.PrivateKey,
	clock *testClock,
	peerRecord *protocol.ExtenderRecord,
	peerPublicKey ed25519.PublicKey,
	i int,
) {
	t.Helper()
	applyTestVouchRecord(t, directory, peerRecord)
	if !directory.IsActiveKey(peerPublicKey) {
		t.Fatal("the directory did not take the peer's record")
	}
	applyTestVouchRecord(t, directory, signTestVouchRecord(
		t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(i),
	))
	if directory.IsActiveKey(peerPublicKey) {
		t.Fatal("the cap kept the peer's record")
	}
}

// A key the directory never held a verified record of is refused: one never
// seen, one whose record another root signed, and malformed keys.
func TestExtenderDirectoryVouchRefusesANeverSeenKey(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, nil)

	// a peer that was evicted, so the vouched keys are not empty
	peerPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(1),
	), peerPublicKey, 2)
	if !verify(peerPublicKey) {
		t.Fatal("the evicted peer is not vouched for")
	}

	if verify(newTestExtenderKey(t)) {
		t.Fatal("a key never seen is vouched for")
	}
	otherRootPrivateKey, _ := newTestRootKey(t)
	forgedPublicKey := newTestExtenderKey(t)
	if _, err := directory.ApplyRecord(signTestVouchRecord(
		t, otherRootPrivateKey, forgedPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(3),
	), ExtenderSourceGossip); err == nil {
		t.Fatal("a record of another root applied")
	}
	if verify(forgedPublicKey) {
		t.Fatal("a key of another root's record is vouched for")
	}
	if verify(nil) || verify(peerPublicKey[:31]) || verify(make([]byte, ed25519.PublicKeySize)) {
		t.Fatal("a malformed key is vouched for")
	}
	if count := directory.VouchedKeyCount(); count != 1 {
		t.Fatalf("vouched key count = %d, expected the evicted peer alone", count)
	}
}

// A revocation that reaches an evicted key's record -- issued at or after it
// (B5) -- revokes the key, and a replay of its record after that does not
// bring it back. A revocation older than the record leaves the key vouched,
// as it leaves a held record active.
func TestExtenderDirectoryVouchRefusesAKeyRevokedAfterEviction(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, nil)

	peerPublicKey := newTestExtenderKey(t)
	peerRecord := signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(1),
	)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, peerRecord, peerPublicKey, 2)
	if !verify(peerPublicKey) {
		t.Fatal("the evicted peer is not vouched for")
	}
	if _, err := directory.ApplyRevocation(signTestRevocation(t, rootPrivateKey, peerPublicKey, clock.Now().Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if verify(peerPublicKey) {
		t.Fatal("a revoked key is vouched for")
	}
	// the record again, from a relay that held it, and evicted again
	applyTestVouchRecord(t, directory, peerRecord)
	applyTestVouchRecord(t, directory, signTestVouchRecord(
		t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(3),
	))
	if verify(peerPublicKey) || directory.IsActiveKey(peerPublicKey) {
		t.Fatal("a replayed record brought a revoked key back")
	}

	// a revocation issued before the record does not reach it
	reactivatedPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, reactivatedPublicKey, clock.Now().Add(10*time.Second), clock.Now().Add(24*time.Hour), testVouchIp(4),
	), reactivatedPublicKey, 5)
	if _, err := directory.ApplyRevocation(signTestRevocation(t, rootPrivateKey, reactivatedPublicKey, clock.Now())); err != nil {
		t.Fatal(err)
	}
	if !verify(reactivatedPublicKey) {
		t.Fatal("a revocation older than the record revoked the key")
	}
}

// An evicted key is vouched for until its record would have expired, by the
// same skew a held record expires by, and the tick sweeps it after that.
func TestExtenderDirectoryVouchRefusesAnExpiredVouch(t *testing.T) {
	clock := newTestClock()
	var recordExpireSkew time.Duration
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		recordExpireSkew = settings.RecordExpireSkew
	})

	peerPublicKey := newTestExtenderKey(t)
	expireTime := clock.Now().Add(time.Hour)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), expireTime, testVouchIp(1),
	), peerPublicKey, 2)

	clock.advance(expireTime.Add(recordExpireSkew).Sub(clock.Now()))
	if !verify(peerPublicKey) {
		t.Fatal("the key was refused at its record's expiry and skew")
	}
	clock.advance(time.Millisecond)
	if verify(peerPublicKey) {
		t.Fatal("the key is vouched for past its record's expiry")
	}

	// a second one, swept by the tick rather than by an ask, beside the
	// record evicted for it, which expires a day after the start
	otherPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, otherPublicKey, clock.Now(), clock.Now().Add(time.Hour), testVouchIp(3),
	), otherPublicKey, 4)
	if count := directory.VouchedKeyCount(); count != 2 {
		t.Fatalf("vouched key count = %d, expected the two evicted keys", count)
	}
	clock.advance(time.Hour + recordExpireSkew + time.Millisecond)
	directory.Expire(clock.Now())
	if count := directory.VouchedKeyCount(); count != 1 {
		t.Fatalf("vouched key count = %d after the tick, expected the one not expired", count)
	}
}

// The vouched keys are bounded: past MaxVouchedKeyCount the key whose record
// expires soonest goes first, and a new key that would expire before every
// one held is not kept.
func TestExtenderDirectoryVouchedKeysAreBounded(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxVouchedKeyCount = 4
	})

	// ten records, each expiring an hour after the one before; each apply
	// evicts the one before it, so the first nine leave
	publicKeys := []ed25519.PublicKey{}
	for i := range 10 {
		publicKey := newTestExtenderKey(t)
		publicKeys = append(publicKeys, publicKey)
		applyTestVouchRecord(t, directory, signTestVouchRecord(
			t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(time.Duration(i+1)*time.Hour), testVouchIp(i+1),
		))
	}
	if count := directory.VouchedKeyCount(); count != 4 {
		t.Fatalf("vouched key count = %d, expected the bound of 4", count)
	}
	for i, publicKey := range publicKeys {
		// the four evicted ones that expire last, and the one still held
		expected := 5 <= i
		if verify(publicKey) != expected {
			t.Fatalf("peer %d: vouched for = %t, expected %t", i, !expected, expected)
		}
	}

	// a key that would expire before every one held is not kept
	soonPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, soonPublicKey, clock.Now(), clock.Now().Add(30*time.Minute), testVouchIp(20),
	), soonPublicKey, 21)
	if verify(soonPublicKey) {
		t.Fatal("a key expiring before every one held displaced one")
	}
	if count := directory.VouchedKeyCount(); count != 4 {
		t.Fatalf("vouched key count = %d, expected the bound of 4", count)
	}
}

// Only a directory that serves a probe gate keeps vouched keys: one that does
// not answers as IsActiveKey does, and the last release forgets them.
func TestExtenderDirectoryVouchesOnlyWhileAGateIsServed(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxActiveRecordCount = 1
		settings.Random = func() float64 {
			return 0
		}
	})

	unservedPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, unservedPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(1),
	), unservedPublicKey, 2)
	if directory.IsVouchedKey(unservedPublicKey) || directory.VouchedKeyCount() != 0 {
		t.Fatal("a directory that serves no gate vouched for a key")
	}

	verify, release := directory.ServeProbePeers()
	servedPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, servedPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(3),
	), servedPublicKey, 4)
	if !verify(servedPublicKey) {
		t.Fatal("the served gate does not vouch for the evicted peer")
	}
	release()
	release()
	if verify(servedPublicKey) || directory.VouchedKeyCount() != 0 {
		t.Fatal("the vouched keys outlived the gate")
	}
}

// A vouched key goes with the root key its record was verified under: root
// keys that still include it keep the key, and a set that retires it forgets
// every vouched key, since which root signed each is not kept.
func TestExtenderDirectoryVouchForgottenWhenItsRootKeyRetires(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, nil)
	rootPublicKey := rootPrivateKey.Public().(ed25519.PublicKey)

	peerPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(1),
	), peerPublicKey, 2)

	_, nextRootPublicKey := newTestRootKey(t)
	directory.SetRootKeys(NewExtenderRootKeySet(rootPublicKey, nextRootPublicKey))
	if !verify(peerPublicKey) {
		t.Fatal("a rotation that keeps the root key forgot the key it vouched for")
	}
	// an empty set judges nothing, as it judges no held record
	directory.SetRootKeys(NewExtenderRootKeySet())
	if !verify(peerPublicKey) {
		t.Fatal("an empty root key set forgot a vouched key")
	}
	directory.SetRootKeys(NewExtenderRootKeySet(nextRootPublicKey))
	if verify(peerPublicKey) {
		t.Fatal("a key outlived the root key that vouched for it")
	}
}

// A reset relearns from scratch, and forgets the vouched keys too.
func TestExtenderDirectoryVouchForgottenByReset(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, nil)

	peerPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(1),
	), peerPublicKey, 2)
	directory.Reset(directory.RootKeys())
	if verify(peerPublicKey) {
		t.Fatal("a key outlived the reset")
	}
}

// The key of a gated record goes with the release when an account change
// forgets the gated records (ForgetGatedRecords), while an open one stays.
func TestExtenderDirectoryVouchForgetsGatedKeysWithTheRelease(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, nil)

	gatedPublicKey := newTestExtenderKey(t)
	gatedRecord, err := SignExtenderRecord(rootPrivateKey, &protocol.ExtenderRecordBody{
		PublicKey:     gatedPublicKey,
		Addresses:     []*protocol.ExtenderAddress{testExtenderAddress(testVouchIp(1))},
		TcpPort:       443,
		CountryCode:   "zz",
		IssueTimeMs:   uint64(clock.Now().UnixMilli()),
		ExpireTimeMs:  uint64(clock.Now().Add(24 * time.Hour).UnixMilli()),
		NetworkHost:   testExtenderNetworkHost,
		DirectoryTier: ExtenderDirectoryTierGated,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := directory.ApplyReleaseRecord(gatedRecord, directory.ResetGeneration()); err != nil {
		t.Fatal(err)
	}
	openPublicKey := newTestExtenderKey(t)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, signTestVouchRecord(
		t, rootPrivateKey, openPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(2),
	), openPublicKey, 3)
	if directory.IsActiveKey(gatedPublicKey) || !verify(gatedPublicKey) || !verify(openPublicKey) {
		t.Fatal("the evicted gated and open keys are not vouched for")
	}

	directory.ForgetGatedRecords()
	if verify(gatedPublicKey) {
		t.Fatal("a gated key outlived its release")
	}
	if !verify(openPublicKey) {
		t.Fatal("forgetting the release forgot an open key")
	}
}

// A record a newer one of its key replaced vouches no further than the newer
// one: the newest wins, as in B5, whichever left last.
func TestExtenderDirectoryVouchKeepsTheNewestRecord(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, nil)

	peerPublicKey := newTestExtenderKey(t)
	olderRecord := signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(time.Hour), testVouchIp(1),
	)
	newerRecord := signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now().Add(time.Second), clock.Now().Add(3*time.Hour), testVouchIp(1),
	)
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, newerRecord, peerPublicKey, 2)
	// the older record again, from a relay, and evicted again
	evictTestVouchPeer(t, directory, rootPrivateKey, clock, olderRecord, peerPublicKey, 3)
	clock.advance(2 * time.Hour)
	if !verify(peerPublicKey) {
		t.Fatal("an older record cut the newer one's vouch short")
	}
}

// An active record the address cap leaves without an address is pruned for
// room alone, and its key stays vouched.
func TestExtenderDirectoryVouchesARecordTheAddressCapPruned(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		// no active cap, so only the address cap lets a record go
		settings.MaxActiveRecordCount = 0
		settings.MaxAddressCount = 1
	})

	peerPublicKey := newTestExtenderKey(t)
	applyTestVouchRecord(t, directory, signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(1),
	))
	clock.advance(time.Second)
	// the oldest address that never succeeded is the first the cap evicts
	applyTestVouchRecord(t, directory, signTestVouchRecord(
		t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour), testVouchIp(2),
	))
	if directory.IsActiveKey(peerPublicKey) {
		t.Fatal("the address cap kept the peer's record")
	}
	if !verify(peerPublicKey) {
		t.Fatal("the key of a record the address cap pruned is not vouched for")
	}
}

// An active record whose address the removal policy removed -- this host's
// own failures to dial it -- is pruned for room alone, and its key stays
// vouched: local dial evidence plays no part in whom the operator vouched for.
func TestExtenderDirectoryVouchesARecordTheRemovalPolicyPruned(t *testing.T) {
	clock := newTestClock()
	var neverSucceededRemoveTimeout time.Duration
	directory, rootPrivateKey, verify := newTestVouchDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxActiveRecordCount = 0
		neverSucceededRemoveTimeout = settings.NeverSucceededRemoveTimeout
	})

	peerPublicKey := newTestExtenderKey(t)
	peerIp := netip.AddrFrom4([4]byte{198, 51, 100, 1})
	applyTestVouchRecord(t, directory, signTestVouchRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(2*neverSucceededRemoveTimeout), peerIp.String(),
	))
	directory.RecordFailure(peerIp, ExtenderConnectModeTcpTls)
	clock.advance(neverSucceededRemoveTimeout)
	directory.RecordFailure(peerIp, ExtenderConnectModeTcpTls)
	if directory.IsActiveKey(peerPublicKey) {
		t.Fatal("the removal policy kept the peer's record")
	}
	if !verify(peerPublicKey) {
		t.Fatal("the key of a record the removal policy pruned is not vouched for")
	}
}

// The directory's count of what it holds covers its vouched keys, within a
// quarter over: 2048 keys of records the active cap evicted, in a directory
// that holds one record.
func TestExtenderDirectoryHeldByteCountCoversItsVouchedKeys(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const count = 2048
	var heldByteCount ByteCount
	keptByteCount, mostKeptByteCount := testSettledByteCounts(func() ByteCount {
		clock := newTestClock()
		directory, rootPrivateKey, _ := newTestVouchDirectory(t, clock, nil)
		records := make([]*protocol.ExtenderRecord, 0, count+1)
		for i := range count + 1 {
			records = append(records, signTestRecord(
				t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress(testCapIp(i).String()),
			))
		}
		// the one record the directory holds is measured with the keys, as the
		// count takes it
		emptyByteCount := directory.HeldByteCount()

		before := scratchDeviceSettledHeap()
		for _, record := range records {
			// not a network event, so the event ring keeps nothing (K4)
			if _, err := directory.ApplyRecord(record, ExtenderSourceDns); err != nil {
				t.Fatal(err)
			}
		}
		after := scratchDeviceSettledHeap()
		// the wire records are live on both sides of the measure
		runtime.KeepAlive(records)

		if vouchedKeyCount := directory.VouchedKeyCount(); vouchedKeyCount != count {
			t.Fatalf("vouched key count = %d, expected %d", vouchedKeyCount, count)
		}
		heldByteCount = directory.HeldByteCount() - emptyByteCount
		return ByteCount(after.liveByteCount) - ByteCount(before.liveByteCount)
	})
	t.Logf("%d vouched keys and a record: kept %d bytes, counted %d", count, keptByteCount, heldByteCount)
	if heldByteCount < keptByteCount {
		t.Errorf("the count %d is under the %d bytes the directory keeps", heldByteCount, keptByteCount)
	}
	if 5*mostKeptByteCount < 4*heldByteCount {
		t.Errorf("the count %d is more than a quarter over the %d bytes the directory keeps", heldByteCount, mostKeptByteCount)
	}
}

package connect

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// The revoked identities are bounded (MaxRevokedRecordCount). Nothing else
// bounded them: a revoked address is never dialed, so the removal policy never
// removed it, and an identity with a revocation outlived its addresses, so a
// store kept every revocation it was ever sent, each with its record.

// The newest MaxRevokedRecordCount revocations stay, each with its record and
// addresses; an older one goes with its record and its addresses but a manual
// one, which stays unverified. This extender's own identity and an active key
// whose record is newer than its revocation are neither counted nor evicted.
func TestExtenderDirectoryRevokedIdentitiesAreBounded(t *testing.T) {
	const maxRevokedRecordCount = 4
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
		settings.MaxRevokedRecordCount = maxRevokedRecordCount
	})
	known := func(publicKey ed25519.PublicKey) bool {
		directory.stateLock.Lock()
		defer directory.stateLock.Unlock()
		return directory.keyHexRecords[hex.EncodeToString(publicKey)] != nil
	}
	revoke := func(publicKey ed25519.PublicKey) {
		if _, err := directory.ApplyRevocation(signTestRevocation(t, rootPrivateKey, publicKey, clock.Now())); err != nil {
			t.Fatal(err)
		}
	}

	// this extender's own identity, revoked before any other
	ownKey := newTestExtenderKey(t)
	directory.KeepPublicKey(ownKey)
	revoke(ownKey)
	// an active key: its record is newer than its revocation
	activeKey := newTestExtenderKey(t)
	revoke(activeKey)
	clock.advance(time.Second)
	activeIp := netip.MustParseAddr("192.0.2.2")
	if _, err := directory.ApplyRecord(signTestRecord(
		t,
		rootPrivateKey,
		activeKey,
		clock.Now(),
		clock.Now().Add(24*time.Hour),
		testExtenderAddress(activeIp.String()),
	), ExtenderSourceFeed); err != nil {
		t.Fatal(err)
	}

	// six revoked identities, a second apart: the first with a manual address,
	// the second with a feed address, the rest with no record
	revokedKeys := []ed25519.PublicKey{}
	manualIp := netip.MustParseAddr("192.0.2.10")
	feedIp := netip.MustParseAddr("192.0.2.11")
	for i := range 6 {
		clock.advance(time.Second)
		publicKey := newTestExtenderKey(t)
		switch i {
		case 0:
			directory.AddManual(manualIp)
			if _, err := directory.ApplyRecord(signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress(manualIp.String())), ExtenderSourceFeed); err != nil {
				t.Fatal(err)
			}
		case 1:
			if _, err := directory.ApplyRecord(signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress(feedIp.String())), ExtenderSourceFeed); err != nil {
				t.Fatal(err)
			}
		}
		revoke(publicKey)
		revokedKeys = append(revokedKeys, publicKey)
	}

	for i, publicKey := range revokedKeys {
		if expectKnown := 2 <= i; known(publicKey) != expectKnown {
			t.Errorf("revoked identity %d: known = %t, expected %t", i+1, known(publicKey), expectKnown)
		}
	}
	if !known(ownKey) || !known(activeKey) {
		t.Fatal("the own identity or the active key was evicted")
	}
	if !directory.IsActiveKey(activeKey) || !directory.AddressUsable(activeIp) {
		t.Fatal("the active key is no longer active")
	}
	if entry := testDirectoryEntry(t, directory, manualIp); entry.Source != ExtenderSourceManual || entry.State != ExtenderStateUnverified {
		t.Fatalf("the manual address is %s %s, expected manual and unverified", entry.Source, entry.State)
	}
	if testDirectoryKnown(directory, feedIp) {
		t.Fatal("the evicted identity's address is still known")
	}

	directory.Close()
	_, stateBytes := store.counts()
	state := &extenderDirectoryStoreState{}
	if err := json.Unmarshal(stateBytes, state); err != nil {
		t.Fatal(err)
	}
	storedKeyHexes := map[string]bool{}
	for _, storeRecord := range state.Records {
		storedKeyHexes[storeRecord.PublicKey] = true
	}
	for i, publicKey := range revokedKeys {
		if expectStored := 2 <= i; storedKeyHexes[hex.EncodeToString(publicKey)] != expectStored {
			t.Errorf("revoked identity %d: stored = %t, expected %t", i+1, !expectStored, expectStored)
		}
	}
}

// A store written with more revoked identities than the cap -- by a build that
// kept every one -- loads within it, the newest kept, and the eviction is
// saved.
func TestExtenderDirectoryLoadBringsTheRevokedIdentitiesWithinTheCap(t *testing.T) {
	const revokedCount = 10
	const maxRevokedRecordCount = 3
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
		settings.MaxRevokedRecordCount = 0
	})
	// each with a record it revokes, at an address of its own
	revokedKeys := []ed25519.PublicKey{}
	for i := range revokedCount {
		clock.advance(time.Second)
		publicKey := newTestExtenderKey(t)
		record := signTestRecord(
			t,
			rootPrivateKey,
			publicKey,
			clock.Now(),
			clock.Now().Add(24*time.Hour),
			testExtenderAddress(fmt.Sprintf("192.0.2.%d", 10+i)),
		)
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		if _, err := directory.ApplyRevocation(signTestRevocation(t, rootPrivateKey, publicKey, clock.Now())); err != nil {
			t.Fatal(err)
		}
		revokedKeys = append(revokedKeys, publicKey)
	}
	directory.Close()

	settings := DefaultExtenderDirectorySettings()
	settings.Now = clock.Now
	settings.NetworkHosts = []string{testExtenderNetworkHost}
	settings.Store = store
	settings.MaxRevokedRecordCount = maxRevokedRecordCount
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restored := NewExtenderDirectory(ctx, settings)
	func() {
		restored.stateLock.Lock()
		defer restored.stateLock.Unlock()
		for i, publicKey := range revokedKeys {
			expectKnown := revokedCount-maxRevokedRecordCount <= i
			if known := restored.keyHexRecords[hex.EncodeToString(publicKey)] != nil; known != expectKnown {
				t.Errorf("revoked identity %d: known = %t, expected %t", i+1, known, expectKnown)
			}
		}
	}()
	// the eviction is a change, which the close writes
	saveCount, _ := store.counts()
	restored.Close()
	restoredSaveCount, stateBytes := store.counts()
	if restoredSaveCount != saveCount+1 {
		t.Fatalf("saves = %d, expected the eviction saved", restoredSaveCount-saveCount)
	}
	state := &extenderDirectoryStoreState{}
	if err := json.Unmarshal(stateBytes, state); err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != maxRevokedRecordCount || len(state.Addresses) != maxRevokedRecordCount {
		t.Fatalf(
			"stored identities = %d and addresses = %d, expected %d of each",
			len(state.Records),
			len(state.Addresses),
			maxRevokedRecordCount,
		)
	}
}

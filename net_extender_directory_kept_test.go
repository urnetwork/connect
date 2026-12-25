//go:build !js

package connect

import (
	"net/netip"
	"testing"
	"time"
)

// This extender's own record (KeepPublicKey) leaves the directory only when it
// is revoked or expires, never for room: its peers judge its pings by it, its
// pinger waits for it to be active and its activation reads which families it
// names (GEOMAP §2.1, G3).

// The address cap evicts other addresses, never the own record's: the own
// address, added first and never dialed, was the first the cap evicted (never
// succeeded, oldest first), which pruned the own record, so the pinger stopped
// and the activation read no family as published.
func TestExtenderDirectoryAddressCapKeepsTheOwnRecord(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxActiveRecordCount = 0
		settings.MaxAddressCount = 2
	})
	ownPublicKey := newTestExtenderKey(t)
	directory.KeepPublicKey(ownPublicKey)
	if _, err := directory.ApplyRecord(signTestRecord(
		t, rootPrivateKey, ownPublicKey, clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress("192.0.2.1"),
	), ExtenderSourceBootstrap); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		clock.advance(time.Second)
		if _, err := directory.ApplyRecord(signTestRecord(
			t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour), testExtenderAddress(netip.AddrFrom4([4]byte{198, 51, 100, byte(10 + i)}).String()),
		), ExtenderSourceGossip); err != nil {
			t.Fatal(err)
		}
	}
	if knownCount := directory.Snapshot().KnownCount; knownCount != 2 {
		t.Fatalf("known count = %d, expected the cap of 2", knownCount)
	}
	if !directory.IsActiveKey(ownPublicKey) {
		t.Fatal("the address cap let the own record go")
	}
	if !directory.CurrentRecordNamesFamily(ownPublicKey, 4) {
		t.Fatal("the own record no longer names its family")
	}
}

// The removal policy removes a peer's address this host never reached, never
// the own record's: a host that cannot dial its own address says nothing of
// whether it serves.
func TestExtenderDirectoryRemovalPolicyKeepsTheOwnRecord(t *testing.T) {
	clock := newTestClock()
	var neverSucceededRemoveTimeout time.Duration
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		neverSucceededRemoveTimeout = settings.NeverSucceededRemoveTimeout
	})
	ownPublicKey := newTestExtenderKey(t)
	ownIp := netip.MustParseAddr("192.0.2.1")
	directory.KeepPublicKey(ownPublicKey)
	if _, err := directory.ApplyRecord(signTestRecord(
		t, rootPrivateKey, ownPublicKey, clock.Now(), clock.Now().Add(2*neverSucceededRemoveTimeout), testExtenderAddress(ownIp.String()),
	), ExtenderSourceBootstrap); err != nil {
		t.Fatal(err)
	}
	peerPublicKey := newTestExtenderKey(t)
	peerIp := netip.MustParseAddr("192.0.2.2")
	if _, err := directory.ApplyRecord(signTestRecord(
		t, rootPrivateKey, peerPublicKey, clock.Now(), clock.Now().Add(2*neverSucceededRemoveTimeout), testExtenderAddress(peerIp.String()),
	), ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	for _, ip := range []netip.Addr{ownIp, peerIp} {
		directory.RecordFailure(ip, ExtenderConnectModeTcpTls)
	}
	clock.advance(neverSucceededRemoveTimeout)
	for _, ip := range []netip.Addr{ownIp, peerIp} {
		directory.RecordFailure(ip, ExtenderConnectModeTcpTls)
	}
	directory.Expire(clock.Now())
	if directory.IsActiveKey(peerPublicKey) {
		t.Fatal("the removal policy kept the peer's address")
	}
	if !directory.IsActiveKey(ownPublicKey) {
		t.Fatal("the removal policy let the own record go")
	}
	if !directory.CurrentRecordNamesFamily(ownPublicKey, 4) {
		t.Fatal("the own record no longer names its family")
	}
}

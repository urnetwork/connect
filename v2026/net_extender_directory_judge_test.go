package connect

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Stores one record per key, signed by the root key the index picks.
func testApplyJudgeRecords(
	t testing.TB,
	directory *ExtenderDirectory,
	clock *testClock,
	count int,
	rootPrivateKey func(index int) ed25519.PrivateKey,
) []netip.Addr {
	t.Helper()
	ips := []netip.Addr{}
	for index := range count {
		seed, err := NewExtenderKeySeed()
		if err != nil {
			t.Fatal(err)
		}
		publicKey, err := ExtenderPublicKeyFromSeed(seed)
		if err != nil {
			t.Fatal(err)
		}
		ip := netip.AddrFrom4([4]byte{198, 18, byte(index >> 8), byte(index)})
		record, err := SignExtenderRecord(rootPrivateKey(index), &protocol.ExtenderRecordBody{
			PublicKey:    publicKey,
			Addresses:    []*protocol.ExtenderAddress{testExtenderAddress(ip.String())},
			TcpPort:      443,
			UdpPort:      443,
			DnsPort:      53,
			DnsTld:       "x.example.",
			CountryCode:  "us",
			IssueTimeMs:  uint64(clock.Now().UnixMilli()),
			ExpireTimeMs: uint64(clock.Now().Add(time.Hour).UnixMilli()),
			NetworkHost:  testExtenderNetworkHost,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		ips = append(ips, ip)
	}
	return ips
}

// The space an app builds at its start judges the stored records while the
// caller waits (Play Android vitals, 60 days to 12-02: the main thread in
// ed25519 under newNetworkSpaceManager and updateNetworkSpace), so they are
// judged side by side: here every judgement waits until a second one has
// started.
func TestExtenderDirectorySetRootKeysJudgesSideBySide(t *testing.T) {
	procs := runtime.GOMAXPROCS(0)
	if procs < 2 {
		runtime.GOMAXPROCS(2)
		t.Cleanup(func() { runtime.GOMAXPROCS(procs) })
	}
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	ips := testApplyJudgeRecords(t, directory, clock, 16, func(int) ed25519.PrivateKey { return rootPrivateKey })

	_, otherRootPublicKey := newTestRootKey(t)
	var startCount atomic.Int64
	secondStarted := make(chan struct{})
	var waitedAlone atomic.Bool
	directory.judgeHook = func() {
		if startCount.Add(1) == 2 {
			close(secondStarted)
		}
		select {
		case <-secondStarted:
		case <-time.After(10 * time.Second):
			waitedAlone.Store(true)
		}
	}
	directory.SetRootKeys(NewExtenderRootKeySet(rootPrivateKey.Public().(ed25519.PublicKey), otherRootPublicKey))
	if waitedAlone.Load() {
		t.Fatal("the stored records were judged one at a time")
	}
	if count := startCount.Load(); count != int64(len(ips)) {
		t.Fatalf("%d records were judged, expected %d", count, len(ips))
	}
	for _, ip := range ips {
		if state := testDirectoryState(t, directory, ip); state == ExtenderStateUnverified {
			t.Fatalf("%s lost the record its root key still accepts", ip)
		}
	}
}

// Every stored record and revocation is judged: a rotation keeps exactly what
// the new keys signed.
func TestExtenderDirectorySetRootKeysKeepsExactlyWhatTheNewKeysSigned(t *testing.T) {
	clock := newTestClock()
	directory, keptRootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	keptRootPublicKey := keptRootPrivateKey.Public().(ed25519.PublicKey)
	retiredRootPrivateKey, retiredRootPublicKey := newTestRootKey(t)
	directory.SetRootKeys(NewExtenderRootKeySet(keptRootPublicKey, retiredRootPublicKey))

	// more than any machine judges at once
	ips := testApplyJudgeRecords(t, directory, clock, 200, func(index int) ed25519.PrivateKey {
		if index%3 == 0 {
			return retiredRootPrivateKey
		}
		return keptRootPrivateKey
	})
	directory.SetRootKeys(NewExtenderRootKeySet(keptRootPublicKey))
	for index, ip := range ips {
		unverified := testDirectoryState(t, directory, ip) == ExtenderStateUnverified
		if retired := index%3 == 0; unverified != retired {
			t.Errorf("record %d: unverified = %v, expected %v", index, unverified, retired)
		}
	}
}

// What an app's start waits for: the records of a full directory.
func BenchmarkExtenderDirectorySetRootKeys(b *testing.B) {
	rootSeed, err := NewExtenderKeySeed()
	if err != nil {
		b.Fatal(err)
	}
	rootPrivateKey, err := ExtenderPrivateKeyFromSeed(rootSeed)
	if err != nil {
		b.Fatal(err)
	}
	clock := newTestClock()
	settings := DefaultExtenderDirectorySettings()
	settings.Now = clock.Now
	settings.NetworkHosts = []string{testExtenderNetworkHost}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	directory := NewExtenderDirectory(ctx, settings)
	defer directory.Close()
	rootPublicKey := rootPrivateKey.Public().(ed25519.PublicKey)
	directory.SetRootKeys(NewExtenderRootKeySet(rootPublicKey))
	testApplyJudgeRecords(b, directory, clock, settings.MaxActiveRecordCount, func(int) ed25519.PrivateKey { return rootPrivateKey })

	for _, procs := range []int{1, 4} {
		b.Run(fmt.Sprintf("procs=%d", procs), func(b *testing.B) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
			for b.Loop() {
				directory.SetRootKeys(NewExtenderRootKeySet(rootPublicKey))
			}
		})
	}
}

package connect

// The caps of the extender directory follow the process memory budget
// (DefaultExtenderDirectorySettings, MemoryLowTierCount): at the iOS packet
// tunnel's 32 MiB a directory keeps what a phone works from, and at or above
// the 64-MiB reference, or with no budget, it keeps the caps every platform
// had. What the directory keeps is counted and never refused, so the caps are
// its bound.

import (
	"fmt"
	"net/netip"
	"runtime"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The iOS packet tunnel's process memory budget, the low-memory tier.
const testExtenderDirectoryLowTierBudgetByteCount = 32 * 1024 * 1024

// The caps a directory built at each budget takes: the unscaled ones with no
// budget and at or above the reference, the low tier's at and below 32 MiB,
// and linear between. The revoked identities' cap is the same at every budget.
func TestExtenderDirectoryCapsFollowTheMemoryBudget(t *testing.T) {
	restore := MemoryBudget()
	t.Cleanup(func() { SetMemoryBudget(restore) })

	cases := []struct {
		budgetByteCount       ByteCount
		maxActiveRecordCount  int
		maxAddressCount       int
		maxRevokedRecordCount int
		maxExpiredRecordCount int
	}{
		{budgetByteCount: 0, maxActiveRecordCount: 512, maxAddressCount: 2048, maxRevokedRecordCount: 256, maxExpiredRecordCount: 64},
		{budgetByteCount: mib(128), maxActiveRecordCount: 512, maxAddressCount: 2048, maxRevokedRecordCount: 256, maxExpiredRecordCount: 64},
		{budgetByteCount: mib(64), maxActiveRecordCount: 512, maxAddressCount: 2048, maxRevokedRecordCount: 256, maxExpiredRecordCount: 64},
		{budgetByteCount: mib(48), maxActiveRecordCount: 288, maxAddressCount: 1152, maxRevokedRecordCount: 256, maxExpiredRecordCount: 64},
		{budgetByteCount: mib(32), maxActiveRecordCount: 64, maxAddressCount: 256, maxRevokedRecordCount: 256, maxExpiredRecordCount: 64},
		{budgetByteCount: mib(16), maxActiveRecordCount: 64, maxAddressCount: 256, maxRevokedRecordCount: 256, maxExpiredRecordCount: 64},
	}
	for _, c := range cases {
		SetMemoryBudget(c.budgetByteCount)
		settings := DefaultExtenderDirectorySettings()
		// a directory takes the budget it is built at
		directory, _ := newTestExtenderDirectory(t, newTestClock(), nil)
		for _, count := range []struct {
			name string
			got  int
			want int
		}{
			{name: "active records", got: settings.MaxActiveRecordCount, want: c.maxActiveRecordCount},
			{name: "addresses", got: settings.MaxAddressCount, want: c.maxAddressCount},
			{name: "revoked identities", got: settings.MaxRevokedRecordCount, want: c.maxRevokedRecordCount},
			{name: "expired identities", got: settings.MaxExpiredRecordCount, want: c.maxExpiredRecordCount},
			{name: "the directory's active records", got: directory.MaxActiveRecordCount(), want: c.maxActiveRecordCount},
		} {
			if count.got != count.want {
				t.Errorf("at a %d-MiB budget the cap on %s is %d, want %d",
					c.budgetByteCount/mib(1), count.name, count.got, count.want)
			}
		}
	}
}

// At the iOS packet tunnel's 32-MiB budget, 512 distinct signed TXT records --
// the cap every platform had -- decoded and applied as the dns bootstrap
// applies them leave at most 64 active, and what the directory keeps of them
// is at most a 128th of the budget (256 KiB): 0.12 MiB, where the 512 a fixed
// cap kept were 0.86 MiB.
func TestExtenderDirectoryLowTierKeepsItsShareOfTxtRecords(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	restore := MemoryBudget()
	t.Cleanup(func() { SetMemoryBudget(restore) })
	SetMemoryBudget(testExtenderDirectoryLowTierBudgetByteCount)

	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	const recordCount = 512
	txts := make([]string, 0, recordCount)
	for i := range recordCount {
		txts = append(txts, testExtenderDnsRecordTxt(t, rootPrivateKey, clock, fmt.Sprintf("2001:db8::%x", i+1)))
	}

	before := scratchDeviceSettledHeap()
	for _, txt := range txts {
		message, err := DecodeExtenderDnsRecord(txt)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := directory.ApplySource(message, ExtenderSourceDns); err != nil {
			t.Fatal(err)
		}
	}
	after := scratchDeviceSettledHeap()
	runtime.KeepAlive(txts)

	activeCount := directory.ActiveRecordCount()
	keptByteCount := int64(after.liveByteCount) - int64(before.liveByteCount)
	keptBoundByteCount := int64(MemoryBudget() / 128)
	t.Logf("%d TXT records at a %d-MiB budget: %d active, %d bytes kept, bound %d",
		recordCount, MemoryBudget()/mib(1), activeCount, keptByteCount, keptBoundByteCount)
	if 64 < activeCount {
		t.Errorf("%d records active, want at most 64", activeCount)
	}
	if keptBoundByteCount < keptByteCount {
		t.Errorf("the directory keeps %d bytes of the records, want at most %d", keptByteCount, keptBoundByteCount)
	}
}

// At the 32-MiB budget, a record whose every address failed is held, which
// takes it out of the active cap's count, so only the address cap bounds the
// held records: 512 of them leave at most 256 addresses known.
func TestExtenderDirectoryLowTierBoundsTheHeldRecords(t *testing.T) {
	restore := MemoryBudget()
	t.Cleanup(func() { SetMemoryBudget(restore) })
	SetMemoryBudget(testExtenderDirectoryLowTierBudgetByteCount)

	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	for i := range 512 {
		ip := netip.MustParseAddr(fmt.Sprintf("2001:db8::%x", i+1))
		record := signTestRecord(t, rootPrivateKey, newTestExtenderKey(t), clock.Now(), clock.Now().Add(24*time.Hour),
			testExtenderAddress(ip.String()))
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		directory.RecordFailure(ip, ExtenderConnectModeTcpTls)
		// within the first hold (HoldTimeout), so every record stays held
		clock.advance(time.Second)
	}
	snapshot := directory.Snapshot()
	t.Logf("512 held records at a 32-MiB budget: %d addresses known, %d held", snapshot.KnownCount, snapshot.HoldCount)
	if 256 < snapshot.KnownCount {
		t.Errorf("%d addresses known, want at most 256", snapshot.KnownCount)
	}
	if snapshot.HoldCount != snapshot.KnownCount {
		t.Errorf("%d of %d addresses held, want every one", snapshot.HoldCount, snapshot.KnownCount)
	}
}

// At the 32-MiB budget, 288 revoked identities leave the newest 256
// revocations, as at every budget, and each of those still keeps a replayed
// copy of the record it revoked from bringing its key back (B5). They take no
// room from the records the directory dials: with the address cap (256) full
// of revoked addresses, a whole active tier (64) applied after them is known
// and active.
func TestExtenderDirectoryLowTierKeepsTheNewestRevocations(t *testing.T) {
	restore := MemoryBudget()
	t.Cleanup(func() { SetMemoryBudget(restore) })
	SetMemoryBudget(testExtenderDirectoryLowTierBudgetByteCount)

	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	type testIdentity struct {
		publicKey []byte
		record    *protocol.ExtenderRecord
	}
	addressIndex := 0
	applyRecord := func() testIdentity {
		addressIndex += 1
		publicKey := newTestExtenderKey(t)
		record := signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour),
			testExtenderAddress(fmt.Sprintf("2001:db8::%x", addressIndex)))
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		return testIdentity{publicKey: publicKey, record: record}
	}
	revokedIdentities := []testIdentity{}
	for i := range 288 {
		identity := applyRecord()
		// each revocation newer than the one before
		revocation := signTestRevocation(t, rootPrivateKey, identity.publicKey, clock.Now().Add(time.Duration(i+1)*time.Second))
		if _, err := directory.ApplyRevocation(revocation); err != nil {
			t.Fatal(err)
		}
		revokedIdentities = append(revokedIdentities, identity)
	}
	activeIdentities := []testIdentity{}
	for range 64 {
		activeIdentities = append(activeIdentities, applyRecord())
	}
	for i, identity := range activeIdentities {
		if !directory.IsActiveKey(identity.publicKey) {
			t.Errorf("active record %d of 64 is not active beside 256 revocations", i+1)
		}
	}
	knownActiveCount := 0
	for _, entry := range directory.Snapshot().Entries {
		if entry.State != ExtenderStateRevoked {
			knownActiveCount += 1
		}
	}
	if knownActiveCount != len(activeIdentities) {
		t.Errorf("%d active addresses known beside 256 revocations, want %d", knownActiveCount, len(activeIdentities))
	}
	for i, identity := range revokedIdentities[len(revokedIdentities)-256:] {
		if _, err := directory.ApplyRecord(identity.record, ExtenderSourceGossip); err != nil {
			t.Fatal(err)
		}
		if directory.IsActiveKey(identity.publicKey) {
			t.Fatalf("a replayed record brought back a key whose revocation the cap kept (%d of the newest 256)", i+1)
		}
	}
}

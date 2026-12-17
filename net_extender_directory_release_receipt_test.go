package connect

// The release with receipts (owner, 2026-12-12): the policy's partition, count,
// probation, cap and outcomes over a ledger that keeps no link from a device to
// its records. Every clock is the fake one and every secret is pinned.

import (
	"slices"
	"testing"
	"time"
)

// A policy with receipts over a fresh memory ledger. Its draw always takes the
// first index, so its order is fixed.
func newTestReceiptReleasePolicy(
	t *testing.T,
	clock *testClock,
	blocked ExtenderReleaseBlockedSource,
	configure func(settings *ExtenderReleaseSettings),
) (*ExtenderReleasePolicy, *ExtenderReleaseMemoryLedger) {
	t.Helper()
	settings := DefaultExtenderReleaseSettings()
	settings.Now = clock.Now
	settings.RandomIndex = func(n int) int { return 0 }
	if configure != nil {
		configure(settings)
	}
	ledger := NewExtenderReleaseMemoryLedger(settings.RequestWindow, settings.ClientWindow)
	return NewExtenderReleaseReceiptPolicy(testPartitionSecret, testReceiptSealer(t), ledger, blocked, settings), ledger
}

func testReleaseWithReceipts(t *testing.T, policy *ExtenderReleasePolicy, request *ExtenderReleaseRequest, keyHexes []string) *ExtenderReleaseResult {
	t.Helper()
	result, err := policy.ReleaseWithReceipts(request, keyHexes)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func testSortedKeyHexes(keyHexes []string) []string {
	sorted := slices.Clone(keyHexes)
	slices.Sort(sorted)
	return sorted
}

// The epoch's records are dealt again for the receipts of them and spend
// nothing; without them a spent epoch is spent; the next epoch deals anew.
func TestExtenderReleaseWithReceiptsDealsTheEpochsRecordsAgain(t *testing.T) {
	clock := newTestClock()
	keyHexes := testGatedKeyHexes(t, 64)
	policy, _ := newTestReceiptReleasePolicy(t, clock, nil, nil)
	request := testTrustedReleaseRequest(clock, "identity-receipts", "aa")

	first := testReleaseWithReceipts(t, policy, request, keyHexes)
	if first.Outcome != ExtenderReleaseOutcomeOk || len(first.KeyHexes) != 3 || len(first.Receipts) != 3 {
		t.Fatalf("first release = %+v, want three records and their receipts", first)
	}
	request.Receipts = first.Receipts
	again := testReleaseWithReceipts(t, policy, request, keyHexes)
	if !slices.Equal(testSortedKeyHexes(again.KeyHexes), testSortedKeyHexes(first.KeyHexes)) || len(again.Receipts) != 3 {
		t.Fatalf("with its receipts = %+v, want the same three records", again)
	}
	request.Receipts = nil
	spent := testReleaseWithReceipts(t, policy, request, keyHexes)
	if spent.Outcome != ExtenderReleaseOutcomeEpochSpent || len(spent.KeyHexes) != 0 ||
		spent.RetryAfter != testReleaseEpochEnd(clock.Now()).Sub(clock.Now()) || len(spent.Receipts) != 0 {
		t.Fatalf("without its receipts = %+v, want the spent epoch's end", spent)
	}

	clock.advance(ExtenderReleaseEpochTimeout)
	request.Receipts = again.Receipts
	next := testReleaseWithReceipts(t, policy, request, keyHexes)
	if next.Outcome != ExtenderReleaseOutcomeOk || len(next.KeyHexes) != 3 {
		t.Fatalf("the next epoch = %+v, want three records", next)
	}
}

// Root cause guarded (EXTENDER-UPDATE2 §1.2): with no link to the device, the
// ledger must still never deal it past its count in an epoch. Whatever the
// device keeps back or sends, and from wherever it asks, the records it learns
// in the epoch are at most its count.
func TestExtenderReleaseWithReceiptsNeverDealsPastTheCount(t *testing.T) {
	clock := newTestClock()
	keyHexes := testGatedKeyHexes(t, 64)
	blocked := testBlockedSource{"aa": {}, "bb": {}, "cc": {}}
	draw := 0
	policy, _ := newTestReceiptReleasePolicy(t, clock, blocked, func(settings *ExtenderReleaseSettings) {
		settings.IdentityRequestLimit = 0
		settings.RandomIndex = func(n int) int {
			draw += 1
			return draw % n
		}
	})
	countries := []string{"aa", "bb", "cc"}
	disclosed := map[string]bool{}
	receipts := []string{}
	for i := range 48 {
		request := testTrustedReleaseRequest(clock, "identity-sybil", countries[i%len(countries)])
		switch i % 4 {
		case 0:
			request.Receipts = receipts
		case 1:
		case 2:
			request.Receipts = receipts[:len(receipts)/2]
		case 3:
			// only the records it was not dealt yet are eligible to it
			request.Eligible = func(keyHex string) bool { return !disclosed[keyHex] }
		}
		result := testReleaseWithReceipts(t, policy, request, keyHexes)
		for _, keyHex := range result.KeyHexes {
			disclosed[keyHex] = true
			// and the record is blocked where it asked, so another is wanted
			blocked[request.CountryCode][keyHex] = true
		}
		if 0 < len(result.Receipts) {
			receipts = result.Receipts
		}
		clock.advance(time.Minute)
	}
	if 3 < len(disclosed) {
		t.Fatalf("the device learned %d records in an epoch, past its count of 3", len(disclosed))
	}
}

// The cap counts a device once for a record in the country it was first
// counted in, holds the record for it from anywhere while its receipt holds,
// and counts it again after.
func TestExtenderReleaseWithReceiptsHoldsTheCountryCap(t *testing.T) {
	clock := newTestClock()
	keyHexes := testGatedKeyHexes(t, 1)
	policy, _ := newTestReceiptReleasePolicy(t, clock, nil, func(settings *ExtenderReleaseSettings) {
		settings.MaxClientsPerExtenderPerCountry = 1
	})
	a := testTrustedReleaseRequest(clock, "identity-a", "aa")
	first := testReleaseWithReceipts(t, policy, a, keyHexes)
	if !slices.Equal(first.KeyHexes, keyHexes) {
		t.Fatalf("a = %+v, want the record", first)
	}
	b := testTrustedReleaseRequest(clock, "identity-b", "aa")
	if refused := testReleaseWithReceipts(t, policy, b, keyHexes); refused.Outcome != ExtenderReleaseOutcomeCountryCapacity {
		t.Fatalf("b in a full country = %+v, want country_capacity", refused)
	}
	// a holds it from another country, and is not counted there
	a.CountryCode = "bb"
	a.Receipts = first.Receipts
	if held := testReleaseWithReceipts(t, policy, a, keyHexes); !slices.Equal(held.KeyHexes, keyHexes) {
		t.Fatalf("a from bb with its receipt = %+v, want the record", held)
	}
	c := testTrustedReleaseRequest(clock, "identity-c", "bb")
	if given := testReleaseWithReceipts(t, policy, c, keyHexes); !slices.Equal(given.KeyHexes, keyHexes) {
		t.Fatalf("c in bb = %+v, want the record a was not counted for there", given)
	}
	// another device's receipts open for no one else
	b.Receipts = first.Receipts
	stolen := testReleaseWithReceipts(t, policy, b, keyHexes)
	if stolen.Outcome != ExtenderReleaseOutcomeCountryCapacity || stolen.ReceiptRefusals[ErrExtenderReleaseReceiptInvalid] != 1 {
		t.Fatalf("b with a's receipt = %+v, want country_capacity and the receipt refused", stolen)
	}
	// past the window a is counted again, in the country it asks from
	clock.advance(ExtenderReleaseClientWindow + 24*time.Hour)
	a.CountryCode = "aa"
	again := testReleaseWithReceipts(t, policy, a, keyHexes)
	if !slices.Equal(again.KeyHexes, keyHexes) || again.ReceiptRefusals[ErrExtenderReleaseReceiptExpired] != 1 {
		t.Fatalf("a after the window = %+v, want the record, its old receipt expired", again)
	}
	if refused := testReleaseWithReceipts(t, policy, b, keyHexes); refused.Outcome != ExtenderReleaseOutcomeCountryCapacity {
		t.Fatalf("b after a was counted again = %+v, want country_capacity", refused)
	}
}

// A ledger that lost the epoch's count gets it back from the device's
// receipts: the device is dealt its records again and nothing new.
func TestExtenderReleaseWithReceiptsRestoresALostCount(t *testing.T) {
	clock := newTestClock()
	keyHexes := testGatedKeyHexes(t, 64)
	policy, _ := newTestReceiptReleasePolicy(t, clock, nil, nil)
	request := testTrustedReleaseRequest(clock, "identity-restore", "aa")
	first := testReleaseWithReceipts(t, policy, request, keyHexes)

	restarted, _ := newTestReceiptReleasePolicy(t, clock, nil, nil)
	request.Receipts = first.Receipts
	again := testReleaseWithReceipts(t, restarted, request, keyHexes)
	if !slices.Equal(testSortedKeyHexes(again.KeyHexes), testSortedKeyHexes(first.KeyHexes)) {
		t.Fatalf("after the count was lost = %+v, want the same records", again)
	}
	request.Receipts = nil
	if spent := testReleaseWithReceipts(t, restarted, request, keyHexes); spent.Outcome != ExtenderReleaseOutcomeEpochSpent {
		t.Fatalf("without receipts after the restore = %+v, want the spent epoch", spent)
	}
}

// The new records are drawn at random from the partition, not in an order the
// identity keys, so the operator cannot later work out which a device was
// dealt.
func TestExtenderReleaseWithReceiptsDrawsAtRandom(t *testing.T) {
	clock := newTestClock()
	keyHexes := testGatedKeyHexes(t, 64)
	identity := "identity-random"
	members, _, _ := ExtenderPartitionMembers(testPartitionSecret, ExtenderChannelGated, []byte(identity), keyHexes)
	if len(members) < 2 {
		t.Fatalf("a partition of %d", len(members))
	}
	dealt := map[string]bool{}
	for _, index := range []func(n int) int{
		func(n int) int { return 0 },
		func(n int) int { return n - 1 },
	} {
		policy, _ := newTestReceiptReleasePolicy(t, clock, nil, func(settings *ExtenderReleaseSettings) {
			settings.RandomIndex = index
		})
		request := &ExtenderReleaseRequest{Identity: []byte(identity), Vantage: "198.51.100.0/24", CountryCode: "aa"}
		result := testReleaseWithReceipts(t, policy, request, keyHexes)
		if len(result.KeyHexes) != 1 || !slices.Contains(members, result.KeyHexes[0]) {
			t.Fatalf("a new identity was dealt %v, want one record of its partition %v", result.KeyHexes, members)
		}
		dealt[result.KeyHexes[0]] = true
	}
	if len(dealt) != 2 {
		t.Fatal("two draws dealt the same record: the order is not the draw's")
	}
}

// The receipts the operator made from what its ledger held of a device before
// receipts count as the device's own: this epoch's record is dealt again for
// nothing, the count stands, and the device is handed receipts of both.
func TestExtenderReleaseWithReceiptsTakesTheHeldReceipts(t *testing.T) {
	clock := newTestClock()
	keyHexes := testGatedKeyHexes(t, 64)
	policy, _ := newTestReceiptReleasePolicy(t, clock, nil, nil)
	epoch := ExtenderEpoch(clock.Now(), ExtenderReleaseEpochTimeout)
	today := ExtenderReleaseReceiptDay(clock.Now())
	request := testTrustedReleaseRequest(clock, "identity-held", "aa")
	request.HeldReceipts = []*ExtenderReleaseReceipt{
		{KeyHex: keyHexes[0], Epoch: epoch, CountedDay: today - 2},
		{KeyHex: keyHexes[1], Epoch: epoch - 1, CountedDay: today - 9},
	}
	result := testReleaseWithReceipts(t, policy, request, keyHexes)
	if !slices.Contains(result.KeyHexes, keyHexes[0]) || len(result.KeyHexes) != 3 {
		t.Fatalf("with the held receipts = %+v, want this epoch's record and two more", result)
	}
	sealer := testReceiptSealer(t)
	opened, refused := sealer.OpenAll(request.Identity, result.Receipts, clock.Now(), ExtenderReleaseClientWindow, epoch)
	if len(refused) != 0 {
		t.Fatalf("its receipts did not open: %v", refused)
	}
	days := map[string]int64{}
	for _, entry := range opened {
		days[entry.Receipt.KeyHex] = entry.Receipt.CountedDay
	}
	if days[keyHexes[0]] != today-2 || days[keyHexes[1]] != today-9 {
		t.Fatalf("its receipts hold %v, want the held days kept", days)
	}
	request.HeldReceipts = nil
	request.Receipts = nil
	if spent := testReleaseWithReceipts(t, policy, request, keyHexes); spent.Outcome != ExtenderReleaseOutcomeEpochSpent {
		t.Fatalf("after = %+v, want the spent epoch", spent)
	}
}

// Nothing the receipt mode keeps names a device and a record together: the
// counts by record name no device, the counts by device no record, and the
// link tables stay empty.
func TestExtenderReleaseWithReceiptsKeepsNoRecordBesideADevice(t *testing.T) {
	clock := newTestClock()
	keyHexes := testGatedKeyHexes(t, 16)
	policy, ledger := newTestReceiptReleasePolicy(t, clock, nil, nil)
	for _, name := range []string{"identity-x", "identity-y"} {
		testReleaseWithReceipts(t, policy, testTrustedReleaseRequest(clock, name, "aa"), keyHexes)
	}
	if len(ledger.releaseTimes) != 0 || len(ledger.issuedKeys) != 0 {
		t.Fatalf("the link tables hold %d records and %d identities", len(ledger.releaseTimes), len(ledger.issuedKeys))
	}
	for keyHex := range ledger.receiptCounts {
		if !slices.Contains(keyHexes, keyHex) {
			t.Fatalf("the counts are keyed by %q, not a record", keyHex)
		}
	}
	if len(ledger.receiptDisclosures) != 2 {
		t.Fatalf("the disclosures hold %d devices, want 2", len(ledger.receiptDisclosures))
	}
	if _, err := policy.Release(testTrustedReleaseRequest(clock, "identity-x", "aa"), keyHexes); err == nil {
		t.Fatal("a policy that keeps receipts released without them")
	}
	if _, err := newTestReleasePolicy(t, clock, nil, nil).ReleaseWithReceipts(testTrustedReleaseRequest(clock, "identity-x", "aa"), keyHexes); err == nil {
		t.Fatal("a policy with a link ledger released with receipts")
	}
}

package connect

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

// The release with receipts (owner, 2026-12-12): the same policy as Release,
// over a ledger that keeps no link from a device to the records it was
// released (net_extender_directory_receipt.go).
//
// The requester sends the receipts of the records it holds. A receipt of the
// current epoch is a record already disclosed to it this epoch: it is dealt
// again, as Release deals the epoch's disclosures again, and spends nothing. A
// receipt counted within the client window holds its record for the country
// cap: the record is never refused it at the cap, and it is not counted again,
// wherever it asks from. Its other records are new, drawn at random from the
// rest of its partition, and each is a disclosure the epoch's budget pays for.
//
// The ledger counts by device only how many: the requests in the request
// window and the disclosures in the epoch, which name no record. It counts by
// record only how many devices in a country: rows that name no device. The two
// are written apart (ExtenderReleaseReceiptLedger). The budget is reserved
// before the country's counts are written and what is not used is given back
// after, so a device is never dealt past its count, whatever it sends or keeps
// back. A device that keeps back a receipt only loses that record's place in
// the epoch, and is counted again when it is next dealt it, which errs toward
// the cap. The order is random, not keyed by the identity, so the operator
// cannot later work out which records a device was dealt, only its partition.

// The ledger of a release with receipts. Nothing in it holds a device and a
// record together.
type ExtenderReleaseReceiptLedger interface {
	// Counts one request of the identity and one of the vantage, a refused one
	// included, and returns the requests of each in the request window that
	// holds `now`, this one included.
	CountRequest(identity []byte, vantage string, now time.Time) (identityCount int, vantageCount int, err error)
	// Raises the identity's disclosures in the epoch to at least `floor`, then
	// reserves up to `want` more without passing `count`. Returns the
	// disclosures before the reservation, after the raise, and how many it
	// reserved.
	ReserveDisclosures(identity []byte, epoch uint64, floor int, want int, count int, now time.Time) (disclosed int, reserved int, err error)
	// Gives back `unused` disclosures of a reservation of the epoch.
	ReturnDisclosures(identity []byte, epoch uint64, unused int, now time.Time)
	// Runs `apply` as one admission of the country's counts: serialized with
	// every other admission in the country, writing nothing but counts.
	// `apply` runs again from the start if the admission is retried.
	TransactCountry(countryCode string, keyHexes []string, apply func(ExtenderReleaseCountryTx)) error
}

// A country admission's view of the counts (ExtenderReleaseReceiptLedger).
type ExtenderReleaseCountryTx interface {
	// The devices counted for the record in the country on or after the day
	// of `since`.
	CountryCount(keyHex string, countryCode string, since time.Time) int
	// Counts one device for the record in the country, on the day of `now`.
	RecordCount(keyHex string, countryCode string, now time.Time)
}

// A release policy that keeps receipts in place of a ledger's link from a
// device to its records (ReleaseWithReceipts). Release refuses on it.
func NewExtenderReleaseReceiptPolicy(
	secret []byte,
	sealer *ExtenderReleaseReceiptSealer,
	ledger ExtenderReleaseReceiptLedger,
	blocked ExtenderReleaseBlockedSource,
	settings *ExtenderReleaseSettings,
) *ExtenderReleasePolicy {
	policy := NewExtenderReleasePolicy(secret, nil, blocked, settings)
	policy.sealer = sealer
	policy.receiptLedger = ledger
	return policy
}

// A uniform draw from [0, n), from the system's random source.
func extenderReleaseRandomIndex(n int) int {
	if n <= 1 {
		return 0
	}
	value, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic(err)
	}
	return int(value.Int64())
}

// Puts `keyHexes` in a random order (Fisher-Yates over RandomIndex).
func (self *ExtenderReleasePolicy) shuffle(keyHexes []string) {
	for i := len(keyHexes) - 1; 0 < i; i -= 1 {
		j := self.settings.RandomIndex(i + 1)
		keyHexes[i], keyHexes[j] = keyHexes[j], keyHexes[i]
	}
}

// Releases to one identity from the gated fleet `keyHexes` with its receipts
// (request.Receipts, request.HeldReceipts), as Release does with a ledger:
// the same partition, count, probation, request limits, cap and outcomes. A
// refusal is an *ExtenderReleaseRefusal. The result carries the receipts the
// requester keeps from now on.
func (self *ExtenderReleasePolicy) ReleaseWithReceipts(
	request *ExtenderReleaseRequest,
	keyHexes []string,
) (*ExtenderReleaseResult, error) {
	if request == nil {
		return nil, fmt.Errorf("extender release request is missing")
	}
	if len(request.Identity) == 0 {
		return nil, fmt.Errorf("extender release request has no identity")
	}
	if self.sealer == nil || self.receiptLedger == nil {
		return nil, fmt.Errorf("the release policy keeps no receipts")
	}
	now := self.settings.Now()
	countryCode := strings.ToLower(strings.TrimSpace(request.CountryCode))

	probation := request.IdentityCreateTime.IsZero() ||
		now.Sub(request.IdentityCreateTime) < self.settings.ProbationTimeout
	count := self.settings.TrustedIdentityCount
	if probation {
		count = self.settings.NewIdentityCount
	}
	epoch := ExtenderEpoch(now, self.settings.EpochTimeout)
	members, partition, partitionCount := ExtenderPartitionMembers(
		self.secret,
		ExtenderChannelGated,
		request.Identity,
		keyHexes,
	)
	result := &ExtenderReleaseResult{
		KeyHexes:        []string{},
		Epoch:           epoch,
		Partition:       partition,
		PartitionCount:  partitionCount,
		Count:           count,
		Probation:       probation,
		Receipts:        []string{},
		ReceiptRefusals: map[error]int{},
	}

	// Every request counts, the refused ones too, so a client that hammers a
	// closed gate does not open it by trying.
	identityCount, vantageCount, err := self.receiptLedger.CountRequest(request.Identity, request.Vantage, now)
	if err != nil {
		return nil, &ExtenderReleaseRefusal{Outcome: ExtenderReleaseOutcomeUnavailable, Err: err}
	}
	if 0 < self.settings.IdentityRequestLimit && self.settings.IdentityRequestLimit < identityCount {
		return nil, self.requestLimitRefusal(ErrExtenderReleaseIdentityLimited)
	}
	if 0 < self.settings.VantageRequestLimit && self.settings.VantageRequestLimit < vantageCount {
		return nil, self.requestLimitRefusal(ErrExtenderReleaseVantageLimited)
	}

	// What the requester holds: the receipts it sent that open, and those the
	// operator made from its own ledger's rows, one for each record.
	opened, refusals := self.sealer.OpenAll(request.Identity, request.Receipts, now, self.settings.ClientWindow, epoch)
	result.ReceiptRefusals = refusals
	holdings := map[string]*ExtenderReleaseReceipt{}
	sealedHoldings := map[string]string{}
	holdingKeyHexes := []string{}
	hold := func(receipt *ExtenderReleaseReceipt, sealed string) {
		keyHex := strings.ToLower(receipt.KeyHex)
		other, ok := holdings[keyHex]
		if ok && (receipt.Epoch < other.Epoch || (receipt.Epoch == other.Epoch && receipt.CountedDay <= other.CountedDay)) {
			return
		}
		if !ok {
			holdingKeyHexes = append(holdingKeyHexes, keyHex)
		}
		holdings[keyHex] = &ExtenderReleaseReceipt{KeyHex: keyHex, Epoch: receipt.Epoch, CountedDay: receipt.CountedDay}
		if sealed == "" {
			delete(sealedHoldings, keyHex)
		} else {
			sealedHoldings[keyHex] = sealed
		}
	}
	for _, entry := range opened {
		hold(entry.Receipt, entry.Sealed)
	}
	for _, receipt := range request.HeldReceipts {
		if receipt == nil || receipt.Epoch < epoch && !ExtenderReleaseReceiptHolds(receipt.CountedDay, now, self.settings.ClientWindow) {
			continue
		}
		hold(receipt, "")
	}
	// this epoch's disclosures, no more than the count, which more could only
	// be by a fault
	epochKeyHexes := []string{}
	for _, keyHex := range holdingKeyHexes {
		if holdings[keyHex].Epoch == epoch {
			epochKeyHexes = append(epochKeyHexes, keyHex)
		}
	}
	slices.Sort(epochKeyHexes)
	if count < len(epochKeyHexes) {
		epochKeyHexes = epochKeyHexes[:count]
	}
	heldDay := func(keyHex string) (int64, bool) {
		receipt, ok := holdings[keyHex]
		if !ok || !ExtenderReleaseReceiptHolds(receipt.CountedDay, now, self.settings.ClientWindow) {
			return 0, false
		}
		return receipt.CountedDay, true
	}

	// Eligibility, as Release reads it, over the partition and this epoch's
	// disclosures.
	candidateKeyHexes := append(slices.Clone(members), epochKeyHexes...)
	slices.Sort(candidateKeyHexes)
	candidateKeyHexes = slices.Compact(candidateKeyHexes)
	eligibleKeyHexes, incompatibleCount := self.eligibleKeyHexes(request, keyHexes, candidateKeyHexes, countryCode)

	// the new records, at random
	newKeyHexes := []string{}
	for _, keyHex := range members {
		if eligibleKeyHexes[keyHex] && !slices.Contains(epochKeyHexes, keyHex) {
			newKeyHexes = append(newKeyHexes, keyHex)
		}
	}
	self.shuffle(newKeyHexes)
	orderedKeyHexes := append(slices.Clone(epochKeyHexes), newKeyHexes...)

	want := max(min(count-len(epochKeyHexes), len(newKeyHexes)), 0)
	disclosed, reserved, err := self.receiptLedger.ReserveDisclosures(request.Identity, epoch, len(epochKeyHexes), want, count, now)
	if err != nil {
		return nil, &ExtenderReleaseRefusal{Outcome: ExtenderReleaseOutcomeUnavailable, Err: err}
	}

	released := []*ExtenderReleaseReceipt{}
	newCount := 0
	countryCapacityLimited := false
	if 0 < len(eligibleKeyHexes) {
		err = self.receiptLedger.TransactCountry(countryCode, candidateKeyHexes, func(tx ExtenderReleaseCountryTx) {
			result.KeyHexes = result.KeyHexes[:0]
			released = released[:0]
			newCount = 0
			countryCapacityLimited = false
			for _, keyHex := range orderedKeyHexes {
				if count <= len(result.KeyHexes) {
					break
				}
				if !eligibleKeyHexes[keyHex] || slices.Contains(result.KeyHexes, keyHex) {
					continue
				}
				disclosedBefore := slices.Contains(epochKeyHexes, keyHex)
				if !disclosedBefore && reserved <= newCount {
					continue
				}
				countedDay, held := heldDay(keyHex)
				if !held {
					if 0 < self.settings.MaxClientsPerExtenderPerCountry && self.settings.MaxClientsPerExtenderPerCountry <= tx.CountryCount(keyHex, countryCode, now.Add(-self.settings.ClientWindow)) {
						countryCapacityLimited = true
						continue
					}
					tx.RecordCount(keyHex, countryCode, now)
					countedDay = ExtenderReleaseReceiptDay(now)
				}
				result.KeyHexes = append(result.KeyHexes, keyHex)
				released = append(released, &ExtenderReleaseReceipt{KeyHex: keyHex, Epoch: epoch, CountedDay: countedDay})
				if !disclosedBefore {
					newCount += 1
				}
			}
		})
		if err != nil {
			if 0 < reserved {
				self.receiptLedger.ReturnDisclosures(request.Identity, epoch, reserved, now)
			}
			return nil, &ExtenderReleaseRefusal{Outcome: ExtenderReleaseOutcomeUnavailable, Err: err}
		}
	}
	if newCount < reserved {
		self.receiptLedger.ReturnDisclosures(request.Identity, epoch, reserved-newCount, now)
	}

	// The receipts it keeps: a fresh one for each record released, then the
	// others it holds, as it sent them, the newest kept when there are more
	// than the most a request carries.
	for _, receipt := range released {
		sealed, err := self.sealer.Seal(request.Identity, receipt)
		if err != nil {
			return nil, &ExtenderReleaseRefusal{Outcome: ExtenderReleaseOutcomeUnavailable, Err: err}
		}
		result.Receipts = append(result.Receipts, sealed)
	}
	others := []*ExtenderReleaseReceipt{}
	for _, keyHex := range holdingKeyHexes {
		if !slices.Contains(result.KeyHexes, keyHex) {
			others = append(others, holdings[keyHex])
		}
	}
	slices.SortStableFunc(others, func(a *ExtenderReleaseReceipt, b *ExtenderReleaseReceipt) int {
		switch {
		case a.Epoch != b.Epoch:
			return compareUint64(b.Epoch, a.Epoch)
		default:
			return compareInt64(b.CountedDay, a.CountedDay)
		}
	})
	for _, receipt := range others {
		if ExtenderReleaseReceiptMaxCount <= len(result.Receipts) {
			break
		}
		sealed, ok := sealedHoldings[receipt.KeyHex]
		if !ok {
			sealed, err = self.sealer.Seal(request.Identity, receipt)
			if err != nil {
				return nil, &ExtenderReleaseRefusal{Outcome: ExtenderReleaseOutcomeUnavailable, Err: err}
			}
		}
		result.Receipts = append(result.Receipts, sealed)
	}

	// The outcome, most specific first, as Release decides it.
	spent := count <= disclosed+newCount
	switch {
	case 0 < len(result.KeyHexes):
		result.Outcome = ExtenderReleaseOutcomeOk
	case spent:
		epochEnd := extenderEpochEnd(epoch, self.settings.EpochTimeout)
		retryTime := epochEnd
		result.Outcome = ExtenderReleaseOutcomeEpochSpent
		if probation {
			result.Outcome = ExtenderReleaseOutcomeProbation
			if !request.IdentityCreateTime.IsZero() {
				if probationEnd := request.IdentityCreateTime.Add(self.settings.ProbationTimeout); probationEnd.Before(retryTime) {
					retryTime = probationEnd
				}
			}
		}
		result.RetryAfter = max(retryTime.Sub(now), 0)
	case len(eligibleKeyHexes) == 0 && 0 < incompatibleCount:
		result.Outcome = ExtenderReleaseOutcomeIncompatible
	case countryCapacityLimited:
		result.Outcome = ExtenderReleaseOutcomeCountryCapacity
	default:
		result.Outcome = ExtenderReleaseOutcomeEmpty
	}
	return result, nil
}

// Which candidates may be released to the requester, as Release reads them:
// in the fleet now, eligible to it, not blocked in its country, and usable by
// its client; and how many were left out only for want of a capability.
func (self *ExtenderReleasePolicy) eligibleKeyHexes(
	request *ExtenderReleaseRequest,
	keyHexes []string,
	candidateKeyHexes []string,
	countryCode string,
) (eligibleKeyHexes map[string]bool, incompatibleCount int) {
	availableKeyHexes := map[string]bool{}
	for _, keyHex := range keyHexes {
		availableKeyHexes[strings.ToLower(keyHex)] = true
	}
	eligibleKeyHexes = map[string]bool{}
	var blockedKeyHexes map[string]bool
	batchBlocked, batch := self.blocked.(ExtenderReleaseBlockedBatchSource)
	if batch {
		blockedKeyHexes = batchBlocked.BlockedKeys(candidateKeyHexes, countryCode)
	}
	for _, keyHex := range candidateKeyHexes {
		keyHex = strings.ToLower(keyHex)
		if !availableKeyHexes[keyHex] {
			continue
		}
		if request.Eligible != nil && !request.Eligible(keyHex) {
			continue
		}
		if blockedKeyHexes[keyHex] || (!batch && self.blocked != nil && self.blocked.Blocked(keyHex, countryCode)) {
			continue
		}
		if request.Compatible != nil && !request.Compatible(keyHex) {
			incompatibleCount += 1
			continue
		}
		eligibleKeyHexes[keyHex] = true
	}
	return
}

func compareUint64(a uint64, b uint64) int {
	switch {
	case a < b:
		return -1
	case b < a:
		return 1
	default:
		return 0
	}
}

func compareInt64(a int64, b int64) int {
	switch {
	case a < b:
		return -1
	case b < a:
		return 1
	default:
		return 0
	}
}

// The memory ledger's receipt tables: the requests in the request window, by
// identity and by vantage, as Release counts them; the disclosures of the
// current epoch, by identity, as a number; and the countings of each record
// in each country, as times, by no identity.

type extenderReleaseMemoryDisclosures struct {
	epoch uint64
	count int
}

func (self *ExtenderReleaseMemoryLedger) CountRequest(identity []byte, vantage string, now time.Time) (int, int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.extenderReleaseMemoryTx.RecordRequest(identity, vantage, now)
	identityCount, vantageCount := self.extenderReleaseMemoryTx.RequestCounts(identity, vantage, now.Add(-self.requestWindow))
	return identityCount, vantageCount, nil
}

func (self *ExtenderReleaseMemoryLedger) ReserveDisclosures(identity []byte, epoch uint64, floor int, want int, count int, now time.Time) (int, int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	identityHex := hex.EncodeToString(identity)
	disclosures := self.receiptDisclosures[identityHex]
	if disclosures == nil || disclosures.epoch != epoch {
		for otherHex, other := range self.receiptDisclosures {
			if other.epoch < epoch {
				delete(self.receiptDisclosures, otherHex)
			}
		}
		if disclosures == nil && 0 < self.maxIdentityCount && self.maxIdentityCount <= len(self.receiptDisclosures) {
			return 0, 0, ErrExtenderReleaseLedgerFull
		}
		disclosures = &extenderReleaseMemoryDisclosures{epoch: epoch}
		self.receiptDisclosures[identityHex] = disclosures
	}
	disclosures.count = max(disclosures.count, floor)
	disclosed := disclosures.count
	reserved := max(min(want, count-disclosures.count), 0)
	disclosures.count += reserved
	return disclosed, reserved, nil
}

func (self *ExtenderReleaseMemoryLedger) ReturnDisclosures(identity []byte, epoch uint64, unused int, now time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if disclosures := self.receiptDisclosures[hex.EncodeToString(identity)]; disclosures != nil && disclosures.epoch == epoch {
		disclosures.count = max(disclosures.count-unused, 0)
	}
}

// The same lock covers the whole country admission.
func (self *ExtenderReleaseMemoryLedger) TransactCountry(_ string, _ []string, apply func(ExtenderReleaseCountryTx)) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	apply(&extenderReleaseMemoryCountryTx{tables: &self.extenderReleaseMemoryTx})
	return nil
}

type extenderReleaseMemoryCountryTx struct {
	tables *extenderReleaseMemoryTx
}

func (self *extenderReleaseMemoryCountryTx) CountryCount(keyHex string, countryCode string, since time.Time) int {
	sinceDay := ExtenderReleaseReceiptDay(since)
	count := 0
	for _, countTime := range self.tables.receiptCounts[strings.ToLower(keyHex)][countryCode] {
		if sinceDay <= ExtenderReleaseReceiptDay(countTime) {
			count += 1
		}
	}
	return count
}

func (self *extenderReleaseMemoryCountryTx) RecordCount(keyHex string, countryCode string, now time.Time) {
	keyHex = strings.ToLower(keyHex)
	countryTimes, ok := self.tables.receiptCounts[keyHex]
	if !ok {
		if 0 < self.tables.maxRecordCount && self.tables.maxRecordCount <= len(self.tables.receiptCounts) {
			// the record counted longest ago goes, which is the oldest evidence
			oldestKeyHex := ""
			var oldestTime time.Time
			for otherKeyHex, otherCountryTimes := range self.tables.receiptCounts {
				newest := time.Time{}
				for _, times := range otherCountryTimes {
					for _, t := range times {
						if newest.Before(t) {
							newest = t
						}
					}
				}
				if oldestKeyHex == "" || newest.Before(oldestTime) {
					oldestKeyHex = otherKeyHex
					oldestTime = newest
				}
			}
			delete(self.tables.receiptCounts, oldestKeyHex)
		}
		countryTimes = map[string][]time.Time{}
		self.tables.receiptCounts[keyHex] = countryTimes
	}
	windowStartDay := ExtenderReleaseReceiptDay(now.Add(-self.tables.clientWindow))
	kept := countryTimes[countryCode][:0]
	for _, t := range countryTimes[countryCode] {
		if windowStartDay <= ExtenderReleaseReceiptDay(t) {
			kept = append(kept, t)
		}
	}
	countryTimes[countryCode] = append(kept, now)
}

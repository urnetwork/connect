package connect

// ip_remote_multi_client_window_records.go — what a window's records hold,
// counted in the window's ledger.
//
// Beside its exits, a window keeps records for its whole life, each bounded
// by a cap of its own: the user's removals (removedProviderListing), the
// cool-off (destinationCooloff) and the providers tried last
// (failedProviderOrder), Fixed IP's exits due and waited for, the
// backup it dialed and the tries of a backup place
// (ip_remote_multi_client_sticky_backup.go), the recent evaluation failures
// (windowFailureRecorder), the exits lost to an outage of ours
// (recentExitMemory), a fixed window's re-dial pacing (fixedRetries), the
// storm breaker's verdict removals (verdictRemovalTimes) and the short
// retries of busy registrations (registrationBusyRetry). None was counted in
// a ledger, so on the iOS network extension, which iOS kills at 50 MB, what
// they held grew uncounted: at their caps 3.3 KB of removals, 16.9 KB of
// cool-off and up to 54 KB of failures a window, the measured live heap.
//
// Each record now counts what it holds in the ledger the window's channels
// count their stats windows in (MultiClientSettings.FlowMemoryBudget), as
// small work: counted, never refused and never waited for (owner
// 2026-12-19: count all, limit the big; TransferMemoryBudget.Count). After
// every change a record settles its count to what it then holds
// (windowRecordMemory.settleWithLock), so an entry that goes gives its bytes
// back with it, and the window's close gives back the rest and ends the
// counts (endRecordMemory): a record changed after the close counts nothing.
// A bare window, built without the constructor, counts nothing. Every
// platform counts the same; only the ledger's size differs.
//
// What a record holds is estimated from what it keeps, with the measured Go
// object sizes below. A Go map keeps its slots when entries leave, so a map
// record counts its slots at the most entries it held since the map was
// made, and its entries as they are held; a record that empties drops its
// map, which gives the slots back.

import (
	"time"
)

// Estimates of Go object sizes, for the window records, measured as the live
// heap of maps grown entry by entry to 1, 2, 7 to 9, 13 to 15, 27 to 29, 55
// to 57, 63 and 64 entries, the counts on both sides of each doubling (64
// maps of each, go1.27.5, 64-bit), and checked by the records' memory tests
// (ip_remote_multi_client_window_records_test.go):
//   - a removal, and a provider that failed (map[Id]uint64, slots inline):
//     277 B for one, 522 B for nine, 3,306 B for 57 to 64; a base of 256 B and
//     64 B a provider cover every count;
//   - a cool-off entry (map[MultiHopId]cooloffEntry): a key past 128 B is
//     kept outside its slot, 160 B by its size class, freed when its entry
//     leaves; the slots measured 482 B for one to eight, 1,002 B to 14,
//     1,898 B to 28, 3,386 B to 56 and 6,634 B to 112 entries, which a base
//     of 512 B and 120 B an entry at the map's most cover;
//   - what discovery stats keep outside the record that holds them, which
//     they share with the candidate they came with and are counted in each
//     record that holds them, since any one of them can outlive the others:
//     a provider location, 104 B in the 112 B size class, each of its strings
//     at its size class, under 16 B past its length, each of its ids and
//     coordinates, 16 B, and each reputation label, its 16 B slot and its
//     string;
//   - a Fixed IP backup's spec, 40 B in the 48 B size class, each of its
//     ids, 16 B, and its transport hint, 24 B in the 32 B size class;
//   - a slice's backing array, its capacity in elements and one more, for its
//     size class's rounding: a destination (MultiHopId) is 152 B, a time 24 B
//     and a recent exit (recentExit) 320 B;
//   - a fixed destination's re-dial pacing
//     (map[MultiHopId]*fixedDestinationRetry): its key, past 128 B, kept
//     outside its slot, 160 B by its size class, and its retry, 32 B; the
//     slots measured 210 B for one to eight, 394 B to 14, 682 B to 28,
//     1,258 B to 56 and 2,410 B to 112, which a base of 256 B and 48 B an
//     entry at the map's most cover.
const (
	removedProviderMapBaseByteCount  ByteCount = 256
	removedProviderSlotByteCount     ByteCount = 64
	cooloffMapBaseByteCount          ByteCount = 512
	cooloffSlotByteCount             ByteCount = 120
	cooloffKeyByteCount              ByteCount = 160
	providerLocationByteCount        ByteCount = 112
	windowRecordIdByteCount          ByteCount = 16
	windowRecordStringSlackByteCount ByteCount = 16
	windowRecordStringSlotByteCount  ByteCount = 16
	providerSpecByteCount            ByteCount = 48
	transportHintByteCount           ByteCount = 32
	multiHopIdByteCount              ByteCount = 152
	timeByteCount                    ByteCount = 24
	recentExitByteCount              ByteCount = 320
	fixedRetryMapBaseByteCount       ByteCount = 256
	fixedRetrySlotByteCount          ByteCount = 48
	fixedRetryEntryByteCount         ByteCount = 192
)

// What one of a window's records counts in the window's ledger. Guarded by
// the record's lock. The zero value counts nothing.
type windowRecordMemory struct {
	// the window's ledger (MultiClientSettings.FlowMemoryBudget), set before
	// the window starts; nil counts nothing
	budget    *TransferMemoryBudget
	byteCount ByteCount
	// the window closed: the record counts nothing more
	ended bool
}

// Counts what the record holds now, byteCount: what it grew by, or gives
// back what it shrank by. Once ended, nothing.
//
// called with the record's lock
func (self *windowRecordMemory) settleWithLock(byteCount ByteCount) {
	if self.budget == nil || self.ended {
		return
	}
	byteCount = max(0, byteCount)
	if self.byteCount < byteCount {
		self.budget.Count(byteCount - self.byteCount)
	} else if byteCount < self.byteCount {
		self.budget.Uncount(self.byteCount - byteCount)
	}
	self.byteCount = byteCount
}

// Gives back all the record counts, and ends its counts.
//
// called with the record's lock
func (self *windowRecordMemory) endWithLock() {
	self.settleWithLock(0)
	self.ended = true
}

// The bytes a map record holds: the map's header and first group (base), a
// share of slots for each of the most entries the map held since it was made
// (slot), and what each entry it holds keeps outside its slot (item). Nothing
// with no map.
func windowRecordMapByteCount(peakCount int, count int, base ByteCount, slot ByteCount, item ByteCount) ByteCount {
	if peakCount <= 0 {
		return 0
	}
	return base + slot*ByteCount(peakCount) + item*ByteCount(count)
}

// The bytes a slice's backing array of capacity elements holds, with its size
// class's rounding, under one element more. Nothing with no array.
func windowRecordSliceByteCount(capacity int, element ByteCount) ByteCount {
	if capacity <= 0 {
		return 0
	}
	return ByteCount(capacity+1) * element
}

// The bytes a string holds at its size class; nothing for an empty one.
func windowRecordStringByteCount(value string) ByteCount {
	if value == "" {
		return 0
	}
	return ByteCount(len(value)) + windowRecordStringSlackByteCount
}

// What discovery stats keep outside the record that holds them: the
// provider's location with its strings, ids and coordinates, and the
// reputation labels.
func destinationStatsByteCount(stats DestinationStats) ByteCount {
	byteCount := ByteCount(0)
	if location := stats.Location; location != nil {
		byteCount += providerLocationByteCount +
			windowRecordStringByteCount(location.Country) +
			windowRecordStringByteCount(location.CountryCode) +
			windowRecordStringByteCount(location.Region) +
			windowRecordStringByteCount(location.City)
		for _, id := range [...]*Id{location.CountryLocationId, location.RegionLocationId, location.CityLocationId} {
			if id != nil {
				byteCount += windowRecordIdByteCount
			}
		}
		for _, coordinates := range [...]*LocationCoordinates{location.RegionCoordinates, location.CityCoordinates} {
			if coordinates != nil {
				byteCount += windowRecordIdByteCount
			}
		}
	}
	byteCount += windowRecordSliceByteCount(cap(stats.ReputationFailures), windowRecordStringSlotByteCount)
	for _, label := range stats.ReputationFailures {
		byteCount += windowRecordStringByteCount(label)
	}
	return byteCount
}

// What a Fixed IP backup's spec keeps: the spec, its ids and its transport
// hint. Nothing for none.
func windowRecordProviderSpecByteCount(spec *ProviderSpec) ByteCount {
	if spec == nil {
		return 0
	}
	byteCount := providerSpecByteCount
	for _, id := range [...]*Id{spec.LocationId, spec.LocationGroupId, spec.ClientId} {
		if id != nil {
			byteCount += windowRecordIdByteCount
		}
	}
	if spec.TransportHint != nil {
		byteCount += transportHintByteCount
	}
	return byteCount
}

// Appends value to a list trimmed at its front, and returns the list and the
// capacity its backing array was given when it last grew: a trim at the
// front keeps the array until an append outgrows it, so that is what the
// list holds.
func appendWindowRecordTime(times []time.Time, allocatedCount int, value time.Time) ([]time.Time, int) {
	grows := len(times) == cap(times)
	times = append(times, value)
	if grows {
		allocatedCount = cap(times)
	}
	return times, allocatedCount
}

// Hands each record the window's ledger. Called by the constructor, before
// the window's goroutines start.
func (self *multiClientWindow) initRecordMemory() {
	if self.settings == nil {
		return
	}
	budget := self.settings.FlowMemoryBudget
	self.removedProviders.memory.budget = budget
	self.cooloff.memory.budget = budget
	self.failedProviders.memory.budget = budget
	for _, slot := range []*stickyRedial{&self.stickyRedial, &self.stickyBackupLoss, &self.stickyBackupSwitch} {
		slot.memory.budget = budget
	}
	self.stickyPrimary.memory.budget = budget
	self.stickyBackupHeld.memory.budget = budget
	self.stickyPlaceTries.memory.budget = budget
	if self.failures != nil {
		self.failures.memory.budget = budget
	}
	self.recentExits.memory.budget = budget
	self.verdictRemovalMemory.budget = budget
	self.fixedRetryMemory.budget = budget
	self.registrationBusyRetry.memory.budget = budget
}

// Gives back all the window's records count, and ends their counts: the
// window closed, and a record changed after counts nothing. Idempotent.
func (self *multiClientWindow) endRecordMemory() {
	self.removedProviders.endMemory()
	self.cooloff.endMemory()
	self.failedProviders.endMemory()
	for _, slot := range []*stickyRedial{&self.stickyRedial, &self.stickyBackupLoss, &self.stickyBackupSwitch} {
		slot.endMemory()
	}
	self.stickyPrimary.endMemory()
	self.stickyBackupHeld.endMemory()
	self.stickyPlaceTries.endMemory()
	self.failures.endMemory()
	self.recentExits.endMemory()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.verdictRemovalMemory.endWithLock()
		self.fixedRetryMemory.endWithLock()
		self.registrationBusyRetry.memory.endWithLock()
	}()
}

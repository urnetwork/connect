package connect

// ip_remote_multi_client_window_records.go — what a window's records hold,
// counted in the window's ledger.
//
// Beside its exits, a window keeps records for its whole life, each bounded
// by a cap of its own: the user's removals (removedProviderListing) and the
// cool-off (destinationCooloff), among others. None was counted in a ledger,
// so on the iOS network extension, which iOS kills at 50 MB, what they held
// grew uncounted: up to 64 removals of 3.3 KB and 64 cool-off entries of
// 16.9 KB a window, the measured live heap at their caps.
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

// Estimates of Go object sizes, for the window records, measured as the live
// heap of maps grown entry by entry to 1, 2, 7 to 9, 13 to 15, 27 to 29, 55
// to 57, 63 and 64 entries, the counts on both sides of each doubling (64
// maps of each, go1.27.5, 64-bit), and checked by the records' memory tests
// (ip_remote_multi_client_window_records_test.go):
//   - a removal (map[Id]uint64, slots inline): 277 B for one, 522 B for
//     nine, 3,306 B for 57 to 64; a base of 256 B and 64 B a removal cover
//     every count;
//   - a cool-off entry (map[MultiHopId]cooloffEntry): a key past 128 B is
//     kept outside its slot, 160 B by its size class, freed when its entry
//     leaves; the slots measured 482 B for one to eight, 1,002 B to 14,
//     1,898 B to 28, 3,386 B to 56 and 6,634 B to 112 entries, which a base
//     of 512 B and 120 B an entry at the map's most cover.
const (
	removedProviderMapBaseByteCount ByteCount = 256
	removedProviderSlotByteCount    ByteCount = 64
	cooloffMapBaseByteCount         ByteCount = 512
	cooloffSlotByteCount            ByteCount = 120
	cooloffKeyByteCount             ByteCount = 160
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

// Hands each record the window's ledger. Called by the constructor, before
// the window's goroutines start.
func (self *multiClientWindow) initRecordMemory() {
	if self.settings == nil {
		return
	}
	budget := self.settings.FlowMemoryBudget
	self.removedProviders.memory.budget = budget
	self.cooloff.memory.budget = budget
}

// Gives back all the window's records count, and ends their counts: the
// window closed, and a record changed after counts nothing. Idempotent.
func (self *multiClientWindow) endRecordMemory() {
	self.removedProviders.endMemory()
	self.cooloff.endMemory()
}

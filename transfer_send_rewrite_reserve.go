// A send sequence's standing reservation for rewriting one retained Pack.
//
// A retained Pack is charged what it holds (sendItem.heldMemoryByteCount): its
// wire root and its owner. Its admission asks for more (retainedMemoryByteCount):
// two more roots of the largest wire it could become, a head with its full
// contract, for the decode and re-encode of a rewrite, and that root's class
// for the rewritten wire. A rewrite is a head promoted after cumulative
// progress, or a compact head whose contract the receiver lost (setHead), and
// the sequence's loop rewrites one Pack at a time. So once a Pack's wire is
// built, the part of its admission a rewrite needs moves to this reserve, up
// to the largest such need of the Packs it holds, and the rest goes back to
// the budget. Before, every unacknowledged Pack kept all of it: on the iOS
// settings 14372 B for a 1400-B ip packet that holds 2.9 KB, so 208 such
// Packs filled the 2.57-MiB resend budget (sdk
// memory_bound_scratch_transfer_test.go, 2026-12-17).
//
// A rewrite into a larger root class reserves the difference from the budget,
// and when the budget is full the reserve lends it (reserveFrameRewrite), so a
// full budget never fails a head rewrite, which ends the sequence, any more
// than when each Pack kept its own. It lends to the sequence's head alone
// (setHead). It covers one Pack's rewrite, and a Pack behind the head would
// keep what it borrowed past the head's own rewrite. Our receivers ask for a
// lost contract only for a head; a request for a Pack behind it takes what the
// budget has free, or is refused. The lent bytes come back to the reserve when
// the rewritten Pack is released (SendSequence.returnSendItem). The reserve
// drains when the last Pack it counts is released, and at the sequence's end;
// bytes still lent then go back to the budget with their Packs.
//
// Safe for concurrent use: the sequence's loop fills, lends and drains it, and
// a Pack's release may return its lend on another goroutine.
package connect

import (
	"slices"
	"sync"
	"sync/atomic"
)

type sendRewriteReserve struct {
	budget    *TransferMemoryBudget
	stateLock sync.Mutex
	// held in the budget and free to lend; atomic for the teardown's check,
	// written under stateLock
	reservedByteCount atomic.Int64
	// lent to rewritten Packs, which hold it in their charges until each is
	// released
	lentByteCount ByteCount
	// what the reserve keeps, free and lent: the largest rewrite need of a
	// Pack settled since it last drained
	targetByteCount ByteCount
	// the settled Packs not yet released; the reserve drains when none is left
	itemCount int
	// the rewritten Packs holding lent bytes: the sequence's head
	lends []sendRewriteLend
	// len(lends), for release's check without the lock
	lendCount atomic.Int32
}

type sendRewriteLend struct {
	item      *sendItem
	byteCount ByteCount
}

func newSendRewriteReserve(budget *TransferMemoryBudget) *sendRewriteReserve {
	return &sendRewriteReserve{budget: budget}
}

// Counts item, a Pack just settled, and takes up to byteCount of its
// reservation, bytes the caller already holds in the budget, for a rewrite
// whose need is byteCount. Returns how many it took; the caller releases or
// keeps the rest.
func (self *sendRewriteReserve) fill(item *sendItem, byteCount ByteCount) ByteCount {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	item.rewriteSettled = true
	self.itemCount += 1
	self.targetByteCount = max(self.targetByteCount, byteCount)
	held := ByteCount(self.reservedByteCount.Load()) + self.lentByteCount
	taken := min(max(0, byteCount), max(0, self.targetByteCount-held))
	self.reservedByteCount.Add(int64(taken))
	return taken
}

// Lends byteCount of the reserve to item, a rewrite's growth the budget could
// not pay: the bytes move from the reserve's reservation to the item's
// charge. Reports whether the reserve had them free.
func (self *sendRewriteReserve) lend(item *sendItem, byteCount ByteCount) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if ByteCount(self.reservedByteCount.Load()) < byteCount {
		return false
	}
	self.reservedByteCount.Add(-int64(byteCount))
	self.lentByteCount += byteCount
	index := slices.IndexFunc(self.lends, func(l sendRewriteLend) bool { return l.item == item })
	if index < 0 {
		self.lends = append(self.lends, sendRewriteLend{item: item})
		index = len(self.lends) - 1
		self.lendCount.Store(int32(len(self.lends)))
	}
	self.lends[index].byteCount += byteCount
	item.queueByteCount += byteCount
	return true
}

// Called before item releases its reservation. What it was lent leaves its
// charge for the reserve's, or for the budget past what the reserve keeps.
// The release of the last settled Pack drains the reserve.
func (self *sendRewriteReserve) release(item *sendItem) {
	if !item.rewriteSettled && self.lendCount.Load() == 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if index := slices.IndexFunc(self.lends, func(l sendRewriteLend) bool { return l.item == item }); 0 <= index {
		byteCount := self.lends[index].byteCount
		self.lends = slices.Delete(self.lends, index, index+1)
		self.lendCount.Store(int32(len(self.lends)))
		self.lentByteCount -= byteCount
		item.queueByteCount -= byteCount
		held := ByteCount(self.reservedByteCount.Load()) + self.lentByteCount
		kept := min(byteCount, max(0, self.targetByteCount-held))
		self.reservedByteCount.Add(int64(kept))
		if kept < byteCount {
			self.budget.Release(byteCount - kept)
		}
	}
	if item.rewriteSettled {
		item.rewriteSettled = false
		self.itemCount -= 1
		if self.itemCount <= 0 {
			self.itemCount = 0
			self.drainWithLock()
		}
	}
}

// Releases what the reserve holds free, and keeps nothing more until a Pack
// is settled again. A lend still out goes back to the budget with its Pack.
func (self *sendRewriteReserve) drain() {
	if self.reservedByteCount.Load() == 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.drainWithLock()
}

func (self *sendRewriteReserve) drainWithLock() {
	self.targetByteCount = 0
	if free := ByteCount(self.reservedByteCount.Load()); 0 < free {
		self.reservedByteCount.Store(0)
		self.budget.Release(free)
	}
}

// What the reserve holds free in its budget.
func (self *sendRewriteReserve) ReservedByteCount() ByteCount {
	return ByteCount(self.reservedByteCount.Load())
}

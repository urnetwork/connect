package connect

// Whose ledger counts the API work a strategy has in flight when its ledger's
// owner leaves (SetResponseBodyBudget, ReleaseResponseBodyBudget; owner
// 2026-12-19: count all, limit the big).
//
// A strategy outlives the owners of its ledger: a network space's strategy
// carries the requests of the space's api and of each device the space opens,
// one after another, and the ledger is the open device's. A request in flight
// as its device closes can go on, because it is not the device's (the api's
// calls, a sign out, a token refresh) or because the platform needs it (a
// contract's close, a window client's removal), and one on a dark route goes
// on to its timeout. What it holds is real memory until it ends. But it was
// held in the ledger of the device that was open as it began, so a closed
// device kept counting it for 15 s or more, 64 to 112 KiB a request with its
// copies and 176 KiB more for each connection they still dialed, and the
// device opened after it, whose budget the memory really takes, counted
// nothing.
//
// So what a strategy's API work holds is the strategy's, in claims
// (apiLedgerClaim), and its claims follow the strategy's ledger: as an owner
// leaves, or another takes over, each claim moves to the strategy's next
// share, all of it before SetResponseBodyBudget or ReleaseResponseBodyBudget
// returns. With no next owner they move to a share of the process's unowned
// ledger (UnownedApiMemoryByteCount), where what the strategy begins
// meanwhile is counted too, and the next owner takes them all from there. So
// a byte is always counted in one ledger, and never in one whose owner left.
//
// A move never waits and never fails:
//   - What small work counts is counted in the next share.
//   - What large work reserved is reserved in the next share when it fits,
//     and otherwise counted there: the work runs already, and its memory is
//     real whether the next owner has the room or not.
//   - A request takes its slot of the next share's concurrency limit, past the
//     limit when it is full, so the next owner's requests wait for it to end.
//   - A wait for a slot or for room of the share that left goes on in the
//     next share, behind what waits there.
//
// The exits' setups keep the room they were admitted to: they are the owner's
// own work, and end with it.
//
// A strategy that never had an owner's ledger counts nothing, as before.

import (
	"context"
	"math"
	"sync"
)

// The API work of the process's strategies that had an owner's ledger and
// have none now. Admits everything: it only counts.
var processUnownedApiLedger = NewTransferMemoryBudget(math.MaxInt64)

// UnownedApiMemoryByteCount is what the API work in flight on the process's
// strategies holds while their ledgers have no owner, such as between a
// device's close and the next one's start: requests that outlive the device
// that was open as they began. The next owner's ledger takes it over
// (SetResponseBodyBudget).
func UnownedApiMemoryByteCount() ByteCount {
	return processUnownedApiLedger.HeldByteCount()
}

// CountApiMemory counts byteCount of API work that runs beside the strategy's
// requests and outlives the owner of the ledger it was in, such as the post of
// a log upload whose device closed: in the strategy's API share, and from there
// wherever the strategy's own work goes as the ledger's owner leaves (see the
// file header). Never refused or waited for (TransferMemoryBudget.Count).
// Returns the uncount, which may be called more than once. A strategy that
// never had an owner's ledger counts nothing.
func (self *ClientStrategy) CountApiMemory(byteCount ByteCount) (uncount func()) {
	share := self.responseBodyBudget.Load()
	if share == nil || byteCount <= 0 {
		return func() {}
	}
	claim := share.newClaim()
	claim.count(byteCount)
	return sync.OnceFunc(func() {
		claim.uncount(byteCount)
	})
}

// The share of a strategy whose ledger's owner left, until the next one: it
// counts what the strategy's API work holds, and nothing waits in it.
func newUnownedResponseBodyLedgerShare() *responseBodyLedgerShare {
	return newResponseBodyLedgerShare(
		nil,
		NewTransferMemoryBudgetWithParent(math.MaxInt64, processUnownedApiLedger),
		math.MaxInt64,
	)
}

// Whether the share is an owner's, whose ledger bounds what the strategy's API
// work holds; false for none, and between owners.
func (self *responseBodyLedgerShare) owned() bool {
	return self != nil && self.owner != nil
}

// The share that took over from this one, nil while it is the strategy's.
func (self *responseBodyLedgerShare) successor() *responseBodyLedgerShare {
	self.claimLock.Lock()
	defer self.claimLock.Unlock()
	return self.next
}

// Records a claim that holds something in the share, for the handover. False
// once the share has handed over: the claim moves on itself.
func (self *responseBodyLedgerShare) register(claim *apiLedgerClaim) bool {
	self.claimLock.Lock()
	defer self.claimLock.Unlock()
	if self.next != nil {
		return false
	}
	if self.claims == nil {
		self.claims = map[*apiLedgerClaim]bool{}
	}
	self.claims[claim] = true
	return true
}

func (self *responseBodyLedgerShare) unregister(claim *apiLedgerClaim) {
	self.claimLock.Lock()
	defer self.claimLock.Unlock()
	delete(self.claims, claim)
}

// Moves everything the strategy's API work holds in the share to next, the
// share that has replaced it on the strategy (see the file header). The share
// admits nothing from here on.
func (self *responseBodyLedgerShare) handOver(next *responseBodyLedgerShare) {
	claims := func() map[*apiLedgerClaim]bool {
		self.claimLock.Lock()
		defer self.claimLock.Unlock()
		// before the first claim gives back room here, so the room goes to
		// no wait: the waits go on in next
		self.share.SetTotalByteCount(0)
		self.requestSlots.SetTotalByteCount(0)
		self.next = next
		claims := self.claims
		self.claims = nil
		return claims
	}()
	for claim := range claims {
		claim.settle()
	}
	// the waits go on in next behind what moved there
	close(self.left)
}

// What one piece of a strategy's API work holds in the strategy's share: a
// request with its copies, an operation, a connection's handshake or an
// answer's read. Every take and give back goes to the strategy's current
// share, also after a handover. Safe for concurrent use.
//
// Lock order: the claim's stateLock, then a share's claimLock, then a budget's
// own locks.
type apiLedgerClaim struct {
	stateLock sync.Mutex
	// where the claim holds what it holds
	share *responseBodyLedgerShare
	// what small work counts
	countedByteCount ByteCount
	// what large work reserved, and what it reserved in a share that left and
	// the next had no room for, which is counted
	reservedByteCount ByteCount
	carriedByteCount  ByteCount
	// slots of the requests' concurrency limit
	slotCount ByteCount
}

// A claim that holds nothing yet, on the strategy whose share this is or was.
func (self *responseBodyLedgerShare) newClaim() *apiLedgerClaim {
	return &apiLedgerClaim{share: self}
}

// Moves the claim to its strategy's current share.
func (self *apiLedgerClaim) settle() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.settleWithLock()
}

func (self *apiLedgerClaim) settleWithLock() {
	for next := self.share.successor(); next != nil; next = self.share.successor() {
		self.moveWithLock(next)
	}
}

// Moves what the claim holds to next, taken there before it is given back
// here.
func (self *apiLedgerClaim) moveWithLock(next *responseBodyLedgerShare) {
	previous := self.share
	self.share = next
	if !self.holdsWithLock() {
		return
	}
	// false when next has left as well, and the caller moves the claim on
	next.register(self)
	if 0 < self.countedByteCount {
		next.share.Count(self.countedByteCount)
		previous.share.Uncount(self.countedByteCount)
	}
	self.reservedByteCount, self.carriedByteCount = previous.moveLarge(next, self.reservedByteCount, self.carriedByteCount)
	if 0 < self.slotCount {
		next.requestSlots.Reserve(self.slotCount)
		previous.requestSlots.Release(self.slotCount)
	}
}

// Moves what large work holds in the share to next: reserved there when it
// fits, and otherwise counted, carried over. Returns what it holds in next.
func (self *responseBodyLedgerShare) moveLarge(next *responseBodyLedgerShare, reservedByteCount ByteCount, carriedByteCount ByteCount) (nextReservedByteCount ByteCount, nextCarriedByteCount ByteCount) {
	largeByteCount := reservedByteCount + carriedByteCount
	if largeByteCount <= 0 {
		return 0, 0
	}
	if carriedByteCount <= 0 && self.share.tryMoveReservation(next.share, reservedByteCount) {
		// two shares of one ledger, which holds it throughout
		return reservedByteCount, 0
	}
	if next.share.TryReserve(largeByteCount) {
		nextReservedByteCount = largeByteCount
	} else {
		next.share.Count(largeByteCount)
		nextCarriedByteCount = largeByteCount
	}
	if 0 < reservedByteCount {
		self.share.Release(reservedByteCount)
	}
	self.share.Uncount(carriedByteCount)
	return nextReservedByteCount, nextCarriedByteCount
}

func (self *apiLedgerClaim) holdsWithLock() bool {
	return 0 < self.countedByteCount || 0 < self.reservedByteCount || 0 < self.carriedByteCount || 0 < self.slotCount
}

// The claim took something in its share: the share's handover moves it, or it
// moves now when that has begun.
func (self *apiLedgerClaim) tookWithLock() {
	if !self.share.register(self) {
		self.settleWithLock()
	}
}

// The claim gave something back.
func (self *apiLedgerClaim) gaveBackWithLock() {
	if !self.holdsWithLock() {
		self.share.unregister(self)
	}
}

// The strategy's current share, where the claim holds what it holds.
func (self *apiLedgerClaim) currentShare() *responseBodyLedgerShare {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.settleWithLock()
	return self.share
}

// Counts byteCount of small work (TransferMemoryBudget.Count).
func (self *apiLedgerClaim) count(byteCount ByteCount) {
	if byteCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.settleWithLock()
	self.share.share.Count(byteCount)
	self.countedByteCount += byteCount
	self.tookWithLock()
}

// Gives back byteCount that count counted.
func (self *apiLedgerClaim) uncount(byteCount ByteCount) {
	if byteCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.share.share.Uncount(byteCount)
	self.countedByteCount -= byteCount
	self.gaveBackWithLock()
}

// Reserves byteCount when the share grants it at once.
func (self *apiLedgerClaim) tryReserve(byteCount ByteCount) bool {
	return self.tryReserveOf(func(*TransferMemoryBudget) ByteCount {
		return byteCount
	})
}

// Reserves what byteCountOf says of the share, when the share grants it at
// once.
func (self *apiLedgerClaim) tryReserveOf(byteCountOf func(budget *TransferMemoryBudget) ByteCount) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for {
		self.settleWithLock()
		byteCount := byteCountOf(self.share.share)
		if self.share.successor() != nil {
			// what a share that left says of itself is nothing: the next one
			// answers
			continue
		}
		if self.share.share.TryReserve(byteCount) {
			if 0 < byteCount {
				self.reservedByteCount += byteCount
				self.tookWithLock()
			}
			return true
		}
		if self.share.successor() == nil {
			return false
		}
	}
}

// Reserves byteCount, at most the share's total, waiting in arrival order
// while the share is full, holding nothing more while it waits. False when ctx
// ended first.
func (self *apiLedgerClaim) reserveInOrder(ctx context.Context, byteCount ByteCount) bool {
	for {
		share := self.currentShare()
		reserveByteCount := min(byteCount, max(0, share.share.TotalByteCount()))
		if share.successor() != nil {
			// it left, and its total with it
			continue
		}
		reserved, waiter := share.share.tryReserveOrQueue(reserveByteCount)
		if !reserved {
			if waiter == nil {
				return false
			}
			select {
			case <-waiter.ready:
			case <-share.left:
				// waits on in the next share
				waiter.abandon()
				continue
			case <-ctx.Done():
				waiter.abandon()
				return false
			}
		}
		self.takeReserved(share, reserveByteCount)
		return true
	}
}

// Takes byteCount that was reserved in share into the claim, moved when the
// share left meanwhile.
func (self *apiLedgerClaim) takeReserved(share *responseBodyLedgerShare, byteCount ByteCount) {
	if byteCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.settleWithLock()
	carriedByteCount := ByteCount(0)
	if self.share != share {
		byteCount, carriedByteCount = share.moveLarge(self.share, byteCount, 0)
	}
	self.reservedByteCount += byteCount
	self.carriedByteCount += carriedByteCount
	self.tookWithLock()
}

// What the share has free (TransferMemoryBudget.Available).
func (self *apiLedgerClaim) available() ByteCount {
	return self.currentShare().share.Available()
}

// What large work reserved, or carried over from a share that left.
func (self *apiLedgerClaim) largeByteCount() ByteCount {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.reservedByteCount + self.carriedByteCount
}

// Gives back everything large work holds. May be called more than once.
func (self *apiLedgerClaim) releaseReserved() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	reservedByteCount, carriedByteCount := self.reservedByteCount, self.carriedByteCount
	self.reservedByteCount, self.carriedByteCount = 0, 0
	if 0 < reservedByteCount {
		self.share.share.Release(reservedByteCount)
	}
	self.share.share.Uncount(carriedByteCount)
	self.gaveBackWithLock()
}

// Takes the slot reserved in share's requestSlots into the claim.
func (self *apiLedgerClaim) takeSlot(share *responseBodyLedgerShare) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.settleWithLock()
	if self.share != share {
		self.share.requestSlots.Reserve(1)
		share.requestSlots.Release(1)
	}
	self.slotCount += 1
	self.tookWithLock()
}

// Gives back the claim's slot.
func (self *apiLedgerClaim) releaseSlot() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.slotCount <= 0 {
		return
	}
	self.slotCount -= 1
	self.share.requestSlots.Release(1)
	self.gaveBackWithLock()
}

// The claim holds the only slot taken in its share.
func (self *apiLedgerClaim) aloneInSlots() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return 0 < self.slotCount && self.share.requestSlots.UsedByteCount() <= self.slotCount
}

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
// on to its timeout. What it holds is real memory until it ends. Held in the
// ledger of the device that was open as it began, it kept a closed device
// counting for 15 s or more, 64 to 112 KiB a request with its copies and 176
// KiB more for each connection they still dialed, and the device opened after
// it, whose budget the memory really takes, counted nothing.
//
// So the bytes of a strategy's API work are the strategy's (apiLedger): three
// totals, all of them in the strategy's current share, while each piece of the
// work remembers only how much of them is its own. As an owner leaves, or
// another takes over, the totals move to the next share in one step. With no
// next owner that is a share of the process's unowned ledger
// (UnownedApiMemoryByteCount), where what the strategy begins meanwhile is
// counted too, and from which the next owner takes it. So a byte is always
// counted in one ledger, and not in one whose owner left.
//
// The unowned share is as large as the one it follows, so the answers go on
// within the room they had: those that wait, for their first bytes or to grow,
// go on waiting. A close is where many can wait, and the next device takes
// over whatever they were let to hold.
//
// The step never waits and never fails: of what large work reserved, the next
// share reserves what it has room for and counts the rest, carried over, since
// the work runs already and its memory is real whether the next owner has the
// room or not. So while bytes are carried the share is full, and owners of
// different sizes in turn do not add to what is held. What large work gives
// back comes off the carried bytes first, so the memory held past the share's
// admission goes as soon as anything ends. The next owner pays for that: while
// bytes are carried its own reads wait for room, until the earlier ones have
// ended, at the latest with their requests' timeout.
//
// Only bytes move. A request's slot of the concurrency limit and an exit
// setup's room, which bound how much runs and count no memory, stay in the
// share they were taken in, and so do the waits for them, in their order: the
// requests of an owner that left go on under its limit, and take no slot or
// setup's room of the next owner's. Two limits' requests can be in flight for a
// while, all of them counted. The places of the requests with large answers
// (net_http_answer_places.go) are the strategy's instead, for they bound what
// stops on connections the next owner can use too: those that wait for one go on
// waiting, in their order and before the next owner's, as many at a time as the
// current share allows. The answers of both share the next owner's room,
// though, and its answers can wait for stalled ones of the owner that left
// until those end, at the latest with their requests' timeout: the room bounds
// what is held, whoever began it. An answer waiting for its room holds nothing
// yet, and would wait in a ledger that is not its strategy's any more: it asks
// again in the next share.
//
// A strategy that never had an owner's ledger counts nothing.

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
)

// The bytes of a strategy's API work: requests and their copies, operations,
// connections' handshakes and answers' reads. One for a strategy's life; the
// zero value is a strategy that has had no owner's ledger, on which nothing
// may be taken. Safe for concurrent use.
//
// The stateLock covers the share and the totals together, so whatever takes or
// gives back does so in the share that has the totals. A budget's own locks
// are taken within it, and no budget calls back.
type apiLedger struct {
	// written under the stateLock
	share atomic.Pointer[responseBodyLedgerShare]

	stateLock sync.Mutex
	// what small work counts
	countedByteCount ByteCount
	// what large work reserved, and what it reserved in a share that left and
	// the next had no room for, which is counted
	reservedByteCount ByteCount
	carriedByteCount  ByteCount

	// the places of the requests whose answers may be large
	// (net_http_answer_places.go): set before the first share, and as many as
	// the current share's reads that can stop unread
	answerPlaces *TransferMemoryBudget

	// The overflow turn of the strategy's reads: holds one token while a read
	// of unknown length holds capacity past what the share grants. Made before
	// the first share, and the same one in every share after it, so the bytes
	// past the share are one answer's at most, whoever owns the ledger.
	overflowTurn chan struct{}
}

// The strategy's current share, nil before its first owner's ledger.
func (self *apiLedger) Load() *responseBodyLedgerShare {
	return self.share.Load()
}

// Makes next the strategy's share, with everything the strategy's API work
// holds and answerPlaceCount places for the requests whose answers may be large
// (responseBodyWaitingReadCount), and returns the share it replaced. With
// onlyFrom, only when that is the current share's owner; false otherwise, with
// nothing changed.
//
// As it returns the replaced share holds none of the work. With answers waiting
// in it, it can still show the room of some for a few milliseconds, with no
// memory behind it: what the handover gives back there is granted to them, and
// each returns its grant as its goroutine runs (reserveInOrder).
func (self *apiLedger) handOver(next *responseBodyLedgerShare, answerPlaceCount int64, onlyFrom *TransferMemoryBudget) (previous *responseBodyLedgerShare, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	previous = self.share.Load()
	if onlyFrom != nil && (!previous.owned() || previous.owner != onlyFrom) {
		return nil, false
	}
	if self.overflowTurn == nil {
		self.overflowTurn = make(chan struct{}, 1)
	}
	if self.answerPlaces == nil {
		self.answerPlaces = NewTransferMemoryBudget(ByteCount(answerPlaceCount))
	} else {
		self.answerPlaces.SetTotalByteCount(ByteCount(answerPlaceCount))
	}
	self.share.Store(next)
	if previous == nil {
		return nil, true
	}
	// taken in the next share before it goes back in the one that leaves, so
	// the work is always counted
	reservedByteCount, carriedByteCount := self.reservedByteCount, self.carriedByteCount
	largeByteCount := reservedByteCount + carriedByteCount
	next.share.Count(self.countedByteCount)
	self.reservedByteCount = min(largeByteCount, max(0, next.share.Available()))
	if !next.share.TryReserve(self.reservedByteCount) {
		// other work of the next owner's ledger took the room
		self.reservedByteCount = 0
	}
	self.carriedByteCount = largeByteCount - self.reservedByteCount
	next.share.Count(self.carriedByteCount)
	previous.share.Uncount(self.countedByteCount + carriedByteCount)
	previous.share.Release(reservedByteCount)
	close(previous.left)
	return previous, true
}

// Counts byteCount of small work (TransferMemoryBudget.Count).
func (self *apiLedger) count(byteCount ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.countedByteCount += byteCount
	self.share.Load().share.Count(byteCount)
}

// Gives back byteCount that count counted.
func (self *apiLedger) uncount(byteCount ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.countedByteCount -= byteCount
	self.share.Load().share.Uncount(byteCount)
}

// Reserves byteCount of large work when the share grants it at once.
func (self *apiLedger) tryReserve(byteCount ByteCount) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.tryReserveWithLock(byteCount)
}

func (self *apiLedger) tryReserveWithLock(byteCount ByteCount) bool {
	if !self.share.Load().share.TryReserve(byteCount) {
		return false
	}
	self.reservedByteCount += byteCount
	return true
}

// Reserves byteCount, or the whole share when it is smaller, when the share
// grants it at once. Returns what it reserved.
func (self *apiLedger) tryReserveWithinShare(byteCount ByteCount) (reservedByteCount ByteCount, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	byteCount = min(max(0, byteCount), max(0, self.share.Load().share.TotalByteCount()))
	if !self.tryReserveWithLock(byteCount) {
		return 0, false
	}
	return byteCount, true
}

// Reserves what the share has free now of byteCount. Returns what it reserved,
// and byteCount, or the whole share when it is smaller: what the caller is to
// reserve in all.
func (self *apiLedger) reserveAvailable(byteCount ByteCount) (reservedByteCount ByteCount, withinShareByteCount ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	share := self.share.Load().share
	byteCount = min(byteCount, max(0, share.TotalByteCount()))
	availableByteCount := min(byteCount, max(0, share.Available()))
	if !self.tryReserveWithLock(availableByteCount) {
		return 0, byteCount
	}
	return availableByteCount, byteCount
}

// Reserves byteCount of large work, or the whole share when it is smaller,
// waiting in arrival order while the share is full, holding nothing while it
// waits. A wait whose share left asks again in the next one. Returns what it
// reserved; false when ctx ended first, with nothing reserved.
func (self *apiLedger) reserveInOrder(ctx context.Context, byteCount ByteCount) (reservedByteCount ByteCount, ok bool) {
	for {
		share, askedByteCount, reserved, waiter := func() (*responseBodyLedgerShare, ByteCount, bool, *transferMemoryReserveWaiter) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			share := self.share.Load()
			askedByteCount := min(byteCount, max(0, share.share.TotalByteCount()))
			reserved, waiter := share.share.tryReserveOrQueue(askedByteCount)
			if reserved {
				self.reservedByteCount += askedByteCount
			}
			return share, askedByteCount, reserved, waiter
		}()
		if reserved {
			return askedByteCount, true
		}
		if waiter == nil {
			return 0, false
		}
		select {
		case <-waiter.ready:
			if self.takeGranted(share, askedByteCount) {
				return askedByteCount, true
			}
		case <-share.left:
			waiter.abandon()
		case <-ctx.Done():
			waiter.abandon()
			return 0, false
		}
	}
}

// Takes byteCount that a wait was granted in share into the totals. False when
// share left meanwhile, with the grant given back.
func (self *apiLedger) takeGranted(share *responseBodyLedgerShare, byteCount ByteCount) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.share.Load() != share {
		share.share.Release(byteCount)
		return false
	}
	self.reservedByteCount += byteCount
	return true
}

// Gives back byteCount that large work reserved, what was carried over first.
func (self *apiLedger) release(byteCount ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	carriedByteCount := min(byteCount, self.carriedByteCount)
	self.carriedByteCount -= carriedByteCount
	self.reservedByteCount -= byteCount - carriedByteCount
	share := self.share.Load().share
	share.Uncount(carriedByteCount)
	share.Release(byteCount - carriedByteCount)
}

// The API work of the process's strategies that had an owner's ledger and
// have none now. Admits everything: it only counts, and each strategy's share
// of it bounds that strategy's (newUnownedResponseBodyLedgerShare).
var processUnownedApiLedger = NewTransferMemoryBudget(math.MaxInt64)

// UnownedApiMemoryByteCount is what the API work in flight on the process's
// strategies holds while their ledgers have no owner, such as between a
// device's close and the next one's start: requests that outlive the device
// that was open as they began. The next owner's ledger takes it over
// (SetResponseBodyBudget).
func UnownedApiMemoryByteCount() ByteCount {
	return processUnownedApiLedger.HeldByteCount()
}

// The share of a strategy whose ledger's owner left, until the next one: of
// totalByteCount, the left one's, for the answers. The requests that begin in
// it have no concurrency limit and the exits' setups no room to wait for, as a
// strategy without an owner's ledger has none.
func newUnownedResponseBodyLedgerShare(totalByteCount ByteCount) *responseBodyLedgerShare {
	share := NewTransferMemoryBudgetWithParent(totalByteCount, processUnownedApiLedger)
	next := newResponseBodyLedgerShare(nil, share, math.MaxInt64)
	next.setupRoom = NewTransferMemoryBudget(math.MaxInt64)
	return next
}

// CountApiMemory counts byteCount of API work that runs beside the strategy's
// requests and outlives the owner of the ledger it was in, such as the post of
// a log upload whose device closed: in the strategy's API share, and from there
// wherever the strategy's own work goes as the ledger's owner leaves (see the
// file header). Never refused or waited for (TransferMemoryBudget.Count).
// Returns the uncount, which may be called more than once. A strategy that
// never had an owner's ledger counts nothing.
func (self *ClientStrategy) CountApiMemory(byteCount ByteCount) (uncount func()) {
	if self.responseBodyBudget.Load() == nil || byteCount <= 0 {
		return func() {}
	}
	self.responseBodyBudget.count(byteCount)
	return sync.OnceFunc(func() {
		self.responseBodyBudget.uncount(byteCount)
	})
}

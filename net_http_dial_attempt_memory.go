package connect

// The memory of a dial's parallel attempts (owner 2026-12-15).
//
// A platform transport reserves one attempt's handshake memory from its
// owner's dial ledger before it dials (transport_dial_memory.go). The strategy
// makes the dial with several attempts: a parallel block of its dialers
// (parallelEvalWithRouteHedge; for h1 paced to one and a spare,
// net_http_dial_spare.go), a copy beside a silent route, and a last resort
// beside them. Each is a tcp connection, a tls handshake with the hybrid key
// share and an upgrade, and the one reservation covered only one of them.
//
// So every attempt of a dial whose context carries the dial's memory
// (withDialAttemptMemory) holds one attempt's memory while it dials:
//   - an attempt takes the dial's own reservation when no other attempt holds
//     it;
//   - otherwise it reserves its own from the ledger, waiting in order while
//     the ledger is full, holding nothing. It is never dropped;
//   - a waiting attempt takes the dial's own reservation as soon as the
//     attempt holding it ends, giving up its place in the ledger's line.
//
// An attempt that can take its memory at its tls handshake
// (clientDialer.takesMemoryAtHandshake) does so, unless another attempt has the dial's
// own reservation. It needs none before its tcp connection stands, and where no tcp dial
// is answered it would hold what the dials of h3 and of an extender can use. So an h1
// dial starts without its reservation (newLateDialAttemptMemory), and the first attempt
// that needs memory reserves it as the dial's own. An attempt does not wait at its
// handshake, where the wait would count against the timeouts of the attempt and of the
// platform. The attempt fails when the ledger has no room for it, and when the dial has no
// reservation at all the dial ends (isRefused): the next one has its reservation before it
// starts, as every other dial.
//
// An attempt that makes a second tls handshake (net_ech.go dialTls: the edge
// rejected its ECH config) reserves the second handshake's extra
// (H1DialRetryMemoryByteCount) before it starts, through the attempt's hold
// in its context (dialAttemptHoldFrom): at once when the extra fits, and
// otherwise it gives what it holds back to the ledger, the dial's own
// reservation too, which no attempt of the dial takes after that, and waits
// in the ledger's line for its memory and the extra together, holding
// nothing, as a waiting attempt does. Its first handshake's connection is
// closed by then, so it holds nothing live while it waits. It holds the extra
// until it ends. The two together are more than an API share of half the
// ledger leaves a dial, so it waits in turn (tryReserveOrQueueInTurn): no later
// request passes it, such as the answers the share reads, which would take
// its room as fast as they freed it.
//
// Over the owner's memory backstop's line (memory_backstop.go) the dials go one
// at a time (transport_dial_memory.go), and so do a dial's attempts beside
// another dial that started under the line: each waits for the dial's own
// reservation, and a second handshake gives back what it holds and waits for
// its turn, until the dial is the only one in the ledger or a reading is
// under the line. The only dial races its attempts as it would under the
// line, as an API request that is alone races its copies
// (net_http_api_memory.go): one whose attempt went to a dark route is
// answered by another, rather than holding every other dial's turn until its
// timeout.
//
// An attempt holds its memory until its dial ends, connected or not: the
// connection the dial keeps is the carrier's claim from then. A holder of
// the dial's own reservation dials on, bounded by its own timeouts, so every
// dial's waiting attempts move once it ends, and the ledger cannot deadlock:
// no attempt waits while it holds memory, nor does a second handshake. The
// dial's own reservation goes back to the ledger when the dial has returned
// and no attempt holds it; a last resort that runs past the dial's return
// keeps it until it ends.
//
// A dial without the context value (every strategy request but a platform
// transport's dial with a ledger) reserves nothing, as before, and neither
// does its second handshake.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// The ledger had no room for an attempt's memory at its handshake, which says nothing
// about the network.
var errDialMemoryBudget = errors.New("dial memory budget is full")

type dialAttemptMemoryKey struct{}

type dialAttemptHoldKey struct{}

// One dial's attempt memory: the dial's own reservation, which its attempts
// take in turn, and the ledger they reserve beyond it from. Safe for
// concurrent use.
type dialAttemptMemory struct {
	budget    *TransferMemoryBudget
	byteCount ByteCount
	// what an attempt reserves beyond byteCount before a second handshake
	retryByteCount ByteCount
	// the owner's memory backstop, over whose line the attempts go one at a
	// time beside another dial; nil for none
	backstop *MemoryBackstop
	// the dial is one that nobody is to wait for: an attempt beyond the first
	// takes only what the ledger has to spare (tryReserveSpare), or waits for the
	// dial's own reservation. Set before the dial starts.
	spare bool
	// Nil outside package tests. Called each time an attempt waits for the
	// ledger, right before it waits.
	waitForTest func()
	// what the dial holds in the ledger, its own reservation and its
	// attempts': raised after a reservation and lowered before a release, so
	// it never reads more than the ledger holds for the dial
	heldByteCount atomic.Int64

	stateLock sync.Mutex
	// an attempt holds the dial's own reservation
	ownHeld bool
	// the dial returned: the own reservation is given back once free, and no
	// attempt takes it any more
	dialEnded bool
	// the own reservation went back to the ledger: at the dial's end, or
	// given back by an attempt that waits for its second handshake
	ownReleased bool
	// the dial has not reserved its own yet: the first attempt that needs memory does
	late bool
	// the ledger had no room for that
	refused bool
	// closed and replaced when the own reservation becomes free; nil once the
	// dial has ended
	ownFree chan struct{}
}

// The attempt memory of a dial that has already reserved byteCount from
// budget, its own reservation, which this now owns. An attempt's second
// handshake reserves retryByteCount more. Nil without a budget.
func newDialAttemptMemory(budget *TransferMemoryBudget, byteCount ByteCount, retryByteCount ByteCount) *dialAttemptMemory {
	if budget == nil {
		return nil
	}
	memory := &dialAttemptMemory{
		budget:         budget,
		byteCount:      byteCount,
		retryByteCount: retryByteCount,
		ownFree:        make(chan struct{}),
	}
	memory.heldByteCount.Store(int64(byteCount))
	return memory
}

// The attempt memory of a dial that has reserved nothing: its first attempt that needs
// memory reserves the dial's own.
func newLateDialAttemptMemory(budget *TransferMemoryBudget, byteCount ByteCount, retryByteCount ByteCount) *dialAttemptMemory {
	memory := newDialAttemptMemory(budget, byteCount, retryByteCount)
	if memory != nil {
		memory.late, memory.ownReleased = true, true
		memory.heldByteCount.Store(0)
	}
	return memory
}

// Whether the dial is over because the ledger had no room for its reservation. The
// next one waits for it before it starts.
func (self *dialAttemptMemory) isRefused() bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refused
}

// Runs an attempt of the dialer, which takes its memory before it starts, or at its tls
// handshake (startDialHandshake) while no other attempt has the dial's own.
func (self *dialAttemptMemory) eval(ctx context.Context, dialer *clientDialer, eval func(ctx context.Context, dialer *clientDialer) *evalResult) *evalResult {
	if self == nil {
		return eval(ctx, dialer)
	}
	takesNow := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.late || dialer.takesMemoryAtHandshake && !self.ownHeld && !self.ownReleased && !self.spare
	}()
	hold := &dialAttemptHold{memory: self}
	attemptCtx, release := context.WithValue(ctx, dialAttemptHoldKey{}, hold), hold.release
	if !takesNow {
		var ok bool
		if attemptCtx, release, ok = self.acquire(ctx); !ok {
			return nil
		}
	} else if !dialer.takesMemoryAtHandshake && !hold.takeNow() {
		return &evalResult{err: errDialMemoryBudget, terminal: self.isRefused()}
	}
	defer release()
	return eval(attemptCtx, dialer)
}

// Whether the memory that an attempt just reserved is the dial's own from now: it is for
// the first attempt of a late dial.
func (self *dialAttemptMemory) takesAsOwn() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.late || self.dialEnded {
		return false
	}
	self.late, self.ownReleased, self.ownHeld = false, false, true
	return true
}

// Reserves one attempt's memory if there is room now: the dial's own, or one more.
func (self *dialAttemptMemory) reserveNow() (own bool, reserved bool) {
	tookOwn := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.ownHeld || self.ownReleased || self.dialEnded {
			return false
		}
		self.ownHeld = true
		return true
	}()
	if tookOwn {
		return true, true
	}
	if self.backstop.Over() {
		// one dial at a time
		reserved = self.budget.tryReserveAlone(self.byteCount)
	} else {
		var waiter *transferMemoryReserveWaiter
		if reserved, waiter = self.budget.tryReserveOrQueue(self.byteCount); waiter != nil {
			waiter.abandon()
		}
	}
	if !reserved {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.refused = self.late
		return false, false
	}
	self.heldByteCount.Add(int64(self.byteCount))
	return self.takesAsOwn(), true
}

// What the dial holds in the ledger (heldByteCount).
func (self *dialAttemptMemory) held() ByteCount {
	return ByteCount(self.heldByteCount.Load())
}

// The dial is the only one in its ledger: no other dial, nor an API request's
// work, which takes its own turns, holds any of it.
func (self *dialAttemptMemory) alone() bool {
	return self.budget.turnByteCount() <= self.held()
}

// Gives byteCount of what the dial holds back to the ledger.
func (self *dialAttemptMemory) giveBack(byteCount ByteCount) {
	self.heldByteCount.Add(-int64(byteCount))
	self.budget.Release(byteCount)
}

// ctx with the dial's attempt memory, which the strategy's attempts of a dial
// made in it hold their memory in.
func withDialAttemptMemory(ctx context.Context, memory *dialAttemptMemory) context.Context {
	if memory == nil {
		return ctx
	}
	return context.WithValue(ctx, dialAttemptMemoryKey{}, memory)
}

// The attempt memory of the dial ctx is made in, nil for none.
func dialAttemptMemoryFrom(ctx context.Context) *dialAttemptMemory {
	memory, _ := ctx.Value(dialAttemptMemoryKey{}).(*dialAttemptMemory)
	return memory
}

// What one attempt holds in its dial's ledger: the dial's own reservation or
// one of its own, and the extra of a second handshake. Safe for concurrent
// use.
type dialAttemptHold struct {
	memory *dialAttemptMemory

	stateLock sync.Mutex
	// the attempt holds the dial's own reservation
	own bool
	// what the attempt holds in the ledger beyond the own reservation
	byteCount ByteCount
	// the attempt ended: it holds nothing and reserves nothing more
	released bool
}

// The hold of the attempt ctx is made in, nil for none.
func dialAttemptHoldFrom(ctx context.Context) *dialAttemptHold {
	hold, _ := ctx.Value(dialAttemptHoldKey{}).(*dialAttemptHold)
	return hold
}

// Takes one attempt's memory, waiting while the dial's own reservation is held
// and the ledger is full, or while the process is over the backstop's line and
// the dial is not the only one in the ledger (see the file header). Returns
// the attempt's context, ctx with the attempt's hold, which its second
// handshake reserves through, and the release, which the attempt calls once
// its dial ends and which may be called more than once; false when ctx ended
// first, with nothing taken.
func (self *dialAttemptMemory) acquire(ctx context.Context) (attemptCtx context.Context, release func(), ok bool) {
	if self == nil {
		return ctx, func() {}, true
	}
	for {
		var ownFree chan struct{}
		tookOwn := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if !self.ownHeld && !self.dialEnded && !self.ownReleased {
				self.ownHeld = true
				return true
			}
			ownFree = self.ownFree
			return false
		}()
		if tookOwn {
			hold := &dialAttemptHold{memory: self, own: true}
			return context.WithValue(ctx, dialAttemptHoldKey{}, hold), hold.release, true
		}

		if self.backstop.Over() {
			// subscribed before the ledger is read, so a release between them
			// wakes the wait
			capacity := self.budget.CapacityNotify()
			if !self.alone() {
				if self.waitForTest != nil {
					self.waitForTest()
				}
				select {
				case <-ownFree:
				case <-capacity:
				case <-time.After(self.backstop.waitInterval()):
				case <-ctx.Done():
					return ctx, func() {}, false
				}
				continue
			}
		}

		if self.spare {
			if _, reserved := self.budget.tryReserveSpare(self.byteCount); !reserved {
				select {
				case <-ownFree:
				case <-ctx.Done():
					return ctx, func() {}, false
				}
				continue
			}
			self.heldByteCount.Add(int64(self.byteCount))
			hold := &dialAttemptHold{memory: self, byteCount: self.byteCount}
			return context.WithValue(ctx, dialAttemptHoldKey{}, hold), hold.release, true
		}

		reserved, waiter := self.budget.tryReserveOrQueue(self.byteCount)
		if !reserved && waiter != nil {
			if self.waitForTest != nil {
				self.waitForTest()
			}
			select {
			case <-waiter.ready:
				reserved = true
			case <-ownFree:
				// the dial's own reservation came free: take it instead
				waiter.abandon()
				continue
			case <-ctx.Done():
				waiter.abandon()
				return ctx, func() {}, false
			}
		}
		if !reserved {
			// a byte count the ledger refuses outright reserves nothing
			return ctx, func() {}, true
		}
		self.heldByteCount.Add(int64(self.byteCount))
		hold := &dialAttemptHold{memory: self, byteCount: self.byteCount}
		return context.WithValue(ctx, dialAttemptHoldKey{}, hold), hold.release, true
	}
}

// The attempt ended: what it holds goes back, the dial's own reservation to
// the dial's next attempt or the ledger. Safe to call more than once.
func (self *dialAttemptHold) release() {
	own, byteCount := func() (bool, ByteCount) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.released {
			return false, 0
		}
		self.released = true
		own, byteCount := self.own, self.byteCount
		self.own, self.byteCount = false, 0
		return own, byteCount
	}()
	if own {
		self.memory.releaseOwn()
	}
	if 0 < byteCount {
		self.memory.giveBack(byteCount)
	}
}

// The tcp connection of an attempt stands: the attempt takes its memory before the tls
// handshake, unless it has it. Fails when the ledger has no room for it now.
func startDialHandshake(ctx context.Context) error {
	if hold := dialAttemptHoldFrom(ctx); hold != nil && !hold.takeNow() {
		return errDialMemoryBudget
	}
	return nil
}

// Takes the attempt's memory if there is room now, unless the attempt has it or has
// ended.
func (self *dialAttemptHold) takeNow() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.released || self.own || 0 < self.byteCount {
		return true
	}
	own, reserved := self.memory.reserveNow()
	if reserved && !own {
		self.byteCount = self.memory.byteCount
	}
	self.own = own
	return reserved
}

// Reserves the extra of the attempt's second handshake (retryByteCount)
// before it starts: at once when it fits, and over the backstop's line when
// the dial is the only one in the ledger; otherwise the attempt gives back
// what it holds and waits in turn in the ledger's line, and over the
// backstop's line for the dial's turn, for that and the extra together, holding
// nothing, within ctx (see the file header). What it holds
// goes back when it ends. False when ctx ended first; the attempt then holds
// nothing. A nil hold, an attempt that has ended or a non-positive extra
// reserves nothing.
func (self *dialAttemptHold) acquireRetry(ctx context.Context) bool {
	if self == nil {
		return true
	}
	memory := self.memory
	extraByteCount := memory.retryByteCount
	if extraByteCount <= 0 {
		return true
	}
	// takes what was reserved for the attempt, or gives it back when the
	// attempt has ended meanwhile
	keep := func(byteCount ByteCount) {
		kept := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.released {
				return false
			}
			self.byteCount += byteCount
			return true
		}()
		if !kept {
			memory.giveBack(byteCount)
		}
	}
	// not past another attempt that waits in turn
	if (!memory.backstop.Over() || memory.alone()) && memory.budget.tryReserveBehindTurn(extraByteCount) {
		memory.heldByteCount.Add(int64(extraByteCount))
		keep(extraByteCount)
		return true
	}

	// the ledger is full: give back what the attempt holds, so a ledger whose
	// every attempt waits for its extra cannot deadlock
	own, byteCount, released := func() (bool, ByteCount, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		own, byteCount := self.own, self.byteCount
		self.own, self.byteCount = false, 0
		return own, byteCount, self.released
	}()
	if released {
		return true
	}
	heldByteCount := byteCount
	if own {
		heldByteCount += memory.byteCount
		memory.returnOwn()
	}
	if 0 < byteCount {
		memory.giveBack(byteCount)
	}
	// as a dial larger than the whole ledger, it then runs alone
	totalByteCount := min(heldByteCount+extraByteCount, memory.budget.largestReservationByteCount())
	if memory.backstop != nil {
		// the dial's other attempts do not hold back its turn
		reserved, ok, _ := memory.backstop.waitTurnBeside(ctx, memory.budget, totalByteCount, memory.held, nil)
		if !ok {
			return false
		}
		if reserved {
			memory.heldByteCount.Add(int64(totalByteCount))
			keep(totalByteCount)
			return true
		}
	}
	reserved, waiter := memory.budget.tryReserveOrQueueInTurn(totalByteCount)
	if !reserved {
		if waiter == nil {
			// a byte count the ledger refuses outright reserves nothing
			return true
		}
		if memory.waitForTest != nil {
			memory.waitForTest()
		}
		select {
		case <-waiter.ready:
		case <-ctx.Done():
			waiter.abandon()
			return false
		}
	}
	memory.heldByteCount.Add(int64(totalByteCount))
	keep(totalByteCount)
	return true
}

// Frees the dial's own reservation from its attempt: for the next attempt, or
// back to the ledger once the dial has ended.
func (self *dialAttemptMemory) releaseOwn() {
	release := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.ownHeld = false
		if self.dialEnded {
			if self.ownReleased {
				return false
			}
			self.ownReleased = true
			return true
		}
		close(self.ownFree)
		self.ownFree = make(chan struct{})
		return false
	}()
	if release {
		self.giveBack(self.byteCount)
	}
}

// Gives the dial's own reservation, which the calling attempt holds, back to
// the ledger: no attempt of the dial takes it after that, and the dial's end
// gives back nothing more.
func (self *dialAttemptMemory) returnOwn() {
	release := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.ownHeld = false
		if self.ownReleased {
			return false
		}
		self.ownReleased = true
		return true
	}()
	if release {
		self.giveBack(self.byteCount)
	}
}

// The dial returned. Its own reservation goes back to the ledger now, or when
// the attempt holding it ends. Safe to call more than once.
func (self *dialAttemptMemory) endDial() {
	if self == nil {
		return
	}
	release := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.dialEnded {
			return false
		}
		self.dialEnded = true
		// waiters go back to the ledger alone
		close(self.ownFree)
		self.ownFree = nil
		if self.ownHeld || self.ownReleased {
			return false
		}
		self.ownReleased = true
		return true
	}()
	if release {
		self.giveBack(self.byteCount)
	}
}

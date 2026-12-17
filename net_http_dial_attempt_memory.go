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
// An attempt holds its memory until its dial ends, connected or not: the
// connection the dial keeps is the carrier's claim from then. A holder of
// the dial's own reservation dials on, bounded by its own timeouts, so every
// dial's waiting attempts move once it ends, and the ledger cannot deadlock:
// no attempt waits while it holds memory. The dial's own reservation goes
// back to the ledger when the dial has returned and no attempt holds it; a
// last resort that runs past the dial's return keeps it until it ends.
//
// A dial without the context value (every strategy request but a platform
// transport's dial with a ledger) reserves nothing, as before.

import (
	"context"
	"sync"
)

type dialAttemptMemoryKey struct{}

// One dial's attempt memory: the dial's own reservation, which its attempts
// take in turn, and the ledger they reserve beyond it from. Safe for
// concurrent use.
type dialAttemptMemory struct {
	budget    *TransferMemoryBudget
	byteCount ByteCount
	// Nil outside package tests. Called each time an attempt waits for the
	// ledger, right before it waits.
	waitForTest func()

	stateLock sync.Mutex
	// an attempt holds the dial's own reservation
	ownHeld bool
	// the dial returned: the own reservation is given back once free, and no
	// attempt takes it any more
	dialEnded bool
	// the own reservation went back to the ledger
	ownReleased bool
	// closed and replaced when the own reservation becomes free; nil once the
	// dial has ended
	ownFree chan struct{}
}

// The attempt memory of a dial that has already reserved byteCount from
// budget, its own reservation, which this now owns. Nil without a budget.
func newDialAttemptMemory(budget *TransferMemoryBudget, byteCount ByteCount) *dialAttemptMemory {
	if budget == nil {
		return nil
	}
	return &dialAttemptMemory{
		budget:    budget,
		byteCount: byteCount,
		ownFree:   make(chan struct{}),
	}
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

// Takes one attempt's memory, waiting while the dial's own reservation is held
// and the ledger is full (see the file header). Returns the release, which the
// attempt calls once its dial ends and which may be called more than once;
// false when ctx ended first, with nothing taken.
func (self *dialAttemptMemory) acquire(ctx context.Context) (release func(), ok bool) {
	if self == nil {
		return func() {}, true
	}
	for {
		var ownFree chan struct{}
		tookOwn := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if !self.ownHeld && !self.dialEnded {
				self.ownHeld = true
				return true
			}
			ownFree = self.ownFree
			return false
		}()
		if tookOwn {
			var releaseOnce sync.Once
			return func() {
				releaseOnce.Do(self.releaseOwn)
			}, true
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
				return func() {}, false
			}
		}
		if !reserved {
			// a byte count the ledger refuses outright reserves nothing
			return func() {}, true
		}
		var releaseOnce sync.Once
		return func() {
			releaseOnce.Do(func() {
				self.budget.Release(self.byteCount)
			})
		}, true
	}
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
		self.budget.Release(self.byteCount)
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
		self.budget.Release(self.byteCount)
	}
}

package connect

import (
	"context"
	"strings"
	"sync"
	"time"
)

// platformH3Gate allows one H3-family socket generation per
// PlatformTransport, and beside a connected one a better family's dial, where
// the budget admits it. What a family has shown on this network decides, not
// its rank alone, so a better family that the network blackholes does not shut
// out a lower one that works.
//
//   - The connection that carries the transport is never ended for another
//     family's dial, which may fail. A better family dials beside it on a claim
//     of its own, which the dial gives back once it has heard nothing for the
//     stall timeout (PlatformTransport.h3DialBesideTimeout), and the connection
//     ends once the better family has connected. A claim the budget refuses
//     waits for capacity, or for the gate. Until 2026-12-03 each retry of a
//     better family ended the connection before it dialed, so on a network that
//     passes only dns a live h3dns lasted 5 to 12 s between direct H3's 30 s
//     dials. Once a better mode carries the transport, as when h1 connects, the
//     connection is left only to drain, and ends for a better family waiting.
//   - A dial that is hearing from its peer keeps the gate through its
//     handshake and authentication, until it reports itself connected or
//     releases the gate, so a better family that keeps retrying cannot end
//     every handshake of a lower one. A client refused on h1 and h3 (429s,
//     QUIC caps) cycled its modes and ended each h3dns handshake this way, and
//     alt's front waited out its idle timeout for every one (2026-11-21).
//   - A dns carrier's dial that has heard nothing from alt for the stall
//     timeout ends for a better family waiting, so a blackholed 53 or 4053
//     cannot hold the gate for its handshake bound (four times 30 s).
//   - A dial that has heard nothing at all for the stall timeout ends for a
//     lower family waiting, once h1 has failed on this network, so a
//     blackholed direct H3 cannot hold the gate from the dns carriers for its
//     handshake bound (30 s). Until h1 has failed the lower family waits, so a
//     transport whose h1 is reconnecting dials no dns carrier meanwhile. Nor
//     does it once direct H3 has failed: the dns carriers come to the gate only
//     after PlatformTransport.waitH1DialProgress.
//
// A lease carries a receive clock in its context, which its dial's packet
// conns and QUIC trace report to (quic_dial_race.go). A dial without a clock
// is bounded by its own timeouts, which bound the wait too. Equal families
// wait without oscillating.
//
// Safe for concurrent use. It calls the budget with no lock held.
type platformH3Gate struct {
	owner *PlatformTransport

	mutex sync.Mutex
	// the family that has the gate, nil for none
	active *platformH3Lease
	// a better family dialing beside the active one's connection, and, once it
	// has connected, waiting for that one to close; nil for none
	beside  *platformH3Lease
	waiters map[TransportMode]int
	notify  chan struct{}

	// Tells a test that a waiter of the mode has seen the gate's state and
	// waits for its next change. Guarded by mutex; called without it.
	waitingForTest func(mode TransportMode)
}

// One owner's hold on the gate, or beside it. Guarded by the gate's mutex,
// except the clock, which is safe on its own.
type platformH3Lease struct {
	mode   TransportMode
	cancel context.CancelCauseFunc
	// the owner has not reported itself connected
	dialing bool
	// what the owner's dial hears, and how long it may hear nothing; nil and
	// zero for a dial that cannot stall
	clock        *quicDialReceiveClock
	stallTimeout time.Duration
	// the memory of a dial beside the gate, nil for the gate's own
	besideClaim *platformTransportBudgetReservation
}

// When the lease's dial stalls unless it hears something first. Not ok for a
// connection, a dial that cannot stall, and one that has launched nothing.
func (self *platformH3Lease) stallTime() (stallTime time.Time, ok bool) {
	if !self.dialing || self.clock == nil || self.stallTimeout <= 0 || !self.clock.launched.Load() {
		return time.Time{}, false
	}
	return self.clock.silentSince().Add(self.stallTimeout), true
}

func newPlatformH3Gate(owner *PlatformTransport) *platformH3Gate {
	return &platformH3Gate{
		owner:   owner,
		waiters: map[TransportMode]int{},
		notify:  make(chan struct{}),
	}
}

func (self *platformH3Gate) notifyChangedLocked() {
	close(self.notify)
	self.notify = make(chan struct{})
}

// Wakes the waiters to read again what the gate does not hold: a dial's
// launch, and the owner's h1. Nil-safe, for a transport without a gate.
func (self *platformH3Gate) notifyChanged() {
	if self == nil {
		return
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.notifyChangedLocked()
}

// Closes at the next change of the gate, or of what its waiters read with it.
// Nil-safe, for a transport without a gate, which changes never.
func (self *platformH3Gate) changeNotify() <-chan struct{} {
	if self == nil {
		return nil
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.notify
}

func (self *platformH3Gate) bestWaitingModeLocked() TransportMode {
	best := TransportModeNone
	for mode, count := range self.waiters {
		if count <= 0 {
			continue
		}
		if best == TransportModeNone || self.owner.isBetterMode(mode, best) ||
			(self.owner.modePreference(mode) == self.owner.modePreference(best) &&
				strings.Compare(string(mode), string(best)) < 0) {
			best = mode
		}
	}
	return best
}

func (self *platformH3Gate) removeWaiterLocked(mode TransportMode) {
	if count := self.waiters[mode]; count <= 1 {
		delete(self.waiters, mode)
	} else {
		self.waiters[mode] = count - 1
	}
}

// Ends the active dial for a waiting family it has stalled for. Otherwise
// returns when it could stall for it, zero when it cannot.
func (self *platformH3Gate) endStalledDialLocked(mode TransportMode, now time.Time) time.Time {
	if self.active == nil {
		return time.Time{}
	}
	switch {
	case self.owner.isBetterMode(mode, self.active.mode):
		if !isDnsTransportMode(self.active.mode) {
			return time.Time{}
		}
	case self.owner.isBetterMode(self.active.mode, mode):
		if !self.owner.h1Failed() || self.active.clock == nil || self.active.clock.heard.Load() {
			return time.Time{}
		}
	default:
		return time.Time{}
	}
	stallTime, ok := self.active.stallTime()
	if !ok {
		return time.Time{}
	}
	if !now.Before(stallTime) {
		self.active.cancel(errQuicDialStalled)
		return time.Time{}
	}
	return stallTime
}

// Ends the active connection for a better family waiting, once a better mode
// carries the transport. Otherwise returns what closes at the next change of
// the mode that does, nil when none could end it.
func (self *platformH3Gate) endSupersededConnectionLocked(mode TransportMode) chan struct{} {
	if self.active == nil || self.active.dialing || !self.owner.isBetterMode(mode, self.active.mode) {
		return nil
	}
	superseded, modeNotify := self.owner.standDown(self.active.mode)
	if superseded {
		self.active.cancel(nil)
		return nil
	}
	return modeNotify
}

// Whether the waiting family may dial beside the active one, its claim
// admitted: the active one is connected and worse, and none dials beside it.
func (self *platformH3Gate) mayDialBesideLocked(mode TransportMode) bool {
	return self.beside == nil && self.active != nil && !self.active.dialing &&
		self.owner.isBetterMode(mode, self.active.mode) && self.bestWaitingModeLocked() == mode
}

// A new lease of the mode, and its context.
func (self *platformH3Gate) newLeaseLocked(ctx context.Context, mode TransportMode) (*platformH3Lease, context.Context) {
	attemptCtx, attemptCancel := context.WithCancelCause(ctx)
	lease := &platformH3Lease{
		mode:    mode,
		cancel:  attemptCancel,
		dialing: true,
	}
	if stallTimeout := self.owner.h3DialStallTimeout(mode); 0 < stallTimeout {
		lease.clock = newQuicDialLeaseClock(self.notifyChanged)
		lease.stallTimeout = stallTimeout
		attemptCtx = withQuicDialReceiveClock(attemptCtx, lease.clock)
	}
	return lease, attemptCtx
}

// Waits for the gate, or to dial beside its connection, and returns the
// owner's context, which the gate cancels once its dial has stalled for a
// waiting family, a better family has connected, or a better mode carries the
// transport while a better family waits; `connected`, which the owner calls
// once its dial has connected, and which returns once the owner has the gate
// to itself; and `release`. Both are idempotent. Not acquired when ctx ends
// first.
func (self *platformH3Gate) Acquire(
	ctx context.Context,
	mode TransportMode,
) (attemptCtx context.Context, connected func(), release func(), acquired bool) {
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		self.waiters[mode] += 1
		self.notifyChangedLocked()
	}()

	// The claim of a dial beside the gate, registered once for as long as this
	// family could make one: a registration and a release each wake every
	// waiter of the budget, where a refused admission wakes none.
	var besideClaim *platformTransportBudgetReservation
	besideRegistered := false
	besideAdmitted := false
	besideCtx := ctx
	// the lease takes the claim with it
	defer func() { besideClaim.Release() }()

	for {
		var lease *platformH3Lease
		var stallTime time.Time
		var notify chan struct{}
		var modeNotify chan struct{}
		var waitingForTest func(mode TransportMode)
		mayDialBeside := false
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			if ctx.Err() == nil {
				stallTime = self.endStalledDialLocked(mode, time.Now())
				modeNotify = self.endSupersededConnectionLocked(mode)
				mayDialBeside = self.mayDialBesideLocked(mode)
				if self.active == nil && self.bestWaitingModeLocked() == mode {
					lease, attemptCtx = self.newLeaseLocked(ctx, mode)
					self.active = lease
				} else if mayDialBeside && besideAdmitted {
					lease, attemptCtx = self.newLeaseLocked(besideCtx, mode)
					lease.besideClaim = besideClaim
					besideClaim = nil
					self.beside = lease
				}
			}
			if lease != nil || ctx.Err() != nil {
				self.removeWaiterLocked(mode)
				self.notifyChangedLocked()
				return
			}
			notify = self.notify
			waitingForTest = self.waitingForTest
		}()
		if lease != nil {
			return attemptCtx, func() { self.connected(attemptCtx, lease) }, func() { self.release(lease) }, true
		}
		if notify == nil {
			return nil, nil, nil, false
		}

		var capacity <-chan struct{}
		if !mayDialBeside {
			besideClaim.Release()
			besideClaim = nil
			besideRegistered = false
			besideAdmitted = false
		} else {
			if !besideRegistered {
				besideClaim = self.owner.registerH3DialBesideClaim()
				besideRegistered = true
			}
			// before the admission, so that capacity freed after it wakes this
			capacity = self.owner.h3DialBesideCapacity()
			if besideAdmitted = besideClaim.TryAcquire(); besideAdmitted {
				besideCtx = self.owner.h3DialBesideContext(ctx)
				continue
			}
		}

		if waitingForTest != nil {
			waitingForTest(mode)
		}
		// the active dial's next stall, which no change of the gate announces
		var stall <-chan time.Time
		if !stallTime.IsZero() {
			stall = time.After(time.Until(stallTime))
		}
		select {
		case <-ctx.Done():
		case <-notify:
		case <-modeNotify:
		case <-capacity:
		case <-stall:
		}
	}
}

// The lease's owner has connected: the families waiting read a connection
// from here. One beside the gate ends the active family's connection and
// waits for its release, which hands it the gate, or for its own context.
func (self *platformH3Gate) connected(attemptCtx context.Context, lease *platformH3Lease) {
	for {
		var besideClaim *platformTransportBudgetReservation
		var notify chan struct{}
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			if self.active != lease && self.beside != lease {
				// released
				return
			}
			if lease.dialing {
				lease.dialing = false
				self.notifyChangedLocked()
			}
			besideClaim = self.promoteLocked()
			if self.beside == lease {
				self.active.cancel(nil)
				notify = self.notify
			}
		}()
		besideClaim.Release()
		if notify == nil {
			return
		}
		select {
		case <-attemptCtx.Done():
			return
		case <-notify:
		}
	}
}

// Ends the lease. Idempotent, as a released lease is neither of the gate's.
func (self *platformH3Gate) release(lease *platformH3Lease) {
	lease.cancel(nil)
	var leaseClaim *platformTransportBudgetReservation
	var besideClaim *platformTransportBudgetReservation
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.active == lease {
			self.active = nil
		} else if self.beside == lease {
			self.beside = nil
		} else {
			return
		}
		leaseClaim = lease.besideClaim
		lease.besideClaim = nil
		besideClaim = self.promoteLocked()
		self.notifyChangedLocked()
	}()
	leaseClaim.Release()
	besideClaim.Release()
}

// Gives a free gate to the family connected beside it. Returns the claim that
// family no longer needs, for the caller to release with no lock held.
func (self *platformH3Gate) promoteLocked() *platformTransportBudgetReservation {
	if self.active != nil || self.beside == nil || self.beside.dialing {
		return nil
	}
	self.active = self.beside
	self.beside = nil
	besideClaim := self.active.besideClaim
	self.active.besideClaim = nil
	self.notifyChangedLocked()
	return besideClaim
}

// How long a dial of the mode at the gate may hear nothing before it stalls:
// the dns carriers' stall timeout, which the gate holds direct H3 to as well.
// Zero for a dial the gate cannot hear: direct H3 is heard through its QUIC
// trace alone (H3QuicPacketStats), since a wrapped socket would cost QUIC its
// batched and ECN reads.
func (self *PlatformTransport) h3DialStallTimeout(mode TransportMode) time.Duration {
	if !isDnsTransportMode(mode) && self.settings.H3QuicPacketStats == nil {
		return 0
	}
	return max(0, self.settings.H3DnsRaceStallTimeout)
}

// The claim of a dial beside the gate's connection: what a dial holds before
// it is authenticated, and a nested graph of its own, as the second candidate
// of a race claims (raceH3DialWithMemory). Once the dial has connected, the
// connection it supersedes returns the transport's own lease to it, so the
// claim covers no application routes. Nil without a budget.
func (self *PlatformTransport) registerH3DialBesideClaim() *platformTransportBudgetReservation {
	return self.settings.PlatformTransportBudget.register(
		platformTransportBudgetExtender,
		self.settings.h3DialTransientByteCount()+self.h3NestedBudget.Stats().TotalByteCount,
		false,
	)
}

// Closes when a claim of the budget changes, nil without a budget.
func (self *PlatformTransport) h3DialBesideCapacity() <-chan struct{} {
	return self.settings.PlatformTransportBudget.CapacityNotify()
}

type h3DialBesideContextKey struct{}

// The context of a dial beside the gate's connection, which holds the nested
// graph its claim covers rather than the connection's.
func (self *PlatformTransport) h3DialBesideContext(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, h3DialBesideContextKey{}, true)
	if nestedByteCount := self.h3NestedBudget.Stats().TotalByteCount; 0 < nestedByteCount {
		ctx = context.WithValue(ctx, platformTransportNestedBudgetContextKey{}, NewPlatformTransportBudget(nestedByteCount, 0))
	}
	return ctx
}

// How long a dial beside the gate's connection may hear nothing before it
// gives its claim back, zero for a dial that has the gate, which keeps its
// handshake bound.
func (self *PlatformTransport) h3DialBesideTimeout(ctx context.Context) time.Duration {
	if beside, _ := ctx.Value(h3DialBesideContextKey{}).(bool); !beside {
		return 0
	}
	return max(0, self.settings.H3DnsRaceStallTimeout)
}

// Whether h1 has failed its last dial on this network, or is not offered: the
// carrier that the dns carriers wait for.
func (self *PlatformTransport) h1Failed() bool {
	return self.modePreference(TransportModeH1) == modePreferenceNone || self.h1DialFailed.Load()
}

// Records an h1 dial's outcome, or a network change, after which none has
// failed. The h3 carriers that wait on h1's progress read it there too
// (transport_h1_dial_progress.go).
func (self *PlatformTransport) setH1DialFailed(failed bool) {
	if self.h1DialFailed.Swap(failed) != failed {
		self.h3Gate.notifyChanged()
	}
	self.noteH1DialFailed(failed)
}

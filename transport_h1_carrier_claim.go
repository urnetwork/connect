package connect

// transport_h1_carrier_claim.go -- an h1 transport's wait for the memory of the
// extender carrier under it.
//
// The runner holds its h1 claim from its start to its end, and the claim of an
// extender carrier is made in the dial, once an extender is dialed. When the
// owner's budget refuses that claim, the dial's strategy used to try again for
// all of the dial's time, the runner backed off and dialed again, and neither
// could succeed: the memory was held by the h1 claims of transports in the same
// state, the runner's own among them. Each such dial also held one of the few
// places in the device's dial ledger for 15 s.
//
// Now the runner of a transport that only an extender connects keeps the room
// of its carrier before it dials (keepH1CarrierRoom). Without that room it gives
// its h1 claim back and waits for h1 and the carrier as one claim
// (platform_transport_budget_carrier_room.go), and then dials with the room kept
// for it. A dial that meets the refusal itself ends with its round, in which
// every other dialer had its attempt, and its runner waits the same way.
//
// A transport that has connected keeps its place: its carrier's room stays its
// own when the connection breaks, so its redial finds the memory. It gives the
// place up, behind every waiter, when its dials go on failing for
// H1CarrierPlaceTimeout while another transport waits, and one that has not
// connected yet does at its first failure. A transport that is held, or that a
// better mode carries, keeps no room.
//
// A strategy that can also connect without an extender needs no carrier for
// that. After a retry delay, which doubles from wait to wait, its transport takes
// the memory for its h1 claim alone too, and dials with that. When the network
// changes, or the user no longer wants extenders alone, it does so at once. If the
// carrier is refused again, it waits in the place it had before that dial. The next
// one for the room waits for it alone, as long as dials of others can take to end.

import (
	"context"
	"sync"
	"time"
)

// One runner's waits for its h1 claim with its extender carrier's memory. Used
// by the runner's goroutine alone.
type h1CarrierWait struct {
	claim *platformTransportBudgetReservation
	// the waits since the runner last connected
	waitCount int
	// the claim was admitted for a dial without an extender, whose carrier's
	// room was not waited out
	direct bool
	// the transport left its extender for a dial without one, and is connected
	// by it (transport_h1_extender_move.go)
	moving, moved bool
	// a direct connection was lost soon while the moves off an extender are
	// stopped: the next dial that may go through an extender leaves the others
	// out
	returns bool
	// until when a transport that had left its extender waits for that one's
	// memory alone
	returnEndTime time.Time
	// until when a lost connection keeps its carrier's room, zero for a runner
	// that has not connected
	placeEndTime time.Time
	// the network change that the runner has dialed after
	kickGeneration uint64
}

type h1ExtenderDialContextKey struct{}

// What one h1 dial learns of the memory of its extender carriers. The
// extender's dial finds it in its context.
type h1ExtenderDial struct {
	claim *platformTransportBudgetReservation
	// the dial leaves the extenders out, or every other route
	// (transport_h1_extender_move.go)
	directOnly, extenderOnly bool

	stateLock        sync.Mutex
	refusedByteCount ByteCount
}

func withH1ExtenderDial(ctx context.Context, dial *h1ExtenderDial) context.Context {
	return context.WithValue(ctx, h1ExtenderDialContextKey{}, dial)
}

// Nil for a dial that is no h1 transport's.
func h1ExtenderDialFrom(ctx context.Context) *h1ExtenderDial {
	dial, _ := ctx.Value(h1ExtenderDialContextKey{}).(*h1ExtenderDial)
	return dial
}

func (self *h1ExtenderDial) h1Claim() *platformTransportBudgetReservation {
	if self == nil {
		return nil
	}
	return self.claim
}

// Records that the budget refused a carrier of this dial. While another of its
// carriers has its memory, the dial goes on with that one.
func (self *h1ExtenderDial) noteRefused(byteCount ByteCount) {
	if self == nil || self.claim.hasCarrier() {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusedByteCount = max(self.refusedByteCount, byteCount)
}

// The largest carrier the budget refused, zero for none.
func (self *h1ExtenderDial) refused() ByteCount {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refusedByteCount
}

// Whether the runner does not dial h1 now: a better mode carries the transport,
// or its admission is closed.
func (self *PlatformTransport) h1DialParked() bool {
	if standDown, _ := self.standDown(TransportModeH1); standDown {
		return true
	}
	clientLimitStatus, _ := self.clientLimitHold()
	credentialRefused, _ := self.credentialRefused()
	return self.heldNow() || clientLimitStatus.Exceeded || credentialRefused
}

// Gives the runner's h1 claim back to wait for it with a carrier of
// carrierByteCount (giveBackForCarrier), unless the claim still covers messages
// of an earlier connection that the client holds. The first wait since the
// runner connected keeps the transport's age in the order, unless last. The h3
// carriers do not wait for h1 meanwhile.
func (self *PlatformTransport) giveBackH1Claim(wait *h1CarrierWait, carrierByteCount ByteCount, last bool) bool {
	if retained := self.h1RetainedBudget; retained != nil && !retained.receive.isReleased() {
		return false
	}
	if !wait.claim.giveBackForCarrier(carrierByteCount, last || 0 < wait.waitCount) {
		return false
	}
	wait.waitCount += 1
	self.setH1DialFailed(true)
	return true
}

// After a failed dial, gives the claim and the carrier's room it has to the
// next in the order, behind every other, unless the transport was connected
// within H1CarrierPlaceTimeout or nobody waits.
func (self *PlatformTransport) yieldH1CarrierRoom(wait *h1CarrierWait) {
	if wait.placeEndTime.After(time.Now()) || !wait.claim.othersWait() {
		return
	}
	self.giveBackH1Claim(wait, 0, true)
}

// Keeps the room of the extender carrier that the next dial needs, for a
// transport that only an extender connects. False when the budget has no room
// and the runner gave its claim back to wait for it. It only saves a dial whose
// carrier the budget would refuse, after which the runner waits for the same room.
func (self *PlatformTransport) keepH1CarrierRoom(wait *h1CarrierWait) bool {
	if wait.claim == nil || wait.direct || self.clientStrategy == nil {
		return true
	}
	carrierByteCount := ByteCount(0)
	for _, extender := range self.clientStrategy.requiredExtenders() {
		// the smallest carrier connects too, and a larger one that the dial
		// needs instead is refused and waited for
		byteCount := self.extenderCarrierByteCount(extender)
		if carrierByteCount == 0 || byteCount < carrierByteCount {
			carrierByteCount = byteCount
		}
	}
	return carrierByteCount == 0 || wait.claim.keepCarrierRoom(carrierByteCount) ||
		!self.giveBackH1Claim(wait, carrierByteCount, false)
}

// The first dial after a network change is one with the h1 claim alone: whether
// tcp works on the new network is unknown, and then every transport of the device
// has the memory to try. Those that their extenders connected keep the carrier's
// room, as far as that leaves the others their claims (keepsRoomOnNewNetwork).
func (self *PlatformTransport) startOnNewNetwork(wait *h1CarrierWait, kickGeneration uint64) {
	if wait.kickGeneration == kickGeneration {
		return
	}
	wait.kickGeneration = kickGeneration
	if wait.claim == nil || !self.dialsWithoutExtender() || wait.claim.keepsRoomOnNewNetwork() {
		return
	}
	wait.direct = true
	wait.claim.dropCarrierRoom()
}

// Waits for the h1 claim the runner gave back, at once when it did not. On
// dialWaitElapsed the claim is acquired, with the room of its carrier unless
// the dial is to go without. dialWaitHeld sends the runner back to admission, or to
// a wait for the extender alone.
func (self *PlatformTransport) waitH1Claim(ctx context.Context, wait *h1CarrierWait) dialWait {
	claim := wait.claim
	wait.direct = false
	if claim == nil || claim.IsAcquired() {
		return dialWaitElapsed
	}
	defer claim.stopWaiting()
	var retry <-chan time.Time
	var probe *h1DirectProbe
	acquired := false
	defer func() {
		if acquired {
			probe.leave()
		} else {
			probe.end()
		}
	}()
	// the first of the growing delays is over, and all of the delay
	var first <-chan time.Time
	firstOver, retryOver := false, false
	// the claim also takes the memory for a dial without the extender, unless it is
	// the next one for the room, and that until next
	acceptsDirect := false
	var next <-chan time.Time
	// before direct is read
	extendersNotify := self.clientStrategy.extenderSettingsNotify()
	direct := self.dialsWithoutExtender()
	settingsChanged := claim.setCanDialDirect(direct)
	if direct {
		delay := self.dialRetryDelay(TransportModeH1, NewReconnect(self.settings.ReconnectTimeout), nil)
		if 1 < wait.waitCount && !wait.returns {
			first = self.pacingAfter(delay)
		}
		if maxDelay := self.settings.H1CarrierRetryMaxDelay; 0 < maxDelay {
			for range wait.waitCount - 1 {
				delay = min(2*delay, maxDelay)
			}
		}
		if wait.returns && claim.areMovesStopped() {
			delay = max(delay, time.Until(wait.returnEndTime))
		}
		retry = self.pacingAfter(delay)
	}
	dialDirect := func() {
		if direct {
			wait.direct = true
			claim.dropCarrierRoom()
		}
	}
	kickGeneration := self.kickGeneration.Load()
	if kickGeneration != wait.kickGeneration || settingsChanged {
		// the network or the user's settings changed before the wait, and the runner
		// has not dialed since
		dialDirect()
	}
	for {
		held, heldNotify := self.heldNotify()
		standDown, modeNotify := self.standDown(TransportModeH1)
		if held || standDown {
			claim.dropCarrierRoom()
			return dialWaitHeld
		}
		kick := self.kickedSince(kickGeneration)
		admitted, _, capacityNotify := claim.TryAcquireOrPreempt(false)
		if admitted {
			if self.h1DialParked() {
				// a hold that began meanwhile parks the runner
				return dialWaitHeld
			}
			acquired = true
			wait.direct = wait.direct && !claim.hasRoom() || claim.goesDirect()
			return dialWaitElapsed
		}
		if retryOver || firstOver && retry != nil && claim.leavesExtenderToOthers() {
			// at once after the first delay while nothing carries the device's
			// traffic
			retry, retryOver, firstOver = nil, false, false
			if direct {
				wait.direct, acceptsDirect = true, true
				claim.acceptDirect()
			}
			continue
		}
		if !acceptsDirect || !claim.isNextForRoom() {
			next = nil
		} else if next == nil {
			// no longer than one dial of an extender and one of h3 take
			next = time.After(2 * self.settings.WsHandshakeTimeout)
		}
		var probeDue <-chan time.Time
		if wait.direct && probe == nil && 0 < self.settings.H1DirectProofTimeout {
			proof, delay := claim.startProbe(self.settings.ReconnectTimeout, self.settings.H1CarrierRetryMaxDelay)
			if proof != nil {
				probe = self.startH1DirectProbe(ctx, claim, proof)
			} else if 0 < delay {
				probeDue = time.After(delay)
			}
		}
		select {
		case <-ctx.Done():
			return dialWaitClosed
		case <-capacityNotify:
		case <-probeDue:
		case <-probe.over():
			probe = nil
		case <-heldNotify:
		case <-modeNotify:
		case <-kick:
			kickGeneration = self.kickGeneration.Load()
			// the user may want extenders alone from now on, which kicks too
			direct = direct && self.dialsWithoutExtender()
			dialDirect()
		case <-extendersNotify:
			extendersNotify = self.clientStrategy.extenderSettingsNotify()
			before := direct
			direct = self.dialsWithoutExtender()
			claim.setCanDialDirect(direct)
			if !direct {
				// the wait is for the extender alone from now on
				return dialWaitHeld
			}
			if !before {
				dialDirect()
			}
		case <-first:
			first, firstOver = nil, true
		case <-next:
			acceptsDirect = false
			dialDirect()
		case <-retry:
			retry, retryOver = nil, true
		}
	}
}

// Whether h1 dials without its claim and takes it once the connection is up
// (acquireForConnection): an Auto transport whose strategy knows no extender. On a
// network that carries no h1 the claim then leaves its memory to the h3 carriers. With
// an extender it is taken before the dial, for it is waited for with the carrier's
// memory.
func (self *PlatformTransport) claimsH1OnceConnected() bool {
	return self.targetMode == TransportModeAuto && self.clientStrategy != nil &&
		self.dialsWithoutExtender() && !self.clientStrategy.dialsWithExtender()
}

// Takes this h1 claim for a connection that is up. Waits only for memory that comes
// free for it, that of the leases it revoked. False when there is none, or ctx ended
// first: the claim is waited for as before a dial then (waitH1Claim).
func (self *platformTransportBudgetReservation) acquireForConnection(ctx context.Context) bool {
	for {
		admitted, preempting, notify := self.TryAcquireOrPreempt(false)
		if admitted {
			return true
		}
		if !preempting {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

// Whether h3 connects the transport of this h1 claim (isCarriedByH3Locked).
func (self *platformTransportBudgetReservation) isCarriedByH3() bool {
	if self == nil {
		return false
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return self.isCarriedByH3Locked()
}

// Whether a websocket dial of this strategy can use a dialer that needs no
// extender.
func (self *ClientStrategy) dialsWithoutExtender() bool {
	for dialer := range self.dialerWeights(true) {
		if !dialer.IsExtender() {
			return true
		}
	}
	return false
}

// Whether a websocket dial of this strategy can use an extender that it knows.
func (self *ClientStrategy) dialsWithExtender() bool {
	for dialer := range self.dialerWeights(true) {
		if dialer.IsExtender() {
			return true
		}
	}
	return false
}

// The extenders one of which a websocket dial of this strategy needs to
// connect, as far as is known: every one it can use when it has no other
// dialer, and those that delivered on this network when no other dialer did.
// None when a dialer without an extender may connect, or no extender is known
// yet.
func (self *ClientStrategy) requiredExtenders() []*ExtenderConfig {
	extenders := []*ExtenderConfig{}
	warmExtenders := []*ExtenderConfig{}
	other, otherWarm := false, false
	for dialer := range self.dialerWeights(true) {
		warm := self.dialerWarm(dialer, false)
		if !dialer.IsExtender() {
			other = true
			otherWarm = otherWarm || warm
			continue
		}
		extenders = append(extenders, dialer.extenderConfig)
		if warm {
			warmExtenders = append(warmExtenders, dialer.extenderConfig)
		}
	}
	if 0 < len(warmExtenders) && !otherWarm {
		return warmExtenders
	}
	if other {
		return nil
	}
	return extenders
}

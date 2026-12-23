package connect

// platform_transport_budget_carrier_room.go -- the room an h1 claim keeps in
// its budget for the extender carrier under it.
//
// An h1 transport claims its own graph when it is made, and learns only in its
// dial whether an extender carries it. The carrier has a claim of its own, and
// over QUIC it is the larger of the two. The h1 claims of a phone's transports
// left no room for one beside them: every dial was refused, every transport went on
// holding its h1 claim, and a device behind an extender connected one exit or none.
//
// So a transport whose carrier is refused gives its h1 claim back and waits for
// both as one (giveBackForCarrier): the pending claim asks for its own bytes
// and its carrier's room together. It holds nothing while it waits, so what the
// budget has goes to transports that can connect with it.
//
// Once admitted, the claim is charged for its own bytes alone, as any h1 claim,
// and the room stays free for its carrier: every other claim is admitted as if
// the room were used (carrierRoomLocked). The carrier's claim takes the room as
// it is acquired and gives it back as it ends or closes, in the same step, so a
// connection that breaks finds its room again and no waiting claim can take it
// in between. The room is no memory in use, and Stats counts it by itself.
//
// Pending h1 claims are admitted in any order, as their sizes are alike, until
// one of them waits for a carrier's room. Then only the first in one order is
// admitted (firstH1WaiterLocked), and after it the next. So a waiter for the
// larger claim is not passed by smaller ones that come later, and since the
// first waits for no other waiter and holds nothing, no two of them can hold
// each other up. A handoff goes by no order: the replacement takes the place of
// the carrier it replaces.
//
// A budget none of whose h1 claims ever met a carrier knows no such order: its
// claims are admitted without a look at each other (carrierClaimCount), and
// neither a connection nor its end wakes those that wait. One budget can have the
// claims of a hundred devices, each of which asks at every change.
//
// All of it is guarded by the root's mutex. The room of a claim is tracked on
// each level of the budget's hierarchy, as the claim is.

import (
	"math"
)

// The room this h1 claim keeps for a carrier it does not have now.
func (self *platformTransportBudgetReservation) carrierRoomLocked() ByteCount {
	return max(0, self.carrierByteCount-self.carrierUsedByteCount)
}

// Counts this h1 claim among those that keep or wait for a carrier's room, from
// its first time on.
func (self *platformTransportBudgetReservation) noteCarrierRoomLocked() {
	if !self.countsCarrierRoom {
		self.countsCarrierRoom = true
		self.budget.carrierClaimCount += 1
	}
}

// Wakes the claims that wait after a change of what only the rules for carriers
// look at.
func (self *PlatformTransportBudget) notifyCarrierRulesLocked() {
	if 0 < self.root.carrierClaimCount {
		self.notifyChangedLocked()
	}
}

// Whether this claim holds a place: its transport is connected over h1, has the
// room to connect through an extender, or has the claim of an h3 carrier.
func (self *platformTransportBudgetReservation) holdsPlaceLocked() bool {
	switch self.class {
	case platformTransportBudgetExtender:
		return false
	case platformTransportBudgetH1:
		return self.acquired && (self.connected || 0 < self.carrierByteCount)
	default:
		return self.acquired
	}
}

// Registers the claim of an extender carrier that the transport of h1Claim
// dials, which takes that claim's room. A claim of another budget, or none,
// lends no room.
func (self *PlatformTransportBudget) registerExtenderCarrier(
	byteCount ByteCount,
	usesSlot bool,
	h1Claim *platformTransportBudgetReservation,
) *platformTransportBudgetReservation {
	if self == nil {
		return nil
	}
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	reservation := self.registerLocked(platformTransportBudgetExtender, byteCount, usesSlot, PlatformTransportBudgetPriorityForeground, false, nil)
	if h1Claim != nil && h1Claim.budget == self && !h1Claim.closed {
		for claim, carried := reservation, h1Claim; claim != nil; claim, carried = claim.parent, carried.parent {
			claim.carrierOf = carried
		}
	}
	self.notifyChangedLocked()
	return reservation
}

// Ends the use this carrier's claim makes of its transport's room, on every
// level: the carrier is released, or closed and only delivering what was
// written before, which the transport's next carrier does not wait for. When a
// dial that lost to the connection's own carrier ends, the room it had ends
// too.
func (self *platformTransportBudgetReservation) leaveCarrierRoomLocked() {
	for claim := self; claim != nil; claim = claim.parent {
		if h1Claim := claim.carrierOf; h1Claim != nil && claim.acquired {
			h1Claim.carrierUsedByteCount -= claim.byteCount
			if h1Claim.connected && 0 < h1Claim.carrierUsedByteCount {
				h1Claim.carrierByteCount = min(h1Claim.carrierByteCount, h1Claim.carrierUsedByteCount)
			}
		}
		claim.carrierOf = nil
	}
}

// Whether this h1 claim has a live carrier.
func (self *platformTransportBudgetReservation) hasCarrier() bool {
	if self == nil {
		return false
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return 0 < self.carrierUsedByteCount
}

// Gives an h1 claim back and makes it wait for itself and the room of a carrier
// of carrierByteCount as one. The transport waits for it from its next pass at
// admission (TryAcquireOrPreempt). A claim given back for the first time keeps
// its place in the order, which is its transport's age, or takes the place of
// the claim it was to replace; last puts it behind every other.
//
// It returns false, and changes nothing, when that cannot help: the claim has
// that room already, there is no carrier to wait for, or both together are more
// than the budget admits.
func (self *platformTransportBudgetReservation) giveBackForCarrier(carrierByteCount ByteCount, last bool) bool {
	if self == nil {
		return false
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || !self.acquired || 0 < self.carrierUsedByteCount {
		return false
	}
	if !last && carrierByteCount <= self.carrierByteCount {
		return false
	}
	carrierByteCount = max(carrierByteCount, self.carrierByteCount)
	if carrierByteCount <= 0 {
		return false
	}
	for claim := self; claim != nil; claim = claim.parent {
		if !claim.fitsWithCarrierLocked(carrierByteCount) {
			return false
		}
	}
	self.givenBack = true
	self.turnCarrierByteCount = carrierByteCount
	self.turnOver = last
	for claim := self; claim != nil; claim = claim.parent {
		if last {
			claim.budget.nextSequence += 1
			claim.sequence = claim.budget.nextSequence
		} else if previous := claim.handoffFrom; previous != nil {
			claim.sequence = min(claim.sequence, previous.sequence)
		}
		claim.clearHandoffToLocked()
		claim.clearHandoffLocked()
		claim.budget.usedByteCount = claim.budget.usedByteCount.subtractByteCount(claim.byteCount)
		claim.budget.releasedByteCount += min(claim.byteCount, math.MaxInt64-claim.budget.releasedByteCount)
		claim.budget.pendingH1ByteCount = claim.budget.pendingH1ByteCount.addByteCount(claim.byteCount)
		if claim.usesSlot {
			claim.budget.usedTransportCount -= 1
			claim.budget.pendingH1SlotCount += 1
		}
		claim.acquired = false
		claim.pending = true
		claim.connected = false
		claim.carrierByteCount = carrierByteCount
		claim.noteCarrierRoomLocked()
	}
	self.move.moving, self.move.goesDirect, self.move.keepsRoom = false, false, false
	// a dial through the extender failed since: it waits as every other
	self.move.trial = self.move.trial && !last
	self.takeDirectProofLocked()
	budget.notifyChangedLocked()
	return true
}

// Keeps the room of a carrier of carrierByteCount for this acquired h1 claim,
// for the dial its transport makes next. False when the budget does not have
// it.
func (self *platformTransportBudgetReservation) keepCarrierRoom(carrierByteCount ByteCount) bool {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || !self.acquired || carrierByteCount <= self.carrierByteCount {
		return true
	}
	for claim := self; claim != nil; claim = claim.parent {
		// as an extender carrier's claim is admitted, but for this transport
		probe := &platformTransportBudgetReservation{
			budget:    claim.budget,
			class:     platformTransportBudgetExtender,
			byteCount: carrierByteCount - claim.carrierByteCount,
		}
		if !probe.canAcquireLocked() {
			budget.root.endClosingClaimsLocked()
			return false
		}
	}
	for claim := self; claim != nil; claim = claim.parent {
		claim.carrierByteCount = carrierByteCount
		claim.noteCarrierRoomLocked()
	}
	return true
}

// Whether an empty budget admits this claim beside a carrier of
// carrierByteCount.
func (self *platformTransportBudgetReservation) fitsWithCarrierLocked(carrierByteCount ByteCount) bool {
	required := platformTransportBudgetBytes{}.addByteCount(self.byteCount).addByteCount(carrierByteCount)
	return required.fits(self.budget.admissionByteCountLocked())
}

// Marks the transport of this h1 claim connected, through an extender or not.
// The claim keeps the room of the carrier it connected with from now on, and no
// other: a transport that connected without an extender needs none.
func (self *platformTransportBudgetReservation) setConnected(extender bool) {
	if self == nil {
		return
	}
	self.setCarrierRoom(func(claim *platformTransportBudgetReservation) {
		claim.connected = true
		claim.move = platformTransportBudgetExtenderMove{
			canDialDirect:  claim.move.canDialDirect,
			seenProofCount: claim.move.seenProofCount,
			provable:       !extender,
			unproven:       !extender && claim.move.moving,
			trial:          !extender && claim.move.moving,
		}
		claim.turnOver = false
		claim.carrierByteCount = 0
		if extender {
			// its first dial may have found the memory, so nothing noted it yet
			claim.carrierByteCount = claim.carrierUsedByteCount
			claim.noteCarrierRoomLocked()
		}
	})
}

// Marks the transport's connection over. The claim keeps its carrier's room.
// Returns whether there was one.
func (self *platformTransportBudgetReservation) setDisconnected() bool {
	if self == nil {
		return false
	}
	connected := false
	self.setCarrierRoom(func(claim *platformTransportBudgetReservation) {
		connected = connected || claim.connected
		claim.connected = false
	})
	return connected
}

// Ends the room this h1 claim keeps or waits for, for a transport that is not
// about to dial through an extender.
func (self *platformTransportBudgetReservation) dropCarrierRoom() {
	if self == nil {
		return
	}
	self.setCarrierRoom(func(claim *platformTransportBudgetReservation) {
		claim.connected = false
		claim.move.moving, claim.move.trial, claim.move.keepsRoom = false, false, false
		claim.move.leftCarrierByteCount = 0
		claim.carrierByteCount = 0
	})
}

func (self *platformTransportBudgetReservation) setCarrierRoom(set func(claim *platformTransportBudgetReservation)) {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed {
		return
	}
	room, connected := self.carrierByteCount, self.connected
	for claim := self; claim != nil; claim = claim.parent {
		set(claim)
	}
	if room != self.carrierByteCount || connected != self.connected {
		budget.notifyCarrierRulesLocked()
	}
}

// Marks this h1 claim or Auto h3 lease as one its owner waits for, or no longer
// does.
func (self *platformTransportBudgetReservation) setWaitingLocked(waiting bool) {
	if self.class != platformTransportBudgetH1 && self.class != platformTransportBudgetH3Auto {
		return
	}
	for claim := self; claim != nil; claim = claim.parent {
		claim.waiting = waiting
	}
}

// Ends the owner's wait for this h1 claim, which stays pending.
func (self *platformTransportBudgetReservation) stopWaiting() {
	if self == nil {
		return
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || !self.waiting {
		return
	}
	self.setWaitingLocked(false)
	// the claims behind it may be admitted now
	budget.notifyChangedLocked()
}

// Whether another h1 claim or an h3 lease waits for this one's budget.
func (self *platformTransportBudgetReservation) othersWait() bool {
	if self == nil {
		return false
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	for claim := self; claim != nil; claim = claim.parent {
		for candidate := range claim.budget.reservations {
			if candidate != claim && candidate.waiting {
				return true
			}
		}
	}
	return false
}

// The bytes of every other claim's carrier room, which this claim leaves free,
// with those for a transport to return to its extender, and what its own
// transport's room still needs beside it.
func (self *platformTransportBudgetReservation) keptCarrierRoomLocked() (byteCount platformTransportBudgetBytes) {
	if self.budget.carrierClaimCount == 0 {
		return
	}
	for candidate := range self.budget.reservations {
		if candidate == self || candidate == self.carrierOf {
			continue
		}
		if returnByteCount := candidate.returnRoomLocked(); 0 < returnByteCount {
			// an h3 lease leaves the memory free for an h1 claim that waits
			// (pendingH1CapacityLocked)
			if self.class != platformTransportBudgetH3Auto || !candidate.waiting {
				byteCount = byteCount.addByteCount(returnByteCount)
			}
		} else if candidate.acquired {
			byteCount = byteCount.addByteCount(candidate.carrierRoomLocked())
		}
	}
	if self.carrierOf != nil && self.carrierOf.acquired {
		byteCount = byteCount.addByteCount(max(0, self.carrierOf.carrierRoomLocked()-self.byteCount))
	}
	return
}

// Whether the room of this carrier's transport covers it. Pending h1 claims
// were counted when the room was admitted.
func (self *platformTransportBudgetReservation) hasCarrierRoomLocked() bool {
	return self.carrierOf != nil && self.carrierOf.acquired && self.byteCount <= self.carrierOf.carrierRoomLocked()
}

// The first in the order of the h1 claims that wait, while one of them waits for
// a carrier's room; nil while none does, and they are then admitted as they
// come. A claim that the budget cannot admit even alone is passed over.
//
// A device's carriers are of two priorities, its own and its windows', and each
// needs one before the other needs a second: a claim whose priority holds no
// place goes first. Then the more important priority goes first, then a
// transport that h3 does not carry, and then the older transport.
func (self *PlatformTransportBudget) firstH1WaiterLocked() *platformTransportBudgetReservation {
	if self.carrierClaimCount == 0 {
		return nil
	}
	waits := func(candidate *platformTransportBudgetReservation) bool {
		return candidate.class == platformTransportBudgetH1 && candidate.waiting &&
			candidate.fitsWithCarrierLocked(candidate.carrierByteCount)
	}
	ordered := false
	for candidate := range self.reservations {
		if 0 < candidate.carrierByteCount && waits(candidate) {
			ordered = true
			break
		}
	}
	if !ordered {
		return nil
	}

	servedPriorities := map[int]bool{}
	for candidate := range self.reservations {
		if candidate.holdsPlaceLocked() {
			servedPriorities[candidate.priority] = true
		}
	}
	precedes := func(a *platformTransportBudgetReservation, b *platformTransportBudgetReservation) bool {
		if a.priority != b.priority {
			if served := servedPriorities[a.priority]; served != servedPriorities[b.priority] {
				return !served
			}
			return a.priority < b.priority
		}
		if carried := a.isCarriedByH3Locked(); carried != b.isCarriedByH3Locked() {
			return !carried
		}
		return a.sequence < b.sequence
	}
	var first *platformTransportBudgetReservation
	for candidate := range self.reservations {
		if waits(candidate) && (first == nil || precedes(candidate, first)) {
			first = candidate
		}
	}
	return first
}

// Whether this is an h1 claim that another one, or an h3 lease, is admitted
// before.
func (self *platformTransportBudgetReservation) isBehindLocked() bool {
	if self.class != platformTransportBudgetH1 || self.takesOverLocked() {
		return false
	}
	first := self.budget.firstH1WaiterLocked()
	return first != nil && first != self || self.isBehindLeaseLocked()
}

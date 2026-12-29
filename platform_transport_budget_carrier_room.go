package connect

// platform_transport_budget_carrier_room.go -- the room an h1 claim keeps in
// its budget for the extender carrier under it.
//
// An h1 transport claims its own graph when it is made, and learns only in its
// dial whether an extender carries it. The carrier has a claim of its own, and
// over QUIC it is the larger of the two. A phone's windows open as many
// transports as their h1 claims fit, so those claims filled the budget and no
// carrier fit beside them: every dial was refused, every transport went on
// holding its h1 claim, and a device behind an extender connected one exit or
// none.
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
// The transports wait in one queue, in the order of their last turns (roomSequence).
// The next one is the first for which there can be memory beside what the connected
// transports have (canHaveRoomLocked): it has the next memory that is free, and goes
// to the end of the queue. Until then only dials without an extender are admitted,
// beside the dial of another transport that has a room, and those cost no place.
// Those before the next one for which there can be no memory hold nobody up, and are
// first again as soon as a connection ends or the budget grows.
//
// A transport that can also connect without its extender does not wait for the
// room all the time (transport_h1_carrier_claim.go). After a while it stays in the
// queue and takes the memory for h1 alone too (acceptDirect). The next one does not:
// dials of others that end soon are all that it waits for. So each comes to dial with
// the room after at most one turn of every other.
//
// A budget none of whose h1 claims ever met a carrier knows no such order: its
// claims are admitted without a look at each other (carrierClaimCount), and
// neither a connection nor its end wakes those that wait. One budget can have the
// claims of a hundred devices, each of which asks at every change.
//
// All of it is guarded by the root's mutex. The room of a claim is tracked on
// each level of the budget's hierarchy, as the claim is. The order of the claims is
// made for the budget of one device without a parent, as every one outside of tests
// is. It does not cover budgets under a common parent: there a claim that waits for
// memory of its own budget would also hold up those of the others.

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
	self.acceptsDirect = false
	self.turnCarrierByteCount = carrierByteCount
	self.turnOver = last
	for claim := self; claim != nil; claim = claim.parent {
		if last {
			claim.budget.nextSequence += 1
			claim.sequence = claim.budget.nextSequence
		} else if previous := claim.handoffFrom; previous != nil {
			claim.sequence = min(claim.sequence, previous.sequence)
			claim.roomSequence = min(claim.roomSequence, previous.roomSequence)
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
		claim.takeTurnLocked()
	}
	return true
}

// Puts this h1 claim at the end of the queue.
func (self *platformTransportBudgetReservation) takeTurnLocked() {
	self.budget.nextSequence += 1
	self.roomSequence = self.budget.nextSequence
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
		claim.budget.directSequence += 1
		claim.move = platformTransportBudgetExtenderMove{
			canDialDirect:  claim.move.canDialDirect,
			seenProofCount: claim.move.seenProofCount,
			provable:       !extender,
			sequence:       claim.budget.directSequence,
			unproven:       !extender && claim.move.moving,
			trial:          !extender && claim.move.moving,
		}
		claim.budget.rateLimited = false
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

// The claim's transport does not dial until something outside of the budget changes:
// it is held, or refused by the platform, or a better mode carries it.
func (self *platformTransportBudgetReservation) park() {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.setDialingLocked(false)
}

func (self *platformTransportBudgetReservation) setDialingLocked(dialing bool) {
	if self.dialing != dialing {
		self.dialing = dialing
		self.budget.notifyCarrierRulesLocked()
	}
}

// Ends the room this h1 claim keeps or waits for, for a transport that is not
// about to dial through an extender, and its wait in the queue.
func (self *platformTransportBudgetReservation) dropCarrierRoom() {
	if self == nil {
		return
	}
	self.setCarrierRoom(func(claim *platformTransportBudgetReservation) {
		claim.connected = false
		claim.move.moving, claim.move.trial, claim.move.keepsRoom = false, false, false
		claim.move.leftCarrierByteCount = 0
		claim.carrierByteCount = 0
		claim.acceptsDirect = false
	})
}

// From now on this h1 claim, which waits for a carrier's room, is admitted without
// one too, unless it is the next one for the room. One that waits for h1 alone by a
// proof is too, should the proof end before it is admitted.
func (self *platformTransportBudgetReservation) acceptDirect() {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if !self.closed && !self.acquired && (0 < self.carrierByteCount || self.move.goesDirect) {
		self.acceptsDirect = true
		self.chooseRoomLocked()
	}
}

// What a claim that also takes h1 alone asks for now: the room when it is the next
// one for it.
func (self *platformTransportBudgetReservation) chooseRoomLocked() {
	if !self.acceptsDirect {
		return
	}
	carrierByteCount := ByteCount(0)
	if self == self.budget.nextInQueueLocked() {
		carrierByteCount = self.queuedByteCountLocked()
	}
	if carrierByteCount == self.carrierByteCount {
		return
	}
	for claim := self; claim != nil; claim = claim.parent {
		claim.carrierByteCount = carrierByteCount
	}
	self.budget.notifyChangedLocked()
}

// The carrier's room that this waiting h1 claim is in the queue for, 0 for h1 alone.
// A transport that h3 carries changes over to h1 without a carrier
// (canTakeOverLocked), and one for which tcp is proven waits for h1 alone
// (takeDirectProofLocked).
func (self *platformTransportBudgetReservation) queuedByteCountLocked() ByteCount {
	if self.carrierByteCount == 0 && self.owner.acceptsDirect && !self.owner.move.goesDirect && !self.isCarriedByH3Locked() {
		return self.owner.turnCarrierByteCount
	}
	return self.carrierByteCount
}

// Whether this h1 claim has the room of a carrier or waits for one.
func (self *platformTransportBudgetReservation) hasRoom() bool {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return 0 < self.carrierByteCount
}

func (self *platformTransportBudgetReservation) setCarrierRoom(set func(claim *platformTransportBudgetReservation)) {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed {
		return
	}
	room, queuedByteCount, connected := self.carrierByteCount, self.queuedByteCountLocked(), self.connected
	for claim := self; claim != nil; claim = claim.parent {
		set(claim)
	}
	if room != self.carrierByteCount || queuedByteCount != self.queuedByteCountLocked() || connected != self.connected {
		budget.notifyCarrierRulesLocked()
	}
}

// Marks this h1 claim or Auto h3 lease as one its owner waits for, or no longer
// does. Returns whether that is new.
func (self *platformTransportBudgetReservation) setWaitingLocked(waiting bool) (changed bool) {
	if self.class != platformTransportBudgetH1 && self.class != platformTransportBudgetH3Auto {
		return
	}
	changed = self.waiting != waiting
	for claim := self; claim != nil; claim = claim.parent {
		claim.waiting = waiting
	}
	return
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
	// one that is to return itself waits for none of the others, but for the room
	// that one of them has by now, and neither does its carrier
	returning := self
	if self.carrierOf != nil {
		returning = self.carrierOf
	}
	returns := 0 < returning.returnRoomLocked()
	for candidate := range self.budget.reservations {
		if candidate == self || candidate == self.carrierOf {
			continue
		}
		if returnByteCount := candidate.returnRoomLocked(); !returns && 0 < returnByteCount {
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

// The h1 claim that is admitted next while one of those that wait is in the queue for
// a carrier's room; nil while none is, and they are then admitted as they come.
//
// It is the next one in the queue. While another transport dials with a room, and
// there is not the memory for both, it is the first of those that dial without: the
// end of that dial frees the room, and the memory beside it is for them.
func (self *PlatformTransportBudget) firstH1WaiterLocked() *platformTransportBudgetReservation {
	next := self.nextInQueueLocked()
	if next == nil || !next.isTurnTakenLocked() || next.capacityFitsLocked(next.requiredCapacityLocked()) {
		return next
	}
	connected := platformTransportBudgetConnected{}
	servedPriorities := self.servedPrioritiesLocked()
	first := next
	for candidate := range self.reservations {
		if candidate != next && candidate.class == platformTransportBudgetH1 && candidate.waiting && candidate.carrierByteCount == 0 &&
			(first == next || candidate.precedesLocked(first, servedPriorities, candidate.sequence < first.sequence)) &&
			candidate.canHaveRoomLocked(0, connected) {
			first = candidate
		}
	}
	return first
}

// The first h1 claim in the queue for which there can be memory, nil while none is
// in it for a carrier's room.
func (self *PlatformTransportBudget) nextInQueueLocked() (next *platformTransportBudgetReservation) {
	if self.carrierClaimCount == 0 {
		return
	}
	connected := platformTransportBudgetConnected{}
	servedPriorities := self.servedPrioritiesLocked()
	waitsForRoom := false
	for candidate := range self.reservations {
		if candidate.class != platformTransportBudgetH1 || !candidate.waiting ||
			!candidate.canHaveRoomLocked(candidate.queuedByteCountLocked(), connected) {
			continue
		}
		waitsForRoom = waitsForRoom || 0 < candidate.queuedByteCountLocked()
		if next == nil || candidate.precedesLocked(next, servedPriorities, candidate.roomSequence < next.roomSequence) {
			next = candidate
		}
	}
	if !waitsForRoom {
		return nil
	}
	return
}

// The priorities of which a claim holds a place.
func (self *PlatformTransportBudget) servedPrioritiesLocked() map[int]bool {
	servedPriorities := map[int]bool{}
	for candidate := range self.reservations {
		if candidate.holdsPlaceLocked() {
			servedPriorities[candidate.priority] = true
		}
	}
	return servedPriorities
}

// Whether this waiting h1 claim is more important than the other one, or as
// important and earlier.
//
// One that is to return to its extender goes before all others (returnRoomLocked).
// A device's carriers are of two priorities, its own and its windows', and each
// needs one before the other needs a second: a claim whose priority holds no
// place goes first. Then the more important priority goes first, and then a
// transport that h3 does not carry.
func (self *platformTransportBudgetReservation) precedesLocked(other *platformTransportBudgetReservation, servedPriorities map[int]bool, earlier bool) bool {
	if returns := 0 < self.returnRoomLocked(); returns != (0 < other.returnRoomLocked()) {
		// the budget keeps that memory from every other claim
		return returns
	}
	if self.priority != other.priority {
		if served := servedPriorities[self.priority]; served != servedPriorities[other.priority] {
			return !served
		}
		return self.priority < other.priority
	}
	if carried := self.isCarriedByH3Locked(); carried != other.isCarriedByH3Locked() {
		return !carried
	}
	return earlier
}

// What of each budget is taken for longer than a dial lasts, as far as it was looked
// at under one hold of the lock: the memory of the connected transports, of those
// that hold their claims and do not dial, as while the network has no address of
// their family, and of the extender carriers that are no transport's.
type platformTransportBudgetConnected map[*PlatformTransportBudget]*platformTransportBudgetConnectedUse

type platformTransportBudgetConnectedUse struct {
	byteCount      platformTransportBudgetBytes
	transportCount int
	// the h1 claim that a transport which h3 carries can change over to at any time
	// (takeoverClaimLocked), nil for none
	takeover *platformTransportBudgetReservation
}

func (self platformTransportBudgetConnected) useLocked(budget *PlatformTransportBudget) *platformTransportBudgetConnectedUse {
	if use := self[budget]; use != nil {
		return use
	}
	use := &platformTransportBudgetConnectedUse{}
	self[budget] = use
	for candidate := range budget.reservations {
		switch candidate.class {
		case platformTransportBudgetH1:
			if parked := candidate.acquired && !candidate.owner.dialing; !candidate.connected && !parked {
				if candidate.owner.givenBack && candidate.isCarriedByH3Locked() && (use.takeover == nil || use.takeover.byteCount < candidate.byteCount) {
					use.takeover = candidate
				}
				continue
			}
			// with its carrier, or the memory to return to it
			use.byteCount = use.byteCount.addByteCount(max(candidate.carrierByteCount, candidate.returnRoomLocked()))
		case platformTransportBudgetH3Auto:
			if !candidate.acquired || candidate.connectedModeCount == 0 && !candidate.reconnecting {
				continue
			}
		case platformTransportBudgetH3Explicit:
			if !candidate.acquired {
				continue
			}
		default:
			// a transport's carrier is in the room of that one, and a closed one ends
			// for whoever asks
			if _, closing := budget.root.closingClaims[candidate.owner]; !candidate.acquired || candidate.carrierOf != nil || closing {
				continue
			}
		}
		use.byteCount = use.byteCount.addByteCount(candidate.byteCount)
		if candidate.usesSlot {
			use.transportCount += 1
		}
	}
	return use
}

// Whether the budget can admit this h1 claim beside a carrier of carrierByteCount
// without the end of what lasts (platformTransportBudgetConnected): when the dials that others make now are over, or
// at once. The first claim of a new transport takes the memory of h3 connections.
func (self *platformTransportBudgetReservation) canHaveRoomLocked(carrierByteCount ByteCount, connected platformTransportBudgetConnected) bool {
	for claim := self.owner; claim != nil; claim = claim.parent {
		if !claim.fitsWithCarrierLocked(carrierByteCount) {
			return false
		}
		if !claim.owner.givenBack {
			continue
		}
		use := connected.useLocked(claim.budget)
		byteCount := use.byteCount.addByteCount(claim.byteCount).addByteCount(carrierByteCount)
		transportCount := use.transportCount
		if claim.usesSlot {
			transportCount += 1
		}
		if use.takeover != nil && !claim.isCarriedByH3Locked() {
			byteCount = byteCount.addByteCount(use.takeover.byteCount)
			if use.takeover.usesSlot {
				transportCount += 1
			}
		}
		if !claim.capacityFitsLocked(byteCount, transportCount) {
			return false
		}
	}
	return true
}

// Whether this h1 claim is the next one in the queue, and waits for a carrier's room.
// Dials of others have the memory until then.
func (self *platformTransportBudgetReservation) isNextForRoom() bool {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return 0 < self.queuedByteCountLocked() && self == self.budget.nextInQueueLocked()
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

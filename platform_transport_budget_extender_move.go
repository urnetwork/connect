package connect

import (
	"time"
)

// platform_transport_budget_extender_move.go -- which transport leaves its
// extender for a direct connection, so that another one has the memory.
//
// h1 with an extender carrier takes more than twice the memory of h1 alone, for
// as long as the connection lives. An extender goes on working where tcp works
// too: after a network change the dials of a device race the two, and once tcp
// is back on a network nothing ended the connections through an extender. So
// some transports had more memory than they needed, and the h1 claims of others
// waited for it without end.
//
// A device learns that tcp works from its own transports. One that has been
// connected without an extender for a while proves it (proveDirect), as long as
// that connection lives. Networks that let a connection open and then cut it
// prove nothing. When the extenders' carriers leave no transport the memory to
// dial without one, a connection that carries nothing proves it in the same way
// (startProbe, transport_h1_direct_probe.go).
//
// With a proof, the h1 claims that wait for an extender carrier's room wait for
// h1 alone (takeDirectProofLocked). They go before a lease that connects no
// transport (isSpareLocked): one that h3 has not connected, and one whose
// transport is connected directly, beside which h3 only drains, for up to a
// minute. While a transport without any connection waits, that is so from the
// moment of the direct connection, and otherwise once it proves tcp itself. Each
// proof counts once for a claim: when its direct dial fails, it waits for its
// carrier again, and the next proof is the next connection's.
//
// If such a claim still finds no memory, one transport that an extender carries
// moves (startMove): it ends its connection, dials without extenders, and gives
// its carrier's room to the claims that wait once it has connected. It moves
// only while a transport without any connection waits, and when the memory of all
// the carriers that can go admits one of the claims: that transport's, or the one of
// a transport that h3 carries and whose lease comes free next. A carrier over tcp is
// smaller than an h1 claim, so several transports may have to move for one claim, and
// those with the largest carriers do first. There is no memory to dial first and end
// the old connection after: the direct dial needs an h1 claim's bytes, and the
// claims that wait found not even those. One transport moves at a time, the next
// once the new connection has proven tcp too. The only connected transport of a
// device never moves.
//
// Networks also let connections live that were made before, and block new ones. So
// when the direct dial of a move fails, no connection from before it proves tcp any more
// (failMove). The transports that extenders carry then look for tcp for those that wait
// without any connection (startProbe), and the next one moves by a newer proof.
//
// A move that fails, or a proof whose connection is lost soon, may show that tcp
// does not do for this device what the extender does. No transport moves, and no
// proof counts, for a delay that grows from one such loss to the next (stopMoves),
// or until a direct connection has lasted or the network changes (noteDirectLasted,
// startOnNewNetwork). The claims that waited for h1 alone wait for their carriers again.
// The budget keeps the memory for h1 with its extender for the transport that had
// moved, until that one is back, its direct connection has lasted, or the moves go
// on (returnRoomLocked).
//
// All of it is guarded by the root's mutex, and kept on the claim of the
// device's own budget (owner).

// The state of one h1 claim's transport between its extender and h1 alone.
type platformTransportBudgetExtenderMove struct {
	// its strategy may connect without an extender
	canDialDirect bool
	// it is connected without one, and has been for long enough to prove tcp
	provable, proven bool
	// the number of its last dial, and once connected of that connection
	sequence uint64
	// the count of the budget's proofs when it last dialed or went by one
	seenProofCount uint64
	// it waits for h1 alone because of a proof, and before that for a carrier of
	// this size too
	goesDirect           bool
	leftCarrierByteCount ByteCount
	// it left its extender: its direct dial is not over, and then the connection
	// that dial made has not proven itself
	moving, unproven bool
	// it left its extender, and its direct connection has not lasted for
	// H1MoveTrialTimeout, or was lost before that and it is not back yet
	trial bool
	// its extender connected it when the network changed, and it dials with the
	// room of the carrier on the new one. Of an h3 lease, h3 was dialing, and does
	// on the new network with a turn of its own (keepRoomsLocked)
	keepsRoom bool
}

// The claim's transport is about to dial h1, and may connect without an extender.
func (self *platformTransportBudgetReservation) noteDial(canDialDirect bool) {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.move.canDialDirect = canDialDirect
	self.move.seenProofCount = self.budget.directProofCount
	self.budget.directSequence += 1
	self.move.sequence = self.budget.directSequence
	self.setDialingLocked(true)
}

// Notes whether the claim's transport may connect without an extender, and returns
// whether that changed since its last dial.
func (self *platformTransportBudgetReservation) setCanDialDirect(canDialDirect bool) (changed bool) {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	changed = self.move.canDialDirect != canDialDirect
	if changed {
		self.move.canDialDirect = canDialDirect
		self.budget.notifyCarrierRulesLocked()
	}
	return
}

// The transport has been connected without an extender for long enough: tcp
// works. Nothing when that connection is over.
func (self *platformTransportBudgetReservation) proveDirect() {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || !self.move.provable {
		return
	}
	self.move.proven, self.move.unproven = true, false
	budget.noteDirectProofLocked()
}

func (self *PlatformTransportBudget) noteDirectProofLocked() {
	self.directProofCount += 1
	if self.carrierClaimCount == 0 && self.probe == nil {
		return
	}
	for candidate := range self.reservations {
		candidate.takeDirectProofLocked()
	}
	self.notifyChangedLocked()
}

// The transport's connection ended, and with it what it proved.
func (self *platformTransportBudgetReservation) endDirectProof() {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.move.provable, self.move.proven, self.move.unproven = false, false, false
}

// Whether the transport's connection proves tcp now.
func (self *platformTransportBudgetReservation) provesDirectLocked() bool {
	return self.move.proven && !self.isPastDirectLocked()
}

// Whether the transport is still connected without an extender from before the direct
// dial of a move that failed.
func (self *platformTransportBudgetReservation) isPastDirectLocked() bool {
	return self.move.provable && self.move.sequence <= self.budget.pastDirectSequence
}

func (self *PlatformTransportBudget) hasPastDirectLocked() bool {
	for candidate := range self.reservations {
		if candidate.isPastDirectLocked() {
			return true
		}
	}
	return false
}

// Whether a transport of this budget is connected without an extender, and has
// been for long enough, and no move has failed since.
func (self *PlatformTransportBudget) isDirectProvenLocked() bool {
	if self.movesStopped {
		return false
	}
	if self.probe != nil && self.probe.proven {
		return true
	}
	for candidate := range self.reservations {
		if candidate.provesDirectLocked() {
			return true
		}
	}
	return false
}

// Makes an h1 claim that was given back for a carrier wait for h1 alone, once
// for each proof that is newer than its last dial.
func (self *platformTransportBudgetReservation) takeDirectProofLocked() {
	budget := self.budget
	if self.class != platformTransportBudgetH1 || self.acquired || !self.givenBack || !self.move.canDialDirect ||
		self.move.seenProofCount == budget.directProofCount || !budget.isDirectProvenLocked() {
		return
	}
	self.move.seenProofCount = budget.directProofCount
	if !self.move.goesDirect {
		self.move.goesDirect = true
		self.move.leftCarrierByteCount = self.carrierByteCount
	}
	self.turnOver = false
	for claim := self; claim != nil; claim = claim.parent {
		claim.carrierByteCount = 0
	}
}

// Whether this h3 lease connects no transport while tcp works.
func (self *platformTransportBudgetReservation) isSpareLocked() bool {
	if h1Claim := self.transportH1Claim; h1Claim != nil &&
		(h1Claim.move.proven || h1Claim.move.provable && self.budget.isDirectProvenLocked() && self.budget.waitsWithoutConnectionLocked()) {
		return true
	}
	return self.connectedModeCount == 0 && !self.reconnecting
}

// Whether a transport that neither h1 nor h3 connects waits for its h1 claim.
func (self *PlatformTransportBudget) waitsWithoutConnectionLocked() bool {
	for candidate := range self.reservations {
		if candidate.class == platformTransportBudgetH1 && candidate.waiting && !candidate.isCarriedByH3Locked() {
			return true
		}
	}
	return false
}

// Whether a proof is why the claim was admitted.
func (self *platformTransportBudgetReservation) goesDirect() bool {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return self.move.goesDirect
}

// The transport dials now: whether it leaves the extenders out, for a move or
// because of a proof, which counts for this one dial.
func (self *platformTransportBudgetReservation) startDirectDial() (moving bool, direct bool) {
	if self == nil {
		return false, false
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	moving = self.move.moving
	direct = moving || self.move.goesDirect
	self.move.goesDirect = false
	return
}

// Whether the transport of this h1 claim, which an extender carries, ends its
// connection for a direct one now. The move is over with setConnected, endMove
// or stopMoves, and the claim keeps its carrier's room until then.
func (self *platformTransportBudgetReservation) startMove() bool {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if !budget.isDirectProvenLocked() || !self.canMoveLocked() || 0 < len(budget.root.closingClaims) {
		return false
	}
	for candidate := range budget.reservations {
		if candidate.move.moving || candidate.move.unproven ||
			0 < budget.moveStopDelay && candidate.connected && candidate.move.trial {
			// one at a time, and after a stop the next one once a direct
			// connection has lasted
			return false
		}
		if budget.rateLimited && candidate.class == platformTransportBudgetH1 && candidate.acquired && !candidate.connected && candidate.dialing {
			// that one shows when the platform takes connections again
			return false
		}
		if candidate.acquired && candidate.preemptRequested {
			// memory is about to come free
			return false
		}
	}
	if budget.admitsWaitingH1Locked() || !budget.movesConnectWaitingH1Locked() {
		return false
	}
	for candidate := range budget.reservations {
		if self.carrierUsedByteCount < candidate.carrierUsedByteCount && candidate.canMoveLocked() {
			// fewer have to move when that one does
			return false
		}
	}
	self.move.moving = true
	// what it waits for if tcp does not hold
	self.turnCarrierByteCount = max(self.turnCarrierByteCount, self.carrierUsedByteCount)
	return true
}

// The claim was not admitted, and it is new that its owner waits for it: one that
// waits already wakes nobody when it asks again, or those that wait would wake each
// other in turn. Transports leave their extenders only for one that waits, so those
// that extenders carry are to look again when tcp is proven by now. Later the proof
// wakes them, and one of them looks for it when that one cannot (isFirstWaitLocked), or
// when the direct connections are from before a move that failed (failMove).
func (self *platformTransportBudgetReservation) wakeMovesLocked() {
	if self.class == platformTransportBudgetH1 &&
		(self.budget.isDirectProvenLocked() || self.isFirstWaitLocked() || self.budget.hasPastDirectLocked()) {
		self.budget.notifyCarrierRulesLocked()
	}
}

// Whether a transport waits for its first h1 claim. Its runner starts with the claim,
// so it cannot look for tcp itself.
func (self *platformTransportBudgetReservation) isFirstWaitLocked() bool {
	return self.class == platformTransportBudgetH1 && self.waiting && !self.owner.givenBack && !self.isCarriedByH3Locked()
}

func (self *PlatformTransportBudget) hasFirstWaitLocked() bool {
	for candidate := range self.reservations {
		if candidate.isFirstWaitLocked() {
			return true
		}
	}
	return false
}

// Whether an extender carries the transport of this h1 claim, it may dial without
// one, and it is not the only connected transport.
func (self *platformTransportBudgetReservation) canMoveLocked() bool {
	if self.closed || !self.acquired || !self.connected || self.carrierUsedByteCount == 0 || !self.move.canDialDirect {
		return false
	}
	for candidate := range self.budget.reservations {
		switch candidate.class {
		case platformTransportBudgetH1:
			if candidate != self && candidate.connected {
				return true
			}
		case platformTransportBudgetH3Auto:
			if candidate.acquired && 0 < candidate.connectedModeCount && candidate.transportH1Claim != self {
				return true
			}
		}
	}
	return false
}

// Whether a transport without any connection waits, and the memory of the carriers of
// all transports that can move, one after the other, admits a claim that waits.
func (self *PlatformTransportBudget) movesConnectWaitingH1Locked() bool {
	if !self.waitsWithoutConnectionLocked() {
		return false
	}
	moves := []*platformTransportBudgetReservation{}
	for candidate := range self.reservations {
		if candidate.canMoveLocked() {
			moves = append(moves, candidate)
		}
	}
	return 0 < len(moves) && self.movesAdmitWaitingH1Locked(moves)
}

// A connection that carries nothing and shows whether tcp works
// (transport_h1_direct_probe.go).
type platformTransportBudgetProbe struct {
	// it has been up for long enough to prove tcp
	proven bool
	// a transport that an extender carries made it, for one that waits
	forOthers bool
}

// Whether the transport of this h1 claim is to probe tcp now. It waits for h1 alone
// and has no connection, or an extender carries it and another transport waits for
// its first claim, or without any connection beside direct ones that prove nothing. A
// transport could leave its extender for the one that waits if tcp were proven, and
// none dials h1 without an extender, which would show the same. One that is held has
// its claim too, and does not dial. One probe at a time; the next after a delay that
// doubles from minDelay to maxDelay until the network changes. Without a probe, returns
// how long to wait before asking again, zero for until the budget changes.
func (self *platformTransportBudgetReservation) startProbe(minDelay time.Duration, maxDelay time.Duration) (*platformTransportBudgetProbe, time.Duration) {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	forOthers := self.canMoveLocked() &&
		(budget.hasFirstWaitLocked() || budget.hasPastDirectLocked() && budget.waitsWithoutConnectionLocked())
	if self.closed || !forOthers && (!self.waiting || 0 < self.carrierByteCount || !self.move.canDialDirect || self.isCarriedByH3Locked()) ||
		budget.movesStopped || budget.probe != nil || budget.isDirectProvenLocked() {
		return nil, 0
	}
	for candidate := range budget.reservations {
		if candidate.class == platformTransportBudgetH1 && candidate.acquired && !candidate.connected && candidate.dialing && candidate.move.canDialDirect {
			return nil, 0
		}
	}
	if !budget.movesConnectWaitingH1Locked() {
		return nil, 0
	}
	if delay := time.Until(budget.probeTime); 0 < delay {
		return nil, delay
	}
	budget.probeDelay = max(minDelay, min(2*budget.probeDelay, maxDelay))
	budget.probeTime = time.Now().Add(budget.probeDelay)
	budget.probe = &platformTransportBudgetProbe{forOthers: forOthers}
	return budget.probe, 0
}

// The probe's connection has been up for long enough: tcp works. Nothing when it
// is over.
func (self *PlatformTransportBudget) proveByProbe(probe *platformTransportBudgetProbe) {
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	if self.probe == probe {
		probe.proven = true
		self.noteDirectProofLocked()
	}
}

// The probe's connection ended, or there was none.
func (self *PlatformTransportBudget) endProbe(probe *platformTransportBudgetProbe) {
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	if self.probe == probe {
		self.probe = nil
		self.notifyChangedLocked()
	}
}

// The network ended the probe's connection soon. When it had proven tcp, that stops
// the moves, as the loss of a transport's connection does.
func (self *PlatformTransportBudget) loseProbe(probe *platformTransportBudgetProbe, minStopDelay time.Duration, maxStopDelay time.Duration) {
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	if self.probe == probe && probe.proven {
		self.stopMovesLocked(minStopDelay, maxStopDelay)
	}
}

func (self *PlatformTransportBudget) isProbeProven(probe *platformTransportBudgetProbe) bool {
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	return self.probe == probe && probe.proven
}

// Whether nothing depends on the probe any more: a transport's own connection
// proves tcp, or the moves were stopped, or the network changed, or it was made for
// one that waits, and none does and none dials or is about to prove tcp any more. Until
// then, returns when to ask again.
func (self *PlatformTransportBudget) isProbeOver(probe *platformTransportBudgetProbe) (over bool, notify <-chan struct{}) {
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	if self.probe != probe || self.movesStopped {
		return true, nil
	}
	dials := false
	for candidate := range self.reservations {
		if candidate.provesDirectLocked() {
			return true, nil
		}
		dials = dials || candidate.move.moving || candidate.move.provable && !candidate.isPastDirectLocked() ||
			candidate.class == platformTransportBudgetH1 && candidate.acquired && !candidate.connected && candidate.dialing
	}
	if probe.forOthers && !dials && !self.waitsWithoutConnectionLocked() {
		return true, nil
	}
	return false, self.root.notify
}

// Whether the budget has the memory for an h1 claim that waits. The one of a
// transport that h3 carries may be the only one that the room for it admits.
func (self *PlatformTransportBudget) admitsWaitingH1Locked() bool {
	for candidate := range self.reservations {
		if candidate.class == platformTransportBudgetH1 && candidate.waiting && candidate.canAcquireHierarchyLocked() {
			return true
		}
	}
	return false
}

// The same once the transports of these h1 claims have left their extender carriers.
// This is about the memory, and not about whose turn it is now: a claim that is behind
// an h3 lease has its turn after that lease's dial.
func (self *PlatformTransportBudget) movesAdmitWaitingH1Locked(h1Claims []*platformTransportBudgetReservation) bool {
	for candidate := range self.reservations {
		if candidate.turnOver && candidate.class == platformTransportBudgetH1 && candidate.waiting {
			candidate.turnOver = false
			defer func() { candidate.turnOver = true }()
		}
	}
	for _, h1Claim := range h1Claims {
		for claim := h1Claim; claim != nil; claim = claim.parent {
			budget, usedByteCount := claim.budget, claim.budget.usedByteCount
			carrierByteCount, carrierUsedByteCount := claim.carrierByteCount, claim.carrierUsedByteCount
			defer func() {
				budget.usedByteCount = usedByteCount
				claim.carrierByteCount, claim.carrierUsedByteCount = carrierByteCount, carrierUsedByteCount
			}()
			budget.usedByteCount = usedByteCount.subtractByteCount(carrierUsedByteCount)
			claim.carrierByteCount, claim.carrierUsedByteCount = 0, 0
		}
	}
	return self.admitsWaitingH1Locked()
}

// The bytes that the budget keeps for a transport to return to its extender,
// once the moves are stopped. Zero for one that did not move.
func (self *platformTransportBudgetReservation) returnRoomLocked() (byteCount ByteCount) {
	if !self.move.trial || !self.budget.movesStopped {
		return 0
	}
	byteCount = max(0, self.turnCarrierByteCount-self.carrierUsedByteCount)
	if !self.acquired {
		byteCount += self.byteCount
	}
	return
}

// Whether the transport of this h1 claim, whose direct connection was lost soon, is
// to leave its memory to others: h3 carries it, or one that had moved lacks memory
// to return to its extender.
func (self *platformTransportBudgetReservation) leavesMemory() bool {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	if self.isCarriedByH3Locked() {
		return true
	}
	for claim := self; claim != nil; claim = claim.parent {
		returns, required := false, claim.budget.usedByteCount
		for candidate := range claim.budget.reservations {
			if byteCount := candidate.returnRoomLocked(); candidate != claim && 0 < byteCount {
				returns, required = true, required.addByteCount(byteCount)
			}
		}
		if returns && !required.fits(claim.budget.admissionByteCountLocked()) {
			return true
		}
	}
	return false
}

// The direct connection of a transport that had moved has lasted, or its owner
// ended it, and it needs no way back.
func (self *platformTransportBudgetReservation) endMoveTrial() {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.move.trial {
		self.move.trial = false
		budget.notifyChangedLocked()
	}
}

// The platform answered an h1 dial that it had too many. Until it takes one again, and
// while a transport dials that would show it, none leaves its extender: that one would
// be without a connection for as long as the limit lasts.
func (self *platformTransportBudgetReservation) noteRateLimited() {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.budget.rateLimited = true
}

func (self *platformTransportBudgetReservation) isRateLimited() bool {
	if self == nil {
		return false
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return self.budget.rateLimited
}

// Ends the move without a verdict: the dial was canceled, or the platform
// refused the credential.
func (self *platformTransportBudgetReservation) endMove() {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	if self.move.moving {
		self.move.moving = false
		// another one may move now
		self.budget.notifyCarrierRulesLocked()
	}
}

// A direct connection has lasted for H1MoveTrialTimeout: tcp works for good. A
// transport that had moved needs no way back, and the moves go on if they were
// stopped. A connection from before the direct dial of a move failed says nothing about
// that. Nothing when the connection is over.
func (self *platformTransportBudgetReservation) noteDirectLasted() {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || !self.move.provable {
		return
	}
	if self.move.trial {
		self.move.trial = false
		budget.notifyChangedLocked()
	}
	if self.isPastDirectLocked() {
		return
	}
	budget.moveStopDelay = 0
	budget.endMoveStopLocked()
}

// The direct dial of a move failed, which stops the moves (stopMoves). It also says
// more about tcp than a connection that was made before it and lives on: those prove
// nothing any more, and nobody moves until a newer one has. When it was the platform
// that takes no more connections for now, tcp works.
func (self *platformTransportBudgetReservation) failMove(minDelay time.Duration, maxDelay time.Duration, rateLimited bool) {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	self.move.moving = false
	if !rateLimited {
		budget.pastDirectSequence = max(budget.pastDirectSequence, self.move.sequence)
	}
	budget.stopMovesLocked(minDelay, maxDelay)
}

// tcp did not hold: the direct dial of a move failed (failMove), or a connection that
// had proven it was lost soon. No transport of the budget moves for a delay, which
// doubles from minDelay to maxDelay from stop to stop, and the claims that wait for
// h1 alone because of a proof wait for the carriers they were given back for. The
// stop also ends with the network (startOnNewNetwork), or once a direct connection has
// lasted, which ends the growth of the delay too (noteDirectLasted).
//
// One network cuts every direct connection, and on it each stop that ends costs a
// transport the connection of its extender. On another one connection was lost by
// chance, as when the platform restarts, and there the transports without memory
// have no connection until the stop ends.
func (self *platformTransportBudgetReservation) stopMoves(minDelay time.Duration, maxDelay time.Duration) {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	self.move.moving = false
	budget.stopMovesLocked(minDelay, maxDelay)
}

func (self *PlatformTransportBudget) stopMovesLocked(minDelay time.Duration, maxDelay time.Duration) {
	// connections that are lost during a stop, as with the one that began it, do
	// not make it longer
	if !self.movesStopped && 0 < minDelay {
		self.moveStopDelay = max(minDelay, min(2*self.moveStopDelay, maxDelay))
		var timer *time.Timer
		timer = time.AfterFunc(self.moveStopDelay, func() {
			self.root.mutex.Lock()
			defer self.root.mutex.Unlock()
			if self.moveStopTimer == timer {
				self.endMoveStopLocked()
			}
		})
		self.moveStopTimer = timer
	}
	self.movesStopped = true
	for candidate := range self.reservations {
		if !candidate.move.goesDirect || candidate.acquired {
			continue
		}
		candidate.move.goesDirect = false
		for claim := candidate; claim != nil; claim = claim.parent {
			claim.carrierByteCount = candidate.move.leftCarrierByteCount
		}
	}
	for candidate := range self.reservations {
		candidate.chooseRoomLocked()
	}
	self.notifyChangedLocked()
}

// On the same network transports may leave their extenders again. One that is
// connected without an extender proves tcp anew.
func (self *PlatformTransportBudget) endMoveStopLocked() {
	if !self.clearMoveStopLocked() {
		return
	}
	if self.isDirectProvenLocked() {
		self.noteDirectProofLocked()
	}
	self.notifyChangedLocked()
}

// Returns whether the moves were stopped.
func (self *PlatformTransportBudget) clearMoveStopLocked() bool {
	if self.moveStopTimer != nil {
		self.moveStopTimer.Stop()
		self.moveStopTimer = nil
	}
	stopped := self.movesStopped
	self.movesStopped = false
	return stopped
}

func (self *platformTransportBudgetReservation) areMovesStopped() bool {
	if self == nil {
		return false
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return self.budget.movesStopped
}

// The network changed: what was proven and what failed was the old one's.
func (self *platformTransportBudgetReservation) startOnNewNetwork() {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.budget.moveStopDelay = 0
	self.budget.rateLimited = false
	if stopped := self.budget.clearMoveStopLocked(); stopped || self.budget.probe != nil {
		self.budget.probe = nil
		self.budget.notifyChangedLocked()
	}
	self.budget.probeTime, self.budget.probeDelay = time.Time{}, 0
	self.startAnewLocked()
}

// The transport dials anew on the same network, as after a network change.
func (self *platformTransportBudgetReservation) startAnew() {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.startAnewLocked()
}

func (self *platformTransportBudgetReservation) startAnewLocked() {
	self.keepRoomsLocked()
	self.move.moving, self.move.goesDirect, self.move.trial = false, false, false
	self.move.provable, self.move.proven, self.move.unproven = false, false, false
}

// On a new network nobody knows what works, and every transport is to dial h1 at
// once. For that the carriers' rooms and the h3 dials of the old network keep only
// the memory that all h1 claims leave, and one of each has it in any case: where
// tcp does not work, those two connect the device first. h3 that connected its
// transport until now keeps its lease as after any break. No h1 dial of this
// network has failed, so the claim is behind no lease. Without a carrier the claims
// go before the leases as it is.
func (self *platformTransportBudgetReservation) keepRoomsLocked() {
	if self.budget.carrierClaimCount == 0 {
		return
	}
	self.turnOver = false
	keepsRoom := self.move.keepsRoom || self.connected && 0 < self.carrierUsedByteCount
	self.move.keepsRoom = false
	self.move.keepsRoom = keepsRoom && self.leavesClaimsLocked()
	lease := self.transportLease
	if lease == nil || !lease.acquired || lease.isProtectedLeaseLocked() {
		return
	}
	lease.move.keepsRoom = false
	lease.move.keepsRoom = lease.leavesClaimsLocked()
	if !lease.move.keepsRoom {
		lease.turnOver = true
		self.budget.notifyChangedLocked()
	}
}

// Whether h3 connects the transport of this lease, or did until its present turn.
func (self *platformTransportBudgetReservation) isProtectedLeaseLocked() bool {
	return 0 < self.connectedModeCount || self.reconnecting
}

// Whether the budget has the room of this h1 claim's carrier, or the bytes of this
// h3 lease, beside the h1 claims of all its transports and what the others keep on
// the new network. The first of its kind has it in any case.
func (self *platformTransportBudgetReservation) leavesClaimsLocked() bool {
	first, required := true, platformTransportBudgetBytes{}
	for candidate := range self.budget.reservations {
		keeps := candidate != self && candidate.move.keepsRoom
		switch candidate.class {
		case platformTransportBudgetH1:
			required = required.addByteCount(candidate.byteCount)
			if keeps || candidate == self {
				required = required.addByteCount(max(candidate.carrierByteCount, candidate.carrierUsedByteCount))
			}
		case platformTransportBudgetH3Auto:
			keeps = candidate != self && candidate.acquired && (candidate.move.keepsRoom || candidate.isProtectedLeaseLocked())
			if keeps || candidate == self {
				required = required.addByteCount(candidate.byteCount)
			}
		default:
			continue
		}
		if keeps && candidate.class == self.class {
			first = false
		}
	}
	return first || required.fits(self.budget.admissionByteCountLocked())
}

func (self *platformTransportBudgetReservation) keepsRoomOnNewNetwork() bool {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return self.move.keepsRoom
}

// Whether this h1 claim need not wait for its extender's carrier any longer than
// the first delay: neither h1 nor h3 connects any transport of the budget, and
// another transport dials its extender. Without such a dial this claim waits on,
// and is the next one: the claims for h1 alone would take all memory that comes
// free, and a working extender would not be found.
func (self *platformTransportBudgetReservation) leavesExtenderToOthers() bool {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	for candidate := range self.budget.reservations {
		if candidate.connected || 0 < candidate.connectedModeCount {
			return false
		}
	}
	return self.isTurnTakenLocked()
}

// The size of the carrier that this h1 claim was last given back for.
func (self *platformTransportBudgetReservation) lastCarrierByteCount() ByteCount {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return self.turnCarrierByteCount
}

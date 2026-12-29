package connect

// platform_transport_budget_h3_lease.go -- what an h1 claim that was given back
// may take from the h3 leases of Auto transports.
//
// Auto ranks h1 above h3, so a transport that h3 carries goes on dialing h1. On
// a network that blocks tcp and has an extender that does not answer, none of
// those dials connects. An h1 claim is ahead of every optional h3 lease and
// revokes them for its bytes, which did no harm while a transport acquired its
// h1 claim once and kept it. Since an h1 claim is given back for its extender
// carrier's memory (platform_transport_budget_carrier_room.go), it asks again
// and again: with the carrier's room, or without for a dial that needs none.
// Each time it took the leases of connected transports, its own among them, for
// a dial that connected nothing, and the leases did not come back while other
// h1 claims waited.
//
// So the two take turns. A lease has a turn from its admission, and another from
// the end of its connection. While the turn lasts and while the lease is
// connected, no h1 claim that was given back revokes it, also once other
// transports connect over h1: a connection is not given for a dial. Its owner
// ends the turn after AutoH3LeaseTurnTimeout without a connection
// (startH3ModeGroup), and then the lease is any h1 claim's again until it
// connects.
//
// The turn of an h1 claim is its dial. A claim that was given back after a dial
// failed lets the leases that wait go first, and of such claims a lease leaves
// room for one alone: it has none to leave while another h1 claim dials with as
// much. So h1 is dialed by one transport after another however many h3 carries.
// A lease leaves the room of every other h1 claim, as before.
//
// For h1 to take over again, the budget keeps the room of one more h1 claim,
// without a carrier, while h3 carries a transport whose h1 claim was given back
// (takeoverClaimLocked). Such a transport dials h1 in it beside its connection,
// out of the order of the claims that wait, and gives its lease back once h1
// has connected. A lease is larger than an h1 claim, so each transport that
// changes over leaves more room to the next, and then to those without a
// connection. No other claim is admitted into that room, also for a transport
// without a connection: h1 would connect that one, and once tcp works no other.
// The leases leave it free from the second one on, before any has connected.
//
// h3 goes on carrying a transport while its lease has the turn that follows the
// end of its connection (reconnecting). A network change ends every connection
// at once, and h3 is back a moment later. Without this the budget had no
// transport that h3 carries in between, and the h1 claims of other transports
// took the room to take over: h3 connected its transports again, no lease could
// be revoked, and none of them came to h1 on a network on which tcp works.
//
// An h1 claim that was never given back revokes every lease but one whose h3
// connection is the only one of its transport. A transport that h3 carries takes its
// h1 claim when the h1 connection has its routes, and its lease is free then.
//
// All of it is guarded by the root's mutex, and kept on the claim of the
// device's own budget (owner), whose levels share one carrier.

// Names the Auto h3 lease of the transport that this h1 claim is of.
func (self *platformTransportBudgetReservation) setTransportLease(lease *platformTransportBudgetReservation) {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.transportLease = lease
	if lease != nil {
		lease.transportH1Claim = self
	}
}

// Whether h1 connects the transport of this h3 lease, which stands down then.
func (self *platformTransportBudgetReservation) isSupersededLocked() bool {
	h1Claim := self.owner.transportH1Claim
	return h1Claim != nil && h1Claim.connected
}

// Whether h3 connects the transport of this h1 claim, or did until its lease's
// present turn.
func (self *platformTransportBudgetReservation) isCarriedByH3Locked() bool {
	lease := self.owner.transportLease
	return lease != nil && lease.acquired && (0 < lease.connectedModeCount || lease.reconnecting)
}

// Marks one of the lease's h3 modes connected, or no longer. Its next turn
// starts with the end of the connection.
func (self *platformTransportBudgetReservation) setModeConnected(connected bool) {
	if self == nil {
		return
	}
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	if connected {
		self.connectedModeCount += 1
	} else {
		self.connectedModeCount -= 1
	}
	self.startLeaseTurnLocked()
	self.reconnecting = self.connectedModeCount == 0
	// it changes which h1 claims have the room to take over
	self.budget.notifyCarrierRulesLocked()
}

func (self *platformTransportBudgetReservation) startLeaseTurnLocked() {
	self.leaseTurn += 1
	self.turnOver = false
	self.reconnecting = false
}

// The lease's turn, and whether it is running: the lease is acquired and no mode
// of it is connected.
func (self *platformTransportBudgetReservation) currentLeaseTurn() (turn uint64, running bool) {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return self.leaseTurn, self.acquired && self.connectedModeCount == 0 && !self.turnOver
}

// Ends the turn, unless the lease connected or another turn started since.
func (self *platformTransportBudgetReservation) endLeaseTurn(turn uint64) {
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.leaseTurn != turn || !self.acquired || 0 < self.connectedModeCount {
		return
	}
	self.turnOver = true
	self.reconnecting = false
	// an h1 claim that was given back may revoke the lease now
	budget.notifyCarrierRulesLocked()
}

// Whether this h1 claim may revoke the h3 lease. It does not take the only connection
// of a transport.
func (self *platformTransportBudgetReservation) canRevokeLeaseLocked(lease *platformTransportBudgetReservation) bool {
	carries := 0 < lease.owner.connectedModeCount && !lease.isSupersededLocked()
	return !self.owner.givenBack && !carries || lease.owner.turnOver ||
		self.owner.move.goesDirect && lease.owner.isSpareLocked()
}

// The h1 claim whose room this claim leaves free for a transport that h3 carries
// to dial h1 in, nil for none: while such a transport dials in it, and for the
// claims that may take it. Those are the claims of the transports that h3
// carries, and the ones that were never given back or have a fixed place. A
// lease leaves the room free for every other lease, which may connect yet.
func (self *platformTransportBudgetReservation) takeoverClaimLocked() (takeover *platformTransportBudgetReservation) {
	if self.budget.carrierClaimCount == 0 {
		return nil
	}
	switch self.class {
	case platformTransportBudgetH3Auto, platformTransportBudgetExtender:
	case platformTransportBudgetH1:
		if !self.owner.givenBack || self.isCarriedByH3Locked() {
			return nil
		}
	default:
		return nil
	}
	for candidate := range self.budget.reservations {
		switch {
		case candidate.isTakingOverLocked():
			return nil
		case candidate.class == platformTransportBudgetH1 && !candidate.acquired && candidate.owner.givenBack &&
			(candidate.isCarriedByH3Locked() ||
				self.class == platformTransportBudgetH3Auto && candidate.owner.transportLease != nil && candidate.owner.transportLease.acquired) &&
			(takeover == nil || takeover.byteCount < candidate.byteCount):
			takeover = candidate
		}
	}
	return
}

// Whether this h1 claim dials in the room for a takeover.
func (self *platformTransportBudgetReservation) isTakingOverLocked() bool {
	return self.class == platformTransportBudgetH1 && self.acquired && !self.connected && self.owner.givenBack &&
		self.carrierByteCount == 0 && self.isCarriedByH3Locked()
}

// Whether this h1 claim is the next to take the room for a takeover, whichever
// claims are before it in the order of all: they leave it free.
func (self *platformTransportBudgetReservation) takesOverLocked() bool {
	if !self.canTakeOverLocked() {
		return false
	}
	for candidate := range self.budget.reservations {
		if candidate.isTakingOverLocked() {
			return false
		}
		if candidate.waiting && candidate.canTakeOverLocked() && (candidate.priority < self.priority ||
			candidate.priority == self.priority && candidate.sequence < self.sequence) {
			return false
		}
	}
	return true
}

// Whether this h1 claim waits for h1 alone, beside the h3 that carries its
// transport.
func (self *platformTransportBudgetReservation) canTakeOverLocked() bool {
	return self.class == platformTransportBudgetH1 && !self.acquired && self.owner.givenBack &&
		self.carrierByteCount == 0 && self.isCarriedByH3Locked()
}

// Whether this h1 claim had its turn: it was given back, and its last dial
// failed.
func (self *platformTransportBudgetReservation) isTurnOverLocked() bool {
	return self.owner.givenBack && self.owner.turnOver
}

// Whether another h1 claim dials with as much memory as this one's turn takes,
// which comes free when that dial fails. It has a carrier's room, which a
// transport that is held or stands down does not keep.
func (self *platformTransportBudgetReservation) isTurnTakenLocked() bool {
	if self.budget.carrierClaimCount == 0 {
		return false
	}
	for candidate := range self.budget.reservations {
		if candidate.class == platformTransportBudgetH1 && candidate.acquired && !candidate.connected && 0 < candidate.carrierByteCount &&
			self.byteCount+self.owner.turnCarrierByteCount <= candidate.byteCount+candidate.carrierByteCount {
			return true
		}
	}
	return false
}

// Whether an h3 lease that waits is admitted before this h1 claim, which had
// its turn. A lease whose transport is connected over h1 has no use for it.
func (self *platformTransportBudgetReservation) isBehindLeaseLocked() bool {
	if !self.isTurnOverLocked() {
		return false
	}
	for candidate := range self.budget.reservations {
		if candidate.class == platformTransportBudgetH3Auto && candidate.waiting && !candidate.deferred &&
			!candidate.isSupersededLocked() && candidate.owner.canAcquireHierarchyLocked() {
			return true
		}
	}
	return false
}

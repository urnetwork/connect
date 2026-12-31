package connect

import (
	"crypto/sha256"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A refused carrier contributes only copied scalar facts. Its bytes return to
// the caller immediately; the receive worker alone may replace tentative hold
// owners. One pending proposal and one funded retry are bounded per sequence.
type receiveMemoryPressureRequest struct {
	messageId        Id
	contractId       Id
	contractProof    [32]byte
	sequenceNumber   uint64
	queueByteCount   ByteCount
	messageByteCount ByteCount
	contractIdSet    bool
	contractFrameSet bool
	head             bool
	decrypted        bool
	// a head with a contract, as it opens a sequence
	opening bool
	// queueByteCount is only what the message takes decoded, not its way on
	part bool
	// the next message, refused at an earlier copy already
	again bool
}

// The RX root lock guards this state. The worker validates and installs active;
// ingress can consume it only for its exact identity. A real owner keeps its
// borrowed credit associated until worker adoption or actual buffer return.
type receiveMemoryPressure struct {
	pending           receiveMemoryPressureRequest
	pendingSet        bool
	active            receiveMemoryPressureRequest
	activeSet         bool
	ready             bool
	reservedByteCount ByteCount
	// what is reserved is only what the message takes decoded, not its way on
	part              bool
	owner             *decodedPackOwner
	borrowedByteCount ByteCount
	// Set only around a synchronous worker-owned tentative return. The release
	// path clears it before that owner's storage can reenter its pool.
	reclaimOwner *decodedPackOwner
}

func (self *ReceiveSequence) requestReceiveMemoryPressure(scan receiveMemoryPackScan, decrypted bool) {
	if !scan.loanSafe || scan.compatibility || scan.nack || scan.contractAhead ||
		scan.hasEncryptedControl || scan.queueCostInvalid() ||
		self.receiveBufferSettings.ReceiveHoldPolicy != ReceiveHoldCommittedPrefix {
		return
	}
	budget := self.receiveQueue.budget
	if budget == nil || !self.receiveQueue.lifetimeBudget {
		return
	}
	request := receiveMemoryPressureRequest{messageId: scan.messageId, contractId: scan.contractId,
		sequenceNumber: scan.sequenceNumber, queueByteCount: scan.retainedByteCount,
		messageByteCount: scan.messageByteCount, contractIdSet: scan.contractIdSet, head: scan.head,
		contractFrameSet: scan.contractFrameSet, contractProof: scan.contractProof, decrypted: decrypted,
		opening: scan.head && scan.contractFrameSet && scan.contractFrameType == int32(protocol.MessageType_TransferContract)}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	state := &self.memoryPressure
	whole := request.queueByteCount
	if self.client != nil && self.client.reliableProviderIngress.Load() {
		whole = addReceiveQueueByteCount(whole, scan.deliveryByteCount())
	}
	if self.othersKeepRoomWithLock(root) {
		// Only the whole room helps the message then.
		request.queueByteCount = whole
	} else {
		request.part = request.queueByteCount < whole
	}
	if self.holdPromise.closed || self.ctx.Err() != nil || request.sequenceNumber < self.holdPromise.ingressFloor ||
		self.receiveIngressDuplicateWithLock(request.messageId, request.sequenceNumber) ||
		state.pendingSet && state.pending.sequenceNumber <= request.sequenceNumber ||
		state.activeSet && (state.active.sequenceNumber < request.sequenceNumber ||
			state.active.sequenceNumber == request.sequenceNumber && (state.active.messageId != request.messageId ||
				request.queueByteCount <= state.active.queueByteCount)) {
		root.admissionLock.Unlock()
		return
	}
	self.noteReceiveMemoryPressureAgainWithLock(&request)
	state.pending, state.pendingSet = request, true
	root.admissionLock.Unlock()
	// Reuse the existing worker-control edge. An empty close request does not
	// close a sequence, and the pressure handler never extends a gap deadline.
	select {
	case self.closeNotify <- struct{}{}:
	default:
	}
}

// The receive worker may discover additional downstream custody after a
// pressure-backed retry has paid for decoding. Preserve the actual retry's
// authority, not the old proposal's proof, because contract registration has
// not run yet. Its owner must return normally before the worker can reclaim
// any further tentative capacity for this larger exact request.
func (self *ReceiveSequence) requestReceiveMemoryGrowth(item *receiveItem, additional ByteCount) {
	if item == nil || additional <= 0 || !item.ack || item.contractAhead ||
		item.decodedOwner == nil || self.receiveQueue == nil || !self.receiveQueue.lifetimeBudget ||
		self.receiveBufferSettings.ReceiveHoldPolicy != ReceiveHoldCommittedPrefix {
		return
	}
	// Encrypted control has its own admission path. A mixed application retry
	// must not use downstream growth to widen ordinary pressure's authority.
	for _, frame := range item.frames {
		if frame != nil && frame.MessageType == protocol.MessageType_TransferEncryptedControl {
			return
		}
	}
	owner := item.decodedOwner
	pack := &owner.receivePack
	budget := self.receiveQueue.budget
	if budget == nil || item.memoryBudget != budget || item != &owner.receiveItem ||
		!pack.receiveMemoryOwned || pack.ingressSequence != self || pack.Pack == nil || pack.Pack.Nack {
		return
	}
	request := receiveMemoryPressureRequest{
		messageId: item.messageId, sequenceNumber: item.sequenceNumber,
		queueByteCount:   addReceiveQueueByteCount(item.QueueByteCount(), additional),
		messageByteCount: item.MessageByteCount(), head: item.head, decrypted: !item.unwrapped,
	}
	if request.queueByteCount <= item.QueueByteCount() {
		return
	}
	if item.contractId != nil {
		request.contractIdSet, request.contractId = true, *item.contractId
	}
	if item.contractFrame != nil {
		request.contractFrameSet = true
		request.contractProof = sha256.Sum256(item.contractFrame.MessageBytes)
		request.opening = item.head && item.contractFrame.MessageType == protocol.MessageType_TransferContract
	}
	if !self.receiveMemoryPressureAuthorized(request) {
		return
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	state := &self.memoryPressure
	if self.holdPromise.closed || self.ctx.Err() != nil ||
		request.sequenceNumber < self.holdPromise.ingressFloor {
		root.admissionLock.Unlock()
		return
	}
	if state.activeSet {
		if state.owner != owner || state.borrowedByteCount <= 0 && pack.ingressLoanByteCount <= 0 ||
			state.active.messageId != request.messageId || state.active.sequenceNumber != request.sequenceNumber ||
			request.queueByteCount <= state.active.queueByteCount ||
			state.pendingSet && (state.pending.sequenceNumber < request.sequenceNumber ||
				state.pending.sequenceNumber == request.sequenceNumber &&
					(state.pending.messageId != request.messageId || state.pending.queueByteCount >= request.queueByteCount)) {
			root.admissionLock.Unlock()
			return
		}
	} else if self.othersKeepRoomWithLock(root) {
		// Only the whole room helps this message then. Its copy returns what it
		// took, and the worker asks for all of it.
		if state.pendingSet {
			root.admissionLock.Unlock()
			return
		}
	} else {
		// A fresh decode can fit every time while its downstream claim never
		// fits. Associate its already-paid roots with this exact retry before
		// their normal return, so recovery does not require a decode refusal.
		// Never replace another proposal or borrow a reservation twice.
		if pack.ingressLoanByteCount < 0 || item.QueueByteCount() < pack.ingressLoanByteCount ||
			state.owner != nil || state.reservedByteCount != 0 || state.borrowedByteCount != 0 ||
			state.reclaimOwner != nil || state.pendingSet {
			root.admissionLock.Unlock()
			return
		}
		current := request
		current.queueByteCount = item.QueueByteCount()
		state.active, state.activeSet, state.ready = current, true, false
		// The existing prefix loan returns to its promise. Only the fresh
		// remainder may also return to this pressure reservation.
		state.owner, state.borrowedByteCount = owner, item.QueueByteCount()-pack.ingressLoanByteCount
		state.part = true
		self.countKeptRoomWithLock()
	}
	self.noteReceiveMemoryPressureAgainWithLock(&request)
	state.pending, state.pendingSet = request, true
	root.admissionLock.Unlock()
	self.markPressureSince(request.messageId)
	select {
	case self.closeNotify <- struct{}{}:
	default:
	}
}

// Root admission lock held. Each refused copy of the next message asks once.
func (self *ReceiveSequence) noteReceiveMemoryPressureAgainWithLock(request *receiveMemoryPressureRequest) {
	if !self.receivesNextWithLock(request.sequenceNumber, request.head) {
		return
	}
	request.again = self.heldHeadRepair.askedMessageId == request.messageId
	self.heldHeadRepair.askedMessageId = request.messageId
}

func (self receiveMemoryPackScan) queueCostInvalid() bool {
	return self.retainedByteCount <= 0 || self.messageByteCount < 0
}

func (self *ReceiveSequence) receiveMemoryPressurePending() bool {
	budget := self.receiveQueue.budget
	if budget == nil {
		return false
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	pending := self.memoryPressure.pendingSet
	root.admissionLock.Unlock()
	return pending
}

// Only the receive worker reads contract/order/held state. A request cannot
// introduce a proof, successor, or future Head reset, and takes nothing that was
// acknowledged. A known contract has already passed MAC/path checks; the
// explicit no-contract policy is separate.
func (self *ReceiveSequence) receiveMemoryPressureAuthorized(request receiveMemoryPressureRequest) bool {
	if self.ctx.Err() != nil || !request.decrypted && self.session != nil && self.session.RequireEncryption() ||
		request.sequenceNumber < self.nextSequenceNumber ||
		self.receiveQueue.GetByMessageId(request.messageId) != nil ||
		self.receiveQueue.GetBySequenceNumber(request.sequenceNumber) != nil {
		return false
	}
	// A sequence that started over has no proof for what it holds either, and
	// only its sender's head brings one.
	if request.opening && self.nextSequenceNumber == 0 && self.receiveContract == nil && len(self.openReceiveContracts) == 0 {
		return true
	}
	if request.head && request.sequenceNumber != self.nextSequenceNumber {
		return false
	}
	contract := self.receiveContract
	if request.contractIdSet {
		contract = self.openReceiveContracts[request.contractId]
	}
	if request.contractFrameSet {
		// Compare only with previously authenticated proof bytes. New, corrupt,
		// or alternate encodings need ordinary funded verification first.
		return contract != nil && !contract.expired() && contract.verifiedReceiveProofSet &&
			contract.verifiedReceiveProof == request.contractProof
	}
	if request.contractIdSet {
		return contract != nil && !contract.expired()
	}
	if contract != nil && !contract.expired() {
		return true
	}
	return self.client.ContractManager().ReceiveNoContract(self.source.SourceId)
}

// Root admission lock held. The room for a contract that is repeated with a held
// message, as far as the refused one can borrow it. Its sender repeats one only with a
// message it has none open before. While the exact next one is missing that happens
// only when an earlier receiver took that one, and the held one takes the room back
// then (takeReceiveHeldHeadRepairOwner).
// The first copy that is refused borrows nothing: often others only pass their messages
// on, and the next copy finds room without it. A connection that took all the room at
// once kept the others waiting, which then got through one after the other.
func (self *ReceiveSequence) receiveMemoryPressureContractCreditWithLock(request receiveMemoryPressureRequest) ByteCount {
	if !request.again || !self.receivesNextWithLock(request.sequenceNumber, request.head) {
		return 0
	}
	return self.heldHeadRepair.reservedByteCount
}

// Called only on the sequence's Run goroutine. Plan the complete replacement
// before removing anything: an oversized request cannot discard a partial hold
// and still fail funding. Committed/SACKed owners are never candidates.
func (self *ReceiveSequence) applyReceiveMemoryPressure() {
	budget := self.receiveQueue.budget
	if budget == nil || !self.receiveQueue.lifetimeBudget {
		return
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	state := &self.memoryPressure
	if !state.pendingSet || state.owner != nil || self.holdPromise.closed {
		root.admissionLock.Unlock()
		return
	}
	request := state.pending
	state.pending, state.pendingSet = receiveMemoryPressureRequest{}, false
	if request.part && self.othersKeepRoomWithLock(root) {
		// Others came to keep room since. The next copy asks for the whole room.
		root.admissionLock.Unlock()
		return
	}
	credit := addReceiveQueueByteCount(state.reservedByteCount, self.receiveMemoryPressurePrefixCreditWithLock(request))
	credit = addReceiveQueueByteCount(credit, self.receiveMemoryPressureContractCreditWithLock(request))
	// What is free counts too: held messages give only the part that lacks. One that
	// was refused because it has to leave the other sequences their room doesn't get it
	// this way.
	if request.head || self.leavesGapFreeRoomWithLock(root, request.sequenceNumber, request.queueByteCount-credit) {
		credit = addReceiveQueueByteCount(credit, max(0, budget.Available()))
	}
	root.admissionLock.Unlock()
	if !self.receiveMemoryPressureAuthorized(request) {
		return
	}

	// The worker is the only heap mutator. This reusable slice only borrows
	// held pointers until this synchronous decision/return batch finishes.
	defer func() { clear(self.heldScratch); self.heldScratch = self.heldScratch[:0] }()
	self.heldScratch = self.receiveQueue.AscendingItems(self.heldScratch)
	_, heldBytes := self.receiveQueue.QueueSize()
	removeCount, gaveWayEnd := 0, uint64(0)
	reclaimByteCount := ByteCount(0)
	fits := func() bool {
		return request.queueByteCount <= credit && (request.sequenceNumber == self.nextSequenceNumber ||
			transferQueueWindowAdmits(heldBytes, request.messageByteCount, self.receiveBufferSettings.ReceiveQueueMaxByteCount))
	}
	for index := len(self.heldScratch) - 1; !fits() && index >= 0; index-- {
		item := self.heldScratch[index]
		if request.sequenceNumber < item.sequenceNumber && (item.committed || item.staysUnderDataPressure()) {
			// One that came for a later hole can lie below acknowledged ones
			// without being acknowledged itself.
			continue
		}
		if item.sequenceNumber <= request.sequenceNumber || !item.ack ||
			item.memoryBudget != budget || item.decodedOwner == nil ||
			!item.decodedOwner.receivePack.receiveMemoryOwned {
			break
		}
		credit = addReceiveQueueByteCount(credit, item.QueueByteCount())
		reclaimByteCount = addReceiveQueueByteCount(reclaimByteCount, item.QueueByteCount())
		heldBytes -= item.MessageByteCount()
		removeCount, gaveWayEnd = removeCount+1, max(gaveWayEnd, item.sequenceNumber+1)
	}
	if !fits() {
		return
	}

	root.admissionLock.Lock()
	// Ingress may have taken the previous exact credit while this worker
	// examined its heap. Keep the earlier proposal for the adoption boundary.
	if state.owner != nil {
		if !state.pendingSet || request.sequenceNumber < state.pending.sequenceNumber {
			state.pending, state.pendingSet = request, true
		}
		root.admissionLock.Unlock()
		return
	}
	if self.holdPromise.closed || self.ctx.Err() != nil ||
		self.receiveIngressDuplicateWithLock(request.messageId, request.sequenceNumber) {
		root.admissionLock.Unlock()
		return
	}
	// Another ingress may have borrowed unprotected prefix credit during the
	// heap scan. Revalidate before publishing the protection or removing a tail.
	currentCredit := addReceiveQueueByteCount(state.reservedByteCount, self.receiveMemoryPressurePrefixCreditWithLock(request))
	free := max(0, request.queueByteCount-addReceiveQueueByteCount(currentCredit, reclaimByteCount))
	// What is free goes first, then the room for a repeated contract.
	contract := min(self.receiveMemoryPressureContractCreditWithLock(request), max(0, free-budget.Available()))
	free -= contract
	if 0 < free && (!request.head && !self.leavesGapFreeRoomWithLock(root, request.sequenceNumber, free) || !budget.tryReserveWithLock(free)) {
		if !state.pendingSet || request.sequenceNumber < state.pending.sequenceNumber {
			state.pending, state.pendingSet = request, true
		}
		root.admissionLock.Unlock()
		return
	}
	self.heldHeadRepair.reservedByteCount -= contract
	self.heldHeadRepair.lentByteCount += contract
	state.reservedByteCount += free + contract
	if 0 < removeCount {
		self.gaveWayEnd = max(self.gaveWayEnd, gaveWayEnd)
	}
	state.active, state.activeSet, state.ready, state.part = request, true, false, request.part
	self.countKeptRoomWithLock()
	root.admissionLock.Unlock()
	self.markPressureSince(request.messageId)
	for index := len(self.heldScratch) - 1; removeCount > 0; index-- {
		item := self.heldScratch[index]
		if item.committed || item.staysUnderDataPressure() {
			continue
		}
		self.receiveQueue.RemoveByMessageId(item.messageId)
		self.client.receiveQueueTentativeEvictionCount.Add(1)
		self.client.receiveQueueTentativeEvictionByteCount.Add(uint64(max(item.MessageByteCount(), 0)))
		self.noteRefusedItem(item)
		root.admissionLock.Lock()
		state.reclaimOwner = item.decodedOwner
		root.admissionLock.Unlock()
		item.messagePoolReturn()
		removeCount--
	}
	root.admissionLock.Lock()
	if state.reclaimOwner != nil {
		root.admissionLock.Unlock()
		panic("tentative owner returned without pressure settlement")
	}
	state.ready = true
	root.admissionLock.Unlock()
}

// Root admission lock held. Whether the room of a full message is free beside the kept
// one, in the receive budget and in each above it: the next copy then finds its room
// without any kept for it.
func (self *ReceiveSequence) needsNoKeptRoomWithLock() bool {
	for budget := self.receiveQueue.budget; budget != nil; budget = budget.parent {
		if !self.leavesFullMessageRoomWithLock(budget, 0) {
			return false
		}
	}
	return true
}

// Since when the stream stands still behind the message that room is now kept
// for: since the first message held behind it came, or, with none, since now.
// Worker only.
func (self *ReceiveSequence) markPressureSince(messageId Id) {
	if !self.pressureSince.IsZero() && self.pressureMessageId == messageId {
		return
	}
	self.pressureMessageId, self.pressureSince = messageId, time.Now()
	if item := self.receiveQueue.PeekFirst(); item != nil && self.nextSequenceNumber < item.sequenceNumber {
		self.pressureSince = self.gapSince(item.receiveTime)
	}
}

// The room kept for a missing message goes back when its gap would have ended, also
// with nothing held behind it, and before that once memory isn't short any more.
// Returns when to look again, zero with no room kept. Called by Run with nothing held.
func (self *ReceiveSequence) expireReceiveMemoryPressure(now time.Time) time.Time {
	budget := self.receiveQueue.budget
	if self.pressureSince.IsZero() || budget == nil {
		return time.Time{}
	}
	deadline, _ := self.gapTimeoutDeadline(self.pressureSince, now)
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	kept := self.memoryPressure.activeSet
	released := ByteCount(0)
	if kept && (!now.Before(deadline) || self.needsNoKeptRoomWithLock()) {
		kept, released = false, self.clearReceiveMemoryPressureWithLock()
	}
	root.admissionLock.Unlock()
	if released != 0 {
		budget.notifyCapacityChanged()
	}
	if !kept {
		self.pressureSince = time.Time{}
		return time.Time{}
	}
	if interval := self.receiveBufferSettings.KeptRoomLookTimeout; 0 < interval {
		if again := now.Add(interval); again.Before(deadline) {
			return again
		}
	}
	return deadline
}

// Root lock held. This leaves an in-flight owner's physical claim untouched;
// revocation only prevents its later return from restoring obsolete credit.
func (self *ReceiveSequence) clearReceiveMemoryPressureWithLock() ByteCount {
	state := &self.memoryPressure
	if state.reclaimOwner != nil {
		panic("pressure revoked during tentative return")
	}
	released := self.repayReceiveHeldHeadRepairWithLock(state.reservedByteCount)
	part := state.part
	*state = receiveMemoryPressure{}
	if part {
		self.countKeptRoomWithLock()
	}
	if released != 0 {
		budget := self.receiveQueue.budget
		budget.releaseWithLock(released)
		budget.admissionRoot().grantReserveWaitersWithLock()
	}
	return released
}

func (self *ReceiveSequence) clearActiveReceiveMemoryPressureWithLock() ByteCount {
	pending, set := self.memoryPressure.pending, self.memoryPressure.pendingSet
	released := self.clearReceiveMemoryPressureWithLock()
	self.memoryPressure.pending, self.memoryPressure.pendingSet = pending, set
	return released
}

// Root lock held, after the old owner's real roots have returned. Escrow is
// an existing paid reservation, never a release followed by a fresh acquire.
func (self *ReceiveSequence) returnReceiveMemoryPressureWithLock(owner *decodedPackOwner, byteCount ByteCount) ByteCount {
	state := &self.memoryPressure
	retained := ByteCount(0)
	if state.reclaimOwner == owner {
		state.reclaimOwner = nil
		if state.activeSet && !self.holdPromise.closed {
			prefixCredit := self.receiveMemoryPressurePrefixCreditWithLock(state.active)
			retained = min(byteCount, max(0, state.active.queueByteCount-state.reservedByteCount-prefixCredit))
			state.reservedByteCount += retained
		}
	}
	if state.owner == owner {
		if state.activeSet && !self.holdPromise.closed && self.holdPromise.ingressFloor <= state.active.sequenceNumber {
			restored := min(byteCount-retained, state.borrowedByteCount)
			state.reservedByteCount += restored
			retained += restored
		}
		state.owner, state.borrowedByteCount = nil, 0
		// A larger request can lack a reclaimable tail. The actual returned
		// decode remains usable when only its downstream deficit later frees.
		// This is not the reclaim branch: its batch alone publishes readiness.
		if state.activeSet && !self.holdPromise.closed && self.holdPromise.ingressFloor <= state.active.sequenceNumber &&
			state.active.queueByteCount <= addReceiveQueueByteCount(
				state.reservedByteCount, self.receiveMemoryPrefixCreditWithLock(state.active.sequenceNumber)) {
			state.ready = true
		}
	}
	return retained
}

// A current consumer head may exceed its prefix estimate, or have no promise
// while paid tentative tails occupy RX. A shared child pays the whole owner
// without spending those tails or their credit. Provider TCP heads also prepay
// downstream owners; a UDP head with later data held must not strand those TCP tails.
// Ancestor caps and ordinary proof, packet-policy and delivery checks remain,
// except that a root's live limit below its nominal total (the memory brake)
// does not refuse the exact next message of a sequence, its first one and the one right
// behind an opening that only carries the contract included, nor, where the sequence
// holds later data and within ReceiveHeadRunMaxByteCount, the consumer run just above it
// and a later message that its sender marks as its next, as after the sequence started
// over (receivesNextWithLock). Such a marked message keeps within
// ReceiveHeadRunMaxByteCount below the limit as well.
package connect

import (
	"math"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Budget identities remain immutable while live owners drain. Capacity is
// checked only at admission, so a later shrink cannot invalidate paid custody.
func (self *ReceiveBufferSettings) receiveHeadRecoveryBudget() *TransferMemoryBudget {
	rx, recovery := self.ReceiveQueueBudget, self.ReceiveHeadRecoveryBudget
	if rx == nil || recovery == nil || rx == recovery || rx.Parent() == nil || recovery.Parent() != rx.Parent() {
		return nil
	}
	return recovery
}

// The part of the recovery budget for messages without a promise, one for everyone who
// has that budget, such as all clients of a device. It is given more only while at least
// what it holds stays free, for the next messages of the sequences, however many such
// messages arrive at once. Nil without that budget.
func (self *ReceiveBufferSettings) unpromisedReceiveBudget() *TransferMemoryBudget {
	recovery := self.receiveHeadRecoveryBudget()
	if recovery == nil {
		return nil
	}
	if recovery.unpromisedReceive.Load() == nil {
		budget := newTransferMemoryBudgetLeavingWithParent(1, 0, recovery)
		budget.SetTotalByteCount(max(0, self.ReceiveHeadRunMaxByteCount))
		recovery.unpromisedReceive.CompareAndSwap(nil, budget)
	}
	return recovery.unpromisedReceive.Load()
}

// Pays for a message without a promise that found no room, such as a packet of a
// call. It is always the next one: it is handed on as it arrives, and never waits
// behind another. Nobody sends it again, so without this a call stood still for as
// long as messages that wait for a slow connection kept all the room.
func (self *ReceiveBuffer) takeUnpromisedReceiveOwner(scan receiveMemoryPackScan) *decodedPackOwner {
	if !scan.nack {
		return nil
	}
	budget := self.receiveBufferSettings.unpromisedReceiveBudget()
	if budget == nil || !budget.TryReserve(scan.retainedByteCount) {
		return nil
	}
	owner := inboundDecodedPackOwners.take()
	owner.receiveItem.transferItem = transferItem{messageId: scan.messageId, sequenceNumber: scan.sequenceNumber,
		memoryBudget: budget, queueByteCount: scan.retainedByteCount}
	owner.receivePack.decodedOwner, owner.receivePack.receiveMemoryOwned = owner, true
	return owner
}

// This fallback is fresh physical allocation, never proof authority or a
// prefix/pressure loan. The ordinary worker still verifies contracts before
// delivery; invalid proof keeps its existing error and close behavior.
func (self *ReceiveBuffer) takeReceiveHeadRecoveryOwner(sequence *ReceiveSequence, scan receiveMemoryPackScan) *decodedPackOwner {
	return self.takeReceiveHeadRecoveryOwnerInSession(sequence, scan, false)
}

// The decoder supplies its actual decrypted context. A plaintext retry cannot
// use the new established-generation fallback to cross Required encryption.
func (self *ReceiveBuffer) takeReceiveHeadRecoveryOwnerInSession(sequence *ReceiveSequence, scan receiveMemoryPackScan, decrypted bool) *decodedPackOwner {
	budget := self.receiveBufferSettings.receiveHeadRecoveryBudget()
	if budget == nil || sequence == nil || !scan.loanSafe || scan.compatibility || scan.nack || scan.contractAhead ||
		scan.hasEncryptedControl || scan.retainedByteCount <= 0 {
		return nil
	}
	consumer := scan.frameCount != 0 && scan.consumerFrameCount == scan.frameCount
	provider := scan.frameCount != 0 && scan.providerFrameCount == scan.frameCount &&
		self.client != nil && self.client.reliableProviderIngress.Load()
	opening := receiveConsumerOpeningHeadScan(scan)
	if !consumer && !provider && !opening && scan.frameCount == 0 {
		return nil
	}
	rx := self.receiveBufferSettings.ReceiveQueueBudget
	if sequence.receiveQueue.budget != rx || !sequence.receiveQueue.lifetimeBudget {
		return nil
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	promise := &sequence.holdPromise
	promised := promise.set && scan.sequenceNumber < promise.boundary
	// Published current-prefix owners already pay for the scheduler gap before
	// the receive worker advances its floor. Their immediate successors may
	// use the same bounded child without turning future tails into authority.
	consumerPrefix := consumer && !promise.closed && sequence.ctx.Err() == nil &&
		receiveConsumerRecoverySession(scan) && sequence.receiveConsumerRecoveryPrefixWithLock(scan.sequenceNumber, budget)
	// A verified ordered generation can be quiet while other sequences fill
	// RX. Its exact current original has the same bounded physical need as a
	// missing predecessor, even without a later owner in its own list. It
	// reserves independently; foreign RX promises and escrows stay untouched.
	// Real quiet/promoted Heads carry a compact reference or full proof. A
	// midstream switch can carry its full proof without Head. Storage is not
	// proof authority: the normal worker still verifies before delivery/ACK.
	establishedContractShape := !scan.legacy && scan.sequenceNumber != ^uint64(0) &&
		(scan.head && scan.contractIdSet && !scan.contractFrameSet ||
			!scan.contractIdSet && scan.contractFrameSet && scan.contractFrameType == int32(protocol.MessageType_TransferContract))
	establishedCurrent := consumer && promise.establishedContract &&
		scan.sequenceNumber == promise.ingressFloor &&
		(establishedContractShape || !scan.head && !scan.contractIdSet && !scan.contractFrameSet) && receiveConsumerRecoverySession(scan) &&
		(decrypted || sequence.session == nil || !sequence.session.RequireEncryption())
	platformCurrent := receivePlatformNextScan(sequence.source, scan) && scan.sequenceNumber == promise.ingressFloor
	// A sequence often opens with its contract alone, and its first message comes
	// right behind that, before the worker has verified it. The worker does so
	// before it delivers the message.
	behindOpening := consumer && !scan.legacy &&
		!scan.head && !scan.contractFrameSet && receiveConsumerRecoverySession(scan) &&
		(decrypted || sequence.session == nil || !sequence.session.RequireEncryption()) &&
		sequence.receivesBehindOpeningWithLock(scan.sequenceNumber)
	// Already-delivered originals need bounded physical decode custody to
	// repeat their ACK under DATA pressure. They never enter delivery again.
	// The ordinary worker retains duplicate/receipt and contract checks.
	establishedPast := !scan.legacy && !(scan.contractIdSet && scan.contractFrameSet) &&
		(!scan.contractFrameSet || scan.contractFrameType == int32(protocol.MessageType_TransferContract)) &&
		scan.sequenceNumber < promise.ingressFloor &&
		receiveConsumerRecoverySession(scan) &&
		(decrypted || sequence.session == nil || !sequence.session.RequireEncryption())
	allowed := establishedPast || provider ||
		consumer && (promised || consumerPrefix || establishedCurrent || platformCurrent || behindOpening || sequence.receiveConsumerHeadBacklogWithLock(scan)) ||
		opening && sequence.receiveConsumerOpeningBacklogWithLock()
	next := scan.sequenceNumber == promise.ingressFloor || behindOpening || (consumer || provider) && sequence.receivesNextWithLock(scan.sequenceNumber, scan.head)
	if promise.closed || sequence.ctx.Err() != nil ||
		!next && !consumerPrefix && !establishedPast ||
		!allowed ||
		sequence.receiveIngressDuplicateWithLock(scan.messageId, scan.sequenceNumber) ||
		budget.totalByteCount.Load() > rx.totalByteCount.Load() {
		return nil
	}
	// The exact next message of a sequence is delivered as it arrives, and
	// gives its bytes back at once. Where the sequence holds later data it is
	// also what drains that. A root cut (the memory brake) below what the tree
	// holds must not refuse it: other owners may keep the root full for
	// minutes, such as the envelopes of open send sequences, and every sequence
	// would stand still that long. The run just above the head
	// (consumerPrefix) delivers with it, so where later data is held it passes
	// as well: a gap retransmitted in order arrives before the worker delivers
	// its head, so a cut that admitted the head alone closed the gap one Pack a
	// round trip. A message that its sender marks as its next is delivered as it
	// arrives too, wherever its number is, and passes as the run does. All may
	// fill the root up to its nominal total, the run and the marked ones together
	// within ReceiveHeadRunMaxByteCount. Nothing else may pass the cut. A marked one
	// counts there without a cut as well, so that this budget has room for the next
	// messages of the other sequences.
	run := next && scan.sequenceNumber != promise.ingressFloor
	if run && !sequence.receiveHeadRunFitsWithLock(scan.retainedByteCount) {
		return nil
	}
	if !budget.tryReserveWithLock(scan.retainedByteCount) {
		if !next {
			if !consumerPrefix || !sequence.receiveHeadRunFitsWithLock(scan.retainedByteCount) ||
				!sequence.receiveHoldsBeyondWithLock(scan.sequenceNumber) ||
				!budget.tryReserveHeadRecoveryWithLock(scan.retainedByteCount) {
				return nil
			}
			run = true
		} else if provider && !sequence.receiveWaitsForWithLock(scan.sequenceNumber) ||
			!sequence.tryReserveHeadWithLock(budget, scan.messageId, scan.sequenceNumber, scan.retainedByteCount) {
			// a provider's next message that nothing waits for stays within a lowered limit
			return nil
		}
	}
	owner := inboundDecodedPackOwners.take()
	owner.receiveItem.transferItem = transferItem{messageId: scan.messageId, sequenceNumber: scan.sequenceNumber,
		memoryBudget: budget, queueByteCount: scan.retainedByteCount}
	pack := &owner.receivePack
	pack.decodedOwner, pack.receiveMemoryOwned = owner, true
	sequence.registerReceiveIngressWithLock(pack)
	if run {
		sequence.countHeadRunWithLock(&owner.receiveItem, scan.retainedByteCount)
	}
	return owner
}

// A copy of a message that was handed on and answered asks for that answer
// again. A receiver without room for the copy needs none to give it: the newest
// cumulative answer covers the message. Without it the sender would write the
// copy until there is room, and hold back what waits for this answer. A message
// that no answer covers is refused as before. A session that requires encryption
// takes no plaintext copy, as in takeReceiveHeadRecoveryOwnerInSession.
func (self *ReceiveSequence) repeatAnswer(scan receiveMemoryPackScan, decrypted bool) bool {
	if !decrypted && self.session != nil && self.session.RequireEncryption() {
		return false
	}
	if self.ackWindow.repeatHead(sequenceAck{sequenceNumber: scan.sequenceNumber, messageId: scan.messageId,
		compactContractRecoverySupported: true, unwrapped: !decrypted}) {
		return true
	}
	self.ackWindow.turnedAway(scan.sequenceNumber, !decrypted, TransportTypeUnknown)
	return false
}

// Root admission lock held. Pays byteCount for the next message (receivesNextWithLock)
// from the budget beside the receive budget, past a root cut. Where the memory lacks a
// part of it up to the nominal total, the room this sequence keeps for the message
// gives that part. If the message is not adopted after all, the promise is short, and
// settleHoldPromise makes up for it once there is room.
func (self *ReceiveSequence) tryReserveHeadWithLock(budget *TransferMemoryBudget, messageId Id, number uint64, byteCount ByteCount) bool {
	if budget.tryReserveHeadRecoveryWithLock(byteCount) {
		return true
	}
	lacking := byteCount - budget.parent.roomByteCount(true)
	if budget.totalByteCount.Load()-budget.usedByteCount.Load()-budget.quotaByteCount.Load() < byteCount {
		return false
	}
	prefix, escrow, ok := self.keptForHeadWithLock(messageId, number, lacking, 0, 0)
	if !ok {
		return false
	}
	self.holdPromise.reservedByteCount -= prefix
	self.memoryPressure.reservedByteCount -= escrow
	self.receiveQueue.budget.releaseWithLock(lacking)
	return budget.tryReserveHeadRecoveryWithLock(byteCount)
}

// Root admission lock held. Splits byteCount over what this sequence keeps for its
// exact next message: first the room made for this very message, then the promise
// to the missing ones. loan and pressureLoan are what the message holds of each and
// is about to return.
func (self *ReceiveSequence) keptForHeadWithLock(messageId Id, number uint64, byteCount ByteCount, loan ByteCount, pressureLoan ByteCount) (prefix ByteCount, escrow ByteCount, ok bool) {
	state := &self.memoryPressure
	if state.activeSet && state.ready && state.active.messageId == messageId && state.active.sequenceNumber == number {
		escrow = min(byteCount, state.reservedByteCount+pressureLoan)
	}
	prefix = byteCount - escrow
	return prefix, escrow, prefix <= self.receiveMemoryIngressPrefixCreditWithLock(messageId, number)+loan
}

// Root admission lock held. Whether byteCount more of the head run fits what
// this sequence's run may hold (ReceiveHeadRunMaxByteCount, at most 4 GiB, so the
// run's count never overflows).
func (self *ReceiveSequence) receiveHeadRunFitsWithLock(byteCount ByteCount) bool {
	limit := min(self.receiveBufferSettings.ReceiveHeadRunMaxByteCount, ByteCount(math.MaxUint32))
	held := ByteCount(self.holdPromise.headRunByteCount)
	return 0 < limit && 0 < byteCount && byteCount <= limit && held <= limit-byteCount
}

// Root admission lock held. Counts byteCount that item took in this sequence's head
// run, which it fits, until item's owner returns.
func (self *ReceiveSequence) countHeadRunWithLock(item *receiveItem, byteCount ByteCount) {
	item.headRun = true
	item.countedByteCount += uint32(byteCount)
	self.holdPromise.headRunByteCount += uint32(byteCount)
}

// Root admission lock held. Reserves byteCount more in the recovery budget for the
// downstream owner of a provider's message that was admitted there, one above the
// expected number that its sender marks as its next within the head run. Past a root
// cut only the next message of a sequence that waits for it takes it, as it was
// admitted.
func (self *ReceiveSequence) growHeadRecoveryWithLock(item *receiveItem, byteCount ByteCount) bool {
	budget := item.memoryBudget
	next := self.receivesNextWithLock(item.sequenceNumber, item.head)
	run := next && item.sequenceNumber != self.holdPromise.ingressFloor
	if run && !self.receiveHeadRunFitsWithLock(byteCount) {
		return false
	}
	if !budget.tryReserveWithLock(byteCount) && (!next || !self.receiveWaitsForWithLock(item.sequenceNumber) ||
		!self.tryReserveHeadWithLock(budget, item.messageId, item.sequenceNumber, byteCount)) {
		return false
	}
	if run {
		self.countHeadRunWithLock(item, byteCount)
	}
	return true
}

// Root admission lock held. Whether the worker delivers the message number as soon as
// it comes: it is the one the sequence expects, or its sender has none open before it
// (head). A sequence that started over learns only from that where it goes on.
func (self *ReceiveSequence) receivesNextWithLock(number uint64, head bool) bool {
	floor := self.holdPromise.ingressFloor
	return number == floor || head && floor < number
}

// Root admission lock held. Whether number comes right behind an opening that only
// carries the sequence's contract and that the worker has not handled yet. Nothing
// else can come before it.
func (self *ReceiveSequence) receivesBehindOpeningWithLock(number uint64) bool {
	return number == 1 && self.holdPromise.ingressFloor == 0 && self.holdPromise.openingWaits
}

// The worker's queue took an opening that only carries the sequence's contract. It
// takes no room of the messages, so it is not among their owners.
func (self *ReceiveSequence) noteOpeningWaits() {
	if self.receiveQueue == nil || self.receiveQueue.budget == nil {
		return
	}
	root := self.receiveQueue.budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	self.holdPromise.openingWaits = true
}

// Root admission lock held. Whether this sequence holds data past number: a
// committed item that promised it, or a live paid owner of a later message.
// Admitting number is then what lets that data drain.
func (self *ReceiveSequence) receiveHoldsBeyondWithLock(number uint64) bool {
	promise := &self.holdPromise
	if promise.set && number < promise.boundary {
		return true
	}
	for pack := range self.receiveIngressFromWithLock(number + 1) {
		if pack.ingressSequence == self && pack.receiveMemoryOwned && pack.decodedOwner != nil &&
			number < pack.decodedOwner.receiveItem.sequenceNumber {
			return true
		}
	}
	return false
}

// Root admission lock held. Whether this sequence goes on only with the message
// number: later ones are held behind it, acknowledged or not, or were held and gave
// way to a missing one (applyReceiveMemoryPressure).
func (self *ReceiveSequence) receiveWaitsForWithLock(number uint64) bool {
	return number < self.gaveWayEnd || self.receiveHoldsBeyondWithLock(number)
}

// The root admission lock keeps paid ingress identities stable through return.
// Only a consumer's exact current original can recover without a promise, and
// only when this same sequence already owns later retriable data. The storage
// grants no contract or head authority; the ordinary worker still checks both.
// The copied publication flag avoids reading Pack during decode or return.
func (self *ReceiveSequence) receiveConsumerHeadBacklogWithLock(scan receiveMemoryPackScan) bool {
	if !scan.loanSafe || scan.compatibility || scan.nack || scan.contractAhead || scan.hasEncryptedControl ||
		scan.frameCount == 0 || scan.consumerFrameCount != scan.frameCount || !self.receivesNextWithLock(scan.sequenceNumber, scan.head) {
		return false
	}
	for pack := range self.receiveIngressFromWithLock(scan.sequenceNumber + 1) {
		if pack.ingressSequence == self && pack.receiveMemoryOwned && pack.receivePublishedReliable &&
			pack.decodedOwner != nil && scan.sequenceNumber < pack.decodedOwner.receiveItem.sequenceNumber {
			return true
		}
	}
	return false
}

// The admission root lock protects every borrowed owner and copied flag.
// One word proves distinct consecutive positions, independent of list order or
// duplicates. Reject a distant wire index before scanning the existing list.
// This buys physical storage only: a failed predecessor still makes future
// children follow ordinary refusal/refund, never selective ACK or proof credit.
func (self *ReceiveSequence) receiveConsumerRecoveryPrefixWithLock(number uint64, budget *TransferMemoryBudget) bool {
	floor := self.holdPromise.ingressFloor
	if number <= floor || number-floor > 64 {
		return false
	}
	span := number - floor
	required := ^uint64(0) >> (64 - span)
	present := self.receiveConsumerSecuredImmediatePrefixMask(floor, number)
	if present == required {
		return true
	}
	// Exact ordinary RX and recovery owners both pay a real predecessor.
	// An arbitrary sibling, an outstanding loan or a returned owner does not.
	pays := func(pack *ReceivePack) bool {
		if pack.ingressSequence != self || !pack.receiveMemoryOwned || !pack.receivePublishedReliable ||
			!pack.receiveConsumerData || pack.decodedOwner == nil || pack.ingressLoanByteCount != 0 {
			return false
		}
		budgetOfPack := pack.decodedOwner.receiveItem.memoryBudget
		return budgetOfPack == budget || budgetOfPack == self.receiveBufferSettings.ReceiveQueueBudget
	}
	var oldest *ReceivePack
	for index := range span {
		if present&(uint64(1)<<index) != 0 {
			continue
		}
		var newest *ReceivePack
		for pack := range self.receiveIngressWithNumberWithLock(floor + index) {
			if pays(pack) {
				newest = pack
				break
			}
		}
		if newest == nil {
			return false
		}
		if oldest == nil || oldest.newerIngress(newest) {
			oldest = newest
		}
	}
	// Only the newest 256 owners count. An older predecessor keeps the refusal.
	return self.receiveIngressAmongNewestWithLock(oldest, 256)
}

// An unknown wire role cannot select the default local session for a newly
// funded control or proof repair. Ordinary funded decoding keeps its existing
// compatibility behavior.
func receiveConsumerRecoverySession(scan receiveMemoryPackScan) bool {
	if !scan.sessionRoleSet {
		return true
	}
	_, ok := sequenceTlsRoleFromProtobuf(protocol.SequenceRole(scan.sessionRole))
	return ok
}

// Whether the Pack can be the next message of the platform's own lane, which has
// no contract. Refused under a root cut, it would hold up all the platform's news
// behind it, and the platform may send a kind that this version doesn't know. Any
// other lane needs its verified contract. The source is checked before: run takes
// ControlId from the platform's carrier alone (platformAttributesSource).
func receivePlatformNextScan(source TransferPath, scan receiveMemoryPackScan) bool {
	return source.SourceId == ControlId && !scan.legacy && scan.sequenceNumber != ^uint64(0) &&
		scan.frameCount != 0 && scan.consumerFrameCount == scan.frameCount &&
		!scan.contractIdSet && !scan.contractFrameSet && receiveConsumerRecoverySession(scan)
}

// Only the actual empty full opening at zero can derive its consumer role
// from later paid data. Neither a promise nor the absence of frames supplies
// that role. Contract verification remains entirely with the worker.
func receiveConsumerOpeningHeadScan(scan receiveMemoryPackScan) bool {
	return scan.loanSafe && !scan.compatibility && scan.head && !scan.nack && !scan.contractAhead &&
		!scan.hasEncryptedControl && scan.sequenceNumber == 0 && scan.frameCount == 0 &&
		scan.contractFrameSet && scan.contractFrameType == int32(protocol.MessageType_TransferContract) &&
		!scan.contractIdSet && receiveConsumerRecoverySession(scan)
}

// The copied role bit remains immutable until the paid owner unlinks under
// this root lock. Its decoded frames may already have returned to their pool.
func (self *ReceiveSequence) receiveConsumerOpeningBacklogWithLock() bool {
	for pack := range self.receiveIngressFromWithLock(1) {
		if pack.ingressSequence == self && pack.receiveMemoryOwned && pack.receiveConsumerData &&
			pack.decodedOwner != nil && pack.decodedOwner.receiveItem.sequenceNumber > 0 {
			return true
		}
	}
	return false
}

// A provider gap can decode within its smaller promise but fail to prepay the
// downstream owner. Fund the whole actual decoded cost in the sibling child
// before publishing acceptance. Restoring the existing RX loan is an atomic
// accounting transfer: those bytes stay paid as the missing-prefix promise.
// No already-committed item moves. Borrowed pressure credit is restored to its
// original RX escrow rather than released or relabeled as child ownership.
func (self *ReceiveSequence) recoverProviderReceiveDeliveryCredit(item *receiveItem, additional ByteCount) bool {
	budget := self.receiveBufferSettings.receiveHeadRecoveryBudget()
	rx := self.receiveBufferSettings.ReceiveQueueBudget
	if budget == nil || item == nil || additional <= 0 || self.client == nil || !self.client.reliableProviderIngress.Load() ||
		self.receiveQueue == nil || !self.receiveQueue.lifetimeBudget || self.receiveQueue.budget != rx ||
		item.memoryBudget != rx || !item.ack || item.committed || item.deliveryPrepared || item.decodedOwner == nil ||
		!receiveProviderHeadRecoveryFrames(item.frames) {
		return false
	}
	owner := item.decodedOwner
	pack := &owner.receivePack
	if !pack.receiveMemoryOwned || pack.decodedOwner != owner || &owner.receiveItem != item || pack.ingressSequence != self {
		return false
	}
	if !receiveProviderHeadRecoveryPack(pack.Pack) {
		return false
	}
	full, ok := receiveMemoryScanAdd(item.QueueByteCount(), additional)
	if !ok {
		return false
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	released := false
	defer func() {
		root.admissionLock.Unlock()
		if released {
			rx.notifyCapacityChanged()
		}
	}()
	promise := &self.holdPromise
	state := &self.memoryPressure
	loan := pack.ingressLoanByteCount
	if promise.closed || self.ctx.Err() != nil || !self.receivesNextWithLock(item.sequenceNumber, item.head) ||
		budget.totalByteCount.Load() > rx.totalByteCount.Load() || state.reclaimOwner == owner ||
		loan < 0 || loan > item.QueueByteCount() ||
		loan > promise.ingressLoanByteCount || full > budget.totalByteCount.Load() {
		return false
	}
	pressureLoan := ByteCount(0)
	if state.owner == owner {
		if !state.activeSet || !state.ready || state.active.messageId != item.messageId || state.active.sequenceNumber != item.sequenceNumber ||
			state.borrowedByteCount < 0 || item.QueueByteCount()-loan < state.borrowedByteCount {
			return false
		}
		pressureLoan = state.borrowedByteCount
	}
	prefix, prefixOk := receiveMemoryScanAdd(promise.reservedByteCount, loan)
	escrow, escrowOk := receiveMemoryScanAdd(state.reservedByteCount, pressureLoan)
	if !prefixOk || !escrowOk {
		return false
	}
	registered := false
	for current := range self.receiveIngressFromWithLock(item.sequenceNumber) {
		if current == pack {
			registered = true
			continue
		}
		if current.decodedOwner == nil {
			return false
		}
		other := &current.decodedOwner.receiveItem
		if other.messageId == item.messageId || other.sequenceNumber == item.sequenceNumber {
			return false
		}
	}
	ordinary := item.QueueByteCount() - loan - pressureLoan
	growth := full - ordinary
	if !registered || ordinary < 0 || rx.usedByteCount.Load() < ordinary {
		return false
	}
	// What it borrowed of the kept room returns there, as far as the memory has
	// room for both. The rest is spent on it (tryReserveHeadWithLock).
	waits := self.receiveWaitsForWithLock(item.sequenceNumber)
	spent := max(0, growth-budget.parent.roomByteCount(waits))
	spentPrefix, spentEscrow, ok := self.keptForHeadWithLock(item.messageId, item.sequenceNumber, spent, loan, pressureLoan)
	if !ok {
		return false
	}
	growth, prefix, escrow = growth-spent, prefix-spentPrefix, escrow-spentEscrow
	// RX and recovery are siblings. Already-paid ordinary bytes change leaf;
	// their common ancestors admit only the net growth. Validate every target
	// counter first so neither a release/reacquire gap nor transient double
	// payment can reject a final footprint that fits the unchanged hard caps.
	// Where this exact head drains its hold, a root cut does not refuse it: the
	// root admits up to its nominal total (tryReserveHeadRecoveryWithLock). One
	// above the expected number takes all that it holds within the head run.
	run := item.sequenceNumber != promise.ingressFloor
	if run && !self.receiveHeadRunFitsWithLock(full) {
		return false
	}
	for current := budget; current != nil; current = current.parent {
		charge := growth
		if current == budget {
			charge = full
		}
		total := current.liveTotalByteCount()
		if waits {
			total = current.headRecoveryTotalByteCount()
		}
		used := current.usedByteCount.Load() + current.quotaByteCount.Load()
		if total < charge || total-charge < used {
			return false
		}
	}
	for current := budget; current != nil; current = current.parent {
		charge := growth
		if current == budget {
			charge = full
		}
		current.usedByteCount.Add(charge)
		current.reservedByteCount.Add(charge)
	}
	promise.reservedByteCount = prefix
	promise.ingressLoanByteCount -= loan
	pack.ingressLoanByteCount = 0
	state.reservedByteCount = escrow
	if state.owner == owner {
		state.owner, state.borrowedByteCount = nil, 0
	}
	if ordinary += spent; ordinary != 0 {
		rx.usedByteCount.Add(-ordinary)
		rx.releasedByteCount.Add(ordinary)
		root.grantReserveWaitersWithLock()
		released = true
	}
	item.memoryBudget, item.queueByteCount = budget, full
	if run {
		self.countHeadRunWithLock(item, full)
	}
	return true
}

// Only complete, unfragmented raw TCP or UDP is eligible for provider head
// recovery. One borrowed parse supplies both validity and protocol. This buys
// bounded memory; the worker still applies ordinary proof and packet policy.
func receiveProviderHeadRecoveryProtocol(packet []byte) IpProtocol {
	if len(packet) == 0 || isIpFragmentPacket(packet) {
		return IpProtocolUnknown
	}
	var path IpPath
	_, err := parseIpPathWithPayloadBorrowed(packet, &path)
	if err == nil && (path.Protocol == IpProtocolTcp || path.Protocol == IpProtocolUdp) {
		return path.Protocol
	}
	return IpProtocolUnknown
}

// A reliable Pack may mix TCP and UDP. Every member still needs a paid decode
// owner; wrapped, control, malformed and foreign-direction frames cannot use
// this child. UDP delivery keeps its ordinary callback semantics.
func receiveProviderHeadRecoveryFrames(frames []*protocol.Frame) bool {
	if len(frames) == 0 {
		return false
	}
	for _, frame := range frames {
		if frame == nil || frame.MessageType != protocol.MessageType_IpIpPacketToProvider || !frame.Raw ||
			receiveProviderHeadRecoveryProtocol(frame.MessageBytes) == IpProtocolUnknown {
			return false
		}
	}
	return true
}

func receiveProviderHeadRecoveryPack(pack *protocol.Pack) bool {
	return pack != nil && !pack.Nack && !pack.ContractAhead && receiveProviderHeadRecoveryFrames(pack.Frames)
}

// Binding rechecks the decoded shape of an already paid opening control.
func receiveHeadRecoveryOpeningPack(pack *protocol.Pack) bool {
	return pack != nil && pack.Head && !pack.Nack && !pack.ContractAhead && pack.SequenceNumber == 0 &&
		len(pack.Frames) == 0 && pack.ContractId == nil && pack.ContractFrame != nil &&
		pack.ContractFrame.MessageType == protocol.MessageType_TransferContract
}

// The consumer predicate stays separate from provider classification and its
// prepaid TCP downstream growth. Child memory supplies no proof authority.
func receiveHeadRecoveryPack(pack *protocol.Pack) bool {
	if pack == nil || pack.Nack || pack.ContractAhead || len(pack.Frames) == 0 {
		return false
	}
	for _, frame := range pack.Frames {
		if frame == nil || !receiveConsumerFrame(frame.MessageType, len(frame.MessageBytes)) {
			return false
		}
	}
	return true
}

// Whether a Pack with the frame may take the consumer's way past a root cut.
// The exact next message of a lane pays in full and is delivered as it arrives,
// so what it carries doesn't matter: refused, it would hold up all that follows.
// A packet to the provider has its own way, with the bytes its delivery needs,
// and the encryption's control may choose another session.
func receiveConsumerFrame(kind protocol.MessageType, messageByteCount int) bool {
	switch kind {
	case protocol.MessageType_IpIpPacketToProvider,
		protocol.MessageType_TransferEncryptedControl:
		return false
	case protocol.MessageType_IpIpPacketFromProvider:
		return 0 < messageByteCount
	default:
		return true
	}
}

// Secured protocol ordinals already completed delivery in this generation.
// Copy only their bounded64-position coverage; pending or foreign history is
// never physical DATA credit. The atomic pointer is safe on decoder ingress.
func (self *ReceiveSequence) receiveConsumerSecuredImmediatePrefixMask(floor, number uint64) uint64 {
	history := self.immediateDeliveryHistory.Load()
	if history == nil || number <= floor || number-floor > 64 {
		return 0
	}
	history.stateLock.Lock()
	defer history.stateLock.Unlock()
	if history.sequenceId != self.sequenceId {
		return 0
	}
	var covered uint64
	for _, span := range history.ranges {
		if span == nil || !span.secured || span.pending || span.last < floor || span.first >= number {
			continue
		}
		first, last := max(span.first, floor), min(span.last, number-1)
		if first > last {
			continue
		}
		width := last - first + 1
		covered |= (^uint64(0) >> (64 - width)) << (first - floor)
	}
	return covered
}

// Compatibility callers cannot assert authenticated decryption. Physical
// permission for application frames must honor the actual Required policy.
func (self *ReceiveBuffer) takeReceiveFreshOpeningOwner(scan receiveMemoryPackScan, role sequenceTlsRole, companion bool) *decodedPackOwner {
	return self.takeReceiveFreshOpeningOwnerInSession(scan, role, companion, false)
}

// A never-seen generation has no published backlog from which to derive
// prefix permission. Its full-proof opening still needs physical memory
// before the ordinary worker can validate it. The platform's lane opens without
// a proof (receivePlatformNextScan). Spend only available recovery
// and ancestor bytes; create no sequence, promise, ACK or pending queue here.
func (self *ReceiveBuffer) takeReceiveFreshOpeningOwnerInSession(scan receiveMemoryPackScan, role sequenceTlsRole, companion, decrypted bool) *decodedPackOwner {
	budget := self.receiveBufferSettings.receiveHeadRecoveryBudget()
	opening := receiveConsumerOpeningHeadScan(scan)
	consumer := scan.frameCount != 0 && scan.consumerFrameCount == scan.frameCount
	proof := scan.contractFrameSet && scan.contractFrameType == int32(protocol.MessageType_TransferContract) && !scan.contractIdSet
	if scan.path.SourceId == ControlId {
		proof = receivePlatformNextScan(scan.path.SourceMask(), scan)
	}
	if budget == nil || self.client == nil || self.ctx == nil || !scan.loanSafe || scan.compatibility || scan.legacy ||
		!scan.head || scan.nack || scan.contractAhead || scan.hasEncryptedControl || !proof ||
		!receiveConsumerRecoverySession(scan) || !opening && !consumer || scan.sequenceNumber == ^uint64(0) ||
		!scan.pathMatches || scan.retainedByteCount <= 0 || scan.logicalLane > maxLogicalDataLaneCount ||
		(role != sequenceTlsRoleClient && role != sequenceTlsRoleServer) ||
		scan.path.DestinationId != self.client.ClientId() ||
		scan.path.SourceId == self.client.ClientId() || scan.path.IsStream() {
		return nil
	}
	if consumer && !decrypted {
		manager := self.client.encryptionSessionManager
		if manager != nil && manager.RequireEncryption() && !manager.ReceiveNoSession(scan.path.SourceId) {
			return nil
		}
	}
	id := receiveSequenceId{Source: scan.path.SourceMask(), SequenceId: scan.sequenceId,
		EncryptionRole: role, EncryptionCompanion: companion, LogicalLane: scan.logicalLane}
	head := receiveSequenceHeadKey{Source: id.Source, EncryptionRole: role, EncryptionCompanion: companion,
		ForceStream: scan.forceStream, CompanionContract: scan.companionContract, LogicalLane: scan.logicalLane}
	// Keep closed, rejected and already-published generations outside this
	// new physical path. A different opening may still reach the existing normal
	// supersession path, which cancels/refunds before its exact retry binds.
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed || self.ctx.Err() != nil || self.receiveSequences[id] != nil {
		return nil
	}
	if rejected, ok := self.rejectedReceiveSequenceIds[head]; ok && scan.sequenceId == rejected {
		return nil
	}
	if current, ok := self.headReceiveSequenceIds[head]; ok && scan.sequenceId.LessThan(current.SequenceId) {
		return nil
	}
	rx := self.receiveBufferSettings.ReceiveQueueBudget
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	// The first message of a sequence is its next one, and passes a root cut as
	// any other sequence's does.
	if budget.totalByteCount.Load() > rx.totalByteCount.Load() || !budget.tryReserveHeadRecoveryWithLock(scan.retainedByteCount) {
		return nil
	}
	owner := inboundDecodedPackOwners.take()
	owner.receiveItem.transferItem = transferItem{messageId: scan.messageId, sequenceNumber: scan.sequenceNumber,
		memoryBudget: budget, queueByteCount: scan.retainedByteCount}
	pack := &owner.receivePack
	pack.decodedOwner, pack.receiveMemoryOwned = owner, true
	pack.Source, pack.SequenceId = id.Source, id.SequenceId
	pack.EncryptionRole, pack.EncryptionCompanion = role, companion
	pack.Unwrapped = !decrypted
	owner.receiveItem.receiveFreshOpening = true
	return owner
}

// The decoder and normal Client handoff keep this owner exclusive until this
// root-locked bind. The copied physical provenance cannot authorize another
// source, session, lane, message or generation. Concurrent private decoders
// may each prepay bytes, but only the first exact live owner may register;
// every refused caller retains its ordinary refund responsibility.
func (self *ReceiveSequence) bindReceiveFreshOpeningWithLock(pack *ReceivePack) bool {
	proof := func() bool {
		if self.source.SourceId == ControlId {
			return pack.Pack.ContractFrame == nil
		}
		return pack.Pack.ContractFrame != nil && pack.Pack.ContractFrame.MessageType == protocol.MessageType_TransferContract
	}
	if pack != &pack.decodedOwner.receivePack || pack.Pack == nil || !pack.Pack.Head ||
		pack.Pack.SequenceNumber == ^uint64(0) || pack.Pack.ContractId != nil || !proof() ||
		!receiveHeadRecoveryOpeningPack(pack.Pack) && !receiveHeadRecoveryPack(pack.Pack) ||
		len(pack.Pack.Frames) != 0 && pack.Unwrapped && self.session != nil && self.session.RequireEncryption() ||
		self.receiveQueue == nil || !self.receiveQueue.lifetimeBudget ||
		self.holdPromise.ingressFloor != 0 || self.hasReceiveIngress() ||
		self.holdPromise.establishedContract || pack.Source != self.source || pack.SequenceId != self.sequenceId ||
		pack.EncryptionRole != self.encryptionRole || pack.EncryptionCompanion != self.encryptionCompanion ||
		pack.Pack.LogicalLane != self.transferKey.LogicalLane || pack.Pack.ForceStream != self.transferKey.ForceStream ||
		pack.Pack.CompanionContract != self.transferKey.CompanionContract {
		return false
	}
	messageId, messageErr := IdFromBytes(pack.Pack.MessageId)
	sequenceId, sequenceErr := IdFromBytes(pack.Pack.SequenceId)
	item := &pack.decodedOwner.receiveItem
	return messageErr == nil && sequenceErr == nil && sequenceId == self.sequenceId &&
		item.messageId == messageId && item.sequenceNumber == pack.Pack.SequenceNumber &&
		!self.receiveIngressDuplicateWithLock(messageId, item.sequenceNumber)
}

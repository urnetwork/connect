// The committed-prefix hold acknowledges an out-of-order item only when it can
// keep it, which is a promise about every item still missing below it: each
// will be admitted when it arrives. One admission test decides both an arrival
// and that promise, and the shared budget part of the promise is reserved when
// it is made, so a budget other owners fill afterwards cannot break it.
//
// Without the reservation a hold whose shared budget is spent acknowledges
// items whose predecessors it then refuses. The gap can then close only when
// the exact next Pack arrives, one sender retransmission at a time, and a gap
// of tens of Packs outlives the gap timeout: every later flow on the sequence
// waits behind it, and the timeout discards everything the hold acknowledged.
// The pack worker owns all of this state.
package connect

import (
	"math"
	"slices"
)

// receiveHoldPromise is what the committed prefix owes its missing
// predecessors. boundary is the sequence number of the newest committed held
// item; every missing number below it is promised.
type receiveHoldPromise struct {
	set bool
	// one of the keptRoomCount of the receive budget and those above it
	keepsRoom bool
	// DATA is held at a provider, acknowledged or not (countHeldRoom)
	holds    bool
	boundary uint64
	// Retained bytes reserved in the hold's exact shared budget for the
	// missing predecessors. A promised arrival takes its charge from here;
	// the rest is released as the gap fills or the delivery point passes the
	// boundary, and all of it when the sequence exits.
	reservedByteCount ByteCount
	// The same root admission lock protects free credit and in-flight loans.
	// Intrusive entries exist only while an actual decoded owner is live.
	ingressHead          *ReceivePack
	ingressLoanByteCount ByteCount
	ingressFloor         uint64
	closed               bool
	// Published only after the receive worker advances an ordered generation
	// under a verified contract. This buys physical current-item storage, not
	// contract validity, delivery or ACK authority; those remain worker checks.
	establishedContract bool
	// Set once the worker has an opening that only carries the contract
	// (noteOpeningWaits). It counts until the worker has advanced ingressFloor.
	openingWaits bool
	// What live owners of the head run took above ingressFloor: each of the run only
	// because the root's nominal total, not its live limit, had room, and each that
	// its sender marked as its next (receivesNextWithLock) all that it holds of the
	// recovery budget. At most ReceiveHeadRunMaxByteCount, which admission
	// caps at 4 GiB, so it fits the flags' padding; each owner
	// (receiveItem.headRun) returns its part when it unlinks.
	headRunByteCount uint32
}

// holdPromised reports whether an arrival at this number is a missing
// predecessor of an acknowledged held item.
func (self *ReceiveSequence) holdPromised(sequenceNumber uint64) bool {
	budget := self.receiveQueue.budget
	if budget != nil {
		root := budget.admissionRoot()
		root.admissionLock.Lock()
		defer root.admissionLock.Unlock()
	}
	return self.holdPromise.set && self.nextSequenceNumber <= sequenceNumber && sequenceNumber < self.holdPromise.boundary
}

// holdPromiseCredit is the shared-budget headroom a promised arrival may use
// beyond what the budget has available: on an exact budget the reservation
// made for it, and on a standalone legacy budget, which admits by overdraft,
// whatever it needs. The per-sequence window still applies to every arrival.
func (self *ReceiveSequence) holdPromiseCredit(promised bool) ByteCount {
	if !promised {
		return 0
	}
	if self.receiveQueue.lifetimeBudget {
		if budget := self.receiveQueue.budget; budget != nil {
			root := budget.admissionRoot()
			root.admissionLock.Lock()
			defer root.admissionLock.Unlock()
		}
		return self.holdPromise.reservedByteCount
	}
	if budget := self.receiveQueue.Budget(); budget != nil && (budget.Parent() != nil || budget.hasChildren.Load()) {
		return 0
	}
	return ByteCount(math.MaxInt64)
}

// holdPromiseFits is the arrival window test applied to the last of `missing`
// predecessors of a held item: heldByteCount protocol bytes are held through
// that item and the other predecessors have arrived at the largest held size.
func (self *ReceiveSequence) holdPromiseFits(heldByteCount ByteCount, missing int64, frameByteCount ByteCount) bool {
	if missing <= 0 {
		return true
	}
	return transferQueueWindowAdmits(
		heldByteCount+ByteCount(missing-1)*frameByteCount,
		frameByteCount,
		self.receiveBufferSettings.ReceiveQueueMaxByteCount,
	)
}

// holdPromiseByteCount is the room the missing predecessors of an acknowledged
// item are promised. What is held doesn't tell the size of a missing one, so one
// of them has the room of a whole packet and the others that of the largest held
// item. The room goes to whichever arrives first: a sequence that started over
// counts numbers as missing that were delivered before it.
func (self *ReceiveSequence) holdPromiseByteCount(missing int64) ByteCount {
	if missing <= 0 {
		return 0
	}
	heldByteCount := max(self.maxHeldQueueByteCount, 1)
	return addReceiveQueueByteCount(
		max(heldByteCount, self.wholePacketByteCount()),
		ByteCount(missing-1)*heldByteCount,
	)
}

// What a message with one whole packet takes.
func (self *ReceiveSequence) wholePacketByteCount() ByteCount {
	return self.packetsByteCount(1)
}

// What a message with count whole packets takes: decoded, with a contract, which
// the first message of a sequence that started over brings, and at a provider also
// what the way on of TCP packets costs (prepareReceiveDeliveryCredit).
func (self *ReceiveSequence) packetsByteCount(count ByteCount) ByteCount {
	root := receiveMemoryScanCopyRoot(DefaultTunnelMtu)
	byteCount := decodedPackOwnerQueueByteCount + (count+1)*root
	if self.client != nil && self.client.reliableProviderIngress.Load() {
		byteCount += count*(max(root, retainedMessageCapacity(DefaultTunnelMtu))+receiveDeliveryTcpItemByteCount) +
			(receiveDeliveryReceiptByteCount+count*receiveDeliveryPacketByteCount+63)/64*64
	}
	return byteCount
}

// The packets of a full message, as a sender puts them together over h1.
const receiveFullMessagePacketCount = 8

// Root admission lock held. Whether another sequence keeps room in budget, which is
// this one's receive budget or above it, for a missing message that can take more
// than that. What a provider holds behind that message counts as well: it stays until
// the missing one came.
func (self *ReceiveSequence) othersKeepRoomWithLock(budget *TransferMemoryBudget) bool {
	return 1 < budget.keptRoomCount || budget.keptRoomCount == 1 && !self.holdPromise.keepsRoom
}

// Root admission lock held. Reserves room for a missing message, while memory is short
// for one sequence at a time (leavesRoomBesideOthersWithLock).
func (self *ReceiveSequence) tryReserveKeptRoomWithLock(byteCount ByteCount) bool {
	if !self.leavesRoomBesideOthersWithLock(byteCount) {
		self.receiveQueue.budget.admissionRoot().endSparesWithLock()
		return false
	}
	return self.receiveQueue.budget.tryReserveWithLock(byteCount)
}

// Root admission lock held. As tryReserveKeptRoomWithLock, for a contract that is
// repeated ahead of the missing message. What is left for others has the room of one,
// and this takes it: a full message still fits, so nobody waits for this sequence.
func (self *ReceiveSequence) tryReserveRepeatedContractWithLock(byteCount ByteCount) bool {
	if !self.leavesRoomBesideOthersWithLock(0) {
		self.receiveQueue.budget.admissionRoot().endSparesWithLock()
		return false
	}
	return self.receiveQueue.budget.tryReserveWithLock(byteCount)
}

// Root admission lock held. Whether the room of a full message and a repeated contract
// is left with byteCount more in use, in each budget in which others keep room. A
// receive budget of its own can be smaller than that, so each is asked only for those
// in it.
func (self *ReceiveSequence) leavesRoomBesideOthersWithLock(byteCount ByteCount) bool {
	for budget := self.receiveQueue.budget; budget != nil; budget = budget.parent {
		if self.othersKeepRoomWithLock(budget) && !self.leavesFullMessageRoomWithLock(budget, byteCount) {
			return false
		}
	}
	return true
}

// Root admission lock held. Whether the room of a full message and a repeated contract
// is left in budget with byteCount more in use.
func (self *ReceiveSequence) leavesFullMessageRoomWithLock(budget *TransferMemoryBudget, byteCount ByteCount) bool {
	left := self.packetsByteCount(receiveFullMessagePacketCount) + max(0, self.receiveBufferSettings.ReceiveHeadContractRepairByteCount)
	free := budget.liveTotalByteCount() - budget.usedByteCount.Load() - budget.quotaByteCount.Load()
	return byteCount <= free-left
}

// Whether an item that was just held and couldn't be acknowledged may stay. At a
// provider the first sequence that holds something keeps what it likes, and another
// one only what leaves the room of a full message. An item that may not stay gives way
// to the missing message, which can then still pass a lowered limit. Worker only.
func (self *ReceiveSequence) heldLeavesRoom(item *receiveItem) bool {
	if !self.countsHeldRoom() {
		return true
	}
	budget := self.receiveQueue.budget
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	self.holdPromise.holds = true
	self.countKeptRoomWithLock()
	if self.leavesRoomBesideOthersWithLock(0) {
		return true
	}
	self.gaveWayEnd = max(self.gaveWayEnd, item.sequenceNumber+1)
	return false
}

func (self *ReceiveSequence) countsHeldRoom() bool {
	return self.receiveQueue.budget != nil && self.receiveQueue.lifetimeBudget &&
		self.client != nil && self.client.reliableProviderIngress.Load()
}

// Counts the sequence among those that keep room while it holds DATA. Only the
// worker writes holds, and calls this once it is through with what came.
func (self *ReceiveSequence) countHeldRoom() {
	if !self.countsHeldRoom() {
		return
	}
	budget := self.receiveQueue.budget
	holds := self.lastDataHeldItem() != nil
	if self.holdPromise.holds == holds {
		return
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	self.holdPromise.holds = holds
	self.countKeptRoomWithLock()
	root.admissionLock.Unlock()
}

// Root admission lock held, after a change of what is held, promised or kept in part.
func (self *ReceiveSequence) countKeptRoomWithLock() {
	keepsRoom := self.holdPromise.holds && !self.holdPromise.closed ||
		0 < self.holdPromise.reservedByteCount+self.holdPromise.ingressLoanByteCount || self.memoryPressure.part
	if self.holdPromise.keepsRoom == keepsRoom {
		return
	}
	self.holdPromise.keepsRoom = keepsRoom
	count := 1
	if !keepsRoom {
		count = -1
	}
	for budget := self.receiveQueue.budget; budget != nil; budget = budget.parent {
		budget.keptRoomCount += count
	}
}

// reserveHoldPromise grows the reservation to targetByteCount. Only an exact
// (lifetime) budget refuses; there is nothing to reserve otherwise.
func (self *ReceiveSequence) reserveHoldPromise(targetByteCount ByteCount) bool {
	return self.reserveHoldPromiseFrom(targetByteCount, nil)
}

// As reserveHoldPromise, drawing first on credit: bytes already reserved in the
// hold's budget that no owner holds (reclaimHeldTail). Nil draws nothing.
func (self *ReceiveSequence) reserveHoldPromiseFrom(targetByteCount ByteCount, credit *ByteCount) bool {
	budget := self.receiveQueue.budget
	if !self.receiveQueue.lifetimeBudget || budget == nil {
		return true
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if self.holdPromise.closed {
		return false
	}
	promise := &self.holdPromise
	targetFree := max(0, targetByteCount-promise.ingressLoanByteCount)
	if targetFree <= promise.reservedByteCount {
		return true
	}
	need := targetFree - promise.reservedByteCount
	reclaimed := ByteCount(0)
	if credit != nil {
		reclaimed = min(need, *credit)
	}
	if reclaimed < need && !self.tryReserveKeptRoomWithLock(need-reclaimed) {
		return false
	}
	if credit != nil {
		*credit -= reclaimed
	}
	promise.reservedByteCount = targetFree
	self.countKeptRoomWithLock()
	return true
}

// settleHoldPromise records the newest committed item and resizes the
// reservation to what its missing predecessors need now. Growth here is only
// for a larger held frame raising the estimate after the commitment, or for the
// next predecessor once one took the room of a whole packet; if the budget
// refuses it the shortfall is handled, and counted, at admission.
func (self *ReceiveSequence) settleHoldPromise(set bool, boundary uint64, requiredByteCount ByteCount) {
	budget := self.receiveQueue.budget
	if budget == nil || !self.receiveQueue.lifetimeBudget {
		self.holdPromise.set = set
		if !set {
			boundary = 0
		}
		self.holdPromise.boundary = boundary
		return
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	promise := &self.holdPromise
	if promise.closed {
		set = false
	}
	if !set {
		boundary, requiredByteCount = 0, 0
	}
	// A loan is only given below the boundary.
	lowered := !set || boundary < promise.boundary
	promise.set, promise.boundary, promise.ingressFloor = set, boundary, self.nextSequenceNumber
	// A returned old copy must never replenish a newer promise. Revoking only
	// its association leaves the copy's already-paid physical owner intact.
	self.endReceiveIngressLoansWithLock(lowered)
	targetFree := max(0, requiredByteCount-promise.ingressLoanByteCount)
	// Pressure may need the surplus a smaller promised arrival did not use.
	// Keep that portion in this promise until its exact target adopts or retires.
	targetFree = max(targetFree, self.receiveMemoryPressureProtectedPrefixWithLock())
	released := ByteCount(0)
	if promise.reservedByteCount < targetFree {
		if budget.tryReserveWithLock(targetFree - promise.reservedByteCount) {
			promise.reservedByteCount = targetFree
		}
	} else {
		released = promise.reservedByteCount - targetFree
		promise.reservedByteCount = targetFree
		budget.releaseWithLock(released)
		root.grantReserveWaitersWithLock()
	}
	self.countKeptRoomWithLock()
	root.admissionLock.Unlock()
	if released != 0 {
		budget.notifyCapacityChanged()
	}
}

// releaseHoldPromise returns the whole reservation when the hold is torn down.
func (self *ReceiveSequence) releaseHoldPromise() {
	if budget := self.receiveQueue.budget; budget != nil {
		root := budget.admissionRoot()
		root.admissionLock.Lock()
		self.holdPromise.closed = true
		released := self.clearReceiveMemoryPressureWithLock() + self.releaseReceiveHeldHeadRepairWithLock()
		self.dropReceiveIngressTableWithLock()
		root.admissionLock.Unlock()
		if released != 0 {
			budget.notifyCapacityChanged()
		}
	}
	self.settleHoldPromise(false, 0, 0)
}

// heldMissingBelow counts the numbers missing between the delivery point and a
// held item with `heldBelow` held items before it. Sequence numbers are dense,
// one per Pack.
func heldMissingBelow(sequenceNumber uint64, nextSequenceNumber uint64, heldBelow int) int64 {
	return max(0, int64(sequenceNumber)-int64(nextSequenceNumber)-int64(heldBelow))
}

// withdrawHeldCommitments tells the sender, before the hold is discarded, that
// every acknowledged item in it did not survive. A selective acknowledgement
// leases the item at the sender for SelectiveAckTimeout, so without the notice
// a replacement sequence would reach each leased item only by probe or at the
// lease's expiry. The notices ride the final acknowledgements the ACK worker
// drains while stopping.
func (self *ReceiveSequence) withdrawHeldCommitments() {
	if !self.receiveBufferSettings.EvictionNotice {
		return
	}
	defer func() {
		clear(self.heldScratch)
		self.heldScratch = self.heldScratch[:0]
	}()
	self.heldScratch = self.receiveQueue.AscendingItems(self.heldScratch)
	for _, held := range self.heldScratch {
		if held.committed {
			self.client.receiveQueueExitWithdrawCount.Add(1)
			self.noteEviction(held.sequenceNumber)
		}
	}
}

// reclaimHeldTail funds the commitment of the held item a shared budget
// refused from the newest tentative items above it: tail is the hold above that
// item, in ascending order. A tentative item was never acknowledged, so its
// sender still owns its retry and evicting it withdraws nothing. Its paid bytes
// stay reserved and move to credit, never back through the root, where a cut
// below use would leave no room and queued owners would take them; the
// promise and the repair escrow draw on credit before the budget, and
// commitHeldPrefix releases what is left. Without this a hold the budget cannot
// fund stays tentative: it acknowledges nothing, the sender learns of no gap,
// and under a full root (the memory brake's cut) its missing predecessors are
// refused until each is the head, one retransmission at a time. Plans the whole
// eviction first, so a shortfall the reclaimable tail cannot cover evicts
// nothing, except under a root cut.
//
// Under a cut (the root's live limit below its nominal total) a gap larger
// than the whole reclaimable tail can fund, and larger than one head run
// carries past the cut (ReceiveHeadRunMaxByteCount), pins the root: the hold
// can neither commit nor take the gap, since its tentative items fill the root
// it would need, and the sender, shown no selective acknowledgement, recovers
// the gap a head and a run a retransmission round, its later rounds backed off,
// and in between one Pack per probe. Those items can only be delivered after
// the gap, and the sender resends them with it, so the hold evicts all of them
// anyway: commitHeldPrefix returns their bytes to the cut root, and the gap is
// admitted as ordinary data. A protocol item in tail frees nothing and stays.
// Returns how many items it evicted; the others are the first ones of tail then.
// Worker only.
func (self *ReceiveSequence) reclaimHeldTail(tail []*receiveItem, item *receiveItem, requiredByteCount ByteCount, credit *ByteCount) int {
	budget := self.receiveQueue.budget
	if budget == nil || !self.receiveQueue.lifetimeBudget || len(tail) == 0 {
		return 0
	}
	repairByteCount := ByteCount(0)
	if limit, ok := self.receiveHeldHeadRepairLimit(item); ok {
		repairByteCount = limit
	}
	root := budget.admissionRoot()
	// An adopted tentative owner has no loan, and is no pressure owner.
	reclaimable := func(held *receiveItem) bool {
		return !held.committed && held.ack && held.memoryBudget == budget && held.decodedOwner != nil &&
			held == &held.decodedOwner.receiveItem && held.decodedOwner.receivePack.receiveMemoryOwned &&
			held.decodedOwner.receivePack.ingressSequence == self && held.decodedOwner.receivePack.ingressLoanByteCount == 0 &&
			held.decodedOwner != self.memoryPressure.owner && held.decodedOwner != self.memoryPressure.reclaimOwner
	}
	root.admissionLock.Lock()
	promise := &self.holdPromise
	need := max(0, max(0, requiredByteCount-promise.ingressLoanByteCount)-promise.reservedByteCount)
	if repair := &self.heldHeadRepair; repair.eligibleCount == 0 {
		if repair.owner != nil || repair.reservedByteCount != 0 {
			root.admissionLock.Unlock()
			return 0
		}
		need = addReceiveQueueByteCount(need, repairByteCount)
	}
	need -= addReceiveQueueByteCount(*credit, budget.Available())
	count := 0
	total := ByteCount(0)
	for index := len(tail) - 1; total < need && 0 <= index; index-- {
		if tail[index].staysUnderDataPressure() {
			continue
		}
		if !reclaimable(tail[index]) {
			break
		}
		total = addReceiveQueueByteCount(total, tail[index].QueueByteCount())
		count++
	}
	closed := promise.closed
	// Under a cut, a gap one head run carries past it closes in the next
	// in-order round, its tail delivered with it; only a larger one pins. And
	// the tail is evicted only when that leaves the root more room below its
	// live limit than the run passes it a round (and at least a Pack): a tail
	// that frees less is not what pins the root, and a root cut further keeps
	// it, and with it the exemption that passes the head and the run
	// (receiveHoldsBeyondWithLock).
	run := self.receiveBufferSettings.ReceiveHeadRunMaxByteCount
	room := max(run, self.maxHeldQueueByteCount)
	pinned := budget.rootCut() && run < requiredByteCount &&
		addReceiveQueueByteCount(root.usedByteCount.Load()+root.quotaByteCount.Load()-total, room) <= root.totalByteCount.Load()
	root.admissionLock.Unlock()
	if need <= 0 || closed || total < need && (count == 0 || !pinned) {
		return 0
	}
	index := len(tail) - 1
	for range count {
		for tail[index].staysUnderDataPressure() {
			index--
		}
		held := tail[index]
		// those that stay above it move down
		tail = slices.Delete(tail, index, index+1)
		index--
		self.receiveQueue.RemoveByMessageId(held.messageId)
		self.client.receiveQueueTentativeEvictionCount.Add(1)
		self.client.receiveQueueTentativeEvictionByteCount.Add(uint64(max(held.MessageByteCount(), 0)))
		self.noteRefusedItem(held)
		root.admissionLock.Lock()
		if !reclaimable(held) {
			root.admissionLock.Unlock()
			panic("tentative owner changed during reclaim")
		}
		// the owner returns without its claim, which stays reserved as credit
		*credit = addReceiveQueueByteCount(*credit, held.queueByteCount)
		held.queueByteCount = 0
		root.admissionLock.Unlock()
		held.messagePoolReturn()
	}
	return count
}

// Returns credit no commitment took to the budget, once commitHeldPrefix settles.
func (self *ReceiveSequence) releaseHoldCredit(credit ByteCount) {
	budget := self.receiveQueue.budget
	if budget == nil || credit <= 0 {
		return
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	budget.releaseWithLock(credit)
	root.grantReserveWaitersWithLock()
	root.admissionLock.Unlock()
	budget.notifyCapacityChanged()
}

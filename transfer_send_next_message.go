// The next message of a send sequence that has none in flight, under a root
// budget whose live limit was cut below what the tree holds (the sdk's memory
// brake, a measured reserve). SYNs and bare acknowledgements hold no bytes of the
// budget (NoBudget), so they don't count as in flight or queued here: an app
// sends its request right behind its acknowledgement of the connect.
//
// No acknowledgement will free room for such a sequence, and the other owners
// may keep theirs: a data lane with a message to send is not idle, so its
// envelope stays while the message waits. The message therefore reserves up to
// the root's nominal total, as the exact next message of a receive sequence
// does (tryReserveHeadRecoveryWithLock), one for each sequence, and its
// acknowledgement frees it.
//
// Small ones are only counted. Large ones, an upload's with many packets in
// each, could together hold as much again as the cut took away, one on every
// lane, so they share an allowance and take turns for it, first come first
// served: each waits for a bounded number of others and none is refused.
//
// A sender that does not wait, as the packet readers of the apps do not, makes
// a ready offer. One at a time may be such a next message: the offer is open
// again only when the message of the last one is in the queue, where Run sees
// it, or was refused. An offer cannot stand in line, so it is refused unless all
// next messages past the cut stay within the allowance with it: the large ones,
// the small ones, and what the offers let in still hold in the queues. It takes
// its share at once, because the offers of many sequences come together. A large
// message that waits heeds only the other large ones, or offers that keep coming
// could keep it out. So what the offers let in stays within the allowance, the
// large messages of senders that wait within as much again, and both together
// within twice of it.
//
// The apps' tcp packets come as tracked groups, which cannot wait in the queue
// either: one that finds no room there ends (unfundedRawGroup). As the sequence's
// next message it first takes its share as a ready offer does
// (reserveNextRawGroup).
package connect

import (
	"slices"
)

const (
	// A next message that retains at most this passes a cut without a turn: one
	// full packet with a contract, or several small ones.
	nextMessageSmallByteCount = ByteCount(16 * 1024)
	// What the larger ones of a tree may hold together. A single one passes
	// alone whatever it holds.
	nextMessageAllowanceByteCount = ByteCount(256 * 1024)
	// The least a ready offer counts for the contract its message brings, which
	// can change before the message is reserved: one with a certificate.
	nextMessageContractByteCount = ByteCount(1536)
)

// The large next messages of one budget tree. Only the admission root keeps
// it, under its admissionLock.
type nextMessageTurns struct {
	// what those that passed and are still in flight retain
	passedByteCount ByteCount
	// what the small ones retain, and what the Packs of ready offers hold while
	// they are queued; only ready offers heed it
	countedByteCount ByteCount
	// those that wait, in turn
	waiting []*nextMessageTurn
}

// One send sequence's place among them. Only its Run loop reads and writes the
// fields; the line itself is the root's.
type nextMessageTurn struct {
	waiting bool
	// what its message in flight retains, a large one's and a small one's
	passedByteCount  ByteCount
	countedByteCount ByteCount
}

func (self *nextMessageTurn) passed() bool {
	return 0 < self.passedByteCount || 0 < self.countedByteCount
}

// What a ready offer let in past the cut: the message until its sequence
// reserves it, and the queued Pack until it is written or ends. The Pack's owner
// holds it.
type nextMessageClaim struct {
	budget *TransferMemoryBudget
	// what the message will retain, a large one's and a small one's
	passedByteCount  ByteCount
	countedByteCount ByteCount
	queuedByteCount  ByteCount
}

func (self *nextMessageClaim) release() {
	if self.budget == nil {
		return
	}
	budget := self.budget
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	turns := &root.nextMessages
	changed := 0 < self.passToTurnWithLock(turns) && 0 < len(turns.waiting)
	turns.countedByteCount -= self.queuedByteCount
	root.admissionLock.Unlock()
	*self = nextMessageClaim{}
	if changed {
		budget.notifyCapacityChanged()
	}
}

// Gives back the message's share for its sequence to reserve, and returns what
// it had of a large one's turn. The Pack stays queued.
func (self *nextMessageClaim) passToTurnWithLock(turns *nextMessageTurns) ByteCount {
	if self == nil || self.budget == nil {
		return 0
	}
	largeByteCount := self.passedByteCount
	turns.passedByteCount -= self.passedByteCount
	turns.countedByteCount -= self.countedByteCount
	self.passedByteCount, self.countedByteCount = 0, 0
	return largeByteCount
}

// Reserves byteCount for the next message of a send sequence with none in
// flight, up to the root's nominal total. When it is refused the caller waits
// for a change of the root's capacity (CapacityNotify) and asks again: a large
// message keeps its place in line until it passes or endNextMessage. The message
// of a ready offer brings its share in claim, nil for none, and is not behind
// those that came after it.
func (self *TransferMemoryBudget) tryReserveNextMessage(byteCount ByteCount, turn *nextMessageTurn, claim *nextMessageClaim) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	turns := &root.nextMessages
	left := false
	// nothing is in flight, so what passed before is no longer held
	turns.endWithLock(turn)
	claimedByteCount := claim.passToTurnWithLock(turns)
	reserved := func() bool {
		if byteCount <= nextMessageSmallByteCount {
			left = turns.leaveWithLock(turn)
			if !self.tryReserveHeadRecoveryWithLock(byteCount) {
				return false
			}
			turn.countedByteCount = byteCount
			turns.countedByteCount += byteCount
			return true
		}
		if !turn.waiting {
			turn.waiting = true
			if 0 < claimedByteCount {
				turns.waiting = slices.Insert(turns.waiting, 0, turn)
			} else {
				turns.waiting = append(turns.waiting, turn)
			}
		}
		if turns.waiting[0] != turn ||
			0 < turns.passedByteCount && nextMessageAllowanceByteCount < turns.passedByteCount+byteCount ||
			!self.tryReserveHeadRecoveryWithLock(byteCount) {
			return false
		}
		left = turns.leaveWithLock(turn)
		turn.passedByteCount = byteCount
		turns.passedByteCount += byteCount
		return true
	}()
	// An offer's share is the most its message can need. One that waits may pass
	// with what is left of it.
	shrunk := reserved && turn.passedByteCount < claimedByteCount && 0 < len(turns.waiting)
	root.admissionLock.Unlock()
	if left || shrunk {
		self.notifyCapacityChanged()
	}
	return reserved
}

// Lets a ready offer in past a root cut, whose message will retain byteCount and
// whose Pack holds queuedByteCount in the queue, and gives it its share in claim.
// All next messages must stay within the allowance with it, the message needs
// room under the nominal total, and a large one is not let in ahead of those
// that wait.
func (self *TransferMemoryBudget) tryClaimNextMessage(byteCount ByteCount, queuedByteCount ByteCount, claim *nextMessageClaim) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	turns := &root.nextMessages
	large := nextMessageSmallByteCount < byteCount
	if large && 0 < len(turns.waiting) ||
		nextMessageAllowanceByteCount < turns.passedByteCount+turns.countedByteCount+byteCount+queuedByteCount ||
		!self.fitsUnderWithLock(byteCount, 0, true) {
		return false
	}
	*claim = nextMessageClaim{budget: self, queuedByteCount: queuedByteCount}
	if large {
		claim.passedByteCount = byteCount
	} else {
		claim.countedByteCount = byteCount
	}
	turns.passedByteCount += claim.passedByteCount
	turns.countedByteCount += claim.countedByteCount + queuedByteCount
	return true
}

// Reserves byteCount past a root cut for the next message of a sequence with
// none in flight, which cannot wait: at once, or not at all. It passes with the
// share of its ready offer in claim. One without a share, or with a smaller one,
// takes it here for the message and for the queuedByteCount of its Pack, as a
// ready offer does (tryClaimNextMessage).
func (self *TransferMemoryBudget) tryPassNextMessage(byteCount ByteCount, queuedByteCount ByteCount, turn *nextMessageTurn, claim *nextMessageClaim) bool {
	root := self.admissionRoot()
	shrunk := false
	defer func() {
		if shrunk {
			self.notifyCapacityChanged()
		}
	}()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	turns := &root.nextMessages
	large := nextMessageSmallByteCount < byteCount
	share := claim.passedByteCount + claim.countedByteCount
	others := turns.passedByteCount + turns.countedByteCount - share - claim.queuedByteCount
	if share < byteCount && (large && 0 < len(turns.waiting) ||
		nextMessageAllowanceByteCount < others+byteCount+queuedByteCount) ||
		!self.tryReserveHeadRecoveryWithLock(byteCount) {
		return false
	}
	claimedByteCount := claim.passToTurnWithLock(turns)
	turns.countedByteCount += queuedByteCount - claim.queuedByteCount
	claim.budget, claim.queuedByteCount = self, queuedByteCount
	if large {
		turn.passedByteCount = byteCount
		turns.passedByteCount += byteCount
	} else {
		turn.countedByteCount = byteCount
		turns.countedByteCount += byteCount
	}
	// see tryReserveNextMessage
	shrunk = turn.passedByteCount < claimedByteCount && 0 < len(turns.waiting)
	return true
}

// The message of a packet group past a root cut is written, and its share is from
// now on what it holds until its acknowledgement. The group is held as long, not
// only while its Pack is queued, so its part of the share goes from claim to turn:
// all but the queuedByteCount of the Pack alone. The message itself had the most
// it could need, and keeps the byteCount it settled for.
func (self *TransferMemoryBudget) keepNextMessage(byteCount ByteCount, queuedByteCount ByteCount, turn *nextMessageTurn, claim *nextMessageClaim) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	turns := &root.nextMessages
	passed, counted := turn.passedByteCount, turn.countedByteCount
	turns.endWithLock(turn)
	turn.passedByteCount, turn.countedByteCount = min(passed, byteCount), min(counted, byteCount)
	if claim.budget != nil {
		groupByteCount := claim.queuedByteCount - queuedByteCount
		claim.queuedByteCount -= groupByteCount
		turns.countedByteCount -= groupByteCount
		turn.countedByteCount += groupByteCount
	}
	turns.passedByteCount += turn.passedByteCount
	turns.countedByteCount += turn.countedByteCount
	// see tryReserveNextMessage
	shrunk := turn.passedByteCount < passed && 0 < len(turns.waiting)
	root.admissionLock.Unlock()
	if shrunk {
		self.notifyCapacityChanged()
	}
}

// The sequence needs no turn: its message is acknowledged, or it has nothing
// to send, or room below the limit, or ended.
func (self *TransferMemoryBudget) endNextMessage(turn *nextMessageTurn) {
	if !turn.waiting && !turn.passed() {
		return
	}
	root := self.admissionRoot()
	root.admissionLock.Lock()
	turns := &root.nextMessages
	changed := turns.leaveWithLock(turn)
	if turns.endWithLock(turn) {
		changed = 0 < len(turns.waiting)
	}
	root.admissionLock.Unlock()
	if changed {
		self.notifyCapacityChanged()
	}
}

// The message of a turn is no longer held. Reports whether it was a large one.
func (self *nextMessageTurns) endWithLock(turn *nextMessageTurn) bool {
	large := 0 < turn.passedByteCount
	self.passedByteCount -= turn.passedByteCount
	self.countedByteCount -= turn.countedByteCount
	turn.passedByteCount, turn.countedByteCount = 0, 0
	return large
}

// Takes a turn out of the line, and reports whether another one is first now.
func (self *nextMessageTurns) leaveWithLock(turn *nextMessageTurn) bool {
	if !turn.waiting {
		return false
	}
	turn.waiting = false
	index := slices.Index(self.waiting, turn)
	self.waiting = slices.Delete(self.waiting, index, index+1)
	return index == 0 && 0 < len(self.waiting)
}

// The states of SendSequence.nextMessageOffer. Run opens and closes it, one
// ready offer takes it, and that offer closes it (endNextMessageOffer).
const (
	nextMessageOfferClosed = uint32(iota)
	nextMessageOfferOpen
	nextMessageOfferTaken
)

// Opens the offer for the next message of this sequence when a root cut refuses
// it, nothing of it is in flight or queued, and no sender waits. Run's, each
// pass.
func (self *SendSequence) publishNextMessageOffer(refused bool) {
	// Read before the queue: an offer that is over by now has its message there.
	state := self.nextMessageOffer.Load()
	if state == nextMessageOfferTaken {
		return
	}
	next := nextMessageOfferClosed
	if refused && self.resendQueue.lifetimeBudget && self.resendQueue.budget != nil && self.resendQueue.holdsNothing() &&
		self.resendCapacityUnavailable.waiterCount.Load() == 0 &&
		(self.packAdmission == nil || self.packAdmission.empty()) {
		next = nextMessageOfferOpen
	}
	if next != state {
		// fails when an offer took it meanwhile
		self.nextMessageOffer.CompareAndSwap(state, next)
	}
}

// Takes the one ready offer that may pass a root cut for sendPack, whose sender
// does not wait: a native packet reader's, whose apps send a refused packet
// again only after their own timeout. The message is the sequence's next one
// like a waiting sender's: Run reserves its bytes (tryReserveNextMessage). The
// caller ends the offer once the Pack is queued or refused
// (endNextMessageOffer).
func (self *SendSequence) takeNextMessageOffer(sendPack *SendPack) bool {
	if self.nextMessageOffer.Load() != nextMessageOfferOpen ||
		!self.resendQueue.budget.tryClaimNextMessage(self.nextMessageOfferByteCount(sendPack),
			sendPack.queuedMemoryByteCount(), &sendPack.nextMessageClaim) {
		return false
	}
	hook := self.nextMessageOfferForTest
	if hook != nil {
		hook(false)
	}
	if !self.nextMessageOffer.CompareAndSwap(nextMessageOfferOpen, nextMessageOfferTaken) {
		// another offer took it, or Run closed it
		sendPack.nextMessageClaim.release()
		return false
	}
	if hook != nil {
		hook(true)
	}
	return true
}

// The most that the next message of sendPack can retain. How much of a packet
// group one message takes is the carrier's to say, and only Run knows it, when
// it writes: the share covers the most of any. The caller still owns the Pack.
func (self *SendSequence) nextMessageOfferByteCount(sendPack *SendPack) ByteCount {
	if sendPack.logicalGroup && sendPack.groupChunkMaxFrames == 0 && sendPack.groupChunkMaxMessageByteCount == 0 {
		sendPack.groupChunkMaxFrames, sendPack.groupChunkMaxMessageByteCount = self.chunkSettings().mostGroupLimits()
		defer func() {
			// Run settles them
			sendPack.groupChunkMaxFrames, sendPack.groupChunkMaxMessageByteCount = 0, 0
		}()
	}
	return self.retainedSendPackByteCountWithContractBytes(sendPack,
		max(nextMessageContractByteCount, self.preparedContractByteCount.Load()))
}

// Reserves the next message of a tracked packet group that finds no room below a
// root cut, and reports whether it can be sent now. Such a group holds memory of
// its own, so it does not wait: it passes at once or ends (unfundedRawGroup).
// Most have the share of their ready offer. One that was queued before its
// sequence knew of the cut has none yet. Run's.
func (self *SendSequence) reserveNextRawGroup(pack *SendPack) bool {
	if pack == nil || !self.resendQueue.holdsNothing() || !self.unfundedRawGroup(pack) {
		return false
	}
	// The carrier settles how much of the group the message takes. Left to the
	// write, it would need more by then than is reserved here.
	if self.contractMultiRouteWriter == nil && self.sendBuffer != nil {
		self.openContractMultiRouteWriter()
	}
	self.pinLogicalGroupChunkLimits(pack, self.transferFlightPolicy())
	budget := self.resendQueue.budget
	need := self.retainedSendPackByteCount(pack)
	if 0 < self.resendMemoryGrant {
		budget.Release(self.resendMemoryGrant)
		self.resendMemoryGrant = 0
	}
	budget.endNextMessage(&self.nextMessageTurn)
	queuedByteCount := pack.queuedByteCount
	if group, ok := pack.ackTarget.(*parsedPacketGroup); ok && group.countsHeld() {
		queuedByteCount += group.heldByteCount()
	}
	if !budget.tryPassNextMessage(need, queuedByteCount, &self.nextMessageTurn, &pack.nextMessageClaim) {
		return false
	}
	self.resendMemoryGrant = need
	return true
}

// The pass this wakes opens the offer again when nothing is queued.
func (self *SendSequence) endNextMessageOffer() {
	self.nextMessageOffer.Store(nextMessageOfferClosed)
	self.notifyRetainedAdmissionDemand()
}

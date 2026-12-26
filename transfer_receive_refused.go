// A receiver low on memory refuses messages, and lets go of held ones it has not
// acknowledged. While its worker is busy, a full queue in front of it refuses some too.
// Their sender learns nothing of it and sends each again on a timer of its own, seconds
// later, so a download can stand still long after there is room again. This file
// remembers which messages those were and asks for them again as room appears, the next
// one in order first.
//
// An ask is one acknowledgement that names a message as received and, in the same
// frame, as given up again: what an eviction tells the sender, which then makes
// the message due at once (resendEvicted). It releases nothing at the sender and
// touches no contract; the message is acknowledged for good, and paid, when it is
// delivered.
//
// Only a sender that has shown that it takes both parts together is asked
// (sendPeer). Any other keeps its own timing, and nothing is remembered of it.
//
// The list is one per budget tree, so one per device, and exists only while
// messages are missing that were refused. Refusals come from the carrier's
// readers and the receive worker, asks from the acknowledgement worker; the tree's
// refusedMessageLists.stateLock guards all of it. The receive queue's lock and the
// admission root's may be taken under it, never the other way round.
package connect

import (
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	// The wire size of a small message, rounded down. A tree remembers as many
	// refused messages as its nominal total would hold of these: what a few
	// senders have on their way at once, in less than two percent of it.
	refusedMessageWireByteCount = 7 * 1024 / 4
	refusedListMinCount         = 16

	// How many messages of a sequence are asked for at once, at most, and how
	// far past the delivery point they may lie.
	refusedAskMaxCount = 64
	refusedAskMaxAhead = 4 * refusedAskMaxCount
	// With room for fewer than this, the only sequence that misses any asks for none
	// that it has not asked for before.
	refusedAskFewCount = 8
	// How many of them are written before the list is read again.
	refusedAskWriteCount = 8

	// Between two looks at the list, so a burst of refusals costs one.
	refusedAskInterval = 20 * time.Millisecond
	// Between two looks for room, at most.
	refusedAskLookInterval = 100 * time.Millisecond
	// The time from an ask to its copy, until the round trip to the sender was
	// measured, and the least it is taken for.
	refusedAskFirstRoundTrip = 500 * time.Millisecond
	refusedAskMinRoundTrip   = 20 * time.Millisecond
	// A message asked for is asked for again after this at the latest, or after
	// two round trips where those are longer. No round trip counts as longer.
	refusedAskMaxWait = 4 * time.Second
	// What a wait is doubled at most.
	refusedAskMaxShift = 8
	// A sender repeats a missing message by itself, one time early: once as many
	// later ones were acknowledged, or two round trips after it wrote it and this
	// at least.
	refusedAskRepairCount     = 3
	refusedAskMinRepeatedTime = 300 * time.Millisecond
)

const (
	refusedMessageByteCount  = ByteCount(unsafe.Sizeof(refusedMessage{}))
	refusedMessagesByteCount = ByteCount(unsafe.Sizeof(refusedMessages{}))
)

// One message that was refused or let go of.
type refusedMessage struct {
	messageId      Id
	sequenceNumber uint64
	// when it was refused or, with refusedAsked, asked for, in milliseconds since
	// the list opened
	at uint32
	// rounded up
	retainedKibCount uint16
	// zero as well for one its sender repeats by itself (repeatedBySender)
	askCount uint8
	marks    uint8
}

const (
	// It was asked for, or its sender is about to repeat it by itself.
	refusedAsked uint8 = 1 << iota
	// The copy asked for came and found no room.
	refusedAgain
	// Its sender's early repeat is behind it, or was waited for.
	refusedRepeated
)

func (self *refusedMessage) asked() bool {
	return self.marks&refusedAsked != 0
}

func (self refusedMessage) retainedByteCount() ByteCount {
	return 1024 * ByteCount(self.retainedKibCount)
}

// What one receive sequence remembers, in sequence order.
type refusedMessages struct {
	messages []refusedMessage
	openedAt time.Time
	// when the acknowledgement worker looks again; zero when nothing is due
	lookAt   time.Time
	lookedAt time.Time
	// How many are asked for at once at most, whatever room there is: half, once
	// a round trip, when one was refused again, one more with each that was
	// taken, and refusedAskMaxCount again with new room.
	askCount int
	halvedAt time.Time
	// What was asked for and has neither come nor become overdue, at the last
	// look, and until when that holds.
	comingCount     int
	comingByteCount ByteCount
	comingUntil     time.Time
	// The room at that refusal. Until there is room for a message more, the asks
	// wait longer (refusedWait).
	refusedRoomByteCount ByteCount
	refusedRoomSet       bool
	// when there last was
	roomAt time.Time
	// How often in a row, until an asked message is taken.
	refusalCount uint8
	// The last one refused when it was the next in order. Held messages gave way
	// to it then, or none will.
	refusedNextNumber uint64
	refusedNextSet    bool
	// How many messages the queue in front of the worker takes, once it refused one of
	// these; zero before. No more are asked for at once than it has places for. That does
	// no harm to those refused for their memory, so it stays as long as the list.
	queueLimit int64
	// when the last asked copy came
	answeredAt time.Time
	// When the last two copies came that nobody asked for, the latest first, and
	// the number of that one (copiesArrive).
	copyAt     [2]time.Time
	copyNumber uint64
	// to the sender and back
	roundTrip time.Duration
	// The messages arrived in plaintext, so the asks go out the same way.
	unwrapped bool
}

// The lists of a budget tree. Only the admission root's is used.
type refusedMessageLists struct {
	stateLock sync.Mutex
	lists     []*refusedMessages
	// the capacity of all of them, in messages
	totalCount int
}

// How many messages the tree remembers: a power of two, from its nominal total.
func (self *TransferMemoryBudget) refusedMessageMaxCount() int {
	count := refusedListMinCount
	for ByteCount(2*count) <= self.nominalByteCount/refusedMessageWireByteCount {
		count *= 2
	}
	return count
}

// With the lists' stateLock. Room for one more message in a full list: twice what
// it had. A list that would need another's room takes it from the longest, which
// gives up its latest messages, but never one asked for, and never grows past it.
func (self *refusedMessageLists) growWithLock(root *TransferMemoryBudget, list *refusedMessages) bool {
	have := cap(list.messages)
	want := max(refusedListMinCount, 2*have)
	maxCount := root.refusedMessageMaxCount()
	for maxCount < self.totalCount-have+want {
		var longest *refusedMessages
		for _, other := range self.lists {
			if other != list && want < cap(other.messages) && !other.asked(cap(other.messages)/2) &&
				(longest == nil || cap(longest.messages) < cap(other.messages)) {
				longest = other
			}
		}
		if longest == nil {
			return false
		}
		self.resizeWithLock(root, longest, cap(longest.messages)/2)
	}
	self.resizeWithLock(root, list, want)
	return true
}

// Whether one of the messages from index on was asked for.
func (self *refusedMessages) asked(index int) bool {
	return index < len(self.messages) && slices.ContainsFunc(self.messages[index:], func(message refusedMessage) bool {
		return message.asked()
	})
}

// With the lists' stateLock. Counted with its real size, never waited for.
func (self *refusedMessageLists) resizeWithLock(root *TransferMemoryBudget, list *refusedMessages, count int) {
	have := cap(list.messages)
	var messages []refusedMessage
	if 0 < count {
		messages = make([]refusedMessage, min(count, len(list.messages)), count)
		copy(messages, list.messages)
	}
	root.Count(ByteCount(count) * refusedMessageByteCount)
	root.Uncount(ByteCount(have) * refusedMessageByteCount)
	list.messages = messages
	self.totalCount += count - have
}

// With the lists' stateLock. Gives back the list and all it holds.
func (self *refusedMessageLists) closeWithLock(root *TransferMemoryBudget, list *refusedMessages) {
	index := slices.Index(self.lists, list)
	if index < 0 {
		return
	}
	self.resizeWithLock(root, list, 0)
	root.Uncount(refusedMessagesByteCount)
	self.lists = slices.Delete(self.lists, index, index+1)
	if len(self.lists) == 0 {
		self.lists = nil
	}
}

// The tree whose list this sequence uses; nil where it never asks.
func (self *ReceiveSequence) refusedMessageRoot() *TransferMemoryBudget {
	if self.receiveQueue == nil || self.receiveQueue.budget == nil || !self.receiveQueue.lifetimeBudget ||
		!self.receiveBufferSettings.EvictionNotice ||
		self.receiveBufferSettings.ReceiveHoldPolicy != ReceiveHoldCommittedPrefix {
		return nil
	}
	return self.receiveQueue.budget.admissionRoot()
}

// A message this sequence had no room for.
func (self *ReceiveSequence) noteRefusedPack(scan receiveMemoryPackScan, decrypted bool) {
	if !scan.loanSafe || scan.compatibility || scan.nack || scan.contractAhead || scan.hasEncryptedControl ||
		scan.queueCostInvalid() {
		return
	}
	self.noteRefused(scan.messageId, scan.sequenceNumber, scan.retainedByteCount, !decrypted)
}

// A message with memory, but without a place in the queue in front of the worker.
func (self *ReceiveSequence) noteRefusedAtQueue(receivePack *ReceivePack) {
	if receivePack.Pack == nil || receivePack.Pack.Nack || !receivePack.receiveMemoryOwned {
		return
	}
	item := &receivePack.decodedOwner.receiveItem
	self.noteRefusedBy(item.messageId, item.sequenceNumber, item.QueueByteCount(), receivePack.Unwrapped, receivePack)
}

// What is free of the budget that all queues share.
func (self *ReceiveSequence) packQueueRoomByteCount() ByteCount {
	budget := self.receiveBufferSettings.PackQueueBudget
	if budget == nil {
		return math.MaxInt64
	}
	return budget.receiveQuotaAvailable(receiveMemoryQuotaStop(budget, self.receiveQueue.budget))
}

// Whether a copy of the message has come and waits for the worker. It is not asked
// for again, but stays on the list until it is delivered or held, for a full queue may
// just refuse it.
func (self *ReceiveSequence) hasCopy(sequenceNumber uint64) bool {
	root := self.refusedMessageRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return self.hasCopyWithLock(sequenceNumber, nil)
}

// Root lock held. Whether this sequence has another copy of the message.
func (self *ReceiveSequence) hasCopyWithLock(sequenceNumber uint64, receivePack *ReceivePack) bool {
	for pack := range self.receiveIngressWithNumberWithLock(sequenceNumber) {
		if pack != receivePack {
			return true
		}
	}
	return false
}

// A held message let go of before it was acknowledged is as missing as one
// refused.
func (self *ReceiveSequence) noteRefusedItem(item *receiveItem) {
	if item.ack && !item.contractAhead {
		self.noteRefused(item.messageId, item.sequenceNumber, item.QueueByteCount(), item.unwrapped)
	}
}

func (self *ReceiveSequence) noteRefused(messageId Id, sequenceNumber uint64, retainedByteCount ByteCount, unwrapped bool) {
	self.noteRefusedBy(messageId, sequenceNumber, retainedByteCount, unwrapped, nil)
}

// queued: the message itself where the queue refused it, nil where its memory was
// missing.
func (self *ReceiveSequence) noteRefusedBy(messageId Id, sequenceNumber uint64, retainedByteCount ByteCount, unwrapped bool, queued *ReceivePack) {
	root := self.refusedMessageRoot()
	if root == nil {
		return
	}
	if self.refused.Load() == nil {
		if peer := self.refusedPeer(); peer == nil || !peer.askable.Load() {
			return
		}
	}
	root.admissionLock.Lock()
	// A copy of a message that waits for the worker leaves nothing missing.
	passed := self.holdPromise.closed || sequenceNumber < self.holdPromise.ingressFloor ||
		queued != nil && self.hasCopyWithLock(sequenceNumber, queued)
	next := sequenceNumber == self.holdPromise.ingressFloor
	boundary := self.promisedBoundaryWithLock()
	root.admissionLock.Unlock()
	if passed {
		return
	}
	now := time.Now()
	look := func() bool {
		lists := &root.refusedMessages
		lists.stateLock.Lock()
		defer lists.stateLock.Unlock()
		if self.refusedClosed {
			return false
		}
		list := self.refused.Load()
		if list == nil {
			list = &refusedMessages{openedAt: now, askCount: refusedAskMaxCount}
			root.Count(refusedMessagesByteCount)
			lists.lists = append(lists.lists, list)
			self.refused.Store(list)
		}
		list.unwrapped = unwrapped
		if queued != nil {
			list.queueLimit = self.packQueueBaseLimit
			if queued.TransportType == TransportTypeH1 {
				list.queueLimit = self.packQueueH1Limit
			}
		} else if next {
			list.refusedNextNumber, list.refusedNextSet = sequenceNumber, true
		}
		index, found := slices.BinarySearchFunc(list.messages, sequenceNumber, refusedMessage.compareSequenceNumber)
		if found {
			message := &list.messages[index]
			if message.messageId != messageId || !message.asked() || message.marks&refusedAgain != 0 {
				// a copy nobody asked for says nothing about the asks
				message.marks |= refusedRepeated
				if !next {
					// Held ones give way to the next in order when it is refused,
					// so it is to come again.
					list.noteCopy(sequenceNumber, now)
				}
				return false
			}
			message.marks |= refusedAgain
			list.answeredAt = now
			comingCount := list.comingCount
			list.comingCount, list.comingByteCount = max(0, comingCount-1), max(0, list.comingByteCount-message.retainedByteCount())
			if queued == nil {
				// A queue has places again without any new memory.
				comingByteCount := lists.comingWithLock(list, now)
				root.admissionLock.Lock()
				list.refusedRoomByteCount, list.refusedRoomSet = self.refusedRoomWithLock(list, comingByteCount).most(), true
				root.admissionLock.Unlock()
			}
			if list.wait() <= now.Sub(list.halvedAt) {
				list.askCount, list.halvedAt = min(list.askCount, comingCount)/2, now
				list.refusalCount = min(list.refusalCount+1, refusedAskMaxShift)
			}
			return list.lookSoon(now)
		}
		if len(list.messages) == cap(list.messages) && !lists.growWithLock(root, list) {
			// The highest one not asked for makes place; without one, the new
			// message is left to its sender.
			last := len(list.messages) - 1
			for index <= last && list.messages[last].asked() {
				last--
			}
			if last < index {
				return false
			}
			list.messages = slices.Delete(list.messages, last, last+1)
		}
		message := refusedMessage{messageId: messageId, sequenceNumber: sequenceNumber, at: list.milliseconds(now),
			retainedKibCount: uint16(min((retainedByteCount+1023)/1024, 1<<16-1))}
		if sequenceNumber < self.repairedBelow(boundary) {
			message.marks = refusedRepeated
		}
		list.messages = slices.Insert(list.messages, index, message)
		return list.lookSoon(now)
	}()
	if look && self.ackWindow != nil {
		self.ackWindow.Wake()
	}
}

func (self refusedMessage) compareSequenceNumber(sequenceNumber uint64) int {
	if self.sequenceNumber < sequenceNumber {
		return -1
	} else if sequenceNumber < self.sequenceNumber {
		return 1
	}
	return 0
}

// Moves the next look to the end of the interval. Reports whether it moved.
func (self *refusedMessages) lookSoon(now time.Time) bool {
	at := self.lookedAt.Add(refusedAskInterval)
	if at.Before(now) {
		at = now
	}
	if !self.lookAt.IsZero() && !at.Before(self.lookAt) {
		return false
	}
	self.lookAt = at
	return true
}

// From an ask to its copy.
func (self *refusedMessages) wait() time.Duration {
	if self.roundTrip == 0 {
		return refusedAskFirstRoundTrip
	}
	return self.roundTrip
}

func (self *refusedMessages) milliseconds(now time.Time) uint32 {
	return uint32(now.Sub(self.openedAt) / time.Millisecond)
}

func (self *refusedMessages) timeOf(message *refusedMessage) time.Time {
	return self.openedAt.Add(time.Duration(message.at) * time.Millisecond)
}

// A copy came that nobody asked for.
func (self *refusedMessages) noteCopy(sequenceNumber uint64, now time.Time) {
	self.copyAt[0], self.copyAt[1], self.copyNumber = now, self.copyAt[0], sequenceNumber
}

// Whether the sender's own copies are on their way, one behind the other: a link
// may queue them for seconds, and a copy asked for now would only come behind
// them. Two within a round trip, not one: some senders repeat one message a round
// trip, and waiting for each of those would keep a download at that pace.
func (self *refusedMessages) copiesArrive(now time.Time) bool {
	return !self.copyAt[1].IsZero() && now.Before(self.copyAt[1].Add(min(refusedAskLookInterval, self.wait())))
}

// Whether a copy its sender writes by itself would come before one asked for now,
// or with it. Its timer runs from when it wrote the message, and ends about two
// round trips later, so that copy comes about two after the message was refused.
func (self *refusedMessages) repeatedBySender(message *refusedMessage, repairedBelow uint64, now time.Time) bool {
	if message.sequenceNumber < repairedBelow {
		return true
	}
	repeatedAt := self.timeOf(message).Add(max(refusedAskMinRepeatedTime, 2*self.wait()))
	return !now.Add(self.wait()*3/2).Before(repeatedAt) && now.Before(repeatedAt.Add(self.wait()/2))
}

// The longest a message asked for waits to be asked for again.
func (self *refusedMessages) longestWait() time.Duration {
	return max(refusedAskMaxWait, 2*self.wait())
}

// From an ask whose copy finds no room to the next: a round trip, and twice that
// with each refusal in a row. Memory that comes and goes sooner than this is not
// followed.
func (self *refusedMessages) refusedWait() time.Duration {
	return min(self.longestWait(), self.wait()<<max(0, int(self.refusalCount)-1))
}

// When a message may be asked for again. One whose copy found no room: after
// refusedWait, or a round trip once there is new room, or room kept for it. One
// whose copy has not come: once that is long overdue, counted from the last copy
// that came, for on a slow link they come one behind the other.
func (self *refusedMessages) askAgainTime(message *refusedMessage, kept bool) time.Time {
	askedAt := self.timeOf(message)
	if message.marks&refusedAgain != 0 {
		if self.refusedRoomSet && !kept {
			return askedAt.Add(self.refusedWait())
		}
		return askedAt.Add(self.wait())
	}
	last := askedAt.Add(self.longestWait())
	if askedAt.Before(self.answeredAt) {
		askedAt = self.answeredAt
	}
	if again := askedAt.Add(2 * self.wait() << min(message.askCount, refusedAskMaxShift)); again.Before(last) {
		return again
	}
	return last
}

// With the lists' stateLock. What the tree's other sequences have asked for and
// wait for: it will need the same room.
func (self *refusedMessageLists) comingWithLock(list *refusedMessages, now time.Time) ByteCount {
	byteCount := ByteCount(0)
	for _, other := range self.lists {
		if other != list && now.Before(other.comingUntil) {
			byteCount += other.comingByteCount
		}
	}
	return byteCount
}

// What messages that arrive now could use, by the arithmetic that admits them.
type refusedRoom struct {
	// Any message: what the receive budget has left, less what others wait for.
	byteCount ByteCount
	// Instead, the next one in order and the run directly above it: a budget
	// beside that one (takeReceiveHeadRecoveryOwnerInSession).
	runByteCount ByteCount
	// Those below boundary: reserved for them when later ones were acknowledged.
	promisedByteCount ByteCount
	boundary          uint64
	// For messages past heldTailNumber, the last one held behind a gap: they leave
	// the other sequences theirs (ReceiveGapFreeDivisor).
	pastHeldByteCount ByteCount
	heldTailNumber    uint64
}

func (self refusedRoom) most() ByteCount {
	return max(self.byteCount, self.runByteCount)
}

// The room for the messages up to this one.
func (self refusedRoom) upTo(sequenceNumber uint64) ByteCount {
	if self.heldTailNumber < sequenceNumber {
		return self.pastHeldByteCount
	}
	return self.byteCount
}

// Both locks held. While the next message in order is not listed, it is on its way
// or lost, and the listed ones are no run above it.
func (self *ReceiveSequence) refusedRoomWithLock(list *refusedMessages, comingByteCount ByteCount) refusedRoom {
	next := self.holdPromise.ingressFloor
	room := refusedRoom{
		byteCount: self.receiveQueue.budget.roomByteCount(false) - comingByteCount,
		boundary:  self.promisedBoundaryWithLock(),
	}
	// Without the difference a copy asked for behind a gap is refused again, and its
	// sender waits longer before it sends the next. When the gap closed, that one was
	// still missing, and the download stood still behind it once more.
	root := self.receiveQueue.budget.admissionRoot()
	room.heldTailNumber = self.heldTailNumber.Load()
	room.pastHeldByteCount = min(room.byteCount,
		root.roomByteCount(false)-self.gapFreeByteCountWithLock(root, math.MaxUint64)-comingByteCount)
	if len(list.messages) != 0 {
		room.byteCount = room.upTo(list.messages[0].sequenceNumber)
	}
	_, listed := slices.BinarySearchFunc(list.messages, next, refusedMessage.compareSequenceNumber)
	if recovery := self.receiveBufferSettings.receiveHeadRecoveryBudget(); listed && recovery != nil {
		room.runByteCount = recovery.roomByteCount(true) - comingByteCount
	}
	if len(list.messages) != 0 {
		room.promisedByteCount = self.receiveMemoryIngressPrefixCreditWithLock(list.messages[0].messageId, list.messages[0].sequenceNumber)
	}
	return room
}

// Root lock held. The newest message acknowledged ahead of its order; every held
// one below it is acknowledged too. Zero without one.
func (self *ReceiveSequence) promisedBoundaryWithLock() uint64 {
	if self.holdPromise.closed || !self.holdPromise.set {
		return 0
	}
	return self.holdPromise.boundary
}

// The third newest message acknowledged ahead of its order, from the newest one
// on. Its sender repeats a missing one below it by itself. Zero without one.
func (self *ReceiveSequence) repairedBelow(boundary uint64) uint64 {
	count := 0
	for number := boundary; 0 < number && boundary < number+refusedAskMaxAhead; number-- {
		if self.receiveQueue.GetBySequenceNumber(number) != nil {
			count++
			if count == refusedAskRepairCount {
				return number
			}
		}
	}
	return 0
}

// Root lock held. Whether there is room for a copy of the message, beside what
// this sequence has already paid for. kept: held messages gave way to this very
// one, and it fits into what they left. givesWay: it is the next in order, and
// held ones may give way to it. That shows when it is refused, so not once it was.
func (self *ReceiveSequence) refusedFitsWithLock(list *refusedMessages, message refusedMessage, room refusedRoom, comingByteCount ByteCount) (fits bool, kept bool, givesWay bool) {
	byteCount := message.retainedByteCount()
	loan, pressureLoan := self.receiveMemoryLoansWithLock(message.messageId, message.sequenceNumber, byteCount)
	next := message.sequenceNumber == self.holdPromise.ingressFloor
	roomByteCount := room.most()
	if next {
		// One message of each sequence does not wait for the others'.
		roomByteCount += comingByteCount
	}
	// the size is rounded up to 1 KiB
	remainder := byteCount - loan - pressureLoan
	return remainder < 1024 || remainder <= roomByteCount, 0 < pressureLoan && remainder < 1024,
		next && !(list.refusedNextSet && list.refusedNextNumber == message.sequenceNumber) &&
			self.receiveHoldsBeyondWithLock(message.sequenceNumber)
}

// The sender of this sequence as a peer this client sends to; nil without an
// open sequence to it.
func (self *ReceiveSequence) refusedPeer() *sendPeer {
	if self.client == nil || self.client.sendBuffer == nil {
		return nil
	}
	sendBuffer := self.client.sendBuffer
	sendBuffer.mutex.Lock()
	defer sendBuffer.mutex.Unlock()
	return sendBuffer.peers[self.source.SourceId]
}

// What a peer's acknowledgements told, shared by the open sequences to it.
type sendPeer struct {
	// under the SendBuffer's mutex
	sequenceCount int
	answered      atomic.Bool
	// It has acknowledged a message as delivered ahead of its order, or named the
	// place of one that could have been. Every client that does takes an
	// acknowledgement and the evictions it carries together, so it may be asked
	// for a message. A receive window alone does not show that.
	askable        atomic.Bool
	roundTripNanos atomic.Int64
}

// An acknowledgement of a message sent to the peer. Its tag is that of the copy
// it answers, so unlike the copy that follows an ask it cannot be mistaken for
// another one. A longer round trip counts at once, a shorter one bit by bit. One
// longer than refusedAskMaxWait is a link that stood still, and counts as that.
func (self *sendPeer) observe(client *Client, ack receiveAckMessage, now time.Time) {
	if self == nil {
		return
	}
	if !self.answered.Load() && self.answered.CompareAndSwap(false, true) {
		client.peerAnsweredCount.Add(1)
	}
	if (ack.deliveredImmediately || ack.immediateSequenceNumberSet) && !self.askable.Load() && self.askable.CompareAndSwap(false, true) {
		client.peerAskableCount.Add(1)
	}
	if ack.tag.set {
		if took := now.Sub(time.UnixMilli(int64(ack.tag.sendTime))); 0 <= took {
			roundTrip := time.Duration(self.roundTripNanos.Load())
			self.roundTripNanos.Store(int64(min(refusedAskMaxWait, max(refusedAskMinRoundTrip, took, roundTrip-(roundTrip-took)/8))))
		}
	}
}

func (self *SendBuffer) retainPeerWithLock(sequence *SendSequence) {
	if sequence.destination == ControlId {
		return
	}
	peer := self.peers[sequence.destination]
	if peer == nil {
		peer = &sendPeer{}
		if self.peers == nil {
			self.peers = map[Id]*sendPeer{}
		}
		self.peers[sequence.destination] = peer
	}
	peer.sequenceCount++
	sequence.peer = peer
}

func (self *SendBuffer) releasePeerWithLock(sequence *SendSequence) {
	peer := sequence.peer
	if peer == nil {
		return
	}
	peer.sequenceCount--
	if peer.sequenceCount == 0 && self.peers[sequence.destination] == peer {
		delete(self.peers, sequence.destination)
	}
}

// When the acknowledgement worker has to look at the list; zero without one.
func (self *ReceiveSequence) refusedLookTime() time.Time {
	if self.refused.Load() == nil {
		return time.Time{}
	}
	root := self.refusedMessageRoot()
	root.refusedMessages.stateLock.Lock()
	defer root.refusedMessages.stateLock.Unlock()
	if list := self.refused.Load(); list != nil {
		return list.lookAt
	}
	return time.Time{}
}

// A copy came of a message that was delivered before. Between copies of missing
// ones it is one of them: the next of those may be right behind it.
func (self *ReceiveSequence) noteCopyAgain(sequenceNumber uint64, now time.Time) {
	if self.refused.Load() == nil {
		return
	}
	root := self.refusedMessageRoot()
	root.refusedMessages.stateLock.Lock()
	defer root.refusedMessages.stateLock.Unlock()
	if list := self.refused.Load(); list != nil && list.copiesArrive(now) {
		list.noteCopy(sequenceNumber, now)
	}
}

// Progress may have made room or taken an asked message.
func (self *ReceiveSequence) lookAtRefusedSoon(now time.Time) {
	if self.refused.Load() == nil {
		return
	}
	root := self.refusedMessageRoot()
	root.refusedMessages.stateLock.Lock()
	defer root.refusedMessages.stateLock.Unlock()
	if list := self.refused.Load(); list != nil {
		list.lookSoon(now)
	}
}

// The messages to ask for now, for the acknowledgement worker alone: from the
// delivery point on, as many as there is room for, each once a round trip. While
// there is no room, none is asked for that was not before, but the next in order
// where held messages gave way to it, and once where they may. With room for a few,
// while no other sequence misses any, only the run from the next one on is. They
// are put into asks up to its capacity; when that is full, the next look is due at
// once. unwrapped: ask in plaintext.
func (self *ReceiveSequence) takeRefusedAsks(asks []refusedMessage, now time.Time) (_ []refusedMessage, unwrapped bool) {
	root := self.refusedMessageRoot()
	if root == nil || self.refused.Load() == nil {
		return nil, false
	}
	peer := self.refusedPeer()
	lists := &root.refusedMessages
	lists.stateLock.Lock()
	defer lists.stateLock.Unlock()
	list := self.refused.Load()
	if list == nil {
		return nil, false
	}
	list.lookAt, list.lookedAt = time.Time{}, now
	if peer != nil {
		list.roundTrip = time.Duration(peer.roundTripNanos.Load())
	}
	root.admissionLock.Lock()
	next, closed := self.holdPromise.ingressFloor, self.holdPromise.closed
	root.admissionLock.Unlock()
	taken := func(message *refusedMessage) bool {
		return message.sequenceNumber < next || message.sequenceNumber < next+refusedAskMaxAhead &&
			self.receiveQueue.GetBySequenceNumber(message.sequenceNumber) != nil
	}
	list.messages = slices.DeleteFunc(list.messages, func(message refusedMessage) bool {
		if !taken(&message) {
			return false
		}
		if message.marks&(refusedAsked|refusedAgain) == refusedAsked {
			list.answeredAt, list.refusalCount = now, 0
			list.askCount++
		}
		// Between copies nobody asked for, one that was is taken for one of them.
		if message.askCount == 0 || list.copiesArrive(now) {
			list.noteCopy(message.sequenceNumber, now)
		}
		return true
	})
	if closed || len(list.messages) == 0 {
		self.forgetRefusedWithLock(root)
		return nil, false
	}
	size := cap(list.messages)
	for refusedListMinCount < size && len(list.messages) <= size/4 {
		size /= 2
	}
	if size < cap(list.messages) {
		lists.resizeWithLock(root, list, size)
	}

	first := &list.messages[0]
	costByteCount := ByteCount(1024)
	for _, message := range list.messages {
		if next+refusedAskMaxAhead <= message.sequenceNumber {
			break
		}
		costByteCount = max(costByteCount, message.retainedByteCount())
	}
	comingByteCount := lists.comingWithLock(list, now)
	root.admissionLock.Lock()
	room := self.refusedRoomWithLock(list, comingByteCount)
	fits, kept, givesWay := self.refusedFitsWithLock(list, *first, room, comingByteCount)
	root.admissionLock.Unlock()
	if list.refusedRoomSet && list.refusedRoomByteCount+costByteCount <= room.most() && list.refusedWait() <= now.Sub(list.roomAt) {
		list.refusedRoomSet, list.roomAt, list.askCount = false, now, refusedAskMaxCount
	}
	list.askCount = min(refusedAskMaxCount, max(1, list.askCount))
	lookAt := now.Add(min(refusedAskLookInterval, list.wait()))
	askCount := list.askCount
	if 0 < list.queueLimit {
		// While the queue is full, only the next one in order is: all others wait for it,
		// and there may be a place when its copy comes.
		places := min(list.queueLimit-self.packQueueCount.Load(), int64(self.packQueueRoomByteCount()/costByteCount))
		if places < 1 && first.sequenceNumber != next {
			list.lookAt = lookAt
			return nil, false
		}
		askCount = min(askCount, int(max(1, places)))
	}
	// Room for a few is soon gone again. Copies that find it taken cost a download
	// that is alone more than the others bring, so its sender keeps its own timing.
	// But an ask starts that timer again, so what was asked for once still is. And
	// a run from the next one on needs no more than the room of one.
	few := len(lists.lists) == 1 && list.fewFit(room)
	if !fits {
		// Nothing but the first: where held messages may give way to it, or where
		// it was asked for so long ago that its ask or its copy may be lost.
		if !givesWay && (!first.asked() || first.marks&refusedAgain != 0 || now.Before(list.timeOf(first).Add(refusedAskMaxWait))) {
			list.lookAt = lookAt
			list.comingCount, list.comingByteCount = 0, 0
			return nil, false
		}
		askCount = 1
	}
	list.comingCount, list.comingByteCount = 0, 0
	// While the sender's own copies come, none is asked for but the next in order,
	// and that only once they are past it: else its copy is the next to come, and
	// each message would be asked for as it becomes the next.
	// What was asked for before still counts as coming.
	copiesArrive := list.copiesArrive(now)
	repairedBelow, index := self.repairedBelow(room.boundary), 0
	// The run from the next one on, without one that was never refused, goes through
	// one by one: each is delivered as it comes, and leaves its room to the one after
	// it. Those above the run stay until what is missing below them has come.
	neededByteCount, run := ByteCount(0), true
	for number, count := next, 0; number < next+refusedAskMaxAhead && count < askCount && index < len(list.messages); number++ {
		message := &list.messages[index]
		missing := number < message.sequenceNumber
		if missing && self.receiveQueue.GetBySequenceNumber(number) != nil {
			continue
		}
		// One that was never refused is still on its way, or lost. It needs room
		// as well, as much as the one after it, and ends the run.
		run = run && !missing
		byteCount := message.retainedByteCount()
		if number < room.boundary {
			promised := min(byteCount, room.promisedByteCount)
			room.promisedByteCount -= promised
			byteCount -= promised
		}
		if run {
			neededByteCount = max(neededByteCount, byteCount)
		} else {
			neededByteCount += byteCount
		}
		if 0 < count && room.upTo(number) < neededByteCount && !(run && neededByteCount <= room.runByteCount) {
			break
		}
		count++
		if missing {
			continue
		}
		index++
		waits := copiesArrive && (number != next || list.copyNumber <= number)
		if few && message.askCount == 0 && !run || waits && !message.asked() {
			// It needs its room before those above it all the same.
			continue
		}
		if message.marks&(refusedAsked|refusedRepeated) == 0 && list.repeatedBySender(message, repairedBelow, now) {
			// as if it was asked for now
			message.at, message.marks = list.milliseconds(now), refusedAsked|refusedRepeated
		}
		if message.asked() {
			if again := list.askAgainTime(message, kept && number == next); now.Before(again) {
				if again.Before(lookAt) {
					lookAt = again
				}
				if message.marks&refusedAgain == 0 {
					list.comingWithLock(message, run, again)
				}
				continue
			}
		}
		if waits {
			continue
		}
		if self.hasCopy(message.sequenceNumber) {
			// That may be the one just refused, which is soon gone.
			if soon := now.Add(refusedAskInterval); soon.Before(lookAt) {
				lookAt = soon
			}
			continue
		}
		if len(asks) == cap(asks) {
			lookAt = now
			break
		}
		message.at = list.milliseconds(now)
		message.askCount = min(message.askCount, 1<<8-2) + 1
		message.marks = message.marks&^refusedAgain | refusedAsked
		list.comingWithLock(message, run, list.askAgainTime(message, false))
		asks = append(asks, *message)
	}
	list.lookAt = lookAt
	return asks, list.unwrapped
}

// Whether there is too little room for the first refusedAskFewCount messages.
func (self *refusedMessages) fewFit(room refusedRoom) bool {
	byteCount := ByteCount(0)
	for _, message := range self.messages[:min(len(self.messages), refusedAskFewCount)] {
		byteCount += message.retainedByteCount()
	}
	return room.most()+room.promisedByteCount < byteCount
}

// With the lists' stateLock. A message asked for counts as coming until then. Those
// of the run come first, and need the room of one.
func (self *refusedMessages) comingWithLock(message *refusedMessage, run bool, until time.Time) {
	self.comingCount++
	if run {
		self.comingByteCount = max(self.comingByteCount, message.retainedByteCount())
	} else {
		self.comingByteCount += message.retainedByteCount()
	}
	if self.comingUntil.Before(until) {
		self.comingUntil = until
	}
}

// The acknowledgement that asks for one message.
func refusedAsk(message refusedMessage, unwrapped bool, transportType TransportType) sequenceAck {
	return sequenceAck{
		sequenceNumber:                   message.sequenceNumber,
		messageId:                        message.messageId,
		selective:                        true,
		compactContractRecoverySupported: true,
		unwrapped:                        unwrapped,
		transportType:                    transportType,
	}
}

// With the lists' stateLock.
func (self *ReceiveSequence) forgetRefusedWithLock(root *TransferMemoryBudget) {
	if list := self.refused.Load(); list != nil {
		root.refusedMessages.closeWithLock(root, list)
		self.refused.Store(nil)
	}
}

// The sequence ends: its list goes, and a reader still refusing opens no other.
func (self *ReceiveSequence) closeRefused() {
	if root := self.refusedMessageRoot(); root != nil {
		root.refusedMessages.stateLock.Lock()
		defer root.refusedMessages.stateLock.Unlock()
		self.refusedClosed = true
		self.forgetRefusedWithLock(root)
	}
}

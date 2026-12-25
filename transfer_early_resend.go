// A lane that rested for a while, or a new one, has no round trip to time its first
// messages by. If one of them is lost, it is written again only after
// MinResendInterval, and a page waits that long for a lost request. But the last answer
// from the same destination over a relayed H1 connection, on any lane, shows about how
// long one takes. So each message that such a lane was given is written once more when
// it is the oldest and an answer like that would be here.
// SendBufferSettings.EarlyResendRttScale turns this on.
//
// That copy is extra, and the message is written at each of its own times too. The copy
// leaves the message as it is: its frame, its timer, its round trip and what counts its
// writes. It has a tag of its own, so the answer tells which of the two arrived. The
// answer to the first write is taken as without the copy. The one that the copy brought
// would not have come yet without it: it ends messages and moves no time.
package connect

import (
	"errors"
	"time"
)

// How much longer or shorter the extra copy can be on its way than the first write, for a
// repeated answer to be known as one (answersEarlyResendAgain). An app that takes this
// close to the copy's interval is taken for a lost answer.
const earlyResendWayTolerance = 20 * time.Millisecond

// earlyResendState is owned by the send worker.
type earlyResendState struct {
	// The messages from the first number to before the second were written while the lane
	// had no round trip, and had no extra copy yet.
	fromSequenceNumber uint64
	endSequenceNumber  uint64
	// the copy is on its way to the route
	writing bool
	// the tag of the copy that has no answer yet, zero without one, and when the last
	// copy was written, zero if not over a relayed H1 connection. Written under
	// resendQueue.stateLock, for answersEarlyResendAgain.
	tagSendTime    uint64
	writtenAtNanos int64
	// when the answer to that copy would be here, or the message's own time if that is
	// earlier and the receiver asked for the message
	answerDue time.Time
}

// The item was written for the first time. A lane that has no round trip opens with it
// when nothing else is on the way. With ApplicationPacing an extra copy would change the
// pace of the other messages, and with ReliableLaneProvenRecovery its answer would write
// the next one later than the answer to a timer's write. So there is none with either.
func (self *SendSequence) observeEarlyResendWrite(item *sendItem) {
	if self.windowPacer.service == nil || self.sendBufferSettings.EarlyResendRttScale <= 0 || self.sendBufferSettings.ApplicationPacing ||
		self.sendBufferSettings.ReliableLaneProvenRecovery || self.rttWindow.Estimate().Sampled() {
		return
	}
	state := &self.earlyResend
	if len(self.sendItems) != 0 && self.sendItems[0] == item {
		state.fromSequenceNumber = item.sequenceNumber
		self.setEarlyResendCopy(sequenceTag{}, 0)
	}
	state.endSequenceNumber = item.sequenceNumber + 1
}

// Writes the oldest message once more when that is due, unless its own timer writes it
// about as soon.
// Returns how long the loop can wait, at most the timeout, and whether it has to look at
// the messages again because the write can have taken a while.
func (self *SendSequence) startEarlyResend(at time.Time, timeout time.Duration) (time.Duration, bool) {
	state := &self.earlyResend
	if len(self.sendItems) == 0 {
		return timeout, false
	}
	item := self.sendItems[0]
	if item.sequenceNumber < state.fromSequenceNumber || state.endSequenceNumber <= item.sequenceNumber ||
		!self.writtenOnceOnH1(item) {
		return timeout, false
	}
	interval := self.windowPacer.service.lastAnswerResendInterval(self.sendBufferSettings.EarlyResendRttScale, self.sendBufferSettings.RttMinResendInterval)
	if interval == 0 {
		return timeout, false
	}
	if due := self.firstPhysicalRecoveryTime(item).Add(interval); at.Before(due) {
		return min(timeout, due.Sub(at)), false
	}
	if item.resendTime.Sub(at) < self.sendBufferSettings.RttMinResendInterval {
		return timeout, false
	}
	state.fromSequenceNumber = item.sequenceNumber + 1
	self.writeEarlyResend(item)
	state.answerDue = time.Now().Add(interval)
	return timeout, true
}

// The receiver acknowledges the item before its order, or asks for it, which begins the
// same way and drops the item's own time. An ask that waits doesn't wait past that.
func (self *SendSequence) keepEarlyResendOwnTime(item *sendItem) {
	if self.sendItems[0] == item && !item.selectiveAcked && item.resendTime.Before(self.earlyResend.answerDue) {
		self.earlyResend.answerDue = item.resendTime
	}
}

// Until when an ask for the item waits; zero if no extra copy of it is on its way. A
// receiver that asks before the copy's answer would be here has not seen the copy yet.
// The caller holds resendQueue.stateLock.
func (self *SendSequence) earlyResendAnswerDue(item *sendItem) time.Time {
	if self.earlyResend.tagSendTime == 0 || len(self.sendItems) == 0 || self.sendItems[0] != item {
		return time.Time{}
	}
	return self.earlyResend.answerDue
}

// A copy that can't be made or written is left out: the message has its own timer.
func (self *SendSequence) writeEarlyResend(item *sendItem) {
	budget, heldByteCount := item.memoryBudget, ByteCount(0)
	head, err := self.headFrame(item, false, func(byteCount ByteCount) bool {
		byteCount = retainedAllocationByteCount(retainedMessageCapacity(byteCount))
		if budget != nil && budget.TryReserve(byteCount) {
			heldByteCount = byteCount
		}
		return budget == nil || heldByteCount != 0
	})
	defer func() {
		if heldByteCount != 0 {
			budget.Release(heldByteCount)
		}
	}()
	if err != nil {
		return
	}
	defer MessagePoolReturn(head.transferFrameBytes)
	self.earlyResend.writing = true
	disposition, err := self.writeMaybeWrappedBytes(head.transferFrameBytes,
		sendTransferPath(self.client.ClientId(), DestinationId(self.destination)), item.forceUnwrapped, item, true, false)
	self.earlyResend.writing = false
	if errors.Is(err, errWindowPacingAcknowledged) || errors.Is(err, errSendAckLifetime) {
		return
	}
	self.client.recordSendRecovery(sendRecoveryNone, err)
	if err != nil {
		return
	}
	self.resendWriteCount.Add(1)
	self.resendWriteByteCount.Add(uint64(len(head.transferFrameBytes)))
	writtenAtNanos := int64(0)
	if disposition.transportType == TransportTypeH1 {
		writtenAtNanos = self.client.feedbackArrivalNanos(time.Now())
	}
	self.setEarlyResendCopy(head.tag, writtenAtNanos)
}

func (self *SendSequence) setEarlyResendCopy(tag sequenceTag, writtenAtNanos int64) {
	self.resendQueue.stateLock.Lock()
	defer self.resendQueue.stateLock.Unlock()
	self.earlyResend.tagSendTime = tag.sendTime
	self.earlyResend.writtenAtNanos = writtenAtNanos
}

// Reports whether the receiver answered the first write of the item again when the extra
// copy came, because its first answer was lost: it had the item for as long as the copy
// was written after it. If its app only took long, that is a longer or a shorter time.
// An item written just before the copy, or after it, is answered for the first time.
// The caller holds resendQueue.stateLock.
func (self *SendSequence) answersEarlyResendAgain(item *sendItem, kept time.Duration) bool {
	after := time.Duration(self.earlyResend.writtenAtNanos - item.pacingSentAtNanos)
	return self.earlyResend.tagSendTime != 0 && earlyResendWayTolerance < after &&
		(kept-after).Abs() <= earlyResendWayTolerance
}

// Reports whether this cumulative acknowledgement is the answer to an extra copy: it has
// the copy's tag, repeats a lost answer, or ends messages that the receiver held while it
// lacked the oldest. The answer to a message written after the copy shows that the copy's
// own was lost. It can't tell whether the first write had arrived, and is taken as if not:
// so it postpones nothing. Once the oldest was written again for another reason too, only
// the tag tells.
func (self *SendSequence) takeEarlyResendAnswer(item *sendItem, tag sequenceTag) bool {
	state := &self.earlyResend
	if state.tagSendTime == 0 || item == nil || len(self.sendItems) == 0 {
		return false
	}
	oldest := self.sendItems[0]
	answered := item == oldest && tag.set && tag.sendTime == state.tagSendTime
	self.resendQueue.stateLock.Lock()
	writtenOnce := oldest.rttState != sendItemRttUnavailable
	answered = answered || writtenOnce && item.rttState == sendItemRttAnsweredAgain
	self.resendQueue.stateLock.Unlock()
	if writtenOnce {
		answered = answered || state.writtenAtNanos != 0 && state.writtenAtNanos < item.pacingSentAtNanos
		for _, sent := range self.sendItems[1:] {
			if item.sequenceNumber < sent.sequenceNumber {
				break
			}
			answered = answered || sent.selectiveAcked
		}
	}
	writtenAtNanos := state.writtenAtNanos
	self.setEarlyResendCopy(sequenceTag{}, writtenAtNanos)
	return answered
}

func (self *SendSequence) writtenOnceOnH1(item *sendItem) bool {
	self.resendQueue.stateLock.Lock()
	defer self.resendQueue.stateLock.Unlock()
	return item.rttH1 && item.rttState == sendItemRttWriteConfirmed
}

// The item's own acknowledgement arrived, or the one to its extra copy. If it doesn't tell
// how long the receiver kept the message there are no extra copies until one does again:
// the answer to a copy could not be told from a late answer to the first write. Without a
// tag it is only repeated, for the receive window, and says nothing about that.
func (self *SendSequence) observeLastAnswer(item *sendItem, tag sequenceTag, earlyAnswer bool, receiverTiming bool, at time.Time) {
	if !receiverTiming {
		if service := self.windowPacer.service; service != nil && tag.set {
			service.forgetLastAnswer()
		}
		return
	}
	sentAtNanos := item.pacingSentAtNanos
	// the answer to a message written after the copy is its own
	if writtenAtNanos := self.earlyResend.writtenAtNanos; earlyAnswer && (writtenAtNanos == 0 || sentAtNanos < writtenAtNanos) {
		sentAtNanos = writtenAtNanos
	}
	if service := self.windowPacer.service; service != nil && item.rttH1 && sentAtNanos != 0 {
		service.observeLastAnswer(sentAtNanos, at)
	}
}

// If the message's own timer wrote it again the answer may belong to any of these writes.
// The time since the first is then the longest that a round trip can be, and counts
// until the next answer. So a path that became longer costs one copy that was not needed,
// and not one for each first message.
func (self *windowPacingService) observeLastAnswer(sentAtNanos int64, at time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.qualityChangedAt.IsZero() || self.qualityChangedAt.UnixNano() < sentAtNanos {
		self.lastAnswerTime = at.Sub(time.Unix(0, sentAtNanos))
	}
}

func (self *windowPacingService) forgetLastAnswer() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lastAnswerTime = 0
}

// Zero, so without an extra copy, before the first answer that tells how long the
// receiver kept the message, and again after one that doesn't or a change of the network.
func (self *windowPacingService) lastAnswerResendInterval(scale float32, floor time.Duration) time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.lastAnswerTime <= 0 {
		return 0
	}
	return max(time.Duration(float64(self.lastAnswerTime)*float64(scale)), floor)
}

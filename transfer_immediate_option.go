// Reliable unordered delivery is independent of memory policy and routing.
package connect

import "time"

// Requests delivery without waiting for missing sequence predecessors.
// ACKs, retries and downstream custody remain reliable. Old peers may ignore
// the request and deliver in order. This option does not exempt DATA bytes.
func DeliverImmediately() transferOptionsDeliverImmediately {
	return transferOptionsDeliverImmediately{}
}

type transferOptionsDeliverImmediately struct{}

// Coalescing never grants immediate delivery to an ordered sibling.
func (self sendAckRecord) deliversImmediately() bool {
	return self.deliverImmediately || self.group != nil && self.group.ack.deliverImmediately
}

func (self *sendAckSet) deliversImmediately() bool {
	return self.budgetTracked && !self.hasOrdered
}

// Reports whether a SYN-ACK first written at now may still ask for immediate
// delivery (SendBufferSettings.ImmediateHandshakeMaxGapAge). The oldest
// outstanding item without a selective ACK is the first ordinal the receiver
// may be missing, and its first write starts the gap. A selective ACK
// refreshes an item's sendTime, but such an item is no gap. Called by the
// send worker, the sole sendItems mutator.
func (self *SendSequence) immediateGapYoung(now time.Time) bool {
	ageDeadline, exists := self.immediateGapAgeDeadline()
	return !exists || now.Before(ageDeadline)
}

// The bound is inclusive. Recheck one tick after the oldest gap reaches it.
func (self *SendSequence) immediateGapAgeDeadline() (time.Time, bool) {
	for _, item := range self.sendItems {
		if item != nil && !item.selectiveAcked {
			maxGapAge := self.sendBufferSettings.ImmediateHandshakeMaxGapAge
			if maxGapAge <= 0 {
				return time.Time{}, true
			}
			return item.sendTime.Add(maxGapAge).Add(time.Nanosecond), true
		}
	}
	return time.Time{}, false
}

// Immediate custody is bounded separately from DATA windows. Reliable
// receipts recycle the count even behind a DATA gap.
func (self *SendSequence) immediateSlotsFull() bool {
	return self.immediateSendCount >= max(1, self.immediateSendLimit)
}

// A handshake will serialize in order behind an aged gap. For a logical
// group, every possible next chunk includes its first remaining frame,
// even when a carrier change shrinks the envelope. Recheck each suffix.
func (self *SendPack) canSendHandshakeInOrder() bool {
	if !self.DeliverImmediately || self.pureTcpAck {
		return false
	}
	if self.logicalGroup {
		start := self.groupFrameIndex
		return start < len(self.Frames) && immediateIpHandshakeFrames(self.Frames[start:start+1])
	}
	return immediateIpHandshakeFrames(self.frameList())
}

// Checks whether the next wire Pack can proceed with the current receipt count.
func (self *SendSequence) immediateSendAvailable(pack *SendPack, now time.Time) bool {
	return !pack.DeliverImmediately || !self.immediateSlotsFull() ||
		pack.canSendHandshakeInOrder() && !self.immediateGapYoung(now)
}

// Returns the next time a queued handshake can proceed in order.
func (self *SendSequence) queuedHandshakeAgeDeadline(scheduler *sendPackScheduler, now time.Time) time.Time {
	if self.immediateSlotsFull() {
		if deadline, exists := self.immediateGapAgeDeadline(); exists && now.Before(deadline) {
			for _, pack := range scheduler.order {
				if pack.canSendHandshakeInOrder() {
					return deadline
				}
			}
		}
	}
	return time.Time{}
}

// Count pressure is observed only with a real queued immediate owner. It never
// changes DATA admission or creates a byte reservation. The owner publishes it
// through the existing optional immutable diagnostic snapshot.
func (self *SendSequence) observeImmediateCapacityWait(scheduler *sendPackScheduler, now time.Time) {
	blocked := false
	if self.immediateSendCount >= max(1, self.immediateSendLimit) {
		for _, pack := range scheduler.order {
			if !self.immediateSendAvailable(pack, now) {
				blocked = true
				break
			}
		}
	}
	if blocked && self.immediateWaitStart.IsZero() {
		self.immediateWaitCount++
		self.immediateWaitStart = now
	} else if !blocked && !self.immediateWaitStart.IsZero() {
		self.immediateWaitNanos += max(time.Duration(0), now.Sub(self.immediateWaitStart))
		self.immediateWaitStart = time.Time{}
	}
}

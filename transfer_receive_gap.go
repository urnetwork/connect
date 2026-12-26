package connect

// transfer_receive_gap.go -- the receive gaps a Client holds open, for the
// owner that routes through it.
//
// A ReceiveSequence delivers in order. When an item arrives past a missing
// predecessor, every later item waits behind the hole until the predecessor
// arrives or ReceiveBufferSettings.GapTimeout ends the sequence, so one lost
// item freezes the peer's whole return stream on that sequence. The owner of a
// window client (the multi client) reads two facts here: since when the stream
// longest frozen has stood still, so new flows can avoid an exit whose return
// stream is frozen, and the moment a hole times out, so the exit can leave its
// window and its flows re-home instead of waiting on a stream that will not
// resume.
//
// The clock. A stream stands still behind one missing item, so its age counts
// from the later of two moments: when the earliest held item arrived, which
// made the hole visible, and when the delivery point last moved. A stream that
// closes one hole after another delivers, and what it holds behind the next
// hole may have arrived long before the stream came to it. The send side
// counts the same way (SendSequence.ackLifetimeDeadline, transfer_send_hole.go).
//
// The sequence worker publishes its hole only when the hole changes, so the
// per-Pack cost is one comparison. The registry takes its own leaf lock and
// calls out to nothing while it holds it. Control sequences are not counted:
// a gap from the platform says nothing about the peer the Client routes to.

import (
	"sync"
	"time"
)

// Called once on the sequence worker when a hole times out and ends its
// sequence, with the timer that fired. Must not block and must not join the
// Client.
type receiveGapTimeoutFunction = func(source TransferPath, timeout time.Duration)

// One open hole: the source of the sequence and since when its stream has
// stood still behind the missing item (ReceiveSequence.gapSince).
type receiveGap struct {
	source TransferPath
	since  time.Time
}

// The open holes of one Client, by sequence. The zero value is ready to use.
// Safe for concurrent use.
type receiveGapRegistry struct {
	stateLock sync.Mutex
	gaps      map[*ReceiveSequence]receiveGap
}

// Records the sequence's open hole, or clears it for a zero since.
func (self *receiveGapRegistry) set(sequence *ReceiveSequence, source TransferPath, since time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if since.IsZero() {
		delete(self.gaps, sequence)
		return
	}
	if self.gaps == nil {
		self.gaps = map[*ReceiveSequence]receiveGap{}
	}
	self.gaps[sequence] = receiveGap{
		source: source,
		since:  since,
	}
}

// Since when the peer's stream longest frozen has stood still; zero when no
// hole is open.
func (self *receiveGapRegistry) oldest() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	oldest := time.Time{}
	for _, gap := range self.gaps {
		if gap.source.IsControlSource() {
			continue
		}
		if oldest.IsZero() || gap.since.Before(oldest) {
			oldest = gap.since
		}
	}
	return oldest
}

// Since when the peer's stream longest frozen has stood still: it holds an
// item past a missing predecessor, and nothing has been delivered since. Zero
// when no gap is open. Safe for concurrent use; takes only the registry's leaf
// lock.
func (self *Client) oldestReceiveGap() time.Time {
	return self.receiveGaps.oldest()
}

// Installs the owner's notice for a hole that timed out (see
// receiveGapTimedOut). Nil removes it. Safe for concurrent use.
func (self *Client) setReceiveGapTimeoutCallback(callback receiveGapTimeoutFunction) {
	if callback == nil {
		self.receiveGapTimeoutCallback.Store(nil)
		return
	}
	self.receiveGapTimeoutCallback.Store(&callback)
}

// Tells the owner that a hole from source outlived timeout, GapTimeout or
// WarmGapTimeout, and ended its sequence. Runs on that sequence's worker. A
// control source is not the owner's peer and is not reported.
func (self *Client) receiveGapTimedOut(source TransferPath, timeout time.Duration) {
	if source.IsControlSource() {
		return
	}
	if callback := self.receiveGapTimeoutCallback.Load(); callback != nil {
		(*callback)(source, timeout)
	}
}

// Moves the delivery point to next, at now. Called only by Run.
func (self *ReceiveSequence) moveDeliveryPoint(next uint64, now time.Time) {
	self.nextSequenceNumber = next
	self.deliveryPointTime = now
}

// Since when the stream stands still behind the hole at the delivery point,
// given when the earliest item past it arrived: no earlier than the delivery
// point's last move. Called only by Run.
func (self *ReceiveSequence) gapSince(arrived time.Time) time.Time {
	if arrived.Before(self.deliveryPointTime) {
		return self.deliveryPointTime
	}
	return arrived
}

// When the hole the stream has stood behind since then times out, judged at
// now, and the timer that ends it: GapTimeout after since, unless the
// sequence's client is a window client whose owner gives evidence about the
// device's link (exitTimer). Then the hole does not time out while that link
// is silent, its age counts from no earlier than the end of the silence, and
// the short WarmGapTimeout applies only while the tunnel receives from other
// exits. Called only by Run.
func (self *ReceiveSequence) gapTimeoutDeadline(since time.Time, now time.Time) (time.Time, time.Duration) {
	return self.client.exitTimer(
		since,
		self.receiveBufferSettings.GapTimeout,
		self.receiveBufferSettings.WarmGapTimeout,
		now,
	)
}

// Records this sequence's open hole on its Client when it changes: since is
// when the stream began to stand behind it (gapSince), zero when no hole is
// open. Called only by the sequence worker.
func (self *ReceiveSequence) publishReceiveGap(since time.Time) {
	if self.publishedGapSince.Equal(since) {
		return
	}
	self.publishedGapSince = since
	if self.client == nil {
		return
	}
	self.client.receiveGaps.set(self, self.source, since)
}

// Publishes the last message held behind the open gap, for the admission of
// what arrives next: since is when the stream began to stand behind the gap,
// zero when none is open. Called only by the sequence worker.
func (self *ReceiveSequence) publishHeldTail(since time.Time) {
	number := uint64(0)
	if !since.IsZero() {
		if item := self.receiveQueue.PeekLast(); item != nil {
			number = item.sequenceNumber
		}
	}
	self.heldTailNumber.Store(number)
}

// What a message leaves free for the other sequences (ReceiveGapFreeDivisor):
// nothing where the sequence has no gap, and nothing for a message before the
// last one held, which fills the gap or a later hole.
// Caller holds the lock of root, the admission root.
func (self *ReceiveSequence) gapFreeByteCountWithLock(root *TransferMemoryBudget, sequenceNumber uint64) ByteCount {
	heldTailNumber := self.heldTailNumber.Load()
	divisor := self.receiveBufferSettings.ReceiveGapFreeDivisor
	if heldTailNumber == 0 || sequenceNumber <= heldTailNumber || divisor <= 0 {
		return 0
	}
	freeByteCount := min(root.nominalByteCount/ByteCount(divisor), root.liveTotalByteCount()/16)
	if freeByteCount < self.receiveBufferSettings.ReceiveGapFreeMinByteCount {
		return 0
	}
	return freeByteCount
}

// Whether byteCount more for a message leaves the other sequences their room. Not
// asked for one that its sender has none open before (head): it doesn't wait behind
// the gap. Where the sequence started over it is what closes it, past the last one held
// too, and lets go of all that is held.
// Caller holds the lock of root, the admission root.
func (self *ReceiveSequence) leavesGapFreeRoomWithLock(root *TransferMemoryBudget, sequenceNumber uint64, byteCount ByteCount) bool {
	freeByteCount := self.gapFreeByteCountWithLock(root, sequenceNumber)
	usedByteCount := root.usedByteCount.Load() + root.quotaByteCount.Load()
	return freeByteCount == 0 || usedByteCount+byteCount <= root.liveTotalByteCount()-freeByteCount
}

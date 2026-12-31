// The share of a transfer budget tree that the envelopes of open send
// sequences may hold (SendBufferSettings.SequenceMemoryByteCount), counted
// over every client of the tree, and the negotiated data lanes that give their
// envelopes back when it falls.
//
// A device's window clients share one root. Each opens up to
// LogicalDataLaneCount data lanes, and an open lane holds its envelope until
// its idle timeout. Bounded for each client alone, the envelopes of all of them
// could fill the root, or a cut of the root (the sdk's memory brake, a measured
// reserve) could fall below them. Nothing then gave a byte back before a lane
// timed out, and every message that arrived meanwhile was refused.
//
// Only data lanes follow the share: a flow without a lane of its own rides lane
// zero at once. A lane zero, and a lane the peer's key names, has no other
// place to go and keeps its client's own bounds.
package connect

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// The open send sequences of one budget tree. Only the admission root keeps it.
type sendSequenceEnvelopes struct {
	// what the envelopes of all of them hold, or wait for
	byteCount atomic.Int64

	// Taken with a buffer's mutex held or none, and before the root's
	// admissionLock.
	stateLock sync.Mutex
	// The negotiated data lanes among them, and whether each has been told to
	// close for the share (retireIdleLanesWithLock, closeForShare).
	lanes map[*SendSequence]bool
	// what the envelopes of the lanes told to close still hold
	closingByteCount ByteCount
}

func (self *sendSequenceEnvelopes) addLane(lane *SendSequence) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.lanes == nil {
		self.lanes = map[*SendSequence]bool{}
	}
	self.lanes[lane] = false
}

// Drops a lane that has ended. release gives its envelope back, in the same
// step in which the lane stops counting as one that closes.
func (self *sendSequenceEnvelopes) removeLane(lane *SendSequence, release func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.lanes[lane] {
		self.closingByteCount -= lane.admission.byteCount
	}
	delete(self.lanes, lane)
	release()
}

// How far the envelopes are past their share once the lanes told to close have
// ended. Caller holds stateLock.
func (self *sendSequenceEnvelopes) excessByteCountWithLock() ByteCount {
	for lane := range self.lanes {
		// the clients of a tree share its queues, so any of them can tell
		return lane.sendBuffer.sequenceExcessByteCount(0) - self.closingByteCount
	}
	return 0
}

// Asks idle data lanes to close, the least recently used first over all the
// clients of the tree, until the envelopes are back within their share. Each
// lane decides on its own loop, as for a sender that waits for its place
// (SendBuffer.openSendSequence): one that is in use again declines
// (laneDeclined), and one in use now closes when it goes idle (closeForShare).
func (self *sendSequenceEnvelopes) retireIdleLanes() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.retireIdleLanesWithLock()
}

func (self *sendSequenceEnvelopes) retireIdleLanesWithLock() {
	excess := self.excessByteCountWithLock()
	if excess <= 0 {
		return
	}
	type idleLane struct {
		lane      *SendSequence
		idleSince int64
	}
	idle := make([]idleLane, 0, len(self.lanes))
	for lane, closing := range self.lanes {
		if idleSince := lane.reclaimableSince(); !closing && idleSince != 0 {
			idle = append(idle, idleLane{lane: lane, idleSince: idleSince})
		}
	}
	slices.SortFunc(idle, func(a idleLane, b idleLane) int {
		return cmp.Compare(a.idleSince, b.idleSince)
	})
	for _, candidate := range idle {
		if excess <= 0 {
			return
		}
		excess -= candidate.lane.admission.byteCount
		self.lanes[candidate.lane] = true
		self.closingByteCount += candidate.lane.admission.byteCount
		select {
		case candidate.lane.idleReclaim <- struct{}{}:
		default:
			// asked already
		}
	}
}

// Whether a data lane that goes idle now is to close, because the envelopes
// are past their share. The lane then closes, or declines (laneDeclined).
func (self *sendSequenceEnvelopes) closeForShare(lane *SendSequence) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	closing, ok := self.lanes[lane]
	if !ok || !closing && self.excessByteCountWithLock() <= 0 {
		return false
	}
	if !closing {
		self.lanes[lane] = true
		self.closingByteCount += lane.admission.byteCount
	}
	return true
}

// A lane told to close is in use again: the next one takes its turn.
func (self *sendSequenceEnvelopes) laneDeclined(lane *SendSequence) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.lanes[lane] {
		return
	}
	self.lanes[lane] = false
	self.closingByteCount -= lane.admission.byteCount
	self.retireIdleLanesWithLock()
}

// Since when this sequence has been idle, in unix nanoseconds, as an idle
// reclaim may ask it to close. Zero while it has work, and after it declined
// (reclaimDeclinedModId) while what held it open then still does: an open Pack,
// or the data lanes of a lane zero.
func (self *SendSequence) reclaimableSince() int64 {
	idleSince := self.reclaimIdleSince.Load()
	if idleSince == 0 {
		return 0
	}
	if declined := self.reclaimDeclinedModId.Load(); declined != 0 && declined == self.idleCondition.Checkpoint()+1 &&
		self.idleCondition.HasOpenUpdate() {
		return 0
	}
	return idleSince
}

// The envelopes of the tree this data lane's own is part of. Nil for any other
// sequence, and for a lane that was admitted without a charge.
func (self *SendSequence) sharedEnvelopes() *sendSequenceEnvelopes {
	if self.logicalLaneBaseSequence == nil || self.admission.budget == nil {
		return nil
	}
	return &self.admission.budget.admissionRoot().sendSequences
}

// The budget that pays for the envelopes of this client's sequences: its
// transfer node, the parent of its resend leaf. Nil when it has none or no
// envelope is set.
func (self *SendBuffer) sequenceBudget() *TransferMemoryBudget {
	if self.sendBufferSettings.SequenceMemoryByteCount <= 0 || self.sendBufferSettings.ResendQueueBudget == nil {
		return nil
	}
	return self.sendBufferSettings.ResendQueueBudget.Parent()
}

// How far the envelopes of the whole tree, with additional more, are past their
// share: SequenceMemoryMaxFraction of what the root's live limit leaves beside
// everything in it that is neither an envelope nor a queued message, such as a
// device's key pins and nat flows. That part stays whatever the sequences do,
// so a share of the limit itself would leave the messages little or nothing
// under a low limit. Not positive when the envelopes fit, or without a budget.
// The root's admissionLock makes the readings one moment's: read one by one, a
// message released between two of them would count as a standing owner, and
// close one lane too many.
func (self *SendBuffer) sequenceExcessByteCount(additional ByteCount) ByteCount {
	budget := self.sequenceBudget()
	if budget == nil {
		return 0
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	envelopes := root.sendSequences.byteCount.Load()
	standing := root.UsedByteCount() - envelopes
	receive := self.client.settings.ReceiveBufferSettings
	queues := [...]*TransferMemoryBudget{self.sendBufferSettings.ResendQueueBudget,
		receive.ReceiveQueueBudget, receive.ReceiveHeadRecoveryBudget, receive.PackQueueBudget}
	for i, queue := range queues {
		if queue != nil && queue != root && queue.admissionRoot() == root && !slices.Contains(queues[:i], queue) {
			standing -= queue.UsedByteCount()
		}
	}
	share := max(0, root.TotalByteCount()-max(0, standing))
	if fraction := self.sendBufferSettings.SequenceMemoryMaxFraction; 0 < fraction && fraction < 1 {
		share = ByteCount(float64(share) * fraction)
	}
	return envelopes + additional - share
}

// Counts byteCount more, or less, of this client's envelopes. Caller holds the
// buffer's mutex.
func (self *SendBuffer) countSequenceEnvelopesWithLock(byteCount ByteCount) {
	self.sequenceAdmissionByteCount += byteCount
	if budget := self.sequenceBudget(); budget != nil {
		budget.admissionRoot().sendSequences.byteCount.Add(byteCount)
	}
}

// Whether a new data lane may open: the envelopes of the tree are within their
// share with it, and the peer no longer keeps the receive sequence of the last
// one, which closed early. A new sequence beside that one would have its first
// messages dropped by a peer that keeps none for it
// (ReceiveBufferSettings.SuccessorPackMaxCount), and resent at the cold resend
// floor. Caller holds the buffer's mutex.
func (self *SendBuffer) dataLaneAvailableWithLock(id sendSequenceId) bool {
	if until, ok := self.dataLaneClosedUntil[id]; ok {
		if time.Now().Before(until) {
			return false
		}
		delete(self.dataLaneClosedUntil, id)
	}
	return self.sequenceExcessByteCount(self.sendBufferSettings.SequenceMemoryByteCount) <= 0
}

// Records that a data lane closed before its idle timeout: it stays closed for
// what was left of that (dataLaneAvailableWithLock).
func (self *SendBuffer) dataLaneClosedEarly(id sendSequenceId, idleSince time.Time) {
	now := time.Now()
	until := idleSince.Add(self.sendBufferSettings.sequenceIdleTimeout(id.Destination, id.EncryptionRole, id.LogicalLane))
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for closedId, closedUntil := range self.dataLaneClosedUntil {
		if !now.Before(closedUntil) {
			delete(self.dataLaneClosedUntil, closedId)
		}
	}
	if !now.Before(until) {
		return
	}
	if self.dataLaneClosedUntil == nil {
		self.dataLaneClosedUntil = map[sendSequenceId]time.Time{}
	}
	self.dataLaneClosedUntil[id] = until
}

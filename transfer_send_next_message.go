// The next message of a send sequence that has none in flight, under a root
// budget whose live limit was cut below what the tree holds (the sdk's memory
// brake, a measured reserve).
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
)

// The large next messages of one budget tree. Only the admission root keeps
// it, under its admissionLock.
type nextMessageTurns struct {
	// what those that passed and are still in flight retain
	passedByteCount ByteCount
	// those that wait, in turn
	waiting []*nextMessageTurn
}

// One send sequence's place among them. Only its Run loop reads and writes the
// fields; the line itself is the root's.
type nextMessageTurn struct {
	waiting         bool
	passedByteCount ByteCount
}

// Reserves byteCount for the next message of a send sequence with none in
// flight, up to the root's nominal total. When it is refused the caller waits
// for a change of the root's capacity (CapacityNotify) and asks again: a large
// message keeps its place in line until it passes or endNextMessage.
func (self *TransferMemoryBudget) tryReserveNextMessage(byteCount ByteCount, turn *nextMessageTurn) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	turns := &root.nextMessages
	left := false
	// nothing is in flight, so what passed before is no longer held
	turns.passedByteCount -= turn.passedByteCount
	turn.passedByteCount = 0
	reserved := func() bool {
		if byteCount <= nextMessageSmallByteCount {
			left = turns.leaveWithLock(turn)
			return self.tryReserveHeadRecoveryWithLock(byteCount)
		}
		if !turn.waiting {
			turn.waiting = true
			turns.waiting = append(turns.waiting, turn)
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
	root.admissionLock.Unlock()
	if left {
		self.notifyCapacityChanged()
	}
	return reserved
}

// The sequence needs no turn: its message is acknowledged, or it has nothing
// to send, or room below the limit, or ended.
func (self *TransferMemoryBudget) endNextMessage(turn *nextMessageTurn) {
	if !turn.waiting && turn.passedByteCount == 0 {
		return
	}
	root := self.admissionRoot()
	root.admissionLock.Lock()
	turns := &root.nextMessages
	changed := turns.leaveWithLock(turn)
	if 0 < turn.passedByteCount {
		turns.passedByteCount -= turn.passedByteCount
		turn.passedByteCount = 0
		changed = 0 < len(turns.waiting)
	}
	root.admissionLock.Unlock()
	if changed {
		self.notifyCapacityChanged()
	}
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

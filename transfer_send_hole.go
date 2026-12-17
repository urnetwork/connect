package connect

// transfer_send_hole.go -- the holes a Client's send sequences hold open at
// their destinations, for the owner that routes through it.
//
// The mirror of transfer_receive_gap.go for the other direction. A
// SendSequence's destination delivers in order. When the destination
// acknowledges an item selectively while the sequence's oldest item stays
// unacknowledged, the destination holds what it has received behind a hole at
// the sequence's head, and every flow the sequence carries waits behind it. The
// selective acknowledgement is the evidence that matters: the destination is
// there, its path delivers this sequence's Packs and its acknowledgements come
// back, and still the head does not move. A slow or lossy path fills such a
// hole within a few resend rounds; one that stays open has stopped.
//
// The Android phone storms of 2026-12-16/17 (MEMSTEADY, Pixel) show what such
// a hole costs when only the multi client's per-exit clocks look: a window
// client's timeout resends climbed for over a minute (to 1270, 101 items
// retained) while the same exit kept acknowledging other sends and kept
// sending to the device, so every per-exit clock (the send stall, the
// no-send-ack verdict, the send-ack lifetime through peer progress) kept
// restarting and the window kept the exit in its offer. The holes ended when
// the exit's receive sequence gave up at its own 60 s gap timeout and
// withdrew what it held (eviction resends, then a contract-missing restart).
//
// The owner (the multi client) reads one fact here: when the oldest hole still
// open began, so new flows can avoid an exit whose send stream to it is frozen
// (ip_remote_multi_client_exit_stall.go). Nothing here retires a sequence or
// changes a resend.
//
// The clock. A hole opens at the first selective acknowledgement of an item at
// or past the oldest unacknowledged one. Any advance of the cumulative head is
// progress and restarts it: the hole closes, or, when the destination still
// holds an item past the new head, reopens at that moment. A route generation
// change restarts it too: the device's carrier changed under the hole, and
// the recovery that follows (carrier change resends) deserves a fresh bar.
// Control sequences are not counted: a hole at the platform says nothing about
// the peer the Client routes to.
//
// The sequence worker publishes its hole only when the hole changes, so the
// per-iteration cost is a walk over the selective acknowledgements the worker
// just applied. The registry takes its own leaf lock and calls out to nothing
// while it holds it.

import (
	"sync"
	"time"
)

// One sequence's hole state. Owned by the sequence's Run.
type sendHoleState struct {
	// when the hole opened; zero with no hole open
	since time.Time
	// the sequence number of the oldest unacknowledged item when the hole
	// was last judged
	head uint64
	// the highest sequence number the destination acknowledged selectively
	// while the hole was open
	highest uint64
	// the value last published to the client's registry
	published time.Time
}

// One open hole: the destination of the sequence and when the hole opened.
type sendHole struct {
	destination Id
	since       time.Time
}

// The open send holes of one Client, by sequence. The zero value is ready to
// use. Safe for concurrent use.
type sendHoleRegistry struct {
	stateLock sync.Mutex
	holes     map[*SendSequence]sendHole
}

// Records the sequence's open hole, or clears it for a zero since.
func (self *sendHoleRegistry) set(sequence *SendSequence, destination Id, since time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if since.IsZero() {
		delete(self.holes, sequence)
		return
	}
	if self.holes == nil {
		self.holes = map[*SendSequence]sendHole{}
	}
	self.holes[sequence] = sendHole{
		destination: destination,
		since:       since,
	}
}

// When the oldest hole at a peer opened; zero when none is open.
func (self *sendHoleRegistry) oldest() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	oldest := time.Time{}
	for _, hole := range self.holes {
		if hole.destination == ControlId {
			continue
		}
		if oldest.IsZero() || hole.since.Before(oldest) {
			oldest = hole.since
		}
	}
	return oldest
}

// When the oldest send hole still open at a peer opened: the peer
// acknowledged an item selectively at or past a sequence's oldest
// unacknowledged item, and that head has not advanced since. Zero when no
// hole is open. Safe for concurrent use; takes only the registry's leaf lock.
func (self *Client) oldestSendHole() time.Time {
	return self.sendHoles.oldest()
}

// Judges this sequence's hole after an acknowledgement snapshot was applied,
// at now, and publishes it when it changed. Called only by Run.
func (self *SendSequence) observeSendHole(snapshot sequenceAckWindowSnapshot, now time.Time) {
	hole := &self.sendHole
	if len(self.sendItems) == 0 || self.sendItems[0] == nil {
		hole.since = time.Time{}
		hole.highest = 0
		self.publishSendHole()
		return
	}
	head := self.sendItems[0].sequenceNumber
	if !hole.since.IsZero() && head != hole.head {
		// the cumulative head advanced: progress. The hole is still open only
		// where the destination holds an item past the new head, and its clock
		// restarts now
		hole.since = time.Time{}
		if head <= hole.highest {
			hole.since = now
		} else {
			hole.highest = 0
		}
	}
	hole.head = head
	for _, ack := range snapshot.selectiveAcks {
		if ack.deliveredImmediately || ack.sequenceNumber < head {
			// an immediate delivery is out of order by design, and an item
			// below the head is already delivered
			continue
		}
		if hole.since.IsZero() {
			hole.since = now
		}
		hole.highest = max(hole.highest, ack.sequenceNumber)
	}
	self.publishSendHole()
}

// The device's carrier changed under an open hole: the recovery on the new
// carrier gets a fresh bar. Called only by Run.
func (self *SendSequence) rebaseSendHole(now time.Time) {
	if self.sendHole.since.IsZero() {
		return
	}
	self.sendHole.since = now
	self.publishSendHole()
}

// Clears this sequence's hole as it ends. Called only by Run.
func (self *SendSequence) clearSendHole() {
	self.sendHole = sendHoleState{published: self.sendHole.published}
	self.publishSendHole()
}

// Records this sequence's hole on its Client when it changed.
func (self *SendSequence) publishSendHole() {
	hole := &self.sendHole
	if hole.published.Equal(hole.since) {
		return
	}
	hole.published = hole.since
	if self.client == nil {
		return
	}
	self.client.sendHoles.set(self, self.destination, hole.since)
}

// An exact repaired-prefix acknowledgement proves passage of a captured
// retained cohort. The cohort is repaired in rounds: the first exposes one
// message, and each round delivered whole allows the next twice as many. A
// receiver that refused the tail of a flight for want of memory gets it back in
// a few round trips rather than one message a round trip.
package connect

import "time"

// Only the send worker owns these scalar records and the two item flags. A
// pending promoted envelope cannot erase an already accepted cohort. Neither
// record retains a pooled item; all membership stays on existing paid owners.
type fifoRepairState struct {
	maxItems             int
	generation           uint64
	generationStartNanos int64
	pending              fifoRepairFence
	passed               fifoPassedHead
	admission            fifoRepairAdmission
	round                fifoRepairRound
	// A receiver that refused one of two messages is given singlesWanted
	// single ones before it is given two again. singles were delivered so far.
	singlesWanted int
	singles       int
}

// The messages exposed together. Only the acknowledgement of all of them, and
// of nothing behind them, lets the next round grow: that is what shows that the
// receiver takes such a round, and that it did not hold what follows.
type fifoRepairRound struct {
	through uint64
	size    int
	// how many it exposed, at most size
	count int
	// when the first of them was written
	writtenAt time.Time
	set       bool
	// One of its messages had to be written again, so the next round is one
	// message.
	again bool
	// The receiver held an original that no round had written yet. What it
	// holds is not to be written twice, so the next round is one message.
	held bool
}

// sendItem.fifoRepairMarks, worker-owned.
const (
	// proven passed and due now, as a member of the current round
	fifoRepairExposed uint8 = 1 << iota
	// written as a member of a round, and not acknowledged yet
	fifoRepairWritten
)

// Fresh ordinary DATA waits for this fixed pre-existing cohort to retire.
// A later proof cannot extend it, and no item pointer survives retirement.
type fifoRepairAdmission struct {
	through uint64
	set     bool
}

// The creation fence belongs to this exact tag, including repeated writes of
// that envelope. Later successful copies leave their captured cohort.
type fifoRepairFence struct {
	prefixMessageId Id
	nextMessageId   Id
	prefixNumber    uint64
	nextNumber      uint64
	tagSendTime     uint64
	createdNanos    int64
	generation      uint64
	route           Route
	set             bool
	successful      bool
}

// The exact head marker is consumed by its next successful write or delivery.
// The route remains while other accepted owners await cumulative advancement.
type fifoPassedHead struct {
	messageId Id
	number    uint64
	route     Route
	set       bool
}

// Captured owners cannot move out of this prefix: the worker only appends new
// originals and retires older positions. This also bounds flag clearing after
// generation changes, including a queue containing arbitrarily many NoBudget
// originals. The settings object is immutable for the worker's lifetime.
func (self *SendSequence) fifoRepairItems() []*sendItem {
	if self.fifoRepair.maxItems == 0 {
		// Production snapshots this before publication. Inert worker fixtures
		// initialize lazily under the same exclusive worker ownership.
		self.fifoRepair.maxItems = max(2, self.sendBufferSettings.FifoRepairMaxItems)
	}
	return self.sendItems[:min(len(self.sendItems), self.fifoRepair.maxItems)]
}

// A route channel can be reused by another FIFO. Originals older than this
// conservative monotonic epoch floor cannot establish physical order in it.
func (self *SendSequence) resetFifoRepairGeneration(generation uint64) {
	for _, item := range self.fifoRepairItems() {
		if item != nil {
			item.fifoRepairPending, item.fifoRepairAccepted, item.fifoRepairMarks = false, false, 0
		}
	}
	self.fifoRepair = fifoRepairState{generation: generation, maxItems: self.fifoRepair.maxItems}
	if self.client != nil && !self.client.feedbackTimeBase.IsZero() {
		self.fifoRepair.generationStartNanos = self.client.feedbackArrivalNanos(time.Now())
	}
}

// Reading policy also invalidates stale evidence when a generation changes
// during a physical write, before the outer worker next applies its snapshot.
func (self *SendSequence) fifoRepairPolicy() (transferFlightPolicySnapshot, bool) {
	policy := self.transferFlightPolicy()
	if self.fifoRepair.generation != policy.generation || self.fifoRepair.generationStartNanos == 0 {
		self.resetFifoRepairGeneration(policy.generation)
	}
	return policy, self.fifoRepair.generationStartNanos != 0 && policy.h1Only &&
		self.sendBufferSettings.DeliverySizedWindowScale > 0 && !self.sendBufferSettings.disableWindowPacingForTest
}

// Ambiguous, mixed and changed carriers cannot establish FIFO passage.
func fifoRepairItemOnRoute(item *sendItem, route Route) bool {
	return item != nil && route != nil && item.carrierRoute == route && item.expectsAck &&
		item.reliableCarrierObserved && !item.unreliableCarrierObserved &&
		!item.hybridReliableCarrierObserved && !item.carrierChanged
}

// Capture only a current head's distinct promoted envelope. The immediate
// successor establishes the existing conservative route premise; other paid
// originals already written on that route join the same cohort. Initial-write
// time establishes the lower bound, while per-owner flags reject later copies.
func (self *SendSequence) prepareFifoRepair(item *sendItem, original, promoted sequenceTag, forceFullContract bool) {
	for _, retained := range self.fifoRepairItems() {
		if retained != nil {
			retained.fifoRepairPending = false
		}
	}
	self.fifoRepair.pending = fifoRepairFence{}
	if forceFullContract || item.head || !original.set || original.sendTime == 0 ||
		!promoted.set || promoted.sendTime <= original.sendTime || len(self.sendItems) < 2 || self.sendItems[0] != item {
		return
	}
	policy, eligible := self.fifoRepairPolicy()
	next := self.sendItems[1]
	if !eligible || !fifoRepairItemOnRoute(item, item.carrierRoute) ||
		!fifoRepairItemOnRoute(next, item.carrierRoute) || next.selectiveAcked || next.deliveryObserved ||
		next.recoveryKind != sendRecoveryNone || next.sequenceNumber <= item.sequenceNumber {
		return
	}
	createdNanos := self.client.feedbackArrivalNanos(time.Now())
	confirmed := func() bool {
		self.resendQueue.stateLock.Lock()
		defer self.resendQueue.stateLock.Unlock()
		if self.resendQueue.messageIdItems[next.messageId] != next ||
			self.resendQueue.sequenceNumberItems[next.sequenceNumber] != next || !next.rttH1 ||
			next.pacingSentAtNanos < self.fifoRepair.generationStartNanos || createdNanos <= next.pacingSentAtNanos {
			return false
		}
		for _, retained := range self.fifoRepairItems()[1:] {
			// Expansion covers DATA only. The original immediate-successor
			// proof retains its prior protocol compatibility boundary.
			if retained != nil && (retained == next || !retained.noBudget) && fifoRepairItemOnRoute(retained, item.carrierRoute) &&
				!retained.selectiveAcked && !retained.deliveryObserved && retained.recoveryKind == sendRecoveryNone &&
				retained.sequenceNumber > item.sequenceNumber && self.resendQueue.messageIdItems[retained.messageId] == retained &&
				self.resendQueue.sequenceNumberItems[retained.sequenceNumber] == retained && retained.rttH1 &&
				self.fifoRepair.generationStartNanos <= retained.pacingSentAtNanos && retained.pacingSentAtNanos < createdNanos {
				retained.fifoRepairPending = true
			}
		}
		return true
	}()
	if !confirmed {
		return
	}
	self.fifoRepair.pending = fifoRepairFence{
		prefixMessageId: item.messageId, prefixNumber: item.sequenceNumber,
		nextMessageId: next.messageId, nextNumber: next.sequenceNumber,
		tagSendTime: promoted.sendTime, createdNanos: createdNanos,
		generation: policy.generation, route: item.carrierRoute, set: true,
	}
}

// Called only after an actual successful physical write. Explicit recovery
// copies also pass here even when their ordinary send counter stays unchanged.
func (self *SendSequence) observeFifoRepairWrite(item *sendItem, disposition transferWriteDisposition) {
	state := &self.fifoRepair
	item.fifoRepairPending, item.fifoRepairAccepted = false, false
	if item.fifoRepairMarks&fifoRepairExposed != 0 {
		item.fifoRepairMarks = fifoRepairWritten
		// An acknowledgement made this copy due. It says nothing about the copy,
		// so it doesn't postpone the retry once more.
		item.timeoutDeferAckTime = self.lastCumulativeAckTime
		if state.round.writtenAt.IsZero() {
			state.round.writtenAt = time.Now()
		}
	} else if item.fifoRepairMarks&fifoRepairWritten != 0 {
		self.failFifoRepairRound()
	}
	if state.passed.set && state.passed.messageId == item.messageId && state.passed.number == item.sequenceNumber {
		state.passed = fifoPassedHead{route: state.passed.route}
	}
	if !state.pending.set || state.pending.prefixMessageId != item.messageId || state.pending.prefixNumber != item.sequenceNumber {
		return
	}
	policy, eligible := self.fifoRepairPolicy()
	if !eligible || !state.pending.set || state.pending.generation != policy.generation ||
		disposition.transportType != TransportTypeH1 || !disposition.reliable || disposition.unreliable ||
		!fifoRepairItemOnRoute(item, state.pending.route) || disposition.route != state.pending.route {
		state.pending = fifoRepairFence{}
		return
	}
	state.pending.successful = true
}

// Snapshot before cumulative retirement can return the named item to the
// process-wide pool. An implicit prefix item or legacy tag supplies no proof.
func (self *SendSequence) acknowledgedFifoRepair(item *sendItem, tag sequenceTag) fifoRepairFence {
	if !self.fifoRepair.pending.set || !tag.set || tag.sendTime == 0 {
		return fifoRepairFence{}
	}
	policy, eligible := self.fifoRepairPolicy()
	proof := self.fifoRepair.pending
	if !eligible || !proof.set || !proof.successful || proof.generation != policy.generation ||
		proof.prefixMessageId != item.messageId || proof.prefixNumber != item.sequenceNumber ||
		proof.tagSendTime != tag.sendTime || !fifoRepairItemOnRoute(item, proof.route) {
		return fifoRepairFence{}
	}
	return proof
}

// Accept a cohort only from the exact explicitly acknowledged promoted copy.
// Later cumulative advances create no evidence: they expose the next round of
// owners already marked by that proof. Only that round becomes immediately due;
// later owners may still be held at the receiver and keep their existing clocks.
func (self *SendSequence) applyFifoRepair(proof fifoRepairFence, at time.Time) {
	if len(self.sendItems) == 0 {
		self.fifoRepair.passed = fifoPassedHead{}
		return
	}
	policy, eligible := self.fifoRepairPolicy()
	if !eligible {
		return
	}
	item := self.sendItems[0]
	eligibleHead := func() bool {
		self.resendQueue.stateLock.Lock()
		defer self.resendQueue.stateLock.Unlock()
		if proof.set && proof.successful && proof.generation == policy.generation &&
			item.messageId == proof.nextMessageId && item.sequenceNumber == proof.nextNumber {
			changedRoute := self.fifoRepair.passed.route != nil && self.fifoRepair.passed.route != proof.route
			if changedRoute {
				self.fifoRepair.admission = fifoRepairAdmission{}
			}
			admission := fifoRepairAdmission{}
			for _, retained := range self.fifoRepairItems() {
				if retained == nil {
					continue
				}
				if changedRoute {
					retained.fifoRepairAccepted, retained.fifoRepairMarks = false, 0
				}
				if retained.fifoRepairPending && fifoRepairItemOnRoute(retained, proof.route) &&
					!retained.selectiveAcked && !retained.deliveryObserved && retained.recoveryKind == sendRecoveryNone &&
					self.resendQueue.messageIdItems[retained.messageId] == retained &&
					self.resendQueue.sequenceNumberItems[retained.sequenceNumber] == retained {
					retained.fifoRepairAccepted = true
					if !retained.noBudget {
						admission.through = max(admission.through, retained.sequenceNumber)
						admission.set = true
					}
				}
				retained.fifoRepairPending = false
			}
			if !self.fifoRepair.admission.set {
				self.fifoRepair.admission = admission
			}
			self.fifoRepair.passed = fifoPassedHead{route: proof.route}
		}
		route := self.fifoRepair.passed.route
		return item.fifoRepairAccepted && fifoRepairItemOnRoute(item, route) &&
			!item.selectiveAcked && !item.deliveryObserved && item.recoveryKind == sendRecoveryNone &&
			self.resendQueue.messageIdItems[item.messageId] == item && self.resendQueue.sequenceNumberItems[item.sequenceNumber] == item
	}()
	if !eligibleHead {
		return
	}
	route := self.fifoRepair.passed.route
	self.fifoRepair.passed = fifoPassedHead{messageId: item.messageId, number: item.sequenceNumber, route: route, set: true}
	self.exposeFifoRepairRound(item, route, at)
}

// The accepted head opens a round, and members of the cohort behind it follow
// at once while the round has room. The round stays within the window the
// receiver advertised last, counted from its delivered point as every other
// write is, so a receiver whose window shrank gets no more than it offers. No
// frame is built for a follower: the retained original is written again.
func (self *SendSequence) exposeFifoRepairRound(head *sendItem, route Route, at time.Time) {
	round := &self.fifoRepair.round
	if round.set && head.sequenceNumber <= round.through && head.fifoRepairMarks&fifoRepairExposed != 0 {
		// the pacer has not written all of the round yet
		return
	}
	size := 1
	if round.set && round.through < head.sequenceNumber {
		size = self.nextFifoRepairRoundSize()
	}
	*round = fifoRepairRound{set: true, size: size, through: head.sequenceNumber}
	window := ByteCount(0)
	if 1 < size {
		window = self.sendWindowSnapshot(at).Window
	}
	count := 0
	byteCount := ByteCount(0)
	for _, item := range self.fifoRepairItems() {
		if size <= count {
			return
		}
		if item == nil {
			continue
		}
		byteCount += item.MessageByteCount()
		if item != head {
			if window < byteCount {
				return
			}
			if !item.fifoRepairAccepted || !fifoRepairItemOnRoute(item, route) || item.selectiveAcked ||
				item.deliveryObserved || item.recoveryKind != sendRecoveryNone {
				continue
			}
		}
		if at.Before(item.resendTime) {
			if self.setResendTimeIfRetained(item, at) {
				item.deferralOutstanding = false
			} else if item != head {
				continue
			}
		}
		item.fifoRepairMarks = fifoRepairExposed
		round.through = item.sequenceNumber
		count++
		round.count = count
	}
}

// A round delivered whole lets the next be twice as large. A receiver that took
// one message of two has room for one a round trip, and two cost it more time
// than two single ones. So it is given single ones for a while, and for twice
// as long after each further failure.
func (self *SendSequence) nextFifoRepairRoundSize() int {
	state := &self.fifoRepair
	round := &state.round
	switch {
	case round.again:
		if round.count == 2 {
			state.singlesWanted = min(
				max(self.sendBufferSettings.FifoRepairSinglesAfterFailedPair, 2*state.singlesWanted),
				self.sendBufferSettings.FifoRepairMaxSinglesAfterFailedPair,
			)
			state.singles = 0
		}
		return 1
	case round.held:
		return 1
	case round.count == 1:
		state.singles++
		if state.singles < state.singlesWanted {
			return 1
		}
	default:
		state.singlesWanted = 0
	}
	state.singles = 0
	return min(2*round.size, state.maxItems)
}

// The messages of a round leave together, so their answers arrive together. The
// one whose answer is missing after another's is due a quarter of a probe
// interval later, and not a whole one: a receiver that took a part of the round
// waits for the rest. On a slow or busy connection the answers follow each
// other at a distance. What the last one took beyond the shortest round trip
// shows how far, and is added.
func (self *SendSequence) fifoRepairProbeInterval(head *sendItem, at time.Time) time.Duration {
	interval := self.rttWindow.probeRtt(at)
	round := &self.fifoRepair.round
	if head.fifoRepairMarks&fifoRepairWritten == 0 || round.through < head.sequenceNumber {
		return interval
	}
	late := at.Sub(round.writtenAt) - self.rttWindow.estimate(at).Min
	return min(interval, interval/4+max(0, late))
}

// A message of the round was lost or refused again. The members not written yet
// go back to their ordinary clocks, and the repair starts over with one message.
func (self *SendSequence) failFifoRepairRound() {
	self.fifoRepair.round.again = true
	for _, item := range self.fifoRepairItems() {
		if item != nil {
			item.fifoRepairMarks &^= fifoRepairExposed
		}
	}
}

// Called for each item a cumulative acknowledgement retires, before it returns
// to the pool. An accepted original was acknowledged without another copy.
func (self *SendSequence) observeFifoRepairDelivery(item *sendItem) {
	if item.fifoRepairAccepted {
		self.fifoRepair.round.held = true
	}
}

// The item may be detached from the retry heap while ordinary policy decides
// its next action, but it must remain the exact logical retained head, or a
// member of the current round behind it.
func (self *SendSequence) fifoRepairPassed(item *sendItem) bool {
	passed := self.fifoRepair.passed
	if item == nil {
		return false
	}
	head := passed.set && passed.messageId == item.messageId && passed.number == item.sequenceNumber
	if !head && item.fifoRepairMarks&fifoRepairExposed == 0 {
		return false
	}
	_, eligible := self.fifoRepairPolicy()
	if head {
		head = self.fifoRepair.passed.set && len(self.sendItems) > 0 && self.sendItems[0] == item
	}
	return eligible && (head || item.fifoRepairMarks&fifoRepairExposed != 0) &&
		fifoRepairItemOnRoute(item, passed.route) && !item.selectiveAcked && !item.deliveryObserved && item.recoveryKind == sendRecoveryNone
}

// Forget identities before delivery or pooling. No pointer outlives its owner.
func (self *SendSequence) forgetFifoRepairItem(item *sendItem) {
	state := &self.fifoRepair
	item.fifoRepairPending, item.fifoRepairAccepted, item.fifoRepairMarks = false, false, 0
	if state.pending.set && state.pending.prefixMessageId == item.messageId && state.pending.prefixNumber == item.sequenceNumber {
		state.pending = fifoRepairFence{}
	}
	if state.passed.set && state.passed.messageId == item.messageId && state.passed.number == item.sequenceNumber {
		state.passed = fifoPassedHead{route: state.passed.route}
	}
}

// Called only after cumulative delivery, explicit expiry or close removes
// ownership. A successful retry and SACK retain this fixed DATA boundary.
func (self *SendSequence) retireFifoRepairAdmission() {
	if !self.fifoRepair.admission.set {
		self.fifoRepair.round = fifoRepairRound{}
		return
	}
	for _, item := range self.fifoRepairItems() {
		if item != nil && item.sequenceNumber <= self.fifoRepair.admission.through && !item.noBudget {
			return
		}
	}
	self.fifoRepair.admission = fifoRepairAdmission{}
	self.fifoRepair.round = fifoRepairRound{}
}

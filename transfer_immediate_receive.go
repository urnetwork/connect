// Reliable immediate delivery keeps bounded receipt evidence independently of
// pooled payload owners. Only the receive worker advances the ordered floor.
package connect

import (
	"crypto/sha256"
	"math"
	"sync"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/protocol"
)

// The default of ReceiveBufferSettings.ImmediateHistoryMaxCount, and the
// count a nonpositive setting from an older configuration gets.
const defaultReceiveImmediateHistoryLimit = 1024
const receiveImmediateRangeCapacity = 64

// The most early deliveries of a sequence that are open at once.
const receiveImmediateDeliveryMaxCount = 32

func (self *ReceiveBufferSettings) immediateHistoryLimit() int {
	if 0 < self.ImmediateHistoryMaxCount {
		return self.ImmediateHistoryMaxCount
	}
	return defaultReceiveImmediateHistoryLimit
}

// A pending receipt has one exact ordinal. Secured adjacent ordinals under the
// same verified contract merge; deterministic IDs authenticate interior retries.
type receiveImmediateRange struct {
	first      uint64
	last       uint64
	token      uint64
	contractId Id
	expires    time.Time
	received   time.Time
	pending    bool
	secured    bool
	unwrapped  bool
}

// This buffer-owned history survives a worker's ordinary gap/idle exit. It is
// never evicted while a receipt is pending or a sequence of its head runs, and
// while its replay authority remains live only once its head has run no
// sequence for the receive IdleTimeout: by then an honest sender's retries,
// bounded by its ack timeouts, are over. Saturation refuses new early
// admission; it grants neither byte permission nor cumulative progress.
type receiveImmediateHistory struct {
	stateLock  sync.Mutex
	sequenceId Id
	// what the lane keeps of that sequence, guarded by the buffer's mutex
	laneSequence  *laneSequence
	maxRanges     int
	ranges        [receiveImmediateRangeCapacity]*receiveImmediateRange
	nextToken     uint64
	pendingCount  int
	noExpiry      bool
	expires       time.Time
	cumulative    sequenceAck
	hasCumulative bool
	everSecured   bool
	// when the last sequence of its head exited; zero before one has. Guarded
	// by the ReceiveBuffer's mutex, not stateLock.
	sequenceExitTime time.Time
	// The sequence's current contract, by id alone: what a recreated worker
	// asks the sender to prove again (ReceiveSequence.receiveLostContract). It
	// authorizes nothing.
	contractId Id
	// where what the history holds is counted, until close
	memoryBudget     *TransferMemoryBudget
	countedByteCount ByteCount
}

// Counts what the history holds in the receive memory, as small work is
// (TransferMemoryBudget.Count). A range stays once allocated.
func (self *receiveImmediateHistory) countWithLock(byteCount ByteCount) {
	self.memoryBudget.Count(byteCount)
	self.countedByteCount += byteCount
}

// Gives back what the history counts: its buffer is done with it.
func (self *receiveImmediateHistory) close() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memoryBudget.Uncount(self.countedByteCount)
	self.memoryBudget, self.countedByteCount = nil, 0
}

// A closed buffer's histories end with its last worker.
func (self *ReceiveBuffer) closeImmediateHistoriesWithLock() {
	if !self.closed || 0 < len(self.activeReceiveSequences) {
		return
	}
	for _, history := range self.immediateHistories {
		history.close()
	}
}

func (self *ReceiveSequence) immediateHeadKey() receiveSequenceHeadKey {
	return receiveSequenceHeadKey{Source: self.source, EncryptionRole: self.encryptionRole,
		EncryptionCompanion: self.encryptionCompanion, ForceStream: self.transferKey.ForceStream,
		CompanionContract: self.transferKey.CompanionContract, LogicalLane: self.transferKey.LogicalLane}
}

// Called only by the receive worker. The buffer mutex publishes history across
// worker replacement; history's own lock serializes receipt completions.
func (self *ReceiveSequence) ensureImmediateHistory() *receiveImmediateHistory {
	if self.immediateHistory != nil {
		return self.immediateHistory
	}
	buffer := self.client.receiveBuffer
	if buffer == nil {
		return nil
	}
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	key := self.immediateHeadKey()
	if history := buffer.immediateHistories[key]; history != nil {
		history.stateLock.Lock()
		if history.sequenceId != self.sequenceId {
			// a restarted client's sequences read older than the dead process's, which the lane keeps as such
			// (transfer_receive_set_back.go)
			older := self.sequenceId.LessThan(history.sequenceId) && !buffer.receiveSequenceDeadWithLock(key, history.sequenceId)
			if older || history.pendingCount != 0 {
				history.stateLock.Unlock()
				return nil
			}
			for _, span := range history.ranges {
				if span != nil {
					if span.secured && history.laneSequence != nil {
						// nothing else says what it delivered ahead of its order
						history.laneSequence.dead = true
					}
					*span = receiveImmediateRange{}
				}
			}
			history.sequenceId = self.sequenceId
			history.laneSequence = self.laneSequence
			history.cumulative = sequenceAck{}
			history.hasCumulative = false
			history.contractId = Id{}
			if !history.everSecured {
				history.noExpiry = false
				history.expires = time.Time{}
			}
		}
		history.stateLock.Unlock()
		self.publishImmediateHistory(history)
		return history
	}
	limit := buffer.receiveBufferSettings.immediateHistoryLimit()
	if limit <= len(buffer.immediateHistories) {
		now := time.Now()
		idleTimeout := buffer.receiveBufferSettings.IdleTimeout
		for headKey, history := range buffer.immediateHistories {
			_, live := buffer.headReceiveSequenceIds[headKey]
			idle := !live && !history.sequenceExitTime.IsZero() && idleTimeout <= now.Sub(history.sequenceExitTime)
			history.stateLock.Lock()
			expired := history.pendingCount == 0 && (!history.everSecured || idle ||
				!history.noExpiry && !history.expires.IsZero() && !now.Before(history.expires))
			history.stateLock.Unlock()
			if expired {
				history.close()
				delete(buffer.immediateHistories, headKey)
			}
		}
	}
	if limit <= len(buffer.immediateHistories) {
		return nil
	}
	if buffer.immediateHistories == nil {
		buffer.immediateHistories = map[receiveSequenceHeadKey]*receiveImmediateHistory{}
	}
	history := &receiveImmediateHistory{sequenceId: self.sequenceId, laneSequence: self.laneSequence, maxRanges: receiveImmediateRangeCapacity,
		memoryBudget: self.receiveBufferSettings.ReceiveQueueBudget}
	history.countWithLock(ByteCount(unsafe.Sizeof(*history)))
	buffer.immediateHistories[key] = history
	self.publishImmediateHistory(history)
	return history
}

// The same ACK lock orders the first snapshot against asynchronous older
// receipt completion. Callback owners read only the atomic published pointer.
func (self *ReceiveSequence) publishImmediateHistory(history *receiveImmediateHistory) {
	self.ackWindow.ackLock.Lock()
	self.immediateHistory = history
	self.immediateDeliveryHistory.Store(history)
	if self.ackWindow.hasHeadAck && self.numberStands(self.ackWindow.headAck.sequenceNumber) {
		history.noteCumulative(self.ackWindow.headAck)
	}
	self.ackWindow.ackLock.Unlock()
	if self.receiveContract != nil {
		history.noteContract(self.receiveContract.contractId)
	}
}

// No new proof is registered and no current-contract pointer is changed here.
// Only an already verified, unexpired exact reference can authorize early work.
func (self *ReceiveSequence) immediateContract(item *receiveItem) (*sequenceContract, bool) {
	if item.contractAhead {
		return nil, false
	}
	if item.contractId == nil && item.sequenceNumber == self.nextSequenceNumber && self.receiveContract != nil {
		item.contractId = &self.receiveContract.contractId
	}
	if item.contractId == nil {
		return nil, item.contractFrame == nil && self.client.ContractManager().ReceiveNoContract(self.source.SourceId)
	}
	contract := self.openReceiveContracts[*item.contractId]
	if contract == nil || contract.expired() {
		return nil, false
	}
	if item.contractFrame != nil && contract != self.receiveContract {
		// It brings the contract the stream changes to. Its turn makes that
		// contract current, for the data behind it, which names none.
		return nil, false
	}
	if item.contractFrame != nil && (item.contractFrame.MessageType != protocol.MessageType_TransferContract ||
		!contract.verifiedReceiveProofSet || sha256.Sum256(item.contractFrame.MessageBytes) != contract.verifiedReceiveProof) {
		return nil, false
	}
	return contract, true
}

func (self *receiveImmediateHistory) reserve(number uint64, contractId Id, expires time.Time,
	received time.Time, unwrapped bool) (*receiveImmediateRange, uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var free *receiveImmediateRange
	freeIndex := -1
	for index := range self.maxRanges {
		span := self.ranges[index]
		if span == nil || !span.pending && !span.secured {
			if freeIndex < 0 {
				free, freeIndex = span, index
			}
			continue
		}
		if span.first <= number && number <= span.last {
			return nil, 0
		}
	}
	if freeIndex < 0 {
		return nil, 0
	}
	if free == nil {
		free = &receiveImmediateRange{}
		self.ranges[freeIndex] = free
		self.countWithLock(ByteCount(unsafe.Sizeof(*free)))
	}
	self.nextToken++
	if self.nextToken == 0 {
		self.nextToken++
	}
	*free = receiveImmediateRange{first: number, last: number, token: self.nextToken,
		contractId: contractId, expires: expires, received: received, pending: true, unwrapped: unwrapped}
	self.pendingCount++
	if expires.IsZero() {
		self.noExpiry = true
	} else if self.expires.Before(expires) {
		self.expires = expires
	}
	return free, free.token
}

// Completion may run on a downstream owner. It records only actual secured
// custody, never a receive floor; a failed/unclaimed callback releases its slot.
func (self *receiveImmediateHistory) complete(span *receiveImmediateRange, token uint64, secured bool) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if span == nil || span.token != token || !span.pending {
		return false
	}
	span.pending = false
	self.pendingCount--
	if !secured {
		*span = receiveImmediateRange{}
		return false
	}
	span.secured = true
	self.everSecured = true
	for {
		merged := false
		for index := range self.maxRanges {
			other := self.ranges[index]
			if other == nil || other == span || !other.secured || other.contractId != span.contractId ||
				other.unwrapped != span.unwrapped {
				continue
			}
			if other.last != math.MaxUint64 && other.last+1 == span.first {
				span.first = other.first
			} else if span.last != math.MaxUint64 && span.last+1 == other.first {
				span.last = other.last
			} else {
				continue
			}
			if other.received.Before(span.received) {
				span.received = other.received
			}
			*other = receiveImmediateRange{}
			merged = true
		}
		if !merged {
			return true
		}
	}
}

func (self *receiveImmediateHistory) replay(number uint64, contractId Id) (sequenceAck, bool, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.hasCumulative && number <= self.cumulative.sequenceNumber {
		return self.cumulative, true, true
	}
	for index := range self.maxRanges {
		span := self.ranges[index]
		if span == nil || !span.pending && !span.secured || number < span.first || span.last < number {
			continue
		}
		if span.contractId != contractId || !span.expires.IsZero() && !time.Now().Before(span.expires) {
			return sequenceAck{}, true, false
		}
		return sequenceAck{}, true, span.secured
	}
	return sequenceAck{}, false, false
}

// Whether the message of number was delivered immediately and lies past the
// cumulative receipt. Its contract was checked when it was delivered, and a copy
// only asks for the receipt again. Nil has none.
func (self *receiveImmediateHistory) secures(number uint64) bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for index := range self.maxRanges {
		if span := self.ranges[index]; span != nil && span.secured && span.first <= number && number <= span.last {
			return true
		}
	}
	return false
}

// Whether the ranges held are 1/divisor of places or more. Nil holds none.
func (self *receiveImmediateHistory) filled(places int, divisor int) bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for index := range self.maxRanges {
		if span := self.ranges[index]; span != nil && (span.pending || span.secured) {
			count++
		}
	}
	return places <= count*divisor
}

func (self *receiveImmediateHistory) next(floor uint64) (receiveImmediateRange, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var next receiveImmediateRange
	found := false
	for index := range self.maxRanges {
		span := self.ranges[index]
		if span == nil || !span.pending && !span.secured || span.last < floor {
			continue
		}
		if !found || span.first < next.first {
			next, found = *span, true
		}
	}
	return next, found
}

// The first run of numbers at floor or after it whose Packs came sealed and were handed over ahead of their order, false for
// none or where the history is of another sequence by now.
func (self *receiveImmediateHistory) nextSealed(sequenceId Id, floor uint64) (sequenceNumberRange, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var next sequenceNumberRange
	found := false
	if self.sequenceId != sequenceId {
		return next, false
	}
	for index := range self.maxRanges {
		span := self.ranges[index]
		// no Pack handed over so has the last number there is (tryReceiveImmediate)
		if span == nil || span.unwrapped || !span.pending && !span.secured || span.last < floor {
			continue
		}
		if !found || span.first < next.first {
			next, found = sequenceNumberRange{first: span.first, end: span.last + 1}, true
		}
	}
	return next, found
}

func (self *receiveImmediateHistory) noteContract(contractId Id) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.contractId = contractId
}

// Only an actually secured cumulative receipt may prune replay ranges. The
// saved exact boundary also lets a recreated worker answer a past retry safely.
func (self *receiveImmediateHistory) noteCumulative(ack sequenceAck) {
	if self == nil || ack.selective || ack.contractMissing || ack.deliveredImmediately {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.hasCumulative && ack.sequenceNumber <= self.cumulative.sequenceNumber {
		return
	}
	self.cumulative, self.hasCumulative = ack, true
	self.everSecured = true
	for index := range self.maxRanges {
		span := self.ranges[index]
		if span == nil || !span.secured || span.first > ack.sequenceNumber {
			continue
		}
		if span.last <= ack.sequenceNumber {
			*span = receiveImmediateRange{}
		} else if ack.sequenceNumber != math.MaxUint64 {
			span.first = ack.sequenceNumber + 1
		}
	}
}

func (self *ReceiveSequence) sendImmediateDeliveryAck(ack sequenceAck) {
	ack.selective = true
	ack.deliveredImmediately = true
	ack.immediateSequenceNumber = ack.sequenceNumber
	ack.immediateSequenceNumberSet = true
	self.ackWindow.Update(ack)
}

// Called after ordinary identity decoding, and before reorder/Head mutation.
// A future unknown contract is not registered here: its Pack is received in
// order, once ordered authority exists or its announcement has arrived
// (readAnnouncedContract). So is one that finds no room for early
// delivery (receiveImmediateInOrder), one its contract cannot pay for, and a
// copy of one that is held.
func (self *ReceiveSequence) tryReceiveImmediate(item *receiveItem) (bool, bool) {
	if !item.deliverImmediately || !item.ack {
		return false, false
	}
	if item.sequenceNumber == math.MaxUint64 || item.messageId != immediateMessageId(self.source.SourceId, self.sequenceId, item.sequenceNumber) {
		return true, false
	}
	if self.session != nil && item.unwrapped && self.session.RequireEncryption() {
		// Takes its place in the order as any other Pack in plaintext does: receiveHead delivers none of its application
		// frames and acknowledges it, and then reads what comes after it in the sequence, the handshake included.
		item.deliverImmediately = false
		return false, false
	}
	if !self.sessionAdmitsEarly(item) {
		return true, false
	}
	if item.sequenceNumber < self.nextSequenceNumber {
		if self.receiptsSealed.Load() {
			// by its own id, with what the lane lists of the numbers that no sealed Pack came under
			self.sendDeliveredDuplicateAck(item.sequenceNumber, item.messageId, sequenceTag{}, item.unwrapped, item.transportType)
			return true, false
		}
		self.ackWindow.ackLock.Lock()
		ack, known := self.ackWindow.headAck, self.ackWindow.hasHeadAck
		self.ackWindow.ackLock.Unlock()
		if !known && self.immediateHistory != nil {
			self.immediateHistory.stateLock.Lock()
			ack, known = self.immediateHistory.cumulative, self.immediateHistory.hasCumulative
			self.immediateHistory.stateLock.Unlock()
		}
		if (!known || ack.sequenceNumber < item.sequenceNumber) && self.immediateHistory.secures(item.sequenceNumber) {
			// An older message is still open at its owner, so the cumulative
			// answer does not reach this one. Its own receipt does.
			self.sendImmediateDeliveryAck(sequenceAck{sequenceNumber: item.sequenceNumber,
				messageId: item.messageId, tag: item.receiveTag(), receivedAtNanos: item.receivedAtNanos,
				unwrapped: item.unwrapped, transportType: item.transportType})
		} else if known {
			self.ackWindow.Update(ack)
		}
		return true, false
	}
	history := self.immediateHistory
	contractId := Id{}
	if item.contractId != nil {
		contractId = *item.contractId
	}
	if history != nil {
		ack, known, secured := history.replay(item.sequenceNumber, contractId)
		if known {
			if secured {
				if ack.messageId != (Id{}) {
					self.ackWindow.Update(ack)
				} else {
					self.sendImmediateDeliveryAck(sequenceAck{sequenceNumber: item.sequenceNumber,
						messageId: item.messageId, tag: item.receiveTag(), receivedAtNanos: item.receivedAtNanos,
						unwrapped: item.unwrapped, transportType: item.transportType})
				}
			}
			return true, false
		}
	}
	if self.receiveQueue.GetBySequenceNumber(item.sequenceNumber) != nil {
		// An earlier copy found no room or no contract and is held for its
		// turn. This one is its duplicate, even when it finds both: delivered
		// early beside the held copy, the Pack could reach the application
		// again at its turn, and the hold would count its number twice and
		// reserve too little for the Packs still missing.
		item.deliverImmediately = false
		return false, false
	}
	if self.deliveredEarlier(item) {
		// A worker before this one went past the number, and may have done so without this Pack. Only the receipt that the Pack
		// has in its order says which (plaintextSequenceRanges): one of a delivery ahead of the order says that it arrived.
		item.deliverImmediately = false
		return false, false
	}
	if item.head && item.sequenceNumber > self.nextSequenceNumber {
		return false, false
	}
	contract, valid := self.immediateContract(item)
	if !valid {
		if item.sequenceNumber != self.nextSequenceNumber {
			// Held like any later Pack until its turn, when the Pack that
			// brings its contract has been taken. Refused, a Pack that passed
			// that one on a faster route would leave a hole where it had
			// arrived, at every change of contract.
			item.deliverImmediately = false
		}
		return false, false
	}
	history = self.ensureImmediateHistory()
	if history == nil {
		return self.receiveImmediateInOrder(item, "histories")
	}
	if item.contractId != nil {
		contractId = *item.contractId
	}
	var expires time.Time
	if contract != nil && contract.expirationTimeUnixMilli != nil {
		// the history compares it with time.Now: the signed deadline, a
		// platform time, on the device clock
		expires = contract.platformClock.DeviceTime(time.UnixMilli(*contract.expirationTimeUnixMilli))
	}
	span, token := history.reserve(item.sequenceNumber, contractId, expires, item.receiveTime, item.unwrapped)
	if span == nil {
		return self.receiveImmediateInOrder(item, "receipt ranges")
	}
	if self.immediateDeliveryQueue == nil {
		self.immediateDeliveryQueue = newReceiveDeliveryQueue(self,
			min(receiveImmediateDeliveryMaxCount, max(1, self.receiveBufferSettings.SequenceBufferSize)),
			self.receiveBufferSettings.ReceiveQueueMaxByteCount)
		self.immediateDeliveryQueue.immediate = true
	}
	if self.deliveryQueue == nil {
		self.deliveryQueue = newReceiveDeliveryQueue(self, self.receiveBufferSettings.SequenceBufferSize, self.receiveBufferSettings.ReceiveQueueMaxByteCount)
	}
	q := self.immediateDeliveryQueue
	if !q.admit(item) {
		history.complete(span, token, false)
		return self.receiveImmediateInOrder(item, "delivery queue")
	}
	q.mutex.Lock()
	receipt := q.admitted[len(q.admitted)-1]
	receipt.immediateHistory, receipt.immediateRange, receipt.immediateToken = history, span, token
	item.immediateReceipt = receipt
	q.mutex.Unlock()
	if !self.updateContract(item) {
		// An ordinary Pack's outcome, by the same code: the next in order ends
		// the sequence for want of a contract, and a later one is held and
		// charged at its turn. Every resend names the same contract, so a
		// refusal here would stop the stream until the gap timeout.
		q.discardAdmission(item)
		history.complete(span, token, false)
		item.immediateReceipt = nil
		item.deliverImmediately = false
		return false, false
	}
	self.adoptReceiveMemoryOwner(item)
	self.flushDeliver()
	item.aheadOfGap = self.immediateAheadOfGap(item.sequenceNumber)
	self.receiveHead(item)
	self.flushDeliver()
	return true, true
}

// Receives item as an ordinary reliable Pack: delivered now when it is next in
// order, else held and acknowledged until it is. Early delivery is a favor, and
// what bounds it (full names which) says nothing against the Pack. Refusing it
// would leave a hole where the Pack had arrived, and refusing the next Pack in
// order would end the stream: only its delivery frees the ranges past it, for
// this worker and, since the history outlives the worker, for the next.
func (self *ReceiveSequence) receiveImmediateInOrder(item *receiveItem, full string) (bool, bool) {
	self.client.countReceiveImmediateInOrder()
	if !self.immediateInOrderLogged {
		self.immediateInOrderLogged = true
		self.log.Infof("[r]%s<-%s s(%s) immediate delivery is full (%s): received in order from %d, next=%d\n",
			self.client.ClientTag(), self.source.SourceId, self.source.StreamId, full, item.sequenceNumber, self.nextSequenceNumber)
	}
	item.deliverImmediately = false
	return false, false
}

// Reports whether an ordinal below number is still undelivered: at or above
// the ordered floor and in no pending or secured immediate range. Held items
// are undelivered too. Called by the receive worker; at most one pass over the
// bounded ranges per covering range.
func (self *ReceiveSequence) immediateAheadOfGap(number uint64) bool {
	next := self.nextSequenceNumber
	if number <= next {
		return false
	}
	history := self.immediateHistory
	if history == nil {
		return true
	}
	history.stateLock.Lock()
	defer history.stateLock.Unlock()
	if history.sequenceId != self.sequenceId {
		return true
	}
	for next < number {
		covered := false
		for index := range history.maxRanges {
			span := history.ranges[index]
			if span == nil || !span.pending && !span.secured || next < span.first || span.last < next {
				continue
			}
			if number-1 <= span.last {
				return false
			}
			next, covered = span.last+1, true
			break
		}
		if !covered {
			return true
		}
	}
	return false
}

// The callback's roots remain owned until it seals and every actual claim
// completes. Completion publishes only an exact terminal receipt and returns
// roots; it never advances the ordinary sequence or claims neighboring DATA.
func (q *receiveDeliveryQueue) advanceImmediateLocked() []*receiveItem {
	var returns []*receiveItem
	remaining := q.items[:0]
	for _, r := range q.items {
		if !r.sealed || r.pending != 0 {
			remaining = append(remaining, r)
			continue
		}
		item := r.item
		if item != nil && r.immediateHistory != nil {
			r.secured = r.immediateHistory.complete(r.immediateRange, r.immediateToken, !r.failed)
			if r.secured {
				q.sequence.sendImmediateDeliveryAck(r.ack)
			}
		}
		q.removeChargeLocked(r)
		if item != nil {
			returns = append(returns, item)
			r.item = nil
		}
	}
	clear(q.items[len(remaining):])
	q.items = remaining
	return returns
}

// Consumes only already-secured control ranges at the true ordered floor.
// The ordinary receipt ledger publishes cumulative coverage after any older
// DATA claim is secured. There is no second application callback or debit.
func (self *ReceiveSequence) drainImmediateRanges() {
	if self.immediateHistory == nil {
		return
	}
	for {
		span, ok := self.immediateHistory.next(self.nextSequenceNumber)
		if !ok || !span.secured || span.first > self.nextSequenceNumber || span.last == math.MaxUint64 {
			return
		}
		if span.unwrapped && !self.plaintextNumberFits(self.nextSequenceNumber) {
			return
		}
		// Register every older buffered DATA receipt before this range can
		// become a cumulative boundary. Worker floor alone is not delivery.
		self.flushDeliver()
		if self.keyHistoryDeliveryRefused || self.ctx.Err() != nil {
			return
		}
		if self.deliveryQueue == nil {
			self.deliveryQueue = newReceiveDeliveryQueue(self,
				self.receiveBufferSettings.SequenceBufferSize, self.receiveBufferSettings.ReceiveQueueMaxByteCount)
		}
		q := self.deliveryQueue
		q.mutex.Lock()
		r := &receiveDeliveryReceipt{queue: q, control: true, sealed: true, secured: true,
			firstSequenceNumber: self.nextSequenceNumber, ack: sequenceAck{
				sequenceNumber: span.last, messageId: immediateMessageId(self.source.SourceId, self.sequenceId, span.last),
				unwrapped: span.unwrapped, immediateSequenceNumber: span.last, immediateSequenceNumberSet: true}}
		q.items = append(q.items, r)
		if span.unwrapped {
			self.notePlaintextNumbers(self.nextSequenceNumber, span.last+1)
		}
		self.moveDeliveryPoint(span.last+1, time.Now())
		returns := q.advanceLocked(r)
		q.mutex.Unlock()
		returnReceiveDeliveryItems(returns)
		self.publishReceiveMemoryFloor()
	}
}

func (self *ReceiveSequence) immediateWake() <-chan struct{} {
	if self.immediateDeliveryQueue != nil {
		return self.immediateDeliveryQueue.wake
	}
	return nil
}

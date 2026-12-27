// A client restarted after its clock was put back. A receiver takes the greater of two sequence ids of a lane for the
// later one, since an Id opens with its sender's clock and NewId never goes back within a process. A process that
// starts on a corrected clock draws ids below those of the one before it, so on a peer that still holds that one's
// sequence every Pack of the new one reads as a straggler, until the old sequence ends by its idle timeout. The same
// holds for the handshake attempts the two processes open (handshakeCarrier).
//
//	straggler  what a sequence left on the way comes once: its sender closed it, and nobody sends it again
//	restarted  what a live sender sends comes again until it is acknowledged, while the dead process's sequence says
//	           nothing more: the lane goes to a sequence never heard on it whose same Pack came twice,
//	           SetBackSequenceTimeout apart, with nothing new of the lane's head in between
//	repeated   what the lane heard before never takes it so, and where the lane can no longer tell, nothing takes it
//	           from a head. With no head left it goes there too, or a client whose clock was put back would wait until
//	           that clock has passed the dead process's. The head keeps its lane by what it says next, not by what it
//	           said before (laneSequence.speaks)
//	dead       what the restarted client's sequence left behind it with greater ids is refused above the head as below it
//	sealed     what comes with a later key than anything of the head did takes the lane from it in the same way, also where
//	           the lane heard it before (keyFollowsHeadWithLock), and no older key takes the lane back
//
// What was delivered is not delivered again, also once its sequence ended and its lane is empty: a sequence taken up
// again delivers only what comes after the last Pack it delivered (laneSequence). One key is of one process, whose ids
// only go up, so what a key opens is refused where the key opened a later sequence of the lane, for as long as it opens
// anything (sealedLanes). What came in plaintext has only what its lane keeps, and says nothing of what comes sealed: not
// its numbers (numberStands), and not its lane, which a sealed Pack names itself. Only a message that reached the application
// so is known again when it comes sealed (transfer_receive_plaintext_delivered.go).

package connect

import (
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// One sequence that a lane opened. Guarded by the receive buffer's mutex, but for what it delivered.
type laneSequence struct {
	sequenceId Id
	// the number after the last Pack delivered in order, below which a worker that takes the sequence up again delivers
	// nothing (ReceiveSequence.deliveredBefore)
	deliveredFloor atomic.Uint64
	// The Packs that it delivered last with no gap between their numbers: a Pack with a number further ahead starts them
	// anew. From a peer that must seal, a worker that takes the sequence up again withholds only these of what comes in
	// plaintext, but for a handshake that no worker has read (readControls). The floor says less: the numbers below it can
	// have a gap, and a handshake with one of those has yet to be read
	delivered deliveredNumbers
	// the Packs in plaintext whose handshake controls its workers read (transfer_receive_passed.go)
	readControls readControlPacks
	// The number after the last Pack that came sealed and was delivered in order: all before it were. From a peer that
	// must seal, only what is sealed reaches the application, and only a sealed Pack says that the sealed ones before it
	// were delivered
	sealedFloor atomic.Uint64
	// the messages that reached the application in plaintext, for the sealed copies that come to the workers after this one
	// (transfer_receive_plaintext_delivered.go)
	plaintextDelivered plaintextDeliveries
	// the lane could tell, as it opened the sequence, that it had heard nothing of it: the floor says all that was
	// delivered of it
	fromStart bool
	// a key under which receipts come sealed opened a Pack of it, so that all its receipts do
	// (transfer_sealed_receipts.go)
	receiptsSealed atomic.Bool
	// a restarted client's sequence that reads older took the lane from it or from one after it, or what it delivered
	// ahead of its order is no longer kept: it never takes the lane again
	dead bool
	// The number after the greatest Pack, and the greatest message id of a datagram, by which its process spoke while
	// another sequence asked for the lane (speaks)
	spokenNumber     uint64
	spokenDatagramId Id
	// the latest key that opened a Pack of it (sealedLanes.keyOrder), 0 while all of it came in plaintext
	keyOrder uint64
	// its place among the sequences that the buffer opened, the first time (handshakeCarrier.openOrder)
	openOrder uint64
	// What the sequence went past without a sealed Pack and its sender has yet to hear, kept here for the workers after
	// this one; nil until its receipts come sealed. Written by its worker alone, each time as a new value
	plaintextNumbers atomic.Pointer[plaintextNumbers]
	// Those of them that a sealed receipt listed, whether or not the sender heard it or has answered since. A sealed Pack
	// under one is never delivered. Written as the receipts of its worker go out, each time as a new value
	// (noteListedNumbers)
	listedNumbers atomic.Pointer[plaintextNumbers]
}

// Whether receivePack says that the process of the sequence still lives, now that another sequence asks for its lane: only
// a Pack past all that was heard of it does, since one heard before says nothing of the process now. Caller holds the
// receive buffer's mutex.
func (self *laneSequence) speaks(receivePack *ReceivePack) bool {
	if receivePack.Pack == nil {
		return true
	}
	if receivePack.Pack.Nack {
		// a datagram is sent once, and its process draws the ids in order
		messageId, err := IdFromBytes(receivePack.Pack.MessageId)
		if err != nil || !self.spokenDatagramId.LessThan(messageId) {
			return false
		}
		self.spokenDatagramId = messageId
		return true
	}
	number := receivePack.Pack.SequenceNumber
	if number < self.spokenNumber || self.wentPast(receivePack) {
		return false
	}
	self.spokenNumber = number + 1
	return true
}

// Whether the sequence delivered what is numbered as receivePack is, as far as such a Pack, sealed or not, can say.
func (self *laneSequence) wentPast(receivePack *ReceivePack) bool {
	if receivePack.Unwrapped {
		return receivePack.Pack.SequenceNumber < self.deliveredFloor.Load()
	}
	return receivePack.Pack.SequenceNumber < self.sealedFloor.Load()
}

// A range that the workers of a sequence write, also one that has ended, and that is read under other locks.
type deliveredNumbers struct {
	stateLock sync.Mutex
	numbers   sequenceNumberRange
}

func (self *deliveredNumbers) load() sequenceNumberRange {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.numbers
}

// Adds the numbers from first to last where they follow on what is noted, and starts anew with them where they do not.
func (self *deliveredNumbers) note(first uint64, last uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.numbers.first == self.numbers.end || first < self.numbers.first || self.numbers.end < first {
		self.numbers = sequenceNumberRange{first: first, end: last + 1}
		return
	}
	self.numbers.end = max(self.numbers.end, last+1)
}

// Notes what a worker of the sequence delivered in order, from the Pack numbered first to the one of ack, also a worker that
// has ended since. False for an ack that says no such thing.
func (self *laneSequence) noteDelivered(first uint64, ack sequenceAck) bool {
	if self == nil || ack.selective || ack.contractMissing || ack.deliveredImmediately || ack.sequenceNumber == math.MaxUint64 {
		return false
	}
	updateAtomicMaximum(&self.deliveredFloor, ack.sequenceNumber+1)
	self.delivered.note(first, ack.sequenceNumber)
	if !ack.unwrapped {
		updateAtomicMaximum(&self.sealedFloor, ack.sequenceNumber+1)
		// the floor says for these that they were delivered
		self.plaintextDelivered.take(0, ack.sequenceNumber)
	}
	return true
}

// Whether a worker that takes the sequence up again may go on after the Pack of that number, which was delivered in order.
// Where the peer must seal only a sealed one says so: the number of one in plaintext tells nothing of the sealed ones
// before it, which have yet to be delivered.
func (self *ReceiveSequence) numberStands(number uint64) bool {
	return self.laneSequence == nil || number < self.laneSequence.sealedFloor.Load() ||
		self.session == nil || !self.session.RequireEncryption()
}

// Notes what was delivered in order, from the Pack numbered first to the one of ack, for the workers of the sequence after
// this one: in what is kept of its lane, and in history, nil for none, where the number stands.
func (self *ReceiveSequence) noteDelivered(history *receiveImmediateHistory, first uint64, ack sequenceAck) {
	if self.laneSequence.noteDelivered(first, ack) && ack.unwrapped {
		self.keepPlaintextDelivered(first, ack.sequenceNumber)
	}
	if history != nil && self.numberStands(ack.sequenceNumber) {
		history.noteCumulative(ack)
	}
}

// Whether workers of the sequence before this one delivered a Pack under the item's number, or told its sender that they
// delivered none that is sealed. The item is then acknowledged and not delivered again. Of one in plaintext the handshake
// controls can still be to read (framesInOrder).
func (self *ReceiveSequence) deliveredEarlier(item *receiveItem) bool {
	if item.ack && !item.unwrapped && self.listedBefore.has(item.sequenceNumber) {
		return true
	}
	if !item.ack || self.deliveredBefore <= item.sequenceNumber {
		return false
	}
	return item.sequenceNumber < self.sealedBefore || self.session == nil || !self.session.RequireEncryption() ||
		item.unwrapped && self.deliveredLast.has(item.sequenceNumber) || self.deliveredInPlaintext(item)
}

// The sequences one lane went past.
type laneSequences struct {
	// the one opened last, nil before the first
	last *laneSequence
	// the ones opened before it, in the order of their ids: the greatest SupersededSequenceCount of them
	past []*laneSequence
	// the greatest id no longer among them, so that what reads no newer may have been heard
	forgottenSequenceId Id
}

// The past sequence of that id, nil for none, and its place among them.
func (self *laneSequences) findPast(sequenceId Id) (*laneSequence, int) {
	if self == nil {
		return nil, 0
	}
	i, ok := slices.BinarySearchFunc(self.past, sequenceId, func(past *laneSequence, sequenceId Id) int {
		return past.sequenceId.Cmp(sequenceId)
	})
	if !ok {
		return nil, i
	}
	return self.past[i], i
}

// The sequence of that id that the lane is known to have opened, nil for none.
func (self *laneSequences) find(sequenceId Id) *laneSequence {
	if self != nil && self.last != nil && self.last.sequenceId == sequenceId {
		return self.last
	}
	past, _ := self.findPast(sequenceId)
	return past
}

// Whether sequenceId was opened on the lane, or may have been. Nil for a lane nothing is kept of.
func (self *laneSequences) mayHaveOpened(sequenceId Id) bool {
	return self == nil || !self.forgottenSequenceId.LessThan(sequenceId) || self.find(sequenceId) != nil
}

// Makes sequence the one opened last, and the one before it the past's, which keeps the greatest pastCount.
func (self *laneSequences) goOnTo(sequence *laneSequence, pastCount int) {
	if self.last != nil && self.last.sequenceId != sequence.sequenceId {
		_, i := self.findPast(self.last.sequenceId)
		self.past = slices.Insert(self.past, i, self.last)
		if max(0, pastCount) < len(self.past) {
			self.forgottenSequenceId = laterId(self.forgottenSequenceId, self.past[0].sequenceId)
			self.past = slices.Delete(self.past, 0, 1)
		}
	}
	self.last = sequence
}

// The latest sequence of each lane that Packs sealed under one key came on, for as long as that key opens any. Guarded by
// the receive buffer's mutex. Nil for what came in plaintext.
type sealedLanes struct {
	latest map[receiveSequenceHeadKey]*laneSequence
	// the two sides of the key agreed that receipts of what it seals come sealed (transfer_sealed_receipts.go). Set
	// before the key is handed out
	receiptsSealed bool
	// the place of the key among those of this client, from 1 on in the order in which their handshakes completed, 0 for
	// one that no handshake made. Each needed an answer of the peer to what this client had just drawn, so the latest is of
	// the peer's process that lives. Set before the key is handed out
	keyOrder uint64
}

// Whether the key opened a later sequence of the lane than sequenceId, so that its process has closed that one.
func (self *sealedLanes) wentPast(headKey receiveSequenceHeadKey, sequenceId Id) bool {
	if self == nil {
		return false
	}
	latest := self.latest[headKey]
	return latest != nil && sequenceId.LessThan(latest.sequenceId)
}

// The lane's latest sequence under the key where it is of that id, nil otherwise.
func (self *sealedLanes) find(headKey receiveSequenceHeadKey, sequenceId Id) *laneSequence {
	if self == nil {
		return nil
	}
	if latest := self.latest[headKey]; latest != nil && latest.sequenceId == sequenceId {
		return latest
	}
	return nil
}

// The latest sequence of the lane under a key of the session where it is of that id, nil otherwise, and whether one of
// these keys opened a later one. The caller holds the receive buffer's mutex.
func (self *peerEncryptionSession) sealedLaneSequence(headKey receiveSequenceHeadKey, sequenceId Id) (sequence *laneSequence, wentPast bool) {
	if self == nil {
		return nil, false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, epoch := range []*tlsHandshakeEpoch{self.establishedEpoch, self.priorEstablishedEpoch} {
		if epoch == nil || epoch.derivedTlsCipher == nil {
			continue
		}
		if sequence == nil {
			sequence = epoch.derivedTlsCipher.receivedLanes.find(headKey, sequenceId)
		}
		wentPast = wentPast || epoch.derivedTlsCipher.receivedLanes.wentPast(headKey, sequenceId)
	}
	return sequence, wentPast
}

// Notes that the key opened a Pack of sequence, for at most laneCount lanes.
func (self *sealedLanes) note(headKey receiveSequenceHeadKey, sequence *laneSequence, laneCount int) {
	if self == nil || sequence == nil {
		return
	}
	sequence.keyOrder = max(sequence.keyOrder, self.keyOrder)
	if self.wentPast(headKey, sequence.sequenceId) {
		return
	}
	if _, ok := self.latest[headKey]; !ok && laneCount <= len(self.latest) {
		return
	}
	if self.latest == nil {
		self.latest = map[receiveSequenceHeadKey]*laneSequence{}
	}
	self.latest[headKey] = sequence
}

// A sequence whose id reads older than its lane's head's, by the Pack of it that came first.
type setBackReceiveSequence struct {
	sequenceId Id
	messageId  Id
	firstTime  time.Time
}

// What is kept of the lane, from now on where nothing was: nil where no lane is kept. Caller holds mutex.
func (self *ReceiveBuffer) keepLaneSequencesWithLock(headKey receiveSequenceHeadKey) *laneSequences {
	if lane := self.laneSequences[headKey]; lane != nil {
		return lane
	}
	laneCount := self.receiveBufferSettings.SupersededSequenceLaneCount
	if laneCount <= 0 {
		return nil
	}
	if self.laneSequences == nil {
		self.laneSequences = map[receiveSequenceHeadKey]*laneSequences{}
	}
	if len(self.laneSequenceOrder) < laneCount {
		self.laneSequenceOrder = append(self.laneSequenceOrder, headKey)
	} else {
		oldest := &self.laneSequenceOrder[self.laneSequenceOldest]
		self.forgetLaneSequencesWithLock(*oldest)
		*oldest = headKey
		self.laneSequenceOldest = (self.laneSequenceOldest + 1) % len(self.laneSequenceOrder)
	}
	lane := &laneSequences{forgottenSequenceId: self.forgottenSequenceId}
	if history := self.immediateHistories[headKey]; history != nil {
		// the receipts outlived what was kept of their lane
		history.stateLock.Lock()
		lane.last = history.laneSequence
		if lane.last == nil {
			lane.last = &laneSequence{sequenceId: history.sequenceId}
		}
		history.stateLock.Unlock()
	}
	if head := self.receiveSequences[self.headReceiveSequenceIds[headKey]]; head != nil && head.laneSequence != nil {
		// the head outlived what was kept of its lane, and may have followed the sequence that the receipts are of
		lane.goOnTo(head.laneSequence, self.receiveBufferSettings.SupersededSequenceCount)
	}
	self.laneSequences[headKey] = lane
	return lane
}

// Keeps sequenceId as the one its lane is at, and the one before it as past, and answers it: the one of before where it
// was opened before, as the lane or else a key remembers it. wentPast says that a key opened a later sequence of the lane,
// so that this one may have been heard, whatever the lane can tell. setBack says that it took the lane though it reads
// older, so that everything of the lane that reads newer is a dead process's. Caller holds mutex.
func (self *ReceiveBuffer) openLaneSequenceWithLock(headKey receiveSequenceHeadKey, sequenceId Id, remembered *laneSequence, wentPast bool, setBack bool) *laneSequence {
	delete(self.setBackSequences, headKey)
	lane := self.keepLaneSequencesWithLock(headKey)
	sequence := lane.find(sequenceId)
	if sequence == nil {
		sequence = remembered
	}
	if sequence == nil {
		sequence = &laneSequence{sequenceId: sequenceId, fromStart: !wentPast && !lane.mayHaveOpened(sequenceId)}
	}
	if lane == nil || lane.last == sequence {
		return sequence
	}
	if past, i := lane.findPast(sequenceId); past != nil {
		// an empty lane took it up again
		lane.past = slices.Delete(lane.past, i, i+1)
	}
	lane.goOnTo(sequence, self.receiveBufferSettings.SupersededSequenceCount)
	if setBack {
		for _, past := range lane.past {
			past.dead = past.dead || sequenceId.LessThan(past.sequenceId)
		}
	}
	return sequence
}

// Drops what is kept of a lane, whose sequences the next to open on any lane not kept can then not be told from. Caller
// holds mutex.
func (self *ReceiveBuffer) forgetLaneSequencesWithLock(headKey receiveSequenceHeadKey) {
	lane := self.laneSequences[headKey]
	if lane == nil {
		return
	}
	forgottenSequenceId := lane.forgottenSequenceId
	if lane.last != nil {
		forgottenSequenceId = laterId(forgottenSequenceId, lane.last.sequenceId)
	}
	if 0 < len(lane.past) {
		forgottenSequenceId = laterId(forgottenSequenceId, lane.past[len(lane.past)-1].sequenceId)
	}
	// one client whose clock is ahead must not have every other client's lane count as heard until that time comes
	if now := NewId(); now.LessThan(forgottenSequenceId) {
		forgottenSequenceId = now
	}
	self.forgottenSequenceId = laterId(self.forgottenSequenceId, forgottenSequenceId)
	delete(self.laneSequences, headKey)
	delete(self.setBackSequences, headKey)
}

func laterId(a Id, b Id) Id {
	if a.LessThan(b) {
		return b
	}
	return a
}

// Whether sequenceId is one of a dead process's, which a restarted client's sequence replaced on its lane though it
// reads older. Caller holds mutex.
func (self *ReceiveBuffer) receiveSequenceDeadWithLock(headKey receiveSequenceHeadKey, sequenceId Id) bool {
	past, _ := self.laneSequences[headKey].findPast(sequenceId)
	return past != nil && past.dead
}

// Whether receivePack's sequence, which its lane went past, is refused whatever its id: it is a dead process's, or the
// Pack was delivered. A sequence of the past that reads newer than the lane's head was ahead of a client that took the
// empty lane since, and one sent without acknowledgement, which does not say whether it was delivered, takes no lane from
// a head so, nor does one that came under an older key than the head did. headed says that the lane has one, and
// sealedUnder is of the key that opened the Pack, nil for none. Caller holds mutex.
func (self *ReceiveBuffer) pastSequenceRefusedWithLock(headKey receiveSequenceHeadKey, receivePack *ReceivePack, sealedUnder *sealedLanes, headed bool) bool {
	past, _ := self.laneSequences[headKey].findPast(receivePack.SequenceId)
	if past == nil || past.dead || receivePack.Pack == nil {
		return past != nil
	}
	if receivePack.Pack.Nack {
		return headed
	}
	if headed && sealedUnder != nil && sealedUnder.keyOrder < self.headKeyOrderWithLock(headKey) {
		return true
	}
	return receivePack.Pack.SequenceNumber < past.deliveredFloor.Load()
}

// The latest key that opened a Pack of the lane's head, 0 for none and for a lane without a head. Caller holds mutex.
func (self *ReceiveBuffer) headKeyOrderWithLock(headKey receiveSequenceHeadKey) uint64 {
	head := self.receiveSequences[self.headReceiveSequenceIds[headKey]]
	if head == nil || head.laneSequence == nil {
		return 0
	}
	return head.laneSequence.keyOrder
}

// Whether receivePack, which is new to its lane, is of a sequence that came with a later key than anything of the lane's
// head did. A head in plaintext has its id alone to say that it follows, as has a Pack that was long on its way, one that
// comes again and one of another lane, and an older key is of a process that may be gone. Caller holds mutex.
func (self *ReceiveBuffer) keyFollowsHeadWithLock(headKey receiveSequenceHeadKey, receivePack *ReceivePack, sealedUnder *sealedLanes) bool {
	keyOrder := uint64(0)
	if sealedUnder != nil {
		keyOrder = sealedUnder.keyOrder
	}
	known := self.laneSequences[headKey].find(receivePack.SequenceId)
	if known == nil {
		known = sealedUnder.find(headKey, receivePack.SequenceId)
	}
	if known != nil {
		if known.dead || known.wentPast(receivePack) {
			return false
		}
		keyOrder = max(keyOrder, known.keyOrder)
	}
	return self.headKeyOrderWithLock(headKey) < keyOrder
}

// Whether the key that sealed a Pack of sequenceId opened a later sequence of the lane, so that the Pack is a straggler or
// a repeat, or knows the sequence as one that never takes its lane again. Where the lane knows all that was delivered of
// that sequence, its own rules tell more: two send sequences of an old peer can share a lane, and take turns on it. Caller
// holds mutex.
func (self *ReceiveBuffer) keyWentPastWithLock(headKey receiveSequenceHeadKey, sequenceId Id, sealedUnder *sealedLanes) bool {
	if !sealedUnder.wentPast(headKey, sequenceId) {
		latest := sealedUnder.find(headKey, sequenceId)
		return latest != nil && latest.dead
	}
	known := self.laneSequences[headKey].find(sequenceId)
	return known == nil || !known.fromStart
}

// What the lane has gone past, which a sequence that reads older does not follow in order: its head, or with none the
// sequence its immediate receipts are of, which outlive it and refuse the ones before it. Receipts of a dead
// process's sequence order nothing: the lane is at the restarted client's. Caller holds mutex.
func (self *ReceiveBuffer) lastLaneSequenceWithLock(headKey receiveSequenceHeadKey) (sequenceId Id, ok bool) {
	if head, ok := self.headReceiveSequenceIds[headKey]; ok {
		return head.SequenceId, true
	}
	history := self.immediateHistories[headKey]
	if history == nil {
		return Id{}, false
	}
	if self.receiveSequenceDeadWithLock(headKey, history.sequenceId) {
		return self.laneSequences[headKey].last.sequenceId, true
	}
	return history.sequenceId, true
}

// Whether receivePack's sequence takes its lane though its id reads older than what the lane has gone past (see the file
// header). Where it does not, this notes the Pack. setBackTime is when it first asked for the lane, zero for one that the
// lane may have heard before, which is no restarted client's. headed says that the lane has a head. Caller holds mutex.
func (self *ReceiveBuffer) olderSequenceTakesLaneWithLock(headKey receiveSequenceHeadKey, receivePack *ReceivePack, sealedUnder *sealedLanes, headed bool, now time.Time) (takes bool, setBackTime time.Time) {
	timeout := self.receiveBufferSettings.SetBackSequenceTimeout
	// a Pack sent without acknowledgement never comes again
	if timeout <= 0 || receivePack.Pack == nil || receivePack.Pack.Nack {
		return false, time.Time{}
	}
	followsByKey := headed && self.keyFollowsHeadWithLock(headKey, receivePack, sealedUnder)
	heard := headed && self.laneSequences[headKey].mayHaveOpened(receivePack.SequenceId)
	if heard && !followsByKey {
		return false, time.Time{}
	}
	lane := self.keepLaneSequencesWithLock(headKey)
	if lane == nil {
		return false, time.Time{}
	}
	heard = heard || lane.find(receivePack.SequenceId) != nil
	if heard && !followsByKey {
		return false, time.Time{}
	}
	messageId, err := IdFromBytes(receivePack.Pack.MessageId)
	if err != nil {
		return false, time.Time{}
	}
	setBack := self.setBackSequences[headKey]
	if setBack == nil || setBack.sequenceId != receivePack.SequenceId {
		if self.setBackSequences == nil {
			self.setBackSequences = map[receiveSequenceHeadKey]*setBackReceiveSequence{}
		}
		// one a lane that laneSequences keeps, and so as bounded as they are
		self.setBackSequences[headKey] = &setBackReceiveSequence{
			sequenceId: receivePack.SequenceId, messageId: messageId, firstTime: now}
		return false, time.Time{}
	}
	if setBack.messageId != messageId || now.Sub(setBack.firstTime) < timeout {
		return false, time.Time{}
	}
	delete(self.setBackSequences, headKey)
	if heard {
		return true, time.Time{}
	}
	return true, setBack.firstTime
}

// The receive sequence a handshake control came on in order, as its session orders attempts by it: zero for none, as for
// an early control.
type handshakeCarrier struct {
	// the sequence replaced a live one on its lane (ReceiveSequence.carrier)
	replacedLive bool
	// when the sequence first asked for the lane it took from one with a greater id, zero where it took none so
	setBackTime time.Time
	// the sequence's lane, and its place in the order in which this side opened its sequences, 0 for no carrier
	lane      receiveSequenceHeadKey
	openOrder uint64
	// the control came after the sequence's worker went past its number (ReceiveSequence.receivePassedControls), so that one
	// of a later attempt may have come before it
	passed bool
	// where the control stands in the sequence
	place controlPlace
}

// Whether an attempt that came on this carrier is later than e's whatever their ids say: e opened before a sequence of
// a restarted client asked for its lane, or came on a sequence of the same lane that this one followed. A sequence that was
// taken up again does not follow itself: of what came on one, the numbers say what is later.
func (self *handshakeCarrier) followsEpochWithLock(e *tlsHandshakeEpoch) bool {
	if self.place.before(e.peerPlace) {
		return false
	}
	if !self.setBackTime.IsZero() && e.startTime.Before(self.setBackTime) {
		return true
	}
	return 0 < e.helloCarrier.openOrder && e.helloCarrier.openOrder < self.openOrder && e.helloCarrier.lane == self.lane
}

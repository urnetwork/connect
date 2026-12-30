// Receipts under the session's key. Two peers agree in their TLS handshake that the receipts of what a session seals come
// sealed too: both name sequenceTlsProtocolSealedReceipts there. The transcript covers the name, and with it the exporter
// that both identity proofs sign, so a session comes about with the word both sides gave or not at all. With a peer that
// does not give it receipts go as before: in plaintext as soon as one Pack they cover came so.
//
//	receiver  From the first sealed Pack of a sequence on, each of its receipts goes sealed. The sender holds the key: it
//	          sealed that Pack. A Pack that came in plaintext gets a receipt in plaintext beside it, which names that
//	          Pack, for a sender that has lost the key since (sequenceAckWindow.sealReceipts). A grouped receipt
//	          (transfer_ack_grouped.go) is one of the sealed ones and names what came either way.
//	sender    Where it must seal, only a sealed receipt acknowledges what it has only ever written sealed. One in
//	          plaintext counts for what it wrote in plaintext: the handshake controls, which share the sequence's numbers
//	          (SendSequence.plaintextReceipt). The same holds of each message that one in plaintext names as held.
//	numbers   A sealed cumulative receipt lists what the receiver went past without a sealed Pack (plaintextNumbers), again
//	          and again until a sealed Pack answers it. A Pack on that list that its sender wrote only sealed was not
//	          delivered, and ends with errSendNotDelivered. Those that follow take the numbers after the list.
//	workers   A worker that takes the sequence up again starts before what the last one went past. What a receipt listed
//	          is settled, for its sender may have heard it: a sealed Pack under such a number is never delivered. What none
//	          listed is still to come, and is on the list again only once this worker goes past it (adoptSealedReceipts).
//
// All of it rests on the one word. A sequence has one sender process and each worker of it one receiver process, so the
// word stays what it was for as long as they last, through every renewal of the key.

package connect

import (
	"cmp"
	"errors"
	"math"
	"slices"
)

// The names of the sequence protocol in a session's TLS handshake. The second is the first with sealed receipts.
const (
	sequenceTlsProtocol               = "urnetwork/sequence"
	sequenceTlsProtocolSealedReceipts = "urnetwork/sequence/2"
)

// What a send callback hears of a Pack that the peer's sealed receipt says it went past and did not get.
var errSendNotDelivered = errors.New("the peer went past the message without receiving it")

// The names a session offers or accepts, with sealed receipts first wherever the config speaks the sequence protocol.
func sealedReceiptProtocols(protocols []string) []string {
	if !slices.Contains(protocols, sequenceTlsProtocol) || slices.Contains(protocols, sequenceTlsProtocolSealedReceipts) {
		return protocols
	}
	return append([]string{sequenceTlsProtocolSealedReceipts}, protocols...)
}

// Whether receipts of what the key seals come sealed. Nil for what came in plaintext.
func (self *sealedLanes) sealsReceipts() bool {
	return self != nil && self.receiptsSealed
}

// Whether this side takes the receipts of what it only sealed from sealed frames alone.
func (self *peerEncryptionSession) receiptsComeSealed() bool {
	return self != nil && self.receiptsSealed.Load() && self.RequireEncryption()
}

// The numbers from first up to end, which is not among them.
type sequenceNumberRange struct {
	first uint64
	end   uint64
}

func (self sequenceNumberRange) has(number uint64) bool {
	return self.first <= number && number < self.end
}

// Numbers of a sequence that its receiver went past without a sealed Pack, and that its sender has yet to hear of. Never
// changed once made: the worker replaces it, and the receipts read it beside.
type plaintextNumbers struct {
	// in order, no two of them touching
	ranges []sequenceNumberRange
	// the same as Ack.plaintext_sequence_ranges
	wire []uint64
}

func newPlaintextNumbers(ranges []sequenceNumberRange) *plaintextNumbers {
	wire := make([]uint64, 0, 2*len(ranges))
	for _, r := range ranges {
		wire = append(wire, r.first, r.end-r.first)
	}
	return &plaintextNumbers{ranges: ranges, wire: wire}
}

var noPlaintextNumbers = newPlaintextNumbers(nil)

func (self *plaintextNumbers) has(number uint64) bool {
	return self != nil && slices.ContainsFunc(self.ranges, func(r sequenceNumberRange) bool { return r.has(number) })
}

// These numbers and those of ranges.
func (self *plaintextNumbers) with(ranges ...sequenceNumberRange) *plaintextNumbers {
	if self != nil {
		ranges = slices.Concat(self.ranges, ranges)
	}
	slices.SortFunc(ranges, func(a sequenceNumberRange, b sequenceNumberRange) int { return cmp.Compare(a.first, b.first) })
	joined := []sequenceNumberRange{}
	for _, r := range ranges {
		if last := len(joined) - 1; 0 <= last && r.first <= joined[last].end {
			joined[last].end = max(joined[last].end, r.end)
		} else if r.first < r.end {
			joined = append(joined, r)
		}
	}
	return newPlaintextNumbers(joined)
}

// Those of these numbers that are among other's.
func (self *plaintextNumbers) among(other *plaintextNumbers) *plaintextNumbers {
	ranges := []sequenceNumberRange{}
	for _, r := range self.ranges {
		for _, o := range other.ranges {
			if first, end := max(r.first, o.first), min(r.end, o.end); first < end {
				ranges = append(ranges, sequenceNumberRange{first: first, end: end})
			}
		}
	}
	return newPlaintextNumbers(ranges)
}

// Goes over to sealed receipts once a sealed Pack of the sequence said that its sender reads them. Of what a worker before
// went past, the list keeps the numbers that a receipt listed and those that this worker does not come to again. A sealed
// Pack under any other is delivered when it comes, and no receipt before that may say that it was not. Called by the worker.
func (self *ReceiveSequence) adoptSealedReceipts() {
	lane := self.laneSequence
	if self.receiptsSealed.Load() || lane == nil || !lane.receiptsSealed.Load() {
		return
	}
	if numbers := lane.plaintextNumbers.Load(); numbers == nil {
		// the first sealed Pack of the sequence: all before it came in plaintext
		numbers = noPlaintextNumbers
		if 0 < self.nextSequenceNumber {
			numbers = newPlaintextNumbers([]sequenceNumberRange{{first: 0, end: self.nextSequenceNumber}})
		}
		lane.plaintextNumbers.Store(numbers)
	} else {
		self.listedBefore = lane.listedNumbers.Load()
		settled := self.listedBefore.with(sequenceNumberRange{first: 0, end: max(self.sealedBefore, self.nextSequenceNumber)})
		lane.plaintextNumbers.Store(numbers.among(settled))
	}
	self.receiptsSealed.Store(true)
	self.ackWindow.sealReceipts()
}

// Notes that the worker goes past the numbers from first up to end by a Pack in plaintext, before any receipt covers them. A
// sealed Pack among them that was handed over ahead of its order (transfer_immediate_receive.go) was delivered, whether or not
// its sender heard so, and stays out of the list.
func (self *ReceiveSequence) notePlaintextNumbers(first uint64, end uint64) {
	if !self.receiptsSealed.Load() {
		return
	}
	for self.immediateHistory != nil {
		delivered, ok := self.immediateHistory.nextSealed(self.sequenceId, first)
		if !ok || end <= delivered.first {
			break
		}
		self.addPlaintextNumbers(first, delivered.first)
		first = delivered.end
	}
	self.addPlaintextNumbers(first, end)
}

func (self *ReceiveSequence) addPlaintextNumbers(first uint64, end uint64) {
	// a worker before this one went past the numbers below, and noted them itself
	first = max(first, self.laneSequence.sealedFloor.Load())
	if end <= first {
		return
	}
	ranges := slices.Clone(self.laneSequence.plaintextNumbers.Load().ranges)
	if last := len(ranges) - 1; 0 <= last && first <= ranges[last].end {
		ranges[last].end = max(ranges[last].end, end)
	} else {
		ranges = append(ranges, sequenceNumberRange{first: first, end: end})
	}
	self.laneSequence.plaintextNumbers.Store(newPlaintextNumbers(ranges))
}

// Whether the worker may go past number by a Pack in plaintext. While the sender has yet to hear of
// PlaintextNumberRangeCount runs of such numbers it takes no more of them, and that Pack waits for its sender's next copy.
func (self *ReceiveSequence) plaintextNumberFits(number uint64) bool {
	if !self.receiptsSealed.Load() {
		return true
	}
	ranges := self.laneSequence.plaintextNumbers.Load().ranges
	last := len(ranges) - 1
	return len(ranges) < max(1, self.receiveBufferSettings.PlaintextNumberRangeCount) || number <= ranges[last].end
}

// Leaves out what the sealed Pack of number says the sender has heard of (Pack.plaintext_heard).
func (self *ReceiveSequence) plaintextNumbersHeard(number uint64, heard uint32) {
	if heard == 0 || number < uint64(heard)-1 || !self.receiptsSealed.Load() {
		return
	}
	before := number - (uint64(heard) - 1)
	numbers := self.laneSequence.plaintextNumbers.Load()
	if len(numbers.ranges) == 0 || before <= numbers.ranges[0].first {
		return
	}
	ranges := []sequenceNumberRange{}
	for _, r := range numbers.ranges {
		if before < r.end {
			ranges = append(ranges, sequenceNumberRange{first: max(r.first, before), end: r.end})
		}
	}
	if len(ranges) == 0 {
		self.laneSequence.plaintextNumbers.Store(noPlaintextNumbers)
		return
	}
	self.laneSequence.plaintextNumbers.Store(newPlaintextNumbers(ranges))
}

// What a receipt says of the numbers the receiver went past without a sealed Pack: nothing but on a sealed cumulative one.
func (self *ReceiveSequence) plaintextSequenceRanges(ack sequenceAck) []uint64 {
	if ack.unwrapped || ack.selective || ack.contractMissing || !self.receiptsSealed.Load() {
		return nil
	}
	return self.laneSequence.plaintextNumbers.Load().wire
}

// Notes what a sealed receipt lists, before it goes out: from then on its sender may have heard that nothing sealed was
// delivered under these numbers, and no worker after this one delivers any. The numbers before the last sealed Pack that was
// delivered in order are settled without it. Called by the one that writes the receipts, which ends before the next worker
// begins.
func (self *ReceiveSequence) noteListedNumbers(wire []uint64) {
	if len(wire) == 0 {
		return
	}
	listed := []sequenceNumberRange{}
	for r := range slices.Chunk(wire, 2) {
		listed = append(listed, sequenceNumberRange{first: r[0], end: r[0] + r[1]})
	}
	lane := self.laneSequence
	before := lane.listedNumbers.Load()
	numbers := before.with(listed...).among(newPlaintextNumbers([]sequenceNumberRange{{first: lane.sealedFloor.Load(), end: math.MaxUint64}}))
	if before == nil || !slices.Equal(numbers.wire, before.wire) {
		lane.listedNumbers.Store(numbers)
	}
}

// What of a receipt that came in plaintext counts where receipts come sealed: only what names a Pack this side wrote in
// plaintext. A cumulative one then says nothing of a sealed Pack below it, so with one outstanding it is of its own alone.
// A receiver writes the receipt of its sealed Packs first and the one in plaintext right after it, so both can come before
// the send loop applies either: what ackWindow holds as acknowledged is not outstanding, though the resend queue still has it.
// The caller has taken what a grouped one holds (acceptHeld), and is left with the receipt of its message.
func (self *SendSequence) plaintextReceipt(ackWindow *sequenceAckWindow, ack receiveAckMessage) (receiveAckMessage, bool) {
	acknowledgedBefore := ackWindow.acknowledgedBefore()
	queue := self.resendQueue
	queue.stateLock.Lock()
	defer queue.stateLock.Unlock()
	number, readable := uint64(0), false
	if item := queue.messageIdItems[ack.messageId]; item != nil {
		number, readable = item.sequenceNumber, item.readable
	} else if self.detachedAck.active && self.detachedAck.messageId == ack.messageId {
		number, readable = self.detachedAck.sequenceNumber, self.detachedAck.readable
	}
	if !readable {
		return ack, false
	}
	if ack.grouped() {
		ack, _ = ack.of(ack.messageId, number, ack.selective, sequenceTag{})
		ack.held = nil
	}
	if ack.selective || ack.contractMissing || !self.sealedOutstandingWithLock(acknowledgedBefore, number) {
		return ack, true
	}
	ack.selective = true
	ack.connectedRaceReset = 0
	if ack.details != nil {
		ack.details = &ackFeedbackDetails{sequenceNumbers: ack.details.sequenceNumbers}
	}
	return ack, true
}

// Whether a Pack from number first up to end, which is not among them, is outstanding that this side only ever wrote sealed.
// Caller holds the resend queue's lock.
func (self *SendSequence) sealedOutstandingWithLock(first uint64, end uint64) bool {
	numbers := sequenceNumberRange{first: first, end: end}
	if self.detachedAck.active && numbers.has(self.detachedAck.sequenceNumber) && !self.detachedAck.readable {
		return true
	}
	for itemNumber, item := range self.resendQueue.sequenceNumberItems {
		if numbers.has(itemNumber) && !item.readable {
			return true
		}
	}
	return false
}

// Notes that item goes out in plaintext, before it does, so that a receipt in plaintext acknowledges it.
func (self *SendSequence) noteReadable(item *sendItem) {
	if item == nil || item.readable || self.session == nil {
		return
	}
	queue := self.resendQueue
	queue.stateLock.Lock()
	defer queue.stateLock.Unlock()
	item.readable = true
	if self.detachedAck.active && self.detachedAck.messageId == item.messageId {
		self.detachedAck.readable = true
	}
}

// Takes what a sealed cumulative receipt says of the numbers the peer went past without a sealed Pack, before the receipt
// acknowledges anything: what this side only ever wrote sealed under one of them was not delivered. The Packs that follow
// answer that it was heard, for as long as the peer says it.
func (self *SendSequence) hearPlaintextNumbers(wire []uint64) {
	if len(wire) < 2 {
		if self.plaintextHeardBefore.Load() != 0 {
			self.plaintextHeardBefore.Store(0)
		}
		return
	}
	heardBefore := uint64(0)
	queue := self.resendQueue
	queue.stateLock.Lock()
	defer queue.stateLock.Unlock()
	for r := range slices.Chunk(wire[:len(wire)/2*2], 2) {
		first, count := r[0], r[1]
		contains := func(number uint64) bool { return first <= number && number-first < count }
		if self.detachedAck.active && contains(self.detachedAck.sequenceNumber) {
			self.detachedAck.undelivered = !self.detachedAck.readable
		}
		if uint64(len(queue.sequenceNumberItems)) < count {
			for number, item := range queue.sequenceNumberItems {
				if contains(number) {
					item.undelivered = !item.readable
				}
			}
		} else {
			for offset := range count {
				if item := queue.sequenceNumberItems[first+offset]; item != nil {
					item.undelivered = !item.readable
				}
			}
		}
		heardBefore = max(heardBefore, first+count)
	}
	self.plaintextHeardBefore.Store(heardBefore)
	self.plaintextPassedBefore.Store(max(self.plaintextPassedBefore.Load(), heardBefore))
}

// What the Pack of number answers the peer's list with (Pack.plaintext_heard): how far below the Pack the numbers end that
// this side has heard of. Zero for nothing to answer, or too far below: a Pack soon after the list says it.
func (self *SendSequence) plaintextHeard(number uint64) uint32 {
	before := self.plaintextHeardBefore.Load()
	if before == 0 || before < number && math.MaxUint32 <= number-before {
		return 0
	}
	return uint32(number-min(number, before)) + 1
}

// The number a new Pack takes: next, or the first after what the peer went past, where it would not be delivered. The peer
// has gone past all below that one. A number so high that few are left stays out of it.
func (self *SendSequence) numberAfterPlaintext(next uint64) uint64 {
	if before := self.plaintextPassedBefore.Load(); before < math.MaxInt64 {
		return max(next, before)
	}
	return next
}

// Ends an item that the peer went past and did not get: its sender hears so, and its bytes count as sent and not
// acknowledged.
func (self *SendSequence) endUndeliveredItem(item *sendItem) {
	self.log.Infof("[s]not delivered %d %s->%s s(%s)\n", item.sequenceNumber, self.client.ClientTag(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
	self.ackLifetimes.remove(item)
	if item.contractId != nil {
		if contract := self.openSendContracts[*item.contractId]; contract != nil {
			contract.abandonedByteCount += max(contract.minUpdateByteCount, item.messageByteCount)
			if contract != self.sendContract {
				self.retireSendContract(contract)
			}
		}
	}
	item.acks.invoke(errSendNotDelivered)
	self.returnSendItem(item)
}

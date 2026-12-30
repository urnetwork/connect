package connect

import (
	"cmp"
	"math"
	"slices"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/urnetwork/connect/protocol"
)

// A grouped acknowledgement names everything that has arrived of a sequence: its head, and
// each message held beyond a missing one (Ack.held). It is complete every time, so one that
// is lost or late leaves nothing open, and any connection may carry it. If there are more gaps
// than it has room for, it says that it is incomplete.
//
// A receiver gives it to a sender that sets Pack.grouped_ack. Exact receipts of messages
// delivered ahead of their order, contract requests and asks for refused messages keep
// their own form.
//
// Where receipts go sealed (transfer_sealed_receipts.go) it goes sealed, and names only what
// came sealed: anybody on the way can write a message in plaintext. One that came so has a
// receipt of its own, in plaintext. The sender in turn takes from a grouped one in plaintext
// only what it says of its own message.

// The most that the encoded ranges of one acknowledgement take. A gap takes about two bytes.
// With other fields of an ordinary size (220 bytes, encrypted) all of it goes in one datagram
// on any path.
const heldRangesMaxByteCount = H3InitialDatagramByteCount - H3DatagramHeaderByteCount -
	h3DatagramMaxMessageHeaderByteCount - 220

// What an acknowledgement says beside the ranges takes at most this: the receiver's number,
// two numbers of ten bytes, a flag, and the tags and lengths.
const heldFieldsMaxByteCount = 40

// The room that this needs beyond ackResponseEntryMaxByteCount, and how many of the other
// acknowledgements of a response it takes the place of.
const ackResponseHeldMaxByteCount = heldRangesMaxByteCount + heldFieldsMaxByteCount
const ackResponseHeldEntryCount = (ackResponseHeldMaxByteCount + ackResponseEntryMaxByteCount - 1) / ackResponseEntryMaxByteCount

// One acknowledgement names no more ranges than this, for each takes at least two bytes.
const heldRecentCount = heldRangesMaxByteCount / 2

// The numbers from first through last.
type sequenceRange struct {
	first uint64
	last  uint64
}

func (self sequenceRange) compare(number uint64) int {
	if self.last < number {
		return -1
	}
	if number < self.first {
		return 1
	}
	return 0
}

// Sorted ranges that neither overlap nor touch.
type sequenceRanges []sequenceRange

// The range with this number, or where it belongs.
func (self sequenceRanges) find(number uint64) (int, bool) {
	return slices.BinarySearchFunc(self, number, sequenceRange.compare)
}

func (self sequenceRanges) contains(number uint64) bool {
	_, found := self.find(number)
	return found
}

func (self sequenceRanges) add(number uint64) sequenceRanges {
	index, found := self.find(number)
	if found {
		return self
	}
	joinsBefore := 0 < index && self[index-1].last+1 == number
	joinsAfter := index < len(self) && number+1 == self[index].first
	switch {
	case joinsBefore && joinsAfter:
		self[index-1].last = self[index].last
		return slices.Delete(self, index, index+1)
	case joinsBefore:
		self[index-1].last = number
	case joinsAfter:
		self[index].first = number
	default:
		return slices.Insert(self, index, sequenceRange{first: number, last: number})
	}
	return self
}

func (self sequenceRanges) remove(number uint64) sequenceRanges {
	index, found := self.find(number)
	if !found {
		return self
	}
	one := self[index]
	switch {
	case one.first == one.last:
		return slices.Delete(self, index, index+1)
	case one.first == number:
		self[index].first = number + 1
	case one.last == number:
		self[index].last = number - 1
	default:
		self[index].last = number - 1
		return slices.Insert(self, index+1, sequenceRange{first: number + 1, last: one.last})
	}
	return self
}

// Drops every number through last.
func (self sequenceRanges) removeThrough(last uint64) sequenceRanges {
	count := 0
	for count < len(self) && self[count].last <= last {
		count++
	}
	self = slices.Delete(self, 0, count)
	if 0 < len(self) && self[0].first <= last {
		self[0].first = last + 1
	}
	return self
}

// The size of the encoded ranges.
func (self sequenceRanges) byteCount() (n int) {
	from := uint64(0)
	for _, one := range self {
		n += protoSizeVarint(one.first-from) + protoSizeVarint(one.last-one.first+1)
		from = one.last + 1
	}
	return
}

// Adds a range to the encoded ones. from follows the last number of the one before it.
func (self sequenceRange) append(b []byte, from uint64) []byte {
	return protoAppendVarint(protoAppendVarint(b, self.first-from), self.last-self.first+1)
}

// Reads encoded ranges where they are, one after the other.
type heldRangeReader struct {
	// what is left of the range read last, if ok
	sequenceRange
	ok bool
	// follows its last number
	from uint64
	rest []byte
}

func readHeldRanges(ranges []byte) (reader heldRangeReader) {
	reader.rest = ranges
	reader.read()
	return
}

// The next range. Not ok with a rest means that this is malformed.
func (self *heldRangeReader) read() {
	gap, gapLength := protowire.ConsumeVarint(self.rest)
	count, countLength := protowire.ConsumeVarint(self.rest[max(0, gapLength):])
	self.ok = 0 < gapLength && 0 < countLength && count != 0 && (gap != 0 || self.from == 0) &&
		gap <= math.MaxUint64-self.from && count <= math.MaxUint64-self.from-gap
	if self.ok {
		self.first, self.last = self.from+gap, self.from+gap+count-1
		self.from, self.rest = self.last+1, self.rest[gapLength+countLength:]
	}
}

// Leaves out the numbers through last.
func (self *heldRangeReader) skipThrough(last uint64) {
	for self.ok && self.last <= last {
		self.read()
	}
	if self.ok {
		self.first = max(self.first, last+1)
	}
}

func validHeldRanges(ranges []byte) bool {
	reader := readHeldRanges(ranges)
	for reader.ok {
		reader.read()
	}
	return len(reader.rest) == 0
}

// Ack.held, as the receiver writes it.
type heldMessages struct {
	receiver uint32
	order    uint64
	// The message that is answered, if it is not the head.
	arrival    uint64
	arrivalSet bool
	// encoded
	ranges []byte
	// the ranges are incomplete: what they lack may still be held
	more bool
}

func (self *heldMessages) protocol() *protocol.HeldMessages {
	held := &protocol.HeldMessages{Receiver: self.receiver, Order: self.order, Ranges: self.ranges, More: self.more}
	if self.arrivalSet {
		arrival := self.arrival
		held.Arrival = &arrival
	}
	return held
}

// Whether this message is the one answered. Without a number that is the head.
func heldAnswers(held *protocol.HeldMessages, number uint64, selective bool) bool {
	if held.Arrival != nil {
		return *held.Arrival == number
	}
	return !selective
}

func (self *heldMessages) byteCount() int {
	n := 0
	if self.receiver != 0 {
		n += protoSizeTag(1) + 4
	}
	if self.order != 0 {
		n += protoSizeTag(2) + protoSizeVarint(self.order)
	}
	if self.arrivalSet {
		n += protoSizeTag(3) + protoSizeVarint(self.arrival)
	}
	if 0 < len(self.ranges) {
		n += protoSizeTag(4) + protowire.SizeBytes(len(self.ranges))
	}
	if self.more {
		n += protoSizeTag(5) + 1
	}
	return n
}

// The size of all of Ack.held, with its tag and length.
func (self *heldMessages) fieldByteCount() int {
	return protoSizeTag(19) + protowire.SizeBytes(self.byteCount())
}

func (self *heldMessages) append(b []byte) []byte {
	if self.receiver != 0 {
		b = protowire.AppendTag(b, 1, protowire.Fixed32Type)
		b = protowire.AppendFixed32(b, self.receiver)
	}
	if self.order != 0 {
		b = protoAppendTag(b, 2, protoWireVarint)
		b = protoAppendVarint(b, self.order)
	}
	if self.arrivalSet {
		b = protoAppendTag(b, 3, protoWireVarint)
		b = protoAppendVarint(b, self.arrival)
	}
	if 0 < len(self.ranges) {
		b = protoAppendTag(b, 4, protoWireBytes)
		b = protowire.AppendBytes(b, self.ranges)
	}
	if self.more {
		b = protoAppendTag(b, 5, protoWireVarint)
		b = append(b, 1)
	}
	return b
}

// Where Ack.held is decoded, for an acknowledgement that is read before the next one comes.
type decodedHeldMessages struct {
	message protocol.HeldMessages
	arrival uint64
}

// Reads Ack.held. The ranges stay in b. A negative length means that the acknowledgement is
// malformed.
func (self *decodedHeldMessages) consume(typ protowire.Type, b []byte) int {
	body, length := protowire.ConsumeBytes(b)
	if typ != protowire.BytesType || length < 0 {
		return -1
	}
	self.message = protocol.HeldMessages{}
	for 0 < len(body) {
		number, typ, n := protowire.ConsumeTag(body)
		if n < 0 || protowire.MaxValidNumber < number {
			return -1
		}
		body = body[n:]
		value := uint64(0)
		switch {
		case number == 1 && typ == protowire.Fixed32Type:
			self.message.Receiver, n = protowire.ConsumeFixed32(body)
		case number == 2 && typ == protowire.VarintType:
			self.message.Order, n = protowire.ConsumeVarint(body)
		case number == 3 && typ == protowire.VarintType:
			self.arrival, n = protowire.ConsumeVarint(body)
			self.message.Arrival = &self.arrival
		case number == 4 && typ == protowire.BytesType:
			self.message.Ranges, n = protowire.ConsumeBytes(body)
		case number == 5 && typ == protowire.VarintType:
			value, n = protowire.ConsumeVarint(body)
			self.message.More = value != 0
		default:
			n = protowire.ConsumeFieldValue(number, typ, body)
		}
		if n < 0 {
			return -1
		}
		body = body[n:]
	}
	return length
}

// What a window keeps for grouped acknowledgements. The sender has receiver and order of the
// newest one, and held.
type ackGroup struct {
	// The sender reads them: a Pack of this sequence said so.
	on bool
	// Who counts, and the last count (Ack.held).
	receiver uint32
	order    uint64
	// All that is acknowledged above the head. At the sender these are the messages that are
	// marked (sendItem.selectiveAcked).
	held sequenceRanges
	// The message that came last to each range held, the newest at the end. They are for an
	// acknowledgement that has no room for all ranges.
	recent []uint64
	// The message that came last above the head: one held, with its tag, or one that was
	// turned away. It is named once.
	newest sequenceAck
	// The last one held. It gives the acknowledgement its message before there is a head.
	heldMessageId Id
	// The next response is due, also without a new head.
	pending bool
	// The receiver's last acknowledgement: its encoded ranges, and the arrivals that it chose
	// them by if not all had room.
	ranges []byte
	chosen []uint64
}

func (self *ackGroup) retainedByteCount() ByteCount {
	return ByteCount(cap(self.held))*ByteCount(unsafe.Sizeof(sequenceRange{})) +
		ByteCount(cap(self.recent)+cap(self.chosen))*ByteCount(unsafe.Sizeof(uint64(0))) + ByteCount(cap(self.ranges))
}

// The sender of this sequence reads grouped acknowledgements.
func (self *sequenceAckWindow) groupAcks() {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	self.group.on = true
}

// A message above the head found no room, or is kept without a promise. It has no answer of
// its own. The answers to what came before may be lost, and then its sender writes that
// again although it arrived. So it hears what did, and that this one came. An answer that is
// due already says all of that. One that wants no acknowledgement has the number 0. Any
// goroutine may call it.
func (self *sequenceAckWindow) turnedAway(sequenceNumber uint64, unwrapped bool, transportType TransportType) {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	if self.group.on && !self.group.pending && self.hasHeadAck && self.headAck.sequenceNumber < sequenceNumber {
		self.group.answerWithLock(sequenceAck{arrival: sequenceNumber, arrivalSet: true, unwrapped: unwrapped && !self.sealed, transportType: transportType})
		self.Wake()
	}
}

// The receiver let go of a message after it had acknowledged it, or its sender doubts that it
// is there (reopen).
func (self *sequenceAckWindow) letGo(sequenceNumber uint64) {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	self.group.held = self.group.held.remove(sequenceNumber)
}

// Adds a message held above the head, for a sender that reads grouped acknowledgements.
func (self *sequenceAckWindow) holdWithLock(ack sequenceAck) {
	if !self.group.on || !ack.selective || ack.deliveredImmediately || self.sealed && ack.unwrapped ||
		self.hasHeadAck && ack.sequenceNumber <= self.headAck.sequenceNumber {
		return
	}
	self.group.held = self.group.held.add(ack.sequenceNumber)
	self.group.noteRecent(ack.sequenceNumber)
	self.group.heldMessageId = ack.messageId
	ack.arrival, ack.arrivalSet = ack.sequenceNumber, true
	self.group.answerWithLock(ack)
}

// The last arrival of each range, in the order that they came. An earlier one of its range goes.
func (self *ackGroup) noteRecent(number uint64) {
	index, _ := self.held.find(number)
	for at, earlier := range slices.Backward(self.recent) {
		if self.held[index].compare(earlier) == 0 {
			self.recent = slices.Delete(self.recent, at, at+1)
			break
		}
	}
	if len(self.recent) == 2*heldRecentCount {
		self.recent = slices.Delete(self.recent, 0, heldRecentCount)
	}
	self.recent = append(self.recent, number)
}

// Encodes the ranges that an acknowledgement names: all, or if it has no room for them those
// that a message came to last. The sender has heard of the others, and keeps that. A copy of a
// held message counts as new, because its sender has not heard of it.
func (self *ackGroup) encodeRanges() (more bool) {
	self.ranges = self.ranges[:0]
	from := uint64(0)
	if len(self.held) <= heldRecentCount && self.held.byteCount() <= heldRangesMaxByteCount {
		for _, one := range self.held {
			self.ranges = one.append(self.ranges, from)
			from = one.last + 1
		}
		return false
	}
	for count := min(len(self.recent), heldRecentCount); ; {
		self.chosen = append(self.chosen[:0], self.recent[len(self.recent)-count:]...)
		slices.Sort(self.chosen)
		self.ranges, from = self.ranges[:0], 0
		newest := self.chosen
		for _, one := range self.held {
			for 0 < len(newest) && newest[0] < one.first {
				newest = newest[1:]
			}
			if 0 < len(newest) && newest[0] <= one.last {
				self.ranges = one.append(self.ranges, from)
				from = one.last + 1
			}
		}
		if len(self.ranges) <= heldRangesMaxByteCount {
			return true
		}
		// fewer have wider gaps between them, which can take more bytes each
		count = count * heldRangesMaxByteCount / len(self.ranges)
	}
}

// The next response answers this message, over its connection and as readable as it came.
func (self *ackGroup) answerWithLock(ack sequenceAck) {
	// nothing was delivered when it said so, whatever was since
	ack.nothingDelivered = ack.nothingDelivered || self.pending && self.newest.nothingDelivered
	self.newest = ack
	self.pending = true
}

// Takes the one grouped acknowledgement of a response. Its tag is that of one message: the
// new head's, or if there is none that of the message that came last.
func (self *sequenceAckWindow) takeGroupedWithLock(newHead bool) sequenceAck {
	group := &self.group
	ack := self.headAck
	if !newHead {
		if !self.hasHeadAck {
			ack = sequenceAck{messageId: group.heldMessageId, selective: true, compactContractRecoverySupported: true}
		}
		ack.tag, ack.receivedAtNanos = group.newest.tag, group.newest.receivedAtNanos
		ack.connectedRaceReset, ack.connectedRaceResetPredecessors = 0, nil
		ack.arrival, ack.arrivalSet = group.newest.arrival, group.newest.arrivalSet
		ack.unwrapped, ack.transportType = group.newest.unwrapped, group.newest.transportType
	}
	ack.nothingDelivered = group.pending && group.newest.nothingDelivered
	ack.grouped = true
	group.pending = false
	return ack
}

// The receipts go sealed from now on. What is held came in plaintext, and has receipts of its
// own (takeResponse). Its sender writes again what neither names.
func (self *ackGroup) sealWithLock() {
	self.held, self.recent = self.held[:0], self.recent[:0]
	self.newest, self.heldMessageId, self.pending = sequenceAck{}, Id{}, false
}

// Whether a grouped acknowledgement answers the message that came last, not a new head.
func (self *sequenceAck) answersNewest() bool {
	return self.selective || self.arrivalSet
}

// What the acknowledgement says beyond its own message, as of now. The head can have moved on
// since it was taken: what lies between is named, or its sender would take it for gone. Without
// a head its number is 0, and message 0 is never held. The ranges are good until the next one.
func (self *sequenceAckWindow) heldMessages(ack sequenceAck) heldMessages {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	group := &self.group
	self.dropThroughWithLock(ack.sequenceNumber)
	more := group.encodeRanges()
	self.countAcksWithLock()
	group.order++
	return heldMessages{receiver: group.receiver, order: group.order, arrival: ack.arrival, arrivalSet: ack.arrivalSet,
		ranges: group.ranges, more: more}
}

func (self *sequenceAckWindow) dropCoveredWithLock() {
	if self.hasHeadAck {
		self.dropThroughWithLock(self.headAck.sequenceNumber)
	}
}

func (self *sequenceAckWindow) dropThroughWithLock(sequenceNumber uint64) {
	self.group.held = self.group.held.removeThrough(sequenceNumber)
	if len(self.group.held) == 0 {
		self.group.recent = self.group.recent[:0]
	}
}

// Whether an acknowledgement is the newest of its receiver, so that its held part counts. An
// older one can name a message that the receiver let go of since. The first of another
// receiver is new, and one that comes late from the receiver before it is corrected by the
// next. follows: none is missing between this one and the last.
func (self *sequenceAckWindow) newestHeld(ack receiveAckMessage) (newest bool, follows bool) {
	if !ack.grouped() {
		return false, false
	}
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	group := &self.group
	if ack.held.Receiver == group.receiver && ack.held.Order <= group.order {
		return false, false
	}
	follows = ack.held.Receiver == group.receiver && ack.held.Order == group.order+1
	group.receiver, group.order = ack.held.Receiver, ack.held.Order
	return true, follows
}

// The next numbers that an acknowledgement names, and that are not marked. What the head
// covers is no news.
func (self *sequenceAckWindow) nextNews(named *heldRangeReader) (news sequenceRange, ok bool) {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	if self.hasHeadAck {
		named.skipThrough(self.headAck.sequenceNumber)
	}
	marked := self.group.held
	index, _ := marked.find(named.first)
	for named.ok {
		for index < len(marked) && marked[index].last < named.first {
			index++
		}
		news = named.sequenceRange
		if index < len(marked) && marked[index].first <= news.last {
			if marked[index].first <= news.first {
				named.skipThrough(marked[index].last)
				continue
			}
			news.last = marked[index].first - 1
		}
		named.skipThrough(news.last)
		return news, true
	}
	return sequenceRange{}, false
}

// Calls gone with each number that is marked, and that an acknowledgement lacks. An incomplete
// one lacks nothing. gone runs under ackLock and changes nothing here.
func (self *sequenceAckWindow) lackedBy(held *protocol.HeldMessages, gone func(number uint64)) {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	self.dropCoveredWithLock()
	if held.More {
		return
	}
	named := readHeldRanges(held.Ranges)
	for _, one := range self.group.held {
		for number := one.first; number <= one.last; number++ {
			for named.ok && named.last < number {
				named.read()
			}
			if named.ok && named.first <= number {
				// all through its end is there
				number = named.last
			} else {
				gone(number)
			}
		}
	}
}

// The sender has an acknowledgement of this message, which it still keeps.
func (self *sequenceAckWindow) hold(sequenceNumber uint64) {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	self.dropCoveredWithLock()
	self.group.held = self.group.held.add(sequenceNumber)
	self.countAcksWithLock()
}

func (self *receiveAckMessage) grouped() bool {
	return self.held != nil
}

// The acknowledgement as that of one message. The tag and the delay of a grouped one belong to
// the message that it answers. Another one has its own tag, if any, and an unknown delay: none
// is taken off its round trip, which can be too long by a turn but never too short. Without a
// tag nothing is said about its time.
func (self receiveAckMessage) of(messageId Id, sequenceNumber uint64, selective bool, own sequenceTag) (ack receiveAckMessage, receiverTiming bool) {
	ack = self
	ack.messageId, ack.selective = messageId, selective
	if !self.grouped() || heldAnswers(self.held, sequenceNumber, selective) {
		return ack, ack.receiverAckDelaySet
	}
	ack.tag, ack.receiverAckDelayMicros = own, 0
	ack.receiverAckDelaySet = ack.receiverAckDelaySet && own.set
	return ack, true
}

// Applies what the receiver holds. Each message that it names and that is not marked becomes an
// ordinary acknowledgement of that message, with a round trip of its own if it follows the
// last one: after one that is missing, it can have arrived long ago. Naming it again does
// nothing.
func (self *SendSequence) acceptHeld(ackWindow *sequenceAckWindow, ack receiveAckMessage, follows bool) {
	// Ack.nothing_delivered is to be read also where the receiver before this one held
	// the same message
	number, lost := uint64(0), false
	if ack.selective && ack.nothingDelivered {
		number, lost = self.retainedAckSequenceNumber(ack.messageId)
	}
	named := readHeldRanges(ack.held.Ranges)
	for news, ok := ackWindow.nextNews(&named); ok; news, ok = ackWindow.nextNews(&named) {
		for one, ok := self.holdNext(ackWindow, news); ok; one, ok = self.holdNext(ackWindow, news) {
			news.first = one.sequenceNumber + 1
			if !follows {
				one.tag = sequenceTag{}
			}
			oneAck, receiverTiming := ack.of(one.messageId, one.sequenceNumber, true, one.tag)
			oneAck.connectedRaceReset, oneAck.details, oneAck.held = 0, nil, nil
			self.acceptDeliveryAck(ackWindow, oneAck, one.sequenceNumber, receiverTiming, !ack.held.More)
			lost = lost && one.sequenceNumber != number
		}
	}
	if lost {
		ack.tag, ack.connectedRaceReset, ack.details = sequenceTag{}, 0, nil
		update := self.sequenceAckOf(ack, number, true)
		update.grouped = !ack.held.More
		ackWindow.Update(update)
	}
}

// The message is held there and needs no copy, until an acknowledgement lacks it. One that was
// delivered ahead of its order has a receipt of its own, and none names it. So has one that
// came in plaintext where receipts come sealed: it is lacked only once one named it (holdNext).
func (self *SendSequence) mark(item *sendItem) {
	item.selectiveAcked = true
	ownReceipt := item.deliverImmediately ||
		item.readable && self.session != nil && self.session.receiptsSealed.Load()
	if self.ackWindow != nil && !ownReceipt {
		self.ackWindow.hold(item.sequenceNumber)
	}
}

// The message is due like one that has no answer. The next acknowledgement that names it is
// news, though the last one named it too.
func (self *SendSequence) reopen(item *sendItem) {
	item.selectiveAcked = false
	if self.ackWindow != nil {
		self.ackWindow.letGo(item.sequenceNumber)
	}
}

// A message kept here, with the tag of its last writing.
type heldAnswer struct {
	messageId      Id
	sequenceNumber uint64
	tag            sequenceTag
}

// Marks the first message kept here with one of these numbers. However long the range is, it
// looks only at what is kept.
func (self *SendSequence) holdNext(ackWindow *sequenceAckWindow, numbers sequenceRange) (one heldAnswer, ok bool) {
	queue := self.resendQueue
	queue.stateLock.Lock()
	defer queue.stateLock.Unlock()
	index, _ := slices.BinarySearchFunc(self.sendItems, numbers.first, func(item *sendItem, number uint64) int {
		return cmp.Compare(item.sequenceNumber, number)
	})
	for ; index < len(self.sendItems) && self.sendItems[index].sequenceNumber <= numbers.last; index++ {
		number := self.sendItems[index].sequenceNumber
		if item := queue.sequenceNumberItems[number]; item != nil {
			one = heldAnswer{item.messageId, number, sequenceTag{sendTime: uint64(item.sendTime.UnixMilli()), set: true}}
		} else if self.detachedAck.active && self.detachedAck.sequenceNumber == number {
			// it is out of the queue for a moment, while Run chooses it
			one = heldAnswer{messageId: self.detachedAck.messageId, sequenceNumber: number}
		} else {
			// it is about to come, or to go
			continue
		}
		ackWindow.hold(number)
		return one, true
	}
	return heldAnswer{}, false
}

// Takes the messages through this number out of the list of what is kept.
func (self *SendSequence) takeCoveredSendItems(sequenceNumber uint64) (covered []*sendItem) {
	self.resendQueue.stateLock.Lock()
	defer self.resendQueue.stateLock.Unlock()
	count := 0
	for count < len(self.sendItems) && self.sendItems[count].sequenceNumber <= sequenceNumber {
		count++
	}
	covered, self.sendItems = self.sendItems[:count], self.sendItems[count:]
	return covered
}

// Takes a message that leaves before those below it out of the list of what is kept. Its mark
// goes too, so that there are never more marks than messages. The caller holds
// resendQueue.stateLock.
func (self *SendSequence) dropSendItemWithLock(index int) {
	if self.ackWindow != nil {
		self.ackWindow.letGo(self.sendItems[index].sequenceNumber)
	}
	self.sendItems = slices.Delete(self.sendItems, index, index+1)
}

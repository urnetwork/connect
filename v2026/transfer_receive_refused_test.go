// A receiver whose memory ran low asks for the messages it refused as soon as it
// has room again. The signed public H1 sender and iOS-shaped receiver of the root
// cut head tests: the test forwards every wire frame itself, so each ask is seen
// on the wire, and every transition is a synctest wait boundary. Time passes only
// where a test says so.
package connect

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

type receiveRefusedFixture struct {
	*receiveRootCutFixture
	filler      *TransferMemoryBudget
	filledBytes ByteCount
	// from the receiver to the sender and back, for its own packets
	roundTrip time.Duration
	// what the root's other small work counts, before any message was refused
	countedBytes ByteCount
}

// The sender has answered a packet of the receiver, and with sign shown that it
// may be asked for a message.
func newReceiveRefusedFixture(t *testing.T, sign bool) *receiveRefusedFixture {
	t.Helper()
	self := &receiveRefusedFixture{receiveRootCutFixture: newReceiveRootCutFixture(t), roundTrip: 100 * time.Millisecond}
	self.filler = NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, self.root)
	t.Cleanup(func() { self.fillTo(0) })
	synctest.Wait()
	// a window alone is no sign
	self.sender.settings.ReceiveBufferSettings.AdvertiseReceiveWindow = true
	self.answer(sign)
	self.pump()
	self.countedBytes = self.counted()
	if peer := self.receiveSequence().refusedPeer(); peer == nil || !peer.answered.Load() || peer.askable.Load() != sign {
		t.Fatalf("premise: the receiver knows its sender as %+v", peer)
	}
	return self
}

// The small work the root counts, without the message being read, and the indexes
// of what the receiver holds and of the acknowledgements it has yet to write.
func (self *receiveRefusedFixture) counted() ByteCount {
	sequence := self.receiveSequence()
	sequence.ackWindow.ackLock.Lock()
	defer sequence.ackWindow.ackLock.Unlock()
	sequence.receiveQueue.stateLock.Lock()
	defer sequence.receiveQueue.stateLock.Unlock()
	return self.root.CountedByteCount() - self.receiver.receiveDecodeCountedByteCount -
		sequence.ackWindow.countedByteCount - sequence.receiveQueue.indexByteCount
}

// One packet of the receiver's application, and its acknowledgement by the
// sender a round trip later. With sign a TCP acknowledgement, which a sender may
// deliver ahead of its order and says so; without one it carries data.
func (self *receiveRefusedFixture) answer(sign bool) {
	self.t.Helper()
	payload, options := bytes.Repeat([]byte{0x59}, 12), []any{TransferKey{LogicalLane: 1}}
	if sign {
		payload, options = nil, append(options, NoBudget(), DeliverImmediately())
	}
	packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, 1, payload)
	frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true, MessageBytes: MessagePoolCopy(packet)}
	acked := false
	if !self.receiver.SendMultiWithTimeout([]*protocol.Frame{frame}, self.sender.ClientId(), func(err error) {
		acked = err == nil
	}, time.Second, options...) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatal("the receiver's answer was refused")
	}
	for range cap(self.senderIn) {
		synctest.Wait()
		if acked {
			return
		}
		if len(self.receiverOut) != 0 {
			self.pass(self.roundTrip)
		}
		for len(self.receiverOut) != 0 {
			self.forward(self.take(self.receiverOut), self.senderIn)
		}
		for len(self.senderOut) != 0 {
			wire := self.take(self.senderOut)
			if wire.ack != nil {
				self.forward(wire, self.receiverIn)
			}
		}
	}
	self.t.Fatal("the receiver's answer was not acknowledged")
}

// What the receiver takes for the time from an ask to its copy.
func (self *receiveRefusedFixture) wait() time.Duration {
	return time.Duration(self.receiveSequence().refusedPeer().roundTripNanos.Load())
}

// Another owner of the root takes all but freeByteCount of it.
func (self *receiveRefusedFixture) fillTo(byteCount ByteCount) {
	self.t.Helper()
	if byteCount < self.filledBytes {
		self.filler.Release(self.filledBytes - byteCount)
	} else if self.filledBytes < byteCount && !self.filler.TryReserve(byteCount-self.filledBytes) {
		self.t.Fatal("premise: the root refused the other owner")
	}
	self.filledBytes = byteCount
	synctest.Wait()
}

// A message of another sender is missing too, so that the receiver asks even
// while there is room for a few messages only.
func (self *receiveRefusedFixture) missAnothers() {
	self.t.Helper()
	other := newReceiveSequence(self.ctx, self.receiver, SourceId(self.sender.ClientId()), NewId(), TransferKey{LogicalLane: 1}, self.receiver.receiveBuffer.receiveBufferSettings)
	self.t.Cleanup(func() {
		other.closeRefused()
		other.Close()
	})
	other.noteRefused(NewId(), 1, kib(4), true)
	if other.refused.Load() == nil {
		self.t.Fatal("premise: the other sender's message is not remembered")
	}
}

func (self *receiveRefusedFixture) leave(freeByteCount ByteCount) {
	self.t.Helper()
	self.fillTo(receiveRootCutByteCount - freeByteCount)
}

// The copies asked for come and are refused, whatever room there is.
func (self *receiveRefusedFixture) refuseCopies(messages []*windowRoundFrame, cost ByteCount) {
	for _, message := range messages {
		self.receiveSequence().noteRefused(RequireIdFromBytes(message.pack.MessageId), message.pack.SequenceNumber, cost, true)
	}
	synctest.Wait()
}

// Sends count messages and lets each arrive at a full root, in the given order.
func (self *receiveRefusedFixture) refuse(count int, order func([]*windowRoundFrame)) (messages []*windowRoundFrame, cost ByteCount) {
	self.t.Helper()
	for slot := 1; slot <= count; slot++ {
		messages = append(messages, self.send(slot, 8))
	}
	cost = self.cost(messages[0])
	self.leave(0)
	refusals := self.refusals()
	arrivals := slices.Clone(messages)
	if order != nil {
		order(arrivals)
	}
	for _, message := range arrivals {
		self.forward(message, self.receiverIn)
	}
	if refused := int(self.refusals() - refusals); refused != count {
		self.t.Fatalf("premise: the full root refused %d of %d messages", refused, count)
	}
	return messages, cost
}

// As refuse, with the next message in order lost on its way.
func (self *receiveRefusedFixture) refuseAboveALostOne(count int) (messages []*windowRoundFrame, cost ByteCount) {
	self.t.Helper()
	self.drop(self.send(1+count, 8))
	return self.refuse(count, nil)
}

const receiveRefusedCost = ByteCount(4 * 1024)

// Two senders, each with messageCount messages refused, from number first on.
func (self *receiveRefusedFixture) refusedSequences(first uint64, messageCount int) (sequences []*ReceiveSequence, ids [][]Id) {
	for range 2 {
		sequence := newReceiveSequence(self.ctx, self.receiver, SourceId(self.sender.ClientId()), NewId(), TransferKey{LogicalLane: 1}, self.receiver.receiveBuffer.receiveBufferSettings)
		sequences, ids = append(sequences, sequence), append(ids, nil)
		for index := range messageCount {
			id := NewId()
			ids[len(ids)-1] = append(ids[len(ids)-1], id)
			sequence.noteRefused(id, first+uint64(index), receiveRefusedCost, true)
		}
	}
	return
}

// The asks written so far, by sequence number, each checked against its message.
// Every other acknowledgement goes on to the sender.
func (self *receiveRefusedFixture) asks(messages []*windowRoundFrame) (numbers []uint64, asks []*windowRoundFrame) {
	self.t.Helper()
	synctest.Wait()
	for len(self.receiverOut) != 0 {
		wire := self.take(self.receiverOut)
		if wire.ack == nil || !wire.ack.GetSelective() || len(wire.ack.EvictedSequenceNumbers) != 1 {
			self.forward(wire, self.senderIn)
			continue
		}
		number := wire.ack.EvictedSequenceNumbers[0]
		index := slices.IndexFunc(messages, func(message *windowRoundFrame) bool { return message.pack.SequenceNumber == number })
		if index < 0 || !bytes.Equal(messages[index].pack.MessageId, wire.ack.MessageId) {
			self.t.Fatalf("the ask for %d names another message", number)
		}
		numbers, asks = append(numbers, number), append(asks, wire)
	}
	return numbers, asks
}

// Lets time pass, whatever the sender's own timers write meanwhile.
func (self *receiveRefusedFixture) pass(duration time.Duration) {
	self.t.Helper()
	<-time.After(duration)
	synctest.Wait()
}

func (self *receiveRefusedFixture) numbers(messages []*windowRoundFrame) (numbers []uint64) {
	for _, message := range messages {
		numbers = append(numbers, message.pack.SequenceNumber)
	}
	return numbers
}

// The memory the list takes is all given back.
func (self *receiveRefusedFixture) requireForgotten() {
	self.t.Helper()
	synctest.Wait()
	lists := &self.root.refusedMessages
	lists.stateLock.Lock()
	defer lists.stateLock.Unlock()
	if counted := self.counted() - self.countedBytes; counted != 0 || lists.totalCount != 0 || len(lists.lists) != 0 {
		self.t.Fatalf("the receiver still remembers refused messages: %d lists, %d messages, %d bytes", len(lists.lists), lists.totalCount, counted)
	}
}

func testReceiveRefused(t *testing.T, run func(*receiveRefusedFixture)) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		run(newReceiveRefusedFixture(t, true))
	})
}

// Six messages of a download arrive while other owners fill the device's memory,
// and are refused. The memory comes back. Before the fix the download stood still
// until the sender's own timers sent each message again, one after the other; now
// the receiver asks for them and has them all in one round trip.
func TestReceiveRefusedMessagesArriveOnceThereIsRoom(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, _ := f.refuse(6, nil)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); len(numbers) != 0 {
			t.Fatalf("a receiver without room asked for %v", numbers)
		}
		f.leave(receiveRootCutByteCount)
		resent := f.sender.SendRecoveryStats().SendEvictionResendCount
		f.pass(refusedAskLookInterval)
		numbers, asks := f.asks(messages)
		if !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("with room again the receiver asked for %v", numbers)
		}
		at := time.Now()
		for _, ask := range asks {
			f.forward(ask, f.senderIn)
		}
		if count := f.sender.SendRecoveryStats().SendEvictionResendCount - resent; count != uint64(len(asks)) || time.Now() != at {
			t.Fatalf("the sender sent %d of %d messages again at once", count, len(asks))
		}
		f.pump()
		if f.deliveredCount != 1+8*len(messages) || f.ackedCount != 1+len(messages) {
			t.Fatalf("%d packets delivered, %d messages acknowledged", f.deliveredCount, f.ackedCount)
		}
		f.pass(refusedAskLookInterval)
		f.requireForgotten()
	})
}

// A page on a phone stood still: a message was lost, the ones behind it and other
// owners filled the memory, and for seconds the rest was refused. With room again,
// each missing message waited for a timer of its sender's that had grown to
// seconds. Now the page goes on, though the link still loses messages.
func TestReceiveRefusedPageGoesOnOnceThereIsRoom(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const messageCount, heldCount, lostEvery = 60, 20, 29
		const full, most = 13 * time.Second, 2 * time.Second
		type carried struct {
			wire *windowRoundFrame
			to   Route
			at   time.Time
		}
		link, writeCount := []carried{}, 0
		put := func(wire *windowRoundFrame, to Route) {
			if wire.pack != nil {
				writeCount++
				if writeCount%lostEvery == 1 {
					f.drop(wire)
					return
				}
			}
			link = append(link, carried{wire: wire, to: to, at: time.Now().Add(f.roundTrip / 2)})
		}
		carry := func() {
			f.pass(10 * time.Millisecond)
			for len(link) != 0 && !time.Now().Before(link[0].at) {
				f.forward(link[0].wire, link[0].to)
				link = link[1:]
			}
			for len(f.senderOut) != 0 {
				put(f.take(f.senderOut), f.receiverIn)
			}
			for len(f.receiverOut) != 0 {
				put(f.take(f.receiverOut), f.senderIn)
			}
		}

		refusals := f.refusals()
		for slot := 1; slot <= messageCount; slot++ {
			message := f.send(slot, 1)
			if slot == 1 {
				f.leave(heldCount * f.cost(message))
			}
			put(message, f.receiverIn)
		}
		for started := time.Now(); time.Since(started) < full; {
			carry()
			if refusals < f.refusals() {
				// the others take what becomes free
				f.fillTo(f.filledBytes + max(0, f.root.Available()))
			}
		}
		if int(f.refusals()-refusals) < messageCount/2 || messageCount/2 < f.deliveredCount {
			t.Fatalf("premise: %d messages refused, %d delivered", f.refusals()-refusals, f.deliveredCount)
		}
		f.fillTo(0)
		delivered, moved, still := f.deliveredCount, time.Now(), time.Duration(0)
		for f.ackedCount < 1+messageCount {
			carry()
			still = max(still, time.Since(moved))
			if f.deliveredCount != delivered || f.deliveredCount == 1+messageCount {
				delivered, moved = f.deliveredCount, time.Now()
			}
			if most < still {
				t.Fatalf("with room again the page stood still for %s, with %d of %d messages", still, delivered-1, messageCount)
			}
		}
	})
}

// Twelve messages arrive last first and are refused, and there is room for one. The
// receiver asks for all of them, the next one in order first: each is delivered as it
// comes, and leaves its room to the one after it. So all are there a round trip
// later, and none is refused again.
func TestReceiveRefusedRunGoesThroughTheRoomOfOne(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const messageCount = 12
		messages, cost := f.refuse(messageCount, slices.Reverse[[]*windowRoundFrame])
		f.leave(cost + 1024)
		f.pass(refusedAskLookInterval)
		numbers, asks := f.asks(messages)
		if !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("with room for one message the receiver asked for %v", numbers)
		}
		deliveredCount, refusals := f.deliveredCount, f.refusals()
		for _, ask := range asks {
			f.forward(ask, f.senderIn)
		}
		for len(f.senderOut) != 0 {
			f.forward(f.take(f.senderOut), f.receiverIn)
		}
		if delivered, refused := f.deliveredCount-deliveredCount, f.refusals()-refusals; delivered != messageCount*8 || refused != 0 {
			t.Fatalf("%d packets of %d messages were delivered, %d copies were refused", delivered, messageCount, refused)
		}
	})
}

// The next message is lost on its way, so those above it stay until it comes. There
// is room for it and ten more: the receiver asks for ten, not for all sixteen, which
// would only be refused again.
func TestReceiveRefusedMessagesAreAskedForAsRoomAllows(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const roomCount = 10
		messages, cost := f.refuseAboveALostOne(16)
		f.leave((1 + roomCount) * (cost + 1024))
		asked := []uint64{}
		for range 8 {
			f.pass(f.wait())
			numbers, _ := f.asks(messages)
			asked = append(asked, numbers...)
		}
		slices.Sort(asked)
		if want := f.numbers(messages[:roomCount]); !slices.Equal(slices.Compact(asked), want) {
			t.Fatalf("with room for %d messages the receiver asked for %v, not %v", roomCount, asked, want)
		}
	})
}

// The next message is lost on its way. Room for four of twelve messages above it is
// soon gone again. While no other sender's messages are missing, the receiver leaves
// these to their sender's timers, and asks once there is room for more.
func TestReceiveRefusedLoneSenderIsNotAskedForAFewMessages(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, cost := f.refuseAboveALostOne(12)
		f.leave((1 + 4) * (cost + 1024))
		for range 10 {
			f.pass(refusedAskLookInterval)
			if numbers, _ := f.asks(messages); len(numbers) != 0 {
				t.Fatalf("with room for four messages the receiver asked for %v", numbers)
			}
		}
		f.leave(receiveRootCutByteCount)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("with room for all the receiver asked for %v", numbers)
		}
	})
}

// The next message is lost on its way. Eight messages above it were asked for, and
// their copies find the memory full. An ask starts their sender's timer again, so
// they are asked for again as soon as a few of them fit, four and then the other
// four. Those never asked for are left to it. Otherwise a download could end up to
// 36 s later than without the first ask.
func TestReceiveRefusedMessagesAskedForAreAskedForAgainWhileAFewFit(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const askedCount, fewCount = 8, 4
		messages, cost := f.refuseAboveALostOne(2 * askedCount)
		// Room for the lost one and count more, beside what the receiver has. Once it
		// holds a message above a lost one, it also keeps some for that one's
		// contract. The ask does not count this: without it here, the last copy asked
		// for would be refused.
		contractByteCount := f.receiver.receiveBuffer.receiveBufferSettings.ReceiveHeadContractRepairByteCount
		leave := func(count int) {
			f.leave(f.root.UsedByteCount() - f.filledBytes + contractByteCount + ByteCount(1+count)*((cost+1023)/1024*1024))
		}
		leave(askedCount)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages[:askedCount])) {
			t.Fatalf("premise: with room for %d messages the receiver asked for %v", askedCount, numbers)
		}
		f.leave(0)
		f.pass(f.wait())
		f.refuseCopies(messages[:askedCount], cost)
		for first := 0; first < askedCount; first += fewCount {
			few := messages[first : first+fewCount]
			leave(fewCount)
			f.pass(f.wait() + refusedAskLookInterval)
			numbers, asks := f.asks(messages)
			if !slices.Equal(numbers, f.numbers(few)) {
				t.Fatalf("with room for %d messages the receiver asked for %v, not again for %v", fewCount, numbers, f.numbers(few))
			}
			for len(f.senderOut) != 0 {
				f.drop(f.take(f.senderOut))
			}
			for _, ask := range asks {
				f.forward(ask, f.senderIn)
			}
			for len(f.senderOut) != 0 {
				f.forward(f.take(f.senderOut), f.receiverIn)
			}
		}
		if held := f.receiveSequence().receiveQueue.Len(); held != askedCount {
			t.Fatalf("%d of the %d messages asked for are held", held, askedCount)
		}
		leave(fewCount)
		for range 10 {
			f.pass(refusedAskLookInterval)
			if numbers, _ := f.asks(messages); len(numbers) != 0 {
				t.Fatalf("with room for %d messages the receiver asked for %v", fewCount, numbers)
			}
		}
	})
}

// Every other message is lost on its way, and the ones between are refused. There
// is room for ten. The lost ones come as well and need half of it, so the receiver
// asks for five.
func TestReceiveRefusedMessagesBetweenLostOnesLeaveThemRoom(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const roomCount = 10
		refused := []*windowRoundFrame{}
		for slot := 1; slot <= 2*roomCount; slot++ {
			message := f.send(slot, 1)
			if slot%2 == 1 {
				f.drop(message)
			} else {
				refused = append(refused, message)
			}
		}
		cost, refusals := f.cost(refused[0]), f.refusals()
		f.leave(0)
		for _, message := range refused {
			f.forward(message, f.receiverIn)
		}
		if count := f.refusals() - refusals; count != roomCount {
			t.Fatalf("premise: %d messages refused", count)
		}
		// a list keeps sizes rounded up to 1 KiB
		f.leave(roomCount*((cost+1023)/1024*1024) + 512)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(refused); !slices.Equal(numbers, f.numbers(refused[:roomCount/2])) {
			t.Fatalf("with room for ten messages the receiver asked for %v", numbers)
		}
	})
}

// Only the memory kept for the next message in order is free. It takes the messages
// directly above that one as well, one after the other, so the receiver asks for all.
func TestReceiveRefusedMessagesAboveTheNextOneUseItsRoom(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages := []*windowRoundFrame{}
		for slot := 1; slot <= 16; slot++ {
			messages = append(messages, f.send(slot, 1))
		}
		f.root.SetTotalByteCount(4 * receiveRootCutLeafByteCount)
		for _, budget := range []*TransferMemoryBudget{f.rx, f.head} {
			if !budget.TryReserve(receiveRootCutLeafByteCount) {
				t.Fatal("premise: the share was refused")
			}
		}
		cost, refusals := f.cost(messages[0]), f.refusals()
		for _, message := range messages {
			f.forward(message, f.receiverIn)
		}
		if refused := f.refusals() - refusals; refused != uint64(len(messages)) {
			t.Fatalf("premise: %d messages refused", refused)
		}
		f.head.Release(receiveRootCutLeafByteCount - cost - 1024)
		f.pass(refusedAskLookInterval)
		numbers, asks := f.asks(messages)
		if !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("the receiver asked for %v", numbers)
		}
		deliveredCount := f.deliveredCount
		for _, ask := range asks {
			f.forward(ask, f.senderIn)
		}
		for len(f.senderOut) != 0 {
			f.forward(f.take(f.senderOut), f.receiverIn)
		}
		if delivered := f.deliveredCount - deliveredCount; delivered != len(messages) {
			t.Fatalf("%d of %d messages were delivered", delivered, len(messages))
		}
		f.head.Release(cost + 1024)
		f.rx.Release(receiveRootCutLeafByteCount)
	})
}

// The memory for received messages is full while the device has plenty for other
// work. The receiver looks at the one that refuses its messages, and asks for
// none before that has room.
func TestReceiveRefusedMessagesWaitForRoomToReceive(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		f.missAnothers()
		f.root.SetTotalByteCount(4 * receiveRootCutLeafByteCount)
		for _, budget := range []*TransferMemoryBudget{f.rx, f.head} {
			if !budget.TryReserve(receiveRootCutLeafByteCount) {
				t.Fatal("premise: the share was refused")
			}
		}
		messages := []*windowRoundFrame{}
		for slot := 1; slot <= 6; slot++ {
			messages = append(messages, f.send(slot, 8))
		}
		cost, refusals := f.cost(messages[0]), f.refusals()
		for _, message := range messages {
			f.forward(message, f.receiverIn)
		}
		if refused := f.refusals() - refusals; refused != uint64(len(messages)) || f.root.Available() < 6*cost {
			t.Fatalf("premise: %d messages refused, %d bytes free", refused, f.root.Available())
		}
		for range 100 {
			f.pass(refusedAskLookInterval)
			if numbers, _ := f.asks(messages); len(numbers) != 0 {
				t.Fatalf("without room to receive the receiver asked for %v", numbers)
			}
		}
		f.rx.Release(cost + 1024)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("with room for one message the receiver asked for %v", numbers)
		}
		f.rx.Release(receiveRootCutLeafByteCount - cost - 1024)
		f.head.Release(receiveRootCutLeafByteCount)
	})
}

// The next message in order is lost on its way, and the ones after it are refused.
// The memory kept for the next one is free, but none of the others may use it, so
// the receiver asks for them only once there is room for any message, and for more
// than a few.
func TestReceiveRefusedMessagesAboveALostOneWaitForRoom(t *testing.T) {
	for _, roomCount := range []int{0, 3} {
		testReceiveRefused(t, func(f *receiveRefusedFixture) {
			f.root.SetTotalByteCount(4 * receiveRootCutLeafByteCount)
			if !f.rx.TryReserve(receiveRootCutLeafByteCount) {
				t.Fatal("premise: the share was refused")
			}
			messages := []*windowRoundFrame{}
			for slot := 1; slot <= 12; slot++ {
				messages = append(messages, f.send(slot, 8))
			}
			room := ByteCount(roomCount) * (f.cost(messages[0]) + 1024)
			f.drop(messages[0])
			refused, refusals := messages[1:], f.refusals()
			for _, message := range refused {
				f.forward(message, f.receiverIn)
			}
			if count := f.refusals() - refusals; count != uint64(len(refused)) || f.head.Available() != receiveRootCutLeafByteCount {
				t.Fatalf("premise: %d messages refused, %d bytes free for the next one", count, f.head.Available())
			}
			f.rx.Release(room)
			for range 100 {
				f.pass(refusedAskLookInterval)
				if numbers, _ := f.asks(refused); len(numbers) != 0 {
					t.Fatalf("with room for %d messages beside the next one the receiver asked for %v", roomCount, numbers)
				}
			}
			f.rx.Release(receiveRootCutLeafByteCount - room)
			f.pass(refusedAskLookInterval)
			if numbers, _ := f.asks(refused); !slices.Equal(numbers, f.numbers(refused)) {
				t.Fatalf("with room the receiver asked for %v", numbers)
			}
		})
	}
}

// While an ask is on its way, other messages and copies the sender made by itself
// are refused as well. They are no answer to the ask, and the receiver doesn't
// repeat it: every ask brings a copy, and copies that overtake each other in a
// full memory are all refused.
func TestReceiveRefusedMessageIsAskedForOnceARoundTrip(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, cost := f.refuse(1, nil)
		f.missAnothers()
		f.leave(cost + 1024)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		// the one between is lost
		sequence, number, copied := f.receiveSequence(), messages[0].pack.SequenceNumber+2, NewId()
		for range f.wait() / refusedAskInterval {
			f.pass(refusedAskInterval)
			sequence.noteRefused(NewId(), number+1, kib(16), true)
			sequence.noteRefused(copied, number, kib(16), true)
		}
		if numbers, _ := f.asks(messages); len(numbers) != 0 {
			t.Fatalf("the receiver asked again for %v while its ask was on its way", numbers)
		}
	})
}

// The ask, or the copy it brings, is lost: the receiver asks again once the copy
// is long overdue, and not before.
func TestReceiveRefusedMessageIsAskedForAgainWhenOverdue(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, cost := f.refuse(1, nil)
		f.missAnothers()
		f.leave(cost + 1024)
		f.pass(refusedAskLookInterval)
		next := f.numbers(messages)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, next) {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		f.pass(4*f.wait() - refusedAskLookInterval - refusedAskInterval)
		if numbers, _ := f.asks(messages); len(numbers) != 0 {
			t.Fatalf("the receiver asked for %v before the copy was overdue", numbers)
		}
		f.pass(refusedAskLookInterval + 2*refusedAskInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, next) {
			t.Fatalf("the overdue message was asked for as %v", numbers)
		}
	})
}

// On a slow link the copies come one behind the other, the last long after its
// ask. The receiver waits for them and asks for none twice.
func TestReceiveRefusedCopiesBehindOthersAreNotAskedForAgain(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, _ := f.refuse(4, nil)
		f.leave(receiveRootCutByteCount)
		f.pass(refusedAskLookInterval)
		numbers, asks := f.asks(messages)
		if !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		for _, ask := range asks {
			f.forward(ask, f.senderIn)
		}
		copies := []*windowRoundFrame{}
		for len(copies) < len(messages) {
			copies = append(copies, f.take(f.senderOut))
		}
		for index, wire := range copies {
			f.pass(3 * f.wait())
			if numbers, _ := f.asks(messages); len(numbers) != 0 {
				t.Fatalf("after %d copies the receiver asked again for %v", index, numbers)
			}
			f.forward(wire, f.receiverIn)
		}
		f.pump()
		if f.deliveredCount != 1+8*len(messages) {
			t.Fatalf("%d packets delivered", f.deliveredCount)
		}
	})
}

// A copy the sender wrote by itself arrives right behind the ask for the same
// message. It says nothing about the time an ask takes, and the receiver doesn't
// take the others for overdue.
func TestReceiveRefusedRoundTripIsNotTakenFromACopy(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, _ := f.refuse(3, nil)
		own := f.naturalRetry(messages[0])
		f.leave(receiveRootCutByteCount)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		wait := f.wait()
		f.forward(own, f.receiverIn)
		if f.deliveredCount != 1+8 {
			t.Fatalf("premise: %d packets delivered", f.deliveredCount)
		}
		f.pass(3 * wait)
		if numbers, _ := f.asks(messages); len(numbers) != 0 {
			t.Fatalf("the receiver asked again for %v", numbers)
		}
		if f.wait() != wait || wait < f.roundTrip {
			t.Fatalf("a round trip of %s is taken for %s, before the copy for %s", f.roundTrip, f.wait(), wait)
		}
		// A longer one counts at once, a shorter one bit by bit, and what a link
		// that stood still delivers late is not taken for its round trip.
		for _, answer := range []struct{ took, want time.Duration }{
			{900 * time.Millisecond, 900 * time.Millisecond},
			{100 * time.Millisecond, 800 * time.Millisecond},
			{time.Minute, refusedAskMaxWait},
		} {
			now := time.Now()
			tag := sequenceTag{sendTime: uint64(now.Add(-answer.took).UnixMilli()), set: true}
			f.receiveSequence().refusedPeer().observe(f.receiver, receiveAckMessage{tag: tag}, now)
			if f.wait() != answer.want {
				t.Fatalf("a round trip of %s is taken for %s, want %s", answer.took, f.wait(), answer.want)
			}
		}
	})
}

// Copies asked for that come and are refused halve how many are asked for at
// once, though the room looks the same as before.
func TestReceiveRefusedAskedCopyWithoutRoomSlowsTheAsks(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, cost := f.refuse(8, nil)
		f.leave(8*cost + 8*1024)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		f.pass(f.wait())
		f.refuseCopies(messages, cost)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages[:4])) {
			t.Fatalf("after its copies were refused the receiver asked for %v", numbers)
		}
	})
}

// The receiver asks for 32 messages, and others take most of the room before the
// copies come. From then on it asks for no more than fit into what is left.
func TestReceiveRefusedAsksFallWithTheRoom(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const messageCount, leftCount = 32, 10
		// the next message is lost, so none of the others can be handed on
		f.drop(f.send(1, 1))
		messages := []*windowRoundFrame{}
		for slot := 2; slot <= 1+messageCount; slot++ {
			messages = append(messages, f.send(slot, 1))
		}
		cost := f.cost(messages[0]) + 1024
		f.leave(0)
		for _, message := range messages {
			f.forward(message, f.receiverIn)
		}
		f.leave((1 + messageCount) * cost)
		f.pass(refusedAskLookInterval)
		numbers, _ := f.asks(messages)
		if !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		f.leave((1 + leftCount) * cost)
		f.pass(f.wait())
		f.refuseCopies(messages, cost)
		for until := time.Now().Add(10 * time.Second); time.Now().Before(until); {
			f.pass(refusedAskLookInterval)
			if numbers, _ := f.asks(messages); leftCount < len(numbers) {
				t.Fatalf("with room for %d messages the receiver asked for %d", leftCount, len(numbers))
			} else if len(numbers) != 0 {
				f.pass(f.wait())
				f.refuseCopies(messages, cost)
			}
		}
	})
}

// Two senders' messages were refused, and the next one of each is lost on its way.
// There is room for one sender's. The receiver asks that sender for all, and the
// other for none, until the first ones' copies have come or are long overdue.
func TestReceiveRefusedSendersAreNotAskedForTheSameRoom(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const messageCount = 6
		sequences, ids := f.refusedSequences(1, messageCount)
		requireAsks := func(index int, want int) {
			t.Helper()
			if asks, _ := sequences[index].takeRefusedAsks(make([]refusedMessage, 0, refusedAskMaxCount), time.Now()); len(asks) != want {
				t.Fatalf("the receiver asked for %d messages, want %d", len(asks), want)
			}
		}
		f.leave((1 + messageCount) * receiveRefusedCost)
		requireAsks(0, messageCount)
		requireAsks(1, 0)
		for index, id := range ids[0] {
			sequences[0].noteRefused(id, uint64(1+index), receiveRefusedCost, true)
		}
		requireAsks(1, messageCount)
		// The second sender is silent. The first one's copies found no room, so the
		// receiver goes on with half as many, the lost one among them.
		f.pass(f.wait())
		requireAsks(0, 0)
		f.pass(2 * refusedAskMaxWait)
		requireAsks(0, messageCount/2-1)
		for _, sequence := range sequences {
			sequence.closeRefused()
			sequence.Close()
		}
		f.requireForgotten()
	})
}

// Two senders' messages were refused, from the next one of each on. What was asked
// of the first goes through the room of one message, so there is room for the
// second's as well where two fit. Where only one does, the receiver asks the second
// for the next one alone.
func TestReceiveRefusedRunsOfTwoSendersNeedRoomForTwo(t *testing.T) {
	const messageCount = 6
	for roomCount, want := range map[int]int{1: 1, 2: messageCount} {
		testReceiveRefused(t, func(f *receiveRefusedFixture) {
			sequences, _ := f.refusedSequences(0, messageCount)
			f.leave(ByteCount(roomCount) * receiveRefusedCost)
			for index, want := range []int{messageCount, want} {
				asks, _ := sequences[index].takeRefusedAsks(make([]refusedMessage, 0, refusedAskMaxCount), time.Now())
				if len(asks) != want {
					t.Errorf("with room for %d messages the receiver asked sender %d for %d, want %d", roomCount, 1+index, len(asks), want)
				}
			}
			for _, sequence := range sequences {
				sequence.closeRefused()
				sequence.Close()
			}
			f.requireForgotten()
		})
	}
}

// The next message is refused, and three later ones are taken. The sender learns
// that and repeats the missing one by itself, so the receiver asks for it only
// when that copy does not come.
func TestReceiveRefusedMessageItsSenderRepeatsIsNotAskedFor(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages := []*windowRoundFrame{}
		for slot := 1; slot <= 1+refusedAskRepairCount; slot++ {
			messages = append(messages, f.send(slot, 1))
		}
		f.leave(0)
		f.forward(messages[0], f.receiverIn)
		f.leave(receiveRootCutByteCount)
		for _, message := range messages[1:] {
			f.forward(message, f.receiverIn)
		}
		if boundary := f.receiveSequence().holdPromise.boundary; boundary != messages[refusedAskRepairCount].pack.SequenceNumber {
			t.Fatalf("premise: messages up to %d are acknowledged", boundary)
		}
		for passed := time.Duration(0); passed < 2*f.wait(); passed += refusedAskLookInterval {
			if numbers, _ := f.asks(messages); len(numbers) != 0 {
				t.Fatalf("the receiver asked for %v after %s", numbers, passed)
			}
			f.pass(refusedAskLookInterval)
		}
		if copied := f.take(f.senderOut); !bytes.Equal(copied.pack.MessageId, messages[0].pack.MessageId) {
			t.Fatal("premise: the sender did not repeat the message")
		}
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages[:1])) {
			t.Fatalf("for the overdue message the receiver asked for %v", numbers)
		}
	})
}

// There is room again when the sender's own timer, two round trips long, is about
// to repeat the message. That copy comes as soon as one asked for would, so the
// receiver waits for it, and asks when it does not come.
func TestReceiveRefusedMessageAboutToBeRepeatedIsNotAskedFor(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, _ := f.refuse(1, nil)
		repeatedAt := time.Now().Add(max(refusedAskMinRepeatedTime, 2*f.wait()))
		f.pass(2 * f.wait())
		f.leave(receiveRootCutByteCount)
		for {
			f.pass(refusedAskInterval)
			numbers, _ := f.asks(messages)
			if late := time.Since(repeatedAt); len(numbers) == 0 && 3*f.wait()+refusedAskLookInterval < late {
				t.Fatalf("%s after its sender should have repeated it the message was not asked for", late)
			} else if len(numbers) != 0 && late < f.wait() {
				t.Fatalf("the receiver asked for %v, %s after its sender should repeat it", numbers, late)
			} else if len(numbers) != 0 {
				return
			}
		}
	})
}

// A link queues for seconds: when there is room again, the sender's own copies are
// on their way, one behind the other. A copy asked for would only come behind them
// and hold up what is sent next. So the receiver asks for none of the messages, but
// for the next one in order when they are past it, though its own copy may still
// come with them. When no more come, it asks for the rest.
func TestReceiveRefusedMessagesWhoseCopiesArriveAreNotAskedFor(t *testing.T) {
	for _, arrivals := range []struct {
		taken, asked []int
		// the last ones were refused once more just before there was room
		refused int
	}{
		{taken: []int{0, 1, 2, 3}, refused: 4},
		// the first one taken is the second of them
		{taken: []int{0, 1, 2, 3}, refused: 1},
		{taken: []int{1, 2, 3, 4}, asked: []int{0}, refused: 4},
		{taken: []int{8, 9, 0, 1, 2}, asked: []int{0}, refused: 4},
		// the second copy of each, before the first of the others
		{taken: []int{0, 1, 2, 3, 0, 1, 2, 3}, refused: 4},
	} {
		testReceiveRefused(t, func(f *receiveRefusedFixture) {
			const messageCount = 16
			const apart = 40 * time.Millisecond
			messages, wires := []*windowRoundFrame{}, [][]byte{}
			for slot := 1; slot <= messageCount; slot++ {
				message := f.send(slot, 8)
				messages, wires = append(messages, message), append(wires, bytes.Clone(message.bytes))
			}
			forwardCopy := func(index int) {
				f.forward(&windowRoundFrame{bytes: MessagePoolCopy(wires[index])}, f.receiverIn)
			}
			f.leave(0)
			refusals := f.refusals()
			for _, message := range messages {
				f.forward(message, f.receiverIn)
			}
			// its sender's early repeat is over
			f.pass(time.Second)
			for index := messageCount - arrivals.refused; index < messageCount; index++ {
				f.pass(apart)
				forwardCopy(index)
			}
			if refused := f.refusals() - refusals; refused != uint64(messageCount+arrivals.refused) {
				t.Fatalf("premise: the full root refused %d messages", refused)
			}
			f.leave(receiveRootCutByteCount)
			asked := []uint64{}
			for _, index := range arrivals.taken {
				forwardCopy(index)
				f.pass(apart)
				numbers, _ := f.asks(messages)
				asked = append(asked, numbers...)
			}
			want, rest := []uint64{}, []uint64{}
			for index, message := range messages {
				if slices.Contains(arrivals.asked, index) {
					want = append(want, message.pack.SequenceNumber)
				} else if !slices.Contains(arrivals.taken, index) {
					rest = append(rest, message.pack.SequenceNumber)
				}
			}
			if !slices.Equal(asked, want) {
				t.Fatalf("while copies %v came the receiver asked for %v, not for %v", arrivals.taken, asked, want)
			}
			f.pass(refusedAskInterval + refusedAskLookInterval - apart)
			if numbers, _ := f.asks(messages); !slices.Equal(numbers, rest) {
				t.Fatalf("once no more copies came after %v the receiver asked for %v, not for %v", arrivals.taken, numbers, rest)
			}
		})
	}
}

// Two senders' messages were refused, the next one of each is lost, and there is
// room for eight beside it. The receiver has asked the first sender for that many
// when that sender's own copies of later ones arrive. It asks for no more meanwhile,
// but the eight still need their room: the other sender is not asked for messages
// that would take it. And when one of them finds no room, the receiver goes on with
// half as many, the lost one among them, not with one.
func TestReceiveRefusedMessagesAskedForKeepTheirRoomWhileCopiesArrive(t *testing.T) {
	for _, otherAsks := range []bool{false, true} {
		testReceiveRefused(t, func(f *receiveRefusedFixture) {
			const messageCount, askedCount = 10, 8
			sequences, ids := f.refusedSequences(1, messageCount)
			requireAsks := func(sequence *ReceiveSequence, want int) {
				t.Helper()
				if asks, _ := sequence.takeRefusedAsks(make([]refusedMessage, 0, refusedAskMaxCount), time.Now()); len(asks) != want {
					t.Errorf("the other asks %t: the receiver asked for %d messages, want %d", otherAsks, len(asks), want)
				}
			}
			f.leave((1 + askedCount) * receiveRefusedCost)
			requireAsks(sequences[0], askedCount)
			for index := askedCount; index < messageCount; index++ {
				sequences[0].noteRefused(ids[0][index], uint64(1+index), receiveRefusedCost, true)
			}
			requireAsks(sequences[0], 0)
			if otherAsks {
				requireAsks(sequences[1], 0)
			}
			for index := range askedCount {
				sequences[0].noteRefused(ids[0][index], uint64(1+index), receiveRefusedCost, true)
			}
			f.pass(f.wait())
			requireAsks(sequences[0], askedCount/2-1)
			for _, sequence := range sequences {
				sequence.closeRefused()
				sequence.Close()
			}
			f.requireForgotten()
		})
	}
}

// Every copy of a message is refused, for minutes. The receiver waits twice as
// long with each, up to a few seconds, so that it asks for little that is of no
// use; and asks at once when there is more room.
func TestReceiveRefusedAsksWaitLongerWithEachRefusal(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, cost := f.refuse(1, nil)
		f.leave(cost + 1024)
		askedAt := []time.Time{}
		for started := time.Now(); time.Since(started) < time.Minute; f.pass(refusedAskInterval) {
			if numbers, _ := f.asks(messages); len(numbers) != 0 {
				askedAt = append(askedAt, time.Now())
			} else if len(askedAt) != 0 && f.wait() <= time.Since(askedAt[len(askedAt)-1]) {
				f.refuseCopies(messages, cost)
			}
		}
		if len(askedAt) < 10 {
			t.Fatalf("the receiver asked %d times", len(askedAt))
		}
		want := f.wait()
		for index := 1; index < len(askedAt); index++ {
			if took := askedAt[index].Sub(askedAt[index-1]); took < want || want+refusedAskLookInterval+refusedAskInterval < took {
				t.Fatalf("ask %d of %d came after %s, want %s", 1+index, len(askedAt), took, want)
			}
			want = min(2*want, refusedAskMaxWait)
		}
		f.pass(f.wait())
		f.refuseCopies(messages, cost)
		f.leave(2*cost + 2*1024)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("with more room the receiver asked for %v", numbers)
		}
	})
}

// Another download takes and gives back memory all the time. Whenever the receiver
// looks there is room, and none when the copies come. It asks as seldom as with
// memory that stays full, and at once again when a message was taken.
func TestReceiveRefusedAsksStayRareWhileRoomComesAndGoes(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, cost := f.refuse(4, nil)
		f.missAnothers()
		const duration = 30 * time.Second
		askedAt := map[uint64][]time.Duration{}
		for started := time.Now(); time.Since(started) < duration; {
			f.leave(2 * (cost + 1024))
			f.pass(f.wait())
			numbers, _ := f.asks(messages)
			for _, number := range numbers {
				askedAt[number] = append(askedAt[number], time.Since(started))
			}
			f.leave(0)
			f.pass(f.wait())
			for _, message := range messages {
				if slices.Contains(numbers, message.pack.SequenceNumber) {
					f.refuseCopies([]*windowRoundFrame{message}, cost)
				}
			}
		}
		for number, times := range askedAt {
			late := slices.DeleteFunc(slices.Clone(times), func(at time.Duration) bool { return at < duration/2 })
			if most := int(duration/2/refusedAskMaxWait) + 1; most < len(late) {
				t.Errorf("message %d was asked for %d times in the last %s, want at most %d: %v", number, len(late), duration/2, most, late)
			}
		}
		if len(askedAt[messages[0].pack.SequenceNumber]) < 5 {
			t.Fatalf("the next message was asked for %d times", len(askedAt[messages[0].pack.SequenceNumber]))
		}
	})
}

// An ask is lost, and then the memory fills again. The receiver neither forgets
// the message, though every other list wants its place, nor waits for room: it
// asks again every few seconds, for this message alone.
func TestReceiveRefusedMessageAskedForIsNotForgotten(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, cost := f.refuse(4, nil)
		f.missAnothers()
		f.leave(cost + 1024)
		f.pass(refusedAskLookInterval)
		next := f.numbers(messages[:1])
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages)) {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		f.leave(0)
		sequence := f.receiveSequence()
		// a list whose messages were all asked for gives none up
		number := messages[0].pack.SequenceNumber
		f.root.refusedMessages.stateLock.Lock()
		list := sequence.refused.Load()
		list.messages = append(make([]refusedMessage, 0, refusedListMinCount), list.messages[0])
		for len(list.messages) < cap(list.messages) {
			asked := list.messages[len(list.messages)-1]
			asked.messageId, asked.sequenceNumber = NewId(), asked.sequenceNumber+2
			list.messages = append(list.messages, asked)
		}
		f.root.refusedMessages.totalCount = f.root.refusedMessageMaxCount()
		f.root.refusedMessages.stateLock.Unlock()
		sequence.noteRefused(NewId(), number+1, kib(4), true)
		f.root.refusedMessages.stateLock.Lock()
		if count := len(list.messages); count != refusedListMinCount || list.messages[1].sequenceNumber != number+2 {
			t.Errorf("%d messages remembered, the second is %d", count, list.messages[1].sequenceNumber)
		}
		list.messages = list.messages[:1]
		f.root.refusedMessages.totalCount = cap(list.messages)
		askedAt, count := list.timeOf(&list.messages[0]), 0
		f.root.refusedMessages.stateLock.Unlock()
		for ; count < 3; f.pass(refusedAskInterval) {
			numbers, _ := f.asks(messages)
			took := time.Since(askedAt)
			if len(numbers) != 0 {
				if took < refusedAskMaxWait || !slices.Equal(numbers, next) {
					t.Fatalf("without room the receiver asked for %v after %s", numbers, took)
				}
				askedAt, count = time.Now(), count+1
			} else if refusedAskMaxWait+refusedAskLookInterval+refusedAskInterval < took {
				t.Fatalf("the receiver has not asked for %s", took)
			}
		}
	})
}

// A sender is known by its acknowledgements on any sequence to it, for as long as
// one is open, and a receive window alone shows nothing.
func TestReceiveRefusedSenderIsKnownOnEverySequence(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		buffer, id := f.receiver.sendBuffer, NewId()
		open := func() *SendSequence {
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			sequence := &SendSequence{destination: id}
			buffer.retainPeerWithLock(sequence)
			return sequence
		}
		closeSequence := func(sequence *SendSequence) {
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			buffer.releasePeerWithLock(sequence)
		}
		received := newReceiveSequence(f.ctx, f.receiver, SourceId(id), NewId(), TransferKey{LogicalLane: 3}, f.receiver.receiveBuffer.receiveBufferSettings)
		defer received.Close()
		remembers := func() bool {
			received.refusedClosed = false
			received.noteRefused(NewId(), 1, kib(4), true)
			defer received.closeRefused()
			return received.refused.Load() != nil
		}
		before := f.receiver.SendRecoveryStats()
		first, second := open(), open()
		first.peer.observe(f.receiver, receiveAckMessage{receiveWindowSet: true, receiveWindowByteCount: 1 << 20}, time.Now())
		if stats := f.receiver.SendRecoveryStats(); remembers() || stats.PeerNotAskableCount != before.PeerNotAskableCount+1 {
			t.Fatal("a window made the sender one to ask")
		}
		first.peer.observe(f.receiver, receiveAckMessage{immediateSequenceNumberSet: true}, time.Now())
		stats := f.receiver.SendRecoveryStats()
		if !remembers() || stats.PeerAskableCount != before.PeerAskableCount+1 || stats.PeerNotAskableCount != before.PeerNotAskableCount {
			t.Fatalf("the sender is not one to ask: %d, %d", stats.PeerAskableCount, stats.PeerNotAskableCount)
		}
		closeSequence(first)
		if !remembers() {
			t.Fatal("the sender was forgotten with one of its sequences")
		}
		closeSequence(second)
		third := open()
		if remembers() {
			t.Fatal("the sender was known after its last sequence closed")
		}
		closeSequence(third)
		if len(buffer.peers) != 1 {
			t.Fatalf("%d senders are remembered", len(buffer.peers))
		}
	})
}

// Messages the receiver held, and let go of for want of memory, are as missing as
// refused ones: it asks for them too.
func TestReceiveRefusedHeldMessagesLetGoAreAskedFor(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		gap, tails, cost := f.sendSinglePacketGapAndTails(8, 7)
		f.receiver.receiveBuffer.receiveBufferSettings.ReceiveHeadRunMaxByteCount = 2 * cost
		f.root.SetTotalByteCount(ByteCount(len(tails)) * cost)
		evicted, refusals := f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount, f.refusals()
		for _, tail := range tails {
			f.forward(tail, f.receiverIn)
		}
		evicted = f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount - evicted
		if evicted != uint64(len(tails)-1) || f.refusals() != refusals {
			t.Fatalf("premise: %d of %d held messages let go, %d refused", evicted, len(tails), f.refusals()-refusals)
		}
		f.root.SetTotalByteCount(receiveRootCutByteCount)
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(append(gap, tails...)); !slices.Equal(numbers, f.numbers(tails[1:])) {
			t.Fatalf("the receiver asked for %v, not for %v", numbers, f.numbers(tails[1:]))
		}
	})
}

// A held message lets go for the next one in order, which was refused. The
// receiver asks for both.
func TestReceiveRefusedHeldMessageGivingWayIsAskedFor(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages := []*windowRoundFrame{f.send(1, 8), f.send(2, 8), f.send(3, 8)}
		f.leave(2 * f.cost(messages[0]))
		f.forward(messages[1], f.receiverIn)
		f.forward(messages[2], f.receiverIn)
		if held := f.receiveSequence().receiveQueue.Len(); held != 2 || f.root.Available() != 0 {
			t.Fatalf("premise: %d messages held, %d bytes free", held, f.root.Available())
		}
		evicted, refusals := f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount, f.refusals()
		f.forward(messages[0], f.receiverIn)
		evicted = f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount - evicted
		if evicted != 1 || f.refusals() != refusals+1 || f.receiveSequence().receiveQueue.Len() != 1 {
			t.Fatalf("premise: %d messages let go, %d refused", evicted, f.refusals()-refusals)
		}
		f.fillTo(0)
		f.pass(refusedAskLookInterval)
		want := []uint64{messages[0].pack.SequenceNumber, messages[2].pack.SequenceNumber}
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, want) {
			t.Fatalf("the receiver asked for %v, not for %v", numbers, want)
		}
	})
}

// The memory stays full: other owners take what becomes free. The next message in
// order was refused, and a later one the receiver holds gave way to it. Its sender
// is the only one, and no other message fits. The receiver asks for that one, and
// has it a round trip later. So it does for each one after it, never for one
// further on. A single one gives way as well, though the receiver then holds none.
func TestReceiveRefusedNextMessageIsAskedForAtFullMemory(t *testing.T) {
	for _, missingCount := range []int{3, 1} {
		testReceiveRefused(t, func(f *receiveRefusedFixture) {
			messages := []*windowRoundFrame{}
			for slot := 1; slot <= 2*missingCount+1; slot++ {
				messages = append(messages, f.send(slot, 8))
			}
			f.leave(ByteCount(missingCount) * f.cost(messages[0]))
			for _, message := range messages[missingCount : 2*missingCount] {
				f.forward(message, f.receiverIn)
			}
			if held := f.receiveSequence().receiveQueue.Len(); held != missingCount || f.root.Available() != 0 {
				t.Fatalf("premise: %d messages held, %d bytes free", held, f.root.Available())
			}
			evicted, refusals := f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount, f.refusals()
			// The last one is refused first: the receiver has just looked when the
			// next one is, so a held one has given way by its next look.
			f.forward(messages[2*missingCount], f.receiverIn)
			for _, message := range messages[:missingCount] {
				f.forward(message, f.receiverIn)
			}
			evicted = f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount - evicted
			if refused := f.refusals() - refusals; evicted != 1 || refused != uint64(missingCount+1) {
				t.Fatalf("premise: the full root refused %d of %d messages, %d let go", refused, missingCount+1, evicted)
			}
			for index, next := range messages[:missingCount] {
				// No held message has given way to the later ones yet: their first
				// copy is refused and makes one.
				maxAskCount := 1 + min(index, 1)
				askCount, deliveredCount := 0, f.deliveredCount
				for look := 0; look < 10*maxAskCount && f.deliveredCount == deliveredCount; look++ {
					f.pass(refusedAskLookInterval)
					numbers, asks := f.asks(messages)
					for len(f.senderOut) != 0 {
						f.drop(f.take(f.senderOut))
					}
					if len(numbers) == 0 {
						continue
					}
					if !slices.Equal(numbers, []uint64{next.pack.SequenceNumber}) {
						t.Fatalf("with message %d next the receiver asked for %v", next.pack.SequenceNumber, numbers)
					}
					askCount++
					f.forward(asks[0], f.senderIn)
					for len(f.senderOut) != 0 {
						f.forward(f.take(f.senderOut), f.receiverIn)
					}
				}
				if delivered := f.deliveredCount - deliveredCount; delivered != 8 || maxAskCount < askCount {
					t.Fatalf("message %d was asked for %d times, %d of its packets were delivered", next.pack.SequenceNumber, askCount, delivered)
				}
				f.fillTo(f.filledBytes + f.root.Available())
			}
		})
	}
}

// The memory is full, and several copies in a row were refused. The next message is
// asked for, refused, and a held one gives way to it. That room is its own, so the
// receiver asks for it again a round trip after, not as late as while there is none.
// A copy may be lost on the way, the refused one or the one there is room for. Then
// it is asked for again once it is overdue.
func TestReceiveRefusedNextMessageIsAskedForAgainWhereAHeldOneGaveWay(t *testing.T) {
	for _, lost := range []string{"none", "the first copy", "the second copy"} {
		t.Run(lost, func(t *testing.T) {
			testReceiveRefused(t, func(f *receiveRefusedFixture) {
				testReceiveRefusedNextMessageIsAskedForAgain(t, f, lost)
			})
		})
	}
}

func testReceiveRefusedNextMessageIsAskedForAgain(t *testing.T, f *receiveRefusedFixture, lost string) {
	messages := []*windowRoundFrame{}
	for slot := 1; slot <= 4; slot++ {
		messages = append(messages, f.send(slot, 8))
	}
	f.leave(2 * f.cost(messages[0]))
	for _, index := range []int{2, 3, 0, 1} {
		f.forward(messages[index], f.receiverIn)
	}
	askNext := func(next *windowRoundFrame, wait time.Duration, lose bool) {
		t.Helper()
		start := time.Now()
		for {
			f.pass(refusedAskLookInterval)
			numbers, asks := f.asks(messages)
			for len(f.senderOut) != 0 {
				f.drop(f.take(f.senderOut))
			}
			if len(numbers) != 0 {
				if !slices.Equal(numbers, f.numbers([]*windowRoundFrame{next})) {
					t.Fatalf("with message %d next the receiver asked for %v", next.pack.SequenceNumber, numbers)
				}
				f.forward(asks[0], f.senderIn)
				break
			}
			if wait <= time.Since(start) {
				t.Fatalf("message %d was not asked for within %v", next.pack.SequenceNumber, time.Since(start))
			}
		}
		for len(f.senderOut) != 0 {
			copied := f.take(f.senderOut)
			if lose {
				f.drop(copied)
			} else {
				f.forward(copied, f.receiverIn)
			}
		}
	}
	deliveredCount := f.deliveredCount
	askNext(messages[0], refusedAskLookInterval, false)
	if f.deliveredCount != deliveredCount+8 {
		t.Fatal("premise: the first message was not delivered")
	}
	f.fillTo(f.filledBytes + f.root.Available())
	sequence, lists := f.receiveSequence(), &f.root.refusedMessages
	lists.stateLock.Lock()
	sequence.refused.Load().refusalCount = refusedAskMaxShift
	lists.stateLock.Unlock()

	next, refusals := messages[1], f.refusals()
	if lost == "the first copy" {
		askNext(next, refusedAskLookInterval, true)
		askNext(next, refusedAskMaxWait, false)
	} else {
		askNext(next, refusedAskLookInterval, false)
	}
	if f.refusals() != refusals+1 || sequence.receiveQueue.Len() != 0 {
		t.Fatalf("premise: the copy of the next message was refused %d times, %d held", f.refusals()-refusals, sequence.receiveQueue.Len())
	}
	deliveredCount = f.deliveredCount
	if lost == "the second copy" {
		askNext(next, f.wait(), true)
		askNext(next, refusedAskMaxWait, false)
	} else {
		askNext(next, f.wait(), false)
	}
	if delivered := f.deliveredCount - deliveredCount; delivered != 8 {
		t.Fatalf("after a held message gave way to the next one, %d of its packets were delivered", delivered)
	}
}

// The memory is full, and no held message gives way to the next one, for it brings
// a contract the receiver has yet to check. The receiver asks for it once, to find
// out, and leaves it to its sender's timer then. When there is room, it asks for it
// at its next look.
func TestReceiveRefusedNextMessageNoneGivesWayToIsAskedForOnce(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		before, next := f.send(1, 8), f.send(2, 8)
		slot := 3
		for ; next.pack.ContractFrame == nil; slot++ {
			if slot == 1000 {
				t.Fatal("premise: the sender wrote no second contract")
			}
			f.forward(before, f.receiverIn)
			f.acknowledge()
			before, next = next, f.send(slot, 8)
		}
		messages := []*windowRoundFrame{before, next, f.send(slot, 8), f.send(slot+1, 8)}
		nextByteCount := f.cost(next)
		f.leave(2 * f.cost(messages[2]))
		for _, index := range []int{2, 3, 0, 1} {
			f.forward(messages[index], f.receiverIn)
		}
		deliveredCount, refusals := f.deliveredCount, f.refusals()
		// what the receiver asked for within looks, each ask answered at once
		asked := func(looks int) (numbers []uint64) {
			for range looks {
				f.pass(refusedAskLookInterval)
				number, asks := f.asks(messages)
				for len(f.senderOut) != 0 {
					f.drop(f.take(f.senderOut))
				}
				for _, ask := range asks {
					f.forward(ask, f.senderIn)
					for len(f.senderOut) != 0 {
						f.forward(f.take(f.senderOut), f.receiverIn)
					}
				}
				numbers = append(numbers, number...)
			}
			return numbers
		}
		if numbers := asked(1); !slices.Equal(numbers, f.numbers(messages[:1])) || f.deliveredCount != deliveredCount+8 {
			t.Fatalf("premise: the receiver asked for %v", numbers)
		}
		f.fillTo(f.filledBytes + f.root.Available())
		held := f.receiveSequence().receiveQueue.Len()
		if numbers := asked(100); !slices.Equal(numbers, f.numbers(messages[1:2])) || f.refusals() != refusals+1 ||
			held == 0 || f.receiveSequence().receiveQueue.Len() != held {
			t.Fatalf("at full memory the receiver asked for %v, %d copies were refused, %d of %d messages are still held",
				numbers, f.refusals()-refusals, f.receiveSequence().receiveQueue.Len(), held)
		}
		deliveredCount = f.deliveredCount
		// the list knows its size to 1 KiB
		f.fillTo(f.filledBytes - nextByteCount - 1024)
		if numbers := asked(1); len(numbers) == 0 || numbers[0] != next.pack.SequenceNumber || f.deliveredCount < deliveredCount+8 {
			t.Fatalf("with room for the next message the receiver asked for %v, %d packets were delivered", numbers, f.deliveredCount-deliveredCount)
		}
	})
}

// The memory is full, and the sender's own copies come one behind the other, that of
// the next message in order last. It is refused, and a held message gives way to it.
// The receiver does not wait for it as for the next of those copies, but asks for it
// at its next look.
func TestReceiveRefusedNextMessageIsAskedForWhileCopiesArrive(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const missingCount = 3
		messages, copies := []*windowRoundFrame{}, []*windowRoundFrame{}
		for slot := 1; slot <= 2*missingCount; slot++ {
			message := f.send(slot, 8)
			copied := &windowRoundFrame{bytes: MessagePoolCopy(message.bytes), pack: message.pack}
			f.heldFrames = append(f.heldFrames, copied)
			messages, copies = append(messages, message), append(copies, copied)
		}
		f.leave(0)
		for _, message := range messages[:missingCount] {
			f.forward(message, f.receiverIn)
		}
		// its sender's early repeat is over, and the receiver has just looked
		f.pass(time.Second)
		f.pass(time.Until(f.receiveSequence().refusedLookTime()))
		f.leave(missingCount * f.cost(messages[missingCount]))
		for _, message := range messages[missingCount:] {
			f.forward(message, f.receiverIn)
		}
		evicted, refusals := f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount, f.refusals()
		for _, copied := range []*windowRoundFrame{copies[1], copies[2], copies[0]} {
			f.pass(time.Millisecond)
			f.forward(copied, f.receiverIn)
		}
		evicted = f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount - evicted
		if refused := f.refusals() - refusals; evicted != 1 || refused != missingCount {
			t.Fatalf("premise: the full root refused %d of %d copies, %d let go", refused, missingCount, evicted)
		}
		f.pass(refusedAskInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages[:1])) {
			t.Fatalf("for the next message in order the receiver asked for %v", numbers)
		}
	})
}

// The receiver holds as many messages as it may, and an earlier one arrives. It
// lets go of the latest it holds, and asks for that one again.
func TestReceiveRefusedHeldMessageOverTheLimitIsAskedFor(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages := []*windowRoundFrame{f.send(1, 8), f.send(2, 8), f.send(3, 8), f.send(4, 8)}
		f.drop(messages[0])
		f.receiver.receiveBuffer.receiveBufferSettings.ReceiveQueueMaxByteCount = 2*MessageByteCount(messages[1].pack.Frames) + 1
		evicted, refusals := f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount, f.refusals()
		for _, message := range []*windowRoundFrame{messages[2], messages[3], messages[1]} {
			f.forward(message, f.receiverIn)
		}
		evicted = f.receiver.ReceiveStats().ReceiveQueueTentativeEvictionCount - evicted
		if evicted != 1 || f.refusals() != refusals || f.receiveSequence().receiveQueue.Len() != 2 {
			t.Fatalf("premise: %d messages let go, %d refused, %d held", evicted, f.refusals()-refusals, f.receiveSequence().receiveQueue.Len())
		}
		f.pass(refusedAskLookInterval)
		if numbers, _ := f.asks(messages); !slices.Equal(numbers, f.numbers(messages[3:])) {
			t.Fatalf("the receiver asked for %v, not for %v", numbers, f.numbers(messages[3:]))
		}
	})
}

// The receiver asks for the messages before their sender's timer writes them again, and
// the copies are delivered.
func (self *receiveRefusedFixture) requireAskedAndDelivered(messages ...*windowRoundFrame) {
	self.t.Helper()
	self.pass(refusedAskLookInterval)
	numbers, asks := self.asks(messages)
	if !slices.Equal(numbers, self.numbers(messages)) {
		self.t.Fatalf("the receiver asked for %v, not for %v: the download waits for its sender's timer", numbers, self.numbers(messages))
	}
	self.requireCopiesDelivered(messages, asks)
}

// The sender answers the asks, the copies are delivered, and none is asked for again.
func (self *receiveRefusedFixture) requireCopiesDelivered(messages []*windowRoundFrame, asks []*windowRoundFrame) {
	self.t.Helper()
	deliveredCount, packetCount := self.deliveredCount, 0
	for index, message := range messages {
		number := message.pack.SequenceNumber
		packetCount += len(message.pack.Frames)
		if self.writtenRetry(message) != nil {
			self.t.Fatalf("the sender's timer wrote %d before the ask", number)
		}
		self.forward(asks[index], self.senderIn)
		copied := self.writtenRetry(message)
		if copied == nil {
			self.t.Fatalf("the sender did not answer the ask for %d", number)
		}
		self.forward(copied, self.receiverIn)
	}
	if delivered := self.deliveredCount - deliveredCount; delivered != packetCount {
		self.t.Fatalf("%d of %d packets delivered", delivered, packetCount)
	}
	self.pass(refusedAskLookInterval)
	if numbers, _ := self.asks(messages); len(numbers) != 0 {
		self.t.Fatalf("the receiver asked again for %v, which had come", numbers)
	}
	self.pump()
	self.requireForgotten()
}

// Messages arrive out of order while the worker is busy, and the memory for them is full
// when the last of four comes. It is let in on what is kept for the next one, since all
// below it are there. But the third gives way to an earlier one, so the last cannot be
// delivered with them, and is dropped. free gives the memory back.
func (self *receiveRefusedFixture) dropBehindOneThatGaveWay() (messages []*windowRoundFrame, cost ByteCount, free func()) {
	self.t.Helper()
	costs := []ByteCount{}
	for slot := 1; slot <= 4; slot++ {
		messages = append(messages, self.send(slot, 8))
		costs = append(costs, self.cost(messages[slot-1]))
	}
	sequence := self.receiveSequence()
	// one held message, so that exactly one gives way
	self.receiver.receiveBuffer.receiveBufferSettings.ReceiveQueueMaxByteCount = MessageByteCount(messages[0].pack.Frames) + 1
	self.forward(messages[2], self.receiverIn)
	// room for the first two, and too little for another
	full := self.rx.Available() - costs[0] - costs[1] - costs[3]/2
	if !self.rx.TryReserve(full) {
		self.t.Fatal("premise: the memory for messages could not be filled")
	}
	free = sync.OnceFunc(func() { self.rx.Release(full) })
	self.t.Cleanup(free)
	before, keptUsed := self.receiver.ReceiveStats(), ByteCount(0)
	admitted := self.forwardRound(sequence, []*windowRoundFrame{messages[1], messages[0], messages[3]}, func(int) {
		keptUsed = self.head.UsedByteCount()
	})
	after := self.receiver.ReceiveStats()
	gaveWay := after.ReceiveQueueTentativeEvictionCount - before.ReceiveQueueTentativeEvictionCount
	dropped := after.ReceiveQueueDropCount - before.ReceiveQueueDropCount
	if admitted != 3 || keptUsed != costs[3] || gaveWay != 1 || dropped != 1 || sequence.nextSequenceNumber != messages[2].pack.SequenceNumber {
		self.t.Fatalf("premise: %d messages admitted, %d bytes of what is kept for the next, %d gave way, %d dropped, %d is next",
			admitted, keptUsed, gaveWay, dropped, sequence.nextSequenceNumber)
	}
	return messages, costs[3], free
}

// Before the fix the receiver asked only for the one that gave way, and the one dropped
// behind it came with its sender's timer; now it asks for both.
func TestReceiveRefusedMessageBehindOneThatGaveWayIsAskedFor(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		messages, _, _ := f.dropBehindOneThatGaveWay()
		f.requireAskedAndDelivered(messages[2], messages[3])
	})
}

// Stops the worker at the message it drops, before it has let go of it.
type droppedMessageLogger struct {
	Logger
	once    sync.Once
	stopped chan struct{}
	goOn    chan struct{}
}

func (self *droppedMessageLogger) V(level int32) Verbose {
	return droppedMessageVerbose{Verbose: self.Logger.V(level), enabled: level == 1}
}

func (self *droppedMessageLogger) Infof(format string, _ ...any) {
	if strings.HasPrefix(format, "[r]drop ack %s") {
		self.once.Do(func() {
			close(self.stopped)
			<-self.goOn
		})
	}
}

type droppedMessageVerbose struct {
	Verbose
	enabled bool
}

func (self droppedMessageVerbose) Enabled() bool { return self.enabled }

// The worker stops at the next message it drops, and goes on with goOn.
func (self *receiveRefusedFixture) stopAtDrop() (stopped func() bool, goOn func()) {
	log := &droppedMessageLogger{Logger: NewNoopLogger(), stopped: make(chan struct{}), goOn: make(chan struct{})}
	self.receiveSequence().log = log
	resume := sync.OnceFunc(func() { close(log.goOn) })
	self.t.Cleanup(resume)
	stopped = func() bool {
		select {
		case <-log.stopped:
			return true
		default:
			return false
		}
	}
	return stopped, func() {
		resume()
		synctest.Wait()
	}
}

// The numbers of the messages the receiver remembers as refused.
func (self *receiveRefusedFixture) listed() (numbers []uint64) {
	synctest.Wait()
	sequence, lists := self.receiveSequence(), &self.root.refusedMessages
	lists.stateLock.Lock()
	defer lists.stateLock.Unlock()
	if list := sequence.refused.Load(); list != nil {
		for _, message := range list.messages {
			numbers = append(numbers, message.sequenceNumber)
		}
	}
	return numbers
}

// What the receiver asks for while the time passes, in steps of its shortest interval.
func (self *receiveRefusedFixture) asksWithin(messages []*windowRoundFrame, duration time.Duration) (numbers []uint64, asks []*windowRoundFrame) {
	self.t.Helper()
	for passed := time.Duration(0); passed < duration; passed += refusedAskInterval {
		self.pass(refusedAskInterval)
		more, wires := self.asks(messages)
		numbers, asks = append(numbers, more...), append(asks, wires...)
	}
	return numbers, asks
}

// The worker still has the message it drops in hand when there is room for it, and the
// acknowledgement worker looks. The receiver asks for the one that gave way meanwhile, and
// for the dropped one only once the worker let go of it, once, and gives its bytes back.
func TestReceiveRefusedMessageInHandBehindOneThatGaveWayIsNotAskedFor(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		used := f.root.UsedByteCount()
		stopped, goOn := f.stopAtDrop()
		messages, cost, free := f.dropBehindOneThatGaveWay()
		free()
		if listed := f.listed(); !stopped() || !slices.Equal(listed, f.numbers(messages[2:])) || f.head.UsedByteCount() != cost {
			t.Fatalf("premise: the worker stopped at the drop %t, %v are listed, and the dropped one takes %d of %d bytes",
				stopped(), listed, f.head.UsedByteCount(), cost)
		}
		gaveWay, first := f.asksWithin(messages, 3*refusedAskInterval)
		if !slices.Equal(gaveWay, f.numbers(messages[2:3])) {
			t.Fatalf("the receiver asked for %v, not only for %v while it still had the other", gaveWay, f.numbers(messages[2:3]))
		}
		goOn()
		if kept := f.head.UsedByteCount(); kept != 0 {
			t.Fatalf("%d bytes of the dropped message were not given back", kept)
		}
		numbers, second := f.asksWithin(messages, 2*refusedAskInterval)
		if !slices.Equal(numbers, f.numbers(messages[3:])) {
			t.Fatalf("the receiver asked for %v, not for %v once", numbers, f.numbers(messages[3:]))
		}
		f.requireCopiesDelivered(messages[2:], append(first, second...))
		if after := f.root.UsedByteCount(); after != used {
			t.Fatalf("%d bytes are in use at the end, not %d", after, used)
		}
	})
}

// The receiver's client ends while messages are missing and its readers go on
// refusing others. The list goes with it and none is made again.
func TestReceiveRefusedListEndsWithTheClient(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		f.refuse(8, nil)
		sequence := f.receiveSequence()
		if sequence.refused.Load() == nil {
			t.Fatal("premise: nothing is remembered")
		}
		f.receiver.Close()
		f.pass(time.Second)
		sequence.noteRefused(NewId(), 100, kib(4), true)
		lists := &f.root.refusedMessages
		lists.stateLock.Lock()
		defer lists.stateLock.Unlock()
		if lists.totalCount != 0 || len(lists.lists) != 0 || sequence.refused.Load() != nil {
			t.Fatalf("%d lists with %d messages stay", len(lists.lists), lists.totalCount)
		}
		buffer := f.receiver.sendBuffer
		buffer.mutex.Lock()
		defer buffer.mutex.Unlock()
		if len(buffer.peers) != 0 {
			t.Fatalf("%d senders stay known", len(buffer.peers))
		}
	})
}

// The list takes memory as messages are refused, no more than twice what they
// need, though the root is full, and gives it back as they arrive.
func TestReceiveRefusedListGrowsAndIsGivenBack(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const messageCount = 40
		sequence := f.receiveSequence()
		requireSize := func(count int, maxRoom int) {
			t.Helper()
			f.root.refusedMessages.stateLock.Lock()
			list := sequence.refused.Load()
			if list == nil {
				f.root.refusedMessages.stateLock.Unlock()
				t.Fatalf("no list for %d messages", count)
			}
			have, room := len(list.messages), cap(list.messages)
			f.root.refusedMessages.stateLock.Unlock()
			if have != count || maxRoom < room {
				t.Fatalf("the list holds %d messages in room for %d, want %d and at most %d", have, room, count, maxRoom)
			}
			if counted, size := f.counted()-f.countedBytes, refusedMessagesByteCount+ByteCount(room)*refusedMessageByteCount; counted != size {
				t.Fatalf("the budget counts %d bytes for a list of %d", counted, size)
			}
		}
		messages := []*windowRoundFrame{}
		for slot := 1; slot <= messageCount; slot++ {
			messages = append(messages, f.send(slot, 1))
		}
		f.leave(0)
		for index, message := range messages {
			f.forward(message, f.receiverIn)
			requireSize(index+1, max(refusedListMinCount, 2*(index+1)))
		}
		f.leave(receiveRootCutByteCount)
		copies := []*windowRoundFrame{}
		for len(copies) < messageCount {
			f.pass(f.wait())
			_, asks := f.asks(messages)
			if len(asks) == 0 {
				t.Fatalf("the receiver asked for %d of %d messages", len(copies), messageCount)
			}
			for _, ask := range asks {
				f.forward(ask, f.senderIn)
			}
			for len(f.senderOut) != 0 {
				if wire := f.take(f.senderOut); slices.ContainsFunc(copies, func(other *windowRoundFrame) bool {
					return other.pack.SequenceNumber == wire.pack.SequenceNumber
				}) {
					f.drop(wire)
				} else {
					copies = append(copies, wire)
				}
			}
		}
		slices.SortFunc(copies, func(a *windowRoundFrame, b *windowRoundFrame) int {
			return int(a.pack.SequenceNumber) - int(b.pack.SequenceNumber)
		})
		const lastCount = 3
		for _, wire := range copies[:messageCount-lastCount] {
			f.forward(wire, f.receiverIn)
		}
		f.pass(refusedAskLookInterval)
		requireSize(lastCount, refusedListMinCount)
		for _, wire := range copies[messageCount-lastCount:] {
			f.forward(wire, f.receiverIn)
		}
		f.pass(refusedAskLookInterval)
		f.requireForgotten()
	})
}

// Everything both sides write, and when, for a download that loses two messages of
// twelve and has them again from the sender's own timers, and for the quiet half
// minute after it. With refusals four more arrive while the memory is full, for a
// second. With off the receiver never remembers a refused message, as before.
func traceReceiveRefused(t *testing.T, sign bool, refusals bool, off bool) (trace []string, countedBytes ByteCount) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRefusedFixture(t, sign)
		f.receiveSequence().refusedClosed = off
		started := time.Now()
		note := func(route Route, name string, to Route) {
			for len(route) != 0 {
				wire := f.take(route)
				if wire.pack != nil {
					trace = append(trace, fmt.Sprintf("%s %s message %d, %d bytes", time.Since(started), name, wire.pack.SequenceNumber, len(wire.bytes)))
				} else {
					trace = append(trace, fmt.Sprintf("%s %s acknowledgement selective=%t evicted=%d, %d bytes", time.Since(started), name,
						wire.ack.GetSelective(), len(wire.ack.EvictedSequenceNumbers), len(wire.bytes)))
				}
				f.forward(wire, to)
			}
		}
		for slot := 1; slot <= 12; slot++ {
			message := f.send(slot, 8)
			if slot == 3 || slot == 7 {
				f.drop(message)
				continue
			}
			if refusals && slot == 9 {
				f.fillTo(f.root.Available())
			}
			f.forward(message, f.receiverIn)
			note(f.receiverOut, "receiver", f.senderIn)
		}
		for index := range 3000 {
			if refusals && index == 100 {
				f.leave(receiveRootCutByteCount)
			}
			f.pass(10 * time.Millisecond)
			note(f.senderOut, "sender", f.receiverIn)
			note(f.receiverOut, "receiver", f.senderIn)
		}
		if (f.refusals() != 0) != refusals || f.deliveredCount != 1+8*12 {
			t.Fatalf("premise: %d messages refused, %d packets delivered", f.refusals(), f.deliveredCount)
		}
		// every list ever kept, given back or not
		countedBytes, _ = f.root.CountedCounts()
	})
	return trace, countedBytes
}

func requireReceiveRefusedTracesEqual(t *testing.T, trace []string, countedBytes ByteCount, before []string, beforeBytes ByteCount) {
	t.Helper()
	if countedBytes != beforeBytes {
		t.Fatalf("the receiver kept a list: %d bytes counted, before %d", countedBytes, beforeBytes)
	}
	if len(before) < 12 {
		t.Fatalf("premise: only %d frames", len(before))
	}
	for index := range min(len(trace), len(before)) {
		if trace[index] != before[index] {
			t.Fatalf("frame %d of %d and %d: %q, before %q", index, len(trace), len(before), trace[index], before[index])
		}
	}
	if len(trace) != len(before) {
		t.Fatalf("%d frames, before %d", len(trace), len(before))
	}
}

// A download whose every message found room runs exactly as it did: the receiver
// writes nothing more and nothing at another time.
func TestReceiveWithoutRefusalRunsAsBefore(t *testing.T) {
	trace, countedBytes := traceReceiveRefused(t, true, false, false)
	before, beforeBytes := traceReceiveRefused(t, true, false, true)
	requireReceiveRefusedTracesEqual(t, trace, countedBytes, before, beforeBytes)
}

// A sender that advertises a receive window, but has not shown that it may be
// asked, keeps its own timing: the receiver remembers nothing of it, and both
// write what they wrote before, at the same times.
func TestReceiveRefusedOfAnUnknownSenderRunsAsBefore(t *testing.T) {
	trace, countedBytes := traceReceiveRefused(t, false, true, false)
	before, beforeBytes := traceReceiveRefused(t, false, true, true)
	requireReceiveRefusedTracesEqual(t, trace, countedBytes, before, beforeBytes)
}

// The device keeps one list. A sequence alone has all of it; a second one gets its
// half, and each keeps its lowest messages. The budget counts what the lists
// really take, and gets it all back.
func TestReceiveRefusedListIsShared(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		maxCount := f.root.refusedMessageMaxCount()
		if ByteCount(maxCount)*refusedMessageWireByteCount != receiveRootCutByteCount {
			t.Fatalf("a root of %d bytes remembers %d messages", receiveRootCutByteCount, maxCount)
		}
		others := []*ReceiveSequence{}
		for range 3 {
			others = append(others, newReceiveSequence(f.ctx, f.receiver, SourceId(f.sender.ClientId()), NewId(), TransferKey{LogicalLane: 1}, f.receiver.receiveBuffer.receiveBufferSettings))
		}
		note := func(sequence *ReceiveSequence) {
			for number := uint64(1); number <= uint64(2*maxCount); number++ {
				sequence.noteRefused(NewId(), 1000-number, kib(4), true)
				sequence.noteRefused(NewId(), 1000+number, kib(4), true)
			}
		}
		check := func(sequences []*ReceiveSequence, want int) {
			t.Helper()
			lists := &f.root.refusedMessages
			lists.stateLock.Lock()
			defer lists.stateLock.Unlock()
			total := ByteCount(0)
			for index, sequence := range sequences {
				messages := sequence.refused.Load().messages
				if len(messages) != want || cap(messages) != want || messages[0].sequenceNumber != uint64(1000-2*maxCount) {
					t.Fatalf("list %d of %d remembers %d messages, room for %d, from %d on; want %d",
						index, len(sequences), len(messages), cap(messages), messages[0].sequenceNumber, want)
				}
				total += refusedMessagesByteCount + ByteCount(cap(messages))*refusedMessageByteCount
			}
			if counted := f.counted() - f.countedBytes; counted != total || lists.totalCount != want*len(sequences) {
				t.Fatalf("the budget counts %d bytes and %d messages, the lists take %d and %d", counted, lists.totalCount, total, want*len(sequences))
			}
		}
		note(others[0])
		check(others[:1], maxCount)
		note(others[1])
		check(others[:2], maxCount/2)
		note(others[2])
		for index, sequence := range others {
			if count := cap(sequence.refused.Load().messages); count < refusedListMinCount {
				t.Fatalf("list %d was locked out: %d", index, count)
			}
		}
		for _, sequence := range others {
			sequence.closeRefused()
			sequence.noteRefused(NewId(), 1, kib(4), true)
			if sequence.refused.Load() != nil {
				t.Fatal("a closed sequence opened a list")
			}
			sequence.Close()
		}
		f.requireForgotten()
	})
}

// A phone's budget, and eight exits of two of its clients whose messages are
// refused, twice as many as the phone remembers. All their lists together keep
// within the phone's one limit, and each has its part and its next messages.
func TestReceiveRefusedListsKeepOneLimitForTheDevice(t *testing.T) {
	testReceiveRefused(t, func(f *receiveRefusedFixture) {
		const sequenceCount, messageCount, limitByteCount = 8, 1024, ByteCount(128 * 1024)
		root := NewTransferMemoryBudget(7342 * 1024)
		sequences := []*ReceiveSequence{}
		for index := range sequenceCount {
			settings := *f.receiver.receiveBuffer.receiveBufferSettings
			settings.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(mib(2), root)
			client, id := []*Client{f.receiver, f.sender}[index%2], NewId()
			sender := &SendSequence{destination: id}
			client.sendBuffer.mutex.Lock()
			client.sendBuffer.retainPeerWithLock(sender)
			client.sendBuffer.mutex.Unlock()
			sender.peer.observe(client, receiveAckMessage{deliveredImmediately: true}, time.Now())
			sequences = append(sequences, newReceiveSequence(f.ctx, client, SourceId(id), NewId(), TransferKey{LogicalLane: 1}, &settings))
		}
		mostByteCount := ByteCount(0)
		for number := uint64(1); number <= messageCount; number++ {
			for _, sequence := range sequences {
				sequence.noteRefused(NewId(), number, kib(2), true)
				counted := root.CountedByteCount()
				mostByteCount = max(mostByteCount, counted)
				if limitByteCount+sequenceCount*refusedMessagesByteCount < counted {
					t.Fatalf("the phone's lists take %d bytes", counted)
				}
			}
		}
		if mostByteCount < limitByteCount {
			t.Fatalf("premise: the lists took %d bytes at most", mostByteCount)
		}
		for index, sequence := range sequences {
			messages := sequence.refused.Load().messages
			if cap(messages)*sequenceCount*2 < root.refusedMessageMaxCount() {
				t.Fatalf("list %d has room for %d messages", index, cap(messages))
			}
			for i, message := range messages {
				if message.sequenceNumber != uint64(1+i) {
					t.Fatalf("list %d has message %d in place of %d", index, message.sequenceNumber, 1+i)
				}
			}
			sequence.closeRefused()
			sequence.Close()
		}
		if counted := root.CountedByteCount(); counted != 0 {
			t.Fatalf("the closed lists still take %d bytes", counted)
		}
	})
}

// Both clients encrypt all they send. The receiver's asks are sealed like the
// messages they ask for, and bring them as soon.
func TestReceiveRefusedAsksOfAnEncryptedSessionAreSealed(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		root := NewTransferMemoryBudget(receiveRootCutByteCount)
		leaf := func() *TransferMemoryBudget {
			return NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, root)
		}
		filler := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, root)
		layout := consumerPaidPackByteLayout{label: "receive-refused-sealed", leafBytes: receiveRootCutLeafByteCount,
			rootBytes: receiveRootCutByteCount, countLimit: 64, byteLimit: 1024 * 1024}
		f, _, _, _ := newConsumerPaidPackByteFixture(t, layout, leaf(), leaf(), leaf(), nil, func(receiver bool, settings *ClientSettings) {
			settings.EncryptionSettings.Mode = EncryptionModeRequired
			settings.ReceiveBufferSettings.H1PackHandoffTimeout, settings.ReceiveBufferSettings.ReliablePackHandoffTimeout = 0, 0
		})
		// carries every frame on, in both directions
		plainAskCount := 0
		carry := func(duration time.Duration) {
			for until := time.Now().Add(duration); time.Now().Before(until); <-time.After(10 * time.Millisecond) {
				synctest.Wait()
				for _, way := range [][2]Route{{f.senderOut, f.receiverIn}, {f.receiverOut, f.senderIn}} {
					for ; len(way[0]) != 0; synctest.Wait() {
						wire := <-way[0]
						var frame protocol.TransferFrame
						if err := ProtoUnmarshal(wire, &frame); err != nil {
							t.Fatal(err)
						}
						if len(frame.GetAck().GetEvictedSequenceNumbers()) != 0 {
							plainAskCount++
						}
						way[1] <- wire
					}
				}
			}
		}
		ackedCount := atomic.Int64{}
		// the first waits for the clients' key exchange, which carry carries on
		send := func(from *Client, to *Client, messageType protocol.MessageType, payload []byte, options ...any) {
			packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, 1, payload)
			frame := &protocol.Frame{MessageType: messageType, Raw: true, MessageBytes: MessagePoolCopy(packet)}
			go func() {
				if !from.SendMultiWithTimeout([]*protocol.Frame{frame}, to.ClientId(), func(err error) {
					if err == nil {
						ackedCount.Add(1)
					}
				}, 5*time.Second, append(options, TransferKey{LogicalLane: 1})...) {
					MessagePoolReturn(frame.MessageBytes)
					t.Error("the message was refused at its sender")
				}
			}()
			synctest.Wait()
		}
		packet := bytes.Repeat([]byte{0x58}, 1240)
		send(f.sender, f.receiver, protocol.MessageType_IpIpPacketFromProvider, packet)
		carry(2 * time.Second)
		for range 2 {
			send(f.receiver, f.sender, protocol.MessageType_IpIpPacketToProvider, nil, NoBudget(), DeliverImmediately())
			carry(2 * time.Second)
		}
		if peer := f.receiveSequence().refusedPeer(); ackedCount.Load() != 3 || peer == nil || !peer.askable.Load() {
			t.Fatalf("premise: %d of 3 opening messages acknowledged", ackedCount.Load())
		}

		const messageCount = 6
		filledBytes := root.Available()
		if !filler.TryReserve(filledBytes) {
			t.Fatal("premise: the root refused the other owner")
		}
		refusals := f.receiver.receivePackDecodeOwnerRefusalCount.Load()
		for range messageCount {
			send(f.sender, f.receiver, protocol.MessageType_IpIpPacketFromProvider, packet)
		}
		carry(50 * time.Millisecond)
		refusals = f.receiver.receivePackDecodeOwnerRefusalCount.Load() - refusals
		filler.Release(filledBytes)
		if refusals != messageCount || ackedCount.Load() != 3 {
			t.Fatalf("premise: %d of %d messages refused", refusals, messageCount)
		}
		carry(200 * time.Millisecond)
		if asked := f.sender.SendRecoveryStats().SendEvictionResendCount; asked != messageCount || plainAskCount != 0 || ackedCount.Load() != 3+messageCount {
			t.Fatalf("of %d refused messages the sender was asked for %d, %d of them in plaintext, and %d arrived",
				messageCount, asked, plainAskCount, ackedCount.Load()-3)
		}
	})
}

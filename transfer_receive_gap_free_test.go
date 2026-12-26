// One exit stops in the middle of a download: the packets it still sends come
// after ones that never do, so none of them can be delivered. They used to fill
// the memory all exits share, and pages through the other exits stood still
// until the stopped one was given up. A signed public H1 sender and an
// iOS-shaped receiver, as in the root cut head tests; every transition is a
// synctest wait boundary.
package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// The transfer root of a device with a memory target of 32 MiB, a limit it was
// lowered to on a phone, and what a sequence behind a gap leaves the others
// there. As a part of the lowered limit instead of the root's nominal total the
// room would come to less than the least there is (ReceiveGapFreeMinByteCount),
// and nothing would be left free.
const (
	receiveGapFreeTestRootByteCount  = ByteCount(7338 * 1024)
	receiveGapFreeTestLimitByteCount = ByteCount(4357 * 1024)
	receiveGapFreeTestByteCount      = ByteCount(32 * 1024)
)

// One raw 1280-byte packet to the consumer on a lane of its own, whose Packs
// before after were written earlier.
func (self *receiveRootCutFixture) sendOnLane(lane uint32, number int, after uint64) *windowRoundFrame {
	self.t.Helper()
	frame := self.packetFrame(number)
	if !self.sender.SendWithTimeout(frame, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedCount++
		}
	}, time.Second, TransferKey{LogicalLane: lane}) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatal("the sender refused a Pack inside its window")
	}
	for range cap(self.senderOut) {
		wire := self.take(self.senderOut)
		if wire.pack == nil {
			self.t.Fatal("the sender wrote something other than a Pack")
		}
		if wire.pack.LogicalLane != lane {
			self.heldFrames = append(self.heldFrames, wire)
			continue
		}
		// the sequence's signed opening is ordinary protocol traffic
		if len(wire.pack.Frames) == 0 {
			self.forward(wire, self.receiverIn)
			self.acknowledge()
			continue
		}
		if after < wire.pack.SequenceNumber {
			return wire
		}
		self.heldFrames = append(self.heldFrames, wire)
	}
	self.t.Fatal("the Pack was hidden behind a full route")
	return nil
}

// The receiver of the sender's other lane.
func (self *receiveRootCutFixture) otherReceiveSequence(one *ReceiveSequence) *ReceiveSequence {
	self.t.Helper()
	synctest.Wait()
	self.receiver.receiveBuffer.mutex.Lock()
	defer self.receiver.receiveBuffer.mutex.Unlock()
	for _, sequence := range self.receiver.receiveBuffer.receiveSequences {
		if sequence != one && sequence.source.SourceId == self.sender.ClientId() {
			return sequence
		}
	}
	self.t.Fatal("the other lane has no receiver")
	return nil
}

// Two Packs of a download are lost. What arrives after them is held until the
// next one no longer fits. Before the fix that took all of the root the other
// owners left, and messages of another lane, each of which is delivered as it
// arrives, waited until the gap closed: all of them at the whole root, and under
// a lowered limit all but the first of those that arrived together. A sequence
// behind a gap now leaves room for them. The room is not lost to the download
// itself: a third Pack lost further on, which fills a later hole, costs more than
// the hold's promise for all three and is taken into the room, and so is the
// second one. The first one delivers the hold, and the refused message arrives in
// its turn. Nothing held is given up for any of this.
func TestReceiveGapLeavesRoomForOtherLanes(t *testing.T) {
	for _, test := range []struct {
		name           string
		limitByteCount ByteCount
	}{
		{"whole root", receiveGapFreeTestRootByteCount},
		{"lowered limit", receiveGapFreeTestLimitByteCount},
	} {
		t.Run(test.name, func(t *testing.T) { testReceiveGapLeavesRoomForOtherLanes(t, test.limitByteCount) })
	}
}

func testReceiveGapLeavesRoomForOtherLanes(t *testing.T, limitByteCount ByteCount) {
	const otherCount = 3
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		root := NewTransferMemoryBudget(receiveGapFreeTestRootByteCount)
		f := newReceiveRootCutFixtureUnder(t, root, root)
		sequence := f.receiveSequence()
		before := f.receiver.ReceiveStats()
		last := f.sendOnLane(2, 1, 0)
		f.forward(last, f.receiverIn)
		f.acknowledge()
		otherSequence := f.otherReceiveSequence(sequence)
		if f.deliveredCount != 2 || f.ackedCount != 2 || f.root.UsedByteCount() != 0 {
			t.Fatal("the other lane's first message was not delivered and released")
		}

		// what the root's other owners keep leaves the lanes 80 KiB
		f.root.SetTotalByteCount(limitByteCount)
		foreign := NewTransferMemoryBudgetWithParent(receiveGapFreeTestRootByteCount, f.root)
		foreignByteCount := limitByteCount - 80*1024
		if !foreign.TryReserve(foreignByteCount) {
			t.Fatal("premise: the root refused the foreign owner")
		}
		defer foreign.Release(foreignByteCount)

		first, second := f.send(1, 6), f.send(2, 6)
		var later, refused *windowRoundFrame
		heldCount := 0
		for slot := 3; refused == nil && slot < 50; slot++ {
			if slot == 5 {
				later = f.send(slot, 5)
				continue
			}
			tail := f.send(slot, 1)
			f.forward(tail, f.receiverIn)
			if f.refusals() == 0 {
				heldCount++
			} else {
				refused = tail
			}
		}
		usedByteCount := f.root.UsedByteCount()
		if refused == nil || heldCount < 3 || sequence.receiveQueue.Len() != heldCount {
			t.Fatalf("premise: the download did not fill its room: refused=%d held=%d of %d root=%d of %d",
				f.refusals(), sequence.receiveQueue.Len(), heldCount, usedByteCount, limitByteCount)
		}

		// messages through another exit arrive together while the gap is open
		others := []*windowRoundFrame{}
		for number := range otherCount {
			last = f.sendOnLane(2, 2+number, last.pack.SequenceNumber)
			others = append(others, last)
		}
		admitted := f.forwardRound(otherSequence, others, nil)
		if admitted != otherCount || f.deliveredCount != 2+otherCount {
			t.Fatalf("messages of another lane waited for the open gap: admitted=%d of %d delivered=%d held=%d root=%d of %d",
				admitted, otherCount, f.deliveredCount-2, sequence.receiveQueue.Len(), usedByteCount, limitByteCount)
		}
		if limitByteCount-receiveGapFreeTestByteCount < usedByteCount || f.root.UsedByteCount() != usedByteCount {
			t.Fatalf("the download took the room of the others: root=%d then %d of %d",
				usedByteCount, f.root.UsedByteCount(), limitByteCount)
		}

		// what is reserved for the lost Packs does not pay for the first to come
		for index, pack := range []*windowRoundFrame{later, second} {
			f.forward(pack, f.receiverIn)
			if f.refusals() != 1 || sequence.receiveQueue.Len() != heldCount+1+index ||
				f.root.UsedByteCount() <= limitByteCount-receiveGapFreeTestByteCount {
				t.Fatalf("lost Pack %d was not taken into the room: refusals=%d held=%d root=%d of %d",
					index, f.refusals(), sequence.receiveQueue.Len(), f.root.UsedByteCount(), limitByteCount)
			}
		}
		f.forward(first, f.receiverIn)
		f.acknowledge()
		f.forward(f.naturalRetry(refused), f.receiverIn)
		f.acknowledge()
		after := f.receiver.ReceiveStats()
		if want := 2 + otherCount + 17 + heldCount + 1; f.deliveredCount != want || f.root.UsedByteCount() != foreignByteCount ||
			after.ReceiveQueueTentativeEvictionCount != before.ReceiveQueueTentativeEvictionCount {
			t.Fatalf("the download did not go on: delivered=%d of %d root=%d evicted=%d",
				f.deliveredCount, want, f.root.UsedByteCount(),
				after.ReceiveQueueTentativeEvictionCount-before.ReceiveQueueTentativeEvictionCount)
		}
		t.Logf("[receive-gap-free] held=%d root=%d of %d", heldCount, usedByteCount, limitByteCount)
	})
}

// The limit of a large root has fallen very far when a Pack of a download is
// lost. As a part of the root alone, the room for the other lanes would be more
// than that limit: every Pack after the lost one would be refused, and the
// download would go on one Pack a retransmission. They are held, and are
// delivered with the lost one.
func TestReceiveGapHoldsMessagesUnderAVeryLowLimit(t *testing.T) {
	const tailCount = 10
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		root := NewTransferMemoryBudget(64 * 1024 * 1024)
		f := newReceiveRootCutFixtureUnder(t, root, root)
		sequence := f.receiveSequence()
		f.root.SetTotalByteCount(256 * 1024)
		lost := f.send(1, 1)
		for slot := range tailCount {
			f.forward(f.send(2+slot, 1), f.receiverIn)
		}
		if f.refusals() != 0 || sequence.receiveQueue.Len() != tailCount || f.deliveredCount != 1 {
			t.Fatalf("the Packs after the lost one were not held: refused=%d held=%d of %d root=%d of %d",
				f.refusals(), sequence.receiveQueue.Len(), tailCount, f.root.UsedByteCount(), f.root.TotalByteCount())
		}
		f.forward(lost, f.receiverIn)
		f.acknowledge()
		if want := 1 + 1 + tailCount; f.deliveredCount != want || f.root.UsedByteCount() != 0 {
			t.Fatalf("the download did not go on: delivered=%d of %d root=%d", f.deliveredCount, want, f.root.UsedByteCount())
		}
	})
}

// Behind a gap a message is refused that the root has room for, because it would
// take what the download leaves the other lanes. Before the fix the receiver saw
// only that there was room, and asked for the message at once. Its copies were
// refused in turn, and with each of them the sender waited longer before the next,
// so the message was still missing when the gap had closed, and the download stood
// still behind it once more. It is now asked for when the gap has closed. One
// refused earlier that fills a later hole may take the room, and is asked for
// behind the gap as before. Whether there is room for a few only is told by what
// there is beside the free room as well.
func TestReceiveGapAsksForNothingItsFreeRoomRefuses(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		root := NewTransferMemoryBudget(receiveGapFreeTestRootByteCount)
		f := &receiveRefusedFixture{receiveRootCutFixture: newReceiveRootCutFixtureUnder(t, root, root), roundTrip: 100 * time.Millisecond}
		f.filler = NewTransferMemoryBudgetWithParent(receiveGapFreeTestRootByteCount, f.root)
		defer func() { f.fillTo(0) }()
		synctest.Wait()
		f.sender.settings.ReceiveBufferSettings.AdvertiseReceiveWindow = true
		f.answer(true)
		f.pump()
		sequence := f.receiveSequence()
		deliveredCount, refusals := f.deliveredCount, f.refusals()
		leave := func(freeByteCount ByteCount) { f.fillTo(f.filledBytes + f.root.Available() - freeByteCount) }
		// The asks of the next look, and the copies they bring to the receiver. What
		// the sender repeats by itself is lost.
		messages := []*windowRoundFrame{}
		look := func() []uint64 {
			f.pass(refusedAskLookInterval)
			numbers, asks := f.asks(messages)
			for len(f.senderOut) != 0 {
				f.drop(f.take(f.senderOut))
			}
			for _, ask := range asks {
				f.forward(ask, f.senderIn)
			}
			for len(f.senderOut) != 0 {
				if wire := f.take(f.senderOut); wire.pack != nil && slices.Contains(numbers, wire.pack.SequenceNumber) {
					f.forward(wire, f.receiverIn)
				} else {
					f.drop(wire)
				}
			}
			return numbers
		}

		requireNoAsk := func(freeByteCount ByteCount) {
			leave(freeByteCount)
			refusals := f.refusals()
			for range 10 {
				if numbers := look(); len(numbers) != 0 || f.refusals() != refusals {
					t.Fatalf("behind the gap the receiver asked for %v, want none: refused=%d free=%d",
						numbers, f.refusals()-refusals, f.root.Available())
				}
			}
		}

		// The first message is lost. The second finds the root full, the third is
		// held, and the fourth meets what the others are left.
		for index, packetCount := range []int{6, 4, 6, 6, 6, 6, 6} {
			messages = append(messages, f.send(1+index, packetCount))
		}
		lost, hole, held, past := messages[0], messages[1], messages[2], messages[3:]
		cost, holeCost := f.cost(held), f.cost(hole)
		leave(0)
		f.forward(hole, f.receiverIn)
		leave(2 * cost)
		f.forward(held, f.receiverIn)
		leave(receiveGapFreeTestByteCount + kib(9))
		f.forward(past[0], f.receiverIn)
		if f.refusals() != refusals+2 || sequence.receiveQueue.Len() != 1 || f.root.Available() < 2*cost+holeCost {
			t.Fatalf("premise: refused=%d of 2 held=%d of 1 free=%d cost=%d",
				f.refusals()-refusals, sequence.receiveQueue.Len(), f.root.Available(), cost)
		}
		if numbers := look(); !slices.Equal(numbers, f.numbers(messages[1:2])) || sequence.receiveQueue.Len() != 2 {
			t.Fatalf("behind the gap the receiver asked for %v, want only %d, which fills a hole: held=%d of 2 free=%d cost=%d",
				numbers, hole.pack.SequenceNumber, sequence.receiveQueue.Len(), f.root.Available(), cost)
		}

		// More are refused. Beside what the others are left there is room for two of
		// the four. Room for a few is soon gone again, so none is asked for.
		leave(0)
		for _, message := range past[1:] {
			f.forward(message, f.receiverIn)
		}
		requireNoAsk(receiveGapFreeTestByteCount + kib(31))
		// Now the receiver asks even while there is room for a few only, but there
		// is none beside what the others are left.
		f.missAnothers()
		requireNoAsk(2*cost + kib(4))

		f.forward(lost, f.receiverIn)
		if numbers := look(); !slices.Equal(numbers, f.numbers(past)) || f.deliveredCount != deliveredCount+6+4+6+4*6 {
			t.Fatalf("with the gap closed the receiver asked for %v, want %v: delivered=%d of %d",
				numbers, f.numbers(past), f.deliveredCount-deliveredCount, 6+4+6+4*6)
		}
	})
}

// The receiver of a download started over and holds a late copy of a message it had
// taken before. The sender's next message is past that copy and closes the gap, as the
// sender has none open before it: its first copy with the contract is delivered as it
// arrives, and what is held goes. Before the fix it counted as one more message behind
// the gap, and every copy was refused for as long as there was only the room that such
// messages leave the other lanes. A message that does wait behind the gap still leaves it.
func TestReceiveGapIsClosedAfterARestartFromTheRoomLeftFree(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		root := NewTransferMemoryBudget(receiveGapFreeTestRootByteCount)
		f := newReceiveRootCutFixtureUnder(t, root, root)
		first, second := f.send(1, 1), f.send(2, 1)
		late := f.naturalRetry(second)
		f.forward(first, f.receiverIn)
		f.forward(second, f.receiverIn)
		f.acknowledge()
		if f.deliveredCount != 3 || f.ackedCount != 3 || late.pack.Head {
			t.Fatalf("premise: delivered=%d acknowledged=%d of 3, the late copy says it is the next: %t", f.deliveredCount, f.ackedCount, late.pack.Head)
		}
		f.receiveSequence().Cancel()
		synctest.Wait()

		next, behind := f.send(3, 1), f.send(4, 1)
		f.forward(late, f.receiverIn)
		sequence := f.receiveSequence()
		if sequence.receiveQueue.Len() != 1 || f.deliveredCount != 3 || !next.pack.Head || behind.pack.Head {
			t.Fatalf("premise: held=%d of 1 delivered=%d of 3, next=%t behind=%t", sequence.receiveQueue.Len(), f.deliveredCount, next.pack.Head, behind.pack.Head)
		}
		foreign := NewTransferMemoryBudgetWithParent(receiveGapFreeTestRootByteCount, f.root)
		foreignByteCount := f.root.Available() - receiveGapFreeTestByteCount
		if !foreign.TryReserve(foreignByteCount) {
			t.Fatal("premise: the root refused the foreign owner")
		}
		defer foreign.Release(foreignByteCount)

		refusals := f.refusals()
		f.forward(behind, f.receiverIn)
		if f.refusals() != refusals+1 || sequence.receiveQueue.Len() != 1 {
			t.Fatalf("a message behind the gap took the room left free: refused=%d held=%d free=%d",
				f.refusals()-refusals, sequence.receiveQueue.Len(), f.root.Available())
		}
		// the first copy brings the sender to repeat the contract, the second has it
		f.forward(next, f.receiverIn)
		f.acknowledge()
		f.forward(f.naturalRetry(next), f.receiverIn)
		f.acknowledge()
		if f.refusals() != refusals+1 || f.deliveredCount != 4 || sequence.receiveQueue.Len() != 0 {
			t.Fatalf("the message that closes the gap waited for the room left free: refused=%d of 1 delivered=%d of 4 held=%d free=%d",
				f.refusals()-refusals, f.deliveredCount, sequence.receiveQueue.Len(), f.root.Available())
		}
		f.forward(f.naturalRetry(behind), f.receiverIn)
		f.acknowledge()
		if f.deliveredCount != 5 || f.root.UsedByteCount() != foreignByteCount {
			t.Fatalf("the download did not go on: delivered=%d of 5 root=%d of %d", f.deliveredCount, f.root.UsedByteCount(), foreignByteCount)
		}
	})
}

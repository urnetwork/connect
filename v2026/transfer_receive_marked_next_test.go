// A message above the expected number that its sender marks as its next counts toward
// the run allowance (ReceiveHeadRunMaxByteCount) where the recovery budget pays for it,
// past a lowered limit or not, on a receiving device as at a provider, and so does what
// its downstream owner takes there.
package connect

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// frame as another message of its sequence.
func (self *windowRoundFixture) anotherMessage(frame *windowRoundFrame, number uint64, marked bool) *windowRoundFrame {
	self.t.Helper()
	pack := proto.Clone(frame.pack).(*protocol.Pack)
	pack.MessageId, pack.SequenceNumber, pack.Head = NewId().Bytes(), number, marked
	copied := &windowRoundFrame{bytes: MessagePoolCopy(frame.bytes)}
	self.heldFrames = append(self.heldFrames, copied)
	rewriteHeldHeadContractWire(self.t, copied, pack)
	return copied
}

// Marked messages come one after the other while the worker still has the first of
// them, and a later message is held. They take at most the allowance past the lowered
// limit, the expected message passes beside them, and every owner returns its part.
func TestProviderMarkedMessagesPassALoweredLimitWithinTheRun(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const markedCount = 22
		f := newMissingRoomFixture(t, 8)
		f.withHeadRecovery()
		sequence := f.receiveSequence()
		limit := sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
		expected := f.naturalRetry(f.front)
		cost, number := f.scanned(expected).retainedByteCount, expected.pack.SequenceNumber
		if number != sequence.nextSequenceNumber || markedCount*cost < limit+4*cost {
			t.Fatalf("premise: message %d of %d bytes, the sequence expects %d", number, cost, sequence.nextSequenceNumber)
		}
		headRun := func() ByteCount {
			f.root.admissionLock.Lock()
			defer f.root.admissionLock.Unlock()
			return ByteCount(sequence.holdPromise.headRunByteCount)
		}

		held := f.anotherMessage(f.behind, number+markedCount+1, false)
		heldId := RequireIdFromBytes(held.pack.MessageId)
		f.forward(held, f.receiverIn)
		if sequence.receiveQueue.GetByMessageId(heldId) == nil {
			t.Fatal("premise: the later message is not held")
		}
		f.lower(0)
		before, refusals := f.root.UsedByteCount(), f.receiver.ReceiveStats().PackHandoffDecodeOwnerRefusalCount

		parked, release := false, make(chan struct{})
		sequence.receiveBufferSettings.receiveOwnerStageForTest = func(actual *ReceiveSequence, _ *decodedPackOwner, stage string) {
			if actual == sequence && stage == "pack_released" && !parked {
				parked = true
				select {
				case <-release:
				case <-sequence.ctx.Done():
				}
			}
		}
		for index := range uint64(markedCount) {
			f.forward(f.anotherMessage(expected, number+1+index, true), f.receiverIn)
		}
		used := f.root.UsedByteCount() - before
		refused := f.receiver.ReceiveStats().PackHandoffDecodeOwnerRefusalCount - refusals
		t.Logf("%d of %d marked messages of %d bytes were refused, the others took %d bytes past the limit, %d of them counted",
			refused, markedCount, cost, used, headRun())
		if !parked || limit < used || used != headRun() || used+cost <= limit {
			t.Errorf("the marked messages took %d bytes past the lowered limit and %d count, want the most that fits %d", used, headRun(), limit)
		}

		counted := headRun()
		f.forward(expected, f.receiverIn)
		if now := f.receiver.ReceiveStats().PackHandoffDecodeOwnerRefusalCount - refusals; now != refused ||
			f.root.UsedByteCount()-before != used+cost || headRun() != counted {
			t.Errorf("the expected message didn't pass beside them: %d refused after %d, %d bytes after %d, %d counted after %d",
				now, refused, f.root.UsedByteCount()-before, used, headRun(), counted)
		}

		// the limit rises again, and the worker goes on
		f.root.SetTotalByteCount(mib(4))
		close(release)
		delivered := 0
		for synctest.Wait(); len(f.tcp.sendItems) != 0; synctest.Wait() {
			(<-f.tcp.sendItems).release()
			delivered++
		}
		if delivered == 0 || headRun() != 0 || sequence.receiveBufferSettings.ReceiveHeadRecoveryBudget.UsedByteCount() != 0 {
			t.Errorf("after %d packets the recovery budget holds %d bytes and %d count, want none", delivered,
				sequence.receiveBufferSettings.ReceiveHeadRecoveryBudget.UsedByteCount(), headRun())
		}
	})
}

// As the test above, for the messages of a download on a receiving device, which take
// nothing more for a downstream owner. Where the expected message and the one after it
// came first, that one and the marked ones share the allowance. There was only room for
// the later message itself, so it isn't acknowledged and nothing is set aside for the
// messages before it. As many messages may wait for the worker as by default.
func TestDeviceMarkedMessagesPassALoweredLimitWithinTheRun(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, afterRun := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			const markedCount = 22
			root := NewTransferMemoryBudget(mib(4))
			f := newReceiveRootCutFixtureUnder(t, root, root, func(receive *ReceiveBufferSettings) {
				settings := DefaultReceiveBufferSettings()
				receive.SequenceBufferSize, receive.H1SequenceBufferSize = settings.SequenceBufferSize, settings.H1SequenceBufferSize
			})
			lost, later := f.send(1, 8), f.send(2, 1)
			f.drop(lost)
			sequence := f.receiveSequence()
			limit := sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
			expected := f.naturalRetry(lost)
			cost, number := f.cost(expected), expected.pack.SequenceNumber
			if number != sequence.nextSequenceNumber || markedCount*cost < limit+4*cost || receiveRootCutLeafByteCount < limit+2*cost {
				t.Fatalf("premise: message %d of %d bytes, the sequence expects %d", number, cost, sequence.nextSequenceNumber)
			}

			held := f.anotherMessage(later, number+markedCount+1, false)
			root.SetTotalByteCount(root.UsedByteCount() + f.cost(held))
			f.forward(held, f.receiverIn)
			if item := sequence.receiveQueue.GetByMessageId(RequireIdFromBytes(held.pack.MessageId)); item == nil || item.committed {
				t.Fatal("premise: the later message is not held, or is acknowledged")
			}
			before, refusals, delivered := root.UsedByteCount(), f.refusals(), f.deliveredCount
			root.SetTotalByteCount(before)

			frames := []*windowRoundFrame{}
			for index := range uint64(markedCount) {
				frames = append(frames, f.anotherMessage(expected, number+1+index, index != 0 || !afterRun))
			}
			if afterRun {
				frames = append([]*windowRoundFrame{expected}, frames...)
				before += cost
			}
			f.forwardRound(sequence, frames, func(admitted int) {
				used, counted := root.UsedByteCount()-before, f.headRun(sequence)
				t.Logf("after the run %t: %d of %d messages of %d bytes passed, those above the expected one took %d bytes past the limit, %d of them counted",
					afterRun, admitted, len(frames), cost, used, counted)
				if count := f.receiver.ReceiveStats().PackHandoffFinalRefusalCount; count != 0 {
					t.Fatalf("premise: there was no place before the worker for %d messages", count)
				}
				if limit < used || used != counted || used+cost <= limit {
					t.Errorf("after the run %t: the messages took %d bytes past the lowered limit and %d count, want the most that fits %d", afterRun, used, counted, limit)
				}
				if !afterRun {
					f.forward(expected, f.receiverIn)
					if f.refusals()-refusals != uint64(len(frames)-admitted) || f.receiver.ReceiveStats().PackHandoffFinalRefusalCount != 0 ||
						root.UsedByteCount()-before != used+cost || f.headRun(sequence) != counted {
						t.Errorf("the expected message didn't pass beside them: %d refused after %d, %d bytes after %d, %d counted after %d",
							f.refusals()-refusals, len(frames)-admitted, root.UsedByteCount()-before, used, f.headRun(sequence), counted)
					}
				}
				// the limit rises again, and the worker goes on
				root.SetTotalByteCount(mib(4))
			})
			if f.deliveredCount == delivered || f.headRun(sequence) != 0 || f.head.UsedByteCount() != 0 {
				t.Errorf("after the run %t: after %d packets the recovery budget holds %d bytes and %d count, want none",
					afterRun, f.deliveredCount-delivered, f.head.UsedByteCount(), f.headRun(sequence))
			}
		})
	}
}

// The receiver of the sender's lane.
func (self *windowRoundFixture) laneSequence(lane uint32) *ReceiveSequence {
	self.t.Helper()
	synctest.Wait()
	self.receiver.receiveBuffer.mutex.Lock()
	defer self.receiver.receiveBuffer.mutex.Unlock()
	for id, sequence := range self.receiver.receiveBuffer.receiveSequences {
		if id.LogicalLane == lane && sequence.source.SourceId == self.sender.ClientId() {
			return sequence
		}
	}
	self.t.Fatalf("lane %d has no receiver", lane)
	return nil
}

// Sends a small message on a lane and takes it from the wire. What opens the lane's
// contract before it is carried over.
func (self *missingRoomFixture) offeredOnLane(lane uint32) *windowRoundFrame {
	self.t.Helper()
	content := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "a"})
	if !self.sender.SendWithTimeout(content, self.receiver.ClientId(), func(error) {}, time.Second, TransferKey{LogicalLane: lane}) {
		MessagePoolReturn(content.MessageBytes)
		self.t.Fatal("the message was not sent")
	}
	for {
		frame := self.take(self.senderOut)
		if frame.pack == nil {
			self.t.Fatal("the sender sent no message")
		}
		if frame.pack.LogicalLane != lane {
			self.heldFrames = append(self.heldFrames, frame)
		} else if len(frame.pack.Frames) != 0 && frame.pack.Frames[0].MessageType == protocol.MessageType_TestSimpleMessage {
			return frame
		} else {
			self.forward(frame, self.receiverIn)
			self.answer()
		}
	}
}

// Fills budget but for leave bytes and returns what it took.
func fillBudgetForTest(t *testing.T, budget *TransferMemoryBudget, leave ByteCount) ByteCount {
	t.Helper()
	byteCount := budget.Available() - leave
	if byteCount < 0 || !budget.TryReserve(byteCount) {
		t.Fatalf("premise: the budget can't be filled, %d bytes are free and %d stay free", budget.Available(), leave)
	}
	return byteCount
}

// The ordinary budget is full, and no limit is lowered. While the worker of one lane
// still has a message, marked ones of that lane come one after the other. They take at
// most the allowance from the recovery budget, and the message that another lane waits
// for finds its room there. With so little room only the first lane that holds a later
// message keeps it, and that of the other one gives way: the same holds whichever it is.
func TestProviderMarkedMessagesLeaveRoomForAnotherLane(t *testing.T) {
	for _, gaveWay := range []bool{false, true} {
		testProviderMarkedMessagesLeaveRoomForAnotherLane(t, gaveWay)
	}
}

func testProviderMarkedMessagesLeaveRoomForAnotherLane(t *testing.T, gaveWay bool) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const markedCount = 22
		f := newMissingRoomFixture(t, 8)
		receive := f.receiver.settings.ReceiveBufferSettings
		rx, limit := receive.ReceiveQueueBudget, receive.ReceiveHeadRunMaxByteCount
		recovery := NewTransferMemoryBudgetWithParent(limit+kib(48), f.root)
		receive.ReceiveHeadRecoveryBudget = recovery
		// as many messages of the new lane may wait for its worker as by default
		receive.SequenceBufferSize = DefaultReceiveBufferSettings().SequenceBufferSize
		f.forward(f.offeredOnLane(2), f.receiverIn)
		f.answer()
		sequence := f.laneSequence(2)
		small := f.offeredOnLane(2)
		f.drop(small)
		expected, missing := f.naturalRetry(small), f.naturalRetry(f.front)
		number := expected.pack.SequenceNumber
		held := f.anotherMessage(expected, number+markedCount+1, false)
		expected.pack.Frames = f.front.pack.Frames
		headRun := func() ByteCount {
			f.root.admissionLock.Lock()
			defer f.root.admissionLock.Unlock()
			return ByteCount(sequence.holdPromise.headRunByteCount)
		}
		if number != sequence.nextSequenceNumber {
			t.Fatalf("premise: message %d, the sequence expects %d", number, sequence.nextSequenceNumber)
		}

		// there is only room for the later message of each lane itself
		messages, other := []*windowRoundFrame{held, f.behind}, f.laneSequence(0)
		if gaveWay {
			slices.Reverse(messages)
		}
		filled := ByteCount(0)
		for _, message := range messages {
			filled += fillBudgetForTest(t, rx, 0)
			room := f.scanned(message).retainedByteCount
			rx.Release(room)
			filled -= room
			f.forward(message, f.receiverIn)
		}
		filled += fillBudgetForTest(t, rx, 0)
		if (sequence.receiveQueue.Len() == 0) != gaveWay || (sequence.gaveWayEnd != 0) != gaveWay ||
			(other.receiveQueue.Len() == 0) == gaveWay || (other.gaveWayEnd != 0) == gaveWay || recovery.UsedByteCount() != 0 {
			t.Fatalf("premise: gave way %t: the lanes hold %d and %d messages, up to %d and %d gave way, the recovery budget holds %d bytes",
				gaveWay, sequence.receiveQueue.Len(), other.receiveQueue.Len(), sequence.gaveWayEnd, other.gaveWayEnd, recovery.UsedByteCount())
		}

		parked, release := false, make(chan struct{})
		receive.receiveOwnerStageForTest = func(actual *ReceiveSequence, _ *decodedPackOwner, stage string) {
			if actual == sequence && stage == "pack_released" && !parked {
				parked = true
				select {
				case <-release:
				case <-sequence.ctx.Done():
				}
			}
		}
		refusals := f.receiver.ReceiveStats().PackHandoffDecodeOwnerRefusalCount
		cost := ByteCount(0)
		for index := range uint64(markedCount) {
			frame := f.anotherMessage(expected, number+1+index, true)
			cost = f.scanned(frame).retainedByteCount
			f.forward(frame, f.receiverIn)
		}
		used, counted, stats := recovery.UsedByteCount(), headRun(), f.receiver.ReceiveStats()
		t.Logf("gave way %t: %d of %d marked messages of %d bytes were refused, the others took %d bytes of the recovery budget, %d of them counted",
			gaveWay, stats.PackHandoffDecodeOwnerRefusalCount-refusals, markedCount, cost, used, counted)
		if !parked || stats.PackHandoffFinalRefusalCount != 0 {
			t.Fatalf("premise: the worker waits %t, there was no place before it for %d messages", parked, stats.PackHandoffFinalRefusalCount)
		}
		if limit < used || used != counted || used+cost <= limit {
			t.Errorf("gave way %t: the marked messages took %d bytes of the recovery budget and %d count, want the most that fits %d", gaveWay, used, counted, limit)
		}
		f.forward(missing, f.receiverIn)
		if !f.arrived() {
			t.Errorf("gave way %t: the message that the other lane waits for was refused, the recovery budget has %d bytes free", gaveWay, recovery.Available())
		}

		rx.Release(filled)
		close(release)
		delivered := 0
		for synctest.Wait(); len(f.tcp.sendItems) != 0; synctest.Wait() {
			(<-f.tcp.sendItems).release()
			delivered++
		}
		if delivered == 0 || headRun() != 0 || recovery.UsedByteCount() != 0 {
			t.Errorf("gave way %t: after %d packets the recovery budget holds %d bytes and %d count, want none", gaveWay, delivered, recovery.UsedByteCount(), headRun())
		}
	})
}

// As the test above on a receiving device. The lane's expected message and the one
// after it come first, and they count nothing.
func TestDeviceMarkedMessagesLeaveRoomForAnotherLane(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const runCount, markedCount = 2, 22
		root := NewTransferMemoryBudget(mib(4))
		f := newReceiveRootCutFixtureUnder(t, root, root, func(receive *ReceiveBufferSettings) {
			settings := DefaultReceiveBufferSettings()
			receive.SequenceBufferSize, receive.H1SequenceBufferSize = settings.SequenceBufferSize, settings.H1SequenceBufferSize
		})
		opening := f.sendOnLane(2, 1, 0)
		f.forward(opening, f.receiverIn)
		f.acknowledge()
		sequence := f.laneSequence(2)
		limit := sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
		small := f.sendOnLane(2, 2, opening.pack.SequenceNumber)
		f.drop(small)
		lost, later := f.send(1, 8), f.send(2, 1)
		f.drop(lost)
		expected, missing := f.naturalRetry(small), f.naturalRetry(lost)
		number := expected.pack.SequenceNumber
		held := f.anotherMessage(expected, number+runCount+markedCount, false)
		expected.pack.Frames = lost.pack.Frames
		frames := []*windowRoundFrame{}
		for index := range uint64(runCount + markedCount) {
			frames = append(frames, f.anotherMessage(expected, number+index, runCount <= index))
		}
		cost := f.cost(frames[0])
		if number != sequence.nextSequenceNumber || markedCount*cost < limit+4*cost || f.head.TotalByteCount() < limit+(runCount+1)*cost {
			t.Fatalf("premise: message %d of %d bytes, the sequence expects %d", number, cost, sequence.nextSequenceNumber)
		}

		// there is only room for the later message of each lane itself
		filled := ByteCount(0)
		for _, message := range []*windowRoundFrame{held, later} {
			filled += fillBudgetForTest(t, f.rx, 0)
			room := f.cost(message)
			f.rx.Release(room)
			filled -= room
			f.forward(message, f.receiverIn)
		}
		filled += fillBudgetForTest(t, f.rx, 0)
		if sequence.receiveQueue.Len() != 1 || f.laneSequence(1).receiveQueue.Len() != 1 || f.head.UsedByteCount() != 0 {
			t.Fatalf("premise: the lanes hold %d and %d messages, the recovery budget %d bytes",
				sequence.receiveQueue.Len(), f.laneSequence(1).receiveQueue.Len(), f.head.UsedByteCount())
		}

		f.forwardRound(sequence, frames, func(admitted int) {
			used, counted := f.head.UsedByteCount(), f.headRun(sequence)
			t.Logf("%d of %d messages of %d bytes passed and took %d bytes of the recovery budget, %d of them counted", admitted, len(frames), cost, used, counted)
			if count := f.receiver.ReceiveStats().PackHandoffFinalRefusalCount; count != 0 {
				t.Fatalf("premise: there was no place before the worker for %d messages", count)
			}
			if marked := used - runCount*cost; limit < marked || marked != counted || marked+cost <= limit {
				t.Errorf("the marked messages took %d bytes of the recovery budget and %d count, want the most that fits %d", marked, counted, limit)
			}
			refusals, delivered := f.refusals(), f.deliveredCount
			f.forward(missing, f.receiverIn)
			if f.refusals() != refusals || f.deliveredCount != delivered+8+1 {
				t.Errorf("the message that the other lane waits for was refused, the recovery budget has %d bytes free", f.head.Available())
			}
			f.rx.Release(filled)
		})
		if f.headRun(sequence) != 0 || f.head.UsedByteCount() != 0 {
			t.Errorf("the recovery budget holds %d bytes and %d count, want none", f.head.UsedByteCount(), f.headRun(sequence))
		}
	})
}

// A sequence without its worker, at a provider or on a receiving device. It expects
// number 1 and holds one far above. Every message is decoded and prepaid by the real
// functions.
type markedNextFixture struct {
	t                  *testing.T
	root, rx, recovery *TransferMemoryBudget
	buffer             *ReceiveBuffer
	sequence           *ReceiveSequence
	path               TransferPath
	sequenceId         Id
	frames             []*protocol.Frame
	owners             []*decodedPackOwner
}

func newMarkedNextFixture(t *testing.T, provider bool) *markedNextFixture {
	t.Helper()
	root := NewTransferMemoryBudget(mib(4))
	settings := DefaultReceiveBufferSettings()
	settings.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(mib(1), root)
	settings.ReceiveHeadRecoveryBudget = NewTransferMemoryBudgetWithParent(mib(1), root)
	settings.ReceiveQueueRetainedByteAccounting = true
	settings.ReceiveHoldPolicy = ReceiveHoldCommittedPrefix
	client := &Client{}
	client.reliableProviderIngress.Store(provider)
	t.Cleanup(func() {
		if root.UsedByteCount() != 0 {
			t.Errorf("%d bytes are left", root.UsedByteCount())
		}
	})
	self := &markedNextFixture{t: t, root: root, rx: settings.ReceiveQueueBudget, recovery: settings.ReceiveHeadRecoveryBudget,
		buffer: &ReceiveBuffer{client: client, receiveBufferSettings: settings}, frames: markedNextFrames(t, provider)}
	return self.another()
}

// Another such sequence with the same budgets.
func (self *markedNextFixture) another() *markedNextFixture {
	settings := self.buffer.receiveBufferSettings
	queue := newReceiveQueue(nil, 0)
	queue.budget, queue.lifetimeBudget = settings.ReceiveQueueBudget, true
	ctx, cancel := context.WithCancel(context.Background())
	other := *self
	other.owners = nil
	other.sequence = &ReceiveSequence{ctx: ctx, client: self.buffer.client, receiveQueue: queue, receiveBufferSettings: settings,
		nextSequenceNumber: 1, receiveContract: &sequenceContract{}, closeNotify: make(chan struct{}, 1)}
	other.path, other.sequenceId = TransferPath{SourceId: NewId(), DestinationId: NewId()}, NewId()
	// a promise without bytes, so that no message is paid from it
	other.sequence.settleHoldPromise(true, 1<<20, 0)
	self.t.Cleanup(func() {
		cancel()
		other.giveBack()
		other.sequence.releaseHoldPromise()
		if other.sequence.hasReceiveIngress() {
			self.t.Error("a message is left")
		}
	})
	return &other
}

// Nothing is held any more: what was gave way to a missing message.
func (self *markedNextFixture) giveWay() {
	self.sequence.settleHoldPromise(false, 0, 0)
	self.sequence.gaveWayEnd = 1 << 20
}

// Two packets of a connection, to a provider or from one.
func markedNextFrames(t *testing.T, toProvider bool) []*protocol.Frame {
	t.Helper()
	frames := []*protocol.Frame{}
	for range 2 {
		packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, 101, make([]byte, 1240))
		frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider, Raw: true, MessageBytes: packet}
		if toProvider {
			var err error
			if frame, err = ipPacketToProviderFrame(packet, DefaultProtocolVersion); err != nil || !frame.Raw {
				t.Fatal("the packet is not a raw one")
			}
		}
		frames = append(frames, frame)
	}
	return frames
}

// Takes one message as the decoder does. Nil: refused.
func (self *markedNextFixture) take(number uint64, marked bool) *decodedPackOwner {
	self.t.Helper()
	encoded := &sendPackFrame{messageId: NewId(), sequenceId: self.sequenceId, sequenceNumber: number, head: marked, frames: self.frames}
	carrier := MessagePoolCopy(receiveMemoryScanTestWire(self.path, encoded.appendPack(nil), false))
	defer MessagePoolReturn(carrier)
	scan, status := scanReceiveMemoryPack(carrier, self.path)
	if status != receiveMemoryPackScanReady || scan.head != marked || scan.sequenceNumber != number {
		self.t.Fatal("the message can't be read")
	}
	owner := self.buffer.takeReceiveMemoryOwner(self.sequence, scan.messageId, number, scan.retainedByteCount, scan.head)
	if owner == nil {
		owner = self.buffer.takeReceiveHeadRecoveryOwner(self.sequence, scan)
	}
	if owner == nil {
		return nil
	}
	owner.receiveItem.decodedOwner = owner
	if _, ok := decodePackOwned(carrier[scan.packOffset:scan.packOffset+scan.packByteCount], owner); !ok {
		self.t.Fatal("the message can't be decoded")
	}
	owner.receivePack.Pack = &owner.pack
	owner.receiveItem.ack, owner.receiveItem.head = true, owner.pack.Head
	owner.receiveItem.frames, owner.receiveItem.messageByteCount = owner.pack.Frames, scan.messageByteCount
	if !self.sequence.bindReceiveMemoryOwner(&owner.receivePack) {
		self.t.Fatal("the message lost its sequence")
	}
	self.owners = append(self.owners, owner)
	return owner
}

// Takes the room of the message's downstream owner, as the worker does.
func (self *markedNextFixture) grow(owner *decodedPackOwner) bool {
	return self.sequence.prepareReceiveDeliveryCredit(&owner.receiveItem)
}

func (self *markedNextFixture) giveBack() {
	for _, owner := range self.owners {
		owner.receiveItem.messagePoolReturn()
	}
	self.owners = nil
}

func (self *markedNextFixture) headRun() ByteCount {
	return ByteCount(self.sequence.holdPromise.headRunByteCount)
}

// The marked messages' own room and their downstream owners' count together, and the
// expected message takes both beside a full allowance. What moved on from a message
// doesn't stay counted once it returns. The same holds where the later messages gave way
// to a missing one and nothing is held any more.
func TestMarkedMessagesTakeTheirWholeRoomFromTheRun(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, gaveWay := range []bool{false, true} {
		testMarkedMessagesTakeTheirWholeRoomFromTheRun(t, gaveWay)
	}
}

func testMarkedMessagesTakeTheirWholeRoomFromTheRun(t *testing.T, gaveWay bool) {
	t.Helper()
	f := newMarkedNextFixture(t, true)
	if gaveWay {
		f.giveWay()
	}
	limit := f.sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
	f.root.SetTotalByteCount(0)
	complete, refused, most := 0, 0, ByteCount(0)
	// none of them is the expected one
	for number := uint64(3); number < 3+2*64; number += 2 {
		if owner := f.take(number, true); owner == nil {
			refused++
		} else if f.grow(owner) {
			complete++
			most = max(most, owner.receiveItem.QueueByteCount())
		}
	}
	used := f.root.UsedByteCount()
	t.Logf("gave way %t: %d messages of at most %d bytes are complete, %d were refused, %d bytes are past the limit", gaveWay, complete, most, refused, used)
	if complete == 0 || limit < used || used != f.headRun() || used+most <= limit {
		t.Errorf("gave way %t: the marked messages hold %d bytes past the lowered limit and %d count, want the most that fits %d", gaveWay, used, f.headRun(), limit)
	}

	counted := f.headRun()
	if owner := f.take(1, false); owner == nil || !f.grow(owner) {
		t.Error("the expected message was refused beside them")
	} else if f.headRun() != counted || f.root.UsedByteCount() != used+owner.receiveItem.QueueByteCount() {
		t.Errorf("the expected message changed the count from %d to %d", counted, f.headRun())
	}

	moved := NewTransferMemoryBudgetWithParent(mib(1), f.root)
	item := &f.owners[0].receiveItem
	bytes := item.deliveryPrepaid
	if bytes <= 0 || !item.memoryBudget.tryMoveReservation(moved, bytes) {
		t.Fatal("premise: the first message has nothing to move on")
	}
	item.deliveryPrepaid, item.queueByteCount = 0, item.queueByteCount-bytes
	f.giveBack()
	if f.headRun() != 0 || f.root.UsedByteCount() != bytes {
		t.Errorf("%d bytes count after the messages returned, and %d are held", f.headRun(), f.root.UsedByteCount())
	}
	moved.Release(bytes)
}

// Messages that were admitted before the limit was lowered move to the recovery budget
// for the room of their downstream owners, and count there with all that they hold.
func TestMarkedMessagesAdmittedBeforeTheCutGrowWithinTheRun(t *testing.T) {
	assertMessagePoolOwnership(t)
	f := newMarkedNextFixture(t, true)
	limit := f.sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
	for number := uint64(3); number < 3+2*64; number += 2 {
		if owner := f.take(number, true); owner == nil || owner.receiveItem.memoryBudget != f.rx {
			t.Fatalf("premise: message %d was not admitted as an ordinary one", number)
		}
	}
	before := f.root.UsedByteCount()
	f.root.SetTotalByteCount(before)
	complete, most := 0, ByteCount(0)
	for _, owner := range f.owners {
		held := owner.receiveItem.QueueByteCount()
		if f.grow(owner) {
			complete++
			most = max(most, owner.receiveItem.QueueByteCount())
		} else if owner.receiveItem.memoryBudget != f.rx || owner.receiveItem.QueueByteCount() != held || owner.receiveItem.headRun {
			t.Error("a refused message changed what it holds")
		}
	}
	used, past := f.recovery.UsedByteCount(), f.root.UsedByteCount()-before
	t.Logf("%d of %d messages moved with up to %d bytes, %d bytes in all and %d past the limit", complete, len(f.owners), most, used, past)
	if complete == 0 || limit < used || used != f.headRun() || used+most <= limit || past <= 0 {
		t.Errorf("the marked messages hold %d bytes of the recovery budget and %d count, want the most that fits %d", used, f.headRun(), limit)
	}
	f.giveBack()
	if f.headRun() != 0 || f.root.UsedByteCount() != 0 {
		t.Errorf("%d bytes count after the messages returned, and %d are held", f.headRun(), f.root.UsedByteCount())
	}
}

// Without a lowered limit marked messages count nothing in the ordinary budget. They do
// where the recovery budget pays for them: beside a full ordinary one, or moved there
// for their downstream owners. The expected message of another sequence, and what its
// downstream owner takes, then still find room.
func TestMarkedMessagesTakeTheRecoveryBudgetWithinTheRun(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, test := range []struct {
		name                            string
		provider, full, filled, gaveWay bool
	}{
		{"at a provider, room in the ordinary budget", true, false, false, false},
		{"at a provider, a full ordinary budget", true, true, false, false},
		{"at a provider, an ordinary budget full after them", true, false, true, false},
		{"at a provider that holds nothing any more, a full ordinary budget", true, true, false, true},
		{"at a provider that holds nothing any more, an ordinary budget full after them", true, false, true, true},
		{"on a device, room in the ordinary budget", false, false, false, false},
		{"on a device, a full ordinary budget", false, true, false, false},
	} {
		f := newMarkedNextFixture(t, test.provider)
		if test.gaveWay {
			f.giveWay()
		}
		limit := f.sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
		f.recovery.SetTotalByteCount(limit + kib(16))
		filled := ByteCount(0)
		if test.full {
			filled += fillBudgetForTest(t, f.rx, 0)
		}
		complete, most := 0, ByteCount(0)
		grow := func(owner *decodedPackOwner) {
			if f.grow(owner) {
				complete++
				most = max(most, owner.receiveItem.QueueByteCount())
			}
		}
		for number := uint64(3); number < 3+2*64; number += 2 {
			if owner := f.take(number, true); owner != nil && !test.filled {
				grow(owner)
			}
		}
		if test.filled {
			filled += fillBudgetForTest(t, f.rx, 0)
			for _, owner := range f.owners {
				grow(owner)
				// what it moved over from is free again, and stays taken
				filled += fillBudgetForTest(t, f.rx, 0)
			}
		}
		used := f.recovery.UsedByteCount()
		t.Logf("%s: %d messages came in, %d of at most %d bytes are complete, %d bytes are in the recovery budget and %d count",
			test.name, len(f.owners), complete, most, used, f.headRun())
		if !test.full && !test.filled {
			if complete != 64 || used != 0 || f.headRun() != 0 {
				t.Errorf("%s: %d messages are complete, %d bytes are in the recovery budget and %d count", test.name, complete, used, f.headRun())
			}
		} else if complete == 0 || limit < used || used != f.headRun() || used+most <= limit {
			t.Errorf("%s: the marked messages hold %d bytes of the recovery budget and %d count, want the most that fits %d", test.name, used, f.headRun(), limit)
		}
		other := f.another()
		if owner := other.take(1, false); owner == nil || !other.grow(owner) {
			t.Errorf("%s: the expected message of another sequence was refused, the recovery budget has %d bytes free", test.name, f.recovery.Available())
		} else if other.headRun() != 0 {
			t.Errorf("%s: %d bytes of the expected message count", test.name, other.headRun())
		}
		other.giveBack()
		f.giveBack()
		if f.headRun() != 0 || f.recovery.UsedByteCount() != 0 {
			t.Errorf("%s: %d bytes count after the messages returned, and %d are held", test.name, f.headRun(), f.recovery.UsedByteCount())
		}
		f.rx.Release(filled)
	}
}

// On a receiving device a message takes nothing more past the limit once it is in: the
// messages of a download have no downstream owner to pay for, and one meant for a
// provider doesn't get its owner's room there.
func TestDeviceMessagesTakeNothingMorePastTheLimit(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, toProvider := range []bool{false, true} {
		f := newMarkedNextFixture(t, false)
		f.frames = markedNextFrames(t, toProvider)
		limit := f.sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
		// a device takes one for a provider only under the limit
		if !toProvider {
			f.root.SetTotalByteCount(0)
		}
		refused, cost := 0, ByteCount(0)
		for number := uint64(3); number < 3+2*64; number += 2 {
			if owner := f.take(number, true); owner == nil {
				refused++
			} else if cost = owner.receiveItem.QueueByteCount(); (owner.receiveItem.memoryBudget == f.recovery) == toProvider {
				t.Fatalf("to a provider %t: premise: message %d is in the other budget", toProvider, number)
			}
		}
		used := f.root.UsedByteCount()
		t.Logf("to a provider %t: %d messages of %d bytes are in, %d were refused, %d bytes are past the limit", toProvider, len(f.owners), cost, refused, f.headRun())
		if toProvider && refused != 0 || !toProvider && (limit < used || used != f.headRun() || used+cost <= limit) {
			t.Errorf("to a provider %t: the marked messages hold %d bytes and %d count, the limit is %d", toProvider, used, f.headRun(), limit)
		}
		f.root.SetTotalByteCount(0)
		counted := f.headRun()
		for _, owner := range f.owners {
			item := &owner.receiveItem
			if f.grow(owner) == toProvider || item.growReceiveMemory(64) || f.sequence.recoverProviderReceiveDeliveryCredit(item, 64) || item.QueueByteCount() != cost {
				t.Fatalf("to a provider %t: message %d took more, it has %d bytes after %d", toProvider, item.sequenceNumber, item.QueueByteCount(), cost)
			}
		}
		if f.root.UsedByteCount() != used || f.headRun() != counted {
			t.Errorf("to a provider %t: %d bytes are held after %d, and %d count after %d", toProvider, f.root.UsedByteCount(), used, f.headRun(), counted)
		}
		f.giveBack()
		if f.headRun() != 0 || f.root.UsedByteCount() != 0 {
			t.Errorf("to a provider %t: %d bytes count after the messages returned, and %d are held", toProvider, f.headRun(), f.root.UsedByteCount())
		}
	}
}

// Memory lacks a part of a message, and the room that its sequence keeps for a missing
// one gives that part. All of a marked message counts, and one that the allowance
// refuses leaves the kept room as it was. The expected message counts nothing. Once the
// message returned and its sequence ended, nothing is held in any of the budgets.
func TestMarkedMessagesPaidFromTheKeptRoomCount(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, test := range []struct {
		name         string
		provider     bool
		number       uint64
		allowance    func(own ByteCount, whole ByteCount) ByteCount
		taken, grown bool
	}{
		{"at a provider, room for the whole message", true, 3, func(own ByteCount, whole ByteCount) ByteCount { return whole }, true, true},
		{"at a provider, a byte less", true, 3, func(own ByteCount, whole ByteCount) ByteCount { return whole - 1 }, true, false},
		{"at a provider, a byte less than its own room", true, 3, func(own ByteCount, whole ByteCount) ByteCount { return own - 1 }, false, false},
		{"at a provider, the expected message", true, 1, func(own ByteCount, whole ByteCount) ByteCount { return 0 }, true, true},
		{"on a device, room for the whole message", false, 3, func(own ByteCount, whole ByteCount) ByteCount { return whole }, true, true},
		{"on a device, a byte less", false, 3, func(own ByteCount, whole ByteCount) ByteCount { return whole - 1 }, false, false},
		{"on a device, the expected message", false, 1, func(own ByteCount, whole ByteCount) ByteCount { return 0 }, true, true},
	} {
		marked := test.number != 1
		sizes := newMarkedNextFixture(t, test.provider)
		owner := sizes.take(test.number, marked)
		if owner == nil {
			t.Fatalf("%s: premise: a message was refused with all budgets empty", test.name)
		}
		own := owner.receiveItem.QueueByteCount()
		if !sizes.grow(owner) {
			t.Fatalf("%s: premise: a message is incomplete with all budgets empty", test.name)
		}
		whole := owner.receiveItem.QueueByteCount()
		sizes.giveBack()

		f := newMarkedNextFixture(t, test.provider)
		f.sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount = test.allowance(own, whole)
		part := own / 4
		kept := 2 * part
		f.sequence.settleHoldPromise(true, 1<<20, kept)
		ordinary := fillBudgetForTest(t, f.rx, 0)
		beside := fillBudgetForTest(t, f.root, own-part)
		check := func(step string, taken bool, bytes ByteCount) {
			t.Helper()
			if taken {
				kept -= part
			}
			counted := bytes
			if !marked {
				counted = 0
			}
			if promise := &f.sequence.holdPromise; promise.reservedByteCount != kept || f.recovery.UsedByteCount() != bytes || f.headRun() != counted {
				t.Errorf("%s, %s: %d bytes are kept, %d are in the recovery budget and %d count, want %d, %d and %d",
					test.name, step, promise.reservedByteCount, f.recovery.UsedByteCount(), f.headRun(), kept, bytes, counted)
			}
		}
		if owner = f.take(test.number, marked); (owner != nil) != test.taken {
			t.Errorf("%s: the message came in %t, want %t", test.name, owner != nil, test.taken)
		} else if owner == nil {
			check("refused", false, 0)
		} else {
			check("taken", true, own)
			if own < whole {
				f.root.Release(whole - own - part)
				beside -= whole - own - part
				if grown := f.grow(owner); grown != test.grown {
					t.Errorf("%s: the message is complete %t, want %t", test.name, grown, test.grown)
				} else if grown {
					check("complete", true, whole)
				} else {
					check("incomplete", false, own)
				}
			}
		}
		f.giveBack()
		f.rx.Release(ordinary)
		f.root.Release(beside)
		f.sequence.releaseHoldPromise()
		if f.headRun() != 0 || f.recovery.UsedByteCount() != 0 || f.rx.UsedByteCount() != 0 || f.root.UsedByteCount() != 0 ||
			f.rx.keptRoomCount != 0 || f.root.keptRoomCount != 0 {
			t.Errorf("%s: after the end %d bytes count, the recovery budget holds %d, the ordinary one %d and the root %d, %d and %d sequences keep room",
				test.name, f.headRun(), f.recovery.UsedByteCount(), f.rx.UsedByteCount(), f.root.UsedByteCount(), f.rx.keptRoomCount, f.root.keptRoomCount)
		}
	}
}

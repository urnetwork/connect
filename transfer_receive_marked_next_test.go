// A message above the expected number that its sender marks as its next counts toward
// the run allowance (ReceiveHeadRunMaxByteCount) where it passes a lowered limit, and
// so does what its downstream owner takes there.
package connect

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/protocol"
	"google.golang.org/protobuf/proto"
)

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
		// frame as another message of its sequence
		another := func(frame *windowRoundFrame, number uint64, marked bool) *windowRoundFrame {
			pack := proto.Clone(frame.pack).(*protocol.Pack)
			pack.MessageId, pack.SequenceNumber, pack.Head = NewId().Bytes(), number, marked
			copied := &windowRoundFrame{bytes: MessagePoolCopy(frame.bytes)}
			f.heldFrames = append(f.heldFrames, copied)
			rewriteHeldHeadContractWire(t, copied, pack)
			return copied
		}
		headRun := func() ByteCount {
			f.root.admissionLock.Lock()
			defer f.root.admissionLock.Unlock()
			return ByteCount(sequence.holdPromise.headRunByteCount)
		}

		held := another(f.behind, number+markedCount+1, false)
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
			f.forward(another(expected, number+1+index, true), f.receiverIn)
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

// A provider's sequence without its worker. It expects number 1 and holds one far
// above. Every message is decoded and prepaid by the real functions.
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

func newMarkedNextFixture(t *testing.T) *markedNextFixture {
	t.Helper()
	root := NewTransferMemoryBudget(mib(4))
	settings := DefaultReceiveBufferSettings()
	settings.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(mib(1), root)
	settings.ReceiveHeadRecoveryBudget = NewTransferMemoryBudgetWithParent(mib(1), root)
	settings.ReceiveQueueRetainedByteAccounting = true
	settings.ReceiveHoldPolicy = ReceiveHoldCommittedPrefix
	queue := newReceiveQueue(nil, 0)
	queue.budget, queue.lifetimeBudget = settings.ReceiveQueueBudget, true
	ctx, cancel := context.WithCancel(context.Background())
	client := &Client{}
	client.reliableProviderIngress.Store(true)
	self := &markedNextFixture{t: t, root: root, rx: settings.ReceiveQueueBudget, recovery: settings.ReceiveHeadRecoveryBudget,
		buffer: &ReceiveBuffer{client: client, receiveBufferSettings: settings},
		sequence: &ReceiveSequence{ctx: ctx, client: client, receiveQueue: queue, receiveBufferSettings: settings,
			nextSequenceNumber: 1, receiveContract: &sequenceContract{}, closeNotify: make(chan struct{}, 1)},
		path: TransferPath{SourceId: NewId(), DestinationId: NewId()}, sequenceId: NewId()}
	for range 2 {
		frame, err := ipPacketToProviderFrame(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, 101, make([]byte, 1240)), DefaultProtocolVersion)
		if err != nil || !frame.Raw {
			t.Fatal("the packet is not a raw one")
		}
		self.frames = append(self.frames, frame)
	}
	// a promise without bytes, so that no message is paid from it
	self.sequence.settleHoldPromise(true, 1<<20, 0)
	t.Cleanup(func() {
		cancel()
		self.giveBack()
		self.sequence.releaseHoldPromise()
		if self.root.UsedByteCount() != 0 || self.sequence.hasReceiveIngress() {
			t.Errorf("%d bytes are left", self.root.UsedByteCount())
		}
	})
	return self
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
	owner := self.buffer.takeReceiveMemoryOwner(self.sequence, scan.messageId, number, scan.retainedByteCount)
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
// doesn't stay counted once it returns.
func TestMarkedMessagesTakeTheirWholeRoomFromTheRun(t *testing.T) {
	assertMessagePoolOwnership(t)
	f := newMarkedNextFixture(t)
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
	t.Logf("%d messages of at most %d bytes are complete, %d were refused, %d bytes are past the limit", complete, most, refused, used)
	if complete == 0 || limit < used || used != f.headRun() || used+most <= limit {
		t.Errorf("the marked messages hold %d bytes past the lowered limit and %d count, want the most that fits %d", used, f.headRun(), limit)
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

// Messages that were admitted before the limit was lowered take the room of their
// downstream owners past it, and that counts as well.
func TestMarkedMessagesAdmittedBeforeTheCutGrowWithinTheRun(t *testing.T) {
	assertMessagePoolOwnership(t)
	f := newMarkedNextFixture(t)
	limit := f.sequence.receiveBufferSettings.ReceiveHeadRunMaxByteCount
	for number := uint64(3); number < 3+2*64; number += 2 {
		if owner := f.take(number, true); owner == nil || owner.receiveItem.memoryBudget != f.rx {
			t.Fatalf("premise: message %d was not admitted as an ordinary one", number)
		}
	}
	before := f.root.UsedByteCount()
	f.root.SetTotalByteCount(before)
	complete, growth := 0, ByteCount(0)
	for _, owner := range f.owners {
		held := owner.receiveItem.QueueByteCount()
		if f.grow(owner) {
			complete++
			growth = max(growth, owner.receiveItem.QueueByteCount()-held)
		} else if owner.receiveItem.memoryBudget != f.rx || owner.receiveItem.QueueByteCount() != held || owner.receiveItem.headRun {
			t.Error("a refused message changed what it holds")
		}
	}
	used := f.root.UsedByteCount() - before
	t.Logf("%d of %d messages took up to %d bytes more, %d bytes are past the limit", complete, len(f.owners), growth, used)
	if complete == 0 || limit < used || used != f.headRun() || used+growth <= limit {
		t.Errorf("the marked messages took %d bytes past the lowered limit and %d count, want the most that fits %d", used, f.headRun(), limit)
	}
	f.giveBack()
	if f.headRun() != 0 || f.root.UsedByteCount() != 0 {
		t.Errorf("%d bytes count after the messages returned, and %d are held", f.headRun(), f.root.UsedByteCount())
	}
}

// Under its limit nothing counts: neither in the ordinary budget, nor beside a full one,
// nor where a message moves over from it for its downstream owner.
func TestMarkedMessagesUnderTheLimitCountNothing(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, scope := range []string{"ordinary", "full before", "full after"} {
		f := newMarkedNextFixture(t)
		filled := ByteCount(0)
		fill := func() {
			filled = f.rx.Available()
			if !f.rx.TryReserve(filled) {
				t.Fatal("premise: the ordinary budget can't be filled")
			}
		}
		if scope == "full before" {
			fill()
		}
		for number := uint64(3); number < 3+2*32; number += 2 {
			if f.take(number, true) == nil {
				t.Fatalf("%s: message %d was refused under the limit", scope, number)
			}
		}
		if scope == "full after" {
			fill()
		}
		for _, owner := range f.owners {
			if !f.grow(owner) || (owner.receiveItem.memoryBudget == f.recovery) != (scope != "ordinary") {
				t.Fatalf("%s: message %d didn't get the room of its downstream owner", scope, owner.receiveItem.sequenceNumber)
			}
			// what it moved over from is free again, and stays taken
			if scope == "full after" {
				free := f.rx.Available()
				if !f.rx.TryReserve(free) {
					t.Fatal("premise: the ordinary budget can't be kept full")
				}
				filled += free
			}
		}
		if f.headRun() != 0 {
			t.Errorf("%s: %d bytes count under the limit", scope, f.headRun())
		}
		f.giveBack()
		f.rx.Release(filled)
	}
}

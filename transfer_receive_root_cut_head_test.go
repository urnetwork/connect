// A transfer root cut below what its receive holds already hold, as the sdk's
// memory brake or a measured reserve cuts it, must not pin it. A signed public
// H1 sender meets an iOS-shaped receiver: RX, head-recovery and Pack siblings
// under one root. Every transition is a synctest wait boundary; the sender's
// own retransmission timer supplies the head's retransmissions.
package connect

import (
	"bytes"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

const receiveRootCutByteCount = ByteCount(448 * 1024)
const receiveRootCutLeafByteCount = ByteCount(7 * 48 * 1024)

type receiveRootCutFixture struct {
	*windowRoundFixture
	root, rx, head, pack *TransferMemoryBudget
	// the highest sequence number the sender has written
	written uint64
	// Set, send keeps the sender's announcement of its next contract here
	// instead of forwarding it.
	keepAnnouncement bool
	announcement     *windowRoundFrame
}

// The warm round delivers one Pack and returns every claim before the test.
// configure adjusts the receiver's settings before its client starts.
func newReceiveRootCutFixture(t *testing.T, configure ...func(*ReceiveBufferSettings)) *receiveRootCutFixture {
	t.Helper()
	root := NewTransferMemoryBudget(receiveRootCutByteCount)
	return newReceiveRootCutFixtureUnder(t, root, root, configure...)
}

// As newReceiveRootCutFixture, with the receiver's budgets under parent: the
// root, or a part of its tree.
func newReceiveRootCutFixtureUnder(t *testing.T, root *TransferMemoryBudget, parent *TransferMemoryBudget, configure ...func(*ReceiveBufferSettings)) *receiveRootCutFixture {
	t.Helper()
	self := &receiveRootCutFixture{root: root}
	self.rx = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, parent)
	self.head = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, parent)
	self.pack = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, parent)
	layout := consumerPaidPackByteLayout{label: "receive-root-cut", leafBytes: receiveRootCutLeafByteCount,
		rootBytes: receiveRootCutByteCount, countLimit: 64, byteLimit: 1024 * 1024}
	self.windowRoundFixture, _, _, _ = newConsumerPaidPackByteFixture(t, layout, self.rx, self.head, self.pack, nil,
		func(receiver bool, settings *ClientSettings) {
			if receiver {
				receive := settings.ReceiveBufferSettings
				receive.H1PackHandoffTimeout, receive.ReliablePackHandoffTimeout = 0, 0
				for _, change := range configure {
					change(receive)
				}
			}
		})
	warm := self.send(0, 1)
	self.forward(warm, self.receiverIn)
	self.acknowledge()
	if self.deliveredCount != 1 || self.ackedCount != 1 || self.root.UsedByteCount() != 0 {
		t.Fatal("the warm round was not delivered and released")
	}
	return self
}

// One Pack of count raw 1280-byte consumer packets on lane 1. Retransmissions
// the sender wrote before it are kept for naturalRetry.
func (self *receiveRootCutFixture) send(slot int, count int) *windowRoundFrame {
	self.t.Helper()
	frames := make([]*protocol.Frame, count)
	for index := range frames {
		frames[index] = self.packetFrame(slot*8 + index)
	}
	return self.sendFrames(frames...)
}

// A raw 1280-byte packet to the consumer.
func (self *receiveRootCutFixture) packetFrame(number int) *protocol.Frame {
	packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck,
		uint32(1000+number), bytes.Repeat([]byte{0x58}, 1240))
	return &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider,
		Raw: true, MessageBytes: MessagePoolCopy(packet)}
}

// As send, one Pack of the frames, which it takes.
func (self *receiveRootCutFixture) sendFrames(frames ...*protocol.Frame) *windowRoundFrame {
	self.t.Helper()
	count := len(frames)
	if !self.sender.SendMultiWithTimeout(frames, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedCount++
		}
	}, time.Second, TransferKey{LogicalLane: 1}) {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
		self.t.Fatal("the sender refused a Pack inside its window")
	}
	for range cap(self.senderOut) {
		wire := self.take(self.senderOut)
		if wire.pack == nil {
			self.t.Fatal("the sender wrote something other than a Pack")
		}
		// the sequence's signed opening is ordinary protocol traffic
		if len(wire.pack.Frames) == 0 {
			if self.keepAnnouncement && self.announcement == nil && wire.pack.GetContractAhead() {
				self.announcement = wire
				continue
			}
			self.forward(wire, self.receiverIn)
			self.acknowledge()
			continue
		}
		if wire.pack.SequenceNumber <= self.written {
			self.heldFrames = append(self.heldFrames, wire)
			continue
		}
		self.written = wire.pack.SequenceNumber
		if len(wire.pack.Frames) != count {
			self.t.Fatal("the sender regrouped the consumer packets")
		}
		return wire
	}
	self.t.Fatal("the Pack was hidden behind a full route")
	return nil
}

// The retained bytes the receiver must pay to decode this wire.
func (self *receiveRootCutFixture) cost(frame *windowRoundFrame) ByteCount {
	self.t.Helper()
	path, err := FilteredTransferPath(frame.bytes)
	if err != nil {
		self.t.Fatal(err)
	}
	scan, status := scanReceiveMemoryPack(frame.bytes, path)
	if status != receiveMemoryPackScanReady || scan.retainedByteCount <= 0 {
		self.t.Fatal("the Pack has no payable decode envelope")
	}
	return scan.retainedByteCount
}

func (self *receiveRootCutFixture) refusals() uint64 {
	return self.receiver.receivePackDecodeOwnerRefusalCount.Load()
}

// The head of a sequence is lost behind six later Packs, smaller than it, that
// the hold commits: each is selectively acknowledged, and the promise reserved
// for the missing head is sized by the largest of them. The root is then cut
// below what the hold holds. The head's retransmission costs more than its
// promise, and the cut root has nothing left: before the fix it was refused at
// decode on every retransmission, the head recovery sibling included, and the
// hold could not drain without it, so the root stayed full and the sequence
// stalled until an unrelated event (a reconnect, the brake's release, or the
// gap timeout) ended it. The head now takes recovery admission up to the root's
// nominal total, the hold drains, and the root falls below its cut. Nothing
// acknowledged is withdrawn, and the cut still refuses ordinary data.
func TestReceiveRootCutAdmitsHeldSequenceHead(t *testing.T) {
	withBothAckForms(t, testReceiveRootCutAdmitsHeldSequenceHead)
}

func testReceiveRootCutAdmitsHeldSequenceHead(t *testing.T, grouped bool) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t, func(settings *ReceiveBufferSettings) {
			settings.SuppressGroupedAck = !grouped
		})

		head := f.send(1, 8)
		var tails []*windowRoundFrame
		for slot := 2; slot < 8; slot++ {
			tails = append(tails, f.send(slot, 1))
		}
		for _, tail := range tails {
			f.forward(tail, f.receiverIn)
		}
		acks := f.takeAcknowledgements()
		selective := 0
		for _, tail := range tails {
			if slices.ContainsFunc(acks, func(ack *windowRoundFrame) bool { return ackHolds(t, ack.ack, tail.pack) }) {
				selective++
			}
		}
		for _, ack := range acks {
			if len(ack.ack.EvictedSequenceNumbers) != 0 {
				t.Fatal("the hold withdrew an acknowledgement before the cut")
			}
			f.forward(ack, f.senderIn)
		}
		sequence := f.receiveSequence()
		headCost := f.cost(head)
		if selective != len(tails) || sequence.receiveQueue.Len() != len(tails) ||
			sequence.holdPromise.reservedByteCount <= 0 || headCost <= sequence.holdPromise.reservedByteCount {
			t.Fatalf("premise: %d of %d tails committed, promise %d for a head costing %d",
				selective, len(tails), sequence.holdPromise.reservedByteCount, headCost)
		}

		// the brake cuts the root to half of what the hold already holds
		before := f.receiver.ReceiveStats()
		held := f.root.UsedByteCount()
		f.root.SetTotalByteCount(held / 2)

		// ordinary data past the head still meets the cut
		later := f.send(8, 1)
		refusals := f.refusals()
		f.forward(later, f.receiverIn)
		if f.refusals() != refusals+1 || sequence.receiveQueue.Len() != len(tails) || f.root.UsedByteCount() != held {
			t.Fatalf("data past the head was not refused at the cut root: refusals=%d held=%d root=%d",
				f.refusals()-refusals, sequence.receiveQueue.Len(), f.root.UsedByteCount())
		}

		// the original head was lost; the sender's timer retransmits it
		f.drop(head)
		retransmissions := 0
		for retransmissions < 3 && f.deliveredCount == 1 {
			head = f.naturalRetry(head)
			retransmissions++
			f.forward(head, f.receiverIn)
			f.acknowledge()
		}
		if f.deliveredCount != 1+8+len(tails) || retransmissions != 1 {
			t.Fatalf("the cut root pinned the hold behind its head: %d retransmissions refused %d times, "+
				"delivered %d, held %d, root %d of %d (nominal %d)",
				retransmissions, f.refusals()-refusals-1, f.deliveredCount, sequence.receiveQueue.Len(),
				f.root.UsedByteCount(), f.root.TotalByteCount(), receiveRootCutByteCount)
		}
		if f.ackedCount != 1+1+len(tails) || sequence.receiveQueue.Len() != 0 || f.root.UsedByteCount() != 0 {
			t.Fatalf("the drained hold kept custody: acked=%d held=%d root=%d",
				f.ackedCount, sequence.receiveQueue.Len(), f.root.UsedByteCount())
		}

		// the later Pack's own retransmission fits once the hold has drained
		later = f.naturalRetry(later)
		f.forward(later, f.receiverIn)
		f.acknowledge()
		if f.deliveredCount != 1+8+len(tails)+1 || f.ackedCount != 1+1+len(tails)+1 || f.root.UsedByteCount() != 0 {
			t.Fatalf("the transfer did not resume under the cut: delivered=%d acked=%d root=%d",
				f.deliveredCount, f.ackedCount, f.root.UsedByteCount())
		}
		after := f.receiver.ReceiveStats()
		if after.ReceiveQueueEvictionCount != before.ReceiveQueueEvictionCount ||
			after.ReceiveQueueTentativeEvictionCount != before.ReceiveQueueTentativeEvictionCount ||
			after.ReceiveQueueCommitShortfallCount != before.ReceiveQueueCommitShortfallCount {
			t.Fatal("the receiver withdrew held data to admit the head")
		}
		t.Logf("[receive-root-cut] held=%d cut=%d head=%d retransmissions=%d", held, held/2, headCost, retransmissions)
	})
}

// The sender opens a lane and has two messages for it. The lane opens with its
// contract alone, and they come right behind that.
func (self *receiveRootCutFixture) openLane(lane uint32) (opening *windowRoundFrame, first *windowRoundFrame, second *windowRoundFrame) {
	self.t.Helper()
	for number := range 2 {
		frame := self.packetFrame(500 + number)
		if !self.sender.SendMultiWithTimeout([]*protocol.Frame{frame}, self.receiver.ClientId(), func(err error) {
			if err == nil {
				self.ackedCount++
			}
		}, time.Second, TransferKey{LogicalLane: lane}) {
			MessagePoolReturn(frame.MessageBytes)
			self.t.Fatal("the sender refused a message on a new lane")
		}
	}
	for second == nil {
		wire := self.take(self.senderOut)
		switch {
		case wire.pack == nil || wire.pack.LogicalLane != lane || wire.pack.GetContractAhead():
		case wire.pack.SequenceNumber == 0 && receiveHeadRecoveryOpeningPack(wire.pack):
			opening = wire
		case wire.pack.SequenceNumber == 1 && opening != nil && len(wire.pack.Frames) == 1 && !wire.pack.Head:
			first = wire
		case wire.pack.SequenceNumber == 2 && first != nil && len(wire.pack.Frames) == 1:
			second = wire
		default:
			self.t.Fatalf("premise: message %d with %d frames opened the lane", wire.pack.SequenceNumber, len(wire.pack.Frames))
		}
	}
	return
}

// A lane opens for an answer while the root is cut and other owners hold all that is
// left of it. The answer comes right behind the lane's contract, before the receiver
// has looked at that. It is the lane's next message and is let in. Before, it was
// refused, and came only when its sender sent it again. Nothing else is let
// in that way: neither what comes without the contract nor the message after it.
func TestReceiveRootCutAdmitsTheFirstMessageBehindAnOpening(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const lane = 2
		released := make(chan struct{})
		release := sync.OnceFunc(func() { close(released) })
		defer release()
		f := newReceiveRootCutFixture(t, func(settings *ReceiveBufferSettings) {
			settings.beforeRunReceiveSequenceForTest = func(id receiveSequenceId) {
				if id.LogicalLane == lane {
					<-released
				}
			}
		})
		opening, first, second := f.openLane(lane)
		others := NewTransferMemoryBudgetWithParent(kib(64), f.root)
		if !others.TryReserve(kib(64)) {
			t.Fatal("premise: the root has no room for other owners")
		}
		f.root.SetTotalByteCount(kib(64))

		refusals := f.refusals()
		alone, early := freshConsumerOpeningClone(f.windowRoundFixture, first), freshConsumerOpeningClone(f.windowRoundFixture, second)
		f.forward(alone, f.receiverIn)
		if f.refusals() != refusals+1 {
			t.Fatal("the cut root let in a message of a lane that has not opened")
		}
		f.forward(opening, f.receiverIn)
		f.forward(early, f.receiverIn)
		if f.refusals() != refusals+2 {
			t.Fatal("the cut root let in a message that is not the lane's next one")
		}
		f.forward(first, f.receiverIn)
		if f.refusals() != refusals+2 || receiveRootCutByteCount < f.root.UsedByteCount() {
			t.Fatalf("the cut root refused the first message behind the lane's contract, or holds more than its nominal %d: %d", receiveRootCutByteCount, f.root.UsedByteCount())
		}
		release()
		f.acknowledge()
		if f.deliveredCount != 2 || f.ackedCount != 2 {
			t.Fatalf("delivered %d messages and acknowledged %d, want the lane's first one", f.deliveredCount, f.ackedCount)
		}
		// the lane goes on as any other
		f.forward(second, f.receiverIn)
		f.acknowledge()
		if f.deliveredCount != 3 || f.ackedCount != 3 || f.root.UsedByteCount() != kib(64) {
			t.Fatalf("delivered %d messages and acknowledged %d, want 3, and the root holds %d beside the other owners",
				f.deliveredCount, f.ackedCount, f.root.UsedByteCount()-kib(64))
		}
		others.Release(kib(64))
	})
}

// Forwards every frame either side has already written, both ways, until
// neither writes more. No time passes: no retransmission timer fires.
func (self *receiveRootCutFixture) pump() {
	self.t.Helper()
	for {
		synctest.Wait()
		if len(self.senderOut) == 0 && len(self.receiverOut) == 0 {
			return
		}
		for len(self.senderOut) != 0 {
			self.forward(self.take(self.senderOut), self.receiverIn)
		}
		for len(self.receiverOut) != 0 {
			self.forward(self.take(self.receiverOut), self.senderIn)
		}
	}
}

// A retransmission of frame the sender has already written, or nil. Takes
// everything the sender wrote without letting time pass.
func (self *receiveRootCutFixture) writtenRetry(frame *windowRoundFrame) *windowRoundFrame {
	self.t.Helper()
	synctest.Wait()
	for len(self.senderOut) != 0 {
		self.heldFrames = append(self.heldFrames, self.take(self.senderOut))
	}
	for _, held := range self.heldFrames {
		if held != frame && held.bytes != nil && held.pack != nil &&
			bytes.Equal(held.pack.MessageId, frame.pack.MessageId) {
			return held
		}
	}
	return nil
}

// A message is lost, the receiver holds a later one, and the root is cut to what that
// takes and a little more. The lost one is the next message and passes the cut. That
// the receiver started over in between doesn't change it, though it then expects the
// first message of all: the sender's head tells which one comes next. Before, every
// copy was refused there, and the later message waited behind it for good.
func TestReceiveRootCutAdmitsTheNextMessageAfterARestart(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, startOver := range []bool{false, true} {
		for _, packetCount := range []int{1, 8} {
			acknowledgedCount := map[bool]int{}
			for more := ByteCount(0); more <= kib(32); more += 1024 {
				t.Run(fmt.Sprintf("started over %t, %d packets with room for the later message and %d more", startOver, packetCount, more), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						assertMessagePoolOwnership(t)
						f := newReceiveRootCutFixture(t)
						lost, later := f.send(1, packetCount), f.send(2, 1)
						f.drop(lost)
						if startOver {
							f.receiveSequence().Cancel()
							synctest.Wait()
						}
						f.root.SetTotalByteCount(f.root.UsedByteCount() + f.cost(later) + more)
						f.forward(later, f.receiverIn)
						f.acknowledge()
						held := f.receiveSequence().receiveQueue.GetByMessageId(RequireIdFromBytes(later.pack.MessageId))
						if held == nil || f.deliveredCount != 1 {
							t.Fatalf("premise: the later message is not held, delivered %d", f.deliveredCount)
						}
						acknowledgedCount[held.committed]++

						refusals := f.refusals()
						// without the contract the first copy asks for it, and is kept where there is room for it
						copyCount := 1
						if startOver {
							copyCount = 2
						}
						for range copyCount {
							f.forward(f.naturalRetry(lost), f.receiverIn)
							f.acknowledge()
							if f.deliveredCount == 1+packetCount+1 {
								break
							}
						}
						if f.refusals() != refusals || f.deliveredCount != 1+packetCount+1 || f.root.UsedByteCount() != 0 {
							t.Fatalf("the next message was refused %d times: delivered %d of %d, held %d, root %d of %d",
								f.refusals()-refusals, f.deliveredCount, 1+packetCount+1, f.receiveSequence().receiveQueue.Len(), f.root.UsedByteCount(), f.root.TotalByteCount())
						}
					})
				})
			}
			if acknowledgedCount[true] == 0 || acknowledgedCount[false] == 0 {
				t.Errorf("started over %t, %d packets: the later message was acknowledged %d times and only held %d times, want both", startOver, packetCount, acknowledgedCount[true], acknowledgedCount[false])
			}
		}
	}
}

// Under a full root a sequence's head is late, the three Packs after it are
// lost, and ten later Packs arrive while the root's limit leaves room for each
// and nothing more (as a measured reserve holds it), so the hold cannot reserve
// for its four missing Packs. The root is then cut to half of what it holds,
// the late head arrives, and the sender's timers retransmit the three lost
// Packs together, the last first. Before the fix the hold had committed and
// acknowledged nothing, and only the Pack at the delivery point could pass the
// full root, so a round delivered one of them: the gap closed one
// retransmission at a time (on the host storm about two Packs a second behind
// a 700-Pack hold, with the root pinned and throughput near zero). The hold now
// funds a commitment the budget refuses from its newest tentative Packs, which
// were never acknowledged, so their sender keeps their retry: it reserves for
// the gap and acknowledges the Packs nearest the delivery point, and the whole
// gap is admitted from the reservation in one round. Nothing acknowledged is
// withdrawn, the root stays within its nominal total, and the evicted Packs
// return on their own timers.
func TestReceiveRootCutHoldFundsItsGapsFromItsTentativeTail(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)

		head := f.send(1, 8)
		lost := []*windowRoundFrame{}
		for slot := 2; slot <= 4; slot++ {
			lost = append(lost, f.send(slot, 8))
		}
		var tails []*windowRoundFrame
		for slot := 5; slot <= 14; slot++ {
			tails = append(tails, f.send(slot, 8))
		}
		cost := f.cost(tails[0])
		for _, frame := range lost {
			f.drop(frame)
		}
		before := f.receiver.ReceiveStats()
		for _, tail := range tails {
			f.root.SetTotalByteCount(f.root.UsedByteCount() + cost)
			f.forward(tail, f.receiverIn)
		}
		sequence := f.receiveSequence()
		if f.root.Available() != 0 || f.ackedCount != 1 || f.refusals() != 0 {
			t.Fatalf("premise: the root kept %d bytes free, %d Packs were acknowledged, %d refused",
				f.root.Available(), f.ackedCount, f.refusals())
		}

		// the brake cuts the root to half of what it holds, and the late head arrives
		f.root.SetTotalByteCount(f.root.UsedByteCount() / 2)
		f.forward(head, f.receiverIn)
		f.pump()
		gap := 1 + 1 + len(lost)
		if f.ackedCount < gap {
			// one round of the lost Packs' own retransmissions, the last first
			retries := []*windowRoundFrame{f.naturalRetry(lost[0])}
			for _, frame := range lost[1:] {
				if retry := f.writtenRetry(frame); retry != nil {
					retries = append(retries, retry)
				}
			}
			if len(retries) != len(lost) {
				t.Fatalf("the sender retransmitted %d of the %d lost Packs in one round", len(retries), len(lost))
			}
			for index := len(retries) - 1; 0 <= index; index-- {
				f.forward(retries[index], f.receiverIn)
			}
			f.pump()
		}
		if f.ackedCount < gap {
			t.Fatalf("the head and one round delivered %d of the %d Packs through the gap: held %d, promise %t, root %d of %d",
				f.ackedCount-1, 1+len(lost), sequence.receiveQueue.Len(), sequence.holdPromise.set,
				f.root.UsedByteCount(), f.root.TotalByteCount())
		}
		after := f.receiver.ReceiveStats()
		if after.ReceiveQueueEvictionCount != before.ReceiveQueueEvictionCount ||
			after.ReceiveQueueCommitShortfallCount != before.ReceiveQueueCommitShortfallCount ||
			after.ReceiveQueueTentativeEvictionCount == before.ReceiveQueueTentativeEvictionCount {
			t.Fatal("the hold withdrew an acknowledgement, or funded its gap without evicting a tentative Pack")
		}
		if receiveRootCutByteCount < f.root.UsedByteCount() {
			t.Fatalf("the hold passed the root's nominal total: %d", f.root.UsedByteCount())
		}

		// the brake lets go, and the evicted Packs return on their own timers
		f.root.SetTotalByteCount(receiveRootCutByteCount)
		total := 1 + 1 + len(lost) + len(tails)
		for round := 0; f.ackedCount < total && round < 4; round++ {
			for _, tail := range tails {
				if f.ackedCount >= total {
					break
				}
				if tail.pack.SequenceNumber < sequence.nextSequenceNumber ||
					sequence.receiveQueue.GetBySequenceNumber(tail.pack.SequenceNumber) != nil {
					continue
				}
				if tail.bytes != nil {
					f.drop(tail)
				}
				f.forward(f.naturalRetry(tail), f.receiverIn)
				f.pump()
			}
		}
		if f.ackedCount != total || f.deliveredCount != 1+8*(total-1) || sequence.receiveQueue.Len() != 0 ||
			f.root.UsedByteCount() != 0 {
			t.Fatalf("the transfer did not complete: acked %d of %d, delivered %d, held %d, root %d",
				f.ackedCount, total, f.deliveredCount, sequence.receiveQueue.Len(), f.root.UsedByteCount())
		}
		t.Logf("[receive-root-cut-gap] tails=%d cost=%d evicted=%d", len(tails), cost,
			after.ReceiveQueueTentativeEvictionCount-before.ReceiveQueueTentativeEvictionCount)
	})
}

// A transfer root cut below what its receive holds already hold, as the sdk's
// memory brake or a measured reserve cuts it, must not pin it. A signed public
// H1 sender meets an iOS-shaped receiver: RX, head-recovery and Pack siblings
// under one root. Every transition is a synctest wait boundary; the sender's
// own retransmission timer supplies the head's retransmissions.
package connect

import (
	"bytes"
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
}

// The warm round delivers one Pack and returns every claim before the test.
func newReceiveRootCutFixture(t *testing.T) *receiveRootCutFixture {
	t.Helper()
	self := &receiveRootCutFixture{root: NewTransferMemoryBudget(receiveRootCutByteCount)}
	self.rx = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, self.root)
	self.head = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, self.root)
	self.pack = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, self.root)
	layout := consumerPaidPackByteLayout{label: "receive-root-cut", leafBytes: receiveRootCutLeafByteCount,
		rootBytes: receiveRootCutByteCount, countLimit: 64, byteLimit: 1024 * 1024}
	self.windowRoundFixture, _, _, _ = newConsumerPaidPackByteFixture(t, layout, self.rx, self.head, self.pack, nil,
		func(receiver bool, settings *ClientSettings) {
			if receiver {
				receive := settings.ReceiveBufferSettings
				receive.H1PackHandoffTimeout, receive.ReliablePackHandoffTimeout = 0, 0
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
		packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck,
			uint32(1000+slot*8+index), bytes.Repeat([]byte{0x58}, 1240))
		frames[index] = &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider,
			Raw: true, MessageBytes: MessagePoolCopy(packet)}
	}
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
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)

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
		for _, ack := range acks {
			if ack.ack.Selective {
				selective++
			}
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

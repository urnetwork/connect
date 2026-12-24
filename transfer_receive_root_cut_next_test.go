package connect

import (
	"testing"
	"testing/synctest"
)

// Fills the root past a cut with bytes that no receive sequence holds, as the
// envelopes of open send sequences do.
func (self *receiveRootCutFixture) cutBelowForeignOwner() ByteCount {
	self.t.Helper()
	foreign := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, self.root)
	held := receiveRootCutByteCount / 2
	if !foreign.TryReserve(held) {
		self.t.Fatal("premise: the root refused the foreign owner")
	}
	self.t.Cleanup(func() { foreign.Release(held) })
	self.root.SetTotalByteCount(held - 1)
	return held
}

// A sequence holds nothing when the root is cut below what other owners keep in
// it. Its next message is delivered as it arrives, yet it was refused on every
// retransmission for as long as they kept it: only the head of a sequence that
// held later data passed the cut. The next message now passes and gives its
// bytes back at once. The one after it, whose predecessor is missing, is still
// refused and not acknowledged.
func TestReceiveRootCutAdmitsNextMessageOfQuietSequence(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)
		held := f.cutBelowForeignOwner()

		next, after := f.send(1, 1), f.send(2, 1)
		f.forward(after, f.receiverIn)
		if f.refusals() != 1 || f.root.UsedByteCount() != held || len(f.receiverOut) != 0 {
			t.Fatalf("a message past the next one was not refused: refusals=%d root=%d answers=%d",
				f.refusals(), f.root.UsedByteCount(), len(f.receiverOut))
		}
		f.forward(next, f.receiverIn)
		f.acknowledge()
		if f.refusals() != 1 || f.deliveredCount != 2 || f.ackedCount != 2 || f.root.UsedByteCount() != held {
			t.Fatalf("the next message was not delivered under the cut: refusals=%d delivered=%d acknowledged=%d root=%d of %d",
				f.refusals(), f.deliveredCount, f.ackedCount, f.root.UsedByteCount(), f.root.TotalByteCount())
		}
		after = f.naturalRetry(after)
		f.forward(after, f.receiverIn)
		f.acknowledge()
		if f.deliveredCount != 3 || f.ackedCount != 3 || f.root.UsedByteCount() != held {
			t.Fatalf("the refused message was not delivered in its turn: delivered=%d acknowledged=%d root=%d",
				f.deliveredCount, f.ackedCount, f.root.UsedByteCount())
		}
	})
}

// The first message of a new sequence is its next one too: an exit whose first
// message brought data and its contract, while other owners kept a cut root
// full, had it refused, and sent it again after its cold resend floor, two
// seconds, for as long as the cut lasted.
func TestReceiveRootCutAdmitsFirstMessageOfNewSequence(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const cost = ByteCount(3072)
		root := NewTransferMemoryBudget(8 * cost)
		client := NewTransferMemoryBudgetWithParent(8*cost, root)
		rx := NewTransferMemoryBudgetWithParent(4*cost, client)
		head := NewTransferMemoryBudgetWithParent(4*cost, client)
		pack := NewTransferMemoryBudgetWithParent(4*cost, client)
		foreign := NewTransferMemoryBudgetWithParent(4*cost, client)
		t.Cleanup(func() {
			for _, budget := range []*TransferMemoryBudget{foreign, pack, head, rx, client, root} {
				assertRetainedBudgetBalance(t, budget)
			}
		})
		f, _ := newConsumerFinalHandoffFixture(t, rx, head, pack, nil, nil)
		_, data := freshConsumerDataOpeningCapture(t, f)
		opening := freshConsumerOpeningFullDataHead(t, f, data)
		id := RequireIdFromBytes(opening.pack.SequenceId)
		if !foreign.TryReserve(4 * cost) {
			t.Fatal("premise: the root refused the foreign owner")
		}
		defer foreign.Release(4 * cost)
		root.SetTotalByteCount(4*cost - 1)

		f.forward(opening, f.receiverIn)
		f.acknowledge()
		target := freshConsumerOpeningSequence(f, id)
		if target == nil || target.receiveContract == nil || !target.receiveContract.verifiedReceiveProofSet {
			t.Fatalf("the first message opened no verified sequence under the cut: %d refused", f.receiver.receivePackDecodeOwnerRefusalCount.Load())
		}
		if f.deliveredCount != 1 || f.ackedCount != 1 || root.UsedByteCount() != 4*cost {
			t.Fatalf("the first message was not delivered under the cut: delivered=%d acknowledged=%d root=%d of %d",
				f.deliveredCount, f.ackedCount, root.UsedByteCount(), root.TotalByteCount())
		}
	})
}

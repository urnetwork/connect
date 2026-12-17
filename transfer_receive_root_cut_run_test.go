// A gap larger than a receive hold's tentative tail can fund, retransmitted in
// order after a root cut below the hold, must close in one round. The signed
// public H1 sender and iOS-shaped receiver of the root cut head tests: RX, head
// recovery and Pack siblings under one root. The receiver's worker is held on
// the gap's head while the decoder meets the rest of the round, as a phone's
// decoder meets a burst from one carrier read before its worker delivers the
// head; every other transition is a synctest wait boundary, and the sender's
// own retransmission timers supply each round.
package connect

import (
	"testing"
	"testing/synctest"
)

// Sends gapCount 8-packet Packs, all lost, then tailCount more, kept for the
// caller to deliver. cost is what the receiver pays to decode one of them.
func (self *receiveRootCutFixture) sendGapAndTails(gapCount int, tailCount int) (gap []*windowRoundFrame, tails []*windowRoundFrame, cost ByteCount) {
	self.t.Helper()
	for slot := 1; slot <= gapCount; slot++ {
		gap = append(gap, self.send(slot, 8))
	}
	for slot := gapCount + 1; slot <= gapCount+tailCount; slot++ {
		tails = append(tails, self.send(slot, 8))
	}
	cost = self.cost(tails[0])
	for _, frame := range gap {
		if self.cost(frame) != cost {
			self.t.Fatal("the gap's Packs cost other than its tails")
		}
		self.drop(frame)
	}
	return gap, tails, cost
}

// One round of the sender's own retransmissions of the gap, in order.
func (self *receiveRootCutFixture) gapRetries(gap []*windowRoundFrame) []*windowRoundFrame {
	self.t.Helper()
	retries := []*windowRoundFrame{self.naturalRetry(gap[0])}
	for _, frame := range gap[1:] {
		retry := self.writtenRetry(frame)
		if retry == nil {
			self.t.Fatalf("the sender did not retransmit Pack %d in the round of %d", frame.pack.SequenceNumber, gap[0].pack.SequenceNumber)
		}
		retries = append(retries, retry)
	}
	for _, retry := range retries {
		if self.cost(retry) != self.cost(retries[0]) {
			self.t.Fatal("the retransmissions cost differently")
		}
	}
	return retries
}

// Forwards a round's retransmissions in order while the receiver's worker
// holds the first Pack it takes for sequence, so the decoder meets the rest
// before the delivery point moves; inspect runs then, and the worker goes on.
// Returns how many the decoder admitted.
func (self *receiveRootCutFixture) forwardRound(sequence *ReceiveSequence, retries []*windowRoundFrame, inspect func(admitted int)) int {
	self.t.Helper()
	parked := make(chan struct{})
	release := make(chan struct{})
	armed := true
	synctest.Wait()
	sequence.receiveBufferSettings.receiveOwnerStageForTest = func(actual *ReceiveSequence, _ *decodedPackOwner, stage string) {
		if actual == sequence && stage == "pack_released" && armed {
			armed = false
			close(parked)
			<-release
		}
	}
	refusals := self.refusals()
	for _, retry := range retries {
		self.forward(retry, self.receiverIn)
	}
	admitted := len(retries) - int(self.refusals()-refusals)
	if 0 < admitted {
		select {
		case <-parked:
		default:
			self.t.Fatal("the worker did not take the round's first Pack")
		}
	}
	if inspect != nil {
		inspect(admitted)
	}
	close(release)
	synctest.Wait()
	return admitted
}

// Forwards the sender's own retransmission of each tail the receiver has
// neither delivered nor held, then the acknowledgements. Memory pressure may
// evict a tentative tail to fund a refused retransmission; its sender kept
// the retry.
func (self *receiveRootCutFixture) completeTails(sequence *ReceiveSequence, tails []*windowRoundFrame) {
	self.t.Helper()
	for _, tail := range tails {
		synctest.Wait()
		if tail.pack.SequenceNumber < sequence.nextSequenceNumber ||
			sequence.receiveQueue.GetBySequenceNumber(tail.pack.SequenceNumber) != nil {
			continue
		}
		self.forward(self.naturalRetry(tail), self.receiverIn)
	}
	self.acknowledge()
}

// A sequence loses six Packs at its delivery point, and two later Packs arrive
// while the root's limit leaves room for each and nothing more (as a measured
// reserve holds it): the hold can reserve nothing for the gap, and its two
// tentative Packs are too few to fund it, so it commits and acknowledges
// nothing. The root is then cut to half of what it holds and the sender's
// timers retransmit the gap in order. Before the fix the gap's head passed the
// cut, but every Pack behind it was decoded before the worker had delivered
// the head, was not the head, and was refused at the cut: a round delivered
// one Pack, and the gap closed one round trip at a time (on the host storm,
// root pins of up to 10 s). The run just above the delivery point is now
// admitted past the cut, up to the root's nominal total, so the round
// delivers the gap and the hold behind it, the root drains, and nothing
// acknowledged is withdrawn.
func TestReceiveRootCutAdmitsTheRunOfAnInOrderGap(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)

		gap, tails, cost := f.sendGapAndTails(6, 2)
		before := f.receiver.ReceiveStats()
		for _, tail := range tails {
			f.root.SetTotalByteCount(f.root.UsedByteCount() + cost)
			f.forward(tail, f.receiverIn)
		}
		sequence := f.receiveSequence()
		if f.root.Available() != 0 || f.ackedCount != 1 || f.refusals() != 0 ||
			sequence.receiveQueue.Len() != len(tails) || sequence.holdPromise.set {
			t.Fatalf("premise: the root kept %d bytes free, %d Packs were acknowledged, %d refused, %d held, promise %t",
				f.root.Available(), f.ackedCount, f.refusals(), sequence.receiveQueue.Len(), sequence.holdPromise.set)
		}

		// the brake cuts the root to half of what the hold holds
		held := f.root.UsedByteCount()
		f.root.SetTotalByteCount(held / 2)

		peak := ByteCount(0)
		admitted := f.forwardRound(sequence, f.gapRetries(gap), func(int) {
			peak = f.root.UsedByteCount()
		})
		total := len(gap) + len(tails)
		if f.deliveredCount != 1+8*total {
			t.Fatalf("one round of the in-order gap delivered %d of the %d Packs: %d of its %d retransmissions admitted, "+
				"%d held, root %d of %d (nominal %d)",
				(f.deliveredCount-1)/8, total, admitted, len(gap), sequence.receiveQueue.Len(),
				f.root.UsedByteCount(), f.root.TotalByteCount(), receiveRootCutByteCount)
		}
		if receiveRootCutByteCount < peak {
			t.Fatalf("the run passed the root's nominal total: %d", peak)
		}
		f.acknowledge()
		if f.ackedCount != 1+total || sequence.receiveQueue.Len() != 0 || f.root.UsedByteCount() != 0 {
			t.Fatalf("the drained hold kept custody: acked=%d held=%d root=%d",
				f.ackedCount, sequence.receiveQueue.Len(), f.root.UsedByteCount())
		}
		after := f.receiver.ReceiveStats()
		if after.ReceiveQueueEvictionCount != before.ReceiveQueueEvictionCount ||
			after.ReceiveQueueTentativeEvictionCount != before.ReceiveQueueTentativeEvictionCount ||
			after.ReceiveQueueCommitShortfallCount != before.ReceiveQueueCommitShortfallCount {
			t.Fatal("the receiver evicted held data to admit the gap")
		}
		t.Logf("[receive-root-cut-run] held=%d cut=%d cost=%d admitted=%d peak=%d", held, held/2, cost, admitted, peak)
	})
}

// Without a cut the run takes no exemption: a root full at its nominal total
// refuses the whole round, head included, and never passes that total, and a
// root with room admits the round as ordinary data. Both are unchanged by the
// head run.
func TestReceiveUncutRootAdmitsTheGapOnlyWithinItsTotal(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)
		gap, tails, cost := f.sendGapAndTails(6, 2)
		// another owner leaves the uncut root room for the tails alone
		filler := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, f.root)
		fill := receiveRootCutByteCount - 2*cost
		if !filler.TryReserve(fill) {
			t.Fatal("premise: the root refused the filler")
		}
		for _, tail := range tails {
			f.forward(tail, f.receiverIn)
		}
		sequence := f.receiveSequence()
		if f.root.TotalByteCount() != receiveRootCutByteCount || f.root.UsedByteCount() != receiveRootCutByteCount ||
			f.ackedCount != 1 || sequence.receiveQueue.Len() != len(tails) {
			t.Fatalf("premise: root %d of %d, %d acknowledged, %d held",
				f.root.UsedByteCount(), f.root.TotalByteCount(), f.ackedCount, sequence.receiveQueue.Len())
		}

		admitted := f.forwardRound(sequence, f.gapRetries(gap), func(int) {
			if receiveRootCutByteCount < f.root.UsedByteCount() {
				t.Fatalf("an uncut root passed its total: %d", f.root.UsedByteCount())
			}
		})
		if admitted != 0 || f.deliveredCount != 1 {
			t.Fatalf("a full uncut root admitted %d of the gap's %d Packs, delivered %d", admitted, len(gap), f.deliveredCount)
		}

		// with room, the next round is admitted and delivered as ordinary data
		filler.Release(fill)
		admitted = f.forwardRound(sequence, f.gapRetries(gap), nil)
		if admitted != len(gap) || f.deliveredCount < 1+8*len(gap) {
			t.Fatalf("an uncut root with room admitted %d of the gap's %d Packs, delivered %d",
				admitted, len(gap), f.deliveredCount)
		}
		total := len(gap) + len(tails)
		f.completeTails(sequence, tails)
		if f.deliveredCount != 1+8*total || f.ackedCount != 1+total || f.root.UsedByteCount() != 0 {
			t.Fatalf("the transfer did not complete: delivered %d, acked %d, root %d",
				f.deliveredCount, f.ackedCount, f.root.UsedByteCount())
		}
		t.Logf("[receive-uncut-run] cost=%d admitted=%d", cost, admitted)
	})
}

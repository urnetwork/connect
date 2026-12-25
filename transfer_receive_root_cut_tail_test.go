// A receive hold whose gap outgrows its tentative tail, under a root cut, must
// not pin the root with that tail. The signed public H1 sender and iOS-shaped
// receiver of the root cut tests: RX, head recovery and Pack siblings under one
// root. Every transition is a synctest wait boundary; the sender's own
// retransmission timers supply the gap's round.
package connect

import (
	"testing"
	"testing/synctest"
)

// Sends gapCount single-packet Packs, all lost, then tailCount more, kept for
// the caller to deliver. cost is what the receiver pays to decode one of them.
func (self *receiveRootCutFixture) sendSinglePacketGapAndTails(gapCount int, tailCount int) (gap []*windowRoundFrame, tails []*windowRoundFrame, cost ByteCount) {
	self.t.Helper()
	for slot := 1; slot <= gapCount; slot++ {
		gap = append(gap, self.send(slot, 1))
	}
	for slot := gapCount + 1; slot <= gapCount+tailCount; slot++ {
		tails = append(tails, self.send(slot, 1))
	}
	cost = self.cost(tails[0])
	for _, frame := range append(append([]*windowRoundFrame{}, gap...), tails...) {
		if self.cost(frame) != cost {
			self.t.Fatal("the Packs cost differently")
		}
	}
	for _, frame := range gap {
		self.drop(frame)
	}
	return gap, tails, cost
}

// The head run carries two Packs past a cut, as 256 KiB carries fifty
// single-packet Packs on a phone. A sequence loses eight Packs, a gap the run
// cannot carry in one round, and seven later Packs arrive while the root's live
// limit is held at what the seven need (as a measured reserve holds it): the
// hold cannot reserve for the gap, and its tentative Packs are too few to fund
// it. Before the fix it kept them all: the root stayed pinned at its cut, and a
// round of the gap's retransmissions passed the cut only for the head and the
// run, so the sender, shown no selective acknowledgement, recovered the rest a
// run each backed-off round and one Pack per probe in between (on the host
// storm, crawls of one to three Packs a second behind hundreds of tentative
// Packs, the root pinned for up to 16 s). Those Packs are delivered only after
// the gap, and the sender resends them with it, so the hold now evicts them:
// their bytes return to the cut root, the gap's next in-order round is admitted
// in full and delivered, the evicted Packs return on their own timers, nothing
// acknowledged is withdrawn, and the root never passes its nominal total.
func TestReceiveRootCutEvictsATentativeTailTooSmallForItsGap(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const runPackCount = 2
		var receiveSettings *ReceiveBufferSettings
		f := newReceiveRootCutFixture(t, func(settings *ReceiveBufferSettings) {
			receiveSettings = settings
		})
		gap, tails, cost := f.sendSinglePacketGapAndTails(8, 7)
		// set before the receiver meets any of them
		run := runPackCount * cost
		receiveSettings.ReceiveHeadRunMaxByteCount = run
		if ByteCount(len(gap))*cost <= run || len(gap) <= len(tails) {
			t.Fatalf("premise: a gap of %d Packs and a tail of %d against a run of %d Packs", len(gap), len(tails), runPackCount)
		}
		// the measured reserve holds the root's live limit at what the tails need
		f.root.SetTotalByteCount(ByteCount(len(tails)) * cost)
		before := f.receiver.ReceiveStats()
		for _, tail := range tails {
			f.forward(tail, f.receiverIn)
		}
		synctest.Wait()
		sequence := f.receiveSequence()
		after := f.receiver.ReceiveStats()
		evicted := after.ReceiveQueueTentativeEvictionCount - before.ReceiveQueueTentativeEvictionCount
		if f.ackedCount != 1 || sequence.holdPromise.set || f.refusals() != 0 {
			t.Fatalf("premise: %d Packs acknowledged, promise %t, %d refused", f.ackedCount, sequence.holdPromise.set, f.refusals())
		}
		held, used := sequence.receiveQueue.Len(), f.root.UsedByteCount()

		peak := ByteCount(0)
		admitted := f.forwardRound(sequence, f.gapRetries(gap), func(int) {
			peak = f.root.UsedByteCount()
		})
		if admitted != len(gap) || f.deliveredCount != 1+len(gap)+1 {
			t.Fatalf("one in-order round of the gap admitted %d of its %d retransmissions and delivered %d Packs: "+
				"the hold had kept %d of its %d tentative Packs (%d evicted), pinning the root at %d of %d (nominal %d)",
				admitted, len(gap), f.deliveredCount-1, held, len(tails), evicted, used, f.root.TotalByteCount(), receiveRootCutByteCount)
		}
		if held != 1 || evicted != uint64(len(tails)-1) || used != cost {
			t.Fatalf("the hold kept %d of its %d tentative Packs (%d evicted), root %d", held, len(tails), evicted, used)
		}
		if receiveRootCutByteCount < peak {
			t.Fatalf("the round passed the root's nominal total: %d", peak)
		}

		// the evicted tails return on their own timers
		f.completeTails(sequence, tails)
		total := len(gap) + len(tails)
		if f.deliveredCount != 1+total || f.ackedCount != 1+total || sequence.receiveQueue.Len() != 0 ||
			f.root.UsedByteCount() != 0 {
			t.Fatalf("the transfer did not complete: delivered %d, acked %d of %d, held %d, root %d",
				f.deliveredCount-1, f.ackedCount-1, total, sequence.receiveQueue.Len(), f.root.UsedByteCount())
		}
		final := f.receiver.ReceiveStats()
		if final.ReceiveQueueEvictionCount != before.ReceiveQueueEvictionCount ||
			final.ReceiveQueueCommitShortfallCount != before.ReceiveQueueCommitShortfallCount {
			t.Fatal("the receiver withdrew an acknowledgement")
		}
		t.Logf("[receive-root-cut-tail] cost=%d run=%d evicted=%d admitted=%d peak=%d", cost, run, evicted, admitted, peak)
	})
}

// The tail is evicted only for a gap that pins a cut root. A hold under an
// uncut root, full at its nominal total because another owner holds the rest,
// keeps its tentative tail: the root is not cut, so it is not pinned below
// what it was given. Under a cut, a hold whose gap one head run carries keeps
// its tail too: the gap's next in-order round passes the cut and delivers it,
// tail and all. Either way the hold keeps its tail until that round, nothing
// acknowledged is withdrawn, the root never passes its nominal total, and the
// transfer completes.
func TestReceiveRootCutKeepsATentativeTailOutsideAPinnedGap(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, cut := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			var receiveSettings *ReceiveBufferSettings
			f := newReceiveRootCutFixture(t, func(settings *ReceiveBufferSettings) {
				receiveSettings = settings
			})
			gap, tails, cost := f.sendSinglePacketGapAndTails(8, 7)
			tailBytes := ByteCount(len(tails)) * cost
			var filler *TransferMemoryBudget
			if cut {
				// the head run carries the whole gap past the cut
				receiveSettings.ReceiveHeadRunMaxByteCount = ByteCount(len(gap)) * cost
				f.root.SetTotalByteCount(tailBytes)
			} else {
				receiveSettings.ReceiveHeadRunMaxByteCount = 2 * cost
				filler = NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, f.root)
				if !filler.TryReserve(receiveRootCutByteCount - tailBytes) {
					t.Fatal("premise: the root refused the filler")
				}
			}
			before := f.receiver.ReceiveStats()
			for _, tail := range tails {
				f.forward(tail, f.receiverIn)
			}
			synctest.Wait()
			sequence := f.receiveSequence()
			after := f.receiver.ReceiveStats()
			if f.root.Available() != 0 || f.ackedCount != 1 || f.refusals() != 0 || sequence.holdPromise.set {
				t.Fatalf("premise (cut %t): root kept %d free, %d acknowledged, %d refused, promise %t",
					cut, f.root.Available(), f.ackedCount, f.refusals(), sequence.holdPromise.set)
			}
			if sequence.receiveQueue.Len() != len(tails) ||
				after.ReceiveQueueTentativeEvictionCount != before.ReceiveQueueTentativeEvictionCount {
				t.Fatalf("cut %t: the hold evicted %d of its %d tentative Packs",
					cut, after.ReceiveQueueTentativeEvictionCount-before.ReceiveQueueTentativeEvictionCount, len(tails))
			}

			if filler != nil {
				filler.Release(receiveRootCutByteCount - tailBytes)
			}
			peak := ByteCount(0)
			admitted := f.forwardRound(sequence, f.gapRetries(gap), func(int) {
				peak = f.root.UsedByteCount()
			})
			if admitted != len(gap) || receiveRootCutByteCount < peak {
				t.Fatalf("cut %t: the round admitted %d of the gap's %d Packs, root peaked at %d",
					cut, admitted, len(gap), peak)
			}
			f.completeTails(sequence, tails)
			total := len(gap) + len(tails)
			final := f.receiver.ReceiveStats()
			if f.deliveredCount != 1+total || f.ackedCount != 1+total || f.root.UsedByteCount() != 0 ||
				final.ReceiveQueueEvictionCount != before.ReceiveQueueEvictionCount {
				t.Fatalf("cut %t: delivered %d, acked %d of %d, root %d, %d acknowledgements withdrawn",
					cut, f.deliveredCount-1, f.ackedCount-1, total, f.root.UsedByteCount(),
					final.ReceiveQueueEvictionCount-before.ReceiveQueueEvictionCount)
			}
			t.Logf("[receive-root-cut-tail-kept] cut=%t cost=%d admitted=%d peak=%d", cut, cost, admitted, peak)
		})
	}
}

// The head run that a root cut admits is bounded: by its setting, by the
// root's nominal total, and off when the setting is nonpositive. Fixture and
// rounds as in transfer_receive_root_cut_run_test.go.
package connect

import (
	"testing"
	"testing/synctest"
)

// What the sequence's head run holds past the cut, read under the root lock.
func (self *receiveRootCutFixture) headRun(sequence *ReceiveSequence) ByteCount {
	self.root.admissionLock.Lock()
	defer self.root.admissionLock.Unlock()
	return ByteCount(sequence.holdPromise.headRunByteCount)
}

// The run past a cut stops at ReceiveHeadRunMaxByteCount, at the root's
// nominal total, whichever is first, and nonpositive admits the head alone.
// What the decoder refuses keeps its sender's retry, and a later round
// delivers the rest of the gap; each run owner returns its share.
func TestReceiveRootCutHeadRunIsBounded(t *testing.T) {
	// Two run Packs fit and a third does not.
	const runLimit = ByteCount(80 * 1024)

	t.Run("setting", func(t *testing.T) {
		GetMessagePoolAggregateStats()
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newReceiveRootCutFixture(t, func(receive *ReceiveBufferSettings) {
				receive.ReceiveHeadRunMaxByteCount = runLimit
			})
			gap, tails, cost := f.sendGapAndTails(6, 2)
			if runLimit < 2*cost || 3*cost <= runLimit {
				t.Fatalf("premise: the run limit %d holds other than two Packs of %d", runLimit, cost)
			}
			for _, tail := range tails {
				f.root.SetTotalByteCount(f.root.UsedByteCount() + cost)
				f.forward(tail, f.receiverIn)
			}
			sequence := f.receiveSequence()
			f.root.SetTotalByteCount(f.root.UsedByteCount() / 2)

			admitted := f.forwardRound(sequence, f.gapRetries(gap), func(admitted int) {
				if run := f.headRun(sequence); admitted != 3 || run != 2*cost || runLimit < run ||
					receiveRootCutByteCount < f.root.UsedByteCount() {
					t.Fatalf("the run past the cut was not bounded by its setting: admitted %d, run %d of %d, root %d",
						admitted, run, runLimit, f.root.UsedByteCount())
				}
			})
			if f.deliveredCount != 1+8*admitted || f.headRun(sequence) != 0 {
				t.Fatalf("the bounded run did not deliver and return: delivered %d, run %d",
					f.deliveredCount, f.headRun(sequence))
			}

			// the rest of the gap and the hold arrive with the next round
			admitted = f.forwardRound(sequence, f.gapRetries(gap[3:]), func(admitted int) {
				if runLimit < f.headRun(sequence) {
					t.Fatalf("the second round's run passed its setting: %d", f.headRun(sequence))
				}
			})
			f.completeTails(sequence, tails)
			total := len(gap) + len(tails)
			if admitted != 3 || f.deliveredCount != 1+8*total || f.ackedCount != 1+total ||
				f.headRun(sequence) != 0 || f.root.UsedByteCount() != 0 {
				t.Fatalf("the gap did not complete: admitted %d, delivered %d, acked %d, run %d, root %d",
					admitted, f.deliveredCount, f.ackedCount, f.headRun(sequence), f.root.UsedByteCount())
			}
		})
	})

	t.Run("nominal", func(t *testing.T) {
		GetMessagePoolAggregateStats()
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newReceiveRootCutFixture(t)
			gap, tails, cost := f.sendGapAndTails(6, 2)
			// another owner leaves the root's nominal total room for the
			// tails, the head, one run Pack and half of another
			filler := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, f.root)
			fill := receiveRootCutByteCount - 2*cost - (2*cost + cost/2)
			if !filler.TryReserve(fill) {
				t.Fatal("premise: the root refused the filler")
			}
			for _, tail := range tails {
				f.root.SetTotalByteCount(f.root.UsedByteCount() + cost)
				f.forward(tail, f.receiverIn)
			}
			sequence := f.receiveSequence()
			f.root.SetTotalByteCount(f.root.UsedByteCount() / 2)

			admitted := f.forwardRound(sequence, f.gapRetries(gap), func(admitted int) {
				if run := f.headRun(sequence); admitted != 2 || run != cost ||
					receiveRootCutByteCount < f.root.UsedByteCount() {
					t.Fatalf("the run past the cut was not bounded by the nominal total: admitted %d, run %d, root %d of %d",
						admitted, run, f.root.UsedByteCount(), receiveRootCutByteCount)
				}
			})
			if f.deliveredCount != 1+8*admitted || f.headRun(sequence) != 0 {
				t.Fatalf("the bounded run did not deliver and return: delivered %d, run %d",
					f.deliveredCount, f.headRun(sequence))
			}

			// the filler returns, and the next round brings the rest
			filler.Release(fill)
			admitted = f.forwardRound(sequence, f.gapRetries(gap[2:]), nil)
			f.completeTails(sequence, tails)
			total := len(gap) + len(tails)
			if admitted != 4 || f.deliveredCount != 1+8*total || f.ackedCount != 1+total ||
				f.headRun(sequence) != 0 || f.root.UsedByteCount() != 0 {
				t.Fatalf("the gap did not complete: admitted %d, delivered %d, acked %d, run %d, root %d",
					admitted, f.deliveredCount, f.ackedCount, f.headRun(sequence), f.root.UsedByteCount())
			}
		})
	})

	t.Run("disabled", func(t *testing.T) {
		GetMessagePoolAggregateStats()
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newReceiveRootCutFixture(t, func(receive *ReceiveBufferSettings) {
				receive.ReceiveHeadRunMaxByteCount = 0
			})
			gap, tails, cost := f.sendGapAndTails(6, 2)
			for _, tail := range tails {
				f.root.SetTotalByteCount(f.root.UsedByteCount() + cost)
				f.forward(tail, f.receiverIn)
			}
			sequence := f.receiveSequence()
			f.root.SetTotalByteCount(f.root.UsedByteCount() / 2)
			admitted := f.forwardRound(sequence, f.gapRetries(gap), func(int) {
				if f.headRun(sequence) != 0 {
					t.Fatal("a disabled run held bytes past the cut")
				}
			})
			if admitted != 1 || f.deliveredCount != 1+8 {
				t.Fatalf("a disabled run admitted %d Packs past the cut, delivered %d", admitted, f.deliveredCount)
			}
		})
	})
}

// A device that starts to provide lowers its client part's total, below what the
// part holds if it is busy, while the root keeps room (the sdk's
// setProvideActive). The part is then full like a cut root, and must not pin its
// sequences either.
package connect

import (
	"testing"
	"testing/synctest"
)

// The part's shares of the root's nominal total are the sdk's: more than all of
// it before the device provides, and five sixths of it after.
const receivePartByteCount = receiveRootCutByteCount * 6 / 5
const receivePartProvidingByteCount = receiveRootCutByteCount * 5 / 6

type receivePartFixture struct {
	*receiveRootCutFixture
	part *TransferMemoryBudget
}

func newReceivePartFixture(t *testing.T) *receivePartFixture {
	t.Helper()
	root := NewTransferMemoryBudget(receiveRootCutByteCount)
	part := NewTransferMemoryBudgetWithParent(receivePartByteCount, root)
	return &receivePartFixture{receiveRootCutFixture: newReceiveRootCutFixtureUnder(t, root, part), part: part}
}

// Another owner in the part takes the room that is left of the lowered total, and
// the device starts to provide.
func (self *receivePartFixture) provide() {
	self.t.Helper()
	foreign := NewTransferMemoryBudgetWithParent(receivePartByteCount, self.part)
	held := receivePartProvidingByteCount - self.part.UsedByteCount()
	if !foreign.TryReserve(held) {
		self.t.Fatal("premise: the part refused the foreign owner")
	}
	self.t.Cleanup(func() { foreign.Release(held) })
	self.part.SetTotalByteCount(receivePartProvidingByteCount)
	if self.root.TotalByteCount() != receiveRootCutByteCount || self.root.Available() == 0 {
		self.t.Fatal("premise: the root is cut or full")
	}
}

// A sequence that holds nothing gets its next message while the part is full. It
// was refused on every retransmission for as long as the other owners kept the
// part full. The one after it is refused as before, until its turn.
func TestReceiveFullPartAdmitsNextMessageOfQuietSequence(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceivePartFixture(t)
		f.provide()
		held := f.part.UsedByteCount()

		next, after := f.send(1, 1), f.send(2, 1)
		f.forward(after, f.receiverIn)
		if f.refusals() != 1 || f.part.UsedByteCount() != held {
			t.Fatalf("a message past the next one was not refused: refusals=%d part=%d of %d", f.refusals(), f.part.UsedByteCount(), held)
		}
		f.forward(next, f.receiverIn)
		f.acknowledge()
		if f.refusals() != 1 || f.deliveredCount != 2 || f.ackedCount != 2 || f.part.UsedByteCount() != held {
			t.Fatalf("the next message was not delivered while the part was full: refusals=%d delivered=%d acknowledged=%d part=%d of %d",
				f.refusals(), f.deliveredCount, f.ackedCount, f.part.UsedByteCount(), held)
		}
		f.forward(f.naturalRetry(after), f.receiverIn)
		f.acknowledge()
		if f.deliveredCount != 3 || f.ackedCount != 3 || f.part.UsedByteCount() != held {
			t.Fatalf("the refused message was not delivered in its turn: delivered=%d acknowledged=%d part=%d of %d",
				f.deliveredCount, f.ackedCount, f.part.UsedByteCount(), held)
		}
	})
}

// A sequence lost a message and holds six later ones when the part fills. Their
// promise covers a missing message of their size, but not a larger one: that was
// refused on every retransmission, nothing the sequence held could drain, and it
// ended with the gap timeout.
func TestReceiveFullPartAdmitsTheMessageThatDrainsAHold(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, packetCount := range []int{1, 8} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newReceivePartFixture(t)
			head := f.send(1, packetCount)
			for slot := range 6 {
				f.forward(f.send(2+slot, 1), f.receiverIn)
			}
			f.acknowledge()
			f.drop(head)
			if f.rx.UsedByteCount() == 0 || f.deliveredCount != 1 {
				t.Fatal("premise: the later messages are not held")
			}
			f.provide()

			f.forward(f.naturalRetry(head), f.receiverIn)
			f.acknowledge()
			if f.refusals() != 0 || f.deliveredCount != 1+packetCount+6 || f.ackedCount != 8 || f.rx.UsedByteCount() != 0 {
				t.Fatalf("a missing message of %d packets did not drain the hold: refusals=%d delivered=%d acknowledged=%d held=%d",
					packetCount, f.refusals(), f.deliveredCount, f.ackedCount, f.rx.UsedByteCount())
			}
		})
	}
}

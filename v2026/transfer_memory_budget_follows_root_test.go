package connect

// A budget that follows its root's live limit: its room shrinks in proportion
// as an owner that bounds the root's memory cuts the root, returns as the cut
// lifts, and what it admitted stays admitted.

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The iOS device's tree at its 32-MiB target: a transfer root, a client node
// in it, and the clients' resend budget at the size main's device gives it.
// Whole, the root leaves the resend budget its size; cut to its floor, half
// its total (the sdk memory brake's measured headroom cap), the resend
// budget's total, availability and admission follow it to half; a sibling
// that does not follow keeps its total. What the budget admitted before the
// cut stays admitted, nothing new is admitted above the followed total, and
// a waiter queued under the cut is granted by the releases that bring the
// budget under it, or by the cut lifting.
func TestTransferMemoryBudgetFollowingTheRootScalesWithItsLiveLimit(t *testing.T) {
	const rootByteCount = ByteCount(8042306)
	const resendByteCount = ByteCount(2696337)
	root := NewTransferMemoryBudget(rootByteCount)
	client := NewTransferMemoryBudgetWithParent(ByteCount(6291453), root)
	resend := NewTransferMemoryBudgetFollowingRootWithParent(resendByteCount, client)
	receive := NewTransferMemoryBudgetWithParent(ByteCount(3595116), client)

	if got := resend.TotalByteCount(); got != resendByteCount {
		t.Fatalf("with the root whole the resend budget is %d, want %d", got, resendByteCount)
	}
	if !resend.TryReserve(2_000_000) {
		t.Fatal("the whole resend budget refused 2,000,000 bytes")
	}

	floor := rootByteCount / 2
	root.SetTotalByteCount(floor)
	followed := resendByteCount * floor / rootByteCount
	if got := resend.TotalByteCount(); got != followed {
		t.Fatalf("with the root at its floor the resend budget is %d, want %d", got, followed)
	}
	if got := resend.Stats().TotalByteCount; got != followed {
		t.Fatalf("with the root at its floor the resend budget's stats read %d, want %d", got, followed)
	}
	if got := receive.TotalByteCount(); got != 3595116 {
		t.Fatalf("a budget that does not follow the root went to %d", got)
	}
	if got := resend.UsedByteCount(); got != 2_000_000 {
		t.Fatalf("the cut left the resend budget holding %d, want the 2,000,000 it admitted", got)
	}
	if got := resend.Available(); got != 0 {
		t.Fatalf("over its followed total the resend budget reads %d available, want 0", got)
	}
	if resend.TryReserve(1) {
		t.Fatal("the resend budget admitted a byte over its followed total")
	}
	reserved, small := resend.tryReserveOrQueue(100_000)
	if reserved || small == nil {
		t.Fatal("a reservation over the followed total did not wait")
	}
	reserved, large := resend.tryReserveOrQueue(1_000_000)
	if reserved || large == nil {
		t.Fatal("a second reservation over the followed total did not wait")
	}

	// releases bring the budget under its followed total: the first waiter
	// fits and is granted, the second does not
	resend.Release(1_000_000)
	select {
	case <-small.ready:
	default:
		t.Fatalf("a waiter that fits under the followed total %d with %d used was not granted", followed, resend.UsedByteCount())
	}
	select {
	case <-large.ready:
		t.Fatal("a waiter over the followed total was granted")
	default:
	}

	// the cut lifts: the budget's room returns, and the waiter is granted
	root.SetTotalByteCount(rootByteCount)
	if got := resend.TotalByteCount(); got != resendByteCount {
		t.Fatalf("with the cut lifted the resend budget is %d, want %d", got, resendByteCount)
	}
	select {
	case <-large.ready:
	default:
		t.Fatal("the cut lifting did not grant the waiting reservation")
	}
	// a root over its nominal total leaves the budget its own total
	root.SetTotalByteCount(2 * rootByteCount)
	if got := resend.TotalByteCount(); got != resendByteCount {
		t.Fatalf("with the root over its nominal total the resend budget is %d, want %d", got, resendByteCount)
	}
	resend.Release(2_100_000)
	if got := root.UsedByteCount(); got != 0 {
		t.Fatalf("the root holds %d after every release", got)
	}

	// without a parent it is a plain budget
	plain := NewTransferMemoryBudgetFollowingRootWithParent(resendByteCount, nil)
	if got := plain.TotalByteCount(); got != resendByteCount || plain.Parent() != nil {
		t.Fatalf("a following budget without a parent is %d", got)
	}
}

// A sender's resend budget follows its root. 64 Packs are sent while every
// data Pack is lost, so each stays retained for resend, and the root is then
// cut so the budget's followed total is half what they hold. The cut drops
// none of them: the budget holds what it did, and once the link delivers
// again their resends, which never wait on the budget, reach the receiver,
// their acknowledgements give the budget back, and a new message is admitted
// and acknowledged under the cut.
func TestResendBudgetFollowingTheRootKeepsWhatItAdmittedWhenTheRootIsCut(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		rootByteCount := mib(64)
		root := NewTransferMemoryBudget(rootByteCount)
		resend := NewTransferMemoryBudgetFollowingRootWithParent(mib(16), root)
		pair := newDeadlineTimerTestPair(t, func(a *ClientSettings, b *ClientSettings) {
			a.SendBufferSettings.WindowSizing = WindowSizingConstant
			a.SendBufferSettings.ApplyWindowSizing()
			a.SendBufferSettings.ResendQueueBudget = resend
			// the budget counts the queue alone, without sequence envelopes
			a.SendBufferSettings.SequenceMemoryByteCount = 0
			a.SendBufferSettings.ResendQueueMaxByteCount = mib(16)
			a.SendBufferSettings.IdleTimeout = time.Hour
		})
		received := atomic.Int64{}
		pair.b.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			received.Add(int64(len(frames)))
		})
		pair.sendAcked(t, 0)
		synctest.Wait()

		drop := func(*protocol.Pack) bool { return true }
		pair.drop.Store(&drop)
		const packCount = 64
		acked := make(chan error, packCount)
		for range packCount {
			frame := retainedHeldTestFrame()
			if !pair.a.SendWithTimeout(frame, pair.bId, func(err error) { acked <- err }, 0) {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatal("a Pack was not admitted under the whole budget")
			}
			synctest.Wait()
		}
		queue := retainedHeldTestSequence(t, pair).resendQueue
		retainedCount := func() int {
			queue.stateLock.Lock()
			defer queue.stateLock.Unlock()
			return len(queue.orderedItems)
		}
		if got := retainedCount(); got != packCount {
			t.Fatalf("%d Packs retained, want %d", got, packCount)
		}
		held := resend.UsedByteCount()

		// cut the root so the followed total is half what the Packs hold
		cut := ByteCount(int64(rootByteCount) * int64(held/2) / int64(mib(16)))
		root.SetTotalByteCount(cut)
		synctest.Wait()
		if total := resend.TotalByteCount(); held <= total {
			t.Fatalf("the cut left the resend budget %d for the %d it holds, want less", total, held)
		}
		if got := resend.UsedByteCount(); got != held {
			t.Fatalf("RESEND_BUDGET_CUT_DROPPED_ADMITTED_DATA: the cut took the resend budget from %d to %d", held, got)
		}
		if got := retainedCount(); got != packCount {
			t.Fatalf("RESEND_BUDGET_CUT_DROPPED_ADMITTED_DATA: the cut left %d of %d Packs retained", got, packCount)
		}

		// the link delivers again: the resends reach the receiver
		pair.drop.Store(nil)
		for i := range packCount {
			select {
			case err := <-acked:
				if err != nil {
					t.Fatalf("Pack %d failed under the cut: %v", i, err)
				}
			case <-time.After(5 * time.Minute):
				t.Fatalf("RESEND_WAITS_ON_ITS_OWN_BUDGET: %d of %d Packs acknowledged under the cut, %d retained", i, packCount, retainedCount())
			}
		}
		synctest.Wait()
		if got := received.Load(); got != packCount+1 {
			t.Fatalf("the receiver took %d messages, want %d", got, packCount+1)
		}
		if got := resend.UsedByteCount(); held <= got {
			t.Fatalf("the acknowledgements left the resend budget holding %d of %d", got, held)
		}
		pair.sendAcked(t, packCount+1)
		if total := resend.TotalByteCount(); held <= total {
			t.Fatalf("the cut lifted to %d before the end", total)
		}
	})
}

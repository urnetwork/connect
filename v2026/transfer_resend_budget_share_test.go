package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The budget the delivery-sized window rule draws on the process budget when
// none is attached is the whole share, whatever its sequences charge it: the
// bytes their queues hold, or what each retained Pack holds.
func TestWindowSizingResendBudgetIsTheWholeShare(t *testing.T) {
	target := mib(64)
	share := transferBudgetShareByteCountForTarget(target)
	for _, retained := range []bool{false, true} {
		settings := defaultSendBufferSettingsWithMemoryTarget(32, target)
		settings.WindowSizing = WindowSizingFromDelivery
		settings.ResendQueueBudget = nil
		settings.ResendQueueRetainedByteAccounting = retained
		settings.applyWindowSizingForMemoryTarget(target)
		if settings.ResendQueueBudget == nil || settings.ResendQueueBudget.TotalByteCount() != share {
			t.Errorf("retained accounting %t: the budget is %v, want the share %d", retained, settings.ResendQueueBudget, share)
		}
	}
}

// A budget has room for as many unacknowledged Packs as fit at what each holds
// once its wire is built (TestRetainedSendPackIsChargedWhatItHolds). With each
// Pack still charged its whole admission, as a merge that lost the charge left
// them on 2026-12-18, a budget of this size held 41 unacknowledged 1400-B
// packets where it had held 208, and with 21 more queued a tunnel start's burst
// of 64 had a send refused (sdk TestMemoryBoundScratchTransferSendPackBurst).
func TestResendQueueBudgetHoldsPacksAtWhatTheyHold(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		// small enough that the difference in the charge decides a burst
		size := kib(579)
		var budget *TransferMemoryBudget
		pair := newDeadlineTimerTestPair(t, func(a *ClientSettings, b *ClientSettings) {
			a.SendBufferSettings.WindowSizing = WindowSizingConstant
			a.SendBufferSettings.ApplyWindowSizing()
			budget = NewTransferMemoryBudgetWithParent(size, NewTransferMemoryBudget(mib(64)))
			a.SendBufferSettings.ResendQueueBudget = budget
			// the budget counts the queue alone, without sequence envelopes
			a.SendBufferSettings.SequenceMemoryByteCount = 0
			a.SendBufferSettings.ResendQueueMaxByteCount = mib(16)
			a.SendBufferSettings.IdleTimeout = time.Hour
		})
		pair.sendAcked(t, 0)
		synctest.Wait()
		// every later Pack is lost, so each stays retained for resend
		drop := func(*protocol.Pack) bool { return true }
		pair.drop.Store(&drop)
		for range 512 {
			frame := retainedHeldTestFrame()
			if !pair.a.SendWithTimeout(frame, pair.bId, func(error) {}, 0) {
				MessagePoolReturn(frame.MessageBytes)
			}
			synctest.Wait()
		}

		queue := retainedHeldTestSequence(t, pair).resendQueue
		queue.stateLock.Lock()
		retainedCount := ByteCount(len(queue.orderedItems))
		heldByteCount := ByteCount(0)
		for _, item := range queue.orderedItems {
			heldByteCount = max(heldByteCount, retainedHeldTestHeldByteCount(len(item.transferFrameBytes)))
		}
		queue.stateLock.Unlock()
		// the next Pack needs its admission free, and the sequence keeps one
		// rewrite's scratch and growth, under another
		admission := (&sendItem{}).retainedMemoryByteCount(
			addReceiveQueueByteCount(retainedHeldTestPacketByteCount, 512+32), 1, false)
		want := (budget.TotalByteCount() - 2*admission) / max(1, heldByteCount)
		t.Logf("a %d-byte budget retains %d Packs of %d bytes, admitted at %d; want at least %d",
			budget.TotalByteCount(), retainedCount, heldByteCount, admission, want)
		if want < 64 || retainedCount < want {
			t.Fatalf("a %d-byte budget retains %d unacknowledged Packs, want at least %d at the %d bytes each holds",
				budget.TotalByteCount(), retainedCount, want, heldByteCount)
		}
	})
}

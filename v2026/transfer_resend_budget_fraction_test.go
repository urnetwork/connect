package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A resend budget sized from an owner's share keeps its whole size by default,
// under any charge (owner 2026-12-19: follow the measured cap, not a fixed
// cut). With a ResendQueueBudgetFraction set it keeps that fraction of the
// size when its sequences charge it what each retained Pack holds (a parented
// budget, or ResendQueueRetainedByteAccounting), and the whole size when they
// charge it the bytes their queues hold.
func TestResendQueueBudgetFractionAppliesWhereRetainedPacksAreCharged(t *testing.T) {
	settings := DefaultSendBufferSettings()
	size := mib(6)
	for _, parented := range []bool{false, true} {
		for _, retained := range []bool{false, true} {
			settings.ResendQueueRetainedByteAccounting = retained
			if got := settings.ResendQueueBudgetByteCount(size, parented); got != size {
				t.Errorf("by default, parented %t, retained accounting %t: %d, want the whole %d", parented, retained, got, size)
			}
		}
	}
	const fraction = 0.22
	settings.ResendQueueBudgetFraction = fraction
	part := ByteCount(float64(size) * fraction)

	settings.ResendQueueRetainedByteAccounting = false
	if got := settings.ResendQueueBudgetByteCount(size, false); got != size {
		t.Errorf("an unparented budget charged its queues' bytes is %d, want the whole %d", got, size)
	}
	if got := settings.ResendQueueBudgetByteCount(size, true); got != part {
		t.Errorf("a parented budget is %d, want %v of %d, %d", got, fraction, size, part)
	}
	settings.ResendQueueRetainedByteAccounting = true
	if got := settings.ResendQueueBudgetByteCount(size, false); got != part {
		t.Errorf("a budget under retained byte accounting is %d, want %d", got, part)
	}

	for _, whole := range []float64{0, -1, 1, 2} {
		settings.ResendQueueBudgetFraction = whole
		if got := settings.ResendQueueBudgetByteCount(size, true); got != size {
			t.Errorf("fraction %v: %d, want the whole %d", whole, got, size)
		}
	}
}

// The budget the delivery-sized window rule draws on the process budget when
// none is attached: the share whole under the bytes its queues hold, and a
// ResendQueueBudgetFraction set of it under retained byte accounting.
func TestWindowSizingResendBudgetKeepsItsFractionUnderRetainedAccounting(t *testing.T) {
	target := mib(64)
	share := transferBudgetShareByteCountForTarget(target)

	legacy := defaultSendBufferSettingsWithMemoryTarget(32, target)
	legacy.WindowSizing = WindowSizingFromDelivery
	legacy.ResendQueueBudget = nil
	legacy.ResendQueueRetainedByteAccounting = false
	legacy.applyWindowSizingForMemoryTarget(target)
	if legacy.ResendQueueBudget == nil || legacy.ResendQueueBudget.TotalByteCount() != share {
		t.Fatalf("the queues' bytes budget is %v, want the share %d", legacy.ResendQueueBudget, share)
	}

	retained := defaultSendBufferSettingsWithMemoryTarget(32, target)
	retained.WindowSizing = WindowSizingFromDelivery
	retained.ResendQueueBudget = nil
	retained.ResendQueueRetainedByteAccounting = true
	retained.ResendQueueBudgetFraction = 0.22
	retained.applyWindowSizingForMemoryTarget(target)
	want := ByteCount(float64(share) * retained.ResendQueueBudgetFraction)
	if retained.ResendQueueBudget == nil || retained.ResendQueueBudget.TotalByteCount() != want {
		t.Fatalf("the retained budget is %v, want %d of the share %d", retained.ResendQueueBudget, want, share)
	}
}

// The fraction is the size for Packs charged what they hold once their wire is
// built (TestRetainedSendPackIsChargedWhatItHolds): a share at the fraction
// retains as many unacknowledged Packs as it has room for at that charge.
// With the fraction and each Pack still charged its whole admission, as a
// merge that lost the charge left them on 2026-12-18, the iOS packet tunnel's
// resend budget held 41 unacknowledged 1400-B packets where it had held 208,
// and with 21 more queued a tunnel start's burst of 64 had a send refused
// (sdk TestMemoryBoundScratchTransferSendPackBurst).
func TestResendQueueBudgetFractionHoldsPacksAtWhatTheyHold(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		// the iOS device's client resend share before the fraction
		share := kib(2633)
		var budget *TransferMemoryBudget
		pair := newDeadlineTimerTestPair(t, func(a *ClientSettings, b *ClientSettings) {
			a.SendBufferSettings.WindowSizing = WindowSizingConstant
			a.SendBufferSettings.ApplyWindowSizing()
			a.SendBufferSettings.ResendQueueBudgetFraction = 0.22
			budget = NewTransferMemoryBudgetWithParent(
				a.SendBufferSettings.ResendQueueBudgetByteCount(share, true), NewTransferMemoryBudget(mib(64)))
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

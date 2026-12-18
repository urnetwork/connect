package connect

import (
	"testing"
)

// A resend budget sized from an owner's share keeps ResendQueueBudgetFraction
// of the size when its sequences charge it what each retained Pack holds (a
// parented budget, or ResendQueueRetainedByteAccounting), and the whole size
// when they charge it the bytes their queues hold.
func TestResendQueueBudgetFractionAppliesWhereRetainedPacksAreCharged(t *testing.T) {
	settings := DefaultSendBufferSettings()
	fraction := settings.ResendQueueBudgetFraction
	if fraction <= 0 || 1 <= fraction {
		t.Fatalf("the default fraction is %v, want one in (0, 1)", fraction)
	}
	size := mib(6)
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
// none is attached: the share whole under the bytes its queues hold, and
// ResendQueueBudgetFraction of it under retained byte accounting.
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
	retained.applyWindowSizingForMemoryTarget(target)
	want := ByteCount(float64(share) * retained.ResendQueueBudgetFraction)
	if retained.ResendQueueBudget == nil || retained.ResendQueueBudget.TotalByteCount() != want {
		t.Fatalf("the retained budget is %v, want %d of the share %d", retained.ResendQueueBudget, want, share)
	}
}

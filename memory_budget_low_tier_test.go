package connect

import "testing"

// A low-tier count (memoryTargetLowTierCount) is its low-memory value at and
// below the low-memory tier's 32 MiB, its unscaled value with no target and
// at and above the 64-MiB reference (Android's target and the desktop), and
// linear between. The tier and the reference are pinned as numbers, so a
// moved boundary fails here rather than silently resizing every low-tier
// count on iOS or Android.
func TestMemoryLowTierCountShape(t *testing.T) {
	if lowMemoryTierBudgetByteCount != mib(32) {
		t.Errorf("the low-memory tier is %d bytes rather than 32 MiB", lowMemoryTierBudgetByteCount)
	}
	if referenceMemoryBudgetByteCount != mib(64) {
		t.Errorf("the memory reference is %d bytes rather than 64 MiB", referenceMemoryBudgetByteCount)
	}
	cases := []struct {
		memoryTargetByteCount ByteCount
		count                 int
	}{
		{memoryTargetByteCount: -1, count: 65536},
		{memoryTargetByteCount: 0, count: 65536},
		{memoryTargetByteCount: mib(1), count: 4096},
		{memoryTargetByteCount: mib(28), count: 4096},
		{memoryTargetByteCount: mib(32), count: 4096},
		{memoryTargetByteCount: mib(48), count: 4096 + (65536-4096)/2},
		{memoryTargetByteCount: mib(64), count: 65536},
		{memoryTargetByteCount: mib(1024), count: 65536},
	}
	for _, c := range cases {
		if count := memoryTargetLowTierCount(c.memoryTargetByteCount, 65536, 4096); count != c.count {
			t.Errorf("memoryTargetLowTierCount(%d, 65536, 4096) = %d, want %d", c.memoryTargetByteCount, count, c.count)
		}
	}
	// between the tier and the reference it only rises
	previous := memoryTargetLowTierCount(mib(32), 2048, 512)
	for budget := mib(32) + kib(512); budget <= mib(64); budget += kib(512) {
		count := memoryTargetLowTierCount(budget, 2048, 512)
		if count < previous || count < 512 || 2048 < count {
			t.Errorf("memoryTargetLowTierCount(%d, 2048, 512) = %d after %d", budget, count, previous)
		}
		previous = count
	}

	restore := MemoryBudget()
	defer SetMemoryBudget(restore)
	SetMemoryBudget(mib(32))
	if count := MemoryLowTierCount(65536, 4096); count != 4096 {
		t.Errorf("MemoryLowTierCount at a 32-MiB process budget = %d, want 4096", count)
	}
	SetMemoryBudget(0)
	if count := MemoryLowTierCount(65536, 4096); count != 65536 {
		t.Errorf("MemoryLowTierCount with no process budget = %d, want 65536", count)
	}
}

package connect

// Count caps the sdk's iOS policy leaves at connect's defaults. The iOS packet
// tunnel is killed at about 50 MB and runs at about 34 MiB from its start; its
// ledgers hold the 18-MiB admission target (sdk applyIosDeviceLocalSettings),
// so what no ledger charges comes out of the 14-MiB runtime reserve beside the
// heap the runtime itself needs. A count no ledger charges may hold at most
// memoryBoundIosUnledgeredByteCount there, whatever its input.
//
// The tests that use these build the owner with the settings the iOS device
// gives it: the connect default where the sdk's iOS policy does not change the
// setting, and the process memory budget the packet tunnel sets
// (memoryBoundIosProcessMemoryBudgetByteCount) where a default scales with it.

import (
	"runtime"
	"testing"
)

// The packet tunnel's device target (apple TunnelDeviceMemoryTarget.iosByteCount).
const memoryBoundIosTargetByteCount = 28 * 1024 * 1024

// The packet tunnel's Go soft limit, which it sets as the process memory budget
// (SdkSetMemoryLimit) before it builds its device, so every default that
// scales with MemoryBudget takes it.
const memoryBoundIosProcessMemoryBudgetByteCount = 32 * 1024 * 1024

// The most one count that no ledger charges may retain on the iOS policy: a
// seventh of the 14-MiB runtime reserve, which also carries the goroutine
// stacks (4.9 MiB connected, 7.5 at a storm's peak) and the runtime's
// metadata (about 6 MiB) of the surrogate phone storm.
const memoryBoundIosUnledgeredByteCount = 2 * 1024 * 1024

// Runs f with the process memory budget the iOS packet tunnel sets, and
// restores the previous budget after.
func withMemoryBoundIosProcessMemoryBudget(t *testing.T, f func()) {
	t.Helper()
	previous := MemoryBudget()
	SetMemoryBudget(memoryBoundIosProcessMemoryBudgetByteCount)
	defer SetMemoryBudget(previous)
	f()
}

// What the process retains: the live heap after two collections and the
// goroutine stacks in use. Only a test that owns the process's allocations at
// the time may read it as its owners' cost.
type memoryBoundIosRetained struct {
	heapByteCount  int64
	stackByteCount int64
}

func readMemoryBoundIosRetained() memoryBoundIosRetained {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return memoryBoundIosRetained{
		heapByteCount:  int64(stats.HeapAlloc),
		stackByteCount: int64(stats.StackInuse),
	}
}

func (self memoryBoundIosRetained) since(before memoryBoundIosRetained) memoryBoundIosRetained {
	return memoryBoundIosRetained{
		heapByteCount:  self.heapByteCount - before.heapByteCount,
		stackByteCount: self.stackByteCount - before.stackByteCount,
	}
}

func (self memoryBoundIosRetained) byteCount() int64 {
	return self.heapByteCount + self.stackByteCount
}

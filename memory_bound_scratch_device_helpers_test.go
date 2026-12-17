package connect

// Helpers of the sdk device area's scratch memory bounds that live in connect
// (memory_bound_scratch_device_*_test.go): the blocker's tables, which an iOS
// packet tunnel's device loads at its start. The sdk branch of the same name
// holds the rest of the area and explains the method
// (sdk memory_bound_scratch_device_helpers_test.go).

import (
	"os"
	"runtime"
	"runtime/metrics"
	"testing"
)

// Set to run the tests committed skipped as unbounded on main.
const scratchDeviceUnboundedEnv = "URNETWORK_TEST_SCRATCH_DEVICE_UNBOUNDED"

// Skips a test whose operation is unbounded on main, with what it measured
// there, unless scratchDeviceUnboundedEnv is set.
func scratchDeviceSkipUnbounded(t *testing.T, measured string) {
	t.Helper()
	if os.Getenv(scratchDeviceUnboundedEnv) != "" {
		return
	}
	t.Skip("UNBOUNDED on main: " + measured)
}

// The runtime's heap after two full collections: the live bytes, and the
// bytes and objects ever allocated, every cached span's included.
type scratchDeviceHeap struct {
	liveByteCount    uint64
	allocByteCount   uint64
	allocObjectCount uint64
}

func scratchDeviceSettledHeap() scratchDeviceHeap {
	runtime.GC()
	runtime.GC()
	samples := []metrics.Sample{
		{Name: "/gc/heap/live:bytes"},
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/gc/heap/allocs:objects"},
	}
	metrics.Read(samples)
	return scratchDeviceHeap{
		liveByteCount:    samples[0].Value.Uint64(),
		allocByteCount:   samples[1].Value.Uint64(),
		allocObjectCount: samples[2].Value.Uint64(),
	}
}

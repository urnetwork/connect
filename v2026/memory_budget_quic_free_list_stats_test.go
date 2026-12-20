package connect

import (
	"testing"

	quic "github.com/urnetwork/quic-go/v2026"
)

// The message pools' aggregate stats count what quic-go's free lists hold,
// apart from the message pools' own.
func TestMessagePoolAggregateStatsCountQuicFreeLists(t *testing.T) {
	// a read between two equal ones, as a closing transport may still give
	// buffers back
	var count int
	var byteCount int64
	var stats MessagePoolAggregateStats
	for range 100 {
		count, byteCount = quic.FreeListHeld()
		stats = GetMessagePoolAggregateStats()
		if after, afterByteCount := quic.FreeListHeld(); after == count && afterByteCount == byteCount {
			break
		}
	}
	if stats.QuicFreeListRetainedCount != count || stats.QuicFreeListRetainedByteCount != ByteCount(byteCount) {
		t.Fatalf("aggregate stats count %d quic free list items of %d bytes, want %d of %d",
			stats.QuicFreeListRetainedCount, stats.QuicFreeListRetainedByteCount, count, byteCount)
	}
	if allocations := testing.AllocsPerRun(100, func() {
		GetMessagePoolAggregateStats()
	}); allocations != 0 {
		t.Fatalf("the aggregate stats allocated %f objects, want 0", allocations)
	}
}

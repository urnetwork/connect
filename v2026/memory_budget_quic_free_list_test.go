package connect

// SetMemoryBudget sizes quic-go's process-wide free lists from the target.

import (
	"testing"

	quic "github.com/urnetwork/quic-go/v2026"
)

// A 32-MiB target, the iPhone tunnel's, sets quic-go's free lists to half
// their counts, or their floors; no target, or one past the 64-MiB
// reference, keeps their own. The free lists' counts were fixed, the same on
// a phone as on a server.
func TestSetMemoryBudgetScalesQuicFreeLists(t *testing.T) {
	previous := MemoryBudget()
	t.Cleanup(func() {
		SetMemoryBudget(previous)
	})
	maxCounts := func() map[string]int {
		counts := map[string]int{}
		for _, stat := range quic.FreeListStats() {
			counts[stat.Name] = stat.MaxCount
		}
		return counts
	}
	defaults := map[string]int{
		"packet buffers":         64,
		"large packet buffers":   16,
		"STREAM frames":          64,
		"sent packets":           256,
		"DATAGRAM buffers":       64,
		"DATAGRAM frames":        64,
		"MAX_DATA frames":        64,
		"MAX_STREAM_DATA frames": 64,
	}
	for _, c := range []struct {
		target    ByteCount
		scale     float64
		maxCounts map[string]int
	}{
		{mib(32), 0.5, map[string]int{
			"packet buffers":         32,
			"large packet buffers":   10,
			"STREAM frames":          32,
			"sent packets":           128,
			"DATAGRAM buffers":       32,
			"DATAGRAM frames":        32,
			"MAX_DATA frames":        32,
			"MAX_STREAM_DATA frames": 32,
		}},
		{0, 1, defaults},
		{mib(128), 1, defaults},
		{mib(16), 0.25, map[string]int{
			"packet buffers":         16,
			"large packet buffers":   10,
			"STREAM frames":          16,
			"sent packets":           64,
			"DATAGRAM buffers":       16,
			"DATAGRAM frames":        16,
			"MAX_DATA frames":        16,
			"MAX_STREAM_DATA frames": 16,
		}},
	} {
		SetMemoryBudget(c.target)
		if scale := quic.FreeListScale(); scale != c.scale {
			t.Fatalf("target %d: free list scale %v, want %v", c.target, scale, c.scale)
		}
		got := maxCounts()
		for name, want := range c.maxCounts {
			if got[name] != want {
				t.Fatalf("target %d: %s hold at most %d, want %d (%v)", c.target, name, got[name], want, got)
			}
		}
		if len(got) != len(c.maxCounts) {
			t.Fatalf("target %d: free lists %v, want %v", c.target, got, c.maxCounts)
		}
	}
}

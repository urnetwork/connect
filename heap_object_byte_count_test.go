package connect

import (
	"runtime"
	"testing"
)

var heapObjectByteCountSink []byte

// What HeapObjectByteCount answers is what the heap gives: the bytes a
// pointer-free allocation takes, as ReadMemStats counts them, on both sides of
// every class's size and at the pages past the largest.
func TestHeapObjectByteCountIsWhatTheHeapGives(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	sizes := []int{}
	for _, classByteCount := range heapSizeClassByteCounts {
		sizes = append(sizes, classByteCount-1, classByteCount, classByteCount+1)
	}
	sizes = append(sizes, 40*1024, 40*1024+1, 100*1024+7)
	const count = 16
	for _, byteCount := range sizes {
		// past the tiny allocator's 16 bytes, which packs smaller pointer-free
		// objects together
		if byteCount < 16 {
			continue
		}
		// a collection that starts among the allocations makes its own, the
		// process's first its mark workers; one now leaves the heap far from
		// the next
		runtime.GC()
		var before runtime.MemStats
		var after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range count {
			heapObjectByteCountSink = make([]byte, byteCount)
		}
		runtime.ReadMemStats(&after)
		if got := ByteCount(after.TotalAlloc-before.TotalAlloc) / count; got != HeapObjectByteCount(byteCount) {
			t.Fatalf("an object of %d bytes takes %d of the heap, counted as %d", byteCount, got, HeapObjectByteCount(byteCount))
		}
	}
	if HeapObjectByteCount(0) != 0 || HeapObjectByteCount(1) != 8 || HeapObjectByteCount(9) != 16 {
		t.Errorf("small objects counted as %d, %d and %d", HeapObjectByteCount(0), HeapObjectByteCount(1), HeapObjectByteCount(9))
	}
}

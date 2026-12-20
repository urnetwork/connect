package connect

import (
	"runtime"
	"testing"
)

// What the pools hold free is counted at what the heap gives it: filled to
// their caps for a 32-MiB budget and emptied by a crossing, the pools free the
// bytes the count held, each pool on its own, within 1% and 4 KiB. A backstop
// counts the crossing and the bytes. Runs in a process of its own: it reads
// the live heap.
func TestPoolRetainedStatsCountTheHeapThePoolsHold(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	ResizeMessagePoolsForMemoryBudget(mib(32))
	// the sizes and the first collections' own objects are made before
	GetPoolRetainedStats()
	liveByteCount := func() ByteCount {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return ByteCount(stats.HeapAlloc)
	}
	liveByteCount()
	pools := []struct {
		name  string
		fill  func()
		read  func(stats PoolRetainedStats) ByteCount
		clear func()
	}{
		{
			name: "message pools",
			fill: func() {
				for _, class := range GetMessagePoolClassStats() {
					messages := [][]byte{}
					for range class.Capacity {
						messages = append(messages, MessagePoolGet(class.Size))
					}
					for _, message := range messages {
						MessagePoolReturn(message)
					}
				}
			},
			read: func(stats PoolRetainedStats) ByteCount { return stats.MessagePoolByteCount },
			clear: func() {
				for _, pool := range orderedMessagePools() {
					pool.Clear()
				}
			},
		},
		{
			name: "send items",
			fill: func() {
				for range sendItemPoolCapacity {
					(&sendItem{}).messagePoolReturn()
				}
				for range sendRecordOverflowPoolCapacity {
					returnSendAckSetOverflow(&sendAckSetOverflow{})
					returnNoAckSendSetOverflow(&noAckSendSetOverflow{})
				}
			},
			read:  func(stats PoolRetainedStats) ByteCount { return stats.SendItemPoolByteCount },
			clear: clearSendItemPool,
		},
		{
			name: "decoded packs",
			fill: func() {
				for range decodedPackOwnerPoolCapacity {
					inboundDecodedPackOwners.put(&decodedPackOwner{})
				}
				for range decodedTransferFramePoolCapacity {
					inboundDecodedTransferFrames.put(&decodedTransferFrame{})
				}
			},
			read: func(stats PoolRetainedStats) ByteCount { return stats.DecodedPackPoolByteCount },
			clear: func() {
				inboundDecodedPackOwners.clear()
				inboundDecodedTransferFrames.clear()
			},
		},
	}
	judge := func(name string, countedByteCount ByteCount, freedByteCount ByteCount) {
		t.Helper()
		t.Logf("%s: counted %d, freed %d", name, countedByteCount, freedByteCount)
		if difference := max(countedByteCount-freedByteCount, freedByteCount-countedByteCount); countedByteCount/100+4096 < difference {
			t.Errorf("%s: %d bytes counted, and %d freed", name, countedByteCount, freedByteCount)
		}
	}
	ClearMessagePools()
	for _, pool := range pools {
		if byteCount := pool.read(GetPoolRetainedStats()); byteCount != 0 {
			t.Fatalf("%s: %d bytes counted in the emptied pools", pool.name, byteCount)
		}
		pool.fill()
		countedByteCount := pool.read(GetPoolRetainedStats())
		before := liveByteCount()
		pool.clear()
		judge(pool.name, countedByteCount, before-liveByteCount())
		if countedByteCount == 0 {
			t.Errorf("%s: nothing counted at the cap", pool.name)
		}
	}

	memoryBackstopTrimTestFillToCaps()
	stats := GetPoolRetainedStats()
	line := ByteCount(25 * 1024 * 1024)
	backstop, reading := newMemoryBackstopTest(line, 0)
	reading.byteCount.Store(int64(line + 1))
	before := liveByteCount()
	backstop.Over()
	freedByteCount := before - liveByteCount()
	judge("all", stats.TotalByteCount()-stats.QuicFreeListByteCount, freedByteCount)
	if trimmed := backstop.Stats(); trimmed.PoolTrimCount != 1 || trimmed.PoolTrimByteCount != stats.TotalByteCount()-stats.QuicFreeListByteCount {
		t.Errorf("the backstop counts %d crossings that let go of %d bytes, want 1 of %d",
			trimmed.PoolTrimCount, trimmed.PoolTrimByteCount, stats.TotalByteCount()-stats.QuicFreeListByteCount)
	}
}

// The memory brake reads the count with each of its samples, so it allocates
// nothing once the sizes are made.
func TestPoolRetainedStatsAllocateNothing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	GetPoolRetainedStats()
	if count := testing.AllocsPerRun(1000, func() { GetPoolRetainedStats() }); count != 0 {
		t.Errorf("a read of the pools allocates %.2f objects", count)
	}
}

// Backstops of different lines, in one process, each empty the pools once a
// crossing of their own, and the line one backstop's readings are under does
// not arm the other's.
func TestPoolTrimLinesCrossOnTheirOwn(t *testing.T) {
	lines := &poolTrimLines{overLines: map[ByteCount]struct{}{}}
	for i, c := range []struct {
		line    ByteCount
		reading ByteCount
		crossed bool
	}{
		{line: 25, reading: 25, crossed: false},
		{line: 25, reading: 30, crossed: true},
		{line: 40, reading: 30, crossed: false},
		{line: 25, reading: 35, crossed: false},
		{line: 40, reading: 45, crossed: true},
		{line: 25, reading: 45, crossed: false},
		{line: 40, reading: 30, crossed: false},
		{line: 25, reading: 30, crossed: false},
		{line: 40, reading: 41, crossed: true},
		{line: 25, reading: 20, crossed: false},
		{line: 25, reading: 26, crossed: true},
	} {
		if crossed := lines.cross(c.line, c.reading); crossed != c.crossed {
			t.Errorf("step %d, a reading of %d against %d: crossed %t, want %t", i, c.reading, c.line, crossed, c.crossed)
		}
	}
	lines.cross(25, 0)
	lines.cross(40, 0)
	if len(lines.overLines) != 0 {
		t.Errorf("%d lines kept with every reading under them", len(lines.overLines))
	}
}

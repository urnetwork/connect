package connect

import (
	"encoding/binary"
	"testing"
	"unsafe"
)

// Turns the per-tag split on or off for one test and restores it after.
func setMessagePoolTagStatsForTest(t *testing.T, enabled bool) {
	t.Helper()
	previous := SetMessagePoolTagStats(enabled)
	t.Cleanup(func() {
		SetMessagePoolTagStats(previous)
	})
}

// The shards of pool that hold per-tag counters.
func messagePoolTagCountShards(pool *messagePool) int {
	count := 0
	for shardIndex := range messagePoolShardCount {
		shard := &pool.shards[shardIndex]
		shard.stateLock.Lock()
		if shard.tagCounts != nil {
			count += 1
		}
		shard.stateLock.Unlock()
	}
	return count
}

// Each shard kept three [256]uint64 tag arrays inline: 6 KiB a shard, 24 KiB a
// class, about 120 KiB over the five classes, live from the pools' creation
// for diagnostics only. A process that does not ask for the split allocates
// none of it; its pools still count every take, return and creation.
func TestMessagePoolTagStatsOffAllocatesNoTagCounters(t *testing.T) {
	if messagePoolSnapshotInFreshProcess(t) {
		return
	}
	// a fresh process at the default log level has never asked for the split
	ResetMessagePoolStats()
	held := [][]byte{}
	for _, n := range []int{40, 200, 1500, 3000, 6000, 10000} {
		message, pooled := MessagePoolGetDetailedWithTag(n, 7)
		if !pooled {
			t.Fatalf("a %d-byte message is not pooled", n)
		}
		held = append(held, message)
	}
	for _, message := range held {
		MessagePoolReturn(message)
	}
	for _, pool := range orderedMessagePools() {
		if shards := messagePoolTagCountShards(pool); shards != 0 {
			t.Fatalf("pool[%d] has tag counters in %d shards with tag stats off", pool.size, shards)
		}
	}
	taken, returned, _ := MessagePoolCounts()
	if taken != uint64(len(held)) || returned != uint64(len(held)) {
		t.Fatalf("with tag stats off the pools counted %d taken / %d returned, want %d each", taken, returned, len(held))
	}
	for size, tagRatios := range MessagePoolStats() {
		if len(tagRatios) != 0 {
			t.Fatalf("with tag stats off pool[%d] reports %d tags", size, len(tagRatios))
		}
	}

	// the fixed state of a class: four shards of counters, locks and free-list
	// headers, 24.9 KiB a class with the inline tag arrays
	size := unsafe.Sizeof(messagePool{})
	t.Logf("a pool class is %d bytes of fixed state, %d over the %d classes", size, int(size)*len(orderedMessagePools()), len(orderedMessagePools()))
	if 1024 < size {
		t.Fatalf("a pool class is %d bytes of fixed state, want at most 1 KiB", size)
	}
}

// With tag stats on, each tag counts what it counted when the split was always
// kept: a take of a warmed buffer is a creation for its tag, a take of a
// returned buffer is not, a share's return counts nothing until the final
// return, and the aggregates are the sums over the tags.
func TestMessagePoolTagStatsOnCountsEachTag(t *testing.T) {
	setMessagePoolTagStatsForTest(t, true)
	pool := newMessagePool(256, 8)
	if shards := messagePoolTagCountShards(pool); shards != messagePoolShardCount {
		t.Fatalf("a pool created with tag stats on has tag counters in %d shards, want %d", shards, messagePoolShardCount)
	}
	pool.warm(2)

	// tag 7: two warmed buffers (shards 0 and 1) and one miss (shard 2), all
	// creations for the tag
	tag7 := [][]byte{}
	for range 3 {
		tag7 = append(tag7, pool.take(10, 7))
	}
	for _, message := range tag7 {
		if !pool.release(message[:pool.size+MessagePoolMetaByteCount]) {
			t.Fatal("a tag 7 buffer did not return")
		}
	}
	// tag 9: two reused buffers, no creation; one is shared once, and its
	// first return is not a return of the root. Takes pick shards in turn, so
	// start again at the shards the returned buffers went back to.
	pool.nextShard.Store(0)
	tag9 := [][]byte{}
	for range 2 {
		tag9 = append(tag9, pool.take(10, 9))
	}
	shared := tag9[0][:pool.size+MessagePoolMetaByteCount]
	func() {
		shard, _ := pool.shardFor(shared)
		shard.stateLock.Lock()
		defer shard.stateLock.Unlock()
		// a read-only share takes a second reference to the root
		binary.BigEndian.PutUint16(shared[pool.size+10:], 2)
	}()
	if pool.release(shared) {
		t.Fatal("the shared buffer's first return returned the root")
	}
	for _, message := range tag9 {
		if !pool.release(message[:pool.size+MessagePoolMetaByteCount]) {
			t.Fatal("a tag 9 buffer did not return")
		}
	}

	tagCounts, ok := pool.tagSnapshot()
	if !ok {
		t.Fatal("tag stats are on but the pool has no tag snapshot")
	}
	want := messagePoolTagCounts{}
	want.taken[7], want.created[7], want.returned[7] = 3, 3, 3
	want.taken[9], want.created[9], want.returned[9] = 2, 0, 2
	if *tagCounts != want {
		for tag := range 256 {
			if tagCounts.taken[tag] != want.taken[tag] || tagCounts.created[tag] != want.created[tag] || tagCounts.returned[tag] != want.returned[tag] {
				t.Errorf(
					"tag %d counted %d taken / %d created / %d returned, want %d / %d / %d",
					tag,
					tagCounts.taken[tag], tagCounts.created[tag], tagCounts.returned[tag],
					want.taken[tag], want.created[tag], want.returned[tag],
				)
			}
		}
		t.FailNow()
	}
	snapshot := pool.snapshot()
	if snapshot.taken != 5 || snapshot.created != 3 || snapshot.returned != 5 {
		t.Fatalf("the pool counted %d taken / %d created / %d returned, want 5 / 3 / 5", snapshot.taken, snapshot.created, snapshot.returned)
	}

	pool.resetStats()
	if tagCounts, ok := pool.tagSnapshot(); !ok || *tagCounts != (messagePoolTagCounts{}) {
		t.Fatal("a reset left tag counts")
	}
}

// The split is a switch on the live pools: on, the process's classes report
// per-tag ratios as before; off, they drop the counters and keep counting.
func TestMessagePoolTagStatsSwitchesLivePools(t *testing.T) {
	setMessagePoolTagStatsForTest(t, false)
	for _, pool := range orderedMessagePools() {
		if shards := messagePoolTagCountShards(pool); shards != 0 {
			t.Fatalf("pool[%d] kept tag counters in %d shards after the split was turned off", pool.size, shards)
		}
	}

	SetMessagePoolTagStats(true)
	for _, pool := range orderedMessagePools() {
		if shards := messagePoolTagCountShards(pool); shards != messagePoolShardCount {
			t.Fatalf("pool[%d] has tag counters in %d shards after the split was turned on, want %d", pool.size, shards, messagePoolShardCount)
		}
	}
	const tag = 211
	message, pooled := MessagePoolGetDetailedWithTag(1500, tag)
	if !pooled {
		t.Fatal("a 1500-byte message is not pooled")
	}
	MessagePoolReturn(message)
	found := false
	for size, tagRatios := range MessagePoolStats() {
		if ratio, ok := tagRatios[tag]; ok {
			found = true
			if size != packetPoolSize || ratio != 1 {
				t.Fatalf("tag %d reports pool[%d] ratio %.2f, want pool[%d] 1.00", tag, size, ratio, packetPoolSize)
			}
		}
	}
	if !found {
		t.Fatalf("tag %d is missing from the per-tag stats", tag)
	}

	takenBefore, _, _ := MessagePoolCounts()
	SetMessagePoolTagStats(false)
	for _, pool := range orderedMessagePools() {
		if shards := messagePoolTagCountShards(pool); shards != 0 {
			t.Fatalf("pool[%d] kept tag counters in %d shards after the split was turned off", pool.size, shards)
		}
	}
	message = MessagePoolGet(1500)
	MessagePoolReturn(message)
	if takenAfter, _, _ := MessagePoolCounts(); takenAfter <= takenBefore {
		t.Fatalf("with the split off the pools stopped counting takes: %d -> %d", takenBefore, takenAfter)
	}
}

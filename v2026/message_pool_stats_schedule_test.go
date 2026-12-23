package connect

// The pool stats schedule (startPoolStats): a pass at the pools' first use and
// one at the first check of a pool operation an interval after each pass
// ends, run by that operation, with no goroutine of its own.

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Takes and returns enough buffers of pool that each of its shards checks its
// stats schedule: the last of poolStatsCheckMask+1 takes of each shard, and of
// as many returns.
func poolStatsCheckEveryShard(pool *messagePool) {
	for range (poolStatsCheckMask + 1) * messagePoolShardCount {
		poolStatsTakeAndReturn(pool)
	}
}

// One take of pool and its return, as MessagePoolGet and MessagePoolReturn.
func poolStatsTakeAndReturn(pool *messagePool) {
	message := pool.take(1, 0)
	pool.release(message[:cap(message)])
}

// The root cause: each pass ran on a goroutine the runtime started for its
// timer (time.AfterFunc), one a minute for the life of every process that
// used a message pool. A pass runs on the pool operation that finds it due:
// during each pass, the first at the schedule's start and one each interval
// after, the bubble holds the goroutines it held before the schedule (the
// test's and synctest's own), and no other.
func TestMessagePoolStatsPassStartsNoGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newMessagePool(smallPacketPoolSize, 1)
		goroutineCount := idleBubbleGoroutinesMatching(func(string, string) bool { return true })
		var stateLock sync.Mutex
		passGoroutineCounts := []int{}
		startPoolStats([]*messagePool{pool}, time.Minute, func() bool { return true }, func([]*messagePool) {
			passGoroutineCount := idleBubbleGoroutinesMatching(func(string, string) bool { return true })
			stateLock.Lock()
			defer stateLock.Unlock()
			passGoroutineCounts = append(passGoroutineCounts, passGoroutineCount)
		})
		for range 3 {
			synctest.Wait()
			time.Sleep(time.Minute)
			poolStatsCheckEveryShard(pool)
		}
		synctest.Wait()
		stateLock.Lock()
		defer stateLock.Unlock()
		if len(passGoroutineCounts) != 4 {
			t.Fatalf("%d passes over 3 intervals, want 4", len(passGoroutineCounts))
		}
		for i, passGoroutineCount := range passGoroutineCounts {
			if passGoroutineCount != goroutineCount {
				t.Errorf("pass %d ran with %d goroutines in the bubble, want the %d before the schedule: %v", i+1, passGoroutineCount, goroutineCount, idleBubbleGoroutineWaitFrames())
			}
		}
	})
}

// The first pass runs at the schedule's start and the next at the first check
// an interval after it ended, each over the schedule's pools: a check before
// the interval runs none.
func TestMessagePoolStatsPassesRunOnTheirInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pools := []*messagePool{newMessagePool(smallPacketPoolSize, 1)}
		var passCount atomic.Int64
		startPoolStats(pools, time.Minute, func() bool { return true }, func(passPools []*messagePool) {
			if len(passPools) != 1 || passPools[0] != pools[0] {
				t.Errorf("a pass over %d pools, want the schedule's one", len(passPools))
			}
			passCount.Add(1)
		})
		for pass := int64(1); pass <= 4; pass += 1 {
			if count := passCount.Load(); count != pass {
				t.Fatalf("%d passes, want %d", count, pass)
			}
			time.Sleep(time.Minute - time.Nanosecond)
			poolStatsCheckEveryShard(pools[0])
			if count := passCount.Load(); count != pass {
				t.Fatalf("%d passes before the interval ended, want %d", count, pass)
			}
			time.Sleep(time.Nanosecond)
			poolStatsCheckEveryShard(pools[0])
		}
	})
}

// A due pass waits for a check: the takes and returns of a shard between two
// checks run none, and its next take checks.
func TestMessagePoolStatsDuePassRunsAtTheNextCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newMessagePool(smallPacketPoolSize, 1)
		var passCount atomic.Int64
		startPoolStats([]*messagePool{pool}, time.Minute, func() bool { return true }, func([]*messagePool) {
			passCount.Add(1)
		})
		time.Sleep(time.Hour)
		// every shard one operation short of its check, takes and returns alike
		for range poolStatsCheckMask * messagePoolShardCount {
			poolStatsTakeAndReturn(pool)
		}
		if count := passCount.Load(); count != 1 {
			t.Fatalf("%d passes before a check, want 1", count)
		}
		message := pool.take(1, 0)
		if count := passCount.Load(); count != 2 {
			t.Fatalf("%d passes after a shard's check, want 2", count)
		}
		pool.release(message[:cap(message)])
	})
}

// A schedule that is not enabled runs no pass; the first check after it is
// enabled runs one, and the passes keep their interval from there. A level
// lowered again stops them.
func TestMessagePoolStatsEnabledLaterRunsAPassAtTheNextCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newMessagePool(smallPacketPoolSize, 1)
		var enabled atomic.Bool
		var passCount atomic.Int64
		startPoolStats([]*messagePool{pool}, time.Minute, enabled.Load, func([]*messagePool) {
			passCount.Add(1)
		})
		time.Sleep(5 * time.Minute)
		poolStatsCheckEveryShard(pool)
		if count := passCount.Load(); count != 0 {
			t.Fatalf("%d passes while not enabled, want none", count)
		}
		enabled.Store(true)
		poolStatsCheckEveryShard(pool)
		if count := passCount.Load(); count != 1 {
			t.Fatalf("%d passes at the first check once enabled, want 1", count)
		}
		time.Sleep(time.Minute / 2)
		poolStatsCheckEveryShard(pool)
		if count := passCount.Load(); count != 1 {
			t.Fatalf("%d passes within the interval, want 1", count)
		}
		time.Sleep(time.Minute / 2)
		poolStatsCheckEveryShard(pool)
		if count := passCount.Load(); count != 2 {
			t.Fatalf("%d passes after the interval, want 2", count)
		}
		enabled.Store(false)
		time.Sleep(time.Minute)
		poolStatsCheckEveryShard(pool)
		if count := passCount.Load(); count != 2 {
			t.Fatalf("%d passes once disabled, want 2", count)
		}
	})
}

// A pass that panics ends the passes, as a panic ended the loop they replace.
func TestMessagePoolStatsPanicEndsThePasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newMessagePool(smallPacketPoolSize, 1)
		var passCount atomic.Int64
		startPoolStats([]*messagePool{pool}, time.Minute, func() bool { return true }, func([]*messagePool) {
			if passCount.Add(1) == 2 {
				panic("synthetic pool stats failure")
			}
		})
		for range 10 {
			time.Sleep(time.Minute)
			poolStatsCheckEveryShard(pool)
		}
		if count := passCount.Load(); count != 2 {
			t.Fatalf("%d passes, want 2: the panicking pass is the last", count)
		}
	})
}

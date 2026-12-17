package connect

// The pool stats schedule (startPoolStats): a pass at the pools' first use and
// one an interval after each pass ends, with no goroutine between them.

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The first pass runs at once and the next an interval after it, each over
// the pools the schedule was started with, and nothing of the schedule is left
// running between passes.
func TestMessagePoolStatsPassesRunOnTheirInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pools := []*messagePool{newMessagePool(smallPacketPoolSize, 1)}
		var passCount atomic.Int64
		startPoolStats(pools, time.Minute, func(passPools []*messagePool) {
			if len(passPools) != 1 || passPools[0] != pools[0] {
				t.Errorf("a pass over %d pools, want the schedule's one", len(passPools))
			}
			passCount.Add(1)
		})
		for pass := int64(1); pass <= 4; pass += 1 {
			synctest.Wait()
			if count := passCount.Load(); count != pass {
				t.Fatalf("%d passes, want %d", count, pass)
			}
			if count := memoryBoundBubbleGoroutines("connect.startPoolStats"); count != 0 {
				t.Fatalf("%d pool stats goroutines between passes, want none", count)
			}
			time.Sleep(time.Minute - time.Nanosecond)
			synctest.Wait()
			if count := passCount.Load(); count != pass {
				t.Fatalf("%d passes before the interval ended, want %d", count, pass)
			}
			time.Sleep(time.Nanosecond)
		}
	})
}

// A pass that panics ends the passes, as a panic ended the loop they replace.
func TestMessagePoolStatsPanicEndsThePasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var passCount atomic.Int64
		startPoolStats(nil, time.Minute, func([]*messagePool) {
			if passCount.Add(1) == 2 {
				panic("synthetic pool stats failure")
			}
		})
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if count := passCount.Load(); count != 2 {
			t.Fatalf("%d passes, want 2: the panicking pass is the last", count)
		}
	})
}

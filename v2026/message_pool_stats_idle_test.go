package connect

// The pool stats pass parks no goroutine between passes (the 2026-12-16 idle
// goroutine inventory: one poolStats loop, about 16 KiB of stack, parked for
// the life of every process that used a message pool).

import (
	"testing"
	"time"
)

// Once the pools exist, no goroutine waits in the pool stats between passes.
// A pass runs at the pools' first use and once a minute after, briefly, so a
// scan that lands on one looks again.
func TestMessagePoolStatsParkNoGoroutineBetweenPasses(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	for attempt := 0; ; attempt += 1 {
		stacks := lifecycleResidueStacks()
		count := lifecycleResidueCount(stacks, "github.com/urnetwork/connect/v2026.poolStats")
		if count == 0 {
			return
		}
		if attempt == 100 {
			t.Fatalf("%d goroutines in the pool stats between passes, want none\n%s", count, stacks)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

package lagdriftsim

import (
	"testing"
	"time"
)

// The CPU time a fit is measured by grows with work and never runs back.
func TestProcessCpuCountsWork(t *testing.T) {
	start := processCpu()
	if start < 0 || time.Hour < start {
		t.Fatalf("the process has used %s of CPU so far", start)
	}
	deadline := time.Now().Add(10 * time.Second)
	last := start
	for last-start < 50*time.Millisecond {
		if deadline.Before(time.Now()) {
			t.Fatalf("ten seconds of work counted as %s", last-start)
		}
		now := processCpu()
		if now < last {
			t.Fatalf("the CPU time ran back from %s to %s", last, now)
		}
		last = now
	}
}

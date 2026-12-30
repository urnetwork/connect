package connect

// FLIGHTGATEFIX §34.2. A receiver holding ReceiveQueueMaxByteCount and blocked
// at a hole cannot evict anything to fit an arrival above everything it holds,
// so it drops that arrival and sends no acknowledgement for it. The transfer
// still completes.

import (
	"testing"
	"time"
)

// receiverBudgetRun offers a payload over a mixed route with one direct
// hole and a receiver whose queue is small enough to fill behind it.
func receiverBudgetRun(
	t testing.TB,
	budget ByteCount,
	messageCount int,
) (time.Duration, ClientSendRecoveryStatsSnapshot, uint64) {
	t.Helper()
	harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
		fastLatency:              20 * time.Millisecond,
		slowLatency:              200 * time.Millisecond,
		fastSerialization:        time.Millisecond,
		slowSerialization:        4 * time.Millisecond,
		replySerialization:       time.Millisecond,
		receiveQueueMaxByteCount: budget,
		// The hole opens at the 25th data frame on either lane rather than
		// the 25th on the direct lane. The flight gate routes this payload
		// onto the relay: measured, the direct lane carried 24 frames and the
		// relay 144, so a direct-lane hole at 25 was unreachable by one frame
		// and this row's precondition came from lane reordering, not from the
		// hole. A lane-agnostic hole is reached on every run. The receive-side
		// mechanism the row reads — a full hold blocked at a gap refusing what
		// arrives above it — does not depend on which lane lost the frame.
		dataDropOnce: 25,
		// Force the overflow rather than racing for it. The hole at frame 25
		// is deterministic already; this holds the arrivals behind it until
		// enough have piled up to carry the queue past its cap, so the
		// precondition this row needs is a counted event rather than one
		// goroutine outpacing another (THROUGHPUTFIX 23).
		//
		// Sized just past the cap, not far past it. The queue holds 8 KiB
		// against ~900 byte messages, so about nine frames fill it and ten
		// carries it over by one. Depth costs recovery time superlinearly
		// here and buys no more drops.
		holdAfterFastDrop:  10,
		deferTimeoutResend: true,
	})
	start := time.Now()
	stats := harness.run(t, messageCount)
	// The barrier is this row's precondition, so the row proves it fired
	// rather than inferring it from the drops it was meant to force. This is
	// what makes the row fail deterministically with the barrier removed:
	// without it the overflow is a race and the drop count alone cannot say
	// which way the race went.
	if released := harness.holdReleasedCount.Load(); released < 10 {
		// Per-lane carriage is in the message because the likeliest reason the
		// barrier does not fire is that the hole never opens: the induced drop
		// counts data frames on the fast lane only, and if the flight gate
		// routes the data onto the slow lane that count never reaches its
		// index. A run that finishes quickly with 0 released and a fast lane
		// that carried fewer data frames than the drop index is that case.
		t.Fatalf(
			"the overflow barrier released %d frames against the 10 it holds, so the receive queue was not carried past its cap by a counted event and this run's drops, if any, are scheduling luck; fast lane carried %d and dropped %d, slow lane carried %d and dropped %d",
			released,
			harness.fastCarried.Load(), harness.fastDropped.Load(),
			harness.slowCarried.Load(), harness.slowDropped.Load(),
		)
	}
	// Drops and tentative evictions are complementary readings of the same
	// hold pressure since THROUGHPUTFIX §37.20. Under committed-prefix
	// acknowledgement a full hold keeps the sequence-earliest items and
	// removes the latest while it is still tentative, so pressure that used to
	// appear entirely as a refused arrival now appears partly as a tentative
	// eviction. Reading only one of them made this arm look as though nothing
	// happened.
	receiveStats := harness.receiver.ReceiveStats()
	return time.Since(start), stats,
		receiveStats.ReceiveQueueDropCount + receiveStats.ReceiveQueueTentativeEvictionCount
}

// The precondition §34.2 names, made observable: a receiver blocked at a
// direct hole fills its queue and then drops what arrives, on every lane,
// unacknowledged. A drop run is recovered, not fatal.
func TestReceiverBudgetDropsArrivalsAboveAHoleAndCompletes(t *testing.T) {
	if testing.Short() {
		t.Skip("receiver budget")
	}
	// the mechanism needs only enough traffic to fill an 8 KiB hold behind
	// the hole, which a dozen frames do
	const messageCount = 60
	elapsed, stats, dropped := receiverBudgetRun(t, 8<<10, messageCount)
	t.Logf("%s, %d dropped, rto=%d deferred=%d gap=%d",
		elapsed.Truncate(time.Millisecond), dropped,
		stats.TimeoutResendWriteCount, stats.TimeoutResendDeferCount, stats.SelectiveGapWriteCount)
	if dropped == 0 {
		t.Fatal("the receiver dropped nothing, so the shape §34.2 names was not reached")
	}
	// The ceiling is derived rather than flat, because the run's length is what
	// the receiver dropped: the relay's round trip here is 400 ms and its probe
	// round trip 800 ms, the first write waits at most the resend cap, and the
	// factor of two is the allowance for running inside the whole suite.
	settings := DefaultSendBufferSettings()
	const laneRoundTrip = 400 * time.Millisecond
	probeRoundTrip := max(
		time.Duration(float32(laneRoundTrip)*settings.RttScale),
		settings.RttMinResendInterval,
	)
	bound := settings.MaxResendInterval + 2*time.Duration(dropped)*(laneRoundTrip+probeRoundTrip)
	if bound < elapsed {
		t.Errorf("the run took %s over %d messages with %d arrivals dropped, want at most %s",
			elapsed, messageCount, dropped, bound)
	}
}

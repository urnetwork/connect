//go:build flightgate_next

package connect

// FLIGHTGATEFIX §20.3. These measure the mixed-lane behaviour the removed
// mechanisms were built for. They are the specification the affinity
// candidate of §20.5 is measured against, not a gate on this landing, so
// they build only under the flightgate_next tag.

import (
	"testing"
	"time"
)

// A clean mixed route, no loss: acknowledgements that ride the healthy
// direct lane arrive far ahead of the ones that ride the relay, and the
// sender's selective-gap scoreboard must not read that ack-lane spread as
// loss. The relay-only arm is the merged behaviour; the affine arm must not
// be worse than it (FLIGHTGATEFIX §14).
func TestMixedLaneAckAffinityDoesNotRaiseGapResends(t *testing.T) {
	if testing.Short() {
		t.Skip("mixed-lane gap reproduction")
	}
	const (
		fastDelay    = 2 * time.Millisecond
		slowDelay    = 40 * time.Millisecond
		messageCount = 600
	)
	relayOnlyHarness := newMixedLaneGapHarness(t, fastDelay, slowDelay, true)
	relayOnlyHarness.startReverseLoad(time.Millisecond)
	relayOnly := relayOnlyHarness.run(t, messageCount)
	affineHarness := newMixedLaneGapHarness(t, fastDelay, slowDelay, false)
	affineHarness.startReverseLoad(time.Millisecond)
	affine := affineHarness.run(t, messageCount)
	report := func(name string, stats ClientSendRecoveryStatsSnapshot) {
		t.Logf(
			"%s: gap=%d unreliable-gap=%d reorder-suspected=%d rto=%d tail-probe=%d cumulative-probe=%d reductions=%d",
			name,
			stats.SelectiveGapWriteCount,
			stats.UnreliableFlightGapCount,
			stats.UnreliableFlightGapReorderSuspected,
			stats.TimeoutResendWriteCount,
			stats.AckTailProbeWriteCount,
			stats.CumulativeProbeWriteCount,
			stats.UnreliableFlightReductionCount,
		)
	}
	report("relay-only acks", relayOnly)
	report("affine acks    ", affine)
	if relayOnly.SelectiveGapWriteCount < affine.SelectiveGapWriteCount {
		t.Fatalf(
			"ack affinity raised selective-gap resends from %d to %d over %d messages on a lossless link",
			relayOnly.SelectiveGapWriteCount,
			affine.SelectiveGapWriteCount,
			messageCount,
		)
	}
}

// TestMixedLaneGapResendBaseline reports the sender's recovery counters for
// one arm, so the same file can be run at any commit of the program to
// attribute a rise to one item. It never fails.
func TestMixedLaneGapResendBaseline(t *testing.T) {
	if testing.Short() {
		t.Skip("mixed-lane gap baseline")
	}
	const (
		fastDelay    = 2 * time.Millisecond
		slowDelay    = 40 * time.Millisecond
		messageCount = 600
	)
	harness := newMixedLaneGapHarness(t, fastDelay, slowDelay, false)
	harness.startReverseLoad(time.Millisecond)
	stats := harness.run(t, messageCount)
	t.Logf(
		"BASELINE gap=%d unreliable-gap=%d reorder-suspected=%d rto=%d tail-probe=%d cumulative-probe=%d reductions=%d initial=%d",
		stats.SelectiveGapWriteCount,
		stats.UnreliableFlightGapCount,
		stats.UnreliableFlightGapReorderSuspected,
		stats.TimeoutResendWriteCount,
		stats.AckTailProbeWriteCount,
		stats.CumulativeProbeWriteCount,
		stats.UnreliableFlightReductionCount,
		stats.InitialWriteCount,
	)
}

// FLIGHTGATEFIX §15. The device runs show a retransmit storm that has
// nothing to do with the flight gate: thirteen to nineteen thousand timeout
// resends in three minutes on builds where the flight never waited once,
// including runs carried entirely by the reliable peer lane. A lane with a
// bandwidth reproduces it: the sender writes a window into a route that
// drains at link rate, so an item's acknowledgement cannot come back inside
// the retransmit timer that started when the item was queued, and the whole
// window is rewritten every interval.

// FLIGHTGATEFIX §19.6 pre-flight. A lossy direct lane at the campaign's
// two loss rates must still carry the payload to completion, and the run
// records what it cost. The grace is no longer a setting to compare
// against: D3 deleted MixedLaneAckReorderGrace because the deferral is a
// sound rule rather than optional insurance, so this is a single arm.
func TestMixedLaneLossyDirectLaneCompletes(t *testing.T) {
	if testing.Short() {
		t.Skip("lossy mixed-lane goodput")
	}
	const messageCount = 400
	for _, dropFraction := range []float64{0.01, 0.03} {
		harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
			fastLatency:        2 * time.Millisecond,
			slowLatency:        40 * time.Millisecond,
			fastDropFraction:   dropFraction,
			deferTimeoutResend: true,
		})
		start := time.Now()
		stats := harness.run(t, messageCount)
		t.Logf("drop %.0f%%: %s (gap=%d rto=%d deferred=%d reductions=%d)",
			100*dropFraction, time.Since(start).Truncate(time.Millisecond),
			stats.SelectiveGapWriteCount, stats.TimeoutResendWriteCount,
			stats.TimeoutResendDeferCount, stats.UnreliableFlightReductionCount)
	}
}

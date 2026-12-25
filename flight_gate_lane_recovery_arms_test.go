package connect

// FLIGHTGATEFIX §27.4. The hooks the portable contract file leaves for a tree
// that keeps these counters. A tree without them keeps the contract file's
// defaults, which is how merged 89e1633 runs the same file unchanged.

import (
	"fmt"
	"time"
)

func init() {
	laneRecoveryRecordAcksForTree = func(sequence *SendSequence, items []*sendItem) {
		for _, item := range items {
			sequence.observeLaneAck(item, time.Now())
		}
	}
	laneRecoveryLongestGapForTree = func(
		stats ClientSendRecoveryStatsSnapshot,
	) (time.Duration, bool) {
		return stats.ReliableLaneLongestAckGap, true
	}
	laneRecoveryDetailForTree = func(stats ClientSendRecoveryStatsSnapshot) string {
		return fmt.Sprintf(
			", deferred %d, longest lane gap %s at interval %s with %d outstanding",
			stats.TimeoutResendDeferCount,
			stats.ReliableLaneLongestAckGap.Truncate(time.Millisecond),
			stats.ReliableLaneStallOnsetInterval.Truncate(time.Millisecond),
			stats.ReliableLaneStallOnsetOutstanding,
		)
	}
	metricDeferredGapForTree = func(
		stats ClientSendRecoveryStatsSnapshot,
	) (uint64, uint64, bool, bool) {
		return stats.SelectiveGapWritesOfDeferredItems[gapHoleCarrierReliable],
			stats.SelectiveGapWritesOfDeferredItems[gapHoleCarrierUnreliable],
			true, true
	}
	deadRouteExposureForTree = func(
		stats ClientSendRecoveryStatsSnapshot,
	) (time.Duration, uint64, bool) {
		return stats.RouteUnacknowledgedDuration, stats.RouteRetainedItemCount, true
	}
	metricRouteGenerationsForTree = func(
		stats ClientSendRecoveryStatsSnapshot,
	) (uint64, bool) {
		return stats.RouteGenerationChangeCount, true
	}
}

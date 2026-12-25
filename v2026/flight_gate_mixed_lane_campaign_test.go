package connect

// FLIGHTGATEFIX §20.3. The campaign's regime in process. This test of the
// specification holds on the shipped tree, so it is a regular one; its
// neighbours in flight_gate_next_mixed_lane_test.go are not.

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

type mixedLaneRunResult struct {
	elapsed     time.Duration
	deadWindows int
	windows     int
	stats       ClientSendRecoveryStatsSnapshot
	fastCarried uint64
	slowCarried uint64
	fastDropped uint64
	// stalled is set when the run did not finish inside the deadline;
	// delivered is how far it got. A stalled run is the collapse the
	// campaign's dead windows record, so it is a result, not a test error.
	stalled   bool
	delivered int
}

// describe is the one-line reading of a run.
func (self mixedLaneRunResult) describe(messageCount int) string {
	if self.stalled {
		return fmt.Sprintf("STALLED after %d of %d messages", self.delivered, messageCount)
	}
	return fmt.Sprintf(
		"%s, %.1f Mb/s, %d of %d windows dead",
		self.elapsed.Truncate(time.Millisecond),
		self.megabitsPerSecond(messageCount),
		self.deadWindows, self.windows,
	)
}

// megabitsPerSecond is the goodput a campaign cell would report for this run
// at the tunnel's typical message size.
func (self mixedLaneRunResult) megabitsPerSecond(messageCount int) float64 {
	if self.elapsed <= 0 {
		return 0
	}
	return float64(messageCount) * tunnelTypicalMessageByteCount * 8 /
		self.elapsed.Seconds() / 1e6
}

// runMultiFlow offers the payload from several concurrent producers, the
// shape of the harness's tcp-parallel workload, and reports the run as a
// rate over one-second windows. A window carrying under a quarter of the
// run's mean is dead, the same shape as the campaign's under-5-Mb/s rule
// against its roughly 20-Mb/s cells.
func (self *mixedLaneGapHarness) runMultiFlow(
	t testing.TB,
	flows int,
	messagesPerFlow int,
) mixedLaneRunResult {
	t.Helper()
	content := ""
	for len(content) < tunnelTypicalMessageByteCount-16 {
		content += "mixed-lane-flow-"
	}
	messageCount := flows * messagesPerFlow
	start := time.Now()
	var producers sync.WaitGroup
	for flow := range flows {
		producers.Add(1)
		go func(flow int) {
			defer producers.Done()
			for index := range messagesPerFlow {
				frame, err := ToFrame(
					&protocol.SimpleMessage{Content: fmt.Sprintf("%s%d-%d", content, flow, index)},
					DefaultProtocolVersion,
				)
				if err != nil {
					return
				}
				if !self.sender.SendWithTimeout(frame, self.receiverId, nil, 60*time.Second) {
					MessagePoolReturn(frame.MessageBytes)
					return
				}
			}
		}(flow)
	}
	producers.Wait()
	delivered := 0
	deadline := time.After(self.runDeadline)
	stall := time.NewTimer(30 * time.Second)
	defer stall.Stop()
	diagnosed := false
	stalled := false
waiting:
	for delivered < messageCount {
		select {
		case frames := <-self.received:
			delivered += frames
			if !stall.Stop() {
				<-stall.C
			}
			stall.Reset(30 * time.Second)
		case <-stall.C:
			if !diagnosed {
				diagnosed = true
				t.Logf("no delivery for 30s: %d of %d", delivered, messageCount)
			}
		case <-deadline:
			stalled = true
			break waiting
		}
	}
	elapsed := time.Since(start)
	if stalled {
		return mixedLaneRunResult{
			elapsed:   elapsed,
			stalled:   true,
			delivered: delivered,
			stats:     self.sender.SendRecoveryStats(),
		}
	}
	time.Sleep(300 * time.Millisecond)

	self.deliveryLock.Lock()
	times := append([]time.Time(nil), self.deliveryTimes...)
	self.deliveryLock.Unlock()
	windowCount := max(1, int(elapsed/time.Second))
	perWindow := make([]int, windowCount)
	for _, at := range times {
		index := int(at.Sub(start) / time.Second)
		if index < 0 {
			index = 0
		}
		if windowCount <= index {
			index = windowCount - 1
		}
		perWindow[index] += 1
	}
	mean := float64(len(times)) / float64(windowCount)
	deadWindows := 0
	for _, count := range perWindow {
		if float64(count) < mean/4 {
			deadWindows += 1
		}
	}
	return mixedLaneRunResult{
		elapsed:     elapsed,
		deadWindows: deadWindows,
		windows:     windowCount,
		stats:       self.sender.SendRecoveryStats(),
	}
}

// FLIGHTGATEFIX §19.6 pre-flight. The campaign's regime in process: a
// direct lane at 20 ms losing one or three per cent or the campaign's own
// burst chain, a relay at 200 ms, a bounded direct reply route the
// receiver's uplink contends for, and four concurrent producers. The run
// must complete, and it records goodput, dead windows and the recovery
// counters for the next campaign to compare.
func TestMixedLaneCampaignRegimeCompletes(t *testing.T) {
	if testing.Short() {
		t.Skip("campaign-regime mixed-lane goodput")
	}
	const (
		flows           = 4
		messagesPerFlow = 500
		messageCount    = flows * messagesPerFlow
	)
	for _, shape := range []struct {
		name  string
		drop  float64
		burst *laneBurstLoss
	}{
		{"1% independent loss", 0.01, nil},
		{"3% independent loss", 0.03, nil},
		{"campaign two-state burst loss", 0, &campaignBurstLoss},
	} {
		harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
			fastLatency:        20 * time.Millisecond,
			slowLatency:        200 * time.Millisecond,
			fastSerialization:  time.Millisecond,
			slowSerialization:  4 * time.Millisecond,
			fastDropFraction:   shape.drop,
			fastBurstLoss:      shape.burst,
			replySerialization: time.Millisecond,
			deferTimeoutResend: true,
		})
		harness.startReverseLoad(5 * time.Millisecond)
		result := harness.runMultiFlow(t, flows, messagesPerFlow)
		result.fastCarried = harness.fastCarried.Load()
		result.slowCarried = harness.slowCarried.Load()
		result.fastDropped = harness.fastDropped.Load()
		t.Logf(
			"%s: %s, gap=%d rto=%d deferred=%d reductions=%d, direct carried %d lost %d, relay %d",
			shape.name, result.describe(messageCount),
			result.stats.SelectiveGapWriteCount,
			result.stats.TimeoutResendWriteCount,
			result.stats.TimeoutResendDeferCount,
			result.stats.UnreliableFlightReductionCount,
			result.fastCarried, result.fastDropped, result.slowCarried,
		)
		if result.stalled {
			t.Errorf("%s: the run stalled after %d of %d messages",
				shape.name, result.delivered, messageCount)
		}
	}
}

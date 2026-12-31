package connect

// What a reliable lane's own acknowledgements say about its items, and what
// the sender writes while such a lane is silent.

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// laneScoreboard is a scoreboard whose items carry two distinct routes: a
// relay and a direct lane.
func laneScoreboard(t testing.TB) (*SendSequence, []*sendItem, Route, Route) {
	t.Helper()
	sendTime := time.Unix(1_700_000_000, 0)
	sequence, items := newSelectiveAckRecoveryTestSequence(8, sendTime)
	sequence.client = &Client{}
	sequence.flightController = newSendFlightController(sequence.sendBufferSettings)
	sequence.flightController.applyPolicy(transferFlightPolicySnapshot{
		generation:             1,
		limited:                true,
		reliableRouteAvailable: true,
	})
	sequence.rttWindow.CloseSendTime(uint64(time.Now().Add(-300 * time.Millisecond).UnixMilli()))
	relay := make(Route, 8)
	direct := make(Route, 8)
	return sequence, items, relay, direct
}

// laneHole makes item 0 a hole the relay carried, and acknowledges the
// later items on the stated route.
func laneHole(sequence *SendSequence, items []*sendItem, relay Route, provingRoute Route) {
	hole := items[0]
	hole.reliableCarrierObserved = true
	hole.unreliableFlightTracked = false
	hole.carrierRoute = relay
	for index := 1; index < len(items); index += 1 {
		items[index].selectiveAcked = true
		items[index].carrierRoute = provingRoute
		sequence.observeLaneAck(items[index], time.Now())
	}
}

// A relay-carried hole overtaken by acknowledgements from either lane is
// recovered once its time grace is over.
func TestRelayHoleOvertakenByLaterAcksIsWritten(t *testing.T) {
	sendTime := time.Unix(1_700_000_000, 0)
	currentTime := sendTime.Add(10 * time.Second)
	for _, provenByRelay := range []bool{false, true} {
		sequence, items, relay, direct := laneScoreboard(t)
		provingRoute := direct
		if provenByRelay {
			provingRoute = relay
		}
		laneHole(sequence, items, relay, provingRoute)
		sequence.scheduleSelectiveAckRecovery(currentTime)
		if !items[0].selectiveGapRecovered {
			t.Errorf("proven by the relay=%t: a relay-carried hole with three later "+
				"acknowledgements was not recovered", provenByRelay)
		}
	}
}

// Each route has its own acknowledgement history, and a generation change
// forgets it.
func TestLaneAcksAreRecordedPerRouteAndResetOnAGeneration(t *testing.T) {
	sequence, items, relay, direct := laneScoreboard(t)
	items[1].carrierRoute = relay
	items[1].sequenceNumber = 5
	sequence.observeLaneAck(items[1], time.Now())
	items[2].carrierRoute = direct
	items[2].sequenceNumber = 9
	sequence.observeLaneAck(items[2], time.Now())

	if highest, acked := sequence.laneHighestAcked(relay); !acked || highest != 5 {
		t.Fatalf("the relay's highest acknowledged number reads %d (acked=%v), want 5", highest, acked)
	}
	if highest, acked := sequence.laneHighestAcked(direct); !acked || highest != 9 {
		t.Fatalf("the direct lane's highest reads %d (acked=%v), want 9", highest, acked)
	}
	// it only ever advances
	items[1].sequenceNumber = 2
	sequence.observeLaneAck(items[1], time.Now())
	if highest, _ := sequence.laneHighestAcked(relay); highest != 5 {
		t.Fatalf("the relay's highest moved backwards to %d", highest)
	}
	sequence.resetLaneAcks(2)
	if _, acked := sequence.laneHighestAcked(relay); acked {
		t.Fatal("a route generation change did not forget the route's acknowledgement history")
	}
}

// The table allocates nothing on the acknowledgement path.
func TestLaneAckTableAllocatesNothing(t *testing.T) {
	sequence, items, relay, _ := laneScoreboard(t)
	item := items[1]
	item.carrierRoute = relay
	number := uint64(0)
	if allocs := testing.AllocsPerRun(1000, func() {
		number += 1
		item.sequenceNumber = number
		sequence.observeLaneAck(item, time.Now())
		sequence.laneHighestAcked(relay)
	}); allocs != 0 {
		t.Fatalf("the lane acknowledgement table allocates %.1f per acknowledgement", allocs)
	}
}

// A fixed outstanding window on a silent reliable lane. The real sender and
// ack pump run against a virtual clock; taking each initial Pack before sending
// the next prevents batching from changing the number of outstanding positions.
// The peer acknowledges the retained window only after the stall ends.
func measureSilentLaneWindow(t *testing.T, windowSize int) ClientSendRecoveryStatsSnapshot {
	t.Helper()
	var stats ClientSendRecoveryStatsSnapshot
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		settings.SendBufferSettings.MinResendInterval = 750 * time.Millisecond
		settings.SendBufferSettings.RttMinResendInterval = 750 * time.Millisecond
		settings.SendBufferSettings.DeferTimeoutResendWhileCumulativeProgress = true
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		peerId := NewId()
		client.ContractManager().AddNoContractPeer(peerId)
		outbound := make(Route, 4*windowSize)
		inbound := make(Route, 4)
		client.RouteManager().UpdateTransport(
			NewSendGatewayTransportWithType(TransportTypeH1), []Route{outbound})
		client.RouteManager().UpdateTransport(
			NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{inbound})
		t.Cleanup(func() {
			cancel()
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("close silent-lane sender: %v", err)
			}
			for _, route := range []Route{outbound, inbound} {
				for len(route) != 0 {
					MessagePoolReturn(<-route)
				}
			}
		})

		// Acknowledgement of position one gives every later position one free
		// deferral. Virtual time fixes the round trip independently of host load.
		for index := range 2 {
			sendTransferFlightTestMessage(t, client, peerId, index)
			pack := takeTransferFlightTestPack(t, outbound)
			time.Sleep(200 * time.Millisecond)
			acknowledgeTransferFlightTestPack(t, client, peerId, inbound, pack)
			synctest.Wait()
		}
		var lastPack *protocol.Pack
		var headSequenceNumber uint64
		for index := range windowSize {
			sendTransferFlightTestMessage(t, client, peerId, index+2)
			lastPack = takeTransferFlightTestPack(t, outbound)
			if index == 0 {
				headSequenceNumber = lastPack.SequenceNumber
			} else if lastPack.SequenceNumber != headSequenceNumber+uint64(index) {
				t.Fatalf("initial window position %d has sequence number %d", index, lastPack.SequenceNumber)
			}
			synctest.Wait()
		}
		// At a 750 ms floor, each position is written at 1.5 s after its free
		// deferral. No second write is due before the 2.75 s stall ends.
		time.Sleep(2750 * time.Millisecond)
		synctest.Wait()
		stats = client.SendRecoveryStats()

		// Count actual writes as well as counters, after the sender is blocked.
		writeCount := uint64(0)
		writtenSequenceNumbers := map[uint64]bool{}
		for len(outbound) != 0 {
			pack := takeTransferFlightTestPack(t, outbound)
			writtenSequenceNumbers[pack.SequenceNumber] = true
			writeCount += 1
		}
		if writeCount != stats.TimeoutResendWriteCount {
			t.Errorf("route carried %d rewrites, counter recorded %d", writeCount, stats.TimeoutResendWriteCount)
		}
		if len(writtenSequenceNumbers) != windowSize {
			t.Errorf("recovery rewrote %d of %d retained positions", len(writtenSequenceNumbers), windowSize)
		}
		acknowledgeTransferFlightTestPack(t, client, peerId, inbound, lastPack)
		synctest.Wait()
		client.sendBuffer.mutex.Lock()
		for id, sequence := range client.sendBuffer.sendSequences {
			if id.Destination == peerId && sequence.resendQueue.Len() != 0 {
				t.Errorf("the resumed peer left %d outstanding positions", sequence.resendQueue.Len())
			}
		}
		client.sendBuffer.mutex.Unlock()
	})
	return stats
}

// A silent reliable lane rewrites each retained position once, regardless of
// how many positions the sender admitted before the stall.
func TestSilentLaneRewritesEachRetainedPositionOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, windowSize := range []int{97, 128} {
		stats := measureSilentLaneWindow(t, windowSize)
		if stats.TimeoutResendWriteCount != uint64(windowSize) {
			t.Errorf("recovery wrote %d times, want one per retained position (%d)",
				stats.TimeoutResendWriteCount, windowSize)
		}
	}
}

// A genuine endpoint drop on a reliable lane must be recovered.
func TestEndpointDropOnAReliableLaneIsRecovered(t *testing.T) {
	if testing.Short() {
		t.Skip("reliable-lane endpoint drop")
	}
	harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
		slowLatency:        50 * time.Millisecond,
		slowSerialization:  time.Millisecond,
		directLaneDisabled: true,
		deferTimeoutResend: true,
		slowDropFraction:   0.01,
	})
	stats := harness.run(t, 1500)
	if stats.SelectiveGapWriteCount == 0 {
		t.Fatal("no gap recovery on a dropping reliable lane: this no longer reproduces a drop")
	}
}

// A relay that goes silent under way for longer than the resend cap holds
// everything up for that long, and the transfer completes once it carries
// again.
func TestSilentLaneLongerThanTheResendCapStillDrains(t *testing.T) {
	if testing.Short() {
		t.Skip("relay stall")
	}
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const stall = 20 * time.Second
		harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
			slowLatency:        200 * time.Millisecond,
			slowSerialization:  time.Millisecond,
			slowQueueFrames:    1024,
			directLaneDisabled: true,
			deferTimeoutResend: true,
			slowStallAfter:     700 * time.Millisecond,
			slowStallFor:       stall,
		})
		start := time.Now()
		stats := harness.run(struct{ testing.TB }{TB: t}, 3000)
		elapsed := time.Since(start)
		t.Logf("%s rto=%d deferred=%d", elapsed, stats.TimeoutResendWriteCount, stats.TimeoutResendDeferCount)
		if elapsed <= stall {
			t.Fatalf("the stall did not bind: %s against a %s stall", elapsed, stall)
		}
	})
}

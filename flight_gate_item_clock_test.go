package connect

// FLIGHTGATEFIX §20.3. The clock of an item the direct lane carried. This
// test of the specification holds on the shipped tree, so it is a regular
// one; its neighbour in flight_gate_lane_clock_test.go is not.

import (
	"testing"
	"testing/synctest"
	"time"
)

// laneClockSequence is a send sequence on a route whose policy is limited,
// with or without a reliable sibling.
func laneClockSequence(t testing.TB, reliableSibling bool) *SendSequence {
	t.Helper()
	// built through the scoreboard's own helper, which is the sequence shape
	// that carried the direct lane's separate window before D3 deleted it
	sequence, _ := newSelectiveAckRecoveryTestSequence(1, time.Unix(1_700_000_000, 0))
	settings := sequence.sendBufferSettings
	sequence.client = &Client{}
	sequence.flightController = newSendFlightController(settings)
	sequence.flightController.applyPolicy(transferFlightPolicySnapshot{
		generation:             1,
		limited:                true,
		reliableRouteAvailable: reliableSibling,
	})
	return sequence
}

func laneClockAckTag(age time.Duration) sequenceTag {
	return sequenceTag{sendTime: uint64(time.Now().Add(-age).UnixMilli()), set: true}
}

// D1. The retransmit timer of an unreliable-carried item is the sequence
// window's clock, merged's form. A direct item whose reply takes the relay
// is judged by the relay's clock, and so is the same item once §13.1's
// forget has resent it reliable-only.
func TestUnreliableItemTimerIsTheSequenceClock(t *testing.T) {
	// the samples are exact only when no time passes between two statements
	synctest.Test(t, func(t *testing.T) {
		sequence := laneClockSequence(t, true)
		// the relay answers at 300 ms and the direct lane at 250 ms, so the two
		// clocks are far enough apart to tell which one timed the item
		relay := &sendItem{transferFrameBytes: make([]byte, 64)}
		sequence.observeCarrierWrite(relay, transferWriteDisposition{reliable: true})
		direct := &sendItem{transferFrameBytes: make([]byte, 64)}
		sequence.observeCarrierWrite(direct, transferWriteDisposition{unreliable: true})
		if !direct.unreliableCarrierObserved {
			t.Fatal("the item was not marked as carried by the direct lane")
		}
		for range 16 {
			sequence.observeAckRtt(relay, laneClockAckTag(300*time.Millisecond))
			sequence.observeAckRtt(direct, laneClockAckTag(250*time.Millisecond))
		}
		sequenceClock := sequence.rttWindow.ScaledRtt()
		if want := 600 * time.Millisecond; sequenceClock != want {
			t.Fatalf("the sequence clock is %s, want %s, twice the relay's 300 ms", sequenceClock, want)
		}
		interval := sequence.resendIntervalForItem(direct, 1)
		if interval != sequenceClock {
			t.Fatalf(
				"a direct-carried item's first retransmit is due in %s, want the sequence clock %s: "+
					"the acknowledgement's path is the receiver's choice, so no carrier's own clock times it "+
					"(500 ms would be the direct lane's own 250 ms doubled)",
				interval, sequenceClock,
			)
		}
	})
}

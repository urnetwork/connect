package connect

import (
	"testing"
	"time"
)

// The grace of a hole on a reliable carrier ends at its send time plus the
// scaled round trip, which is exactly when its own timer first comes due. The
// timer may be deferred past that (FLIGHTGATEFIX §23.2); the later
// acknowledgements recover the hole all the same, once the grace is over.
func TestDeferredItemIsRecoveredByTheScoreboardAfterItsGrace(t *testing.T) {
	// a scoreboard on a mixed route whose relay has answered, with one
	// relay-carried hole and seven later acknowledgements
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
	hole := items[0]
	hole.reliableCarrierObserved = true
	hole.unreliableFlightTracked = false
	for index := 1; index < len(items); index += 1 {
		items[index].selectiveAcked = true
	}
	scaledRtt := sequence.rttWindow.ScaledRtt()

	sequence.scheduleSelectiveAckRecovery(sendTime.Add(scaledRtt / 2))
	if hole.selectiveGapRecovered {
		t.Fatal("a hole younger than the relay's round trip was recovered")
	}

	// its timer comes due as the grace ends, and is deferred one more round trip
	due := sendTime.Add(scaledRtt)
	hole.timeoutDeferCount = 1
	hole.deferralOutstanding = true
	hole.resendTime = due.Add(scaledRtt)
	sequence.scheduleSelectiveAckRecovery(due.Add(scaledRtt / 2))
	if !hole.selectiveGapRecovered {
		t.Fatal("the later acknowledgements did not recover a hole whose grace is over")
	}
}

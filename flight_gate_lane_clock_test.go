//go:build flightgate_next

// FLIGHTGATEFIX §20.3. D1 and D2's clocks. D1 is merged's text in the
// landing, so what remains here is the D2 shape and the per-carrier
// timer it replaced, kept as specification.

package connect

// FLIGHTGATEFIX §19 D1 and D2. Every clock is keyed to the path an
// acknowledgement can take, not to the carrier that carried the item. With
// a reliable sibling the sequence window describes the relay, the lane the
// acks travel; with no sibling there is no relay to describe and the
// direct lane's own acks are the only samples there are.

import (
	"testing"
	"time"
)

// FLIGHTGATEFIX §19.7. D2 is withdrawn: a forced direct route keeps
// merged's cold floor for the timer and for probe pacing, and the sequence
// window stays unsampled. RttWindow has no reset, so feeding it there
// would leave a flapping route's direct-lane samples mis-clocking the
// relay for up to 128 acks or 60 s after the relay returns.
func TestForcedDirectRouteKeepsMergedsColdFloor(t *testing.T) {
	for _, arm := range []struct {
		name            string
		reliableSibling bool
	}{
		{"forced direct route", false},
		{"mixed route", true},
	} {
		sequence := laneClockSequence(t, arm.reliableSibling)
		settings := sequence.sendBufferSettings
		beforeScaled := sequence.rttWindow.ScaledRtt()
		beforeProbe := sequence.rttWindow.ProbeRtt()
		item := &sendItem{transferFrameBytes: make([]byte, 64)}
		sequence.observeCarrierWrite(item, transferWriteDisposition{unreliable: true})
		for range settings.RttWindowSize {
			sequence.observeAckRtt(item, laneClockAckTag(350*time.Millisecond))
		}
		if after := sequence.rttWindow.ScaledRtt(); after != beforeScaled {
			t.Errorf(
				"%s: acks the direct lane carried moved the sequence clock %s -> %s; the window "+
					"has no reset, so a flapping route would mis-clock the relay afterwards",
				arm.name, beforeScaled, after,
			)
		}
		if after := sequence.rttWindow.ProbeRtt(); after != beforeProbe {
			t.Errorf("%s: acks the direct lane carried moved the probe clock %s -> %s",
				arm.name, beforeProbe, after)
		}
		if _, sampled := sequence.rttWindow.ScaledRttSampled(); sampled {
			t.Errorf("%s: the sequence window is sampled by direct-lane acknowledgements", arm.name)
		}
		if first := sequence.resendIntervalForItem(item, 1); first != settings.MinResendInterval {
			t.Errorf(
				"%s: the first retransmit of a direct-carried item is due in %s, want merged's "+
					"cold floor %s",
				arm.name, first, settings.MinResendInterval,
			)
		}
	}
}

package connect

import (
	"testing"
	"time"
)

// The estimator sets the first interval and the backoff of a deferral
// multiplies it, so the two compound. Whatever they compound to, no interval
// may exceed the overall maximum, which bounds how long a real loss goes
// unrecovered.
func TestDeferralBackoffStaysUnderTheCap(t *testing.T) {
	settings := DefaultSendBufferSettings()
	sequence, _ := newSelectiveAckRecoveryTestSequence(1, time.Unix(1_700_000_000, 0))
	sequence.client = &Client{}
	sequence.sendBufferSettings.DeferTimeoutResendBackoff = true
	sequence.flightController = newSendFlightController(sequence.sendBufferSettings)
	// a slow lane, so the scaled round trip is large
	now := time.Now()
	for index := range 64 {
		sample := 50 * time.Millisecond
		if index%2 == 0 {
			sample = 3 * time.Second
		}
		at := now.Add(time.Duration(index) * time.Millisecond)
		sequence.rttWindow.closeSendTime(uint64(at.Add(-sample).UnixMilli()), at)
	}

	// every interval the two mechanisms can produce together, across the
	// whole range of sends and deferrals
	for sendCount := 1; sendCount <= 8; sendCount += 1 {
		for deferCount := 0; deferCount <= settings.TimeoutResendDeferLimit; deferCount += 1 {
			item := &sendItem{
				reliableCarrierObserved: true,
				sendCount:               sendCount,
				timeoutDeferCount:       deferCount,
			}
			interval := sequence.deferredResendInterval(item, sequence.rttWindow.ScaledRtt())
			if settings.MaxResendInterval < interval {
				t.Fatalf(
					"a send count of %d with %d deferrals waits %s, past the overall maximum %s: "+
						"the estimator and the backoff must not compound past the cap",
					sendCount, deferCount, interval, settings.MaxResendInterval,
				)
			}
			if ordinary := sequence.resendIntervalForItem(item, sendCount); settings.MaxResendInterval < ordinary {
				t.Fatalf("an ordinary interval at send count %d is %s, past %s",
					sendCount, ordinary, settings.MaxResendInterval)
			}
		}
	}
}

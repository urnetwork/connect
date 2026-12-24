// A receive gap expires when its stream stands still for a whole gap timer.
// A stream that closes one hole after another delivers, however long it has
// held the items behind the next one.
package connect

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A sequence whose holes end on the full gap timer, as a provider's do, or
// with warm on the short one: then its client's owner gives evidence that the
// device's link delivers. Returns the timer that ends a hole.
func receiveGapTimerSequenceTest(t *testing.T, warm bool) (*ReceiveSequence, *receiveGapTestLogger, time.Duration) {
	t.Helper()
	sequence, log := receiveGapSequenceTest(t)
	t.Cleanup(sequence.Close)
	settings := sequence.receiveBufferSettings
	settings.WarmGapTimeout = 15 * time.Second
	if !warm {
		return sequence, log, settings.GapTimeout
	}
	warmSince := time.Now()
	sequence.client.settings.linkEvidence = func(time.Time) linkEvidence {
		return linkEvidence{warm: true, warmSince: warmSince}
	}
	route := make(chan []byte)
	go func() {
		for {
			select {
			case <-sequence.ctx.Done():
				return
			case acknowledgement := <-route:
				MessagePoolReturn(acknowledgement)
			}
		}
	}()
	sequence.client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{route})
	return sequence, log, settings.WarmGapTimeout
}

// Whether the worker has ended, once every goroutine is idle.
func receiveGapSequenceEnded(sequence *ReceiveSequence) bool {
	synctest.Wait()
	select {
	case <-sequence.exit:
		return true
	default:
		return false
	}
}

// Waits out the open hole and returns how long after since it ended the
// sequence.
func waitReceiveGapTimerTest(t *testing.T, sequence *ReceiveSequence, since time.Time) time.Duration {
	t.Helper()
	select {
	case <-sequence.exit:
	case <-time.After(time.Hour):
		t.Fatal("the open hole never ended its sequence")
	}
	return time.Since(since)
}

// Every other item is there from the start, and one missing item a second
// arrives late: the stream delivers every second, so it lives on past the gap
// timer. When the repairs stop it stands still, and ends one gap timer after
// its last delivery.
func assertReceiveGapAgeCountsFromTheLastDelivery(t *testing.T, warm bool) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		sequence, _, timer := receiveGapTimerSequenceTest(t, warm)
		startReceiveGapHandoffTest(t, sequence)
		holes := uint64(timer/time.Second) + 5
		for hole := range holes + 1 {
			admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, 2*hole+1))
			synctest.Wait()
		}
		start := time.Now()
		for hole := range holes {
			time.Sleep(time.Second)
			if receiveGapSequenceEnded(sequence) {
				t.Fatalf("the sequence ended after %s, with one hole a second closed", time.Since(start))
			}
			admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, 2*hole))
			synctest.Wait()
		}
		stood := waitReceiveGapTimerTest(t, sequence, time.Now())
		if stood != timer || sequence.nextSequenceNumber != 2*holes {
			t.Fatalf("ended %s after the last delivery at %d, want %s at %d", stood, sequence.nextSequenceNumber, timer, 2*holes)
		}
	})
}

// The root cause, on the full gap timer.
func TestReceiveSequenceGapAgeCountsFromTheLastDelivery(t *testing.T) {
	assertReceiveGapAgeCountsFromTheLastDelivery(t, false)
}

// The root cause, on the short timer of a window client whose link delivers.
func TestReceiveSequenceWarmGapAgeCountsFromTheLastDelivery(t *testing.T) {
	assertReceiveGapAgeCountsFromTheLastDelivery(t, true)
}

// Beside it, the hole that stays open: it ends its sequence one gap timer
// after the first item past it arrived, neither earlier for the deliveries
// before it nor later for the items that keep arriving behind it.
func TestReceiveSequenceGapThatStaysOpenKeepsItsDeadline(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, warm := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			sequence, _, timer := receiveGapTimerSequenceTest(t, warm)
			startReceiveGapHandoffTest(t, sequence)
			admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, 0))
			time.Sleep(3 * time.Second)
			opened := time.Now()
			for number := uint64(2); time.Since(opened) < timer; number += 1 {
				if receiveGapSequenceEnded(sequence) {
					t.Fatalf("warm=%t: ended %s after the hole opened, want %s", warm, time.Since(opened), timer)
				}
				admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, number))
				time.Sleep(time.Second)
			}
			stood := waitReceiveGapTimerTest(t, sequence, opened)
			if stood != timer || sequence.nextSequenceNumber != 1 {
				t.Fatalf("warm=%t: ended %s after the hole opened at %d, want %s at 1", warm, stood, sequence.nextSequenceNumber, timer)
			}
		})
	}
}

// The line that reports the end names the timer that fired and how long the
// stream stood still, not the full timer for both and not how long the item
// behind the hole was held.
func TestReceiveSequenceGapLineNamesTheTimerThatFired(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, warm := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			sequence, log, timer := receiveGapTimerSequenceTest(t, warm)
			startReceiveGapHandoffTest(t, sequence)
			admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, 1))
			admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, 3))
			time.Sleep(5 * time.Second)
			admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, 0))
			waitReceiveGapTimerTest(t, sequence, time.Now())
			want := fmt.Sprintf("exit gap timeout expected=2 queued=3 age=%s budget=%s", timer, timer)
			if entries := log.messages(); len(entries) != 1 || !strings.Contains(entries[0], want) {
				t.Fatalf("warm=%t: lines %v, want one with %q", warm, entries, want)
			}
		})
	}
}

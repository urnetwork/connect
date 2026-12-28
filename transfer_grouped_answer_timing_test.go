// What an answer that names several messages tells the sender about time. The
// sender learns as much from it as from an answer for each message, so it
// doesn't write again what is only on its way. The arrived model carries the
// frames.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

const (
	// enough for the sender to know the way well
	timingWarmCount = 130
	// fewer than a connection takes at once
	timingCount = 120
)

type groupedAnswerTiming struct {
	// the round trip that the sender goes by at the end
	roundTrip time.Duration
	// the messages written again, of which none was lost
	copies int
}

// First messages that arrive one at a time and in order. Then many at once, two
// times, each later by what late says for its place. The first of them comes
// last, so that the others are held.
func runGroupedAnswerTiming(t *testing.T, older bool, late func(round int, place uint64) time.Duration) (timing groupedAnswerTiming) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		model := newArrivedModel(t, 0, func(settings *ReceiveBufferSettings) {
			settings.AckCompressTimeout = DefaultClientSettings().ReceiveBufferSettings.AckCompressTimeout
		}, TransportTypeH1)
		// too much for two in one frame
		model.older, model.byteCount = older, 8*1400
		model.openMax = 1
		model.run(timingWarmCount)
		if model.writes != timingWarmCount {
			t.Fatalf("premise: %d writes of %d messages", model.writes, timingWarmCount)
		}
		model.openMax, model.burst = timingCount, 2*timingCount
		model.later = func(frame *arrivedModelFrame) time.Duration {
			if frame.pack == nil {
				return 0
			}
			number := frame.pack.SequenceNumber - timingWarmCount
			round, place := int(number/timingCount), number%timingCount
			if place == 0 {
				return late(round, timingCount) + 20*time.Millisecond
			}
			return late(round, place)
		}
		for round := range 2 {
			model.run(timingWarmCount + (round+1)*timingCount)
			// the two ways to answer stay apart in nothing else
			model.pass(100 * time.Millisecond)
		}
		timing.roundTrip = model.sequence().rttWindow.ScaledRtt()
		timing.copies = model.writes - model.sent
	})
	return
}

func requireGroupedAnswerTiming(t *testing.T, late func(round int, place uint64) time.Duration) {
	t.Helper()
	GetMessagePoolAggregateStats()
	grouped, single := runGroupedAnswerTiming(t, false, late), runGroupedAnswerTiming(t, true, late)
	t.Logf("[grouped-timing] %+v, and with an answer for each message %+v", grouped, single)
	// answers wait for others for a moment
	if limit := single.roundTrip / 10; limit < (single.roundTrip - grouped.roundTrip).Abs() {
		t.Errorf("the sender takes a round trip for %s; with an answer for each message for %s", grouped.roundTrip, single.roundTrip)
	}
	if single.copies < grouped.copies {
		t.Errorf("%d messages were written again; with an answer for each message %d", grouped.copies, single.copies)
	}
}

// A connection stands still for a moment and then delivers all that it has
// taken, and later it does so for longer. The sender goes by what it has learned
// each time.
func TestSenderFollowsAConnectionThatStoodStill(t *testing.T) {
	requireGroupedAnswerTiming(t, func(round int, _ uint64) time.Duration {
		return []time.Duration{120 * time.Millisecond, 400 * time.Millisecond}[round]
	})
}

// The messages wait for each other in a line, and the first comes far out of
// order.
func TestSenderFollowsALineBehindAMessageOutOfOrder(t *testing.T) {
	requireGroupedAnswerTiming(t, func(_ int, place uint64) time.Duration { return time.Duration(place) * 4 * time.Millisecond })
}

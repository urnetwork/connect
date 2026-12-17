package connect

// A route's holdoff from the silent-route hedge below the strategy
// (silentRouteCopyHold, noteSilentRouteCopies): when it runs on its two
// clocks, and how its losses count. Also the seams the hedge's other tests
// read a route's holdoff through.

import (
	"testing"
	"testing/synctest"
	"time"
)

// How long the route is still held off, on the monotonic clock of
// httpPoolClock; 0 when it is not.
func silentRouteTestHeldFor(dialer *clientDialer) time.Duration {
	monotonic, wall := httpPoolClock()
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	if !dialer.silentCopyHold.heldAt(monotonic, wall) {
		return 0
	}
	return dialer.silentCopyHold.endMonotonic - monotonic
}

// How many losses in a row the route's holdoff counts.
func silentRouteTestLossCount(dialer *clientDialer) int {
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	return dialer.silentCopyHold.lossCount
}

// A holdoff runs until either of its clocks reaches its end: a device that
// slept, which the monotonic clock may miss, ends it on the wall clock, and a
// wall clock set back ends it on the monotonic. None runs before a loss.
func TestSilentRouteCopyHoldEndsWhenEitherClockReachesItsEnd(t *testing.T) {
	monotonic := 3 * time.Hour
	// a synthetic wall clock reading
	wall := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	hold := silentRouteCopyHold{
		lossCount:    1,
		holdoff:      15 * time.Second,
		endMonotonic: monotonic + 15*time.Second,
		endWall:      wall + int64(15*time.Second),
	}
	for _, c := range []struct {
		name          string
		hold          silentRouteCopyHold
		monotonicStep time.Duration
		wallStep      time.Duration
		held          bool
	}{
		{name: "a second in", hold: hold, monotonicStep: time.Second, wallStep: time.Second, held: true},
		{name: "at its end", hold: hold, monotonicStep: 15 * time.Second, wallStep: 15 * time.Second, held: false},
		{name: "after a sleep the monotonic clock missed", hold: hold, monotonicStep: time.Second, wallStep: time.Hour, held: false},
		{name: "wall clock set back, past its end", hold: hold, monotonicStep: 16 * time.Second, wallStep: -time.Hour, held: false},
		{name: "wall clock set back, within it", hold: hold, monotonicStep: time.Second, wallStep: -time.Hour, held: true},
		{name: "no loss yet", hold: silentRouteCopyHold{}, monotonicStep: time.Second, wallStep: time.Second, held: false},
	} {
		if held := c.hold.heldAt(monotonic+c.monotonicStep, wall+int64(c.wallStep)); held != c.held {
			t.Errorf("%s: held=%t, want %t", c.name, held, c.held)
		}
	}
}

// Losses count once per holdoff: the losses of copies that went out together
// are one slow moment. A loss that comes before the last holdoff has been
// over for as long again counts in a row and doubles the holdoff; after such
// a stretch with no loss, the count starts over.
func TestSilentRouteCopyHoldoffCountsOneLossPerHoldoffAndStartsOverAfterAHealthyStretch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultClientStrategySettings()
		strategy := newGetHedgeTestStrategy(t.Context(), settings)
		dialer := addGetHedgeTestRoute(strategy, true, 0, nil)
		for range 5 {
			strategy.noteSilentRouteCopies(dialer, false)
		}
		if silentRouteTestLossCount(dialer) != 1 || silentRouteTestHeldFor(dialer) != 15*time.Second {
			t.Fatalf("five losses at once: %d counted, held off for %s, want one and 15s",
				silentRouteTestLossCount(dialer), silentRouteTestHeldFor(dialer))
		}
		time.Sleep(15 * time.Second)
		strategy.noteSilentRouteCopies(dialer, false)
		if silentRouteTestLossCount(dialer) != 2 || silentRouteTestHeldFor(dialer) != 30*time.Second {
			t.Fatalf("a loss as the holdoff ended: %d in a row, held off for %s, want two and 30s",
				silentRouteTestLossCount(dialer), silentRouteTestHeldFor(dialer))
		}
		time.Sleep(30*time.Second + 30*time.Second)
		strategy.noteSilentRouteCopies(dialer, false)
		if silentRouteTestLossCount(dialer) != 1 || silentRouteTestHeldFor(dialer) != 15*time.Second {
			t.Fatalf("a loss after the holdoff was over as long again: %d in a row, held off for %s, want one and 15s",
				silentRouteTestLossCount(dialer), silentRouteTestHeldFor(dialer))
		}
		time.Sleep(15*time.Second + 15*time.Second - time.Millisecond)
		strategy.noteSilentRouteCopies(dialer, false)
		if silentRouteTestLossCount(dialer) != 2 || silentRouteTestHeldFor(dialer) != 30*time.Second {
			t.Fatalf("a loss just before the holdoff was over as long again: %d in a row, held off for %s, want two and 30s",
				silentRouteTestLossCount(dialer), silentRouteTestHeldFor(dialer))
		}
	})
}

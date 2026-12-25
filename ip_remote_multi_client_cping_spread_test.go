// Every window client pings its provider while it is idle, and rests between
// pings until a wall-clock boundary of the rest, which saves a phone radio
// wakeups. A host that runs the windows of many devices then sent the pings of
// all its exits in the same instant. MultiClientSettings.CPingJitter gives each
// exit its own offset past the boundaries. Real ping loops, all started in the
// same instant of a synctest bubble as they are when a host starts, whose
// pings are answered after a round trip:
//
//   - with the jitter, the pings are spread over the whole rest from the first
//     one after the start on, and each exit keeps its offset and the cadence it
//     has without the jitter;
//   - while the host is degraded and rests longer, they spread over all of the
//     longer rest;
//   - without it, the default, every ping is on a boundary.
package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	// Each jittered exit draws its offset uniformly over the rest, so the
	// spread bounds below fail by chance with a probability below 1e-10.
	testingPingSpreadExitCount = 60
	testingPingSpreadRoundTrip = 200 * time.Millisecond
	// off every boundary, so that a ping at the start itself is told apart
	testingPingSpreadStart = 3700 * time.Millisecond
)

// The instants of each exit's pings over a run, each as the time since a
// wall-clock boundary. The loops all start testingPingSpreadStart past one.
func testingExitPingTimes(t *testing.T, jitter time.Duration, degraded bool, run time.Duration) (settings *MultiClientSettings, pingTimes [][]time.Duration) {
	t.Helper()
	settings = DefaultMultiClientSettings()
	settings.CPingJitter = jitter
	settings.DegradedMode = &atomic.Bool{}
	settings.DegradedMode.Store(degraded)
	pingTimes = make([][]time.Duration, testingPingSpreadExitCount)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// the bubble's clock starts at midnight, a boundary of every rest here
		boundary := time.Now()
		time.Sleep(testingPingSpreadStart)

		var stateLock sync.Mutex
		var loops sync.WaitGroup
		for i := range testingPingSpreadExitCount {
			channel := stallTestChannel()
			channel.ctx = ctx
			channel.cancel = cancel
			channel.log = NewNoopLogger()
			channel.args = &multiClientChannelArgs{Destination: RequireMultiHopId(NewId())}
			channel.settings = settings
			channel.pingSendForTest = func(_ time.Duration, ackCallback func(error)) (bool, error) {
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					pingTimes[i] = append(pingTimes[i], time.Since(boundary))
				}()
				time.AfterFunc(testingPingSpreadRoundTrip, func() {
					ackCallback(nil)
				})
				return true, nil
			}
			loops.Add(1)
			go func() {
				defer loops.Done()
				channel.ping()
			}()
		}
		time.Sleep(run)
		if ctx.Err() != nil {
			t.Error("an answered ping canceled its exit")
		}
		cancel()
		loops.Wait()
		// the acks still in flight end inside the bubble
		time.Sleep(testingPingSpreadRoundTrip)
	})
	for i, times := range pingTimes {
		if len(times) < 4 {
			t.Fatalf("exit %d pinged %d times in %s, want at least 4", i, len(times), run)
		}
		if times[0] != testingPingSpreadStart {
			t.Fatalf("exit %d pinged first %s past the boundary, want at its start, %s", i, times[0], testingPingSpreadStart)
		}
	}
	return
}

// Requires the pings after the start spread over the whole rest: in every round
// no fiftieth of it holds more than a quarter of them, and they span more than
// half of it. Each exit keeps one offset, and pings each `cadence`.
func testingRequireSpreadPings(t *testing.T, pingTimes [][]time.Duration, rest time.Duration, cadence time.Duration) {
	t.Helper()
	const slotCount = 50
	for round := 1; round < 4; round += 1 {
		slotPingCounts := map[int]int{}
		minPhase := rest
		maxPhase := time.Duration(0)
		for i, times := range pingTimes {
			phase := times[round] % rest
			if first := times[1] % rest; phase != first {
				t.Fatalf("exit %d moved from %s to %s past the boundary", i, first, phase)
			}
			if 1 < round {
				if interval := times[round] - times[round-1]; interval != cadence {
					t.Fatalf("exit %d pinged %s after its last ping, want the %s it has on the boundary", i, interval, cadence)
				}
			}
			slotPingCounts[int(phase*slotCount/rest)] += 1
			minPhase = min(minPhase, phase)
			maxPhase = max(maxPhase, phase)
		}
		for slot, pingCount := range slotPingCounts {
			if len(pingTimes) < 4*pingCount {
				t.Fatalf("round %d: %d of %d exits pinged in the %s at %s past the wall-clock boundary, want at most a quarter", round, pingCount, len(pingTimes), rest/slotCount, time.Duration(slot)*rest/slotCount)
			}
		}
		if maxPhase-minPhase < rest/2 {
			t.Fatalf("round %d: the exits pinged within %s of the %s rest, want more than half of it", round, maxPhase-minPhase, rest)
		}
	}
}

// Root cause: the ping loop rested until a wall-clock boundary for every exit,
// so all exits of a host pinged in the same instant.
func TestJitteredExitsSpreadTheirPings(t *testing.T) {
	rest := DefaultMultiClientSettings().CPingRestTimeout
	_, pingTimes := testingExitPingTimes(t, rest, false, 10*rest)
	// the answer takes a round trip, so the first boundary at least a rest
	// after it is two rests after the ping, with and without the jitter
	testingRequireSpreadPings(t, pingTimes, rest, 2*rest)
}

// A degraded host rests longer. The offsets grow with the rest, or its exits
// would ping in the first part of each longer rest only.
func TestJitteredExitsSpreadTheirPingsWhileDegraded(t *testing.T) {
	settings := DefaultMultiClientSettings()
	rest := time.Duration(float64(settings.CPingRestTimeout) * settings.DegradedLivenessScale)
	if rest <= settings.CPingRestTimeout {
		t.Fatalf("the degraded rest %s is not longer than %s", rest, settings.CPingRestTimeout)
	}
	_, pingTimes := testingExitPingTimes(t, settings.CPingRestTimeout, true, 10*rest)
	testingRequireSpreadPings(t, pingTimes, rest, 2*rest)
}

// The default keeps every ping after the start on a wall-clock boundary, where
// it shares a phone's radio wakeups.
func TestExitsPingOnTheWallClockBoundaryByDefault(t *testing.T) {
	defaults := DefaultMultiClientSettings()
	if defaults.CPingJitter != 0 {
		t.Fatalf("default ping jitter %s, want none", defaults.CPingJitter)
	}
	rest := defaults.CPingRestTimeout
	_, pingTimes := testingExitPingTimes(t, defaults.CPingJitter, false, 10*rest)
	for i, times := range pingTimes {
		for round := 1; round < len(times); round += 1 {
			if phase := times[round] % rest; phase != 0 {
				t.Fatalf("exit %d pinged %s past the wall-clock boundary, want on it", i, phase)
			}
			if 1 < round && times[round]-times[round-1] != 2*rest {
				t.Fatalf("exit %d pinged %s after its last ping, want %s", i, times[round]-times[round-1], 2*rest)
			}
		}
	}
}

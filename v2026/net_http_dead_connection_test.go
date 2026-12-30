package connect

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A device's strategy at 32 MiB on the server of the body window's test: a warm
// route of maxConnCount connections at most, whose dials take 50 ms, alone or
// beside the device's four others, whose dials never answer (silentRoutes). The
// pause between rounds is 10 s.
func newDeadConnectionTest(t *testing.T, maxConnCount int, silentRoutes bool) *canceledBodyWindowTest {
	api := newCanceledBodyWindowTest(t)
	api.dialTime = 50 * time.Millisecond
	defer SetMemoryBudget(MemoryBudget())
	SetMemoryBudget(mib(32))
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ConnectSettings.Log = settings.Log
	settings.HttpMaxConnsPerHost = maxConnCount
	settings.EnableResilient = silentRoutes
	strategy := NewClientStrategy(t.Context(), settings)
	strategy.SetResponseBodyBudget(api.budget)
	strategy.reconnectFactory = func(time.Duration) *Reconnect {
		return NewPacedReconnect(10 * time.Second)
	}
	for dialer := range strategy.dialers {
		dialTlsContext := api.dialer.dialTlsContext
		if dialer.description != "normal" {
			dialTlsContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}
		dialer.dialTlsContext, dialer.httpDialTlsContext = dialTlsContext, dialTlsContext
	}
	api.strategy = strategy
	stop := api.stop
	api.stop = func() {
		strategy.Close()
		stop()
	}
	if _, err := api.get(t.Context(), "bytes=2048"); err != nil {
		t.Errorf("the first answer: %v", err)
	}
	api.dialStartCount.Store(0)
	api.dialingMostCount.Store(0)
	return api
}

// The time each of count GETs asked for at once took, and its error.
type deadConnectionTestEnd struct {
	took time.Duration
	err  error
}

func (self *canceledBodyWindowTest) getAtOnce(ctx context.Context, count int) []deadConnectionTestEnd {
	startTime := time.Now()
	ends := make(chan deadConnectionTestEnd, count)
	for i := range count {
		go func() {
			// no two alike, which would share one request
			_, err := self.get(ctx, fmt.Sprintf("bytes=2048&id=%d", i))
			ends <- deadConnectionTestEnd{took: time.Since(startTime), err: err}
		}()
	}
	all := []deadConnectionTestEnd{}
	for range count {
		all = append(all, <-ends)
	}
	return all
}

// GETs that meet a pooled connection that is dead, because it is reset under
// them or because its health check fails, go again at once on a new one: with no
// other route, and beside four that never answer. 10 at once share their dials.
func TestGetsThatMeetADeadConnectionDialAtOnce(t *testing.T) {
	for _, silentRoutes := range []bool{false, true} {
		for _, count := range []int{1, 10} {
			for _, dark := range []bool{false, true} {
				synctest.Test(t, func(t *testing.T) {
					// what is left of a dial ends in the bubble
					defer time.Sleep(time.Minute)
					api := newDeadConnectionTest(t, 2, silentRoutes)
					defer api.stop()
					// the end of the connection: the last request's arrival, or
					// its health check, 15 s after the last frame
					atMost := time.Second
					if dark {
						api.dark.Swap(&atomic.Bool{}).Store(true)
						time.Sleep(8 * time.Second)
						atMost += 7 * time.Second
					} else {
						time.Sleep(5 * time.Second)
						// 8 large answers go at once, the others wait for them
						api.endRequestCount = int64(min(count, 8))
						api.endCount.Store(1)
					}
					for _, end := range api.getAtOnce(t.Context(), count) {
						if end.err != nil || atMost < end.took {
							t.Errorf("DEAD_CONNECTION %d at once, silent routes %t, dark %t: %v after %s, want an answer within %s", count, silentRoutes, dark, end.err, end.took, atMost)
						}
					}
					if dialCount := api.dialStartCount.Load(); dialCount < 1 || 2 < dialCount {
						t.Errorf("DEAD_CONNECTION %d at once, silent routes %t, dark %t: %d dials, want 1 or 2", count, silentRoutes, dark, dialCount)
					}
				})
			}
		}
	}
}

// GETs whose new connection cannot be made either wait out the pause of 10 s,
// after the 2 dials a route may make at once, however many GETs there were.
func TestGetsKeepThePauseAfterAFailedDial(t *testing.T) {
	const count = 10
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Minute)
		api := newDeadConnectionTest(t, 2, false)
		defer api.stop()
		time.Sleep(5 * time.Second)
		api.endRequestCount = 8
		api.endCount.Store(1)
		api.away.Store(true)
		var pausedDialCount int64
		go func() {
			time.Sleep(5 * time.Second)
			pausedDialCount = api.dialStartCount.Load()
			api.away.Store(false)
		}()
		for _, end := range api.getAtOnce(t.Context(), count) {
			if end.err != nil || end.took < 10*time.Second || 11*time.Second < end.took {
				t.Errorf("DEAD_CONNECTION_PAUSE a GET whose new connection failed: %v after %s, want an answer after the pause of 10 s", end.err, end.took)
			}
		}
		if pausedDialCount < 1 || 2 < pausedDialCount {
			t.Errorf("DEAD_CONNECTION_PAUSE %d dials for %d GETs before the pause, want 1 or 2", pausedDialCount, count)
		}
		if most := api.dialingMostCount.Load(); 2 < most {
			t.Errorf("DEAD_CONNECTION_PAUSE %d dials at once, want 2 at most", most)
		}
	})
}

// A request whose second connection dies as well waits, though that one was
// pooled too for the GET that shared it, and so does one whose stream alone was
// reset, on a connection that lives.
func TestGetsDialAtOnceOnlyOnceAndOnlyForADeadConnection(t *testing.T) {
	for _, streamReset := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			defer time.Sleep(time.Minute)
			// one connection, which the two GETs share
			api := newDeadConnectionTest(t, 1, false)
			defer api.stop()
			time.Sleep(5 * time.Second)
			// one after each connection that dies
			wantDialCount := int64(2)
			if streamReset {
				api.abortCount.Store(2)
				wantDialCount = 0
			} else {
				api.endRequestCount = 2
				api.endCount.Store(2)
			}
			ends := api.getAtOnce(t.Context(), 2)
			for _, end := range ends {
				if end.err != nil || end.took < 10*time.Second || 11*time.Second < end.took {
					t.Errorf("DEAD_CONNECTION_ONCE stream reset %t: %v after %s, want an answer after the pause of 10 s", streamReset, end.err, end.took)
				}
			}
			if dialCount := api.dialStartCount.Load(); dialCount != wantDialCount {
				t.Errorf("DEAD_CONNECTION_ONCE stream reset %t: %d dials, want %d", streamReset, dialCount, wantDialCount)
			}
		})
	}
}

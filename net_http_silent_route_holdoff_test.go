package connect

// The silent-route hedge's budget (net_http_silent_route.go,
// noteSilentRouteCopies): a route whose copy lost to its own answer is not
// watched for a holdoff that doubles while its copies keep losing, a copy
// that wins ends it, one slow moment counts once, and a network change ends
// it. On the bubble's clock and the fake routes of
// net_http_silent_route_hedge_test.go.

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// After a copy loses to its route's own answer, the route is not watched for
// the holdoff, doubled for each loss in a row up to the cap, even one that no
// doubling reaches exactly, and a copy that wins ends the holdoff; a zero
// holdoff never holds a route off.
func TestSilentRouteCopyHoldoffDoublesToItsCapAndEndsOnAWin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultClientStrategySettings()
		strategy := newGetHedgeTestStrategy(t.Context(), settings)
		dialer := addGetHedgeTestRoute(strategy, true, 0, nil)
		silentRouteTestSocket(dialer)
		time.Sleep(settings.SilentRouteTimeout)
		// how long the route goes unwatched, looked at each second up to an
		// hour
		heldFor := func() time.Duration {
			t.Helper()
			began := time.Now()
			for strategy.watchSilentRoute(dialer) == nil {
				if time.Hour <= time.Since(began) {
					t.Fatal("the route is not watched after an hour")
				}
				time.Sleep(time.Second)
			}
			return time.Since(began)
		}
		if heldFor() != 0 {
			t.Fatal("a route whose copies never lost is held off")
		}
		for _, want := range []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 4 * time.Minute} {
			strategy.noteSilentRouteCopies(dialer, false)
			if held := heldFor(); held != want {
				t.Fatalf("held off %s after a loss, want %s", held, want)
			}
		}
		strategy.noteSilentRouteCopies(dialer, false)
		strategy.noteSilentRouteCopies(dialer, true)
		if heldFor() != 0 {
			t.Fatal("a copy that won did not end the holdoff")
		}
		strategy.noteSilentRouteCopies(dialer, false)
		if held := heldFor(); held != 15*time.Second {
			t.Fatalf("held off %s after a loss that followed a win, want the first holdoff", held)
		}
		// a cap that no doubling reaches exactly holds the holdoff at it
		settings.SilentRouteCopyMaxHoldoff = 50 * time.Second
		strategy.noteSilentRouteCopies(dialer, true)
		for _, want := range []time.Duration{15 * time.Second, 30 * time.Second, 50 * time.Second, 50 * time.Second} {
			strategy.noteSilentRouteCopies(dialer, false)
			if held := heldFor(); held != want {
				t.Fatalf("held off %s after a loss under a 50s cap, want %s", held, want)
			}
		}
		settings.SilentRouteCopyHoldoff = 0
		strategy.noteSilentRouteCopies(dialer, false)
		if heldFor() != 0 {
			t.Fatal("a zero holdoff held the route off")
		}
	})
}

// A copy that loses to its route's own answer holds the route off: the next
// GET within the holdoff waits for the slow route with no copy, and once
// the holdoff passes, a GET is copied again. The route answers in 1.5 s and
// the copies' route never answers.
func TestSilentRouteGetCopyThatLostHoldsTheRouteOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		strategy := newSilentRouteTestStrategy(ctx, settings, false)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 3*time.Second/2, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		}))
		silentRouteTestSilentSocket(preferred)
		get := func() {
			t.Helper()
			result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
			if err != nil || result == nil || string(result.bodyBytes) != "preferred route" {
				t.Fatalf("result=%v err=%v", result, err)
			}
		}
		get()
		if nextCalls.calls.Load() != 1 {
			t.Fatalf("the first GET was copied %d times, want 1", nextCalls.calls.Load())
		}
		get()
		if nextCalls.calls.Load() != 1 {
			t.Fatalf("a GET within the holdoff was copied (%d copies)", nextCalls.calls.Load())
		}
		time.Sleep(settings.SilentRouteCopyHoldoff)
		get()
		if nextCalls.calls.Load() != 2 {
			t.Fatalf("a GET after the holdoff was copied %d times in all, want 2", nextCalls.calls.Load())
		}
	})
}

// The serial path accounts its copies too, and a copy that wins ends the
// holdoff: a keyed POST whose route answers after its copy went out holds the
// route off, so the next waits for the route; after the holdoff, the route
// goes dark and a copy answers; the POST right after it is copied again.
func TestSilentRouteKeyedPostCopyThatWonEndsTheHoldoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		strategy := newSilentRouteTestStrategy(ctx, settings, true)
		var dark atomic.Bool
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			if dark.Load() {
				return silentRouteTestLost(request)
			}
			return silentRouteTestAnswerAfter(request, 3*time.Second/2, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			if dark.Load() {
				return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
			}
			return silentRouteTestLost(request)
		}))
		silentRouteTestSilentSocket(preferred)
		post := func(want string) {
			t.Helper()
			request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
			result, err := strategy.HttpSerial(request, hello)
			if err != nil || result == nil || string(result.bodyBytes) != want {
				t.Fatalf("result=%v err=%v, want %q", result, err, want)
			}
		}
		post("preferred route")
		post("preferred route")
		if nextCalls.calls.Load() != 1 {
			t.Fatalf("copies=%d, want the first POST's alone", nextCalls.calls.Load())
		}
		time.Sleep(settings.SilentRouteCopyHoldoff)
		dark.Store(true)
		post("next route")
		began := time.Now()
		post("next route")
		if nextCalls.calls.Load() != 3 || time.Since(began) != silentRouteTestHeadStart {
			t.Fatalf("copies=%d elapsed=%s, want the POST after the winning copy copied at the head start",
				nextCalls.calls.Load(), time.Since(began))
		}
	})
}

// A GET copy that wins ends the holdoff, as a keyed POST's does: a GET whose
// route answers after its copy went out holds the route off, so the next
// waits for the route; after the holdoff the route goes dark and a copy
// answers; the GET right after it is copied again.
func TestSilentRouteGetCopyThatWonEndsTheHoldoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		strategy := newSilentRouteTestStrategy(ctx, settings, false)
		var dark atomic.Bool
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			if dark.Load() {
				return silentRouteTestLost(request)
			}
			return silentRouteTestAnswerAfter(request, 3*time.Second/2, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			if dark.Load() {
				return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
			}
			return silentRouteTestLost(request)
		}))
		silentRouteTestSilentSocket(preferred)
		get := func(want string) {
			t.Helper()
			result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
			if err != nil || result == nil || string(result.bodyBytes) != want {
				t.Fatalf("result=%v err=%v, want %q", result, err, want)
			}
		}
		get("preferred route")
		get("preferred route")
		if nextCalls.calls.Load() != 1 {
			t.Fatalf("copies=%d, want the first GET's alone", nextCalls.calls.Load())
		}
		time.Sleep(settings.SilentRouteCopyHoldoff)
		dark.Store(true)
		get("next route")
		began := time.Now()
		get("next route")
		if nextCalls.calls.Load() != 3 || time.Since(began) != silentRouteTestHeadStart {
			t.Fatalf("copies=%d elapsed=%s, want the GET after the winning copy copied at the head start",
				nextCalls.calls.Load(), time.Since(began))
		}
	})
}

// Five GETs at once on a route whose server is slow (1.5 s) and whose pooled
// socket is silent at rest: each is copied at the head start, and each copy
// loses to the route's own answer. That is one slow moment, which holds the
// route off for the first holdoff, not for the four doublings of five losses
// in a row. A minute later the route's socket, silent since, has gone dark,
// and a GET on it is copied, and answered by the copy. Before, the five
// losses held the route off for 4 minutes, and the GET on the dark socket
// waited out its deadline.
func TestSilentRouteConcurrentLossesCountAsOneSlowMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		strategy := newSilentRouteTestStrategy(ctx, settings, false)
		var dark atomic.Bool
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			if dark.Load() {
				return silentRouteTestLost(request)
			}
			return silentRouteTestAnswerAfter(request, 3*time.Second/2, "preferred route")
		})
		nextCalls := newSilentRouteTestCalls(nil, nil)
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, time.Second, "next route")
		}))
		silentRouteTestSilentSocket(preferred)
		var waitGroup sync.WaitGroup
		for range 5 {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				strategy.HttpParallel(silentRouteTestGet(t, ctx))
			}()
		}
		waitGroup.Wait()
		heldFor, losses := silentRouteTestHeldFor(preferred), silentRouteTestLossCount(preferred)
		if nextCalls.calls.Load() != 5 || heldFor != settings.SilentRouteCopyHoldoff || losses != 1 {
			t.Fatalf("five GETs at once: copies=%d, %d losses in a row, held off for %s, want five copies, one loss and the first holdoff",
				nextCalls.calls.Load(), losses, heldFor)
		}
		time.Sleep(time.Minute)
		dark.Store(true)
		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "next route" || time.Since(began) != 2*time.Second ||
			nextCalls.calls.Load() != 6 {
			t.Fatalf("a GET on the dark socket a minute later: result=%v err=%v elapsed=%s copies=%d, want the copy's answer at 2s",
				result, err, time.Since(began), nextCalls.calls.Load())
		}
	})
}

// A network change replaces a route's pool (ClientStrategy.networkChanged
// closes every dialer, clientDialer.Close), and the holdoff goes with it:
// the new network's silent socket is watched at once. Before, a holdoff of
// the old network's path kept the new one unwatched.
func TestSilentRouteNetworkChangeEndsTheHoldoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		preferred := addGetHedgeTestRoute(strategy, true, 0, nil)
		// the old network's socket, which the change closes
		local, remote := net.Pipe()
		defer remote.Close()
		silentRouteTestSilentSocket(preferred).Conn = local
		strategy.noteSilentRouteCopies(preferred, false)
		if strategy.watchSilentRoute(preferred) != nil || silentRouteTestHeldFor(preferred) == 0 {
			t.Fatal("the route whose copy lost is watched")
		}
		client := preferred.httpClient
		strategy.CloseIdleConnections()
		// the new network's client and pool, as the next request builds them
		preferred.httpClient = client
		silentRouteTestSilentSocket(preferred)
		if strategy.watchSilentRoute(preferred) == nil || silentRouteTestHeldFor(preferred) != 0 {
			t.Fatalf("after the network change the route is held off for %s, unwatched", silentRouteTestHeldFor(preferred))
		}
	})
}

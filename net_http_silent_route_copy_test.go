package connect

// When the silent-route hedge (net_http_silent_route.go) sends a copy and
// where: the socket a request was given and the receives that show it is
// live, whichever way the wall clock steps; the routes a copy may go to and
// the ones the serial loop then leaves alone; no copy once the preferred
// attempt failed or the caller ended the request; the caller's share of a
// short deadline; the GET hedge's race beside a copy; and an alt connection
// made since the attempt started. On the bubble's clock and the fake routes
// of net_http_silent_route_hedge_test.go, and over alt h3 on the in-memory
// network of h3_failure_fixture_test.go.

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Reports the pooled socket the request was given, as net/http's GotConn
// does: beneath the tls layer the native dial puts over it.
func silentRouteTestGotConn(request *http.Request, socket *clientHttpPoolConn) {
	if trace := httptrace.ContextClientTrace(request.Context()); trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{Conn: tls.Client(socket, &tls.Config{}), Reused: true})
	}
}

// Adds a socket that received just now to the dialer's pool.
func silentRouteTestLiveSocket(dialer *clientDialer) *clientHttpPoolConn {
	socket := &clientHttpPoolConn{pool: dialer.httpPool}
	stampSilentRouteTestSocket(socket)
	dialer.httpPool.conns[socket] = true
	return socket
}

// Stamps the socket as having received now, after the wall clock was set back
// by `setBack`: the monotonic reading is now's, the wall reading `setBack`
// earlier.
func silentRouteTestStampAfterSetBack(socket *clientHttpPoolConn, setBack time.Duration) {
	monotonic, wall := httpPoolClock()
	socket.receiveMonotonic.Store(int64(monotonic))
	socket.receiveWall.Store(wall - int64(setBack))
}

// The GET goes to a socket that just answered, while another socket of the
// same pool, an idle one, has been quiet for the silence. The server takes
// 1.5 s. The head start judges the socket the GET was given, which is live:
// no copy. Before, any quiet socket of the pool had the GET copied.
func TestSilentRouteSlowAnswerOnALiveSocketIsNotCopiedForAnotherSilentSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		var live *clientHttpPoolConn
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			silentRouteTestGotConn(request, live)
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 3*time.Second/2, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		}))
		silentRouteTestSilentSocket(preferred)
		live = silentRouteTestLiveSocket(preferred)

		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" ||
			time.Since(began) != 3*time.Second/2 || nextCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s copies=%d, want the live socket's slow answer alone",
				result, err, time.Since(began), nextCalls.calls.Load())
		}
	})
}

// The GET goes to the quiet socket while another socket of the pool just
// answered: the socket it was given is what counts, and a copy goes out at
// the head start.
func TestSilentRouteGetOnASilentSocketBesideALiveOneIsCopied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		var quiet *clientHttpPoolConn
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			silentRouteTestGotConn(request, quiet)
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		})
		quiet = silentRouteTestSilentSocket(preferred)
		silentRouteTestLiveSocket(preferred)

		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "next route" || time.Since(began) != silentRouteTestHeadStart {
			t.Fatalf("result=%v err=%v elapsed=%s, want the copy's answer at the head start", result, err, time.Since(began))
		}
	})
}

// A socket silent when the GET went out that receives within the head start
// shows the path delivers, though the wall clock was set back an hour before
// the receive and stamped it an hour before the GET: the stamps changed, so
// no copy. Before, the receive's wall age looked like silence.
func TestSilentRouteReceiveAfterAWallClockSetBackEndsTheSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		var socket *clientHttpPoolConn
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			select {
			case <-time.After(silentRouteTestHeadStart / 2):
				silentRouteTestStampAfterSetBack(socket, time.Hour)
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			return silentRouteTestAnswerAfter(request, 3*time.Second, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		}))
		socket = silentRouteTestSilentSocket(preferred)
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" || nextCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v copies=%d, want the receive within the head start to end the silence", result, err, nextCalls.calls.Load())
		}
	})
}

// A socket that received within the silence when the GET went out, and
// receives again within the head start after the wall clock was set back an
// hour, is live: no copy.
func TestSilentRouteLiveSocketAfterAWallClockSetBackIsNotCopied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		var socket *clientHttpPoolConn
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			select {
			case <-time.After(silentRouteTestHeadStart / 2):
				silentRouteTestStampAfterSetBack(socket, time.Hour)
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			return silentRouteTestAnswerAfter(request, 3*time.Second, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		}))
		socket = silentRouteTestSocket(preferred)
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" || nextCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v copies=%d", result, err, nextCalls.calls.Load())
		}
	})
}

// A copy never goes to a last-resort route, here one with delivery evidence
// in the serial list after the preferred route, whose dark socket holds the
// keyed POST to its deadline. Before, the serial routes were copied to
// whatever they were.
func TestSilentRouteKeyedPostCopyAvoidsADeliveredLastResort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		lastResortCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		lastResort := addGetHedgeTestRoute(strategy, true, 130, lastResortCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusOK, "last resort"), nil
		}))
		lastResort.lastResort = true
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		budget, cancelBudget := context.WithTimeout(request.Context(), 3*time.Second)
		defer cancelBudget()
		_, err := strategy.HttpSerial(request.WithContext(budget), hello)
		if err == nil || lastResortCalls.calls.Load() != 0 {
			t.Fatalf("err=%v, a copy of the keyed POST went to the last resort (%d calls)", err, lastResortCalls.calls.Load())
		}
	})
}

// Nor to a last-resort route without delivery evidence, outside the serial
// list.
func TestSilentRouteKeyedPostCopyAvoidsAnUndeliveredLastResort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		lastResortCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		lastResort := addGetHedgeTestRoute(strategy, false, 130, lastResortCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusOK, "last resort"), nil
		}))
		lastResort.lastResort = true
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		budget, cancelBudget := context.WithTimeout(request.Context(), 3*time.Second)
		defer cancelBudget()
		_, err := strategy.HttpSerial(request.WithContext(budget), hello)
		if err == nil || lastResortCalls.calls.Load() != 0 {
			t.Fatalf("err=%v, a copy of the keyed POST went to the last resort (%d calls)", err, lastResortCalls.calls.Load())
		}
	})
}

// The serial loop sends the request no more to a route a copy went to this
// round: the copy on the second route is refused, and the preferred attempt
// fails at 3 s; the hellos hang, so the round is the last.
func TestSilentRouteKeyedPostSerialLoopSkipsARouteACopyWentTo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		postCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/hello" {
				return silentRouteTestLost(request)
			}
			getHedgeTestWritten(request)
			return silentRouteTestFailAfter(request, 3*time.Second)
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/hello" {
				return silentRouteTestLost(request)
			}
			return postCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
				return nil, errors.New("synthetic refused route")
			})(request)
		})
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		_, err := strategy.HttpSerial(request, hello)
		if err == nil || postCalls.calls.Load() != 1 {
			t.Fatalf("err=%v posts on the copied route=%d, want 1", err, postCalls.calls.Load())
		}
	})
}

// Once the preferred attempt fails, the request goes on as before: a copy
// that fails after it gives way to no further copy, and the serial loop's own
// order (here, hellos that hang) decides what comes next. The preferred
// attempt fails at 1.5 s, the copy on the second route is refused at 2 s,
// and a third route without delivery evidence, which would answer, is sent
// nothing.
func TestSilentRouteKeyedPostNoCopyAfterThePreferredAttemptFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		thirdCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/hello" {
				return silentRouteTestLost(request)
			}
			getHedgeTestWritten(request)
			return silentRouteTestFailAfter(request, 3*time.Second/2)
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/hello" {
				return silentRouteTestLost(request)
			}
			getHedgeTestWritten(request)
			return silentRouteTestFailAfter(request, time.Second)
		})
		addGetHedgeTestRoute(strategy, false, 2, func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/hello" {
				return silentRouteTestLost(request)
			}
			return thirdCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
				return silentRouteTestResponse(request, http.StatusOK, "third route"), nil
			})(request)
		})
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		budget, cancelBudget := context.WithTimeout(request.Context(), 5*time.Second)
		defer cancelBudget()
		_, err := strategy.HttpSerial(request.WithContext(budget), hello)
		if err == nil || thirdCalls.calls.Load() != 0 {
			t.Fatalf("err=%v, the third route was sent the POST %d times after the preferred attempt failed",
				err, thirdCalls.calls.Load())
		}
	})
}

// Once the caller ends the request, no copy starts. The preferred attempt
// and the copy on the second route wait written on dark sockets, and the
// caller cancels at 2 s; the copy's end is taken while the preferred attempt
// is still out, since the preferred attempt's transport returns only once
// everything else has settled. Before, the copy's end sent the request to
// the third and fourth routes.
func TestSilentRouteKeyedPostNoCopyStartsAfterTheCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		laterCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			<-request.Context().Done()
			// the attempt's end comes last
			synctest.Wait()
			return nil, request.Context().Err()
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		for route := 2; route <= 3; route += 1 {
			addGetHedgeTestRoute(strategy, true, route, laterCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
				return nil, request.Context().Err()
			}))
		}
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		caller, cancelCaller := context.WithCancel(request.Context())
		time.AfterFunc(2*time.Second, cancelCaller)
		_, err := strategy.HttpSerial(request.WithContext(caller), hello)
		if err == nil || laterCalls.calls.Load() != 0 {
			t.Fatalf("err=%v, the canceled request was sent to %d more routes", err, laterCalls.calls.Load())
		}
	})
}

// A body that fails its read, and whose close runs `closed`.
type silentRouteTestFailedBody struct {
	closed func()
}

func (self *silentRouteTestFailedBody) Read([]byte) (int, error) {
	return 0, errors.New("synthetic body reset")
}

func (self *silentRouteTestFailedBody) Close() error {
	self.closed()
	return nil
}

// The GET's copy fails as the caller ends the request: the copy's answer
// breaks off in its body, whose close the strategy runs as it takes the
// failure, and the caller cancels there. No copy starts after that. Before,
// the next route was sent the canceled GET.
func TestSilentRouteGetNoCopyStartsAfterTheCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		caller, cancelCaller := context.WithCancel(ctx)
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		laterCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
				Body: &silentRouteTestFailedBody{closed: cancelCaller}, Request: request}, nil
		})
		for route := 2; route <= 3; route += 1 {
			addGetHedgeTestRoute(strategy, true, route, laterCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
				return silentRouteTestResponse(request, http.StatusOK, "later route"), nil
			}))
		}
		silentRouteTestSilentSocket(preferred)
		_, err := strategy.HttpParallel(silentRouteTestGet(t, caller))
		if err == nil || laterCalls.calls.Load() != 0 {
			t.Fatalf("err=%v, the canceled GET was sent to %d more routes", err, laterCalls.calls.Load())
		}
	})
}

// A GET whose write stalls on its silent pooled socket, as on a dark socket
// with a full send buffer, meets both head starts at once: the silent-route
// copy's and the GET hedge's race for an unwritten GET. Together they keep
// the GET within the race's block (ParallelBlockSize) routes at once, as the
// race alone does, and the first answer wins.
func TestSilentRouteGetWhoseWriteStallsStaysWithinTheParallelBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		strategy := newSilentRouteTestStrategy(ctx, settings, false)
		var all, most atomic.Int32
		preferredCalls := newSilentRouteTestCalls(&all, &most)
		preferred := addGetHedgeTestRoute(strategy, true, 0, preferredCalls.roundTrip(silentRouteTestLost))
		for route := 1; route <= 4; route += 1 {
			calls := newSilentRouteTestCalls(&all, &most)
			addGetHedgeTestRoute(strategy, true, route, calls.roundTrip(func(request *http.Request) (*http.Response, error) {
				return silentRouteTestStatusAfter(request, time.Second, http.StatusOK, "answer")
			}))
		}
		silentRouteTestSilentSocket(preferred)
		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "answer" || time.Since(began) != 2*time.Second ||
			settings.ParallelBlockSize < int(most.Load()) || preferredCalls.active.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s, out on %d routes at once, want at most %d and an answer at 2s",
				result, err, time.Since(began), most.Load(), settings.ParallelBlockSize)
		}
	})
}

// A GET whose caller has less time than the head start keeps the fallback
// share: a 1.5 s budget with one serial route copies at 0.75 s.
func TestSilentRouteGetHedgeKeepsTheCallersShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		addGetHedgeTestRoute(strategy, false, 1, func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "next"), nil
		})
		silentRouteTestSilentSocket(preferred)
		budget, cancelBudget := context.WithTimeout(ctx, 3*time.Second/2)
		defer cancelBudget()
		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, budget))
		if err != nil || result == nil || string(result.bodyBytes) != "next" || time.Since(began) != 750*time.Millisecond {
			t.Fatalf("result=%v err=%v elapsed=%s, want the copy's answer at 750ms", result, err, time.Since(began))
		}
	})
}

// The serial path keeps the share as well: a 1.5 s budget with two serial
// routes copies at 0.5 s.
func TestSilentRouteKeyedPostHedgeKeepsTheCallersShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusOK, "next"), nil
		})
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		budget, cancelBudget := context.WithTimeout(request.Context(), 3*time.Second/2)
		defer cancelBudget()
		began := time.Now()
		result, err := strategy.HttpSerial(request.WithContext(budget), hello)
		if err != nil || result == nil || string(result.bodyBytes) != "next" || time.Since(began) != 500*time.Millisecond {
			t.Fatalf("result=%v err=%v elapsed=%s, want the copy's answer at 500ms", result, err, time.Since(began))
		}
	})
}

// An alt connection made since the attempt started shows the route answered
// a handshake: the route is not silent, whatever the packets of the
// connections it held then. A watch taken when the transport held none, and
// a connection made by a GET after it.
func TestSilentRouteAltConnectionMadeSinceTheStartEndsTheSilence(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		newAltFailureApi(t, network, authority, nil)
		client := newAltFailureClient(t, network, authority)
		transport := client.Transport.(*altQuicBoundedTransport)
		watch := &silentRouteWatch{altTransport: transport, altPacketCounts: transport.packetCounts()}
		if len(watch.altPacketCounts) != 0 || !watch.silent() {
			t.Fatalf("a transport with no connection: %d counts, silent=%t", len(watch.altPacketCounts), watch.silent())
		}
		response, err := client.Do(silentRouteAltTestGet(t, "/first"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if len(transport.packetCounts()) != 1 || watch.silent() {
			t.Fatalf("a connection made since the start: %d connections, silent=%t", len(transport.packetCounts()), watch.silent())
		}
	})
}

// Fails at `at`, as a dark socket that its health check closes then, or ends
// with the request.
func silentRouteTestFailAt(request *http.Request, at time.Time) (*http.Response, error) {
	select {
	case <-time.After(time.Until(at)):
		return nil, errors.New("synthetic health check closed the dark socket")
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
}

// Every path went dark at rest (a rebound NAT, a device that slept): the
// preferred route's pooled socket is closed by its health check at 12 s, the
// next route's at 10 s, and after its close a route's request dials a fresh
// socket that answers at once. Runs a GET, or a keyed POST on the serial path
// with its hellos, with the silent-route hedge on or off, and returns what it
// got and when.
func silentRouteTestEveryPathDark(t *testing.T, post bool, hedge bool) (body string, resultErr error, elapsed time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		if !hedge {
			settings.SilentRouteHedgeDelay = 0
		}
		strategy := newSilentRouteTestStrategy(ctx, settings, post)
		var began time.Time
		route := func(closedAt time.Duration, answer string) func(*http.Request) (*http.Response, error) {
			return func(request *http.Request) (*http.Response, error) {
				if request.URL.Path != "/hello" {
					getHedgeTestWritten(request)
				}
				if time.Now().Before(began.Add(closedAt)) {
					return silentRouteTestFailAt(request, began.Add(closedAt))
				}
				return silentRouteTestResponse(request, http.StatusOK, answer), nil
			}
		}
		preferred := addGetHedgeTestRoute(strategy, true, 0, route(12*time.Second, "preferred route, fresh socket"))
		next := addGetHedgeTestRoute(strategy, true, 1, route(10*time.Second, "next route, fresh socket"))
		silentRouteTestSocket(next)
		silentRouteTestSilentSocket(preferred)
		began = time.Now()
		var result *httpResult
		if post {
			request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
			result, resultErr = strategy.HttpSerial(request, hello)
		} else {
			result, resultErr = strategy.HttpParallel(silentRouteTestGet(t, ctx))
		}
		elapsed = time.Since(began)
		if result != nil {
			body = string(result.bodyBytes)
		}
	})
	return body, resultErr, elapsed
}

// With every path dark, a GET's copy is written into the next route's dark
// socket too. Once the preferred attempt fails, the round tries the next
// route again, which answers on a fresh socket at 12 s, as without the
// hedge. Before, the failed copy used up the next route's turn, and the GET
// waited for the next round, at 13.1 to 13.8 s.
func TestSilentRouteGetCopyIntoAnotherDarkSocketIsNoWorseThanWithoutTheHedge(t *testing.T) {
	stockBody, stockErr, stockElapsed := silentRouteTestEveryPathDark(t, false, false)
	body, err, elapsed := silentRouteTestEveryPathDark(t, false, true)
	if stockErr != nil || stockElapsed != 12*time.Second || err != nil || body != stockBody || elapsed != stockElapsed {
		t.Fatalf("without the hedge %q err=%v at %s; with it %q err=%v at %s", stockBody, stockErr, stockElapsed, body, err, elapsed)
	}
}

// The same with a keyed POST on the serial path, which leaves the route its
// copy went to for the round's hello race: a hello on a fresh socket answers
// at once, and the POST is answered at 12 s, as without the hedge.
func TestSilentRouteKeyedPostCopyIntoAnotherDarkSocketIsNoWorseThanWithoutTheHedge(t *testing.T) {
	stockBody, stockErr, stockElapsed := silentRouteTestEveryPathDark(t, true, false)
	body, err, elapsed := silentRouteTestEveryPathDark(t, true, true)
	if stockErr != nil || stockElapsed != 12*time.Second || err != nil || body == "" || elapsed != stockElapsed {
		t.Fatalf("without the hedge %q err=%v at %s; with it %q err=%v at %s", stockBody, stockErr, stockElapsed, body, err, elapsed)
	}
}

// The keyed POST goes to a socket that just answered, while another socket of
// the same pool, an idle one, has been quiet for the silence; the server takes
// 1.5 s. The serial path's head start judges the socket the POST was given,
// which is live: no copy.
func TestSilentRouteKeyedPostSlowAnswerOnALiveSocketIsNotCopiedForAnotherSilentSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		var live *clientHttpPoolConn
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			silentRouteTestGotConn(request, live)
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 3*time.Second/2, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		}))
		silentRouteTestSilentSocket(preferred)
		live = silentRouteTestLiveSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" ||
			time.Since(began) != 3*time.Second/2 || nextCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s copies=%d, want the live socket's slow answer alone",
				result, err, time.Since(began), nextCalls.calls.Load())
		}
	})
}

// A copy whose route was retired since the round began, as when the
// strategy's routes are replaced, reports it. Once the preferred attempt
// fails, the round starts over at once on the replacement, as an unhedged
// attempt's retired route would have it do, rather than racing hellos, which
// hang here. The preferred attempt waits on a dark socket and fails at 2 s;
// at 0.5 s the copy's route is retired and a replacement added.
func TestSilentRouteKeyedPostCopyOnARetiredRouteRefreshesTheRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		var next, replacement *clientDialer
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/hello" {
				return silentRouteTestLost(request)
			}
			getHedgeTestWritten(request)
			select {
			case <-time.After(time.Second / 2):
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			func() {
				strategy.mutex.Lock()
				defer strategy.mutex.Unlock()
				delete(strategy.dialers, next)
				strategy.dialers[replacement] = true
				strategy.dialerGeneration += 1
			}()
			next.retire()
			return silentRouteTestFailAfter(request, 3*time.Second/2)
		})
		next = addGetHedgeTestRoute(strategy, true, 1, silentRouteTestLost)
		replacement = addGetHedgeTestRoute(strategy, true, 2, func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/hello" {
				return silentRouteTestLost(request)
			}
			return silentRouteTestResponse(request, http.StatusOK, "replacement route"), nil
		})
		delete(strategy.dialers, replacement)
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || result == nil || string(result.bodyBytes) != "replacement route" || time.Since(began) != 2*time.Second {
			t.Fatalf("result=%v err=%v elapsed=%s, want the replacement's answer at 2s", result, err, time.Since(began))
		}
	})
}

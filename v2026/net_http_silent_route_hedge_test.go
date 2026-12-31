package connect

// The silent-route hedge (net_http_silent_route.go) at the strategy's
// entry points, HttpParallel and HttpSerial, on the bubble's virtual clock:
// fake routes whose requests are written and then answered, held or lost,
// and a pooled socket whose receive stamp a test sets. The last tests run
// over alt h3 on the in-memory network of h3_failure_fixture_test.go.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The hedge's settings in these tests: the defaults' head start and silence.
// A route that refuses a request refuses it this long after it goes out.
const (
	silentRouteTestHeadStart = time.Second
	silentRouteTestSilence   = 2 * time.Second
	silentRouteTestRefusal   = 100 * time.Millisecond
)

// Default settings with the hedge's, and the keyed POST switch.
func silentRouteTestSettings() *ClientStrategySettings {
	settings := DefaultClientStrategySettings()
	setSilentRouteTestSettings(settings, silentRouteTestHeadStart, silentRouteTestSilence)
	return settings
}

// The strategy of a silent-route test over the fake routes. With `runsKeysOnce`
// the api server of the test's requests has said that it runs each idempotency
// key once.
func newSilentRouteTestStrategy(ctx context.Context, settings *ClientStrategySettings, runsKeysOnce bool) *ClientStrategy {
	strategy := newGetHedgeTestStrategy(ctx, settings)
	if runsKeysOnce {
		strategy.idempotentApiServers.observe(idempotentApiServerTestAnswer("https://api.example/hello", "1"))
	}
	return strategy
}

// Gives the dialer a pool holding one socket, as a route whose client has
// connected, and stamps the socket as having received now.
func silentRouteTestSocket(dialer *clientDialer) *clientHttpPoolConn {
	pool := newClientHttpPool()
	pool.httpClient = dialer.httpClient
	socket := &clientHttpPoolConn{pool: pool}
	stampSilentRouteTestSocket(socket)
	pool.conns = map[*clientHttpPoolConn]bool{socket: true}
	dialer.httpPool = pool
	return socket
}

// A route's pooled socket that has received nothing for the silence.
func silentRouteTestSilentSocket(dialer *clientDialer) *clientHttpPoolConn {
	socket := silentRouteTestSocket(dialer)
	time.Sleep(silentRouteTestSilence)
	return socket
}

// An answer with the status and body.
func silentRouteTestResponse(request *http.Request, statusCode int, body string) *http.Response {
	return &http.Response{StatusCode: statusCode, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(body)), Request: request}
}

// Waits for the request's end, as a request whose answer never comes.
func silentRouteTestLost(request *http.Request) (*http.Response, error) {
	<-request.Context().Done()
	return nil, request.Context().Err()
}

// Answers after the delay, or ends with the request.
func silentRouteTestAnswerAfter(request *http.Request, delay time.Duration, body string) (*http.Response, error) {
	select {
	case <-time.After(delay):
		return silentRouteTestResponse(request, http.StatusOK, body), nil
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
}

// Counts the calls of a route and the ones still running, and the most that
// ran at once on every route of a test.
type silentRouteTestCalls struct {
	calls  atomic.Int32
	active atomic.Int32
	most   *atomic.Int32
	all    *atomic.Int32
}

// A route's count, adding to the test's count of routes running at once and
// its most, or to none when nil.
func newSilentRouteTestCalls(all *atomic.Int32, most *atomic.Int32) *silentRouteTestCalls {
	return &silentRouteTestCalls{all: all, most: most}
}

// Wraps a round trip in the count.
func (self *silentRouteTestCalls) roundTrip(roundTrip func(*http.Request) (*http.Response, error)) func(*http.Request) (*http.Response, error) {
	return func(request *http.Request) (*http.Response, error) {
		self.calls.Add(1)
		self.active.Add(1)
		defer self.active.Add(-1)
		if self.all != nil {
			n := self.all.Add(1)
			defer self.all.Add(-1)
			for most := self.most.Load(); most < n && !self.most.CompareAndSwap(most, n); most = self.most.Load() {
			}
		}
		return roundTrip(request)
	}
}

// A server that deduplicates POSTs by their idempotency key, as the api
// servers do: the first copy of a key runs, and every later copy is answered
// with what it did. A copy that arrives while the first still runs is
// answered 409 idempotency_in_progress.
type silentRouteTestServer struct {
	stateLock  sync.Mutex
	keyAnswers map[string]string
	// keys whose first copy still runs
	running   map[string]bool
	runCount  int
	postCount int
}

// A server that has run nothing yet.
func newSilentRouteTestServer() *silentRouteTestServer {
	return &silentRouteTestServer{keyAnswers: map[string]string{}, running: map[string]bool{}}
}

// The request's idempotency key, under either header, or "".
func silentRouteTestKey(request *http.Request) string {
	if key := request.Header.Get("X-UR-Idempotency-Key"); key != "" {
		return key
	}
	return request.Header.Get("Idempotency-Key")
}

// Receives one POST. A copy of a key that ran gets its answer at once, and a
// copy of a key whose first copy runs gets 409 in progress at once. The first copy of a
// key, and a POST without one, runs, and is answered once `hold` returns.
func (self *silentRouteTestServer) post(request *http.Request, hold func()) (statusCode int, body string) {
	key := silentRouteTestKey(request)
	answer, statusCode, run := func() (string, int, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.postCount += 1
		if key != "" {
			if answer, ok := self.keyAnswers[key]; ok {
				return answer, http.StatusOK, false
			}
			if self.running[key] {
				return silentRouteTestInProgressBody, http.StatusConflict, false
			}
			self.running[key] = true
		}
		self.runCount += 1
		return fmt.Sprintf("run %d", self.runCount), http.StatusOK, true
	}()
	if !run {
		return statusCode, answer
	}
	hold()
	if key != "" {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.keyAnswers[key] = answer
		delete(self.running, key)
	}
	return http.StatusOK, answer
}

// How many POSTs ran, and how many arrived.
func (self *silentRouteTestServer) counts() (runCount int, postCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.runCount, self.postCount
}

// A GET of an api route.
func silentRouteTestGet(t *testing.T, ctx context.Context) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/network/provider-locations", nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// A POST to an api route, with the idempotency key header named, or none.
func silentRouteTestPost(t *testing.T, ctx context.Context, keyHeader string) (request *http.Request, hello *http.Request) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example/network/auth-client", strings.NewReader(`{"description":"synthetic"}`))
	if err != nil {
		t.Fatal(err)
	}
	if keyHeader != "" {
		request.Header.Set(keyHeader, "synthetic-key-0001")
	}
	hello, err = http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	return request, hello
}

// A GET written to a pooled socket that went dark while idle, on a route with
// delivery evidence, is answered through one copy on the next route once the
// head start passes without an answer: the first answer wins and the GET on
// the dark socket is canceled and joined. No other route is sent the GET.
// Before, a written GET kept its route until the request's deadline, which
// on a dark socket is the HTTP/2 health check's 10 to 15 s.
func TestSilentRouteGetIsCopiedToTheNextRoute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		preferredCalls, nextCalls, otherCalls := newSilentRouteTestCalls(nil, nil), newSilentRouteTestCalls(nil, nil), newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, preferredCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		}))
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		}))
		addGetHedgeTestRoute(strategy, false, 2, otherCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "other route"), nil
		}))
		silentRouteTestSilentSocket(preferred)

		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		elapsed := time.Since(began)
		if err != nil || result == nil || string(result.bodyBytes) != "next route" {
			t.Fatalf("the GET written to the dark socket was not answered through the hedge: result=%v err=%v after %s", result, err, elapsed)
		}
		if elapsed != silentRouteTestHeadStart || preferredCalls.calls.Load() != 1 || nextCalls.calls.Load() != 1 ||
			otherCalls.calls.Load() != 0 || preferredCalls.active.Load() != 0 {
			t.Fatalf("elapsed=%s calls preferred=%d next=%d other=%d, preferred still running=%d",
				elapsed, preferredCalls.calls.Load(), nextCalls.calls.Load(), otherCalls.calls.Load(), preferredCalls.active.Load())
		}
	})
}

// A slow answer on a socket that received within the silence is the
// server's, not a dark path's: no copy goes out, however long it takes.
func TestSilentRouteGetOnALiveSocketIsNotCopied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 3*time.Second, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		}))
		silentRouteTestSocket(preferred)
		time.Sleep(silentRouteTestSilence - time.Millisecond)

		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" ||
			time.Since(began) != 3*time.Second || nextCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s next calls=%d, want the slow answer of the live socket alone",
				result, err, time.Since(began), nextCalls.calls.Load())
		}
	})
}

// A socket silent when the GET went out that receives anything within the
// head start, such as another request's answer or the answer to its health
// ping, shows the path delivers: its slow answer is waited for, with no copy.
func TestSilentRouteGetThatReceivesWithinTheHeadStartIsNotCopied(t *testing.T) {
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
				stampSilentRouteTestSocket(socket)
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
			t.Fatalf("result=%v err=%v next calls=%d, want the answer of the socket that received within the head start alone",
				result, err, nextCalls.calls.Load())
		}
	})
}

// A silent route that answers within the head start is sent no copy, before
// or after its answer.
func TestSilentRouteGetAnsweredWithinTheHeadStartIsNotCopied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, silentRouteTestHeadStart-time.Millisecond, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			return silentRouteTestResponse(request, http.StatusOK, "next route"), nil
		}))
		silentRouteTestSilentSocket(preferred)

		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		elapsed := time.Since(began)
		time.Sleep(2 * silentRouteTestHeadStart)
		synctest.Wait()
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" ||
			elapsed != silentRouteTestHeadStart-time.Millisecond || nextCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s next calls=%d, want the answer within the head start alone",
				result, err, elapsed, nextCalls.calls.Load())
		}
	})
}

// The copy that fails while the GET on the silent route is out gives way to
// the next route, one at a time: the GET is out on two routes at most, never
// a block of them, and the third route answers once the first two refused.
func TestSilentRouteGetCopiesOneRouteAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		var all, most atomic.Int32
		preferredCalls := newSilentRouteTestCalls(&all, &most)
		preferred := addGetHedgeTestRoute(strategy, true, 0, preferredCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		}))
		routeCalls := []*silentRouteTestCalls{}
		for route := 1; route <= 3; route += 1 {
			calls := newSilentRouteTestCalls(&all, &most)
			routeCalls = append(routeCalls, calls)
			addGetHedgeTestRoute(strategy, true, route, calls.roundTrip(func(request *http.Request) (*http.Response, error) {
				if route < 3 {
					// refused a moment after it goes out
					select {
					case <-time.After(silentRouteTestRefusal):
						return nil, errors.New("synthetic refused route")
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				}
				return silentRouteTestResponse(request, http.StatusOK, "third route"), nil
			}))
		}
		silentRouteTestSilentSocket(preferred)

		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "third route" ||
			time.Since(began) != silentRouteTestHeadStart+2*silentRouteTestRefusal {
			t.Fatalf("result=%v err=%v elapsed=%s", result, err, time.Since(began))
		}
		for i, calls := range routeCalls {
			if calls.calls.Load() != 1 {
				t.Fatalf("route %d was sent the GET %d times", i+1, calls.calls.Load())
			}
		}
		if most.Load() != 2 || preferredCalls.active.Load() != 0 {
			t.Fatalf("the GET was out on %d routes at once, want 2; preferred still running=%d", most.Load(), preferredCalls.active.Load())
		}
	})
}

// When the silent route answers after its copy went out, its answer wins and
// the copy is canceled and joined.
func TestSilentRoutePreferredAnswerAfterTheHeadStartCancelsTheCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 3*silentRouteTestHeadStart/2, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		}))
		silentRouteTestSilentSocket(preferred)

		began := time.Now()
		result, err := strategy.HttpParallel(silentRouteTestGet(t, ctx))
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" || time.Since(began) != 3*silentRouteTestHeadStart/2 ||
			nextCalls.calls.Load() != 1 || nextCalls.active.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s copy calls=%d copy still running=%d",
				result, err, time.Since(began), nextCalls.calls.Load(), nextCalls.active.Load())
		}
	})
}

// A POST that carries an idempotency key, written to the dark pooled socket
// of a route with delivery evidence, is answered through one copy on the next
// route once the head start passes without an answer, when the switch is on:
// the server ran the first copy, whose answer was lost, and answers the
// second with what it did, so the operation runs once. Either key header
// counts. Before, the POST waited on the dark socket until its deadline.
func TestSilentRouteKeyedPostIsCopiedAndRunsOnce(t *testing.T) {
	for _, keyHeader := range []string{"X-UR-Idempotency-Key", "Idempotency-Key"} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
			server := newSilentRouteTestServer()
			preferredCalls, nextCalls := newSilentRouteTestCalls(nil, nil), newSilentRouteTestCalls(nil, nil)
			preferred := addGetHedgeTestRoute(strategy, true, 0, preferredCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
				getHedgeTestWritten(request)
				// the server runs it, and its answer is lost
				server.post(request, func() {})
				return silentRouteTestLost(request)
			}))
			addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
				getHedgeTestWritten(request)
				statusCode, body := server.post(request, func() {})
				return silentRouteTestResponse(request, statusCode, body), nil
			}))
			silentRouteTestSilentSocket(preferred)

			request, hello := silentRouteTestPost(t, ctx, keyHeader)
			began := time.Now()
			result, err := strategy.HttpSerial(request, hello)
			elapsed := time.Since(began)
			runCount, postCount := server.counts()
			if err != nil || result == nil || string(result.bodyBytes) != "run 1" {
				t.Fatalf("%s: the keyed POST written to the dark socket was not answered through the hedge: result=%v err=%v after %s",
					keyHeader, result, err, elapsed)
			}
			if runCount != 1 || postCount != 2 || elapsed != silentRouteTestHeadStart ||
				nextCalls.calls.Load() != 1 || preferredCalls.active.Load() != 0 {
				t.Fatalf("%s: runs=%d posts=%d elapsed=%s copy calls=%d, preferred still running=%d",
					keyHeader, runCount, postCount, elapsed, nextCalls.calls.Load(), preferredCalls.active.Load())
			}
		})
	}
}

// Runs one POST written to the dark pooled socket of the preferred route,
// with a next route that would answer it, and expects the strategy to wait
// on the dark socket until the request's deadline with no copy, as it always
// has.
func silentRouteTestPostIsNotCopied(t *testing.T, runsKeysOnce bool, keyHeader string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		strategy := newSilentRouteTestStrategy(ctx, settings, runsKeysOnce)
		server := newSilentRouteTestServer()
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			server.post(request, func() {})
			return silentRouteTestLost(request)
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			statusCode, body := server.post(request, func() {})
			return silentRouteTestResponse(request, statusCode, body), nil
		}))
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, keyHeader)
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		runCount, postCount := server.counts()
		if err == nil || result != nil || runCount != 1 || postCount != 1 || nextCalls.calls.Load() != 0 ||
			time.Since(began) != settings.RequestTimeout {
			t.Fatalf("runsKeysOnce=%t key=%q: result=%v err=%v runs=%d posts=%d copies=%d elapsed=%s, want the one POST to wait out its deadline",
				runsKeysOnce, keyHeader, result, err, runCount, postCount, nextCalls.calls.Load(), time.Since(began))
		}
	})
}

// A POST without an idempotency key is never copied, since a copy could run
// it twice: on a dark socket it waits out its deadline exactly as it always
// has, though the server runs each key once.
func TestSilentRouteUnkeyedPostIsNotCopied(t *testing.T) {
	silentRouteTestPostIsNotCopied(t, true, "")
}

// A server that does not say it runs each key once may ignore the key, and a
// copy would run the POST twice: on a dark socket the keyed POST waits out its
// deadline, with no copy.
func TestSilentRouteKeyedPostIsNotCopiedToAServerThatDoesNotSayItRunsAKeyOnce(t *testing.T) {
	silentRouteTestPostIsNotCopied(t, false, "X-UR-Idempotency-Key")
}

// A deduplicating server answers 409 idempotency_in_progress to a copy that
// arrives while the first copy of its key still runs. From a copy while the
// preferred attempt is out, that is no answer: the hedge waits for the
// preferred attempt's own, which wins when it comes.
func TestSilentRouteKeyedPostInProgressAnswerWaitsForThePreferredAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		server := newSilentRouteTestServer()
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			// the server runs it for 4 s, and its answer then arrives
			statusCode, body := server.post(request, func() { time.Sleep(4 * time.Second) })
			return silentRouteTestResponse(request, statusCode, body), nil
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			statusCode, body := server.post(request, func() {})
			return silentRouteTestResponse(request, statusCode, body), nil
		}))
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		runCount, _ := server.counts()
		if err != nil || result == nil || result.response.StatusCode != http.StatusOK || string(result.bodyBytes) != "run 1" ||
			time.Since(began) != 4*time.Second || runCount != 1 || nextCalls.calls.Load() != 1 {
			status := 0
			if result != nil && result.response != nil {
				status = result.response.StatusCode
			}
			t.Fatalf("status=%d result=%v err=%v elapsed=%s runs=%d copies=%d, want the first copy's answer after one copy",
				status, result, err, time.Since(began), runCount, nextCalls.calls.Load())
		}
	})
}

// When the silent route answers the keyed POST after its copy went out, its
// answer wins and the copy is canceled and joined before the call returns.
func TestSilentRouteKeyedPostAnswerAfterTheHeadStartCancelsTheCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		nextCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 3*silentRouteTestHeadStart/2, "preferred route")
		})
		addGetHedgeTestRoute(strategy, true, 1, nextCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		}))
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || result == nil || string(result.bodyBytes) != "preferred route" || time.Since(began) != 3*silentRouteTestHeadStart/2 ||
			nextCalls.calls.Load() != 1 || nextCalls.active.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s copy calls=%d copy still running=%d",
				result, err, time.Since(began), nextCalls.calls.Load(), nextCalls.active.Load())
		}
	})
}

// The serial path's copies go out one route at a time too: a copy that fails
// while the POST on the silent route is out gives way to the next route.
func TestSilentRouteKeyedPostCopiesOneRouteAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		server := newSilentRouteTestServer()
		var all, most atomic.Int32
		preferredCalls := newSilentRouteTestCalls(&all, &most)
		preferred := addGetHedgeTestRoute(strategy, true, 0, preferredCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			server.post(request, func() {})
			return silentRouteTestLost(request)
		}))
		routeCalls := []*silentRouteTestCalls{}
		for route := 1; route <= 3; route += 1 {
			calls := newSilentRouteTestCalls(&all, &most)
			routeCalls = append(routeCalls, calls)
			addGetHedgeTestRoute(strategy, true, route, calls.roundTrip(func(request *http.Request) (*http.Response, error) {
				if route < 3 {
					// refused a moment after it goes out
					select {
					case <-time.After(silentRouteTestRefusal):
						return nil, errors.New("synthetic refused route")
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				}
				getHedgeTestWritten(request)
				statusCode, body := server.post(request, func() {})
				return silentRouteTestResponse(request, statusCode, body), nil
			}))
		}
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		runCount, _ := server.counts()
		if err != nil || result == nil || string(result.bodyBytes) != "run 1" ||
			time.Since(began) != silentRouteTestHeadStart+2*silentRouteTestRefusal || runCount != 1 {
			t.Fatalf("result=%v err=%v elapsed=%s runs=%d", result, err, time.Since(began), runCount)
		}
		for i, calls := range routeCalls {
			if calls.calls.Load() != 1 {
				t.Fatalf("route %d was sent the POST %d times", i+1, calls.calls.Load())
			}
		}
		if most.Load() != 2 || preferredCalls.active.Load() != 0 {
			t.Fatalf("the POST was out on %d routes at once, want 2; preferred still running=%d", most.Load(), preferredCalls.active.Load())
		}
	})
}

// Two routes over a strategy of the test: the alt h3 route first, delivered
// and dialing the alt api on the in-memory network, and another delivered
// route that answers at once. Returns the strategy and the other route's
// calls.
func newSilentRouteAltTestStrategy(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority, handler http.Handler) (*ClientStrategy, *silentRouteTestCalls) {
	t.Helper()
	newAltFailureApi(t, network, authority, handler)
	altClient := newAltFailureClient(t, network, authority)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), false)
	otherCalls := newSilentRouteTestCalls(nil, nil)
	otherClient := &http.Client{Transport: serialTestRoundTripper(otherCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
		return silentRouteTestResponse(request, http.StatusOK, "other answer"), nil
	}))}
	for priority, client := range []*http.Client{altClient, otherClient} {
		strategy.dialers[&clientDialer{
			minimumWeight:   1,
			priority:        priority,
			settings:        strategy.settings,
			successCount:    1,
			lastSuccessTime: time.Now(),
			httpClient:      client,
		}] = true
	}
	return strategy, otherCalls
}

// A GET of the alt api's path.
func silentRouteAltTestGet(t *testing.T, path string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+altFailureApiHost+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// An alt route stamps nothing, so its connection counts as silent while it
// holds one; through the head start, the packets it processes show the path.
// A GET written to an alt connection whose path went dark, which nothing
// reaches from the platform, is answered through one copy on the next route
// once the head start passes. Before, a written alt GET waited out its
// deadline: alt has no health check, and the request restarts its idle timer.
func TestSilentRouteAltConnectionGoneDarkIsCopied(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		strategy, otherCalls := newSilentRouteAltTestStrategy(t, network, authority, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "alt answer")
		}))
		// the first GET makes the alt connection, and alt answers it
		result, err := strategy.HttpParallel(silentRouteAltTestGet(t, "/first"))
		if err != nil || result == nil || string(result.bodyBytes) != "alt answer" || otherCalls.calls.Load() != 0 {
			t.Fatalf("first GET result=%v err=%v other calls=%d", result, err, otherCalls.calls.Load())
		}
		// nothing from the platform arrives any more, once what it sent
		// before has
		network.setRule(func(packet h3FakePacket) bool { return !packet.fromPlatform })
		time.Sleep(time.Second)
		synctest.Wait()

		began := time.Now()
		result, err = strategy.HttpParallel(silentRouteAltTestGet(t, "/second"))
		if err != nil || result == nil || string(result.bodyBytes) != "other answer" ||
			time.Since(began) != silentRouteTestHeadStart || otherCalls.calls.Load() != 1 {
			t.Fatalf("the GET on the dark alt connection: result=%v err=%v elapsed=%s other calls=%d, want the copy's answer at the head start",
				result, err, time.Since(began), otherCalls.calls.Load())
		}
	})
}

// A slow GET on a live alt connection is sent no copy: the acknowledgment of
// the request arrives within the head start, which shows the path delivers.
func TestSilentRouteAltLiveConnectionIsNotCopied(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		answer := make(chan struct{})
		release := sync.OnceFunc(func() { close(answer) })
		defer release()
		strategy, otherCalls := newSilentRouteAltTestStrategy(t, network, authority, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				select {
				case <-answer:
				case <-r.Context().Done():
					return
				}
			}
			io.WriteString(w, "alt answer")
		}))
		result, err := strategy.HttpParallel(silentRouteAltTestGet(t, "/first"))
		if err != nil || result == nil || string(result.bodyBytes) != "alt answer" {
			t.Fatalf("first GET result=%v err=%v", result, err)
		}

		type outcome struct {
			result *httpResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := strategy.HttpParallel(silentRouteAltTestGet(t, "/slow"))
			done <- outcome{result: result, err: err}
		}()
		var end outcome
		select {
		case end = <-done:
			// the GET left the alt route before its answer
		case <-time.After(3 * silentRouteTestHeadStart):
			release()
			end = <-done
		}
		if end.err != nil || end.result == nil || string(end.result.bodyBytes) != "alt answer" || otherCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v other calls=%d, want the live alt connection's slow answer alone",
				end.result, end.err, otherCalls.calls.Load())
		}
	})
}

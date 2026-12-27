package connect

// Which answer the silent-route hedge (net_http_silent_route.go) takes when
// the preferred attempt and its copy both come back, and what it gives back
// for the others: the attempts' leases, their routes' scores, and the auth
// observation's phase. On the bubble's clock and the fake routes of
// net_http_silent_route_hedge_test.go.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A deduplicating server's 409s (the server's router/idempotency.go): to a
// copy that arrives while another copy of its key runs, and its final ones,
// to a key whose answer was too large to keep and to one whose holder ended
// without an answer. And a handler's own final 409.
const (
	silentRouteTestInProgressBody     = `{"error":"A request with this idempotency key is in progress. Retry shortly with the same key.","code":"idempotency_in_progress"}` + "\n"
	silentRouteTestNotRetainedBody    = `{"error":"The request with this idempotency key ran, and its answer was too large to keep.","code":"idempotency_answer_not_retained"}` + "\n"
	silentRouteTestOutcomeUnknownBody = `{"error":"A request with this idempotency key ended without an answer, and may have completed. Check before trying again with a new key.","code":"idempotency_outcome_unknown"}` + "\n"
	silentRouteTestConflictBody       = `{"error":"network name not available"}`
)

// Answers the status after the delay, or ends with the request.
func silentRouteTestStatusAfter(request *http.Request, delay time.Duration, statusCode int, body string) (*http.Response, error) {
	select {
	case <-time.After(delay):
		return silentRouteTestResponse(request, statusCode, body), nil
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
}

// Fails after the delay, as a socket the health check closes, or ends with
// the request.
func silentRouteTestFailAfter(request *http.Request, delay time.Duration) (*http.Response, error) {
	select {
	case <-time.After(delay):
		return nil, errors.New("synthetic connection reset")
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
}

// The result's status, 0 for none.
func silentRouteTestStatus(result *httpResult) int {
	if result == nil || result.response == nil {
		return 0
	}
	return result.response.StatusCode
}

// The leases the pool has out, 0 for no pool.
func silentRouteTestActiveCount(pool *clientHttpPool) int {
	if pool == nil {
		return 0
	}
	pool.stateLock.Lock()
	defer pool.stateLock.Unlock()
	return pool.activeCount
}

// The route failures the dialer recorded.
func silentRouteTestErrorCount(dialer *clientDialer) uint64 {
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	return dialer.errorCount
}

// A live but slow preferred route answers the keyed POST with a final 409
// 200 ms after the head start, while its copy waits unwritten for a dial
// that hangs. The preferred attempt's own answer wins as it comes. Before, a
// 409 waited for the copy to end, here its share of the deadline, 5.7 s.
func TestSilentRoutePreferredConflictIsNotHeldForAnUnwrittenCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		copyCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestStatusAfter(request, 1200*time.Millisecond, http.StatusConflict, silentRouteTestConflictBody)
		})
		addGetHedgeTestRoute(strategy, true, 1, copyCalls.roundTrip(silentRouteTestLost))
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		elapsed := time.Since(began)
		if err != nil || silentRouteTestStatus(result) != http.StatusConflict || elapsed != 1200*time.Millisecond ||
			copyCalls.calls.Load() != 1 || copyCalls.active.Load() != 0 {
			t.Fatalf("status=%d err=%v elapsed=%s copies=%d copy still running=%d, want the 409 at 1.2s and the copy joined",
				silentRouteTestStatus(result), err, elapsed, copyCalls.calls.Load(), copyCalls.active.Load())
		}
	})
}

// As TestSilentRoutePreferredConflictIsNotHeldForAnUnwrittenCopy, but the
// copy was written into a dark pooled socket of its route, which has no share
// of the deadline left to end it. Before, the 409 waited for the request's
// deadline, 15 s.
func TestSilentRoutePreferredConflictIsNotHeldForAWrittenCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		copyCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestStatusAfter(request, 1200*time.Millisecond, http.StatusConflict, silentRouteTestConflictBody)
		})
		addGetHedgeTestRoute(strategy, true, 1, copyCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		}))
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		elapsed := time.Since(began)
		if err != nil || silentRouteTestStatus(result) != http.StatusConflict || elapsed != 1200*time.Millisecond ||
			copyCalls.calls.Load() != 1 || copyCalls.active.Load() != 0 {
			t.Fatalf("status=%d err=%v elapsed=%s copies=%d copy still running=%d, want the 409 at 1.2s and the copy joined",
				silentRouteTestStatus(result), err, elapsed, copyCalls.calls.Load(), copyCalls.active.Load())
		}
	})
}

// A copy's final 409 is the answer, kept and returned as it comes while the
// preferred attempt waits on a dark socket, which is canceled and joined: a
// handler's own conflict, and the server's final idempotency codes, which an
// operation's client takes as its end. Before, any 409 of a copy beside the
// preferred attempt was thrown away, and the request waited for the dark
// socket.
func TestSilentRouteConflictOfACopyIsTheAnswer(t *testing.T) {
	for _, body := range []string{silentRouteTestConflictBody, silentRouteTestNotRetainedBody, silentRouteTestOutcomeUnknownBody} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
			preferredCalls := newSilentRouteTestCalls(nil, nil)
			preferred := addGetHedgeTestRoute(strategy, true, 0, preferredCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
				getHedgeTestWritten(request)
				return silentRouteTestLost(request)
			}))
			addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
				getHedgeTestWritten(request)
				return silentRouteTestResponse(request, http.StatusConflict, body), nil
			})
			silentRouteTestSilentSocket(preferred)

			request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
			began := time.Now()
			result, err := strategy.HttpSerial(request, hello)
			elapsed := time.Since(began)
			if err != nil || silentRouteTestStatus(result) != http.StatusConflict || string(result.bodyBytes) != body ||
				elapsed != silentRouteTestHeadStart || preferredCalls.active.Load() != 0 {
				t.Fatalf("%q: status=%d err=%v elapsed=%s preferred still running=%d, want the copy's 409 at the head start",
					body, silentRouteTestStatus(result), err, elapsed, preferredCalls.active.Load())
			}
		})
	}
}

// The server's in-progress answer to a copy is the answer once no other
// attempt is out: the preferred attempt failed at 1.5 s, and the copy is
// answered in progress at 2 s. The caller's operation then retries with the
// same key. The hellos hang, so nothing else answers.
func TestSilentRouteKeyedPostLoneInProgressAnswerIsTheAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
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
			return silentRouteTestStatusAfter(request, time.Second, http.StatusConflict, silentRouteTestInProgressBody)
		})
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || silentRouteTestStatus(result) != http.StatusConflict || string(result.bodyBytes) != silentRouteTestInProgressBody ||
			time.Since(began) != 2*time.Second {
			t.Fatalf("status=%d err=%v elapsed=%s, want the copy's in-progress answer at 2s",
				silentRouteTestStatus(result), err, time.Since(began))
		}
	})
}

// After a copy is answered in progress, which shows the server holds the
// key for the preferred attempt, no further copy goes out: three routes, the
// copy on the first is answered in progress at once, and the preferred
// attempt answers at 4 s.
func TestSilentRouteKeyedPostSendsNoFurtherCopyAfterAnInProgressAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		secondCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 4*time.Second, "preferred")
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusConflict, silentRouteTestInProgressBody), nil
		})
		addGetHedgeTestRoute(strategy, true, 2, secondCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusOK, "second copy"), nil
		}))
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || result == nil || string(result.bodyBytes) != "preferred" || time.Since(began) != 4*time.Second ||
			secondCalls.calls.Load() != 0 {
			t.Fatalf("result=%v err=%v elapsed=%s second route calls=%d, want the preferred answer at 4s and no second copy",
				result, err, time.Since(began), secondCalls.calls.Load())
		}
	})
}

// The auth observation records the phase of the attempt that answered, not
// of the copy that began after it: the preferred attempt is written and
// answers at 1.5 s, and the copy, sent at the head start, waits unwritten.
// Before, the copy's progress replaced the answering attempt's, and the call
// was recorded as never written.
func TestSilentRouteAuthObservationRecordsTheAnsweringAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observations := &AuthNetworkClientObservations{}
		base := WithAuthNetworkClientObservations(context.Background(), observations)
		observed, observation := beginAuthRequestObservation(base, base)
		ctx, cancel := context.WithCancel(observed)
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		copyCalls := newSilentRouteTestCalls(nil, nil)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 3*time.Second/2, "{}")
		})
		addGetHedgeTestRoute(strategy, true, 1, copyCalls.roundTrip(silentRouteTestLost))
		silentRouteTestSilentSocket(preferred)

		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		result, err := strategy.HttpSerial(request, hello)
		observation.finish(nil, err)
		recorded := ""
		for _, cell := range observations.Snapshot() {
			if 0 < cell.Count {
				recorded += cell.Phase + "/" + cell.Result + " "
			}
		}
		if err != nil || result == nil || copyCalls.calls.Load() != 1 || recorded != "body_read/ok " {
			t.Fatalf("result=%v err=%v copies=%d recorded %q, want body_read/ok", result, err, copyCalls.calls.Load(), recorded)
		}
	})
}

// Every lease is given back when the copy wins and the preferred attempt,
// still out, is canceled and joined.
func TestSilentRouteKeyedPostLeasesBalanceWhenTheCopyWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestLost(request)
		})
		next := addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestResponse(request, http.StatusOK, "next"), nil
		})
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		result, err := strategy.HttpSerial(request, hello)
		synctest.Wait()
		if err != nil || result == nil || string(result.bodyBytes) != "next" {
			t.Fatalf("result=%v err=%v", result, err)
		}
		if silentRouteTestActiveCount(preferred.httpPool) != 0 || silentRouteTestActiveCount(next.httpPool) != 0 {
			t.Fatalf("leases out: preferred=%d next=%d", silentRouteTestActiveCount(preferred.httpPool), silentRouteTestActiveCount(next.httpPool))
		}
	})
}

// Every lease is given back when the preferred attempt fails beside the copy
// and the copy then wins.
func TestSilentRouteKeyedPostLeasesBalanceWhenThePreferredAttemptFailedFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestFailAfter(request, 3*time.Second/2)
		})
		next := addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, time.Second, "next")
		})
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		result, err := strategy.HttpSerial(request, hello)
		synctest.Wait()
		if err != nil || result == nil || string(result.bodyBytes) != "next" {
			t.Fatalf("result=%v err=%v", result, err)
		}
		if silentRouteTestActiveCount(preferred.httpPool) != 0 || silentRouteTestActiveCount(next.httpPool) != 0 {
			t.Fatalf("leases out: preferred=%d next=%d", silentRouteTestActiveCount(preferred.httpPool), silentRouteTestActiveCount(next.httpPool))
		}
	})
}

// A copy whose private share of the deadline runs out before it is written
// is a route failure, as in the serial loop.
func TestSilentRouteKeyedPostCopyThatRanOutItsShareIsARouteFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 7*time.Second, "preferred")
		})
		next := addGetHedgeTestRoute(strategy, true, 1, silentRouteTestLost)
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || result == nil || string(result.bodyBytes) != "preferred" || silentRouteTestErrorCount(next) != 1 {
			t.Fatalf("result=%v err=%v copy route failures=%d, want 1", result, err, silentRouteTestErrorCount(next))
		}
	})
}

// The preferred attempt whose private share runs out unwritten before the
// copy wins is a route failure, as in the serial loop.
func TestSilentRouteKeyedPostPreferredAttemptThatRanOutItsShareIsARouteFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		preferred := addGetHedgeTestRoute(strategy, true, 0, silentRouteTestLost)
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestAnswerAfter(request, 9*time.Second/2, "next")
		})
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || result == nil || string(result.bodyBytes) != "next" || silentRouteTestErrorCount(preferred) != 1 {
			t.Fatalf("result=%v err=%v preferred route failures=%d, want 1", result, err, silentRouteTestErrorCount(preferred))
		}
	})
}

// A deduplicating server, as the api's record runs a keyed POST (the server's
// router/idempotency.go): a recorded key is answered with its answer; a key
// that another request holds is waited on for the pending wait (2 s), then
// answered 409 idempotency_in_progress with Retry-After 1; else the request
// claims the key, and its handler runs for `run` apart from the client's
// round trip. A handler whose client cancels gives the key back unanswered
// when `cancelable`, and runs on when not.
type silentRouteTestHoldingServer struct {
	stateLock  sync.Mutex
	cancelable bool
	holder     bool
	answer     string
	changed    chan struct{}
	runCount   int
	cutCount   int
}

// A server that holds no key yet.
func newSilentRouteTestHoldingServer(cancelable bool) *silentRouteTestHoldingServer {
	return &silentRouteTestHoldingServer{cancelable: cancelable, changed: make(chan struct{})}
}

func (self *silentRouteTestHoldingServer) changeWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

// Receives one copy of the keyed POST.
func (self *silentRouteTestHoldingServer) post(request *http.Request, run time.Duration) (*http.Response, error) {
	waitEnd := time.Now().Add(2 * time.Second)
	for {
		self.stateLock.Lock()
		if self.answer != "" {
			answer := self.answer
			self.stateLock.Unlock()
			return silentRouteTestResponse(request, http.StatusOK, answer), nil
		}
		if !self.holder {
			break
		}
		changed := self.changed
		self.stateLock.Unlock()
		select {
		case <-changed:
		case <-time.After(time.Until(waitEnd)):
			response := silentRouteTestResponse(request, http.StatusConflict, silentRouteTestInProgressBody)
			response.Header.Set("Retry-After", "1")
			return response, nil
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	}
	self.holder = true
	self.runCount += 1
	runNumber := self.runCount
	self.stateLock.Unlock()
	handlerDone := make(chan string, 1)
	go func() {
		cut := request.Context().Done()
		if !self.cancelable {
			cut = nil
		}
		select {
		case <-time.After(run):
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.answer = fmt.Sprintf(`{"run":%d}`, runNumber)
			self.holder = false
			self.changeWithLock()
			handlerDone <- self.answer
		case <-cut:
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.holder = false
			self.cutCount += 1
			self.changeWithLock()
			handlerDone <- ""
		}
	}()
	select {
	case answer := <-handlerDone:
		if answer == "" || request.Context().Err() != nil {
			return nil, request.Context().Err()
		}
		return silentRouteTestResponse(request, http.StatusOK, answer), nil
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
}

// How many handlers ran, and how many a client's cancel cut short.
func (self *silentRouteTestHoldingServer) counts() (runCount int, cutCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.runCount, self.cutCount
}

// Two routes to the server: the preferred route's first request reaches it
// `late` after it is written (its dark path came back, and a retransmission
// delivers it), and every other request at once.
func silentRouteTestLateRoutes(strategy *ClientStrategy, server *silentRouteTestHoldingServer, late time.Duration, run time.Duration) (preferred *clientDialer, next *clientDialer) {
	var stateLock sync.Mutex
	first := true
	preferred = addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
		getHedgeTestWritten(request)
		delay := func() time.Duration {
			stateLock.Lock()
			defer stateLock.Unlock()
			if first {
				first = false
				return late
			}
			return 0
		}()
		select {
		case <-time.After(delay):
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		return server.post(request, run)
	})
	next = addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
		getHedgeTestWritten(request)
		return server.post(request, run)
	})
	return preferred, next
}

// The preferred attempt's request reaches the server 1.5 s after it is
// written, after the copy, sent at the head start, claimed the key and began
// its 3 s handler. The server holds the preferred attempt's request for its
// pending wait and answers it in progress at 3.5 s, while the copy is
// answered at 4 s. That in-progress answer is no answer while the copy is
// out: the copy's answer is the result, from one run, the copy is not
// canceled, and its win holds the route off for nothing. Before, the
// preferred attempt's in-progress answer won at 3.5 s, and canceling the copy
// cut the server's run short.
func TestSilentRoutePreferredInProgressWhileTheCopyRunsIsNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		server := newSilentRouteTestHoldingServer(true)
		preferred, _ := silentRouteTestLateRoutes(strategy, server, 3*time.Second/2, 3*time.Second)
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		elapsed := time.Since(began)
		synctest.Wait()
		runCount, cutCount := server.counts()
		if err != nil || silentRouteTestStatus(result) != http.StatusOK || string(result.bodyBytes) != `{"run":1}` ||
			elapsed != 4*time.Second || runCount != 1 || cutCount != 0 || silentRouteTestHeldFor(preferred) != 0 {
			t.Fatalf("status=%d err=%v elapsed=%s runs=%d runs cut=%d held off for %s, want the copy's answer at 4s from one run",
				silentRouteTestStatus(result), err, elapsed, runCount, cutCount, silentRouteTestHeldFor(preferred))
		}
	})
}

// The preferred attempt's in-progress answer, held while its copy is out,
// is the result when the copy then gets no answer: the preferred attempt is
// answered in progress at 1.5 s, and the copy, sent at the head start, is
// refused at 2 s.
func TestSilentRoutePreferredInProgressStandsWhenTheCopyGetsNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestStatusAfter(request, 3*time.Second/2, http.StatusConflict, silentRouteTestInProgressBody)
		})
		addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return silentRouteTestFailAfter(request, time.Second)
		})
		silentRouteTestSilentSocket(preferred)
		request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
		began := time.Now()
		result, err := strategy.HttpSerial(request, hello)
		if err != nil || silentRouteTestStatus(result) != http.StatusConflict || string(result.bodyBytes) != silentRouteTestInProgressBody ||
			time.Since(began) != 2*time.Second {
			t.Fatalf("status=%d err=%v elapsed=%s, want the preferred attempt's in-progress answer once the copy failed at 2s",
				silentRouteTestStatus(result), err, time.Since(began))
		}
	})
}

// A copy that gets no answer gives its pool's lease back as it ends, whether
// it was answered in progress or refused, while the preferred attempt runs on
// to its answer at 4 s.
func TestSilentRouteKeyedPostLeasesBalanceWhenTheCopyGetsNoAnswer(t *testing.T) {
	for _, inProgress := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
			preferred := addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
				getHedgeTestWritten(request)
				return silentRouteTestAnswerAfter(request, 4*time.Second, "preferred")
			})
			next := addGetHedgeTestRoute(strategy, true, 1, func(request *http.Request) (*http.Response, error) {
				getHedgeTestWritten(request)
				if inProgress {
					return silentRouteTestResponse(request, http.StatusConflict, silentRouteTestInProgressBody), nil
				}
				return nil, errors.New("synthetic refused route")
			})
			silentRouteTestSilentSocket(preferred)
			request, hello := silentRouteTestPost(t, ctx, "X-UR-Idempotency-Key")
			result, err := strategy.HttpSerial(request, hello)
			synctest.Wait()
			if err != nil || result == nil || string(result.bodyBytes) != "preferred" ||
				silentRouteTestActiveCount(preferred.httpPool) != 0 || silentRouteTestActiveCount(next.httpPool) != 0 {
				t.Fatalf("in progress=%t: result=%v err=%v leases out: preferred=%d copy=%d", inProgress, result, err,
					silentRouteTestActiveCount(preferred.httpPool), silentRouteTestActiveCount(next.httpPool))
			}
		})
	}
}

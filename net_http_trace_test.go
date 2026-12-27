package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The client trace of a request whose dial makes a request of its own: the
// nested request, a DoH lookup, reports nothing to it (net_http_trace.go).

// A DoH lookup under the context, which the server answers at once and which
// reports its progress to the trace of its request as net/http's transports
// do. Returns the route it captured.
func traceTestDohLookup(ctx context.Context, captureRoute bool) (*DohRoute, error) {
	client := &dohClient{
		captureRoute:         captureRoute,
		responseMaxByteCount: DefaultDohSettings().ResponseMaxByteCount,
		httpClient: &http.Client{Transport: dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if trace := httptrace.ContextClientTrace(request.Context()); trace != nil {
				if trace.GotConn != nil {
					trace.GotConn(httptrace.GotConnInfo{Conn: &dohRouteConn{
						local:  &net.TCPAddr{IP: net.ParseIP("198.51.100.20"), Port: 50000},
						remote: &net.TCPAddr{IP: net.ParseIP("192.0.2.53"), Port: 443},
					}})
				}
				if trace.WroteHeaders != nil {
					trace.WroteHeaders()
				}
				if trace.WroteRequest != nil {
					trace.WroteRequest(httptrace.WroteRequestInfo{})
				}
				if trace.GotFirstResponseByte != nil {
					trace.GotFirstResponseByte()
				}
			}
			answer, err := testingDohEmptyAnswer(request)
			if err != nil {
				return nil, err
			}
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(answer)),
				Request:    request,
			}, nil
		})},
	}
	_, route, err := client.queryWireRawDetailedWithRoute(ctx, "https://doh.example/dns-query", dnsmessage.TypeA, "api.space.example")
	return route, err
}

// A dial that resolves its name over DoH and then hears nothing, as on a
// network that answers DoH and drops the dialer's own packets.
func lastResortTestLookupThenBlackhole(ctx context.Context) error {
	if _, err := traceTestDohLookup(ctx, false); err != nil {
		return err
	}
	return lastResortTestBlackhole(ctx)
}

// Only the trace is hidden: the deadline, the cancel and its cause, and every
// other value are the parent's, a context without a trace is itself, and a
// trace set under it traces alone, without the one it hides.
func TestUntracedContextHidesOnlyTheTrace(t *testing.T) {
	type valueKey struct{}
	parent := context.WithValue(context.Background(), valueKey{}, "value")
	if untracedContext(parent) != parent {
		t.Error("a context without a trace was wrapped")
	}
	deadline := time.Now().Add(time.Hour)
	deadlineCtx, deadlineCancel := context.WithDeadline(parent, deadline)
	defer deadlineCancel()
	causeCtx, causeCancel := context.WithCancelCause(deadlineCtx)
	defer causeCancel(nil)
	outerCount := 0
	tracedCtx := httptrace.WithClientTrace(causeCtx, &httptrace.ClientTrace{WroteHeaders: func() { outerCount += 1 }})

	untracedCtx := untracedContext(tracedCtx)
	if httptrace.ContextClientTrace(untracedCtx) != nil {
		t.Error("the trace is visible")
	}
	if untracedCtx.Value(valueKey{}) != "value" {
		t.Error("another value is hidden")
	}
	if untracedDeadline, ok := untracedCtx.Deadline(); !ok || !untracedDeadline.Equal(deadline) {
		t.Errorf("the deadline is %s, want the parent's", untracedDeadline)
	}
	innerCount := 0
	innerCtx := httptrace.WithClientTrace(untracedCtx, &httptrace.ClientTrace{WroteHeaders: func() { innerCount += 1 }})
	httptrace.ContextClientTrace(innerCtx).WroteHeaders()
	if innerCount != 1 || outerCount != 0 {
		t.Errorf("a trace under it fired %d times, and the hidden one %d", innerCount, outerCount)
	}
	cause := errors.New("synthetic cause")
	causeCancel(cause)
	<-innerCtx.Done()
	if !errors.Is(context.Cause(innerCtx), cause) {
		t.Errorf("the cause is %v, want the parent's", context.Cause(innerCtx))
	}
}

// A DoH lookup reports nothing to the trace of the request whose dial makes
// it, with or without a trace of its own, which captures its route.
func TestDohLookupReportsNothingToTheTraceItRunsUnder(t *testing.T) {
	for _, captureRoute := range []bool{false, true} {
		hooks := []string{}
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn:              func(httptrace.GotConnInfo) { hooks = append(hooks, "got conn") },
			WroteHeaders:         func() { hooks = append(hooks, "wrote headers") },
			WroteRequest:         func(httptrace.WroteRequestInfo) { hooks = append(hooks, "wrote request") },
			GotFirstResponseByte: func() { hooks = append(hooks, "got first response byte") },
		})
		route, err := traceTestDohLookup(ctx, captureRoute)
		if err != nil {
			t.Fatal(err)
		}
		if len(hooks) != 0 {
			t.Errorf("capture route %t: the lookup reported %v to its caller's trace", captureRoute, hooks)
		}
		if captureRoute != (route != nil) || route != nil && route.Remote != netip.MustParseAddrPort("192.0.2.53:443") {
			t.Errorf("capture route %t: the lookup's own trace saw route %v", captureRoute, route)
		}
	}
}

// The last resort starts late beside dialers that have only looked up their
// names: none of them has connected. A lookup read as a connection, so whodis
// was not started on a network where DoH answers and only whodis works.
func TestParallelEvalStartsTheLastResortBesideDialsThatOnlyLookedUpTheirNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, dialers, cancel := newLastResortTestStrategy(4, "a", "b", "c")
		defer cancel()
		const handshake = 700 * time.Millisecond
		testEval := newLastResortTestEval()
		testEval.set(map[string]lastResortTestBehavior{
			"a":                lastResortTestLookupThenBlackhole,
			"b":                lastResortTestLookupThenBlackhole,
			"c":                lastResortTestBlackhole,
			lastResortTestName: lastResortTestWhodis(handshake, true),
		})
		start := time.Now()
		result := strategy.parallelEval(context.Background(), false, testEval.eval)
		took := time.Since(start)
		if result == nil || result.dialer != dialers[lastResortTestName] || took != strategy.settings.AltWhodisLateStart+handshake {
			t.Fatalf("winner=%v after %s, want the last resort after %s", result, took, strategy.settings.AltWhodisLateStart+handshake)
		}
	})
}

// A last resort that has only looked up its name when another dialer wins has
// not connected: having heard nothing from alt for the stall timeout, it ends
// with the race instead of at the request's deadline.
func TestParallelEvalEndsASilentLastResortThatOnlyLookedUpItsName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, dialers, cancel := newLastResortTestStrategy(4, "a", "b")
		defer cancel()
		winAfter := strategy.settings.AltWhodisLateStart + strategy.settings.AltWhodisRaceStallTimeout + 100*time.Millisecond
		testEval := newLastResortTestEval()
		testEval.set(map[string]lastResortTestBehavior{
			"a": lastResortTestBlackhole,
			"b": func(ctx context.Context) error {
				select {
				case <-time.After(winAfter):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			lastResortTestName: lastResortTestLookupThenBlackhole,
		})
		start := time.Now()
		if result := strategy.parallelEval(context.Background(), false, testEval.eval); result == nil || result.dialer != dialers["b"] {
			t.Fatalf("winner=%v", result)
		}
		synctest.Wait()
		dials := testEval.dialsOf(lastResortTestName)
		if len(dials) != 1 || dials[0].err == nil || dials[0].endTime.Sub(start) != winAfter {
			t.Fatalf("the silent last resort's dials=%v, want one that ended with the race", dials)
		}
	})
}

// A preferred route's attempt keeps its share of the request's deadline
// through its dial's lookup, and gives the share up for the request it writes.
func TestPreferredHttpAttemptKeepsItsShareThroughALookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 10 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		attemptCtx, attemptCancel := preferredHttpAttemptContext(ctx, 1)
		defer attemptCancel()
		if _, err := traceTestDohLookup(attemptCtx, false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(timeout / 2)
		synctest.Wait()
		if attemptCtx.Err() == nil {
			t.Error("the lookup of a preferred attempt's dial ended the bound of the dial")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		const timeout = 10 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		attemptCtx, attemptCancel := preferredHttpAttemptContext(ctx, 1)
		defer attemptCancel()
		httptrace.ContextClientTrace(attemptCtx).WroteRequest(httptrace.WroteRequestInfo{})
		time.Sleep(timeout / 2)
		synctest.Wait()
		if attemptCtx.Err() != nil {
			t.Error("a preferred attempt that wrote its request was bounded")
		}
	})
}

// The GET hedge opens the other routes after its head start when the preferred
// route has only looked up its name: that is not a request it wrote.
func TestHttpGetHedgeOpensTheOthersBesideADialThatOnlyLookedUpItsName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientStrategySettings()
		strategy := newGetHedgeTestStrategy(ctx, settings)
		addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			if err := lastResortTestLookupThenBlackhole(request.Context()); err != nil {
				return nil, err
			}
			return getHedgeTestResponse(request), nil
		})
		addGetHedgeTestRoute(strategy, false, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			return getHedgeTestResponse(request), nil
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		result, err := strategy.HttpParallel(request)
		if took := time.Since(start); err != nil || result == nil || took != settings.GetPreferredRouteHedgeDelay {
			t.Errorf("result=%v after %s, want the other route's after %s: %v", result, took, settings.GetPreferredRouteHedgeDelay, err)
		}
	})
}

// An auth post whose dial looked its name up has written nothing yet.
func TestAuthPostObservationIgnoresALookup(t *testing.T) {
	observation := &authRequestObservation{}
	ctx := context.WithValue(t.Context(), authRequestContextKey{}, observation)
	postCtx, progress := traceAuthPostAttempt(ctx)
	if _, err := traceTestDohLookup(postCtx, false); err != nil {
		t.Fatal(err)
	}
	if phase := progress.phase.Load(); phase != int32(authPreWrite) {
		t.Errorf("a lookup moved the post to phase %d", phase)
	}
	httptrace.ContextClientTrace(postCtx).WroteRequest(httptrace.WroteRequestInfo{})
	if phase := progress.phase.Load(); phase != int32(authResponseWait) {
		t.Errorf("the post's own write left it in phase %d", phase)
	}
}

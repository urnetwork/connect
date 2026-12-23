package connect

// The rate limit of a credential (net_http_rate_limit.go) at its entry points,
// HttpPostWithStrategyRaw and HttpGetWithStrategyRaw, against a local server
// that refuses with 429 and Retry-After. Every wait runs on a clock the test
// moves by hand, which records each wait the limit asks for: the waits are
// asserted, never slept. A request that reaches the server while the test
// expects a wait fails the test at once.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

// A clock the test moves by hand. Each wait the limit asks for goes to waits,
// and its timer fires once the clock reaches its end.
type rateLimitTestClock struct {
	stateLock sync.Mutex
	now       time.Time
	timers    []*rateLimitTestTimer
	waits     chan time.Duration
}

type rateLimitTestTimer struct {
	endTime time.Time
	c       chan time.Time
}

func newRateLimitTestClock() *rateLimitTestClock {
	return &rateLimitTestClock{
		now:   time.Now(),
		waits: make(chan time.Duration, 1024),
	}
}

func (self *rateLimitTestClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *rateLimitTestClock) After(wait time.Duration) <-chan time.Time {
	c := make(chan time.Time, 1)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		timer := &rateLimitTestTimer{endTime: self.now.Add(wait), c: c}
		if timer.endTime.After(self.now) {
			self.timers = append(self.timers, timer)
		} else {
			c <- self.now
		}
	}()
	self.waits <- wait
	return c
}

// Moves the clock by d and fires the timers it reaches.
func (self *rateLimitTestClock) Advance(d time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(d)
	pendingTimers := []*rateLimitTestTimer{}
	for _, timer := range self.timers {
		if timer.endTime.After(self.now) {
			pendingTimers = append(pendingTimers, timer)
		} else {
			timer.c <- self.now
		}
	}
	self.timers = pendingTimers
}

// A local api that answers each request from its script, by its count. The
// strategy's hello probes are answered and not counted.
type rateLimitTestServer struct {
	server *httptest.Server
	// each counted request's method and path
	requests  chan string
	stateLock sync.Mutex
	count     int
	// answers the count-th counted request (from 1)
	answer func(count int, w http.ResponseWriter)
}

func newRateLimitTestServer(t *testing.T, answer func(count int, w http.ResponseWriter)) *rateLimitTestServer {
	t.Helper()
	server := &rateLimitTestServer{
		requests: make(chan string, 1024),
		answer:   answer,
	}
	server.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hello" {
			w.WriteHeader(http.StatusOK)
			return
		}
		count := func() int {
			server.stateLock.Lock()
			defer server.stateLock.Unlock()
			server.count += 1
			return server.count
		}()
		server.requests <- r.Method + " " + r.URL.Path
		server.answer(count, w)
	}))
	t.Cleanup(server.server.Close)
	return server
}

func (self *rateLimitTestServer) requestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.count
}

// Answers 429 with a Retry-After of retryAfterSeconds.
func rateLimitTestRefuse(w http.ResponseWriter, retryAfterSeconds int) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
	http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
}

// A single-dialer strategy, so each request is one hit, on the test's clock.
func newRateLimitTestStrategy(t *testing.T, clock *rateLimitTestClock, rateLimitSettings *HttpRateLimitSettings) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.EnableNormal = true
	settings.EnableResilient = false
	settings.RequestTimeout = 10 * time.Second
	if rateLimitSettings != nil {
		settings.HttpRateLimitSettings = rateLimitSettings
	}
	settings.HttpRateLimitSettings.Now = clock.Now
	settings.HttpRateLimitSettings.After = clock.After
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)
	return strategy
}

// A credential no other test sends, since the limits are the process's.
func rateLimitTestJwt(t *testing.T, name string) string {
	return fmt.Sprintf("synthetic-%s-%s-%s", t.Name(), name, NewId())
}

// The next wait the limit asks of the clock. Fails when a request reaches the
// server first: it was sent without its wait.
func (self *rateLimitTestClock) nextWait(t *testing.T, server *rateLimitTestServer) time.Duration {
	t.Helper()
	select {
	case wait := <-self.waits:
		return wait
	case request := <-server.requests:
		t.Fatalf("%s reached the server without waiting for its turn", request)
	case <-time.After(10 * time.Second):
		t.Fatalf("no wait was asked for")
	}
	return 0
}

// The next counted request at the server.
func (self *rateLimitTestServer) nextRequest(t *testing.T) string {
	t.Helper()
	select {
	case request := <-self.requests:
		return request
	case <-time.After(10 * time.Second):
		t.Fatalf("no request reached the server")
	}
	return ""
}

type rateLimitTestResult struct {
	body []byte
	err  error
}

func rateLimitTestPost(ctx context.Context, strategy *ClientStrategy, requestUrl string, byJwt string) chan rateLimitTestResult {
	result := make(chan rateLimitTestResult, 1)
	go func() {
		body, err := HttpPostWithStrategyRaw(ctx, strategy, requestUrl, []byte("{}"), byJwt)
		result <- rateLimitTestResult{body: body, err: err}
	}()
	return result
}

func (self rateLimitTestResult) status() int {
	var statusErr *HttpStatusError
	if errors.As(self.err, &statusErr) {
		return statusErr.StatusCode
	}
	if self.err == nil {
		return http.StatusOK
	}
	return 0
}

func rateLimitTestAwait(t *testing.T, result chan rateLimitTestResult) rateLimitTestResult {
	t.Helper()
	select {
	case r := <-result:
		return r
	case <-time.After(10 * time.Second):
		t.Fatalf("the request did not return")
	}
	return rateLimitTestResult{}
}

// After a 429 with Retry-After, the next request with the credential to the
// route waits at least Retry-After before it is sent, and the refusal carries
// its Retry-After.
func TestHttpRateLimitPostWaitsRetryAfter(t *testing.T) {
	clock := newRateLimitTestClock()
	server := newRateLimitTestServer(t, func(count int, w http.ResponseWriter) {
		if count == 1 {
			rateLimitTestRefuse(w, 7)
			return
		}
		fmt.Fprint(w, "registered")
	})
	strategy := newRateLimitTestStrategy(t, clock, nil)
	byJwt := rateLimitTestJwt(t, "network")
	requestUrl := server.server.URL + "/network/register-client-v1"

	first := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt))
	var statusErr *HttpStatusError
	if !errors.As(first.err, &statusErr) || statusErr.StatusCode != http.StatusTooManyRequests || statusErr.RetryAfter != 7*time.Second {
		t.Fatalf("the refusal is %v, want a 429 that asks for 7s", first.err)
	}
	server.nextRequest(t)

	second := rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)
	wait := clock.nextWait(t, server)
	if wait < 7*time.Second {
		t.Fatalf("the request after a refusal waits %s, less than its Retry-After of 7s", wait)
	}
	// short of the wait, the request is still held
	clock.Advance(wait - time.Millisecond)
	if count := server.requestCount(); count != 1 {
		t.Fatalf("%d requests reached the server before the wait ended", count)
	}
	clock.Advance(time.Millisecond)
	server.nextRequest(t)
	if r := rateLimitTestAwait(t, second); r.err != nil || string(r.body) != "registered" {
		t.Fatalf("the request after the wait = %q, %v", r.body, r.err)
	}

	// the answer ended the limit: the next request goes at once
	if r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)); r.err != nil {
		t.Fatalf("the request after the limit ended = %v", r.err)
	}
	if count := server.requestCount(); count != 3 {
		t.Fatalf("%d requests reached the server, want 3", count)
	}
	if waitCount := len(clock.waits); waitCount != 0 {
		t.Fatalf("%d more waits after the limit ended", waitCount)
	}
}

// Refusals in a row back off: each wait is at least the upper half of a
// nominal wait that doubles from MinBackoff, never less than Retry-After, and
// at most MaxBackoff.
func TestHttpRateLimitConsecutiveRefusalsBackOff(t *testing.T) {
	clock := newRateLimitTestClock()
	server := newRateLimitTestServer(t, func(count int, w http.ResponseWriter) {
		rateLimitTestRefuse(w, 1)
	})
	rateLimitSettings := DefaultHttpRateLimitSettings()
	rateLimitSettings.MinBackoff = 2 * time.Second
	rateLimitSettings.MaxBackoff = 16 * time.Second
	strategy := newRateLimitTestStrategy(t, clock, rateLimitSettings)
	byJwt := rateLimitTestJwt(t, "network")
	requestUrl := server.server.URL + "/network/register-client-v1"

	if r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)); r.status() != http.StatusTooManyRequests {
		t.Fatalf("the first request = %v", r.err)
	}
	server.nextRequest(t)
	waits := []time.Duration{}
	for refusalCount := 1; refusalCount <= 6; refusalCount += 1 {
		result := rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)
		wait := clock.nextWait(t, server)
		nominal := min(rateLimitSettings.MinBackoff<<(refusalCount-1), rateLimitSettings.MaxBackoff)
		if wait < nominal/2 || nominal < wait {
			t.Fatalf("the wait after %d refusals in a row is %s, want [%s, %s]", refusalCount, wait, nominal/2, nominal)
		}
		waits = append(waits, wait)
		clock.Advance(wait)
		server.nextRequest(t)
		if r := rateLimitTestAwait(t, result); r.status() != http.StatusTooManyRequests {
			t.Fatalf("refusal %d = %v", refusalCount+1, r.err)
		}
	}
	// the lower bounds of 1, 2, 4, 8, 8, 8 s: the last waits reach the cap
	if waits[3] < 8*time.Second || waits[5] < 8*time.Second || 16*time.Second < waits[5] {
		t.Fatalf("the waits %v do not back off to the cap", waits)
	}
}

// Requests with one credential to one route share its limit, across
// strategies: after a refusal none is sent until the wait ends, and then they
// go one at a time, Retry-After apart. Another credential, another route and
// a request without a credential are not held.
func TestHttpRateLimitConcurrentCallersShareTheLimit(t *testing.T) {
	clock := newRateLimitTestClock()
	server := newRateLimitTestServer(t, func(count int, w http.ResponseWriter) {
		if count == 1 {
			rateLimitTestRefuse(w, 3)
			return
		}
		fmt.Fprint(w, "ok")
	})
	strategies := []*ClientStrategy{
		newRateLimitTestStrategy(t, clock, nil),
		newRateLimitTestStrategy(t, clock, nil),
	}
	byJwt := rateLimitTestJwt(t, "network")
	requestUrl := server.server.URL + "/network/register-client-v1"

	if r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategies[0], requestUrl, byJwt)); r.status() != http.StatusTooManyRequests {
		t.Fatalf("the first request = %v", r.err)
	}
	server.nextRequest(t)

	callerCount := 6
	results := []chan rateLimitTestResult{}
	for i := 0; i < callerCount; i += 1 {
		results = append(results, rateLimitTestPost(t.Context(), strategies[i%len(strategies)], requestUrl, byJwt))
	}
	for i := 0; i < callerCount; i += 1 {
		if wait := clock.nextWait(t, server); wait < 3*time.Second {
			t.Fatalf("a caller waits %s, less than the Retry-After of 3s", wait)
		}
	}

	// unrelated requests are not held
	for _, unrelated := range []struct {
		requestUrl string
		byJwt      string
	}{
		{requestUrl: requestUrl, byJwt: rateLimitTestJwt(t, "other")},
		{requestUrl: server.server.URL + "/network/clients", byJwt: byJwt},
		{requestUrl: requestUrl, byJwt: ""},
	} {
		if r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategies[0], unrelated.requestUrl, unrelated.byJwt)); r.err != nil {
			t.Fatalf("an unrelated request = %v", r.err)
		}
		server.nextRequest(t)
	}

	// each end of a wait sends one request, and the rest wait 3 s more
	for sentCount := 1; sentCount <= callerCount; sentCount += 1 {
		clock.Advance(3 * time.Second)
		if request := server.nextRequest(t); request != "POST /network/register-client-v1" {
			t.Fatalf("unexpected request %s", request)
		}
		for i := 0; i < callerCount-sentCount; i += 1 {
			if wait := clock.nextWait(t, server); wait != 3*time.Second {
				t.Fatalf("a waiting caller waits %s for the next turn, want 3s", wait)
			}
		}
	}
	for _, result := range results {
		if r := rateLimitTestAwait(t, result); r.err != nil {
			t.Fatalf("a waiting caller = %v", r.err)
		}
	}
	if count := server.requestCount(); count != 1+3+callerCount {
		t.Fatalf("%d requests reached the server, want %d", count, 1+3+callerCount)
	}
}

// A request whose turn comes after its context's deadline, or later than
// MaxWait, is refused at once and not sent. The refusal reads as the 429 it
// carries.
func TestHttpRateLimitTurnPastDeadlineIsNotSent(t *testing.T) {
	clock := newRateLimitTestClock()
	server := newRateLimitTestServer(t, func(count int, w http.ResponseWriter) {
		rateLimitTestRefuse(w, 30)
	})
	rateLimitSettings := DefaultHttpRateLimitSettings()
	rateLimitSettings.MaxWait = 20 * time.Second
	strategy := newRateLimitTestStrategy(t, clock, rateLimitSettings)
	byJwt := rateLimitTestJwt(t, "network")
	requestUrl := server.server.URL + "/network/register-client-v1"

	if r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)); r.status() != http.StatusTooManyRequests {
		t.Fatalf("the first request = %v", r.err)
	}
	server.nextRequest(t)

	// past MaxWait
	r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt))
	var limitedErr *HttpRateLimitedError
	var statusErr *HttpStatusError
	if !errors.As(r.err, &limitedErr) || limitedErr.RetryAfter < 30*time.Second || !errors.As(r.err, &statusErr) || statusErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a request past MaxWait = %v, want a rate limit refusal before it is sent", r.err)
	}
	// past the deadline, within MaxWait
	clock.Advance(15 * time.Second)
	deadlineCtx, cancel := context.WithDeadline(t.Context(), clock.Now().Add(10*time.Second))
	defer cancel()
	if r := rateLimitTestAwait(t, rateLimitTestPost(deadlineCtx, strategy, requestUrl, byJwt)); !errors.As(r.err, &limitedErr) {
		t.Fatalf("a request past its deadline = %v, want a rate limit refusal before it is sent", r.err)
	}
	if count := server.requestCount(); count != 1 {
		t.Fatalf("%d requests reached the server, want 1", count)
	}
}

// A GET shares the limit of its credential and route as a POST does.
func TestHttpRateLimitGetWaitsRetryAfter(t *testing.T) {
	clock := newRateLimitTestClock()
	server := newRateLimitTestServer(t, func(count int, w http.ResponseWriter) {
		if count == 1 {
			rateLimitTestRefuse(w, 5)
			return
		}
		fmt.Fprint(w, "ok")
	})
	strategy := newRateLimitTestStrategy(t, clock, nil)
	byJwt := rateLimitTestJwt(t, "client")
	requestUrl := server.server.URL + "/auth/refresh"

	_, err := HttpGetWithStrategyRaw(t.Context(), strategy, requestUrl, byJwt)
	var statusErr *HttpStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusTooManyRequests || statusErr.RetryAfter != 5*time.Second {
		t.Fatalf("the refusal is %v, want a 429 that asks for 5s", err)
	}
	server.nextRequest(t)

	result := make(chan error, 1)
	go func() {
		_, err := HttpGetWithStrategyRaw(t.Context(), strategy, requestUrl, byJwt)
		result <- err
	}()
	if wait := clock.nextWait(t, server); wait < 5*time.Second {
		t.Fatalf("the get after a refusal waits %s, less than its Retry-After of 5s", wait)
	}
	clock.Advance(5 * time.Second)
	server.nextRequest(t)
	if err := <-result; err != nil {
		t.Fatalf("the get after the wait = %v", err)
	}
}

// A gateway status whose Retry-After asks for longer than the get's quick
// retry is not retried: its answer stands, with its Retry-After.
func TestHttpGetWithStrategyGatewayRetryHonorsRetryAfter(t *testing.T) {
	server := newRateLimitTestServer(t, func(count int, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "120")
		http.Error(w, "maintenance", http.StatusServiceUnavailable)
	})
	ctx := t.Context()
	strategy := newRetryTestStrategy(ctx)
	t.Cleanup(strategy.Close)

	_, err := HttpGetWithStrategyRaw(ctx, strategy, server.server.URL+"/network/clients", "")
	var statusErr *HttpStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusServiceUnavailable || statusErr.RetryAfter != 120*time.Second {
		t.Fatalf("the answer is %v, want the 503 that asks for 120s", err)
	}
	if count := server.requestCount(); count != 1 {
		t.Fatalf("%d requests reached the server, want 1: the retry came sooner than Retry-After", count)
	}
}

// A limit that nobody waits on is forgotten IdleTimeout after its wait ends:
// the next request goes at once, and a refusal of it starts the backoff over
// from MinBackoff.
func TestHttpRateLimitIdleLimitIsForgotten(t *testing.T) {
	clock := newRateLimitTestClock()
	server := newRateLimitTestServer(t, func(count int, w http.ResponseWriter) {
		rateLimitTestRefuse(w, 1)
	})
	rateLimitSettings := DefaultHttpRateLimitSettings()
	rateLimitSettings.MinBackoff = 4 * time.Second
	rateLimitSettings.MaxBackoff = 64 * time.Second
	rateLimitSettings.IdleTimeout = 30 * time.Second
	strategy := newRateLimitTestStrategy(t, clock, rateLimitSettings)
	byJwt := rateLimitTestJwt(t, "network")
	requestUrl := server.server.URL + "/network/register-client-v1"

	// three refusals in a row: the next wait would be at least 8 s
	if r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)); r.status() != http.StatusTooManyRequests {
		t.Fatalf("the first request = %v", r.err)
	}
	server.nextRequest(t)
	for i := 0; i < 2; i += 1 {
		result := rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)
		clock.Advance(clock.nextWait(t, server))
		server.nextRequest(t)
		if r := rateLimitTestAwait(t, result); r.status() != http.StatusTooManyRequests {
			t.Fatalf("refusal %d = %v", i+2, r.err)
		}
	}

	clock.Advance(64*time.Second + rateLimitSettings.IdleTimeout + time.Second)
	if r := rateLimitTestAwait(t, rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)); r.status() != http.StatusTooManyRequests {
		t.Fatalf("the request after the idle time = %v", r.err)
	}
	server.nextRequest(t)
	if waitCount := len(clock.waits); waitCount != 0 {
		t.Fatalf("the request after the idle time waited %d times", waitCount)
	}
	// the refusal started a new run
	result := rateLimitTestPost(t.Context(), strategy, requestUrl, byJwt)
	if wait := clock.nextWait(t, server); wait < 2*time.Second || 4*time.Second < wait {
		t.Fatalf("the wait after a forgotten limit's first refusal is %s, want [2s, 4s]", wait)
	}
	clock.Advance(4 * time.Second)
	server.nextRequest(t)
	rateLimitTestAwait(t, result)
}

// Two calls share a refusal generation. A later answer from that pair can
// extend the delay without charging a second exponential backoff step.
func TestHttpRateLimitLateRefusalSurvivesEarlierAdmission(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	settings.MaxWait = 5 * time.Second
	limits := newHttpRateLimits()
	credential := rateLimitTestJwt(t, "late")
	admit := func(path string) (httpRateLimitTicket, error) {
		return limits.admit(t.Context(), settings, credential, http.MethodPost, &url.URL{Host: "api.example", Path: path})
	}
	first, err := admit("/one")
	if err != nil {
		t.Fatal(err)
	}
	second, err := admit("/one")
	if err != nil {
		t.Fatal(err)
	}
	limits.record(first, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	clock.Advance(time.Second)
	third, err := admit("/one")
	if err != nil {
		t.Fatal(err)
	}
	limits.record(second, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Minute})
	limits.record(third, settings, nil)
	_, err = admit("/one")
	var limited *HttpRateLimitedError
	if !errors.As(err, &limited) || limited.RetryAfter != time.Minute {
		t.Fatalf("stale success cleared delay, got %v", err)
	}
	if count := limits.keyLimits[first.key()].refusalCount; count != 1 {
		t.Fatalf("backoff advanced %d times", count)
	}
	if unrelated, err := admit("/two"); err != nil || unrelated.limited {
		t.Fatalf("another route was limited, %v", err)
	}
	clock.Advance(time.Minute)
	fresh, err := admit("/one")
	if err != nil {
		t.Fatal(err)
	}
	limits.record(fresh, settings, nil)
	if len(limits.keyLimits) != 0 {
		t.Fatal("new admission failed to clear the limit")
	}
}

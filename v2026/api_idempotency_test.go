package connect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// A clock a test moves by hand: a wait advances it at once, so an
// operation's retries and its deadline play out without waiting.
type idempotencyTestClock struct {
	stateLock sync.Mutex
	now       time.Time
}

func newIdempotencyTestClock() *idempotencyTestClock {
	return &idempotencyTestClock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
}

func (self *idempotencyTestClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *idempotencyTestClock) advance(d time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(d)
}

func (self *idempotencyTestClock) After(d time.Duration) <-chan time.Time {
	self.advance(d)
	c := make(chan time.Time, 1)
	c <- self.Now()
	return c
}

func newIdempotencyTestOperation(settings *IdempotentOperationSettings, clock *idempotencyTestClock) *IdempotentOperation {
	return newIdempotentOperation(settings, clock.Now, clock.After)
}

// A transport that answers its requests with the given outcomes in order,
// then with success, and keeps each request's key and the test clock's time
// when it was sent.
type idempotencyTestTransport struct {
	clock    *idempotencyTestClock
	outcomes []error
	// runs as each request arrives, with its number from 1
	onSend func(n int)

	stateLock sync.Mutex
	keys      []string
	sendTimes []time.Time
}

func (self *idempotencyTestTransport) post(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
	key, _ := IdempotencyKeyFromContext(ctx)
	n := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.keys = append(self.keys, key)
		if self.clock != nil {
			self.sendTimes = append(self.sendTimes, self.clock.Now())
		}
		return len(self.keys)
	}()
	if self.onSend != nil {
		self.onSend(n)
	}
	if n <= len(self.outcomes) && self.outcomes[n-1] != nil {
		return nil, self.outcomes[n-1]
	}
	return []byte("{}"), nil
}

func (self *idempotencyTestTransport) sent() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string{}, self.keys...)
}

// An answer the server's record gives itself, with its JSON code.
func idempotencyTestRefusal(status int, code string) *HttpStatusError {
	return &HttpStatusError{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Body:       []byte(fmt.Sprintf(`{"error":"synthetic","code":%q}`, code)),
	}
}

func idempotencyTestStatus(status int) *HttpStatusError {
	return &HttpStatusError{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status))}
}

const idempotencyTestUrl = "https://api.example/network/auth-client"

// Inside one operation, a request whose outcome is unknown (a transport error,
// a copy in progress) is retried by the operation with its key, and the
// answer ends the operation, which then sends nothing more. A user who tries
// again starts a new operation, which carries a new key, even for the same
// request.
func TestIdempotentOperationRetriesWithItsKeyAndAUserRetryGetsANewOne(t *testing.T) {
	ctx := context.Background()
	clock := newIdempotencyTestClock()
	settings := DefaultIdempotentOperationSettings()
	transport := &idempotencyTestTransport{
		clock: clock,
		outcomes: []error{
			errors.New("synthetic transport failure"),
			idempotencyTestRefusal(http.StatusConflict, idempotencyErrorCodeInProgress),
		},
	}
	operation := newIdempotencyTestOperation(settings, clock)
	if _, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), ""); err != nil {
		t.Fatalf("the operation failed: %v", err)
	}
	sent := transport.sent()
	if len(sent) != 3 || sent[0] != operation.Key() || sent[1] != sent[0] || sent[2] != sent[0] {
		t.Fatalf("the operation's requests carried keys %q, want its key %q three times", sent, operation.Key())
	}
	if _, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), ""); !errors.Is(err, ErrIdempotentOperationEnded) || len(transport.sent()) != 3 {
		t.Fatalf("an answered operation was used again: %v, %d requests", err, len(transport.sent()))
	}

	// the user tries again: a new operation
	again := newIdempotencyTestOperation(settings, clock)
	if _, err := again.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), ""); err != nil {
		t.Fatalf("the user's retry failed: %v", err)
	}
	sent = transport.sent()
	if len(sent) != 4 || sent[3] == "" || sent[3] == operation.Key() || sent[3] != again.Key() {
		t.Fatalf("the user's retry carried key %q, want a new key (the first operation's was %q)", sent[3], operation.Key())
	}
}

// An operation whose outcome is still unknown at its deadline has failed: it
// is reported as failed, every request it sent carried its key and left
// before the deadline, and it sends nothing after it, however often it is
// called again.
func TestIdempotentOperationFailsAtItsDeadlineAndIsNotRetriedAfter(t *testing.T) {
	ctx := context.Background()
	clock := newIdempotencyTestClock()
	settings := DefaultIdempotentOperationSettings()
	failure := errors.New("synthetic transport failure")
	transport := &idempotencyTestTransport{
		clock: clock,
		// every request is lost, after 5 seconds on the wire
		onSend: func(n int) { clock.advance(5 * time.Second) },
	}
	for range 100 {
		transport.outcomes = append(transport.outcomes, failure)
	}
	operation := newIdempotencyTestOperation(settings, clock)
	deadline := clock.Now().Add(settings.Timeout)
	_, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), "")
	if !errors.Is(err, ErrIdempotentOperationFailed) || !errors.Is(err, failure) {
		t.Fatalf("an operation whose outcome was unknown at its deadline answered %v", err)
	}
	sent := transport.sent()
	if len(sent) < 2 {
		t.Fatalf("the operation sent %d requests, want retries before its deadline", len(sent))
	}
	for i, key := range sent {
		if key != operation.Key() {
			t.Fatalf("request %d carried key %q, not the operation's %q", i+1, key, operation.Key())
		}
		if sendTime := transport.sendTimes[i]; !sendTime.Before(deadline) {
			t.Fatalf("request %d left at %s, after the deadline %s", i+1, sendTime, deadline)
		}
	}
	// what a timer would do, now and later
	for range 3 {
		clock.advance(time.Minute)
		if _, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), ""); !errors.Is(err, ErrIdempotentOperationFailed) {
			t.Fatalf("a failed operation called again answered %v", err)
		}
	}
	if count := len(transport.sent()); count != len(sent) {
		t.Fatalf("a failed operation sent %d more requests", count-len(sent))
	}
}

// An operation started and not used before its deadline sends nothing.
func TestIdempotentOperationPastItsDeadlineSendsNothing(t *testing.T) {
	clock := newIdempotencyTestClock()
	settings := DefaultIdempotentOperationSettings()
	transport := &idempotencyTestTransport{clock: clock}
	operation := newIdempotencyTestOperation(settings, clock)
	clock.advance(settings.Timeout)
	if _, err := operation.HttpPostRaw(transport.post)(context.Background(), idempotencyTestUrl, []byte(`{}`), ""); !errors.Is(err, ErrIdempotentOperationFailed) || len(transport.sent()) != 0 {
		t.Fatalf("an operation past its deadline answered %v and sent %d requests", err, len(transport.sent()))
	}
}

// Two requests in flight never share a key: a second request of an operation
// while its first is in flight is refused and sends nothing, and two
// operations carry two keys.
func TestIdempotentOperationNeverSharesItsKeyInFlight(t *testing.T) {
	ctx := context.Background()
	entered := make(chan struct{})
	release := make(chan struct{})
	transport := &idempotencyTestTransport{
		onSend: func(n int) {
			if n == 1 {
				close(entered)
				<-release
			}
		},
	}
	operation := NewIdempotentOperation(DefaultIdempotentOperationSettings())
	first := make(chan error, 1)
	go func() {
		_, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), "")
		first <- err
	}()
	<-entered
	_, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), "")
	close(release)
	if firstErr := <-first; firstErr != nil {
		t.Fatalf("the first request failed: %v", firstErr)
	}
	if !errors.Is(err, ErrIdempotentOperationInFlight) || len(transport.sent()) != 1 {
		t.Fatalf("a second request while the first was in flight answered %v, and %d requests were sent", err, len(transport.sent()))
	}

	other := NewIdempotentOperation(DefaultIdempotentOperationSettings())
	if other.Key() == operation.Key() {
		t.Fatal("two operations share a key")
	}
}

// What each answer does to the operation: a definitive answer (a success, a
// refusal the server records, a 409 for an answer it ran but did not keep, a
// refusal made before anything was sent) retires the key; an answer the
// server does not record (a refused credential, a rate limit, a server error,
// a handler's own 409) returns with the key kept for the operation's next
// request; no answer yet (a transport error, a copy in progress, a join that
// holds a failure that may have reached the server) is retried with the key
// inside the request; and a 409 outcome unknown fails the operation.
func TestIdempotentOperationEndsOnlyOnADefinitiveAnswer(t *testing.T) {
	const (
		retried = iota
		retired
		kept
		failed
	)
	for _, c := range []struct {
		name    string
		outcome error
		then    int
	}{
		{name: "transport failure", outcome: errors.New("synthetic transport failure"), then: retried},
		{name: "in progress", outcome: idempotencyTestRefusal(http.StatusConflict, idempotencyErrorCodeInProgress), then: retried},
		{name: "not retained", outcome: idempotencyTestRefusal(http.StatusConflict, idempotencyErrorCodeNotRetained), then: retired},
		{name: "outcome unknown", outcome: idempotencyTestRefusal(http.StatusConflict, idempotencyErrorCodeOutcomeUnknown), then: failed},
		{name: "a handler's conflict", outcome: idempotencyTestStatus(http.StatusConflict), then: kept},
		{name: "created", outcome: idempotencyTestStatus(http.StatusCreated), then: retired},
		{name: "bad request", outcome: idempotencyTestStatus(http.StatusBadRequest), then: retired},
		{name: "not found", outcome: idempotencyTestStatus(http.StatusNotFound), then: retired},
		{name: "key reused", outcome: idempotencyTestRefusal(http.StatusUnprocessableEntity, "idempotency_key_reused"), then: retired},
		{name: "unauthorized", outcome: idempotencyTestStatus(http.StatusUnauthorized), then: kept},
		{name: "payment required", outcome: idempotencyTestStatus(http.StatusPaymentRequired), then: kept},
		{name: "rate limited", outcome: idempotencyTestStatus(http.StatusTooManyRequests), then: kept},
		{name: "server error", outcome: idempotencyTestStatus(http.StatusInternalServerError), then: kept},
		{name: "unavailable", outcome: idempotencyTestRefusal(http.StatusServiceUnavailable, "idempotency_unavailable"), then: kept},
		{name: "not sent", outcome: &RequestNotSentError{Err: errors.New("synthetic refusal before sending")}, then: retired},
		{name: "a join with a part not sent", outcome: errors.Join(&RequestNotSentError{Err: errors.New("synthetic refusal before sending")}, errors.New("synthetic transport failure")), then: retried},
	} {
		ctx := context.Background()
		clock := newIdempotencyTestClock()
		transport := &idempotencyTestTransport{clock: clock, outcomes: []error{c.outcome}}
		operation := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
		post := operation.HttpPostRaw(transport.post)
		_, err := post(ctx, idempotencyTestUrl, []byte(`{}`), "")
		_, againErr := post(ctx, idempotencyTestUrl, []byte(`{}`), "")
		sent := transport.sent()
		switch c.then {
		case retried:
			if err != nil || len(sent) != 2 || sent[1] != operation.Key() || !errors.Is(againErr, ErrIdempotentOperationEnded) {
				t.Errorf("%s: answered %v, sent %q; want a retry with the key inside the request, then the end", c.name, err, sent)
			}
		case retired:
			if len(sent) != 1 || !errors.Is(againErr, ErrIdempotentOperationEnded) {
				t.Errorf("%s: answered %v then %v, sent %q; want the key retired", c.name, err, againErr, sent)
			}
		case kept:
			if err == nil || againErr != nil || len(sent) != 2 || sent[1] != operation.Key() {
				t.Errorf("%s: answered %v then %v, sent %q; want the answer returned and the key kept", c.name, err, againErr, sent)
			}
		case failed:
			if !errors.Is(err, ErrIdempotentOperationFailed) || !errors.Is(againErr, ErrIdempotentOperationFailed) || len(sent) != 1 {
				t.Errorf("%s: answered %v then %v, sent %q; want the operation failed", c.name, err, againErr, sent)
			}
		}
	}
}

// A request refused before any of it was sent (RequestNotSentError), such as
// one without the credential its route needs, never reached the server: the
// operation ends with that refusal as it was, after one attempt and no wait
// for a retry, and never reports an operation that may have taken effect. The
// same failure unmarked may have reached the server, so it is still an
// unknown outcome, retried with the key. And once a request of the operation
// may have reached the server, a later refusal before sending leaves the
// outcome unknown: the earlier copy may have run, so the operation retries
// with its key until it gets the answer.
func TestIdempotentOperationEndsWithARefusalThatWasNotSent(t *testing.T) {
	ctx := context.Background()
	refusal := errors.New("synthetic refusal before sending")
	notSent := &RequestNotSentError{Err: refusal}

	clock := newIdempotencyTestClock()
	start := clock.Now()
	transport := &idempotencyTestTransport{clock: clock, outcomes: []error{notSent}}
	operation := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
	post := operation.HttpPostRaw(transport.post)
	_, err := post(ctx, idempotencyTestUrl, []byte(`{}`), "")
	if err != error(notSent) || !errors.Is(err, refusal) || err.Error() != refusal.Error() || errors.Is(err, ErrIdempotentOperationFailed) {
		t.Fatalf("a refusal before sending answered %v, want the refusal as it was", err)
	}
	if sent := transport.sent(); len(sent) != 1 || !clock.Now().Equal(start) {
		t.Fatalf("a refusal before sending made %d attempts over %s, want one and no wait for a retry", len(sent), clock.Now().Sub(start))
	}
	if _, err := post(ctx, idempotencyTestUrl, []byte(`{}`), ""); !errors.Is(err, ErrIdempotentOperationEnded) || len(transport.sent()) != 1 {
		t.Fatalf("the operation the refusal ended answered %v after %d attempts, want it ended", err, len(transport.sent()))
	}

	// the same failure unmarked: no answer yet, retried with the key
	clock = newIdempotencyTestClock()
	transport = &idempotencyTestTransport{clock: clock, outcomes: []error{refusal}}
	operation = newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
	if _, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), ""); err != nil {
		t.Fatalf("an unmarked failure was not retried to its answer: %v", err)
	}
	if sent := transport.sent(); len(sent) != 2 || sent[0] != operation.Key() || sent[1] != sent[0] {
		t.Fatalf("an unmarked failure's attempts carried keys %q, want the operation's key %q twice", sent, operation.Key())
	}

	// a refusal before sending after a request that may have reached the server
	clock = newIdempotencyTestClock()
	transport = &idempotencyTestTransport{clock: clock, outcomes: []error{errors.New("synthetic transport failure"), notSent}}
	operation = newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
	if _, err := operation.HttpPostRaw(transport.post)(ctx, idempotencyTestUrl, []byte(`{}`), ""); err != nil {
		t.Fatalf("a refusal before sending, after a request that may have run, ended the operation with %v", err)
	}
	if sent := transport.sent(); len(sent) != 3 || sent[0] != operation.Key() || sent[1] != sent[0] || sent[2] != sent[0] {
		t.Fatalf("the attempts carried keys %q, want the operation's key %q three times", sent, operation.Key())
	}
}

// A malformed error, a nil pointer returned as an error, alone or as the
// status inside a wrapper, is evidence of nothing. The caller gets that very
// error back, without a retry and without a panic (reading its status would
// dereference nil), and the operation keeps its key for the caller's next
// request. The sdk's request seams treat such an error the same way.
func TestIdempotentOperationReturnsANilPointerErrorAsItIs(t *testing.T) {
	for _, outcome := range []error{
		(*HttpStatusError)(nil),
		(*net.OpError)(nil),
		fmt.Errorf("synthetic wrapper: %w", (*HttpStatusError)(nil)),
	} {
		ctx := context.Background()
		clock := newIdempotencyTestClock()
		transport := &idempotencyTestTransport{clock: clock, outcomes: []error{outcome}}
		operation := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
		post := operation.HttpPostRaw(transport.post)
		var err error
		returned := false
		func() {
			defer func() { _ = recover() }()
			_, err = post(ctx, idempotencyTestUrl, []byte(`{}`), "")
			returned = true
		}()
		if !returned || err != outcome || len(transport.sent()) != 1 {
			t.Errorf("%T: returned=%t, answered %v after %d requests; want that very error after one request", outcome, returned, err, len(transport.sent()))
			continue
		}
		_, againErr := post(ctx, idempotencyTestUrl, []byte(`{}`), "")
		if sent := transport.sent(); againErr != nil || len(sent) != 2 || sent[1] != operation.Key() {
			t.Errorf("%T: then answered %v, sent %q; want the key kept for the next request", outcome, againErr, sent)
		}
	}
}

// A RequestNotSentError that is a nil pointer or wraps one, at once or
// deeper, is malformed: like a nil pointer returned as an error, it is
// evidence of nothing, and so is a join that holds one. The caller gets that
// very error back, without a retry and without a panic, and the operation
// keeps its key for the caller's next request, whether the marker answers the
// operation's first request or a retry after a request that may have reached
// the server. Before, the marker ended the operation on its first request,
// and after a request that may have been sent its retry read the nil inside
// it and panicked.
func TestIdempotentOperationReturnsANotSentMarkerHoldingANilPointerAsItIs(t *testing.T) {
	for _, c := range []struct {
		name   string
		marker error
	}{
		{name: "a marker of a nil status", marker: &RequestNotSentError{Err: (*HttpStatusError)(nil)}},
		{name: "a marker of a nil op error", marker: &RequestNotSentError{Err: (*net.OpError)(nil)}},
		{name: "a wrapped marker of a wrapped nil op error", marker: fmt.Errorf("synthetic wrapper: %w", &RequestNotSentError{Err: fmt.Errorf("synthetic cause: %w", (*net.OpError)(nil))})},
		{name: "a wrapped nil marker", marker: fmt.Errorf("synthetic wrapper: %w", (*RequestNotSentError)(nil))},
		{name: "a join with a marker of a nil op error", marker: errors.Join(&RequestNotSentError{Err: (*net.OpError)(nil)}, errors.New("synthetic transport failure"))},
	} {
		for _, earlier := range [][]error{
			// the marker answers the operation's first request
			nil,
			// the marker answers a retry after a request that may have
			// reached the server
			{errors.New("synthetic transport failure")},
		} {
			outcomes := append(append([]error{}, earlier...), c.marker)
			ctx := context.Background()
			clock := newIdempotencyTestClock()
			transport := &idempotencyTestTransport{clock: clock, outcomes: outcomes}
			operation := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
			post := operation.HttpPostRaw(transport.post)
			var err error
			returned := false
			func() {
				defer func() { _ = recover() }()
				_, err = post(ctx, idempotencyTestUrl, []byte(`{}`), "")
				returned = true
			}()
			if !returned || err != c.marker || len(transport.sent()) != len(outcomes) {
				t.Errorf("%s after %d earlier requests: returned=%t, answered the marker as it is %t, after %d requests; want that very error after %d requests", c.name, len(earlier), returned, err == c.marker, len(transport.sent()), len(outcomes))
				continue
			}
			_, againErr := post(ctx, idempotencyTestUrl, []byte(`{}`), "")
			sent := transport.sent()
			if againErr != nil || len(sent) != len(outcomes)+1 {
				t.Errorf("%s after %d earlier requests: then answered %v after %d requests; want the key kept for the next request", c.name, len(earlier), againErr, len(sent))
				continue
			}
			for _, key := range sent {
				if key != operation.Key() {
					t.Errorf("%s after %d earlier requests: sent keys %q, want the operation's key %q each time", c.name, len(earlier), sent, operation.Key())
					break
				}
			}
		}
	}
}

// An error type without Unwrap, so errors.As reads past a nil one: a nil
// pointer of a type the operation knows nothing of.
type idempotencyTestBareError struct{}

func (self *idempotencyTestBareError) Error() string {
	return "synthetic bare error"
}

// An error that holds a nil pointer anywhere in its tree, behind a plain
// wrapper or inside a join, with no marker, is malformed: like a nil pointer
// returned as an error, it is evidence of nothing. The caller gets that very
// error back, without a retry and without a panic, and the operation keeps
// its key for the caller's next request, whether the error answers the
// operation's first request or a retry after a request that may have reached
// the server. Before, unwrapping a nil *net.OpError panicked, and a nil
// pointer that errors.As read past was retried as an unknown outcome.
func TestIdempotentOperationReturnsAnErrorHoldingANilPointerAsItIs(t *testing.T) {
	for _, c := range []struct {
		name    string
		outcome error
	}{
		{name: "a nil op error behind a wrapper", outcome: fmt.Errorf("synthetic wrapper: %w", (*net.OpError)(nil))},
		{name: "a join with a nil op error", outcome: errors.Join((*net.OpError)(nil), errors.New("synthetic transport failure"))},
		{name: "a nil bare error behind a wrapper", outcome: fmt.Errorf("synthetic wrapper: %w", (*idempotencyTestBareError)(nil))},
		{name: "a join with a nil bare error", outcome: errors.Join(errors.New("synthetic transport failure"), (*idempotencyTestBareError)(nil))},
	} {
		for _, earlier := range [][]error{
			// the error answers the operation's first request
			nil,
			// the error answers a retry after a request that may have
			// reached the server
			{errors.New("synthetic transport failure")},
		} {
			outcomes := append(append([]error{}, earlier...), c.outcome)
			ctx := context.Background()
			clock := newIdempotencyTestClock()
			transport := &idempotencyTestTransport{clock: clock, outcomes: outcomes}
			operation := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
			post := operation.HttpPostRaw(transport.post)
			var err error
			returned := false
			func() {
				defer func() { _ = recover() }()
				_, err = post(ctx, idempotencyTestUrl, []byte(`{}`), "")
				returned = true
			}()
			if !returned || err != c.outcome || len(transport.sent()) != len(outcomes) {
				t.Errorf("%s after %d earlier requests: returned=%t, answered the error as it is %t, after %d requests; want that very error after %d requests", c.name, len(earlier), returned, err == c.outcome, len(transport.sent()), len(outcomes))
				continue
			}
			_, againErr := post(ctx, idempotencyTestUrl, []byte(`{}`), "")
			sent := transport.sent()
			if againErr != nil || len(sent) != len(outcomes)+1 {
				t.Errorf("%s after %d earlier requests: then answered %v after %d requests; want the key kept for the next request", c.name, len(earlier), againErr, len(sent))
				continue
			}
			for _, key := range sent {
				if key != operation.Key() {
					t.Errorf("%s after %d earlier requests: sent keys %q, want the operation's key %q each time", c.name, len(earlier), sent, operation.Key())
					break
				}
			}
		}
	}
}

// An answer that arrives as the caller ends the request is the operation's
// answer: it is returned and retires the key. A request whose outcome is
// unknown when the caller ends it returns, and the operation keeps its key
// for its next request.
func TestIdempotentOperationKeepsAnAnswerThatArrivesAsTheCallerEnds(t *testing.T) {
	clock := newIdempotencyTestClock()
	answeredCtx, endAnswered := context.WithCancel(context.Background())
	answered := &idempotencyTestTransport{clock: clock, onSend: func(n int) { endAnswered() }}
	operation := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
	post := operation.HttpPostRaw(answered.post)
	if bodyBytes, err := post(answeredCtx, idempotencyTestUrl, []byte(`{}`), ""); err != nil || string(bodyBytes) != "{}" {
		t.Fatalf("an answer that arrived as the caller ended was dropped: %q, %v", bodyBytes, err)
	}
	if _, err := post(context.Background(), idempotencyTestUrl, []byte(`{}`), ""); !errors.Is(err, ErrIdempotentOperationEnded) {
		t.Fatalf("the answered operation was used again: %v", err)
	}

	unknownCtx, endUnknown := context.WithCancel(context.Background())
	unknown := &idempotencyTestTransport{
		clock:    clock,
		outcomes: []error{errors.New("synthetic transport failure")},
		onSend:   func(n int) { endUnknown() },
	}
	operation = newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
	post = operation.HttpPostRaw(unknown.post)
	if _, err := post(unknownCtx, idempotencyTestUrl, []byte(`{}`), ""); err == nil || errors.Is(err, ErrIdempotentOperationFailed) {
		t.Fatalf("a request the caller ended answered %v", err)
	}
	if _, err := post(context.Background(), idempotencyTestUrl, []byte(`{}`), ""); err != nil {
		t.Fatalf("the operation's next request failed: %v", err)
	}
	if sent := unknown.sent(); len(sent) != 2 || sent[1] != sent[0] || sent[0] != operation.Key() {
		t.Fatalf("keys %q: want the operation's key on its next request", sent)
	}
}

// A key is 128 bits of crypto/rand and nothing else, written as a UUID: no
// clock, counter or id goes into it, so a key is unguessable from another.
func TestIdempotencyKeyIsAllRandom(t *testing.T) {
	random := make([]byte, 2*idempotencyKeyByteCount)
	for i := range random {
		random[i] = byte(0xa0 + i)
	}
	saved := idempotencyKeyRandom
	idempotencyKeyRandom = bytes.NewReader(random)
	defer func() { idempotencyKeyRandom = saved }()

	first := NewIdempotentOperation(DefaultIdempotentOperationSettings()).Key()
	second := NewIdempotentOperation(DefaultIdempotentOperationSettings()).Key()
	if want := Id(random[:idempotencyKeyByteCount]).String(); first != want {
		t.Fatalf("the first key is %q, want the random source's %q", first, want)
	}
	if want := Id(random[idempotencyKeyByteCount:]).String(); second != want {
		t.Fatalf("the second key is %q, want the random source's %q", second, want)
	}
	if id, err := ParseId(first); err != nil || len(first) != 36 || id.String() != first {
		t.Fatalf("a key is not a UUID: %q (%v)", first, err)
	}
}

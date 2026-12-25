package connect

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sync"
	"time"
)

// A POST to an API route that deduplicates (the server's router/idempotency.go)
// carries an idempotency key, one per logical operation (CODESTYLE.md,
// "Idempotent API requests").
//
// The app decides where an operation starts: it makes an IdempotentOperation
// for each action it starts, such as a user's tap or one call of an api
// method, and never infers an operation from a request's url and body. A user
// who tries again starts a new operation, with a new key, even when the
// request is identical.
//
// Every request of the operation carries its key. The transport's resends of a
// written request repeat its headers, and the operation retries the request
// by itself, with the same key, while its outcome is unknown: no answer, a
// transport error, or the server's in-progress answer. A definitive answer, a
// success or a final refusal (one the client discards included), retires the
// key, and the operation sends nothing more. Every operation has a deadline,
// IdempotentOperationSettings.Timeout from its start, that ends before the
// server's record of the key ends. At the deadline the operation has failed
// with an unknown outcome: it reports ErrIdempotentOperationFailed, its key is
// retired, and nothing is sent for it again, on a timer or otherwise. Only a
// new operation sends the request again. Two requests in flight never share a
// key.
//
// A request refused before any of it was sent (RequestNotSentError), such as
// one without the credential its route needs, never reached the server: its
// refusal is the operation's answer, returned as it is, with no retry and no
// ErrIdempotentOperationFailed. Once a request of the operation may have
// reached the server, a later refusal before sending leaves the outcome
// unknown, since the earlier copy may have run.
//
// A server that does not deduplicate ignores the key, and the request runs as
// before it. net/http never sees a key it would replay a POST for:
// UrIdempotencyKeyHeader is not one of the names net/http treats as replayable,
// and connect's verified route takes requests that carry it.

// The header the URnetwork clients send the key in. The server also takes the
// IETF draft's Idempotency-Key, which these clients will send once every
// server deduplicates (it makes net/http replay a POST after an ambiguous
// write, and keeps a POST off the verified route).
const UrIdempotencyKeyHeader = "X-UR-Idempotency-Key"

// The JSON codes of the answers the server's record gives a keyed request
// itself (server router/idempotency.go).
const (
	// another copy of the request holds the key: no answer yet
	idempotencyErrorCodeInProgress = "idempotency_in_progress"
	// the request ran, and its answer was too large to keep: the answer
	idempotencyErrorCodeNotRetained = "idempotency_answer_not_retained"
	// a copy of the request ended without an answer and may have completed:
	// the outcome stays unknown
	idempotencyErrorCodeOutcomeUnknown = "idempotency_outcome_unknown"
)

// The random bytes of a key: 128 bits, written as a UUID, so a route that
// takes its key in a body field that holds an id reads it as one.
const idempotencyKeyByteCount = 16

// The operation ended without a definitive answer: its deadline passed while
// the outcome was unknown, or the server answered that it cannot know it. The
// request may or may not have taken effect. Report it as failed; a user who
// tries again starts a new operation.
var ErrIdempotentOperationFailed = errors.New("the operation failed and may or may not have taken effect")

// The operation ended with a definitive answer and sends nothing more.
var ErrIdempotentOperationEnded = errors.New("the operation already ended")

// A request of the operation is in flight: two requests never share a key.
var ErrIdempotentOperationInFlight = errors.New("a request of the operation is in flight")

// A request that was refused before any of it was sent: a refusal the client
// makes itself, such as a route's credential that the client does not hold.
// The server never saw the request, so an IdempotentOperation ends with this
// error as it is, rather than retrying it as an unknown outcome and reporting
// ErrIdempotentOperationFailed. Mark only a request nothing of which was
// written, on the request's own error chain: a failure that may have reached
// the server, or a join that holds one, stays an unknown outcome. The marker
// is transparent: Error is Err's, and errors.Is and errors.As see through it.
// A marker that is a nil pointer or wraps one is malformed: like a nil
// pointer returned as an error, it is evidence of nothing, so the operation
// returns it as it is and keeps its key.
type RequestNotSentError struct {
	Err error
}

func (self *RequestNotSentError) Error() string {
	if self.Err == nil {
		return "the request was not sent"
	}
	return self.Err.Error()
}

func (self *RequestNotSentError) Unwrap() error {
	return self.Err
}

type idempotencyKeyContextKey struct{}

// Returns ctx whose POSTs carry key. A transport that relays a POST to
// another process (the sdk's device rpc) carries the key across and puts it
// back on the relayed request's ctx with this, so the request that reaches
// the server carries the key its operation chose.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKeyContextKey{}, key)
}

// The idempotency key the POSTs under ctx carry. A transport other than the
// strategy's carries it to the request that reaches the server: the sdk's
// device rpc relays it to the device process, and a hosted device's
// in-process api (server localclient) runs the route's record of it.
func IdempotencyKeyFromContext(ctx context.Context) (string, bool) {
	key, ok := ctx.Value(idempotencyKeyContextKey{}).(string)
	return key, ok && key != ""
}

// Sets the key of the POSTs under ctx on header.
func setIdempotencyKeyHeader(ctx context.Context, header http.Header) {
	if key, ok := IdempotencyKeyFromContext(ctx); ok {
		header.Set(UrIdempotencyKeyHeader, key)
	}
}

// Where keys come from: crypto/rand. A seam for tests.
var idempotencyKeyRandom io.Reader = cryptorand.Reader

// A new key: idempotencyKeyByteCount bytes of idempotencyKeyRandom, as a UUID.
func newIdempotencyKey() string {
	var key Id
	if _, err := io.ReadFull(idempotencyKeyRandom, key[:idempotencyKeyByteCount]); err != nil {
		// crypto/rand does not fail since go 1.24: a failing source crashes
		// the program
		panic(err)
	}
	return key.String()
}

// What a request's outcome means for its operation.
type idempotencyOutcome int

const (
	// a success or a final refusal: the key's answer, which retires it
	idempotencyAnswered idempotencyOutcome = iota
	// an answer the server does not record for the key (a refused credential,
	// a payment quote, a rate limit, a server error): the request did not
	// finish, and the caller decides whether the operation tries again
	idempotencyNotFinal
	// no answer yet (a transport error, or another copy of the request in
	// progress): the operation retries with the same key until its deadline
	idempotencyUnknown
	// the server cannot tell: a copy of the request ended without an answer
	idempotencyOutcomeLost
	// refused before any of the request was sent (RequestNotSentError): the
	// server never saw it, so the refusal is final
	idempotencyNotSent
)

// The outcome of a request whose transport returned err, as the server
// records answers for a key: a status the server records is an answer, and
// one it gives back for a retry is not final. A refusal before sending is
// final, since the server never saw the request. Any other error without a
// status carries no answer. A malformed error, one that is or holds a nil
// pointer anywhere in its tree (alone, behind a wrapper or inside a join, a
// refusal before sending's marker included), is evidence of nothing: it is
// not final, so the caller gets that very error back, unretried, and the
// operation keeps its key. Unwrapping the nil pointer or reading its status
// would dereference nil.
func idempotencyOutcomeOf(err error) idempotencyOutcome {
	if err == nil {
		return idempotencyAnswered
	}
	// first: looking for the marker or the status would unwrap the nil
	// pointer, such as a nil *net.OpError, or read it, and dereference nil
	if idempotencyHoldsNilPointer(err) {
		return idempotencyNotFinal
	}
	if idempotencyRequestNotSent(err) {
		return idempotencyNotSent
	}
	var statusError *HttpStatusError
	if !errors.As(err, &statusError) {
		return idempotencyUnknown
	}
	if statusError == nil {
		return idempotencyNotFinal
	}
	switch status := statusError.StatusCode; {
	case status == http.StatusConflict:
		var refusal struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(statusError.Body, &refusal)
		switch refusal.Code {
		case idempotencyErrorCodeInProgress:
			return idempotencyUnknown
		case idempotencyErrorCodeNotRetained:
			// it ran, and does not run again under the key
			return idempotencyAnswered
		case idempotencyErrorCodeOutcomeUnknown:
			return idempotencyOutcomeLost
		}
		// the handler's own conflict, such as a session limit
		return idempotencyNotFinal
	case status < 200:
		return idempotencyNotFinal
	case status < 400:
		return idempotencyAnswered
	case status == http.StatusUnauthorized, status == http.StatusPaymentRequired, status == http.StatusForbidden,
		status == http.StatusRequestTimeout, status == http.StatusPreconditionFailed,
		status == http.StatusTooEarly, status == http.StatusTooManyRequests:
		return idempotencyNotFinal
	case status < 500:
		return idempotencyAnswered
	default:
		return idempotencyNotFinal
	}
}

// Whether err is a nil pointer (or another nil reference) held in a non-nil
// error interface.
func isNilPointerError(err error) bool {
	value := reflect.ValueOf(err)
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return value.IsNil()
	default:
		return false
	}
}

// Whether err's tree, its chain and the parts of its joins, holds a nil
// pointer (or another nil reference) in a non-nil error interface: a
// malformed error. The tree is read without unwrapping a nil pointer, whose
// Unwrap may dereference nil, as a nil *net.OpError's does.
func idempotencyHoldsNilPointer(err error) bool {
	if isNilPointerError(err) {
		return true
	}
	switch wrapper := err.(type) {
	case interface{ Unwrap() error }:
		return idempotencyHoldsNilPointer(wrapper.Unwrap())
	case interface{ Unwrap() []error }:
		for _, part := range wrapper.Unwrap() {
			if idempotencyHoldsNilPointer(part) {
				return true
			}
		}
	}
	return false
}

// Whether err is a refusal made before any of its request was sent: a
// RequestNotSentError on err's own chain. The parts of a join are not
// searched, since another part may have reached the server.
func idempotencyRequestNotSent(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if _, ok := err.(*RequestNotSentError); ok {
			return true
		}
	}
	return false
}

// Tunables of an IdempotentOperation.
type IdempotentOperationSettings struct {
	// How long an operation runs, its automatic retries included, from its
	// start. It ends before the server's shortest record of a key: 5 minutes
	// on the routes whose answer is a credential, 10 minutes on the others,
	// so no retry outlives the answer it asks for. At its end the operation
	// has failed. Non-positive ends it at its first outcome that is unknown.
	Timeout time.Duration
	// The first wait before an automatic retry, doubled per retry up to
	// RetryMaxInterval. A longer Retry-After from the server is waited
	// instead. Non-positive makes no automatic retry: the first outcome that
	// is unknown fails the operation.
	RetryInterval time.Duration
	// The longest wait between automatic retries, unless the server asks for
	// longer. Non-positive keeps every wait at RetryInterval.
	RetryMaxInterval time.Duration
}

// A new instance on every call.
func DefaultIdempotentOperationSettings() *IdempotentOperationSettings {
	return &IdempotentOperationSettings{
		// a fifth of the server's 5 minute record of a credential, and a few
		// times a request's own budget, so a lost answer gets a few retries
		Timeout: 1 * time.Minute,
		// the server answers a copy in progress with Retry-After: 1
		RetryInterval:    1 * time.Second,
		RetryMaxInterval: 10 * time.Second,
	}
}

// The settings of an operation that is one call through the strategy: it
// lasts the strategy's request budget (RequestTimeout), as one call did before
// keys, and retries an outcome that is unknown inside that budget. Without
// a strategy, the defaults. A new instance on every call.
func (self *ClientStrategy) IdempotentOperationSettings() *IdempotentOperationSettings {
	settings := DefaultIdempotentOperationSettings()
	if self != nil && self.settings != nil {
		settings.Timeout = self.settings.RequestTimeout
	}
	return settings
}

// One operation the app started (see the file comment). Safe for concurrent
// use: a second request while one is in flight is refused with
// ErrIdempotentOperationInFlight.
type IdempotentOperation struct {
	settings *IdempotentOperationSettings
	key      string
	// the clock the deadline is read from and an automatic retry waits on;
	// the real one outside tests
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
	// the operation fails when now reaches this
	deadline time.Time

	stateLock sync.Mutex
	inFlight  bool
	// a request of the operation may have reached the server: one that ended
	// any way but as a refusal before sending
	sent bool
	// a definitive answer or a failure ended the operation, and retired its
	// key
	ended bool
	// the failure that ended it, nil after an answer
	endErr error
}

// Starts an operation now, with a new key.
func NewIdempotentOperation(settings *IdempotentOperationSettings) *IdempotentOperation {
	return newIdempotentOperation(settings, time.Now, time.After)
}

// Starts an operation on the clock now and after: the real one outside tests.
func newIdempotentOperation(settings *IdempotentOperationSettings, now func() time.Time, after func(time.Duration) <-chan time.Time) *IdempotentOperation {
	return &IdempotentOperation{
		settings: settings,
		key:      newIdempotencyKey(),
		now:      now,
		after:    after,
		deadline: now().Add(settings.Timeout),
	}
}

// The operation's key, for a route that takes it in the request itself (a
// body field) rather than in UrIdempotencyKeyHeader.
func (self *IdempotentOperation) Key() string {
	return self.key
}

// Takes the operation for one request, or answers why it cannot send.
func (self *IdempotentOperation) begin() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ended {
		if self.endErr != nil {
			return self.endErr
		}
		return ErrIdempotentOperationEnded
	}
	if self.inFlight {
		return ErrIdempotentOperationInFlight
	}
	if 0 < self.settings.Timeout && !self.now().Before(self.deadline) {
		// the deadline passed between requests: it failed then
		self.ended = true
		self.endErr = ErrIdempotentOperationFailed
		return self.endErr
	}
	self.inFlight = true
	return nil
}

// Ends a request: an answer retires the key, any other end keeps it for the
// operation's next request.
func (self *IdempotentOperation) finish(answered bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.inFlight = false
	if answered {
		self.ended = true
	}
}

// Ends the operation as failed after err, and retires its key.
func (self *IdempotentOperation) fail(err error) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.inFlight = false
	self.ended = true
	self.endErr = fmt.Errorf("%w: %w", ErrIdempotentOperationFailed, err)
	return self.endErr
}

// Ends the operation after a request refused before it was sent, when no
// request of the operation may have reached the server: its key was never
// sent, and the refusal is its answer. Otherwise the operation is unchanged,
// and its outcome stays unknown.
func (self *IdempotentOperation) finishNotSent() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.sent {
		return false
	}
	self.inFlight = false
	self.ended = true
	return true
}

// Notes that a request of the operation may have reached the server.
func (self *IdempotentOperation) setSent() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sent = true
}

// Sends each request through httpPostRaw with the operation's key, and
// retries it with the same key while its outcome is unknown, until the
// deadline (see the file comment). The url and the body are the caller's: the
// operation never reads them. An answer that is not final (a refused
// credential, a rate limit, a server error) returns to the caller with the key
// kept, so the caller's own retry within the operation, such as after a token
// refresh, carries it. A refusal before sending (RequestNotSentError) ends the
// operation and returns as it is, unless an earlier request of the operation
// may have reached the server. A malformed error, one that holds a nil
// pointer anywhere, a malformed marker included, returns as it is with the
// key kept. When the caller's ctx ends, the request returns, and the
// operation keeps its key until its deadline.
func (self *IdempotentOperation) HttpPostRaw(httpPostRaw HttpPostRawFunction) HttpPostRawFunction {
	return func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
		if err := self.begin(); err != nil {
			return nil, err
		}
		retryInterval := self.settings.RetryInterval
		var lastErr error
		for {
			// Waking only makes the retry runnable. Its key or caller may
			// have expired before it actually gets to run.
			remaining := self.deadline.Sub(self.now())
			if 0 < self.settings.Timeout && remaining <= 0 {
				if lastErr == nil {
					lastErr = context.DeadlineExceeded
				}
				return nil, self.fail(lastErr)
			}
			callerErr := ctx.Err()
			if deadline, ok := ctx.Deadline(); ok && callerErr == nil && time.Until(deadline) <= 0 {
				callerErr = context.DeadlineExceeded
			}
			if callerErr != nil {
				self.finish(false)
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, callerErr
			}
			attemptCtx := ctx
			cancel := func() {}
			if 0 < self.settings.Timeout {
				// no request of the operation outlives its deadline
				attemptCtx, cancel = context.WithTimeout(ctx, remaining)
			}
			bodyBytes, err := httpPostRaw(WithIdempotencyKey(attemptCtx, self.key), requestUrl, requestBodyBytes, byJwt)
			cancel()
			outcome := idempotencyOutcomeOf(err)
			if outcome == idempotencyNotSent {
				if self.finishNotSent() {
					// the server never saw the operation: the refusal is its
					// answer, as it is
					return nil, err
				}
				// an earlier request may have reached the server, so the
				// outcome is still unknown
				outcome = idempotencyUnknown
			} else {
				self.setSent()
			}
			switch outcome {
			case idempotencyAnswered:
				self.finish(true)
				return bodyBytes, err
			case idempotencyNotFinal:
				self.finish(false)
				return nil, err
			case idempotencyOutcomeLost:
				return nil, self.fail(err)
			}

			// unknown: retry with the same key while the deadline allows
			if ctx.Err() != nil {
				// the caller ended the request: the key stays the operation's
				self.finish(false)
				return nil, err
			}
			if retryInterval <= 0 || self.settings.Timeout <= 0 {
				return nil, self.fail(err)
			}
			wait := retryInterval
			var statusError *HttpStatusError
			if errors.As(err, &statusError) && wait < statusError.RetryAfter {
				wait = statusError.RetryAfter
			}
			if !self.now().Add(wait).Before(self.deadline) {
				return nil, self.fail(err)
			}
			// the call holds none of its request's memory while it waits
			// (net_http_api_memory.go)
			pauseApiRequestScope(ctx)
			lastErr = err
			select {
			case <-ctx.Done():
			case <-self.after(wait):
			}
			if 0 < self.settings.RetryMaxInterval {
				retryInterval = min(2*retryInterval, max(retryInterval, self.settings.RetryMaxInterval))
			}
		}
	}
}

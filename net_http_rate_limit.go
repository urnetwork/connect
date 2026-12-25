package connect

// The rate limit a server set on a credential, shared by every request of the
// process that carries the credential.
//
// A server answers a request whose credential is over its rate with a 429, and
// says in Retry-After how long until it admits the next. The platform's load
// balancer charges every request whose credential verifies to a bucket of the
// credential's own (the identity limit, server nginx/limit.go), and api routes
// refuse past budgets of their own the same way. A request sent before then is
// refused again, and only spends the server's work and the credential's
// budget. A client that answers a refusal by asking again at once, or many
// workers that share one credential, turn one refusal into thousands a second:
// on 2026-12-05 the load balancer's identity refusals rose to 2,820 a second
// along with versioned client registrations, which the workers of one network
// credential each replay about once a second while refused, each through an
// address of its own, where no limit of an address holds them.
//
// So the requests of one credential to one route share one limit in the
// process, whatever strategy, api or worker sends them. The server's bucket is
// the credential's, not any one owner's, which is why this state is the
// process's rather than a strategy's. A limit starts at a refusal (a 429) and
// is keyed by the credential, the method, the host and the path, so a refusal
// on one route never holds another: an api route's own budget, a daily quota
// with a Retry-After of hours among them, must not stop the credential's other
// routes. A request without a credential is never held.
//
// After a refusal, no request of the limit is sent until its wait ends: the
// server's Retry-After, and at least a backoff that starts at
// HttpRateLimitSettings.MinBackoff and doubles with each further refusal in a
// row up to MaxBackoff, drawn uniformly from the upper half of its nominal
// value, so the callers that were refused together come back apart. Then the
// waiting requests go one at a time, each the server's last Retry-After (at
// least MinBackoff) after the one before, rather than all at once into the
// next refusal. An answer other than a refusal, to a request sent after the
// last refusal, ends the run of refusals, and once no request waits the limit
// is gone and requests go as they would without it. A request that would wait
// longer than MaxWait, or past its context's deadline, is refused at once with
// an HttpRateLimitedError and is not sent.
//
// A request without a limit pays one atomic load. Safe for concurrent use.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// HttpRateLimitSettings tunes the limit that the requests of one credential to
// one route share after the server refused one of them for its rate (see the
// file comment). A duration that is not positive takes its default, so a
// partial settings struct never turns the limit off.
type HttpRateLimitSettings struct {
	// The nominal wait after the first refusal in a row, doubling with each
	// further one. The wait is the server's Retry-After when that is longer.
	// One second, a common first backoff, and the wait the load balancer's
	// identity refusals ask for at its usual rates.
	MinBackoff time.Duration
	// The cap of the nominal wait. A minute, the longest wait the load
	// balancer asks for.
	MaxBackoff time.Duration
	// The longest Retry-After taken as asked; a longer one is held to this.
	// An hour: an api route's daily quota asks for more, and a limit that
	// asks again after an hour learns the rest of the wait.
	MaxRetryAfter time.Duration
	// The longest a request waits for its turn. A request whose turn comes
	// later is refused at once and not sent. Two minutes, past the load
	// balancer's longest Retry-After and the backoff's cap, so a refused
	// credential's requests wait rather than fail.
	MaxWait time.Duration
	// How long a limit that no request waits on is kept after its wait ends,
	// for its count of refusals in a row. Ten minutes, past MaxBackoff.
	IdleTimeout time.Duration
	// The limit's clock and timer. Nil takes time.Now and time.After. Tests
	// install a fake pair, with a credential of their own: the state is the
	// process's, so every request of one credential must read one clock.
	Now   func() time.Time
	After func(wait time.Duration) <-chan time.Time
}

func DefaultHttpRateLimitSettings() *HttpRateLimitSettings {
	return &HttpRateLimitSettings{
		MinBackoff:    1 * time.Second,
		MaxBackoff:    1 * time.Minute,
		MaxRetryAfter: 1 * time.Hour,
		MaxWait:       2 * time.Minute,
		IdleTimeout:   10 * time.Minute,
	}
}

// The settings with each duration that is not positive taken from the
// defaults. Nil is the defaults.
func (self *HttpRateLimitSettings) effective() *HttpRateLimitSettings {
	defaults := DefaultHttpRateLimitSettings()
	if self == nil {
		return defaults
	}
	effective := *self
	if effective.MinBackoff <= 0 {
		effective.MinBackoff = defaults.MinBackoff
	}
	if effective.MaxBackoff <= 0 {
		effective.MaxBackoff = defaults.MaxBackoff
	}
	if effective.MaxRetryAfter <= 0 {
		effective.MaxRetryAfter = defaults.MaxRetryAfter
	}
	if effective.MaxWait <= 0 {
		effective.MaxWait = defaults.MaxWait
	}
	if effective.IdleTimeout <= 0 {
		effective.IdleTimeout = defaults.IdleTimeout
	}
	return &effective
}

func (self *HttpRateLimitSettings) now() time.Time {
	if self.Now != nil {
		return self.Now()
	}
	return time.Now()
}

func (self *HttpRateLimitSettings) after(wait time.Duration) <-chan time.Time {
	if self.After != nil {
		return self.After(wait)
	}
	return time.After(wait)
}

// The Retry-After of a response, from now, held to the settings'
// MaxRetryAfter; zero when it has none, or none readable.
func httpResponseRetryAfter(settings *HttpRateLimitSettings, header http.Header) time.Duration {
	settings = settings.effective()
	// read under the extender settings' default bound, a day, as an
	// extender's 429 is
	return min(extenderRetryAfter(DefaultExtenderLimitedSettings(), header, settings.now()), settings.MaxRetryAfter)
}

// HttpRateLimitedError refuses a request before it is sent. The server refused
// a request with the same credential to the same route for its rate (Refusal,
// a 429), and this request's turn comes RetryAfter from now: after its
// context's deadline, or later than HttpRateLimitSettings.MaxWait. Nothing was
// sent, so the request had no effect. Unwrap gives Refusal, so a caller that
// reads a 429 as a rate limit reads this one the same way.
type HttpRateLimitedError struct {
	RetryAfter time.Duration
	Refusal    *HttpStatusError
}

func (self *HttpRateLimitedError) Error() string {
	return fmt.Sprintf("%s (not sent: the next request is due in %s)", self.Refusal.Error(), self.RetryAfter)
}

func (self *HttpRateLimitedError) Unwrap() error {
	return self.Refusal
}

// The hash of a limit's credential, method, host and path: the process keeps
// no copy of a credential.
type httpRateLimitKey [sha256.Size]byte

// One limit. Guarded by its registry's stateLock. A request with a waitCount
// share keeps its limit: neither an answer nor an expiry drops it.
type httpRateLimit struct {
	// Refusals in a row, each of a request sent under the generation the last
	// counted refusal took from its registry, or the refusal that started the
	// limit. A request sent before the last refusal counted neither counts
	// again nor ends the run.
	refusalCount int
	generation   uint64
	// Every refusal, including another answer from the same generation,
	// advances this boundary for successes.
	lastRefusal uint64
	// no request is sent before this
	notBefore time.Time
	// while requests wait, each goes this long after the one before
	spacing time.Duration
	// the requests waiting for their turn
	waitCount int
	// The last write. A clock that reads earlier is another clock (a test's,
	// or a synctest bubble's, which starts in 2000) and finds the limit gone.
	updateTime time.Time
	// the last refusal, which a request refused before it is sent carries
	refusal *HttpStatusError
}

// The limits of a process. Safe for concurrent use.
type httpRateLimits struct {
	stateLock sync.Mutex
	keyLimits map[httpRateLimitKey]*httpRateLimit
	// Each refusal gets a unique sequence, even after a limit expires.
	generation uint64
	// len(keyLimits), read without the lock: a request finds no limit in one
	// load
	limitCount atomic.Int64
}

func newHttpRateLimits() *httpRateLimits {
	return &httpRateLimits{
		keyLimits: map[httpRateLimitKey]*httpRateLimit{},
	}
}

// The process's limits. See the file comment for why they are the process's.
var processHttpRateLimits = newHttpRateLimits()

// A request's admission, which its answer is recorded against.
type httpRateLimitTicket struct {
	byJwt  string
	method string
	host   string
	path   string
	// whether a limit admitted the request, and the limit's generation then
	limited     bool
	generation  uint64
	lastRefusal uint64
}

func (self *httpRateLimitTicket) key() httpRateLimitKey {
	hash := sha256.New()
	for _, part := range []string{self.byJwt, self.method, self.host, self.path} {
		hash.Write([]byte(part))
		hash.Write([]byte{0})
	}
	var key httpRateLimitKey
	hash.Sum(key[:0])
	return key
}

// Waits for the turn of a request with the credential to the url, and admits
// it. A request without a credential, or with no limit, goes at once. When
// the turn comes after ctx's deadline or later than MaxWait, returns an
// HttpRateLimitedError at once; when ctx ends during the wait, ctx's error.
func (self *httpRateLimits) admit(
	ctx context.Context,
	settings *HttpRateLimitSettings,
	byJwt string,
	method string,
	requestUrl *url.URL,
) (httpRateLimitTicket, error) {
	ticket := httpRateLimitTicket{
		byJwt:  byJwt,
		method: method,
		host:   requestUrl.Host,
		path:   requestUrl.Path,
	}
	if byJwt == "" || self.limitCount.Load() == 0 {
		return ticket, nil
	}
	settings = settings.effective()
	key := ticket.key()
	startTime := settings.now()
	// whether this request is counted in its limit's waitCount
	waiting := false
	for {
		wait, err := func() (time.Duration, error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()

			limit := self.keyLimits[key]
			if waiting {
				// a counted wait keeps its limit
				waiting = false
				if limit != nil {
					limit.waitCount -= 1
				}
			}
			if limit == nil {
				return 0, nil
			}
			now := settings.now()
			if self.expireWithLock(key, limit, now, settings) {
				return 0, nil
			}
			if !now.Before(limit.notBefore) {
				// the next waiting request goes one spacing later
				limit.notBefore = now.Add(limit.spacing)
				limit.updateTime = now
				ticket.limited = true
				ticket.generation = limit.generation
				ticket.lastRefusal = limit.lastRefusal
				return 0, nil
			}
			endTime := startTime.Add(settings.MaxWait)
			if deadline, ok := ctx.Deadline(); ok && deadline.Before(endTime) {
				endTime = deadline
			}
			if endTime.Before(limit.notBefore) {
				return 0, &HttpRateLimitedError{
					RetryAfter: limit.notBefore.Sub(now),
					Refusal:    limit.refusal,
				}
			}
			limit.waitCount += 1
			waiting = true
			return limit.notBefore.Sub(now), nil
		}()
		if err != nil || !waiting {
			return ticket, err
		}
		select {
		case <-ctx.Done():
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if limit := self.keyLimits[key]; limit != nil {
					limit.waitCount -= 1
				}
			}()
			return ticket, ctx.Err()
		case <-settings.after(wait):
		}
	}
}

// Records the answer to an admitted request. statusErr is the answer when it
// is not a 200, nil for a 200. A refusal (a 429) starts or extends the limit,
// with the wait statusErr.RetryAfter asks for. Any other answer, to a request
// sent after the latest refusal, ends the run of refusals, and the limit
// itself once no request waits. A request without an answer records nothing.
func (self *httpRateLimits) record(
	ticket httpRateLimitTicket,
	settings *HttpRateLimitSettings,
	statusErr *HttpStatusError,
) {
	if ticket.byJwt == "" {
		return
	}
	refused := statusErr != nil && statusErr.StatusCode == http.StatusTooManyRequests
	if !refused && self.limitCount.Load() == 0 {
		return
	}
	settings = settings.effective()
	key := ticket.key()

	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	now := settings.now()
	limit := self.keyLimits[key]
	if limit != nil && self.expireWithLock(key, limit, now, settings) {
		limit = nil
	}
	if !refused {
		if limit == nil || !ticket.limited || ticket.lastRefusal != limit.lastRefusal {
			return
		}
		limit.refusalCount = 0
		if limit.waitCount == 0 {
			delete(self.keyLimits, key)
			self.limitCount.Store(int64(len(self.keyLimits)))
		}
		return
	}

	if limit == nil {
		// drop the limits another clock wrote or that idled out, so the
		// state stays as small as the limits in use
		for otherKey, otherLimit := range self.keyLimits {
			self.expireWithLock(otherKey, otherLimit, now, settings)
		}
		limit = &httpRateLimit{}
		self.keyLimits[key] = limit
		self.limitCount.Store(int64(len(self.keyLimits)))
	}
	self.generation += 1
	limit.lastRefusal = self.generation
	if limit.generation == 0 || ticket.limited && ticket.generation == limit.generation {
		limit.generation = self.generation
		limit.refusalCount += 1
	}
	nominal := settings.MinBackoff
	for i := 1; i < limit.refusalCount && nominal < settings.MaxBackoff; i += 1 {
		nominal *= 2
	}
	nominal = min(nominal, settings.MaxBackoff)
	// the upper half of the nominal wait, so the callers refused together
	// come back apart, and never sooner than the server asked
	wait := max(nominal/2+uniformJitter(nominal-nominal/2, nil), statusErr.RetryAfter)
	if notBefore := now.Add(wait); limit.notBefore.Before(notBefore) {
		limit.notBefore = notBefore
	}
	limit.spacing = min(max(statusErr.RetryAfter, settings.MinBackoff), settings.MaxBackoff)
	limit.updateTime = now
	limit.refusal = statusErr
}

// Drops a limit that no request waits on, when its idle time after its wait
// has passed or the clock reads earlier than the limit's last write. Reports
// whether it dropped it.
func (self *httpRateLimits) expireWithLock(
	key httpRateLimitKey,
	limit *httpRateLimit,
	now time.Time,
	settings *HttpRateLimitSettings,
) bool {
	if limit.waitCount != 0 {
		return false
	}
	if !now.Before(limit.updateTime) && !limit.notBefore.Add(settings.IdleTimeout).Before(now) {
		return false
	}
	delete(self.keyLimits, key)
	self.limitCount.Store(int64(len(self.keyLimits)))
	return true
}

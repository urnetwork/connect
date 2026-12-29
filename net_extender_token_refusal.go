package connect

import (
	"net/http"
	"sync"
	"time"
)

// What the loops of one extender host do after the operator refuses the token
// they post with (EXTENDER.md G3).
//
// An extender posts to the operator under its client's token from several loops:
// the activation, the ping reports, the camouflage report, and the measurement
// certificate and reports. When its network removes the client, every one of
// those posts is answered 401, and no wait changes that: a removed client does not
// come back, its host signs in again as a new client, with a new token. A loop that
// retries on its own backoff therefore posts for as long as the process runs, and
// the ping reporter's was thirty seconds.
//
// So a refused token is not posted with again. The refusal is of that token alone:
// the first look that reads another one posts it, with nothing to clear.
//
// One loop's refusal is every loop's: a host gives them all one
// ExtenderTokenRefusal. A loop given none keeps its own.
//
// It is safe for concurrent use. It reads no clock; the caller passes its own.

// How long a refused token goes unposted while it is still the host's. No wait makes
// the operator take a removed client's token, so this only bounds a refusal the
// operator got wrong, such as a deploy whose hosts do not all hold the signing key
// yet: a host whose token never changes, as connectctl's, comes back from one within
// the day without being restarted. It is the time every other refusal that no wait
// changes is held for (ExtenderActivator.activate).
const ExtenderTokenRefusalTimeout = 24 * time.Hour

type ExtenderTokenRefusal struct {
	stateLock sync.Mutex
	// the token last refused, empty before one was
	byJwt string
	// with its monotonic reading, when the clock it came from has one
	refusedTime time.Time
}

func NewExtenderTokenRefusal() *ExtenderTokenRefusal {
	return &ExtenderTokenRefusal{}
}

// Whether the operator refused `byJwt`, so nothing should be posted with it at `now`.
func (self *ExtenderTokenRefusal) Refused(byJwt string, now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if byJwt == "" || byJwt != self.byJwt {
		return false
	}
	// the wall clock, which runs while the host sleeps
	elapsedTime := now.Round(0).Sub(self.refusedTime.Round(0))
	if elapsedTime < 0 {
		// A look that read its clock before the refusal came, as a pass of a loop
		// does, asks under a token refused by now. The monotonic clock tells it from
		// a wall clock set back behind the refusal, which says nothing of how long
		// ago that was, so the token is tried again.
		return hasMonotonicTime(now) && hasMonotonicTime(self.refusedTime) && now.Before(self.refusedTime)
	}
	return elapsedTime < ExtenderTokenRefusalTimeout
}

// Takes what a request made with `byJwt` came to, and reports whether the operator
// refused the token.
func (self *ExtenderTokenRefusal) Observe(byJwt string, err error, now time.Time) bool {
	if byJwt == "" || !httpTokenRefused(err) {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.byJwt = byJwt
	self.refusedTime = now
	return true
}

// Whether the time carries a monotonic reading, which Round(0) strips.
func hasMonotonicTime(t time.Time) bool {
	return t != t.Round(0)
}

// Whether a request failed because the server refused its token: every cause of the
// failure is a 401. A 401 beside a timeout or a failed dial is not that, since the
// other attempts said nothing of the token, and a 403 refuses what was asked rather
// than who asked.
func httpTokenRefused(err error) bool {
	if err == nil {
		return false
	}
	causes := flattenHttpRequestCauses(err)
	for _, cause := range causes {
		statusError, ok := cause.err.(*HttpStatusError)
		if !ok || statusError.StatusCode != http.StatusUnauthorized {
			return false
		}
	}
	return 0 < len(causes)
}

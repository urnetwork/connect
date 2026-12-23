package connect

// Resolutions ahead of a cached answer's end (DohSettings.RefreshAheadFraction).
// A name in steady use otherwise makes one dial wait for a resolver at the end
// of each lifetime. With a fraction set, a lookup the cache answers in the last
// part of the lifetime also starts one resolution in the background, and the
// lookups after the old answer's end find the new one.
//
// What it leaves alone:
//   - no answer is served past its own lifetime, and the new answer's lifetime
//     is the one the resolver gave it
//   - the resolution is DohCache.resolve, so a user's own resolvers are the
//     only ones asked, exactly as for a lookup
//   - a name no lookup asks for is never resolved again
//   - each answer gets one such resolution, whether it succeeds or not, and a
//     cache runs one at a time, so a lookup that waits keeps the request slots

import (
	"context"
	"time"
)

// Whether now is in the last fraction of the address answer's lifetime. A miss
// and a raw response are never due: no dial waits for them once another
// family's addresses are cached.
func (self *DohResult) refreshDue(now time.Time, fraction float64) bool {
	if fraction <= 0 || self.Response != nil || len(self.AddrExpirations) == 0 {
		return false
	}
	var end time.Time
	for _, expireTime := range self.AddrExpirations {
		if end.IsZero() || expireTime.Before(end) {
			end = expireTime
		}
	}
	ahead := time.Duration(min(fraction, 1) * float64(end.Sub(self.Time)))
	return !now.Before(end.Add(-ahead))
}

// takeRefreshLocked claims the one resolution ahead of the end of r, the
// cached answer of q that serves a lookup now, and returns its flight for
// refresh to run. nil when it isn't due, was claimed before, or would take
// more than its share: another one runs, or no resolution slot is free. The
// flight is the key's single flight, which a lookup after the old answer's end
// joins.
func (self *DohCache) takeRefreshLocked(q DohKey, r *DohResult, now time.Time) *dohFlight {
	if r.refreshTaken || self.refreshing || self.settings.RequestTimeout <= 0 ||
		!r.refreshDue(now, self.settings.RefreshAheadFraction) {
		return nil
	}
	if _, ok := self.inflight[q]; ok {
		return nil
	}
	select {
	case self.resolveSem <- struct{}{}:
	default:
		return nil
	}
	r.refreshTaken = true
	self.refreshing = true
	fl := &dohFlight{done: make(chan struct{})}
	self.inflight[q] = fl
	return fl
}

// refresh runs the claimed resolution of q in the background, within
// RequestTimeout, the cache's lifetime and the network path it starts on. An
// answer replaces the cached one as any resolution's does. A failure changes
// nothing: the old answer serves until its end, and a lookup that joined the
// flight after that resolves for itself.
func (self *DohCache) refresh(q DohKey, fl *dohFlight) {
	end := func() {
		<-self.resolveSem
		// lets a joined lookup lead its own resolution (queryResult)
		fl.ownerCanceled = !fl.authoritative && len(fl.addrs) == 0
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			delete(self.inflight, q)
			self.refreshing = false
		}()
		close(fl.done)
	}
	lifecycleCtx, lifecycleDone, ok := self.lifecycle.context(context.Background())
	if !ok {
		end()
		return
	}
	go HandleError(func() {
		defer end()
		defer lifecycleDone()
		ctx, cancel := context.WithTimeout(lifecycleCtx, self.settings.RequestTimeout)
		defer cancel()
		fl.setResult(self.resolve(ctx, q, time.Now()))
	})
}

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
//   - it ends when the old answer does, and it brings addresses or changes
//     nothing: a failure, or a resolver that says the name has none, leaves the
//     old answer to its end. No lookup waits for it longer than for its own
//
// A device without the site's name ties the site to its exit by address, so a
// new address can mean another exit. DohResult.follow keeps the addresses in use
// in use: a dial tries them before the new ones while the site still answers
// with them, and a site that answers with others each time is left to its
// answers' ends.

import (
	"context"
	"net/netip"
	"slices"
	"time"
)

// Whether now is in the last fraction of the address answer's lifetime. A miss
// and a raw response are never due: no dial waits for them once another
// family's addresses are cached.
func (self *DohResult) refreshDue(now time.Time, fraction float64) bool {
	if fraction <= 0 || self.Response != nil || len(self.AddrExpirations) == 0 {
		return false
	}
	end := self.addrEnd()
	ahead := time.Duration(min(fraction, 1) * float64(end.Sub(self.Time)))
	return !now.Before(end.Add(-ahead))
}

// When the first address of the answer expires, and the answer with it. Zero
// without addresses.
func (self *DohResult) addrEnd() time.Time {
	var end time.Time
	for _, expireTime := range self.AddrExpirations {
		if end.IsZero() || expireTime.Before(end) {
			end = expireTime
		}
	}
	return end
}

// follow has this answer, before it is cached, keep to the addresses that dials
// of the name already use: those previous had, or of those the ones it kept
// itself. previous is the answer it replaces, which had its resolution ahead of
// its end. With none of them left the site answers with other addresses each
// time, and a resolution ahead of this answer's end would only move it sooner,
// so it gets none: such a site moves early once, not each time. A later answer
// that shares an address gets one again.
func (self *DohResult) follow(previous *DohResult) {
	if len(previous.AddrExpirations) == 0 || len(self.AddrExpirations) == 0 {
		return
	}
	used := previous.kept
	if len(used) == 0 {
		used = previous.Addrs()
	}
	gone := func(addr netip.Addr) bool {
		_, ok := self.AddrExpirations[addr]
		return !ok
	}
	self.failed = slices.DeleteFunc(slices.Clone(previous.failed), gone)
	kept := slices.DeleteFunc(slices.Clone(used), gone)
	if len(kept) == 0 {
		self.refreshTaken = true
	} else if len(kept) < len(self.AddrExpirations) {
		self.kept = kept
	}
}

// The addresses a dial tries before the answer's others: the kept ones but those
// whose last connect failed, which take their drawn place among the others
// until one connects again. Read under the cache's stateLock.
func (self *DohResult) firstAddrs() []netip.Addr {
	if len(self.kept) == 0 || len(self.failed) == 0 {
		return self.kept
	}
	return slices.DeleteFunc(slices.Clone(self.kept), func(addr netip.Addr) bool {
		return slices.Contains(self.failed, addr)
	})
}

// dialed notes how the last connect of host to addr went (DohResult.failed).
func (self *DohCache) dialed(host string, addr netip.Addr, connected bool) {
	if self.settings.RefreshAheadFraction <= 0 {
		return
	}
	recordType := "A"
	if addr.Is6() {
		recordType = "AAAA"
	}
	q := NewDohKey(recordType, host)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	r := self.queryResultExpiration[q]
	if r == nil {
		return
	}
	if _, ok := r.AddrExpirations[addr]; !ok {
		return
	}
	index := slices.Index(r.failed, addr)
	if connected && 0 <= index {
		r.failed = slices.Delete(r.failed, index, index+1)
	} else if !connected && index < 0 {
		r.failed = append(r.failed, addr)
	}
}

// takeRefreshLocked claims the one resolution ahead of the end of r, the
// cached answer of q that serves a lookup now, and returns its flight for
// refresh to run. nil when it isn't due, was claimed before, or would take
// more than its share: another one runs, or no resolution slot is free. The
// flight is the key's single flight, so no lookup resolves the name beside it.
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

// refresh runs the claimed resolution of q in the background until oldEnd, the
// end of the old answer, and within RequestTimeout, the cache's lifetime and the
// network path it starts on. Addresses replace the cached ones as any
// resolution's do. Without them the old answer serves until its end (resolve).
// The end cancels the resolution, as a caller that leaves does, and is no
// deadline that the servers missed. A lookup that joined the flight at that
// moment resolves for itself.
func (self *DohCache) refresh(q DohKey, fl *dohFlight, oldEnd time.Time) {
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
		defer time.AfterFunc(time.Until(oldEnd), cancel).Stop()
		fl.setResult(self.resolve(ctx, q, time.Now()))
	})
}

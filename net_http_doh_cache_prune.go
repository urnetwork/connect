package connect

// Drops a DohCache's expired answers while nothing is stored. A store prunes
// the cache (DohCache.pruneCacheLocked), but an idle device's cache, or a
// fallback's after its window, may never store again, and each answer it keeps
// holds its memory and its charge to the owner's dns memory target
// (DohSettings.MemoryTarget). One timer per cache goes by the answers' own
// expiry: it is armed while the cache keeps an answer, never later than the
// first moment one is due (DohResult.pruneTime), and stopped when the cache is
// emptied or closed. A timer rather than a goroutine, so a cache that waits
// holds no stack, and one with no answer never wakes.
//
// The runtime can keep a stopped timer until the moment it was armed for, and
// all that its function reaches with it: for a closed cache its owner, on a
// device the UpgradeMux and the multi client behind it, for the time to live of
// an answer. So the timer reaches the cache through a pointer that Close clears.

import (
	"sync/atomic"
	"time"
)

// Has pruneTimer fire no later than pruneTime, when an answer the cache now
// keeps is due. Every kept answer passes here, and one that leaves early only
// leaves the timer early, so the timer is never late for any.
func (self *DohCache) armPruneLocked(pruneTime time.Time) {
	if !self.pruneTimerTime.IsZero() && !pruneTime.Before(self.pruneTimerTime) {
		return
	}
	self.pruneTimerTime = pruneTime
	// a moment already past fires at once
	timeout := time.Until(pruneTime)
	if self.pruneTimer == nil {
		pruneCache := &atomic.Pointer[DohCache]{}
		pruneCache.Store(self)
		self.pruneCache = pruneCache
		self.pruneTimer = time.AfterFunc(timeout, func() {
			if cache := pruneCache.Load(); cache != nil {
				cache.pruneExpired()
			}
		})
	} else {
		self.pruneTimer.Reset(timeout)
	}
}

// A firing that already waits on the lock finds the cache as it is then.
func (self *DohCache) stopPruneLocked() {
	if self.pruneTimer != nil {
		self.pruneTimer.Stop()
	}
	self.pruneTimerTime = time.Time{}
}

// Stops the timer of a cache that keeps no answer any more, and has it let go of
// the cache.
func (self *DohCache) closePruneLocked() {
	self.stopPruneLocked()
	if self.pruneCache != nil {
		self.pruneCache.Store(nil)
	}
}

// Drops the answers that are due and arms pruneTimer for the first of the
// rest. The prune keeps only answers due after its now, so every firing is
// followed by one at a later moment or by none: at most one for each answer
// stored.
func (self *DohCache) pruneExpired() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.stopPruneLocked()
	self.pruneCacheLocked(time.Now(), 0)
	for _, result := range self.queryResultExpiration {
		self.armPruneLocked(result.pruneTime(self.settings.MissExpiration))
	}
}

// The first moment the answer is neither Valid, for the cache's
// missExpiration, nor staleUsable, when the cache drops it: the later of the
// first moments it is not the one and not the other, neither of which it
// becomes again. The zero time for an answer that is never either.
func (self *DohResult) pruneTime(missExpiration time.Duration) time.Time {
	// Valid includes the moment of expiration, staleUsable excludes its bound
	var invalidTime time.Time
	var unusableTime time.Time
	if self.Response != nil && !self.Miss {
		invalidTime = self.Expiration.Add(time.Nanosecond)
		unusableTime = self.Expiration.Add(dohStaleServeBound)
	} else if len(self.AddrExpirations) == 0 {
		if self.Miss {
			if 0 < self.MissExpiration && self.MissExpiration < missExpiration {
				missExpiration = self.MissExpiration
			}
			invalidTime = self.Time.Add(missExpiration + time.Nanosecond)
		}
	} else {
		var earliest time.Time
		var latest time.Time
		for _, expireTime := range self.AddrExpirations {
			if earliest.IsZero() || expireTime.Before(earliest) {
				earliest = expireTime
			}
			if latest.Before(expireTime) {
				latest = expireTime
			}
		}
		invalidTime = earliest.Add(time.Nanosecond)
		if self.Response == nil {
			unusableTime = latest.Add(dohStaleServeBound)
		}
	}
	if invalidTime.Before(unusableTime) {
		return unusableTime
	}
	return invalidTime
}

package connect

// The moment a cached answer is due (DohResult.pruneTime), which both a
// store's prune and the cache's prune timer go by, and the timer's life. That
// an idle cache gives its answers and their charge back is
// TestDohCacheIdleDropsExpiredAnswersAndTheirCharge.

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// For every shape of answer the cache keeps, and the degenerate ones besides,
// an answer is due at a moment exactly when it is neither Valid nor
// staleUsable then: at each edge of its validity and its stale use, the
// nanosecond before it and the nanosecond after, from its store on.
func TestDohResultPruneTimeIsWhenNeitherValidNorStaleUsable(t *testing.T) {
	storeTime := time.Now()
	missExpiration := 300 * time.Second
	firstAddr := netip.MustParseAddr("192.0.2.1")
	secondAddr := netip.MustParseAddr("192.0.2.2")
	response := []byte{0}
	results := []struct {
		label  string
		result *DohResult
	}{
		{"addresses", &DohResult{Time: storeTime, AddrExpirations: map[netip.Addr]time.Time{
			firstAddr:  storeTime.Add(60 * time.Second),
			secondAddr: storeTime.Add(600 * time.Second),
		}}},
		{"one address", &DohResult{Time: storeTime, AddrExpirations: map[netip.Addr]time.Time{
			firstAddr: storeTime.Add(30 * time.Second),
		}}},
		{"miss", &DohResult{Time: storeTime, Miss: true}},
		{"lone miss", &DohResult{Time: storeTime, Miss: true, MissExpiration: 30 * time.Second}},
		{"miss longer than the cache's", &DohResult{Time: storeTime, Miss: true, MissExpiration: 900 * time.Second}},
		{"raw answer", &DohResult{Time: storeTime, Response: response, Expiration: storeTime.Add(120 * time.Second)}},
		{"raw miss", &DohResult{Time: storeTime, Response: response, Miss: true}},
		{"raw miss with addresses", &DohResult{Time: storeTime, Response: response, Miss: true, AddrExpirations: map[netip.Addr]time.Time{
			firstAddr: storeTime.Add(45 * time.Second),
		}}},
		{"neither addresses nor a miss", &DohResult{Time: storeTime}},
	}
	// every edge any of the answers has, each with the moments beside it
	edges := []time.Time{storeTime}
	for _, offset := range []time.Duration{30 * time.Second, 45 * time.Second, 60 * time.Second, 120 * time.Second, missExpiration, 600 * time.Second, 900 * time.Second} {
		edges = append(edges, storeTime.Add(offset), storeTime.Add(offset+dohStaleServeBound))
	}
	for _, c := range results {
		pruneTime := c.result.pruneTime(missExpiration, dohStaleServeBound)
		for _, edge := range append(edges, pruneTime) {
			for _, now := range []time.Time{edge.Add(-time.Nanosecond), edge, edge.Add(time.Nanosecond)} {
				if now.Before(storeTime) {
					continue
				}
				drop := !c.result.Valid(now, missExpiration) && !c.result.staleUsable(now, dohStaleServeBound)
				if due := !now.Before(pruneTime); due != drop {
					t.Errorf("%s at %s: due %t at its prune time %s, but neither valid nor stale-usable %t", c.label, now.Sub(storeTime), due, pruneTime.Sub(storeTime), drop)
				}
			}
		}
	}
}

// The timer fires for the first answer due, whatever order they were stored
// in; an answer the caps evicted leaves it early, which drops nothing and
// keeps the rest to their own moments; and it is stopped, not only idle, once
// the last answer goes, on ShedMemory and on Close, after which a store arms
// nothing.
func TestDohCachePruneTimerFollowsTheKeptAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newDohCacheTargetTestCache(t, NewMemoryTarget(mib(1)), &atomic.Int32{}, func(settings *DohSettings) {
			settings.CacheMaxEntries = 2
		})
		defer cache.Close()
		startTime := time.Now()
		store := func(name string, ttl time.Duration) {
			now := time.Now()
			cache.stateLock.Lock()
			defer cache.stateLock.Unlock()
			cache.storeLocked(NewDohKey("A", name), &DohResult{
				Time:            now,
				AddrExpirations: map[netip.Addr]time.Time{netip.MustParseAddr("192.0.2.1"): now.Add(ttl)},
			}, now)
		}
		check := func(label string, wantEntryCount int) {
			t.Helper()
			synctest.Wait()
			entryCount, _ := dohCacheTargetTestCached(cache)
			if entryCount != wantEntryCount {
				t.Fatalf("%s: the cache keeps %d answers, want %d", label, entryCount, wantEntryCount)
			}
			cache.stateLock.Lock()
			defer cache.stateLock.Unlock()
			if armed := !cache.pruneTimerTime.IsZero(); armed != (0 < wantEntryCount) {
				t.Fatalf("%s: the prune timer is armed %t with %d answers", label, armed, entryCount)
			}
			if wantEntryCount == 0 && cache.pruneTimer.Stop() {
				t.Fatalf("%s: the prune timer still ran with no answer", label)
			}
		}
		sleepUntil := func(offset time.Duration) {
			time.Sleep(time.Until(startTime.Add(offset)))
		}

		store("long.example", 600*time.Second)
		store("short.example", 60*time.Second)
		sleepUntil(60*time.Second + dohStaleServeBound - time.Nanosecond)
		check("before the shorter answer is due", 2)
		sleepUntil(60*time.Second + dohStaleServeBound)
		check("the shorter answer due", 1)

		// at 400 and 401 seconds: the second store evicts long.example, which
		// the timer is armed for
		sleepUntil(400 * time.Second)
		store("second.example", 900*time.Second)
		sleepUntil(401 * time.Second)
		store("third.example", 1200*time.Second)
		check("evicted", 2)
		sleepUntil(600*time.Second + dohStaleServeBound)
		check("the evicted answer's moment", 2)
		sleepUntil(1300*time.Second + dohStaleServeBound)
		check("the second answer due", 1)
		sleepUntil(1601*time.Second + dohStaleServeBound)
		check("the last answer due", 0)

		store("shed.example", 60*time.Second)
		check("stored again", 1)
		cache.ShedMemory()
		check("shed", 0)

		store("closed.example", 60*time.Second)
		check("stored after the shed", 1)
		cache.Close()
		check("closed", 0)
		store("late.example", 60*time.Second)
		check("stored after the close", 0)
	})
}

// An answer's lifetime runs on while the host sleeps. After a sleep past it the
// answer is not fresh, whatever its kind; past the stale bound it is not served
// at all, and the cache drops it. A nap within the lifetime leaves the rest of
// it, and a wall clock set back does not lengthen it.
func TestDohAnswerExpiresWhileTheHostSleeps(t *testing.T) {
	const ttl = 60 * time.Second
	const missExpiration = 60 * time.Second
	hostClock := newTestHostClock(t)
	storeTime := hostClock.Now()
	results := []struct {
		label  string
		result *DohResult
		// what may be served past its lifetime, for the bound
		stale bool
	}{
		{"address", &DohResult{Time: storeTime, AddrExpirations: map[netip.Addr]time.Time{
			netip.MustParseAddr("192.0.2.1"): storeTime.Add(ttl),
		}}, true},
		{"raw answer", &DohResult{Time: storeTime, Response: []byte{0}, Expiration: storeTime.Add(ttl)}, true},
		{"miss", &DohResult{Time: storeTime, Miss: true}, false},
	}
	steps := []struct {
		name   string
		move   func()
		valid  bool
		usable bool
		// the address's remaining lifetime
		remaining time.Duration
	}{
		{"at once", func() {}, true, true, ttl},
		{"a nap within the lifetime", func() { hostClock.sleep(ttl / 2) }, true, true, ttl / 2},
		{"a sleep past the lifetime", func() { hostClock.sleep(ttl) }, false, true, 0},
		{"the wall clock set back", func() { hostClock.awake(ttl + time.Second); hostClock.setBack(time.Hour) }, false, true, 0},
		{"a sleep past the stale bound", func() { hostClock.sleep(time.Hour + dohStaleServeBound) }, false, false, 0},
	}
	for _, step := range steps {
		step.move()
		now := hostClock.Now()
		for _, c := range results {
			if valid := c.result.Valid(now, missExpiration); valid != step.valid {
				t.Errorf("%s, %s: valid %t, want %t", step.name, c.label, valid, step.valid)
			}
			usable := c.stale && step.usable
			if got := c.result.staleUsable(now, dohStaleServeBound); got != usable {
				t.Errorf("%s, %s: stale-usable %t, want %t", step.name, c.label, got, usable)
			}
			// the cache keeps what may still be served, and nothing else
			if keep := hostBefore(now, c.result.pruneTime(missExpiration, dohStaleServeBound)); keep != (step.valid || usable) {
				t.Errorf("%s, %s: kept %t, want %t", step.name, c.label, keep, step.valid || usable)
			}
		}
		if remaining := results[0].result.remainingTtl(now); remaining != uint32(step.remaining/time.Second) {
			t.Errorf("%s: %ds of lifetime left, want %s", step.name, remaining, step.remaining)
		}
	}
}

package connect

// Resolutions ahead of a cached answer's end (net_http_doh_refresh.go), on a
// synthetic resolver and a synthetic clock.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// How long the synthetic resolver takes for each answer.
const dohRefreshTestDelay = 200 * time.Millisecond

// A synthetic resolver behind a cache. Its request number n, from 1, is
// answered with the address 198.51.100.n for ttl seconds, or with answers[n-1]
// where set. It fails while failing is set, and gets no answer at all if it
// began while hanging was.
type dohRefreshTestResolver struct {
	cache        *DohCache
	requestCount atomic.Int32
	ttl          atomic.Uint32
	failing      atomic.Bool
	hanging      atomic.Bool
	hosts        chan string
	// set before the first lookup
	answers [][]netip.Addr
}

// The resolver and a cache that asks only it, at the user's own server url.
func newDohRefreshTestResolver(t *testing.T, fraction float64) *dohRefreshTestResolver {
	t.Helper()
	resolver := &dohRefreshTestResolver{hosts: make(chan string, 64)}
	resolver.ttl.Store(300)
	resolver.cache = newDohCacheTargetTestCache(t, nil, &atomic.Int32{}, func(settings *DohSettings) {
		settings.RefreshAheadFraction = fraction
		settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{"https://192.0.2.77/dns-query"}
	})
	resolver.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		index := resolver.requestCount.Add(1)
		resolver.hosts <- request.URL.Host
		if resolver.hanging.Load() {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		select {
		case <-time.After(dohRefreshTestDelay):
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		if resolver.failing.Load() {
			return nil, errors.New("the resolver is away")
		}
		var p dnsmessage.Parser
		header, err := p.Start(testingDohRequestQuery(t, request))
		if err != nil {
			return nil, err
		}
		question, err := p.Question()
		if err != nil {
			return nil, err
		}
		addrs := dohRefreshTestAddrs(byte(index))
		if int(index) <= len(resolver.answers) {
			addrs = resolver.answers[index-1]
		}
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Content-Type", "application/dns-message")
		recorder.Write(dnsFailoverResponse(t, header.ID, question, dnsFailoverAnswer{
			addrs: addrs,
			ttl:   resolver.ttl.Load(),
		}))
		response := recorder.Result()
		response.Request = request
		return response, nil
	})
	return resolver
}

// The addresses 198.51.100.n of each last byte n.
func dohRefreshTestAddrs(lasts ...byte) []netip.Addr {
	addrs := make([]netip.Addr, 0, len(lasts))
	for _, last := range lasts {
		addrs = append(addrs, netip.AddrFrom4([4]byte{198, 51, 100, last}))
	}
	return addrs
}

// The order in which a dial of the name would try the answer's addresses, when
// the draw puts the one at index lead first.
func (self *dohRefreshTestResolver) order(t *testing.T, lead int) []netip.Addr {
	t.Helper()
	ctx := withDialAddrRandom(t.Context(), leadDialAddrRandom{lead: lead})
	addrs, err := resolveFirstDohDialAddrs(ctx, self.cache, "udp4", "shop.example")
	if err != nil {
		t.Fatalf("no address to dial: %v", err)
	}
	return addrs
}

// Dials the name under the same draw and returns the addresses tried, in the
// order of their launch. Every address connects but dead, whose attempts end as
// fail does.
func (self *dohRefreshTestResolver) dial(t *testing.T, lead int, dead netip.Addr, fail func(ctx context.Context) error) []netip.Addr {
	t.Helper()
	var stateLock sync.Mutex
	var attempts []netip.Addr
	ctx := withDialAddrRandom(t.Context(), leadDialAddrRandom{lead: lead})
	conn, err := dialDohAddrsRace(ctx, self.cache, "tcp4", "shop.example", 0, DefaultDialFallbackDelay, func(ctx context.Context, addr netip.Addr) (net.Conn, error) {
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			attempts = append(attempts, addr)
		}()
		if addr == dead {
			return nil, fail(ctx)
		}
		client, peer := net.Pipe()
		peer.Close()
		return client, nil
	})
	if err != nil {
		t.Fatalf("the dial failed: %v", err)
	}
	conn.Close()
	return attempts
}

// Looks the name up and requires the answer of request number index, or no
// answer for 0, after exactly wait.
func (self *dohRefreshTestResolver) check(t *testing.T, label string, index byte, wait time.Duration) {
	t.Helper()
	startTime := time.Now()
	addrs, _ := self.cache.QueryResult(context.Background(), "A", "shop.example")
	var want []netip.Addr
	if index != 0 {
		want = []netip.Addr{netip.AddrFrom4([4]byte{198, 51, 100, index})}
	}
	if !slices.Equal(addrs, want) {
		t.Errorf("%s: answered %v, want %v", label, addrs, want)
	}
	if elapsed := time.Since(startTime); elapsed != wait {
		t.Errorf("%s: waited %s, want %s", label, elapsed, wait)
	}
}

// Requires the count of requests the resolver has received, once nothing moves.
func (self *dohRefreshTestResolver) checkRequestCount(t *testing.T, label string, want int32) {
	t.Helper()
	synctest.Wait()
	if requestCount := self.requestCount.Load(); requestCount != want {
		t.Errorf("%s: the resolver got %d requests, want %d", label, requestCount, want)
	}
}

// A name in steady use never makes a lookup wait at the end of its answer's
// lifetime: the lookup in the last quarter is answered at once and has the next
// answer fetched. Without the fraction the first lookup after the end waits.
func TestDohCacheRefreshesAnAnswerInUseBeforeItsEnd(t *testing.T) {
	for _, c := range []struct {
		label     string
		fraction  float64
		wait      time.Duration
		refreshed int32
	}{
		{"without a refresh", 0, dohRefreshTestDelay, 1},
		{"with a refresh", 0.25, 0, 2},
	} {
		t.Run(c.label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resolver := newDohRefreshTestResolver(t, c.fraction)
				defer resolver.cache.Close()
				startTime := time.Now()
				sleepUntil := func(offset time.Duration) {
					time.Sleep(time.Until(startTime.Add(offset)))
				}
				resolver.check(t, "first", 1, dohRefreshTestDelay)
				sleepUntil(224 * time.Second)
				resolver.check(t, "before the last quarter", 1, 0)
				resolver.checkRequestCount(t, "before the last quarter", 1)
				sleepUntil(226 * time.Second)
				resolver.check(t, "in the last quarter", 1, 0)
				time.Sleep(time.Second)
				resolver.checkRequestCount(t, "after the last quarter's lookup", c.refreshed)
				sleepUntil(301 * time.Second)
				resolver.check(t, "after the end", 2, c.wait)
				resolver.checkRequestCount(t, "after the end", 2)
				for len(resolver.hosts) != 0 {
					if host := <-resolver.hosts; host != "192.0.2.77" {
						t.Errorf("asked %s, not the user's own resolver", host)
					}
				}
			})
		})
	}
}

// The new answer lives as long as the resolver says, counted from its own
// resolution, not from the old answer's end.
func TestDohCacheRefreshTakesTheNewAnswersLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := newDohRefreshTestResolver(t, 0.25)
		defer resolver.cache.Close()
		resolver.check(t, "first", 1, dohRefreshTestDelay)
		time.Sleep(280 * time.Second)
		resolver.ttl.Store(60)
		refreshTime := time.Now()
		resolver.check(t, "in the last quarter", 1, 0)
		time.Sleep(time.Second)
		synctest.Wait()
		resolver.cache.stateLock.Lock()
		defer resolver.cache.stateLock.Unlock()
		r := resolver.cache.queryResultExpiration[NewDohKey("A", "shop.example")]
		end := r.AddrExpirations[netip.MustParseAddr("198.51.100.2")]
		if lifetime := end.Sub(refreshTime); lifetime != 60*time.Second {
			t.Errorf("the new answer lives %s from its resolution, want 60s", lifetime)
		}
	})
}

// A name nobody asks for is not resolved again, however long it stays cached.
func TestDohCacheLeavesAnIdleAnswerToEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := newDohRefreshTestResolver(t, 0.25)
		defer resolver.cache.Close()
		resolver.check(t, "first", 1, dohRefreshTestDelay)
		time.Sleep(time.Hour)
		resolver.checkRequestCount(t, "after an idle hour", 1)
		resolver.check(t, "after an idle hour", 2, dohRefreshTestDelay)
	})
}

// A resolution ahead of the end that fails is not repeated, leaves the answer
// to serve until its end, and never serves it past that by itself.
func TestDohCacheRefreshThatFailsChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := newDohRefreshTestResolver(t, 0.25)
		defer resolver.cache.Close()
		startTime := time.Now()
		resolver.check(t, "first", 1, dohRefreshTestDelay)
		resolver.failing.Store(true)
		time.Sleep(time.Until(startTime.Add(240 * time.Second)))
		resolver.check(t, "in the last quarter", 1, 0)
		time.Sleep(time.Second)
		synctest.Wait()
		failedCount := resolver.requestCount.Load()
		if failedCount < 2 {
			t.Fatalf("no resolution ahead of the end (%d requests)", failedCount)
		}
		for range 10 {
			time.Sleep(5 * time.Second)
			resolver.check(t, "after the failure", 1, 0)
		}
		resolver.checkRequestCount(t, "after the failure", failedCount)
		resolver.failing.Store(false)
		time.Sleep(time.Until(startTime.Add(301 * time.Second)))
		resolver.check(t, "after the end", byte(failedCount+1), dohRefreshTestDelay)
	})
}

// No lookup waits for the resolution ahead of the end: once the old answer has
// ended, one waits for its own, whatever became of the other.
func TestDohCacheLookupAfterTheEndWaitsForItsOwnResolution(t *testing.T) {
	for _, c := range []struct {
		label string
		// the last lookup in the old answer's lifetime, before its end
		ahead time.Duration
		// what the resolution it starts meets
		meet func(resolver *dohRefreshTestResolver)
	}{
		{"it is halfway", dohRefreshTestDelay / 2, func(*dohRefreshTestResolver) {}},
		{"it failed", 10 * time.Second, func(resolver *dohRefreshTestResolver) { resolver.failing.Store(true) }},
		{"it hangs", 10 * time.Second, func(resolver *dohRefreshTestResolver) { resolver.hanging.Store(true) }},
	} {
		t.Run(c.label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resolver := newDohRefreshTestResolver(t, 0.25)
				defer resolver.cache.Close()
				startTime := time.Now()
				resolver.check(t, "first", 1, dohRefreshTestDelay)
				time.Sleep(time.Until(startTime.Add(300*time.Second - c.ahead)))
				c.meet(resolver)
				resolver.check(t, "in the last quarter", 1, 0)
				time.Sleep(time.Until(startTime.Add(300*time.Second + time.Millisecond)))
				synctest.Wait()
				earlyCount := resolver.requestCount.Load()
				if earlyCount < 2 {
					t.Fatalf("no resolution ahead of the end (%d requests)", earlyCount)
				}
				resolver.failing.Store(false)
				resolver.hanging.Store(false)
				resolver.check(t, "after the end", byte(earlyCount+1), dohRefreshTestDelay)
				resolver.checkRequestCount(t, "after the end", earlyCount+1)
			})
		})
	}
}

// A resolver that says ahead of the end that the name has no address takes none
// away that is still good. After the end its word counts as for any lookup.
func TestDohCacheRefreshTakesNoGoodAddressAway(t *testing.T) {
	for _, c := range []struct {
		label string
		third []netip.Addr
		index byte
	}{
		{"the address is back at the end", dohRefreshTestAddrs(3), 3},
		{"the name is gone at the end", dohRefreshTestAddrs(), 0},
	} {
		t.Run(c.label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resolver := newDohRefreshTestResolver(t, 0.25)
				defer resolver.cache.Close()
				resolver.answers = [][]netip.Addr{dohRefreshTestAddrs(1), dohRefreshTestAddrs(), c.third}
				startTime := time.Now()
				resolver.check(t, "first", 1, dohRefreshTestDelay)
				time.Sleep(time.Until(startTime.Add(240 * time.Second)))
				resolver.check(t, "in the last quarter", 1, 0)
				for range 11 {
					time.Sleep(5 * time.Second)
					resolver.check(t, "after the empty answer", 1, 0)
				}
				resolver.checkRequestCount(t, "after the empty answer", 2)
				time.Sleep(time.Until(startTime.Add(301 * time.Second)))
				resolver.check(t, "after the end", c.index, dohRefreshTestDelay)
				resolver.checkRequestCount(t, "after the end", 3)
			})
		})
	}
}

// Resolutions ahead of the end take no more than their share: one runs at a
// time, and none starts while every resolution slot is taken. The answer keeps
// its turn for a later lookup.
func TestDohCacheRefreshTakesOnlyAFreeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := newDohRefreshTestResolver(t, 0.25)
		cache := resolver.cache
		defer cache.Close()
		resolver.check(t, "first", 1, dohRefreshTestDelay)
		time.Sleep(240 * time.Second)

		for range cap(cache.resolveSem) {
			cache.resolveSem <- struct{}{}
		}
		resolver.check(t, "with no free slot", 1, 0)
		resolver.checkRequestCount(t, "with no free slot", 1)
		for range cap(cache.resolveSem) {
			<-cache.resolveSem
		}

		setRefreshing := func(refreshing bool) {
			cache.stateLock.Lock()
			defer cache.stateLock.Unlock()
			cache.refreshing = refreshing
		}
		setRefreshing(true)
		resolver.check(t, "beside another one", 1, 0)
		resolver.checkRequestCount(t, "beside another one", 1)
		setRefreshing(false)

		resolver.check(t, "with a free slot", 1, 0)
		resolver.checkRequestCount(t, "with a free slot", 2)
		time.Sleep(time.Second)
		synctest.Wait()
		if slotCount := len(cache.resolveSem); slotCount != 0 {
			t.Errorf("%d resolution slots are still taken", slotCount)
		}
	})
}

// Close ends a resolution ahead of the end and waits for it, and none starts
// after it.
func TestDohCacheCloseEndsARefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := newDohRefreshTestResolver(t, 0.25)
		resolver.check(t, "first", 1, dohRefreshTestDelay)
		time.Sleep(240 * time.Second)
		resolver.check(t, "in the last quarter", 1, 0)
		resolver.checkRequestCount(t, "in the last quarter", 2)
		startTime := time.Now()
		resolver.cache.Close()
		if elapsed := time.Since(startTime); elapsed != 0 {
			t.Errorf("Close waited %s for the resolver", elapsed)
		}
		synctest.Wait()
		resolver.cache.stateLock.Lock()
		defer resolver.cache.stateLock.Unlock()
		if resolver.cache.refreshing || len(resolver.cache.inflight) != 0 || len(resolver.cache.resolveSem) != 0 {
			t.Errorf("after Close: refreshing %t, %d flights, %d slots", resolver.cache.refreshing, len(resolver.cache.inflight), len(resolver.cache.resolveSem))
		}
	})
}

// Requires that dials begin at each address of want, over the draws, and at no
// other, and that every draw has the whole answer in its order.
func (self *dohRefreshTestResolver) checkFirst(t *testing.T, label string, answer []netip.Addr, want []netip.Addr) {
	t.Helper()
	firsts := []netip.Addr{}
	for lead := range len(answer) {
		order := self.order(t, lead)
		if !answerOrderSameAddrs(order, answer) {
			t.Fatalf("%s: a dial would try %v, want each of %v once", label, order, answer)
		}
		if !answerOrderSameAddrs(order[:len(want)], want) {
			t.Errorf("%s: a dial would try %v first, want %v before the others", label, order[:len(want)], want)
		}
		if !slices.Contains(firsts, order[0]) {
			firsts = append(firsts, order[0])
		}
	}
	if !answerOrderSameAddrs(firsts, want) {
		t.Errorf("%s: the dials begin at %v, want them spread over %v", label, firsts, want)
	}
}

// After a resolution ahead of the end, dials go on using the addresses they
// used before, while the site still answers with one of them: whatever the
// order drawn, the new addresses come after those. Dials still spread over all
// the addresses in use, and have every address of the answer to fall back to.
// An answer without any address in use moves them all, and is then left to its
// end, so a site that answers with others each time moves early only once.
func TestDohCacheRefreshKeepsTheAddressesInUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := newDohRefreshTestResolver(t, 0.25)
		defer resolver.cache.Close()
		steps := []struct {
			label  string
			answer []netip.Addr
			first  []netip.Addr
			moved  bool
		}{
			{"the first answer", dohRefreshTestAddrs(1, 2, 3, 4), dohRefreshTestAddrs(1, 2, 3, 4), false},
			{"the same addresses", dohRefreshTestAddrs(1, 2, 3, 4), dohRefreshTestAddrs(1, 2, 3, 4), false},
			{"two addresses replaced", dohRefreshTestAddrs(3, 4, 5, 6), dohRefreshTestAddrs(3, 4), false},
			{"one of the two replaced", dohRefreshTestAddrs(4, 5, 6, 7), dohRefreshTestAddrs(4), false},
			{"none left of those in use", dohRefreshTestAddrs(5, 6, 8), dohRefreshTestAddrs(5, 6, 8), true},
			{"one address of those", dohRefreshTestAddrs(8), dohRefreshTestAddrs(8), false},
			{"another address", dohRefreshTestAddrs(9), dohRefreshTestAddrs(9), true},
			{"another one again", dohRefreshTestAddrs(10), dohRefreshTestAddrs(10), true},
			{"the same one", dohRefreshTestAddrs(10), dohRefreshTestAddrs(10), false},
			{"the same one again", dohRefreshTestAddrs(10), dohRefreshTestAddrs(10), false},
		}
		for _, step := range steps {
			resolver.answers = append(resolver.answers, step.answer)
		}
		for i, step := range steps {
			resolver.checkFirst(t, step.label, step.answer, step.first)
			for lead := range len(step.answer) {
				if order, attempts := resolver.order(t, lead), resolver.dial(t, lead, netip.Addr{}, nil); !slices.Equal(attempts, order[:1]) {
					t.Errorf("%s: a dial tried %v, want %v alone", step.label, attempts, order[0])
				}
			}
			resolver.checkRequestCount(t, step.label, int32(i+1))
			// one more dial in the last quarter, still on this answer
			time.Sleep(240 * time.Second)
			resolver.order(t, 0)
			time.Sleep(time.Second)
			if step.moved {
				resolver.checkRequestCount(t, step.label+", in the last quarter", int32(i+1))
				time.Sleep(60 * time.Second)
			} else {
				resolver.checkRequestCount(t, step.label+", in the last quarter", int32(i+2))
			}
		}
	})
}

// An address in use that no longer connects isn't tried before the others: once
// a dial had to fall back from it, whether it refused or stayed silent, it takes
// its drawn place among them, also in the next answer. Once it connects again it
// comes first again.
func TestDohCacheRefreshGivesADeadAddressNoPreference(t *testing.T) {
	dead := dohRefreshTestAddrs(1)[0]
	for _, c := range []struct {
		label string
		fail  func(ctx context.Context) error
	}{
		{"it refuses", func(context.Context) error { return errors.New("refused by the test") }},
		{"it is silent", func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}},
	} {
		t.Run(c.label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resolver := newDohRefreshTestResolver(t, 0.25)
				defer resolver.cache.Close()
				second, third := dohRefreshTestAddrs(1, 3, 4), dohRefreshTestAddrs(1, 3, 5)
				resolver.answers = [][]netip.Addr{dohRefreshTestAddrs(1, 2), second, third}
				nextAnswer := func() {
					time.Sleep(240 * time.Second)
					resolver.order(t, 0)
					time.Sleep(time.Second)
					synctest.Wait()
				}
				resolver.order(t, 0)
				nextAnswer()
				resolver.checkFirst(t, "in use", second, []netip.Addr{dead})
				if attempts := resolver.dial(t, 0, dead, c.fail); len(attempts) != 2 || attempts[0] != dead {
					t.Fatalf("a dial tried %v, want %v and one more", attempts, dead)
				}
				resolver.checkFirst(t, "after a dial fell back from it", second, second)
				nextAnswer()
				resolver.checkFirst(t, "in the next answer", third, third)
				if attempts := resolver.dial(t, 0, netip.Addr{}, nil); !slices.Equal(attempts, []netip.Addr{dead}) {
					t.Fatalf("a dial tried %v, want %v alone", attempts, dead)
				}
				resolver.checkFirst(t, "after it connected again", third, []netip.Addr{dead})
			})
		})
	}
}

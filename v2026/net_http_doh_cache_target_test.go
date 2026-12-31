package connect

// The DoH answer cache's charge to its owner's dns memory target
// (DohSettings.MemoryTarget): each answer the cache keeps is charged its
// estimated bytes (dohCacheEntryByteCount) until it leaves, so the target's
// used bytes, which a device reports as its dns memory, count the cache. Each
// test runs in a synctest bubble with a synthetic DoH server behind a fake
// transport, answering documentation addresses at once.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A cache of one synthetic DoH server, charging memoryTarget, that answers an
// address question with addressCount documentation addresses and an HTTPS
// question with a raw answer of eight address hints, each for 300 seconds.
func newDohCacheTargetTestCache(t *testing.T, memoryTarget *MemoryTarget, addressCount *atomic.Int32, configure func(settings *DohSettings)) *DohCache {
	t.Helper()
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.DohServerStagger = 0
	settings.MemoryTarget = memoryTarget
	settings.RequestTimeout = 30 * time.Second
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{"https://192.0.2.51/dns-query"},
	}
	configure(settings)
	cache := NewDohCache(settings)
	cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		var p dnsmessage.Parser
		header, err := p.Start(testingDohRequestQuery(t, request))
		if err != nil {
			return nil, err
		}
		question, err := p.Question()
		if err != nil {
			return nil, err
		}
		var response []byte
		if question.Type == dnsTypeHttps {
			response = memoryBoundDohHttpsResponse(t, header.ID, question, 8)
		} else {
			addrs := []netip.Addr{}
			for index := range int(addressCount.Load()) {
				addrs = append(addrs, netip.AddrFrom4([4]byte{198, 51, 100, byte(index)}))
			}
			response = dnsFailoverResponse(t, header.ID, question, dnsFailoverAnswer{addrs: addrs, ttl: 300})
		}
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Content-Type", "application/dns-message")
		recorder.Write(response)
		result := recorder.Result()
		result.Request = request
		return result, nil
	})
	// as in newMemoryBoundDohCache
	cache.remoteClient.httpClient.Timeout = 0
	return cache
}

// The cached answers' count and estimated bytes.
func dohCacheTargetTestCached(cache *DohCache) (int, ByteCount) {
	cache.stateLock.Lock()
	defer cache.stateLock.Unlock()
	return len(cache.queryResultExpiration), dohCacheBytesTestByteCount(cache)
}

// Resolves name for A, answered at once, and returns how long it took.
func dohCacheTargetTestResolve(t *testing.T, cache *DohCache, name string) time.Duration {
	t.Helper()
	startTime := time.Now()
	addrs, authoritative := cache.QueryResult(context.Background(), "A", name)
	if len(addrs) == 0 || !authoritative {
		t.Fatalf("%s was not answered (%d addresses, authoritative %t)", name, len(addrs), authoritative)
	}
	return time.Since(startTime)
}

// The device reports its dns target's used bytes as its dns memory (sdk
// DeviceLocal.MemoryUsed().DnsByteCount), and the cache sizes its answers
// inside that target (CacheMaxByteCount, NewUpgradeMux), but the answers were
// never charged to it: a tunnel cache at the iOS packet tunnel's dns share,
// filled to its 1,024 answers, held about 400 KiB while the target reported 0
// bytes used, so the answers and the in-flight requests together could reach
// 1.6 times the target. Each kept answer is now charged its estimated bytes
// while the cache keeps it: once no request is in flight the target's used
// bytes are the sum of the answers' estimates, whichever way an answer
// enters or leaves (a resolution, a raw forward, the caps' evictions, a
// replaced answer, an expired one dropped or pruned, a shed), and nothing
// once the cache is closed.
func TestDohCacheChargesItsAnswersToTheDnsTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
		addressCount := &atomic.Int32{}
		addressCount.Store(2)
		// sized as the mux sizes its tunnel cache (tunnelDohSettings)
		cache := newDohCacheTargetTestCache(t, target, addressCount, func(settings *DohSettings) {
			settings.CacheMaxEntries = dnsTargetCacheEntries(target.Capacity(), 1024)
			settings.CacheMaxByteCount = dnsTargetCacheByteCount(target.Capacity(), settings.CacheMaxByteCount, 2)
		})
		cacheClosed := false
		defer func() {
			if !cacheClosed {
				cache.Close()
			}
		}()
		check := func(label string) (int, ByteCount) {
			t.Helper()
			synctest.Wait()
			entryCount, byteCount := dohCacheTargetTestCached(cache)
			if used := target.Used(); used != byteCount {
				t.Fatalf("%s: the dns target has %d bytes used while the cache keeps %d answers of %d bytes", label, used, entryCount, byteCount)
			}
			return entryCount, byteCount
		}

		// more answers than the cache keeps: the caps evict the oldest
		const nameCount = 1280
		for index := range nameCount {
			// a millisecond apart: time stands still in the bubble, and the
			// caps evict the oldest answer first
			time.Sleep(time.Millisecond)
			name := fmt.Sprintf("charged-%04d.example", index)
			dohCacheTargetTestResolve(t, cache, name)
			if index%2 == 0 {
				if _, usable := cache.Forward(context.Background(), dnsTypeHttps, name); !usable {
					t.Fatalf("%s: the raw answer was not usable", name)
				}
			}
		}
		entryCount, byteCount := check("filled")
		t.Logf("filled: %d answers of %d bytes; the dns target of %d bytes has %d used", entryCount, byteCount, target.Capacity(), target.Used())
		if entryCount != cache.settings.CacheMaxEntries || byteCount == 0 {
			t.Fatalf("filled: the cache keeps %d answers of %d bytes, want its %d answers", entryCount, byteCount, cache.settings.CacheMaxEntries)
		}

		// past the answers' ttl, still stale-usable: a lookup of a kept name
		// resolves again and replaces its answer with a larger one
		time.Sleep(301 * time.Second)
		addressCount.Store(6)
		replacedName := fmt.Sprintf("charged-%04d.example", nameCount-1)
		dohCacheTargetTestResolve(t, cache, replacedName)
		if result := testingDohCacheEntry(cache, "A", replacedName); result == nil || len(result.AddrExpirations) != 6 {
			t.Fatal("replaced: the newer answer did not replace the kept one")
		}
		check("replaced")

		// past the stale bound: a lookup of a kept name drops its answer, and
		// the store of its new one prunes every other expired answer
		time.Sleep(dohStaleServeBound + time.Second)
		dohCacheTargetTestResolve(t, cache, fmt.Sprintf("charged-%04d.example", nameCount-2))
		if entryCount, _ := check("pruned"); entryCount != 2 {
			t.Fatalf("pruned: the cache keeps %d answers, want the replaced one and the newest", entryCount)
		}

		cache.ShedMemory()
		if entryCount, _ := check("shed"); entryCount != 0 || target.Used() != 0 {
			t.Fatalf("shed: the cache keeps %d answers and the dns target %d bytes", entryCount, target.Used())
		}

		for index := range 16 {
			dohCacheTargetTestResolve(t, cache, fmt.Sprintf("closed-%02d.example", index))
		}
		check("refilled")
		cache.Close()
		cacheClosed = true
		if used := target.Used(); used != 0 {
			t.Fatalf("closed: the dns target has %d bytes used", used)
		}
	})
}

// A full dns target never holds back the requests: two caches of one owner,
// each allowed more answers than the whole target holds, fill it until it
// refuses their answers, and both go on resolving at once. The first leaves a
// quarter of the target, more than one request's reservation
// (dohQueryReserveByteCount), free. It keeps its newest answers by evicting its
// oldest, and the second keeps its own in the part each cache has in any case
// (dohCacheKeptByteCount), so the two never pass the target. Closing each gives
// its charge back.
func TestDohCacheFullDnsTargetLeavesRoomForRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(256 * 1024)
		requestByteCount := target.Capacity() / 4
		if requestByteCount <= dohQueryReserveByteCount {
			t.Fatalf("a quarter of the %d-byte target is not more than one request's reservation", target.Capacity())
		}
		addressCount := &atomic.Int32{}
		addressCount.Store(16)
		configure := func(settings *DohSettings) {
			settings.CacheMaxEntries = 4096
			settings.CacheMaxByteCount = mib(1)
		}
		first := newDohCacheTargetTestCache(t, target, addressCount, configure)
		defer first.Close()
		second := newDohCacheTargetTestCache(t, target, addressCount, configure)
		defer second.Close()

		check := func(label string, leftByteCount ByteCount) {
			t.Helper()
			synctest.Wait()
			_, firstByteCount := dohCacheTargetTestCached(first)
			_, secondByteCount := dohCacheTargetTestCached(second)
			used := target.Used()
			if used != firstByteCount+secondByteCount {
				t.Fatalf("%s: the dns target has %d bytes used while the caches keep %d and %d bytes", label, used, firstByteCount, secondByteCount)
			}
			if target.Capacity()-leftByteCount < used {
				t.Fatalf("%s: the caches hold %d bytes of the %d-byte dns target, leaving less than %d", label, used, target.Capacity(), leftByteCount)
			}
		}

		// about three times the target in answers
		const nameCount = 600
		for index := range nameCount {
			time.Sleep(time.Millisecond)
			if elapsed := dohCacheTargetTestResolve(t, first, fmt.Sprintf("first-%04d.example", index)); elapsed != 0 {
				t.Fatalf("first-%04d.example waited %s for its answer", index, elapsed)
			}
		}
		check("first filled", requestByteCount)
		if testingDohCacheEntry(first, "A", fmt.Sprintf("first-%04d.example", nameCount-1)) == nil {
			t.Fatal("first filled: the newest answer was not kept")
		}
		if testingDohCacheEntry(first, "A", "first-0000.example") != nil {
			t.Fatal("first filled: the oldest answer was kept past the dns target")
		}

		for index := range 32 {
			time.Sleep(time.Millisecond)
			if elapsed := dohCacheTargetTestResolve(t, second, fmt.Sprintf("second-%02d.example", index)); elapsed != 0 {
				t.Fatalf("second-%02d.example waited %s for its answer beside a full cache", index, elapsed)
			}
			if elapsed := dohCacheTargetTestResolve(t, first, fmt.Sprintf("first-again-%02d.example", index)); elapsed != 0 {
				t.Fatalf("first-again-%02d.example waited %s for its answer in a full cache", index, elapsed)
			}
		}
		check("both filled", 0)
		if testingDohCacheEntry(second, "A", "second-31.example") == nil || testingDohCacheEntry(first, "A", "first-again-31.example") == nil {
			t.Fatal("both filled: a newest answer was not kept")
		}

		first.Close()
		check("first closed", requestByteCount)
		second.Close()
		if used := target.Used(); used != 0 {
			t.Fatalf("closed: the dns target has %d bytes used", used)
		}
	})
}

// An idle cache drops its answers once they are past their validity and the
// serve-stale bound (dohStaleServeBound), and gives their charge back to the
// owner's dns memory target, with no later store to prune them. Only a store
// pruned the cache, so an idle device, or the mux's fallback and failover
// caches after their window, kept every dead answer and its charge until the
// cache stored again, which it might never do. Answers of each shape are kept
// here: addresses, a raw HTTPS response and a miss. The miss goes once its
// miss expiration passes; the others stay, to be served stale, until the
// bound past their ttl, and go then. Nothing is stored after the first answers.
func TestDohCacheIdleDropsExpiredAnswersAndTheirCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
		addressCount := &atomic.Int32{}
		cache := newDohCacheTargetTestCache(t, target, addressCount, func(settings *DohSettings) {})
		defer cache.Close()
		check := func(label string, wantEntryCount int) {
			t.Helper()
			synctest.Wait()
			entryCount, byteCount := dohCacheTargetTestCached(cache)
			if entryCount != wantEntryCount {
				t.Fatalf("%s: the cache keeps %d answers of %d bytes, want %d", label, entryCount, byteCount, wantEntryCount)
			}
			if used := target.Used(); used != byteCount {
				t.Fatalf("%s: the dns target has %d bytes used while the cache keeps %d answers of %d bytes", label, used, entryCount, byteCount)
			}
		}

		// no address: an authoritative miss (NODATA), kept for MissExpiration
		const missName = "idle-miss.example"
		if addrs, authoritative := cache.QueryResult(context.Background(), "A", missName); len(addrs) != 0 || !authoritative {
			t.Fatalf("%s: %d addresses, authoritative %t, want an authoritative miss", missName, len(addrs), authoritative)
		}
		if result := testingDohCacheEntry(cache, "A", missName); result == nil || !result.Miss {
			t.Fatalf("%s: the miss was not kept", missName)
		}
		addressCount.Store(2)
		const nameCount = 4
		for index := range nameCount {
			name := fmt.Sprintf("idle-%d.example", index)
			dohCacheTargetTestResolve(t, cache, name)
			if _, usable := cache.Forward(context.Background(), dnsTypeHttps, name); !usable {
				t.Fatalf("%s: the raw answer was not usable", name)
			}
		}
		check("stored", 1+2*nameCount)
		if target.Used() == 0 {
			t.Fatal("stored: the answers were not charged to the dns target")
		}

		// past the answers' 300-second ttl and the miss's expiration, inside
		// the serve-stale bound: the miss is gone, the rest stay stale-usable
		time.Sleep(cache.settings.MissExpiration + time.Second)
		check("expired", 2*nameCount)
		for index := range nameCount {
			name := fmt.Sprintf("idle-%d.example", index)
			if _, ok := cache.staleLookup("A", name, time.Now()); !ok {
				t.Fatalf("expired: %s is not served stale", name)
			}
			if _, ok := cache.staleForward(dnsTypeHttps, name, time.Now()); !ok {
				t.Fatalf("expired: the raw answer of %s is not served stale", name)
			}
		}

		// past the bound, with nothing stored since: every answer is gone, and
		// so is its charge
		time.Sleep(dohStaleServeBound)
		check("idle", 0)
		if used := target.Used(); used != 0 {
			t.Fatalf("idle: the dns target has %d bytes used", used)
		}
	})
}

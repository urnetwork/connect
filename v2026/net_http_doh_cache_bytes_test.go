package connect

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// The bytes the cache's answers hold, as the cache estimates them.
func dohCacheBytesTestByteCount(cache *DohCache) ByteCount {
	byteCount := ByteCount(0)
	for key, result := range cache.queryResultExpiration {
		byteCount += dohCacheEntryByteCount(key, result)
	}
	return byteCount
}

// An answer of addressCount synthetic documentation addresses.
func dohCacheBytesTestResult(now time.Time, age time.Duration, addressCount int) *DohResult {
	addrExpirations := map[netip.Addr]time.Time{}
	for i := 0; i < addressCount; i += 1 {
		addr := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 14: byte(i >> 8), 15: byte(i)})
		addrExpirations[addr] = now.Add(time.Minute)
	}
	return &DohResult{
		Time:            now.Add(-age),
		AddrExpirations: addrExpirations,
	}
}

// The cache was bounded by its entry count alone, and one answer's addresses
// or raw wire can hold many times another's: 1,024 answers of 32 addresses
// each held about 2.3 MiB in a cache whose owner meant 256 KiB. The cache now
// keeps its answers' bytes within CacheMaxByteCount too, oldest out first, so
// the newest answers stay. Before, all 1,024 stayed.
func TestDohCacheBoundsTheBytesItsAnswersHold(t *testing.T) {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.CacheMaxEntries = 1024
	settings.CacheMaxByteCount = 256 * 1024
	cache := NewDohCache(settings)
	defer cache.Close()

	now := time.Unix(1_000_000, 0)
	cache.stateLock.Lock()
	for i := 0; i < 1024; i += 1 {
		key := NewDohKey("AAAA", fmt.Sprintf("bytes%04d.example", i))
		// the higher i, the newer
		cache.queryResultExpiration[key] = dohCacheBytesTestResult(now, time.Duration(1024-i)*time.Second, 32)
		cache.pruneCacheLocked(now, 0)
	}
	retained := len(cache.queryResultExpiration)
	byteCount := dohCacheBytesTestByteCount(cache)
	_, newestRetained := cache.queryResultExpiration[NewDohKey("AAAA", "bytes1023.example")]
	_, oldestRetained := cache.queryResultExpiration[NewDohKey("AAAA", "bytes0000.example")]
	cache.stateLock.Unlock()

	if settings.CacheMaxByteCount < byteCount {
		t.Fatalf("%d answers hold %d bytes, past the cache's %d", retained, byteCount, settings.CacheMaxByteCount)
	}
	if !newestRetained || oldestRetained {
		t.Fatalf("the byte bound kept the newest answer %t and the oldest %t, want the newest only", newestRetained, oldestRetained)
	}
	if retained == 0 {
		t.Fatal("the byte bound kept no answer")
	}
}

// A raw response is kept within the byte bound as an address answer is, and
// an answer larger than the whole bound is not kept at all. The entry count
// still bounds small answers, and a non-positive byte bound leaves the count
// alone.
func TestDohCacheByteBoundHoldsRawResponsesAndKeepsTheCountBound(t *testing.T) {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.CacheMaxEntries = 8
	settings.CacheMaxByteCount = 4 * 1024
	cache := NewDohCache(settings)
	defer cache.Close()
	now := time.Unix(1_000_000, 0)

	cache.stateLock.Lock()
	for i := 0; i < 8; i += 1 {
		key := NewDohKey("HTTPS", fmt.Sprintf("raw%d.example", i))
		cache.queryResultExpiration[key] = &DohResult{
			Time:       now.Add(-time.Duration(8-i) * time.Second),
			Response:   make([]byte, 1232),
			Expiration: now.Add(time.Minute),
		}
		cache.pruneCacheLocked(now, 0)
	}
	rawByteCount := dohCacheBytesTestByteCount(cache)
	// one answer past the whole bound: not kept
	huge := NewDohKey("AAAA", "huge.example")
	cache.queryResultExpiration[huge] = dohCacheBytesTestResult(now, 0, 128)
	cache.pruneCacheLocked(now, 0)
	_, hugeRetained := cache.queryResultExpiration[huge]
	cache.stateLock.Unlock()
	if settings.CacheMaxByteCount < rawByteCount {
		t.Fatalf("raw responses hold %d bytes, past the cache's %d", rawByteCount, settings.CacheMaxByteCount)
	}
	if hugeRetained {
		t.Fatal("an answer larger than the whole byte bound was kept")
	}

	countOnly := DefaultDohSettings()
	countOnly.Log = NewNoopLogger()
	countOnly.CacheMaxEntries = 8
	countOnly.CacheMaxByteCount = 0
	countCache := NewDohCache(countOnly)
	defer countCache.Close()
	countCache.stateLock.Lock()
	for i := 0; i < 20; i += 1 {
		key := NewDohKey("A", fmt.Sprintf("count%d.example", i))
		countCache.queryResultExpiration[key] = dohCacheBytesTestResult(now, time.Duration(20-i)*time.Second, 64)
		countCache.pruneCacheLocked(now, 0)
	}
	retained := len(countCache.queryResultExpiration)
	countCache.stateLock.Unlock()
	if retained != countOnly.CacheMaxEntries {
		t.Fatalf("a count-only cache kept %d answers, want its %d", retained, countOnly.CacheMaxEntries)
	}
}

// The tunnel's caches are sized inside the device's dns memory target: the
// primary takes half, the fallback an eighth, beside the in-flight requests'
// reservations; without a target the default applies; the protected
// internal resolver keeps 64 KiB.
func TestDohCacheByteBoundsFollowTheDnsTarget(t *testing.T) {
	const target = 1638 * 1024
	if got := dnsTargetCacheByteCount(target, 7, 2); got != target/2 {
		t.Errorf("the primary's bytes at a %d target are %d, want %d", target, got, target/2)
	}
	if got := dnsTargetCacheByteCount(target, 7, 8); got != target/8 {
		t.Errorf("the fallback's bytes at a %d target are %d, want %d", target, got, target/8)
	}
	if got := dnsTargetCacheByteCount(0, 7, 2); got != 7 {
		t.Errorf("without a target the bytes are %d, want the fallback 7", got)
	}
	if got := DefaultDohSettings().CacheMaxByteCount; got <= 0 {
		t.Errorf("the default cache has no byte bound (%d)", got)
	}
}

// The failover resolver's cache was built from the tunnel cache's settings
// and took the same half of the dns memory target, so a mux with a failover
// and a fallback bounded its cached answers at nine eighths of the target,
// more than the whole target before any request's reservation. The
// failover's cache now takes an eighth, as the fallback's does, so the three
// caches' byte bounds stay inside the three quarters of the target that the
// requests' quarter leaves, and the tunnel's cache keeps its half.
func TestUpgradeMuxDohCachesFitInsideTheDnsTarget(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
			settings.Dns.Failover = &DnsResolverSettings{EnableRemoteDoh: true, RemoteDohUrlsIpv4: []string{dnsFailoverServerB}}
			settings.Dns.Fallback = &DnsResolverSettings{EnableLocalDoh: true, LocalDohUrlsIpv4: []string{dnsFailoverServerC}}
		})
		defer harness.close()
		settings := harness.mux.settings.Load()
		failover := buildFailoverDohCache(harness.mux.mux.Tun(), settings)
		defer failover.Close()
		fallback := buildFallbackDohCache(dnsUpgradeSettings(settings), nil)
		defer fallback.Close()

		capacity := target.Capacity()
		if got := harness.cache.settings.CacheMaxByteCount; got != capacity/2 {
			t.Errorf("the tunnel cache holds %d bytes, want half the %d-byte target", got, capacity)
		}
		byteCount := ByteCount(0)
		for _, cache := range []*DohCache{harness.cache, failover, fallback} {
			if cache.settings.MemoryTarget != target {
				t.Fatal("a cache of the mux does not charge the mux's dns target")
			}
			byteCount += cache.settings.CacheMaxByteCount
		}
		if capacity-capacity/4 < byteCount {
			t.Errorf("the tunnel, failover and fallback caches hold %d bytes together (tunnel %d, failover %d, fallback %d), past three quarters of the %d-byte target",
				byteCount, harness.cache.settings.CacheMaxByteCount, failover.settings.CacheMaxByteCount, fallback.settings.CacheMaxByteCount, capacity)
		}
	})
}

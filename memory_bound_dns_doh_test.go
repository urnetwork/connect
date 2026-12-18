package connect

// Memory-bound tests of a DoH resolver cache (DohCache): its query admission,
// the requests and goroutines its owner has in flight, the dials net/http
// detaches from canceled requests, and the bytes its answers hold. After a
// Wi-Fi/cellular underlay switch the iOS packet tunnel's DoH goroutines grew
// by 7 to 24 (memsteady storm-peak, 2026-12-16); each test drives a growing
// input (callers, canceled queries, underlay changes, answered names) and
// asserts a measure that stays under a bound derived from the cache's
// settings, independent of the input size.
//
// Each test runs in a synctest bubble with synthetic servers at documentation
// addresses, so every time is exact and every goroutine count
// (memoryBoundBubbleGoroutines) is the bubble's alone. A count is also asserted
// to reach its bound while the work is in flight, so a renamed frame cannot
// pass by counting nothing.
//
// Already covered elsewhere, and not repeated here:
//   - one origin's detached dials and tls handshakes, and each cache owning
//     its dial admission (net_http_doh_dial_limit_test.go:
//     TestDohCanceledQueriesBoundDetachedDials,
//     TestDohDialLimitCoversDetachedTlsHandshakes,
//     TestDohDialLimitIsOwnedByEachCache);
//   - the cache's prune routine against its entry and byte bounds
//     (net_http_doh_cache_bytes_test.go);
//   - single-flight handoffs and their pacing (doh_shared_owner_*_test.go).

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Synthetic DoH servers of one owner, behind a fake transport. Each request
// is counted while it is in flight. A stalled owner's servers hold every
// request until it ends, as a path that black-holes the servers does; a
// healthy owner's servers answer at once with one documentation address.
type memoryBoundDohServers struct {
	t       *testing.T
	stalled bool

	stateLock     sync.Mutex
	inFlightCount int
}

func (self *memoryBoundDohServers) roundTrip(request *http.Request) (*http.Response, error) {
	query := testingDohRequestQuery(self.t, request)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.inFlightCount += 1
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.inFlightCount -= 1
	}()
	if self.stalled {
		<-request.Context().Done()
		return nil, request.Context().Err()
	}
	var p dnsmessage.Parser
	header, err := p.Start(query)
	if err != nil {
		return nil, err
	}
	question, err := p.Question()
	if err != nil {
		return nil, err
	}
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Type", "application/dns-message")
	recorder.Write(dnsFailoverResponse(self.t, header.ID, question, dnsFailoverAnswer{
		addrs: []netip.Addr{netip.MustParseAddr("203.0.113.7")},
		ttl:   300,
	}))
	response := recorder.Result()
	response.Request = request
	return response, nil
}

// The requests the servers hold now.
func (self *memoryBoundDohServers) inFlight() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.inFlightCount
}

// A resolver cache of one owner over servers, with the owner's own dns memory
// target: two synthetic DoH servers, launched together, eight resolutions and
// four requests at most.
func newMemoryBoundDohCache(servers *memoryBoundDohServers, memoryTarget *MemoryTarget) *DohCache {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.DohServerStagger = 0
	settings.MaxConcurrentResolutions = 8
	settings.MaxConcurrentHttpRequests = 4
	settings.MemoryTarget = memoryTarget
	settings.RequestTimeout = 30 * time.Second
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh: true,
		RemoteDohUrlsIpv4: []string{
			"https://192.0.2.21/dns-query",
			"https://192.0.2.22/dns-query",
		},
	}
	cache := NewDohCache(settings)
	cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(servers.roundTrip)
	// the fan-out's context bounds each request, as the client timeout does
	// with the production *http.Transport; with a transport net/http does not
	// know, the client timeout would add a watcher goroutine per request
	cache.remoteClient.httpClient.Timeout = 0
	return cache
}

// What a flooded owner has in flight: the request goroutines its launchers
// started, the launchers, the resolutions (callers inside resolve, which
// MaxConcurrentResolutions admits), the requests its servers hold, and the
// bytes reserved from its dns memory target.
type memoryBoundDohInFlight struct {
	requestGoroutineCount  int
	launcherGoroutineCount int
	resolutionCount        int
	serverRequestCount     int
	reservedByteCount      ByteCount
}

func memoryBoundDohMeasureInFlight(servers *memoryBoundDohServers, memoryTarget *MemoryTarget) memoryBoundDohInFlight {
	return memoryBoundDohInFlight{
		requestGoroutineCount:  memoryBoundBubbleGoroutines("(*dohClient).queryResultPass.func2 in goroutine"),
		launcherGoroutineCount: memoryBoundBubbleGoroutines("(*dohClient).queryResultPass in goroutine"),
		resolutionCount:        memoryBoundBubbleGoroutines("(*DohCache).resolve("),
		serverRequestCount:     servers.inFlight(),
		reservedByteCount:      memoryTarget.Used(),
	}
}

// One owner's DoH state is its own (CODESTYLE, concurrency): a flood of
// distinct names on an owner whose servers black-hole every request holds at
// most min(MaxConcurrentHttpRequests, dns target / dohRequestReserveByteCount)
// requests, request goroutines and reservations (each the request's charge and
// that of the dial it may start, which a transport that dials nothing never
// takes), and at most
// MaxConcurrentResolutions resolutions and launchers, whether 8 or 128
// callers wait. A second owner keeps answering beside it with nothing in
// flight, and closing the flooded owner joins all of its work and leaves the
// second owner usable.
func TestMemoryBoundDohInFlightRequestsPerOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stalledServers := &memoryBoundDohServers{t: t, stalled: true}
		healthyServers := &memoryBoundDohServers{t: t}
		// room for three requests' reservations: below MaxConcurrentHttpRequests,
		// so the owner's byte target is what binds
		requestReserveByteCount := dohRequestReserveByteCount(DefaultDohSettings())
		stalledTarget := NewMemoryTarget(3 * requestReserveByteCount)
		healthyTarget := NewMemoryTarget(3 * requestReserveByteCount)
		stalled := newMemoryBoundDohCache(stalledServers, stalledTarget)
		healthy := newMemoryBoundDohCache(healthyServers, healthyTarget)
		defer healthy.Close()
		stalledClosed := false
		defer func() {
			if !stalledClosed {
				stalled.Close()
			}
		}()

		settings := stalled.settings
		requestBound := min(settings.MaxConcurrentHttpRequests, int(stalledTarget.Capacity()/requestReserveByteCount))
		resolutionBound := settings.MaxConcurrentResolutions
		const callerDeadline = 10 * time.Second

		var callers sync.WaitGroup
		flood := func(wave int, callerCount int) {
			for index := range callerCount {
				callers.Add(1)
				go func() {
					defer callers.Done()
					ctx, cancel := context.WithTimeout(context.Background(), callerDeadline)
					defer cancel()
					stalled.QueryResult(ctx, "A", fmt.Sprintf("flood-%d-%04d.example", wave, index))
				}()
			}
			synctest.Wait()
		}
		check := func(label string, inFlight memoryBoundDohInFlight) {
			t.Helper()
			if requestBound < inFlight.requestGoroutineCount || requestBound < inFlight.serverRequestCount {
				t.Errorf("%s: %d request goroutines and %d server requests, past the bound of %d", label, inFlight.requestGoroutineCount, inFlight.serverRequestCount, requestBound)
			}
			if stalledTarget.Capacity() < inFlight.reservedByteCount {
				t.Errorf("%s: %d bytes reserved, past the dns target of %d", label, inFlight.reservedByteCount, stalledTarget.Capacity())
			}
			if resolutionBound < inFlight.resolutionCount || resolutionBound < inFlight.launcherGoroutineCount {
				t.Errorf("%s: %d resolutions and %d launchers, past MaxConcurrentResolutions %d", label, inFlight.resolutionCount, inFlight.launcherGoroutineCount, resolutionBound)
			}
		}

		for wave, callerCount := range []int{resolutionBound, 4 * resolutionBound, 16 * resolutionBound} {
			flood(wave, callerCount)
			inFlight := memoryBoundDohMeasureInFlight(stalledServers, stalledTarget)
			label := fmt.Sprintf("%d callers", callerCount)
			check(label, inFlight)
			// saturated at the bound: the measures count what they bound
			if inFlight.requestGoroutineCount != requestBound || inFlight.serverRequestCount != requestBound || inFlight.resolutionCount != resolutionBound {
				t.Errorf("%s: %d request goroutines, %d server requests and %d resolutions, want the bounds %d, %d and %d reached", label, inFlight.requestGoroutineCount, inFlight.serverRequestCount, inFlight.resolutionCount, requestBound, requestBound, resolutionBound)
			}
			if inFlight.launcherGoroutineCount == 0 || inFlight.reservedByteCount != ByteCount(requestBound)*requestReserveByteCount {
				t.Errorf("%s: %d launchers and %d bytes reserved, want launchers waiting and %d requests' reservations", label, inFlight.launcherGoroutineCount, inFlight.reservedByteCount, requestBound)
			}
			t.Logf("%s: %+v (requests at most %d, resolutions at most %d)", label, inFlight, requestBound, resolutionBound)

			// the other owner answers at once beside the saturated one
			addrs, authoritative := healthy.QueryResult(context.Background(), "A", fmt.Sprintf("healthy-%d.example", wave))
			if len(addrs) == 0 || !authoritative {
				t.Errorf("%s: the healthy owner did not answer beside the flooded one", label)
			}
			// the losing server's request ends beside the answer, and the
			// owner's target holds only its cached answers' charge
			synctest.Wait()
			_, healthyCacheByteCount := dohCacheTargetTestCached(healthy)
			if healthyServers.inFlight() != 0 || healthyTarget.Used() != healthyCacheByteCount {
				t.Errorf("%s: the healthy owner kept %d requests and %d bytes after its answer, beside its cache's %d", label, healthyServers.inFlight(), healthyTarget.Used(), healthyCacheByteCount)
			}

			// the callers' deadlines end every request and resolution
			time.Sleep(callerDeadline)
			synctest.Wait()
			callers.Wait()
			drained := memoryBoundDohMeasureInFlight(stalledServers, stalledTarget)
			if drained != (memoryBoundDohInFlight{}) {
				t.Errorf("%s: after the callers' deadlines the owner kept %+v", label, drained)
			}
		}

		// closing the owner while it is saturated joins all of its work
		flood(3, 16*resolutionBound)
		check("before close", memoryBoundDohMeasureInFlight(stalledServers, stalledTarget))
		stalled.Close()
		stalledClosed = true
		synctest.Wait()
		callers.Wait()
		if closed := memoryBoundDohMeasureInFlight(stalledServers, stalledTarget); closed != (memoryBoundDohInFlight{}) {
			t.Errorf("closing the flooded owner left %+v", closed)
		}
		addrs, authoritative := healthy.QueryResult(context.Background(), "A", "after-sibling-close.example")
		if len(addrs) == 0 || !authoritative {
			t.Error("closing one owner left the other's resolver unusable")
		}
	})
}

// net/http keeps a dial going after its request is canceled, for reuse
// (Transport.queueForDial, a dial context without the request's cancel). The
// cache bounds those detached dials per origin (MaxConnsPerHost =
// MaxConcurrentHttpRequests), so across every origin they stay at most
// origins x MaxConcurrentHttpRequests however many queries are canceled, and
// an underlay change (UpgradeMux.NetworkChanged closes the idle connections)
// cancels them, so they never pile up across changes. Six changes with twelve
// canceled queries each start six times the bound in dials; never more than
// the bound are in flight.
func TestMemoryBoundDohDetachedDialsAcrossOriginsAndUnderlayChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dohUrls := []string{
			"https://192.0.2.31/dns-query",
			"https://192.0.2.32/dns-query",
			"https://192.0.2.33/dns-query",
			"https://192.0.2.34/dns-query",
		}
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.DohServerStagger = 0
		// one request per origin at once, so each query asks every origin
		settings.MaxConcurrentHttpRequests = len(dohUrls)
		settings.RequestTimeout = time.Hour
		settings.TlsTimeout = time.Hour
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:   true,
			RemoteDohUrlsIpv4: dohUrls,
		}
		var stateLock sync.Mutex
		inFlightHostCounts := map[string]int{}
		startedCount := 0
		finishedCount := 0
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, _ string, address string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(address)
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					startedCount += 1
					inFlightHostCounts[host] += 1
				}()
				defer func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					finishedCount += 1
					inFlightHostCounts[host] -= 1
				}()
				// a dial through a dead path: it ends only when canceled
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		cache := NewDohCache(settings)
		defer cache.Close()

		originBound := maxConcurrentHttpRequests(settings)
		dialBound := len(dohUrls) * originBound
		const changeCount = 6
		queriesPerChange := 3 * originBound

		peakInFlightCount := 0
		peakDialGoroutineCount := 0
		measure := func(label string) int {
			t.Helper()
			stateLock.Lock()
			inFlightCount := startedCount - finishedCount
			for host, hostCount := range inFlightHostCounts {
				if originBound < hostCount {
					t.Errorf("%s: %d dials in flight to %s, past MaxConnsPerHost %d", label, hostCount, host, originBound)
				}
			}
			stateLock.Unlock()
			peakInFlightCount = max(peakInFlightCount, inFlightCount)
			if dialBound < inFlightCount {
				t.Errorf("%s: %d dials in flight, past origins x MaxConcurrentHttpRequests = %d", label, inFlightCount, dialBound)
			}
			dialGoroutineCount := memoryBoundBubbleGoroutines("created by net/http.(*Transport).startDialConnForLocked in goroutine")
			peakDialGoroutineCount = max(peakDialGoroutineCount, dialGoroutineCount)
			if dialBound < dialGoroutineCount {
				t.Errorf("%s: %d net/http dial goroutines, past %d", label, dialGoroutineCount, dialBound)
			}
			if requestGoroutineCount := memoryBoundBubbleGoroutines("(*dohClient).queryResultPass.func2 in goroutine"); requestGoroutineCount != 0 {
				t.Errorf("%s: %d request goroutines outlived their canceled queries", label, requestGoroutineCount)
			}
			return inFlightCount
		}

		for change := range changeCount {
			for index := range queriesPerChange {
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() {
					defer close(done)
					cache.QueryResult(ctx, "A", fmt.Sprintf("canceled-%d-%02d.example", change, index))
				}()
				synctest.Wait()
				cancel()
				<-done
				synctest.Wait()
				measure(fmt.Sprintf("change %d query %d", change, index))
			}
			if inFlightCount := measure(fmt.Sprintf("change %d", change)); inFlightCount != dialBound {
				t.Errorf("change %d: %d dials in flight after its canceled queries, want the bound %d reached", change, inFlightCount, dialBound)
			}
			// the underlay change: NetworkChanged closes the idle connections
			cache.CloseIdleConnections()
			synctest.Wait()
			if inFlightCount := measure(fmt.Sprintf("after change %d", change)); inFlightCount != 0 {
				t.Errorf("after change %d: %d detached dials survived the underlay change", change, inFlightCount)
			}
		}

		cache.Close()
		stateLock.Lock()
		defer stateLock.Unlock()
		if startedCount != changeCount*dialBound {
			t.Errorf("%d dials started over %d changes, want %d per change", startedCount, changeCount, dialBound)
		}
		if finishedCount != startedCount {
			t.Errorf("close joined %d of %d dials", finishedCount, startedCount)
		}
		if peakInFlightCount != dialBound || peakDialGoroutineCount != dialBound {
			t.Errorf("peak %d dials and %d net/http dial goroutines in flight, want the bound %d", peakInFlightCount, peakDialGoroutineCount, dialBound)
		}
		t.Logf("%d dials started over %d underlay changes and %d canceled queries; peak %d in flight, bound %d", startedCount, changeCount, changeCount*queriesPerChange, peakInFlightCount, dialBound)
	})
}

// A synthetic HTTPS answer with ipv4hints addresses, near the cache's
// CacheMaxResponseBytes, so each raw response the cache keeps is large.
func memoryBoundDohHttpsResponse(t *testing.T, id uint16, question dnsmessage.Question, hintCount int) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, Response: true, RecursionAvailable: true})
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(question); err != nil {
		t.Fatal(err)
	}
	if err := b.StartAnswers(); err != nil {
		t.Fatal(err)
	}
	hints := make([]byte, 0, 4*hintCount)
	for index := range hintCount {
		hints = append(hints, 203, 0, 113, byte(index))
	}
	var r dnsmessage.HTTPSResource
	r.Priority = 1
	r.Target = dnsmessage.MustNewName(".")
	r.SetParam(dnsmessage.SVCParamIPv4Hint, hints)
	if err := b.HTTPSResource(dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 300}, r); err != nil {
		t.Fatal(err)
	}
	response, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// The cache's byte bound holds on the path answers take into it, not only in
// its prune routine: 1,000 distinct names, each resolved through QueryResult
// (16 addresses an answer) and Forward (an HTTPS answer of about 600 bytes),
// answer about thirty times CacheMaxByteCount in all, and the cache never
// holds more than CacheMaxByteCount or CacheMaxEntries, while the newest
// answers stay.
func TestMemoryBoundDohCacheBytesThroughQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.DohServerStagger = 0
		settings.CacheMaxEntries = 4096
		settings.CacheMaxByteCount = 64 * 1024
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:   true,
			RemoteDohUrlsIpv4: []string{"https://192.0.2.41/dns-query"},
		}
		cache := NewDohCache(settings)
		defer cache.Close()
		const addressCount = 16
		const hintCount = 128
		addrs := make([]netip.Addr, 0, addressCount)
		for index := range addressCount {
			addrs = append(addrs, netip.AddrFrom4([4]byte{198, 51, 100, byte(index)}))
		}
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
				response = memoryBoundDohHttpsResponse(t, header.ID, question, hintCount)
			} else {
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

		const nameCount = 1000
		answeredByteCount := ByteCount(0)
		peakByteCount := ByteCount(0)
		for index := range nameCount {
			// a millisecond apart: time stands still in the bubble, and the
			// cache evicts the oldest answer first
			time.Sleep(time.Millisecond)
			name := fmt.Sprintf("bytes-%04d.example", index)
			if addrs, _ := cache.QueryResult(context.Background(), "A", name); len(addrs) != addressCount {
				t.Fatalf("%s answered %d addresses, want %d", name, len(addrs), addressCount)
			}
			response, usable := cache.Forward(context.Background(), dnsTypeHttps, name)
			if !usable || settings.CacheMaxResponseBytes < len(response) {
				t.Fatalf("%s forwarded a %d-byte response (usable %t), want one the cache keeps", name, len(response), usable)
			}
			func() {
				cache.stateLock.Lock()
				defer cache.stateLock.Unlock()
				if result := cache.queryResultExpiration[NewDohKey("A", name)]; result != nil {
					answeredByteCount += dohCacheEntryByteCount(NewDohKey("A", name), result)
				} else {
					t.Errorf("%s: the newest address answer was not kept", name)
				}
				httpsKey := NewDohKey(dnsTypeHttps.String(), name)
				if result := cache.queryResultExpiration[httpsKey]; result != nil {
					answeredByteCount += dohCacheEntryByteCount(httpsKey, result)
				} else {
					t.Errorf("%s: the newest raw answer was not kept", name)
				}
				byteCount := dohCacheBytesTestByteCount(cache)
				peakByteCount = max(peakByteCount, byteCount)
				if settings.CacheMaxByteCount < byteCount || settings.CacheMaxEntries < len(cache.queryResultExpiration) {
					t.Fatalf("after %d names the cache holds %d answers in %d bytes, past %d answers or %d bytes", index+1, len(cache.queryResultExpiration), byteCount, settings.CacheMaxEntries, settings.CacheMaxByteCount)
				}
			}()
		}
		if answeredByteCount < 20*settings.CacheMaxByteCount {
			t.Errorf("the names answered only %d bytes, too few to show the %d-byte bound", answeredByteCount, settings.CacheMaxByteCount)
		}
		t.Logf("%d bytes answered; the cache peaked at %d bytes, bound %d", answeredByteCount, peakByteCount, settings.CacheMaxByteCount)
		if peakByteCount < settings.CacheMaxByteCount/2 {
			t.Errorf("the cache peaked at %d bytes, far below its %d-byte bound: the answers did not reach it", peakByteCount, settings.CacheMaxByteCount)
		}
	})
}

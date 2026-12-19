package connect

// Memory-bound tests of the mux's DNS pipeline (UpgradeMux.handleDns,
// startDnsPipeline, startRawForwardPipeline, runColdDohProber): the questions
// it resolves at once, their responders and goroutines, the DoH requests under
// them, and the state answered questions leave behind. After a Wi-Fi/cellular
// underlay switch the iOS packet tunnel's DNS pipeline goroutines grew by 8 to
// 18 (memsteady storm-peak, 2026-12-16). Each test floods the mux across
// repeated underlay changes (UpgradeMux.NetworkChanged, the device's one entry
// point for them), and the first across resolver rebuilds too, and asserts
// measures that stay under bounds derived from the mux settings, independent
// of how many questions arrive.
//
// The mux is the failover tests' (newDnsFailoverMux): wired as NewUpgradeMux
// wires it, minus the network stack, over synthetic DoH servers in a synctest
// bubble, so every time is exact and every goroutine count is the bubble's
// alone (memoryBoundBubbleGoroutines).
//
// Already covered elsewhere, and not repeated here: one real-time burst
// against MaxInflightQueries (TestUpgradeMuxDnsBurstMemoryPressure), the cap
// at one question (TestUpgradeMuxDnsInflightCap), a cached answer beside a
// full cap (TestDnsCachedNameIsAnsweredWhenTheInflightCapIsFull), and the
// lookup log's epoch cap (TestDnsLookupLogCapsEachEpochInTimeOrder).

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The goroutines of the mux's question pipelines: an address question's
// tunnel, fallback and stale workers, and a raw question's coordinator, its
// workers and the closer of its results.
var memoryBoundDnsPipelineSignatures = []string{
	"created by github.com/urnetwork/connect.(*UpgradeMux).startDnsPipeline",
	"created by github.com/urnetwork/connect.(*UpgradeMux).startRawForwardPipeline",
}

// The goroutines of DoH requests in flight: a fan-out's, a raw forward's and
// a warm probe's. Each holds an in-flight slot (httpSem).
var memoryBoundDnsRequestSignatures = []string{
	"(*dohClient).queryResultPass.func2 in goroutine",
	"(*dohClient).forwardRawPass.func2 in goroutine",
	"(*DohCache).Warm in goroutine",
}

// The goroutines of DoH fan-out launchers, one for each fan-out in flight.
var memoryBoundDnsLauncherSignatures = []string{
	"(*dohClient).queryResultPass in goroutine",
	"(*dohClient).forwardRawPass in goroutine",
}

// What the mux's DNS pipeline holds at one moment.
type memoryBoundDnsPipelineState struct {
	flightCount            int
	maxResponderCount      int
	pipelineGoroutineCount int
	requestGoroutineCount  int
	launcherGoroutineCount int
	proberGoroutineCount   int
	serverRequestCount     int
}

func memoryBoundDnsMeasurePipeline(mux *UpgradeMux, serverRequestCount int) memoryBoundDnsPipelineState {
	state := memoryBoundDnsPipelineState{
		pipelineGoroutineCount: memoryBoundBubbleGoroutines(memoryBoundDnsPipelineSignatures...),
		requestGoroutineCount:  memoryBoundBubbleGoroutines(memoryBoundDnsRequestSignatures...),
		launcherGoroutineCount: memoryBoundBubbleGoroutines(memoryBoundDnsLauncherSignatures...),
		proberGoroutineCount:   memoryBoundBubbleGoroutines("created by github.com/urnetwork/connect.(*UpgradeMux).ensureColdProber in goroutine"),
		serverRequestCount:     serverRequestCount,
	}
	mux.inflightLock.Lock()
	defer mux.inflightLock.Unlock()
	state.flightCount = len(mux.inflight)
	for _, fl := range mux.inflight {
		state.maxResponderCount = max(state.maxResponderCount, len(fl.responders))
	}
	return state
}

// A documentation address for index: 192.0.2.0/24, 198.51.100.0/24 and
// 203.0.113.0/24 in turn, 768 in all.
func memoryBoundDnsDocumentationAddr(index int) netip.Addr {
	prefixes := [][3]byte{{192, 0, 2}, {198, 51, 100}, {203, 0, 113}}
	prefix := prefixes[(index/256)%len(prefixes)]
	return netip.AddrFrom4([4]byte{prefix[0], prefix[1], prefix[2], byte(index)})
}

// While every tunnel DoH server is black-holed, as through the dead path
// after an underlay switch, 24 network changes, every third a resolver
// rebuild, each bring 24 new names asked for A (twice, and once more as a
// second transaction) and HTTPS: 2,304 queries for 1,152 questions. The
// pipeline holds at most MaxInflightQueries questions,
// MaxRespondersPerQuestion responders on each, one pipeline goroutine a
// question, one launcher a question, the requests of the httpSem slots and of
// the recovery slots a network change opens beside the requests it withdrew,
// their goroutines, and one warm prober, at every moment of the flood. When
// the path recovers every question drains within the resolve budget and a
// question after a further network change is answered: no stuck resolver
// piles up behind the switches.
func TestMemoryBoundDnsPipelineFloodAcrossUnderlayChanges(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
		servers.ride(dnsFailoverServerB, dnsFailoverStalledExit)
		const maxInflightQueries = 8
		const resolveTimeout = 10 * time.Second
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MaxInflightQueries = maxInflightQueries
			settings.Dns.ResolveTimeout = resolveTimeout
		})
		defer harness.close()
		mux := harness.mux
		// the responder cap as attachDnsResponder reads it
		// (DnsUpgradeSettings.MaxRespondersPerQuestion)
		maxRespondersPerQuestion := mux.settings.Load().Dns.MaxRespondersPerQuestion
		if maxRespondersPerQuestion <= 0 {
			maxRespondersPerQuestion = defaultMaxDnsRespondersPerQuestion
		}
		// the warm probe NewUpgradeMux wires, which each network change wakes
		mux.tunnelDohWarmFunction = func(ctx context.Context, serverCount int) bool {
			cache, _ := mux.activeTunnelDohCache()
			return cache.Warm(ctx, serverCount)
		}
		var stateLock sync.Mutex
		serverRequestCount := 0
		countingTransport := dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				serverRequestCount += 1
			}()
			defer func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				serverRequestCount -= 1
			}()
			return servers.roundTrip(request)
		})
		installTransport := func(cache *DohCache) {
			cache.remoteClient.httpClient.Transport = countingTransport
			// the fan-out's context bounds each request, as the client timeout
			// does with the production *http.Transport; with a transport
			// net/http does not know, the client timeout would add a watcher
			// goroutine per request
			cache.remoteClient.httpClient.Timeout = 0
		}
		installTransport(harness.cache)
		tun := mux.mux.Tun()
		// a resolver rebuild as SetSettings makes it with no failover or
		// fallback configured: the generation advances, the tun's cache is
		// replaced and the replaced one closed and joined
		// (Tun.SetDnsResolverSettings), and the warm probe is woken. The
		// replacement gets the synthetic transport before it is swapped in.
		rebuild := func() {
			mux.markTunnelDohUnproven()
			replacement := tun.buildDohCache(dnsResolverSettings(mux.settings.Load()), tun.settings.DohRequestTimeout)
			installTransport(replacement)
			if replaced := tun.dohResolver.Swap(replacement); replaced != nil {
				replaced.Close()
			}
			mux.wakeColdProber()
		}
		defer func() {
			// the last replacement; the harness closes the first
			tun.DohCache().Close()
		}()
		measure := func() memoryBoundDnsPipelineState {
			stateLock.Lock()
			count := serverRequestCount
			stateLock.Unlock()
			return memoryBoundDnsMeasurePipeline(mux, count)
		}

		// one goroutine for a question of either kind, which runs its tunnel
		// worker: no fallback is configured and no answer is stale
		const pipelineGoroutinesPerFlight = 1
		// every replacement has the same settings, so the same cap: the
		// ordinary request slots, and the recovery slots a network change
		// opens while requests it withdrew hold them
		// (DohSettings.NetworkChangeRecoverySlots)
		httpBound := cap(harness.cache.remoteClient.httpSem) + harness.cache.settings.NetworkChangeRecoverySlots
		peak := memoryBoundDnsPipelineState{}
		check := func(label string) {
			t.Helper()
			state := measure()
			if maxInflightQueries < state.flightCount {
				t.Errorf("%s: %d questions in flight, past MaxInflightQueries %d", label, state.flightCount, maxInflightQueries)
			}
			if maxRespondersPerQuestion < state.maxResponderCount {
				t.Errorf("%s: %d responders on one question, past MaxRespondersPerQuestion %d", label, state.maxResponderCount, maxRespondersPerQuestion)
			}
			if pipelineGoroutinesPerFlight*state.flightCount < state.pipelineGoroutineCount {
				t.Errorf("%s: %d pipeline goroutines for %d questions, past %d a question", label, state.pipelineGoroutineCount, state.flightCount, pipelineGoroutinesPerFlight)
			}
			if httpBound < state.requestGoroutineCount || httpBound < state.serverRequestCount {
				t.Errorf("%s: %d request goroutines and %d server requests, past the in-flight cap %d", label, state.requestGoroutineCount, state.serverRequestCount, httpBound)
			}
			if state.flightCount < state.launcherGoroutineCount {
				t.Errorf("%s: %d fan-out launchers for %d questions", label, state.launcherGoroutineCount, state.flightCount)
			}
			if 1 < state.proberGoroutineCount {
				t.Errorf("%s: %d warm probers, past one", label, state.proberGoroutineCount)
			}
			peak.flightCount = max(peak.flightCount, state.flightCount)
			peak.maxResponderCount = max(peak.maxResponderCount, state.maxResponderCount)
			peak.pipelineGoroutineCount = max(peak.pipelineGoroutineCount, state.pipelineGoroutineCount)
			peak.requestGoroutineCount = max(peak.requestGoroutineCount, state.requestGoroutineCount)
			peak.launcherGoroutineCount = max(peak.launcherGoroutineCount, state.launcherGoroutineCount)
			peak.proberGoroutineCount = max(peak.proberGoroutineCount, state.proberGoroutineCount)
			peak.serverRequestCount = max(peak.serverRequestCount, state.serverRequestCount)
		}

		servers.stall(dnsFailoverStalledExit)
		const changeCount = 24
		namesPerChange := 3 * maxInflightQueries
		answer := dnsFailoverAnswer{
			addrs:     []netip.Addr{netip.MustParseAddr("203.0.113.9")},
			httpsHint: netip.MustParseAddr("203.0.113.9"),
			ttl:       300,
		}
		id := uint16(0)
		for change := range changeCount {
			if change%3 == 2 {
				rebuild()
			} else {
				mux.NetworkChanged()
			}
			for index := range namesPerChange {
				name := fmt.Sprintf("flood-%02d-%02d.example", change, index)
				servers.answer(name, answer)
				id += 1
				harness.send(name, dnsmessage.TypeA, id)
				// the stub's retransmit, and its second transaction
				harness.send(name, dnsmessage.TypeA, id)
				id += 1
				harness.send(name, dnsmessage.TypeA, id)
				id += 1
				harness.send(name, dnsTypeHttps, id)
			}
			synctest.Wait()
			check(fmt.Sprintf("change %d sent", change))
			// part of the resolve budget: the staggered second servers launch
			// and the first questions of the flood time out
			time.Sleep(4 * time.Second)
			synctest.Wait()
			check(fmt.Sprintf("change %d later", change))
		}

		// the bounds were reached, so the measures count what they bound
		if peak.flightCount != maxInflightQueries || peak.serverRequestCount != httpBound || peak.requestGoroutineCount != httpBound {
			t.Errorf("peak %d questions, %d server requests and %d request goroutines, want the bounds %d, %d and %d reached", peak.flightCount, peak.serverRequestCount, peak.requestGoroutineCount, maxInflightQueries, httpBound, httpBound)
		}
		// a question of either kind runs one goroutine, so the pipelines match
		// the questions only when both kinds are counted
		if peak.pipelineGoroutineCount != peak.flightCount || peak.launcherGoroutineCount == 0 || peak.proberGoroutineCount != 1 || peak.maxResponderCount < 2 {
			t.Errorf("peak %+v: a pipeline, launcher, prober or attached responder was never counted", peak)
		}
		// the questions that got a pipeline: each asked the servers
		askedQuestions := map[DohKey]bool{}
		for _, request := range servers.recorded() {
			if request.name != dohWarmDomain {
				askedQuestions[NewDohKey(request.qType.String(), request.name)] = true
			}
		}
		if len(askedQuestions) < 4*maxInflightQueries {
			t.Errorf("the flood asked the servers %d questions, too few to show the bound %d", len(askedQuestions), maxInflightQueries)
		}
		t.Logf("%d questions sent, %d asked; peak %+v (questions at most %d, requests at most %d)", 2*changeCount*namesPerChange, len(askedQuestions), peak, maxInflightQueries, httpBound)

		// the path recovers: every question in flight answers or ends within
		// the resolve budget, and nothing stays behind
		servers.restore(dnsFailoverStalledExit)
		synctest.Wait()
		time.Sleep(resolveTimeout)
		synctest.Wait()
		if drained := measure(); drained != (memoryBoundDnsPipelineState{}) {
			t.Errorf("stuck after the path recovered: the pipeline still holds %+v", drained)
		}
		mux.NetworkChanged()
		id += 1
		servers.answer("after-recovery.example", answer)
		harness.send("after-recovery.example", dnsmessage.TypeA, id)
		synctest.Wait()
		if _, ok := harness.reply(id); !ok {
			t.Error("stuck resolver: a question after the underlay changes and the recovery was not answered")
		}
	})
}

// Answered questions leave bounded state however many arrive: 12 network
// changes each bring 96 new names answered for A and HTTPS (2,304 answers at
// distinct documentation addresses), and after each change the tunnel cache
// holds at most its CacheMaxByteCount (half the owner's dns memory target)
// and CacheMaxEntries, the reverse index at most ReverseMaxEntries, the dns
// memory target only the cached answers' and the index's charges, no flight's,
// request's or connection's,
// and the pipeline no question or goroutine.
func TestMemoryBoundDnsAnsweredFloodRetainsBoundedState(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
		// holds the cache's full half beside the index, the quarter the caches
		// leave and what each name's two questions hold in flight (about 100
		// KiB), which cached answers give way to
		dnsTarget := NewMemoryTarget(512 * 1024)
		const reverseMaxEntries = 64
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = dnsTarget
			settings.Dns.ReverseMaxEntries = reverseMaxEntries
		})
		defer harness.close()
		mux := harness.mux
		cache := harness.cache
		// as in TestMemoryBoundDnsPipelineFloodAcrossUnderlayChanges
		cache.remoteClient.httpClient.Timeout = 0
		cacheByteBound := cache.settings.CacheMaxByteCount
		cacheEntryBound := cache.settings.CacheMaxEntries
		if cacheByteBound != dnsTarget.Capacity()/2 {
			t.Fatalf("the tunnel cache holds %d bytes, want half the %d-byte dns target", cacheByteBound, dnsTarget.Capacity())
		}

		const changeCount = 12
		const namesPerChange = 96
		peakByteCount := ByteCount(0)
		id := uint16(0)
		for change := range changeCount {
			mux.NetworkChanged()
			firstId := id + 1
			for index := range namesPerChange {
				addr := memoryBoundDnsDocumentationAddr(change*namesPerChange + index)
				name := fmt.Sprintf("answered-%02d-%02d.example", change, index)
				servers.answer(name, dnsFailoverAnswer{addrs: []netip.Addr{addr}, httpsHint: addr, ttl: 300})
				id += 1
				harness.send(name, dnsmessage.TypeA, id)
				id += 1
				harness.send(name, dnsTypeHttps, id)
				// a millisecond apart: time stands still in the bubble, and
				// the caches evict the oldest answer first
				time.Sleep(time.Millisecond)
			}
			synctest.Wait()
			label := fmt.Sprintf("change %d", change)
			for queryId := firstId; queryId <= id; queryId += 1 {
				if _, ok := harness.reply(queryId); !ok {
					t.Fatalf("%s: query %d was not answered by healthy servers", label, queryId)
				}
			}
			byteCount, entryCount := func() (ByteCount, int) {
				cache.stateLock.Lock()
				defer cache.stateLock.Unlock()
				return dohCacheBytesTestByteCount(cache), len(cache.queryResultExpiration)
			}()
			peakByteCount = max(peakByteCount, byteCount)
			if cacheByteBound < byteCount || cacheEntryBound < entryCount {
				t.Errorf("%s: the tunnel cache holds %d answers in %d bytes, past %d answers or %d bytes", label, entryCount, byteCount, cacheEntryBound, cacheByteBound)
			}
			if reverseCount := mux.reverse.count(); reverseMaxEntries < reverseCount {
				t.Errorf("%s: the reverse index holds %d addresses, past %d", label, reverseCount, reverseMaxEntries)
			}
			reverseByteCount := func() ByteCount {
				mux.reverse.lock.Lock()
				defer mux.reverse.lock.Unlock()
				return mux.reverse.chargeByteCount
			}()
			if used := dnsTarget.Used(); used != byteCount+reverseByteCount {
				t.Errorf("%s: %d bytes of the dns target are used, want the tunnel cache's %d and the reverse index's %d", label, used, byteCount, reverseByteCount)
			}
			if state := memoryBoundDnsMeasurePipeline(mux, 0); state != (memoryBoundDnsPipelineState{}) {
				t.Errorf("%s: the answered flood left %+v", label, state)
			}
		}
		t.Logf("%d answers; the tunnel cache peaked at %d bytes, bound %d", 2*changeCount*namesPerChange, peakByteCount, cacheByteBound)
		if peakByteCount < cacheByteBound/2 {
			t.Errorf("the tunnel cache peaked at %d bytes, far below its %d-byte bound: the answers did not reach it", peakByteCount, cacheByteBound)
		}
		if testingDohCacheEntry(cache, "A", "answered-00-00.example") != nil {
			t.Error("the first answer is still cached: the flood never reached the cache's bound")
		}
	})
}

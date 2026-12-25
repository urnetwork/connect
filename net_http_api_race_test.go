package connect

// The bounds of an api request's race (net_http_api_race.go) and the GETs
// that share one request (net_http_get_coalesce.go), on a strategy built as
// the iOS packet tunnel builds it, at its 32-MiB memory target, whose routes
// reach a fake platform in the test's bubble.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The iOS packet tunnel's memory target, 32/32 (sdk
// iosPacketTunnelMemoryTargetByteCount), which sizes the strategy's defaults.
const apiRaceTestMemoryTargetByteCount ByteCount = 32 * 1024 * 1024

// Lookups a tunnel start makes at once: the windows' peer sessions each ask
// for an exit's key, key history and post-quantum listing.
const apiRaceTestLookupCount = 32

// The answer every lookup gets.
var apiRaceTestAnswer = []byte(`{"public_key":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="}`)

// The fake platform of an api race test, in the test's bubble. Every route of
// the strategy reaches it through its own round tripper. A route it black-
// holes never writes a request and never answers; any other route writes the
// request after the route's handshake, at once by default, and the platform
// answers it after answerDelay, or, while it holds, once released. A canceled
// dial returns after cancelDelay. It counts the attempts it holds, in all and
// by url, and the dials canceled.
type apiRaceTestPlatform struct {
	answerDelay time.Duration
	handshake   time.Duration
	cancelDelay time.Duration

	stateLock        sync.Mutex
	canceledCount    int
	blackHoledRoutes map[string]bool
	holding          bool
	release          chan struct{}
	statusCode       int
	attemptCount     int
	heldUrlCounts    map[string]int
	heldCount        int
}

func newApiRaceTestPlatform(answerDelay time.Duration) *apiRaceTestPlatform {
	return &apiRaceTestPlatform{
		answerDelay:      answerDelay,
		blackHoledRoutes: map[string]bool{},
		release:          make(chan struct{}),
		statusCode:       http.StatusOK,
		heldUrlCounts:    map[string]int{},
	}
}

// Holds every later request until releaseHeld.
func (self *apiRaceTestPlatform) hold() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holding = true
}

// Answers the held requests and holds no more.
func (self *apiRaceTestPlatform) releaseHeld() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holding = false
	close(self.release)
	self.release = make(chan struct{})
}

// The attempts held now: in all, and the most of one url.
func (self *apiRaceTestPlatform) held() (heldCount int, maxUrlCount int, urlCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, count := range self.heldUrlCounts {
		maxUrlCount = max(maxUrlCount, count)
		if 0 < count {
			urlCount += 1
		}
	}
	return self.heldCount, maxUrlCount, urlCount
}

// The attempts any route sent to the platform, black-holed ones included.
func (self *apiRaceTestPlatform) attempts() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.attemptCount
}

// The dials canceled before their request was written.
func (self *apiRaceTestPlatform) canceled() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.canceledCount
}

func (self *apiRaceTestPlatform) roundTripper(route string) http.RoundTripper {
	return serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
		ctx := request.Context()
		blackHoled, holding, release, statusCode := func() (bool, bool, chan struct{}, int) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.attemptCount += 1
			return self.blackHoledRoutes[route], self.holding, self.release, self.statusCode
		}()
		var connected <-chan time.Time
		if !blackHoled {
			connected = time.After(self.handshake)
		}
		select {
		case <-connected:
		case <-ctx.Done():
			// a black-holed route drops the dial: nothing is written, nothing
			// answers
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.canceledCount += 1
			}()
			time.Sleep(self.cancelDelay)
			return nil, ctx.Err()
		}
		if trace := httptrace.ContextClientTrace(ctx); trace != nil {
			if trace.WroteHeaders != nil {
				trace.WroteHeaders()
			}
			if trace.WroteRequest != nil {
				trace.WroteRequest(httptrace.WroteRequestInfo{})
			}
		}
		url := request.URL.String()
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.heldCount += 1
			self.heldUrlCounts[url] += 1
		}()
		defer func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.heldCount -= 1
			self.heldUrlCounts[url] -= 1
		}()
		var answered <-chan time.Time
		if !holding {
			answered = time.After(self.answerDelay)
		} else {
			answered = nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		case <-answered:
		}
		body := apiRaceTestAnswer
		if statusCode != http.StatusOK {
			body = []byte(`{"error":"synthetic refusal"}`)
		}
		header := http.Header{}
		header.Set("Content-Length", strconv.Itoa(len(body)))
		return &http.Response{
			StatusCode:    statusCode,
			Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
			Header:        header,
			ContentLength: int64(len(body)),
			Body:          io.NopCloser(bytes.NewReader(body)),
			Request:       request,
		}, nil
	})
}

// A strategy as the iOS packet tunnel builds it, at its 32-MiB target, on a
// network no route has delivered on, whose routes (normal and the four
// resilient ones) reach the platform. Its settings are as built.
func newApiRaceTestStrategy(t *testing.T, ctx context.Context, platform *apiRaceTestPlatform) *ClientStrategy {
	t.Helper()
	return newApiRaceTestStrategyWithBudget(t, ctx, platform, apiRaceTestMemoryTargetByteCount, nil)
}

// newApiRaceTestStrategy at the memory budget, zero for none, its settings as
// built there but for what `configure` changes.
func newApiRaceTestStrategyWithBudget(
	t *testing.T,
	ctx context.Context,
	platform *apiRaceTestPlatform,
	memoryBudgetByteCount ByteCount,
	configure func(*ClientStrategySettings),
) *ClientStrategy {
	t.Helper()
	previousBudget := MemoryBudget()
	SetMemoryBudget(memoryBudgetByteCount)
	t.Cleanup(func() {
		SetMemoryBudget(previousBudget)
	})
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	if configure != nil {
		configure(settings)
	}
	strategy := NewClientStrategy(ctx, settings)
	t.Cleanup(strategy.Close)
	routes := []string{}
	func() {
		strategy.mutex.Lock()
		defer strategy.mutex.Unlock()
		for dialer := range strategy.dialers {
			route := dialer.description
			routes = append(routes, route)
			func() {
				dialer.mutex.Lock()
				defer dialer.mutex.Unlock()
				dialer.httpClientFactory = func() *http.Client {
					return &http.Client{Transport: platform.roundTripper(route)}
				}
			}()
		}
	}()
	slices.Sort(routes)
	if want := []string{"fragment", "fragment+reorder", "fragment+segment", "normal", "reorder"}; !slices.Equal(routes, want) {
		t.Fatalf("routes %v, want %v", routes, want)
	}
	return strategy
}

// Draws the routes of every race in the order of their keys, so that a test
// can place the routes that work at each position of the order in turn, in
// place of a random order many times over.
type apiRaceTestOrder struct{}

func (self apiRaceTestOrder) Float32() float32 {
	return 0
}

func (self apiRaceTestOrder) IntN(n int) int {
	return 0
}

func (self apiRaceTestOrder) Shuffle(n int, swap func(i int, j int)) {
}

// Sets apiRaceTestOrder on the strategy and black-holes every route but those
// at `workingPositions` of the order.
func (self *apiRaceTestPlatform) blackHoleAllBut(strategy *ClientStrategy, workingPositions []int) {
	strategy.dialerShuffleRandom = apiRaceTestOrder{}
	weights := strategy.dialerWeights(false)
	dialers := slices.Collect(maps.Keys(weights))
	strategy.shuffleDialers(dialers, weights)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i, dialer := range dialers {
		self.blackHoledRoutes[dialer.description] = !slices.Contains(workingPositions, i)
	}
}

// The lookups of a burst: data GETs of the urls (HttpGetWithStrategy, as the
// api's key lookups make them), each answered into its slot of answers and
// errs once done.
type apiRaceTestBurst struct {
	waitGroup sync.WaitGroup
	answers   [][]byte
	errs      []error
	elapseds  []time.Duration
}

func startApiRaceTestBurst(ctx context.Context, strategy *ClientStrategy, urls []string) *apiRaceTestBurst {
	burst := &apiRaceTestBurst{
		answers:  make([][]byte, len(urls)),
		errs:     make([]error, len(urls)),
		elapseds: make([]time.Duration, len(urls)),
	}
	for i, url := range urls {
		burst.waitGroup.Add(1)
		go func() {
			defer burst.waitGroup.Done()
			startTime := time.Now()
			answer, err := HttpGetWithStrategy(ctx, strategy, url, "", json.RawMessage(nil), NewNoopApiCallback[json.RawMessage]())
			burst.answers[i], burst.errs[i] = []byte(answer), err
			burst.elapseds[i] = time.Since(startTime)
		}()
	}
	return burst
}

// Fails unless every lookup got the platform's answer.
func (self *apiRaceTestBurst) checkAnswered(t *testing.T) {
	t.Helper()
	self.waitGroup.Wait()
	for i, err := range self.errs {
		if err != nil || !bytes.Equal(self.answers[i], apiRaceTestAnswer) {
			t.Errorf("lookup %d: answer %q, err %v", i, self.answers[i], err)
		}
	}
}

// count distinct lookup urls, from `first`
func apiRaceTestUrls(first int, count int) []string {
	urls := []string{}
	for i := range count {
		urls = append(urls, fmt.Sprintf("https://api.example/key/%d", first+i))
	}
	return urls
}

// The root cause of the api fan-out at a tunnel start. On a network where no
// route has delivered, every api GET raced ParallelBlockSize (4) routes at
// once, and a short answer never warmed the network, so 32 lookups held 128
// attempts at the platform, each with its goroutine, before any answered, and
// as many again after. With the bounds, at the iOS 32-MiB target, each lookup
// is out on at most ApiRaceRouteMaxCount (4) routes, the lookups together on
// at most one each and ApiRaceCopyMaxCount (8) copies, and once the first
// answers are back every lookup is one attempt on a route that answered.
func TestMemoryBoundApiRaceColdNetworkLookupsHoldTheBudgetCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		platform := newApiRaceTestPlatform(100 * time.Millisecond)
		strategy := newApiRaceTestStrategy(t, ctx, platform)
		settings := strategy.settings
		lookupCount := apiRaceTestLookupCount
		copyBound := lookupCount + settings.ApiRaceCopyMaxCount
		routeBound := settings.ApiRaceRouteMaxCount
		if routeBound != 4 || settings.ApiRaceCopyMaxCount != 8 {
			t.Fatalf("at the 32-MiB target: %d routes a request and %d copies, want 4 and 8", routeBound, settings.ApiRaceCopyMaxCount)
		}

		measure := func(name string, urls []string, wantHeld int) {
			platform.hold()
			baseGoroutineCount := runtime.NumGoroutine()
			burst := startApiRaceTestBurst(ctx, strategy, urls)
			synctest.Wait()
			heldCount, maxUrlCount, urlCount := platform.held()
			goroutineCount := runtime.NumGoroutine() - baseGoroutineCount
			t.Logf(
				"[api-race] %s: %d lookups, %d attempts held (%d urls, at most %d a url), %d goroutines; bound %d attempts, %d a url, %d goroutines",
				name, len(urls), heldCount, urlCount, maxUrlCount, goroutineCount, wantHeld, routeBound, len(urls)+wantHeld,
			)
			if urlCount != len(urls) {
				t.Errorf("%s: %d of %d lookups reached the platform", name, urlCount, len(urls))
			}
			if wantHeld < heldCount || routeBound < maxUrlCount {
				t.Errorf("%s: %d lookups hold %d attempts, up to %d of one, past the bound of %d and %d a lookup", name, len(urls), heldCount, maxUrlCount, wantHeld, routeBound)
			}
			// a goroutine for each lookup and one for each of its attempts
			if len(urls)+wantHeld < goroutineCount {
				t.Errorf("%s: %d lookups run %d goroutines, past %d", name, len(urls), goroutineCount, len(urls)+wantHeld)
			}
			platform.releaseHeld()
			burst.checkAnswered(t)
		}

		// the tunnel start, on a network no route has answered on
		measure("cold", apiRaceTestUrls(0, lookupCount), copyBound)
		// the answers warmed the routes that gave them
		measure("warm", apiRaceTestUrls(lookupCount, lookupCount), lookupCount)
	})
}

// A route that drops its dials is escaped within the GET head start
// (GetPreferredRouteHedgeDelay, the bound a GET on a remembered route has for
// a route gone dark), whatever order a lookup draws its routes in. Two of the
// five routes are black-holed. A lookup alone on a cold network is out on a
// route that works from the start; a burst of lookups on a cold network
// takes every copy slot, and a lookup whose oldest attempt is black-holed
// reaches a route that answered when a slot frees, or moves its attempt there
// at the stall. Every lookup has its answer within the stall and an answer's
// time.
func TestApiRaceEscapesBlackHoledRoutesWithinTheHeadStart(t *testing.T) {
	answerDelay := 100 * time.Millisecond
	for _, lookupCount := range []int{1, apiRaceTestLookupCount} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			platform := newApiRaceTestPlatform(answerDelay)
			platform.blackHoledRoutes["normal"] = true
			platform.blackHoledRoutes["fragment"] = true
			strategy := newApiRaceTestStrategy(t, ctx, platform)
			settings := strategy.settings
			if settings.GetPreferredRouteHedgeDelay < settings.ApiRaceStallTimeout {
				t.Fatalf("stall %s past the GET head start %s", settings.ApiRaceStallTimeout, settings.GetPreferredRouteHedgeDelay)
			}
			bound := settings.ApiRaceStallTimeout + answerDelay
			burst := startApiRaceTestBurst(ctx, strategy, apiRaceTestUrls(0, lookupCount))
			burst.checkAnswered(t)
			elapseds := slices.Sorted(slices.Values(burst.elapseds))
			slowest := elapseds[len(elapseds)-1]
			t.Logf("[api-race] black-holed: %d lookups, median %s, slowest %s, %d attempts; bound %s", lookupCount, elapseds[len(elapseds)/2], slowest, platform.attempts(), bound)
			if bound < slowest {
				t.Errorf("%d lookups: one took %s to escape the black-holed routes, past %s", lookupCount, slowest, bound)
			}
		})
	}
}

// One route left untried costs a race one attempt. At the stall four routes
// are out and have all stalled, and the fifth waits: one of the four gives its
// place to it, and the others keep theirs while the canceled dial has yet to
// return, which takes time here, and after. The stall once canceled three of
// them for the one route, the one that worked among them, since an attempt it
// had canceled no longer counted against the routes left while the next stall
// was due already.
func TestApiRaceStallCancelsOneAttemptForOneRouteLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		platform := newApiRaceTestPlatform(100 * time.Millisecond)
		platform.cancelDelay = 100 * time.Millisecond
		strategy := newApiRaceTestStrategyWithBudget(t, ctx, platform, 64*1024*1024, nil)
		platform.blackHoleAllBut(strategy, []int{})
		settings := strategy.settings
		if settings.ApiRaceRouteMaxCount != 4 {
			t.Fatalf("a race of %d routes at 64 MiB, want 4 of the 5", settings.ApiRaceRouteMaxCount)
		}
		burst := startApiRaceTestBurst(ctx, strategy, apiRaceTestUrls(0, 1))
		defer func() {
			cancel()
			burst.waitGroup.Wait()
		}()
		check := func(name string, elapsed time.Duration, wantCanceledCount int, wantAttemptCount int) {
			time.Sleep(elapsed)
			synctest.Wait()
			if canceledCount, attemptCount := platform.canceled(), platform.attempts(); canceledCount != wantCanceledCount || attemptCount != wantAttemptCount {
				t.Errorf("%s: %d attempts canceled of %d, want %d of %d", name, canceledCount, attemptCount, wantCanceledCount, wantAttemptCount)
			}
		}
		check("before the stall", settings.ApiRaceStallTimeout/2, 0, 4)
		// the canceled dial has not returned
		check("at the stall", settings.ApiRaceStallTimeout/2+platform.cancelDelay/2, 1, 4)
		check("once the place moved", platform.cancelDelay, 1, 5)
		// every route has been tried: the one that gave its place waits for a
		// full turn of another
		check("before a full turn", settings.ApiRaceTurnTimeout-settings.ApiRaceStallTimeout-2*platform.cancelDelay, 1, 5)
		check("after a full turn", 2*platform.cancelDelay, 2, 6)
	})
}

// The same, where the canceled attempt ended but its outcome has not reached
// the call: it is out of the attempts by then, and still the one that gave
// its place.
func TestApiRaceReplacementLastsUntilItsOutcomeIsReceived(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bounds := &apiRaceBounds{
			routeMaxCount: 2,
			copySlots:     newApiRaceCopySlots(1),
			stallTimeout:  time.Second,
			turnTimeout:   6 * time.Second,
		}
		notWarm := func(*clientDialer) bool {
			return false
		}
		next := &apiRaceRoute{}
		attempts := []*apiRaceAttempt{}
		for i := range 3 {
			// the last holds the copy slot
			withCopy := i == 2 && bounds.tryCopySlot()
			_, attempt := bounds.newAttempt(t.Context(), &apiRaceRoute{}, withCopy)
			attempts = append(attempts, attempt)
		}
		time.Sleep(bounds.stallTimeout)
		attempt, _ := bounds.stalledAttempt(next, false, notWarm)
		if attempt != attempts[2] || !bounds.replace(attempt) {
			t.Fatal("the newest attempt did not give its place at the stall")
		}
		bounds.endAttempt(attempt)
		if attempt, _ := bounds.stalledAttempt(next, false, notWarm); attempt != nil {
			t.Error("a second attempt gave its place to the one route waiting")
		}
		if bounds.tryCopySlot() {
			t.Error("the copy slot of the place went back, not to the route that takes the place")
		}
		if !bounds.received(attempt) {
			t.Error("the attempt's place was not the call's once its outcome came")
		}
		if attempt, _ := bounds.stalledAttempt(next, false, notWarm); attempt != attempts[1] {
			t.Error("the next attempt did not give its place to a route still waiting")
		}
	})
}

// A route that gave its place gets another turn, long enough for a handshake
// slower than the stall. One of the five routes works, at each position of
// the race's order in turn, its handshake takes longer than the stall, and
// the others drop their dials. The route that works is canceled at the stall
// at some of the positions, and was once dropped there for the rest of the
// round: its GET failed at the request's timeout. So for a race of four
// places, and for one of two, as a burst that took the copy slots leaves it.
func TestApiRaceGivesACanceledRouteAnotherTurn(t *testing.T) {
	for _, routeMaxCount := range []int{2, 4} {
		for position := range 5 {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				platform := newApiRaceTestPlatform(0)
				strategy := newApiRaceTestStrategy(t, ctx, platform)
				strategy.settings.ApiRaceRouteMaxCount = routeMaxCount
				platform.handshake = 3 * strategy.settings.ApiRaceStallTimeout / 2
				platform.blackHoleAllBut(strategy, []int{position})
				burst := startApiRaceTestBurst(ctx, strategy, apiRaceTestUrls(0, 1))
				burst.waitGroup.Wait()
				if err := burst.errs[0]; err != nil {
					t.Errorf("a race of %d routes, of which route %d works, its handshake %s: no answer in %s: %v", routeMaxCount, position, platform.handshake, burst.elapseds[0], err)
				}
			})
		}
	}
}

// What one cold GET does on a network where some of its five routes work after
// a handshake and the others drop their dials, over every place the routes
// that work can take in the race's order: how many fail, and the median time,
// a failure counted at the request's timeout.
type apiRaceTestOutcome struct {
	runCount     int
	failureCount int
	median       time.Duration
}

func measureApiRaceHandshake(
	t *testing.T,
	memoryBudgetByteCount ByteCount,
	configure func(*ClientStrategySettings),
	handshake time.Duration,
	workingCount int,
) apiRaceTestOutcome {
	t.Helper()
	const routeCount = 5
	outcome := apiRaceTestOutcome{}
	elapseds := []time.Duration{}
	for workingSet := range 1 << routeCount {
		workingPositions := []int{}
		for position := range routeCount {
			if workingSet&(1<<position) != 0 {
				workingPositions = append(workingPositions, position)
			}
		}
		if len(workingPositions) != workingCount {
			continue
		}
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			platform := newApiRaceTestPlatform(0)
			platform.handshake = handshake
			strategy := newApiRaceTestStrategyWithBudget(t, ctx, platform, memoryBudgetByteCount, configure)
			platform.blackHoleAllBut(strategy, workingPositions)
			burst := startApiRaceTestBurst(ctx, strategy, apiRaceTestUrls(0, 1))
			burst.waitGroup.Wait()
			elapsed := burst.elapseds[0]
			if burst.errs[0] != nil {
				outcome.failureCount += 1
				elapsed = strategy.settings.RequestTimeout
			}
			elapseds = append(elapseds, elapsed)
		})
	}
	slices.Sort(elapseds)
	outcome.runCount = len(elapseds)
	outcome.median = elapseds[len(elapseds)/2]
	return outcome
}

// The bounds cost a GET nothing on a slow or censored network: at every
// handshake time from 0.2 to 5 s, with one or two of the five routes working,
// a cold GET fails no more often and takes no longer at the median than in
// the race without the bounds, which is out on ParallelBlockSize (4) routes
// until they end. Each memory budget is held to it.
func TestApiRaceHandshakeSweep(t *testing.T) {
	unbounded := func(settings *ClientStrategySettings) {
		settings.ApiRaceRouteMaxCount = 0
		settings.ApiRaceCopyMaxCount = 0
	}
	for _, workingCount := range []int{1, 2} {
		for _, handshakeMillis := range []int{200, 500, 800, 1200, 1500, 2000, 3000, 4000, 5000} {
			handshake := time.Duration(handshakeMillis) * time.Millisecond
			want := measureApiRaceHandshake(t, 0, unbounded, handshake, workingCount)
			for _, memoryBudgetByteCount := range []ByteCount{32 * 1024 * 1024, 64 * 1024 * 1024, 0} {
				got := measureApiRaceHandshake(t, memoryBudgetByteCount, nil, handshake, workingCount)
				t.Logf(
					"[api-race] %d of 5 routes work, handshake %s, %d MiB: %d of %d fail, median %s; unbounded %d of %d, median %s",
					workingCount, handshake, memoryBudgetByteCount/(1024*1024), got.failureCount, got.runCount, got.median, want.failureCount, want.runCount, want.median,
				)
				if want.failureCount < got.failureCount || want.median < got.median {
					t.Errorf(
						"%d of 5 routes work, handshake %s, %d MiB: %d of %d fail, median %s, worse than the unbounded race's %d and %s",
						workingCount, handshake, memoryBudgetByteCount/(1024*1024), got.failureCount, got.runCount, got.median, want.failureCount, want.median,
					)
				}
			}
		}
	}
}

// On a network that drops every default route, the extenders a round draws
// once it has tried those are what answers, so the routes that gave their
// places wait behind them. All five default routes drop their dials, and one
// of the extenders drawn works, each in the order the race reaches them in
// turn. The first answer comes no later than in the race without the bounds,
// which never reaches an extender while its block holds routes that drop
// their dials; and where the handshake is shorter than the stall, every
// extender is reached one stall after the route before it.
func TestApiRaceHandshakeSweepReachesAnExpandedExtender(t *testing.T) {
	unbounded := func(settings *ClientStrategySettings) {
		settings.ApiRaceRouteMaxCount = 0
		settings.ApiRaceCopyMaxCount = 0
	}
	// the time of the GET's answer, the request's timeout for none
	measure := func(memoryBudgetByteCount ByteCount, configure func(*ClientStrategySettings), handshake time.Duration, workingIndex int) (elapsed time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			directory, rootPrivateKey := newTestExtenderDirectory(t, newTestClock(), func(settings *ExtenderDirectorySettings) {
				settings.Now = time.Now
			})
			for _, ip := range []string{"192.0.2.9", "192.0.2.10", "192.0.2.11"} {
				record := signTestRecord(t, rootPrivateKey, newTestExtenderKey(t), time.Now(), time.Now().Add(24*time.Hour), testExtenderAddress(ip))
				if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
					t.Fatal(err)
				}
			}
			strategy := newApiRaceTestStrategyWithBudget(t, ctx, newApiRaceTestPlatform(0), memoryBudgetByteCount, func(settings *ClientStrategySettings) {
				settings.ExtenderDirectory = directory
				if configure != nil {
					configure(settings)
				}
			})
			var stateLock sync.Mutex
			extenderIndexes := map[*clientDialer]int{}
			startTime := time.Now()
			result := strategy.parallelEvalWithRouteHedge(ctx, false, func(ctx context.Context, dialer *clientDialer) *evalResult {
				works := dialer.IsExtender() && func() bool {
					stateLock.Lock()
					defer stateLock.Unlock()
					index, ok := extenderIndexes[dialer]
					if !ok {
						index = len(extenderIndexes)
						extenderIndexes[dialer] = index
					}
					return index == workingIndex
				}()
				var connected <-chan time.Time
				if works {
					connected = time.After(handshake)
				}
				select {
				case <-ctx.Done():
					return &evalResult{err: ctx.Err()}
				case <-connected:
					return &evalResult{}
				}
			}, preferredHttpAttemptContext, strategy.settings.GetPreferredRouteHedgeDelay, true)
			elapsed = time.Since(startTime)
			if result == nil && elapsed != strategy.settings.RequestTimeout {
				t.Errorf("no answer, and the GET ended at %s", elapsed)
			}
		})
		return elapsed
	}
	settings := DefaultClientStrategySettings()
	for _, memoryBudgetByteCount := range []ByteCount{32 * 1024 * 1024, 64 * 1024 * 1024, 0} {
		for _, handshakeMillis := range []int{200, 500, 800, 1500, 2000, 3000, 5000} {
			handshake := time.Duration(handshakeMillis) * time.Millisecond
			elapseds := []time.Duration{}
			for workingIndex := range settings.ExpandExtenderProfileCount {
				elapsed := measure(memoryBudgetByteCount, nil, handshake, workingIndex)
				elapseds = append(elapseds, elapsed)
				if want := measure(memoryBudgetByteCount, unbounded, handshake, workingIndex); want < elapsed {
					t.Errorf("%d MiB, handshake %s: extender %d answered at %s, after the %s of the unbounded race", memoryBudgetByteCount/(1024*1024), handshake, workingIndex, elapsed, want)
				}
				// the fifth default route is tried at the first stall
				if want := time.Duration(workingIndex+2)*settings.ApiRaceStallTimeout + handshake; handshake < settings.ApiRaceStallTimeout && want < elapsed {
					t.Errorf("%d MiB, handshake %s: extender %d answered at %s, want by %s", memoryBudgetByteCount/(1024*1024), handshake, workingIndex, elapsed, want)
				}
			}
			t.Logf("[api-race] no default route works, %d MiB, handshake %s: the extenders answer at %v", memoryBudgetByteCount/(1024*1024), handshake, elapseds)
		}
	}
}

// Where the default routes are refused at once, the race without the bounds
// reaches extenders as well: four at once, and no other while those hold
// their places. The strategy's custom extenders are its only routes here, in
// the order it draws them, and one of the eight works, each in turn. With the
// bounds the race reaches each of them no later, it fails for no more of
// them, and its median time is no longer: the newest of the first four gives
// its place to the others.
func TestApiRaceHandshakeSweepOverExtendersAlone(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("192.0.2.11"), netip.MustParseAddr("192.0.2.12"), netip.MustParseAddr("192.0.2.13")}
	connectModes := []ExtenderConnectMode{ExtenderConnectModeTcpTls, ExtenderConnectModeQuic, ExtenderConnectModeDns}
	// When each extender is first dialed while it is the one that works and
	// when it answers, each the request's timeout for never, and how many
	// requests fail.
	measure := func(memoryBudgetByteCount ByteCount, configure func(*ClientStrategySettings), handshake time.Duration) (reachTimes []time.Duration, elapseds []time.Duration, failureCount int) {
		for workingIndex := range DefaultClientStrategySettings().ExpandExtenderProfileCount {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				strategy := newApiRaceTestStrategyWithBudget(t, ctx, newApiRaceTestPlatform(0), memoryBudgetByteCount, configure)
				extenderIpSecrets := map[netip.Addr]string{}
				for _, ip := range ips {
					extenderIpSecrets[ip] = "synthetic-secret"
				}
				strategy.SetCustomExtenders(extenderIpSecrets)
				startTime := time.Now()
				var stateLock sync.Mutex
				reachTime := strategy.settings.RequestTimeout
				result := strategy.parallelEvalWithRouteHedge(ctx, false, func(ctx context.Context, dialer *clientDialer) *evalResult {
					index := len(connectModes)*slices.Index(ips, dialer.extenderConfig.Ip) + slices.Index(connectModes, dialer.extenderConfig.Profile.ConnectMode)
					var connected <-chan time.Time
					if index == workingIndex {
						func() {
							stateLock.Lock()
							defer stateLock.Unlock()
							reachTime = min(reachTime, time.Since(startTime))
						}()
						connected = time.After(handshake)
					}
					select {
					case <-ctx.Done():
						return &evalResult{err: ctx.Err()}
					case <-connected:
						return &evalResult{}
					}
				}, preferredHttpAttemptContext, strategy.settings.GetPreferredRouteHedgeDelay, true)
				if result == nil {
					failureCount += 1
				}
				reachTimes = append(reachTimes, reachTime)
				elapseds = append(elapseds, time.Since(startTime))
			})
		}
		return
	}
	median := func(elapseds []time.Duration) time.Duration {
		sortedElapseds := slices.Sorted(slices.Values(elapseds))
		n := len(sortedElapseds)
		return (sortedElapseds[(n-1)/2] + sortedElapseds[n/2]) / 2
	}
	for _, handshakeMillis := range []int{200, 500, 800, 1500, 2000, 3000, 5000} {
		handshake := time.Duration(handshakeMillis) * time.Millisecond
		wantReachTimes, wantElapseds, wantFailureCount := measure(0, func(settings *ClientStrategySettings) {
			settings.ApiRaceRouteMaxCount = 0
			settings.ApiRaceCopyMaxCount = 0
		}, handshake)
		for _, memoryBudgetByteCount := range []ByteCount{32 * 1024 * 1024, 64 * 1024 * 1024, 0} {
			name := fmt.Sprintf("extenders alone, %d MiB, handshake %s", memoryBudgetByteCount/(1024*1024), handshake)
			reachTimes, elapseds, failureCount := measure(memoryBudgetByteCount, nil, handshake)
			t.Logf(
				"[api-race] %s: reached at %v, answer at %v, %d fail; unbounded reached at %v, answer at %v, %d fail",
				name, reachTimes, elapseds, failureCount, wantReachTimes, wantElapseds, wantFailureCount,
			)
			for i, reachTime := range reachTimes {
				if wantReachTimes[i] < reachTime {
					t.Errorf("%s: extender %d reached at %s, after the %s of the unbounded race", name, i, reachTime, wantReachTimes[i])
				}
			}
			if wantFailureCount < failureCount || median(wantElapseds) < median(elapseds) {
				t.Errorf(
					"%s: %d of %d fail, median %s, worse than the unbounded race's %d and %s",
					name, failureCount, len(elapseds), median(elapseds), wantFailureCount, median(wantElapseds),
				)
			}
		}
	}
}

// Identical GETs at once are one request (apart from its race's copy), and
// every caller gets its answer.
func TestHttpGetCoalescedLookupsEachGetTheAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		platform := newApiRaceTestPlatform(100 * time.Millisecond)
		strategy := newApiRaceTestStrategy(t, ctx, platform)
		urls := slices.Repeat(apiRaceTestUrls(0, 1), 16)
		platform.hold()
		burst := startApiRaceTestBurst(ctx, strategy, urls)
		synctest.Wait()
		heldCount, maxUrlCount, _ := platform.held()
		if strategy.settings.ApiRaceRouteMaxCount < heldCount || heldCount != maxUrlCount {
			t.Errorf("%d identical lookups hold %d attempts, past the %d routes of one request", len(urls), heldCount, strategy.settings.ApiRaceRouteMaxCount)
		}
		platform.releaseHeld()
		burst.checkAnswered(t)
		if attemptCount := platform.attempts(); strategy.settings.ApiRaceRouteMaxCount < attemptCount {
			t.Errorf("%d identical lookups sent %d attempts", len(urls), attemptCount)
		}
	})
}

// The error a shared GET ends with is every caller's: a refusal answer
// (not one the GET retries) reaches each of them as its status.
func TestHttpGetCoalescedLookupsEachGetTheError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		platform := newApiRaceTestPlatform(100 * time.Millisecond)
		platform.statusCode = http.StatusNotFound
		strategy := newApiRaceTestStrategy(t, ctx, platform)
		urls := slices.Repeat(apiRaceTestUrls(0, 1), 16)
		platform.hold()
		burst := startApiRaceTestBurst(ctx, strategy, urls)
		synctest.Wait()
		platform.releaseHeld()
		burst.waitGroup.Wait()
		for i, err := range burst.errs {
			var statusErr *HttpStatusError
			if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound || burst.answers[i] != nil {
				t.Errorf("lookup %d: answer %q, err %v, want the 404", i, burst.answers[i], err)
			}
		}
		if attemptCount := platform.attempts(); strategy.settings.ApiRaceRouteMaxCount < attemptCount {
			t.Errorf("%d identical lookups sent %d attempts", len(urls), attemptCount)
		}
	})
}

// A shared GET's runner whose context ends leaves its waiters their answer:
// they send the request again, and each gets the answer.
func TestHttpGetCoalescedWaitersOutliveTheirRunner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		platform := newApiRaceTestPlatform(100 * time.Millisecond)
		strategy := newApiRaceTestStrategy(t, ctx, platform)
		url := apiRaceTestUrls(0, 1)[0]
		platform.hold()
		runnerCtx, runnerCancel := context.WithCancel(ctx)
		runner := startApiRaceTestBurst(runnerCtx, strategy, []string{url})
		synctest.Wait()
		waiters := startApiRaceTestBurst(ctx, strategy, slices.Repeat([]string{url}, 8))
		synctest.Wait()
		runnerCancel()
		runner.waitGroup.Wait()
		if runner.errs[0] == nil {
			t.Errorf("the runner's request outlived its context: %q", runner.answers[0])
		}
		synctest.Wait()
		platform.releaseHeld()
		waiters.checkAnswered(t)
	})
}

// A /hello proves the socket its own request takes, so identical ones at
// once each send their own, by either entry point: the data GET's, which
// shares identical GETs, and the raw one, which shares none. Each request
// races one route, so the requests at the platform are the hellos sent.
func TestHttpGetHelloIsNeverShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		platform := newApiRaceTestPlatform(100 * time.Millisecond)
		strategy := newApiRaceTestStrategy(t, ctx, platform)
		strategy.settings.ApiRaceRouteMaxCount = 1
		helloUrl := "https://api.example/hello"
		const helloCount = 4
		platform.hold()
		var waitGroup sync.WaitGroup
		for i := range helloCount {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				var err error
				if i%2 == 0 {
					_, err = HttpGetWithStrategyRaw(ctx, strategy, helloUrl, "")
				} else {
					_, err = HttpGetWithStrategy(ctx, strategy, helloUrl, "", json.RawMessage(nil), NewNoopApiCallback[json.RawMessage]())
				}
				if err != nil {
					t.Errorf("hello %d: %v", i, err)
				}
			}()
		}
		synctest.Wait()
		if heldCount, _, _ := platform.held(); heldCount != helloCount {
			t.Errorf("%d hellos at once sent %d requests, want one each", helloCount, heldCount)
		}
		platform.releaseHeld()
		waitGroup.Wait()
	})
}

// A complete short answer marks its route answered on the network, which
// makes it warm for a GET's race only: its score, the delivery evidence that
// a POST's serial attempt and every other race read, and so a POST's hello,
// stay as they were. A failure of the route there, and the network's end,
// end the mark.
func TestStrategyShortAnswerWarmsItsRouteForGetRacesOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(apiRaceTestAnswer)
	}))
	defer server.Close()
	strategy, dialer := newDeliveryTestStrategy(t, nil)
	strategy.SetNetworkId("synthetic-network-a")
	base := strategy.dialerWeights(false)[dialer]
	if strategy.dialerWarm(dialer, true) || strategy.dialerWarm(dialer, false) {
		t.Fatal("a route was warm before any answer")
	}
	get := func() {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		result, err := strategy.HttpParallel(request)
		if err != nil || !bytes.Equal(result.bodyBytes, apiRaceTestAnswer) {
			t.Fatalf("answer %v, err %v", result, err)
		}
	}
	get()
	if !strategy.dialerWarm(dialer, true) {
		t.Fatal("a complete answer left its route cold for a GET's race")
	}
	if strategy.dialerWarm(dialer, false) || strategy.dialerDelivered(dialer) || strategy.dialerWeights(false)[dialer] != base {
		t.Fatal("a short answer counted as delivery")
	}
	info := strategy.dialerInfo(dialer)
	strategy.scores.recordVerdict(info.delivery.networkId, info.delivery.dialerKey, verdictStalled)
	if strategy.dialerWarm(dialer, true) {
		t.Fatal("the route stayed warm after it stalled")
	}
	get()
	if !strategy.dialerWarm(dialer, true) {
		t.Fatal("a later answer left its route cold")
	}
	strategy.networkChanged()
	if strategy.dialerWarm(dialer, true) {
		t.Fatal("the route stayed warm on the next network")
	}
}

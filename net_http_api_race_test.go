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
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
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
// request at once, and the platform answers it after answerDelay, or, while it
// holds, once released. It counts the attempts it holds, in all and by url.
type apiRaceTestPlatform struct {
	answerDelay time.Duration

	stateLock        sync.Mutex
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

func (self *apiRaceTestPlatform) roundTripper(route string) http.RoundTripper {
	return serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
		ctx := request.Context()
		blackHoled, holding, release, statusCode := func() (bool, bool, chan struct{}, int) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.attemptCount += 1
			return self.blackHoledRoutes[route], self.holding, self.release, self.statusCode
		}()
		if blackHoled {
			// the route drops the dial: nothing is written, nothing answers
			<-ctx.Done()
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
	previousBudget := MemoryBudget()
	SetMemoryBudget(apiRaceTestMemoryTargetByteCount)
	t.Cleanup(func() {
		SetMemoryBudget(previousBudget)
	})
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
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
// is out on at most ApiRaceRouteMaxCount (2) routes, the lookups together on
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
		if routeBound != 2 || settings.ApiRaceCopyMaxCount != 8 {
			t.Fatalf("at the 32-MiB target: %d routes a request and %d copies, want 2 and 8", routeBound, settings.ApiRaceCopyMaxCount)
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
// five routes are black-holed. A lookup alone on a cold network whose two
// places hold both of them gives the newer one's place to the next route at
// the stall (ApiRaceStallTimeout, 1 s); a burst of lookups on a cold network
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

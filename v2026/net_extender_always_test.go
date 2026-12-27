package connect

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Always use extenders (EXTENDER.md E9) and the path weight in every selection
// (E8, 2026-12-04). With the setting on, a strategy draws its extender dialers
// alone, keeps trying them when none answers and reports that none did, reads
// the hint through them for the platform's point only, and its platform
// transports dial no h3; off, it is the strategy it was. The serial eval orders
// its delivered dialers by the weighted draw, as a race does. Every random draw
// here is a seeded generator's (CODESTYLE.md "Randomness"), and every wait is
// on an event or on a synctest bubble's virtual clock.

// The dialers the evals of a test tried, in the order they reached the
// evaluator. Safe for concurrent use.
type testEvalRecorder struct {
	stateLock sync.Mutex
	dialers   []*clientDialer
}

// An evaluator that records the dialer and succeeds.
func (self *testEvalRecorder) succeed(ctx context.Context, dialer *clientDialer) *evalResult {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.dialers = append(self.dialers, dialer)
	return &evalResult{}
}

// The dialers tried since the last take.
func (self *testEvalRecorder) take() []*clientDialer {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	dialers := self.dialers
	self.dialers = nil
	return dialers
}

func testIsExtenderDialer(dialer *clientDialer) bool {
	return dialer != nil && dialer.extenderConfig != nil
}

// Applies one open record of the country for each address, tcp only.
func applyTestAlwaysRecords(
	t *testing.T,
	directory *ExtenderDirectory,
	rootPrivateKey ed25519.PrivateKey,
	clock *testClock,
	countryCodeIps map[string]netip.Addr,
) {
	t.Helper()
	for countryCode, ip := range countryCodeIps {
		record := signTestPathRecord(t, rootPrivateKey, clock, countryCode, testExtenderAddress(ip.String(), ExtenderCarrierTcp))
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
	}
}

// Off, a race starts with the direct dialers and one of them wins. On, the
// race, the websocket race and the serial eval try extender dialers alone and
// win through one. Off again, the direct dialers are drawn again.
func TestClientStrategyAlwaysUseExtendersEvalsOnlyExtenderDialers(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	clientStrategy, directory, rootPrivateKey := newTestExtenderStrategy(t, clock, nil)
	applyTestAlwaysRecords(t, directory, rootPrivateKey, clock, map[string]netip.Addr{
		"fi": netip.MustParseAddr("192.0.2.40"),
		"se": netip.MustParseAddr("192.0.2.41"),
	})
	recorder := &testEvalRecorder{}
	ctx := context.Background()

	if clientStrategy.AlwaysUseExtenders() {
		t.Fatal("always use extenders is on in a new strategy, expected off")
	}
	result := clientStrategy.parallelEval(ctx, false, recorder.succeed)
	if result == nil || result.dialer == nil || testIsExtenderDialer(result.dialer) {
		t.Fatalf("off: the race was won by %v, expected a direct dialer", result)
	}
	if !slices.ContainsFunc(recorder.take(), func(dialer *clientDialer) bool { return !testIsExtenderDialer(dialer) }) {
		t.Fatal("off: no direct dialer was tried")
	}

	generation := func() uint64 {
		clientStrategy.mutex.Lock()
		defer clientStrategy.mutex.Unlock()
		return clientStrategy.dialerGeneration
	}
	generationBefore := generation()
	clientStrategy.SetAlwaysUseExtenders(true)
	if !clientStrategy.AlwaysUseExtenders() {
		t.Fatal("always use extenders is off after it was set")
	}
	if generation() == generationBefore {
		t.Error("the dialer generation did not change with the setting: a snapshot or verified route taken before would still be current")
	}
	evals := []struct {
		name string
		eval func() *evalResult
	}{
		{name: "race", eval: func() *evalResult { return clientStrategy.parallelEval(ctx, false, recorder.succeed) }},
		{name: "websocket race", eval: func() *evalResult { return clientStrategy.parallelEval(ctx, true, recorder.succeed) }},
		{name: "serial", eval: func() *evalResult { return clientStrategy.serialEval(ctx, recorder.succeed, recorder.succeed) }},
	}
	for _, c := range evals {
		result := c.eval()
		if result == nil || !testIsExtenderDialer(result.dialer) {
			t.Fatalf("on: the %s was won by %v, expected an extender dialer", c.name, result)
		}
		tried := recorder.take()
		if len(tried) == 0 {
			t.Fatalf("on: the %s tried nothing", c.name)
		}
		for _, dialer := range tried {
			if !testIsExtenderDialer(dialer) {
				t.Fatalf("on: the %s tried the direct dialer %q", c.name, dialer.description)
			}
		}
	}

	clientStrategy.SetAlwaysUseExtenders(false)
	weights, _, _ := clientStrategy.dialerWeightsSnapshot(false)
	directCount := 0
	for dialer := range weights {
		if !testIsExtenderDialer(dialer) {
			directCount += 1
		}
	}
	if directCount == 0 {
		t.Fatal("off again: no direct dialer is drawn")
	}
}

// With no extender at all, a round dials nothing -- no direct dialer stands
// in -- and reports that no extender was reached. The same eval keeps trying,
// and wins through the first extender the directory learns, which clears the
// report.
func TestClientStrategyAlwaysUseExtendersWithNoExtenderKeepsTryingExtenders(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	clientStrategy, directory, rootPrivateKey := newTestExtenderStrategy(t, clock, func(settings *ClientStrategySettings) {
		// a short pause between rounds, so the one eval goes on trying within
		// the test
		settings.ReconnectTimeout = 10 * time.Millisecond
	})
	clientStrategy.SetAlwaysUseExtenders(true)
	recorder := &testEvalRecorder{}

	unreachable, unreachableNotify := clientStrategy.ExtenderUnreachableMonitor().Get()
	if unreachable {
		t.Fatal("unreachable before any round")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan *evalResult, 1)
	go func() {
		results <- clientStrategy.parallelEval(ctx, false, recorder.succeed)
	}()
	select {
	case <-unreachableNotify:
	case result := <-results:
		t.Fatalf("the eval ended with %v before a round found no extender", result)
	}
	if !clientStrategy.ExtenderUnreachableMonitor().Value() {
		t.Fatal("a round with no extender did not report one unreachable")
	}
	if tried := recorder.take(); len(tried) != 0 {
		t.Fatalf("with no extender the eval tried %d dialers, the first %q, expected none", len(tried), tried[0].description)
	}

	applyTestAlwaysRecords(t, directory, rootPrivateKey, clock, map[string]netip.Addr{
		"fi": netip.MustParseAddr("192.0.2.42"),
	})
	result := <-results
	if result == nil || !testIsExtenderDialer(result.dialer) {
		t.Fatalf("the eval ended with %v, expected a win through the extender", result)
	}
	for _, dialer := range recorder.take() {
		if !testIsExtenderDialer(dialer) {
			t.Fatalf("the eval tried the direct dialer %q", dialer.description)
		}
	}
	if clientStrategy.ExtenderUnreachableMonitor().Value() {
		t.Fatal("an extender's win did not clear the report")
	}

	// off clears it too, and an eval no longer reports any
	clientStrategy.ExtenderUnreachableMonitor().Set(true)
	clientStrategy.SetAlwaysUseExtenders(false)
	if clientStrategy.ExtenderUnreachableMonitor().Value() {
		t.Fatal("turning the setting off did not clear the report")
	}
}

// The extender the serial eval tries first among those that delivered alike
// is drawn by their path weights (E8), as a race draws it: the one on this
// client's path to the platform first in proportion to its share. Before
// 2026-12-04 the serial eval took the map's order, half each.
func TestClientStrategySerialEvalOrdersDeliveredDialersByThePathWeight(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	clientStrategy, directory, rootPrivateKey := newTestExtenderStrategy(t, clock, nil)
	onPathIp := netip.MustParseAddr("192.0.2.30")
	detourIp := netip.MustParseAddr("192.0.2.31")
	applyTestAlwaysRecords(t, directory, rootPrivateKey, clock, map[string]netip.Addr{
		"fi": onPathIp,
		"br": detourIp,
	})
	directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)
	expandedDialers := clientStrategy.expandExtenderDialers()
	if len(expandedDialers) != 2 {
		t.Fatalf("dialers = %d, expected one per address", len(expandedDialers))
	}
	// delivery read from the success ratio, a strategy without scores, and one
	// success each, so the two delivered alike and the path weight alone tells
	// them apart
	clientStrategy.mutex.Lock()
	clientStrategy.scores = nil
	clientStrategy.dialerShuffleRandom = mathrand.New(mathrand.NewPCG(1204, 9))
	clientStrategy.mutex.Unlock()
	for _, dialer := range expandedDialers {
		dialer.Update(context.Background(), nil)
	}

	pathWeights := directory.PathWeights([]netip.Addr{onPathIp, detourIp})
	if !(pathWeights[onPathIp] == 1 && pathWeights[detourIp] < 0.7) {
		t.Fatalf("path weights on-path %v, detour %v: expected 1 and a detour well below", pathWeights[onPathIp], pathWeights[detourIp])
	}
	expectedShare := float64(pathWeights[onPathIp]) / float64(pathWeights[onPathIp]+pathWeights[detourIp])

	const evalCount = 10000
	recorder := &testEvalRecorder{}
	counts := map[netip.Addr]int{}
	for range evalCount {
		result := clientStrategy.serialEval(context.Background(), recorder.succeed, recorder.succeed)
		tried := recorder.take()
		if result == nil || len(tried) != 1 || !testIsExtenderDialer(tried[0]) {
			t.Fatalf("the serial eval tried %d dialers, expected the first delivered extender alone", len(tried))
		}
		counts[tried[0].extenderConfig.Ip] += 1
	}
	share := float64(counts[onPathIp]) / evalCount
	if 0.02 < math.Abs(share-expectedShare) {
		t.Fatalf("on-path tried first %v of the time, expected %v, its share of the path weights", share, expectedShare)
	}
}

// With the setting on, the selection weighs the extender dialers alone, each by
// its delivery weight times its path weight, and the strategy's own weighted
// order puts the on-path extender first in proportion to its share.
func TestClientStrategyAlwaysUseExtendersWeighsTheExtendersByThePath(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	clientStrategy, directory, rootPrivateKey := newTestExtenderStrategy(t, clock, nil)
	onPathIp := netip.MustParseAddr("192.0.2.32")
	detourIp := netip.MustParseAddr("192.0.2.33")
	applyTestAlwaysRecords(t, directory, rootPrivateKey, clock, map[string]netip.Addr{
		"fi": onPathIp,
		"jp": detourIp,
	})
	directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)
	if expandedDialers := clientStrategy.expandExtenderDialers(); len(expandedDialers) != 2 {
		t.Fatalf("dialers = %d, expected one per address", len(expandedDialers))
	}
	clientStrategy.SetAlwaysUseExtenders(true)
	clientStrategy.mutex.Lock()
	clientStrategy.dialerShuffleRandom = mathrand.New(mathrand.NewPCG(1204, 31))
	clientStrategy.mutex.Unlock()

	weights, _, _ := clientStrategy.dialerWeightsSnapshot(false)
	ipWeights := map[netip.Addr]float32{}
	for dialer, weight := range weights {
		if !testIsExtenderDialer(dialer) {
			t.Fatalf("the selection weighs the direct dialer %q", dialer.description)
		}
		ipWeights[dialer.extenderConfig.Ip] = weight
	}
	if len(ipWeights) != 2 {
		t.Fatalf("weighed %d extenders, expected 2", len(ipWeights))
	}
	pathWeights := directory.PathWeights([]netip.Addr{onPathIp, detourIp})
	if 1e-6 < math.Abs(float64(ipWeights[detourIp]/ipWeights[onPathIp]-pathWeights[detourIp]/pathWeights[onPathIp])) {
		t.Fatalf("weight ratio %v, expected the path weight ratio %v", ipWeights[detourIp]/ipWeights[onPathIp], pathWeights[detourIp]/pathWeights[onPathIp])
	}
	expectedShare := float64(pathWeights[onPathIp]) / float64(pathWeights[onPathIp]+pathWeights[detourIp])

	const drawCount = 20000
	counts := map[netip.Addr]int{}
	for range drawCount {
		dialers := []*clientDialer{}
		for dialer := range weights {
			dialers = append(dialers, dialer)
		}
		clientStrategy.shuffleDialers(dialers, weights)
		counts[dialers[0].extenderConfig.Ip] += 1
	}
	share := float64(counts[onPathIp]) / drawCount
	if 0.015 < math.Abs(share-expectedShare) {
		t.Fatalf("on-path drawn first %v of the time, expected %v", share, expectedShare)
	}
}

// Off, the hint and a request reach the operator through this host's own
// dial. On, neither dials directly: both go through the extender, and the hint
// keeps only the platform's point, since the rest placed the extender.
func TestClientStrategyAlwaysUseExtendersDialsNothingDirect(t *testing.T) {
	hintBody := `{"continent_code":"EU","country_code":"fi","coordinates":{"lat":60.2,"lon":24.9},"platform_coordinates":{"lat":37.5,"lon":-122}}`
	server := newFamilyHttptestServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, hintBody)
	}))
	defer server.Close()
	serverAddr := server.Listener.Addr().String()

	// every direct dial of the strategy, and of the direct strategy the hint
	// builds from it, goes through the settings' dial
	var directDialCount atomic.Int64
	settings := DefaultClientStrategySettings()
	settings.GetPreferredRouteHedgeDelay = 0
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			directDialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clientStrategy := NewClientStrategy(ctx, settings)
	defer clientStrategy.Close()

	result, err := GetExtenderHint(ctx, clientStrategy, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if result.CountryCode != "fi" || result.Coordinates == nil {
		t.Fatalf("off: the hint placed this client at %q %v, expected the operator's whole answer", result.CountryCode, result.Coordinates)
	}
	if directDialCount.Load() == 0 {
		t.Fatal("off: the hint was read without a direct dial")
	}

	// a stand-in extender: its plain dial reaches the server, which is what a
	// relay does with what the strategy sends through it
	var extenderDialCount atomic.Int64
	extenderDialer := newExtenderClientDialer(clientStrategy.settings, &ExtenderConfig{
		Ip:      netip.MustParseAddr("192.0.2.43"),
		Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeTcpTls},
	}, nil)
	extenderDialer.dialContext = func(ctx context.Context, network string, addr string) (net.Conn, error) {
		extenderDialCount.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", serverAddr)
	}
	clientStrategy.mutex.Lock()
	clientStrategy.dialers[extenderDialer] = true
	clientStrategy.dialerGeneration++
	clientStrategy.mutex.Unlock()

	clientStrategy.SetAlwaysUseExtenders(true)
	directDialCount.Store(0)
	if _, err := HttpGetWithStrategyRaw(ctx, clientStrategy, server.URL+"/status", ""); err != nil {
		t.Fatal(err)
	}
	result, err = GetExtenderHint(ctx, clientStrategy, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if count := directDialCount.Load(); count != 0 {
		t.Fatalf("on: %d direct dials, expected none", count)
	}
	if extenderDialCount.Load() == 0 {
		t.Fatal("on: nothing went through the extender")
	}
	if result.CountryCode != "" || result.ContinentCode != "" || result.Coordinates != nil {
		t.Fatalf("on: the hint kept the place %q %q %v, which is the extender's", result.ContinentCode, result.CountryCode, result.Coordinates)
	}
	if !extenderTestSamePoint(result.PlatformCoordinates, testPathPoint(37.5, -122)) {
		t.Fatalf("on: the hint's platform %v, expected the operator's", result.PlatformCoordinates)
	}
}

// A direct h3 carrier ends when the setting turns on -- the strategy kicks it
// -- and no h3 dial follows while it is on, however long; once it is off the
// carrier dials and connects again.
func TestH3WaitsWhileEveryDialGoesThroughAnExtender(t *testing.T) {
	h3FailureSessionTest(t, h3FakePeerConfig{}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
		clientStrategy := fixture.transport.clientStrategy
		sockets, _ := network.clientSocketsMade()
		socketCount := len(sockets)

		clientStrategy.SetAlwaysUseExtenders(true)
		if took := fixture.waitFor(10*time.Second, func() bool { return fixture.withdrawCount.Load() == 1 }); took < 0 {
			t.Fatal("the direct h3 carrier was not ended when every dial went through an extender")
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if sockets, _ := network.clientSocketsMade(); len(sockets) != socketCount {
			t.Fatalf("h3 opened %d sockets while every dial goes through an extender, expected none", len(sockets)-socketCount)
		}
		if count := fixture.publishCount.Load(); count != 1 {
			t.Fatalf("published %d times while every dial goes through an extender, expected the first carrier alone", count)
		}

		clientStrategy.SetAlwaysUseExtenders(false)
		if took := fixture.waitFor(2*time.Minute, func() bool { return fixture.publishCount.Load() == 2 }); took < 0 {
			t.Fatal("h3 did not connect again once the setting was off")
		}
	})
}

// Turning the setting on closes the direct connections an earlier request
// left pooled, so no direct connection to the platform outlives the change,
// and the next request goes through the extender on a connection of its own.
// Both requests enter through HttpGetWithStrategyRaw on a strategy built from
// DefaultClientStrategySettings, whose race dials every direct route; the
// server sees each connection's state.
func TestClientStrategyAlwaysUseExtendersClosesThePooledDirectConnections(t *testing.T) {
	// the server's last state of each connection, by its client address
	var stateLock sync.Mutex
	connStates := map[string]http.ConnState{}
	stateChanged := NewMonitor()
	server := newFamilyHttptestUnstartedServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	}))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		stateLock.Lock()
		defer stateLock.Unlock()
		connStates[conn.RemoteAddr().String()] = state
		stateChanged.NotifyAll()
	}
	server.Start()
	defer server.Close()
	serverAddr := server.Listener.Addr().String()

	// the local address of every direct connection the strategy dialed
	var directAddrs sync.Map
	var directDialCount atomic.Int64
	settings := DefaultClientStrategySettings()
	settings.GetPreferredRouteHedgeDelay = 0
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			directDialCount.Add(1)
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err == nil {
				directAddrs.Store(conn.LocalAddr().String(), true)
			}
			return conn, err
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clientStrategy := NewClientStrategy(ctx, settings)
	defer clientStrategy.Close()

	if _, err := HttpGetWithStrategyRaw(ctx, clientStrategy, server.URL+"/status", ""); err != nil {
		t.Fatal(err)
	}
	if directDialCount.Load() == 0 {
		t.Fatal("off: the request was served without a direct dial")
	}
	// the direct connections that served the request and stay pooled
	pooledAddrs := func() []string {
		stateLock.Lock()
		defer stateLock.Unlock()
		addrs := []string{}
		directAddrs.Range(func(key any, _ any) bool {
			if addr := key.(string); connStates[addr] == http.StateIdle {
				addrs = append(addrs, addr)
			}
			return true
		})
		return addrs
	}()
	if len(pooledAddrs) == 0 {
		t.Fatal("off: the request left no direct connection pooled")
	}

	// a stand-in extender: its plain dial reaches the server, which is what a
	// relay does with what the strategy sends through it
	var extenderDialCount atomic.Int64
	extenderDialer := newExtenderClientDialer(clientStrategy.settings, &ExtenderConfig{
		Ip:      netip.MustParseAddr("192.0.2.44"),
		Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeTcpTls},
	}, nil)
	extenderDialer.dialContext = func(ctx context.Context, network string, addr string) (net.Conn, error) {
		extenderDialCount.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", serverAddr)
	}
	clientStrategy.mutex.Lock()
	clientStrategy.dialers[extenderDialer] = true
	clientStrategy.dialerGeneration++
	clientStrategy.mutex.Unlock()

	clientStrategy.SetAlwaysUseExtenders(true)
	for {
		openCount, update := func() (int, chan struct{}) {
			stateLock.Lock()
			defer stateLock.Unlock()
			update := stateChanged.NotifyChannel()
			openCount := 0
			for _, addr := range pooledAddrs {
				if connStates[addr] != http.StateClosed {
					openCount += 1
				}
			}
			return openCount, update
		}()
		if openCount == 0 {
			break
		}
		select {
		case <-update:
		case <-ctx.Done():
			t.Fatalf("on: %d of the %d pooled direct connections stayed open after every dial went through an extender", openCount, len(pooledAddrs))
		}
	}

	directDialCount.Store(0)
	if _, err := HttpGetWithStrategyRaw(ctx, clientStrategy, server.URL+"/status", ""); err != nil {
		t.Fatal(err)
	}
	if count := directDialCount.Load(); count != 0 {
		t.Fatalf("on: %d direct dials, expected none", count)
	}
	if extenderDialCount.Load() == 0 {
		t.Fatal("on: the request did not go through the extender")
	}
}

// The replacement h1 a window mint prepares (prepareReplacementH1) is a direct
// TLS dial to the platform through the strategy's sole direct route. Off, the
// route is eligible and the platform sees the prepared connection. On, nothing
// is prepared and the platform sees no connection: the window's h1, which the
// setting makes every window transport's mode, dials through an extender.
func TestClientStrategyAlwaysUseExtendersPreparesNoDirectReplacementH1(t *testing.T) {
	var connectionCount atomic.Int64
	platform := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	platform.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connectionCount.Add(1)
		}
	}
	platform.StartTLS()
	defer platform.Close()
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	clientStrategy, dialer := newDeliveryTestStrategy(t, tlsConfig)
	address := strings.TrimPrefix(platform.URL, "https://")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	settings := DefaultPlatformTransportSettings()

	preparation := clientStrategy.prepareReplacementH1(ctx, "wss://"+address, settings)
	if preparation == nil {
		t.Fatal("off: the sole direct route was not eligible for a prepared h1")
	}
	conn, reservation := preparation.take(ctx, dialer, address)
	if conn == nil {
		t.Fatal("off: no TLS connection was prepared")
	}
	conn.Close()
	if reservation != nil {
		reservation.Release()
	}
	if count := connectionCount.Load(); count != 1 {
		t.Fatalf("off: the platform saw %d connections, expected the prepared one", count)
	}

	clientStrategy.SetAlwaysUseExtenders(true)
	if preparation := clientStrategy.prepareReplacementH1(ctx, "wss://"+address, settings); preparation != nil {
		conn, reservation := preparation.take(ctx, dialer, address)
		if conn != nil {
			conn.Close()
		}
		if reservation != nil {
			reservation.Release()
		}
		t.Fatal("on: a direct h1 was prepared through the sole direct route")
	}
	if count := connectionCount.Load(); count != 1 {
		t.Fatalf("on: the platform saw %d connections, expected no new one", count)
	}
}

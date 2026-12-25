package connect

// The DoH lookups of a client whose post quantum setting is on
// (DohSettings.PostQuantumRequired, owner 2026-12-09 D3): a built-in resolver
// that settles on a plain key exchange is refused before a query reaches it,
// and left out of the lookup's next pass and of the next lookups, while a
// hybrid one answers; a list none of whose resolvers offers the hybrid is
// carried plain rather than not at all, and counted; with the setting off the
// plain resolver answers as before; a lookup made with the setting on is never
// carried by a connection pooled while it was off. The servers are local tls
// servers whose groups each test picks, standing for built-in resolvers here
// (DohSettings.testingBuiltInDohUrl); net_http_doh_key_exchange_user_test.go
// has the resolvers a user chose. Every fan-out takes one server, in an order
// the test forces, so each step is decided before the next begins. Only
// .example names and documentation addresses appear.

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/protocol"
)

const testDohKeyExchangeServerName = "doh.example"

// A DoH server on the loopback whose tls settles as configure leaves it, under
// a certificate for testDohKeyExchangeServerName. It answers every query with
// its record, and counts the hellos it got and the groups of the connections
// its requests came on.
type testDohKeyExchangeServer struct {
	listener net.Listener
	record   netip.Addr

	stateLock     sync.Mutex
	helloCount    int
	requestGroups []tls.CurveID
}

func newTestDohKeyExchangeServer(t *testing.T, certificate tls.Certificate, record netip.Addr, configure func(config *tls.Config)) *testDohKeyExchangeServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &testDohKeyExchangeServer{
		listener: listener,
		record:   record,
	}
	config := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"h2", "http/1.1"},
		// called before the server's hello, so a client that has a result has
		// been counted
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			server.stateLock.Lock()
			defer server.stateLock.Unlock()
			server.helloCount += 1
			return nil, nil
		},
	}
	if configure != nil {
		configure(config)
	}
	httpServer := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			func() {
				server.stateLock.Lock()
				defer server.stateLock.Unlock()
				server.requestGroups = append(server.requestGroups, r.TLS.CurveID)
			}()
			writeDohWire(w, r, []netip.Addr{server.record}, 60, false)
		}),
		// the refused connections end their handshakes
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go httpServer.Serve(tls.NewListener(listener, config))
	t.Cleanup(func() {
		httpServer.Close()
	})
	return server
}

func (self *testDohKeyExchangeServer) url() string {
	return "https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(self.listener.Addr().(*net.TCPAddr).Port)) + "/dns-query"
}

// The hellos so far, and the groups of the requests so far.
func (self *testDohKeyExchangeServer) seen() (int, []tls.CurveID) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.helloCount, slices.Clone(self.requestGroups)
}

// A plain DoH server and a second one, hybrid unless the test configures it
// otherwise, and a cache over both, host dialed, that asks one server per
// fan-out, the plain one first while it is in the order, and requires
// post-quantum while required reports true (nil: no setting). Each server
// stands for a built-in resolver (dohEndpointBuiltIn) unless the test makes it
// one the user chose (newTestDohKeyExchangeHarnessOf).
type testDohKeyExchangeHarness struct {
	plain  *testDohKeyExchangeServer
	hybrid *testDohKeyExchangeServer
	cache  *DohCache
}

func newTestDohKeyExchangeHarness(t *testing.T, plainConfigure func(config *tls.Config), required func() bool) *testDohKeyExchangeHarness {
	t.Helper()
	return newTestDohKeyExchangeHarnessWithSecond(t, plainConfigure, func(config *tls.Config) {
		config.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	}, required)
}

func newTestDohKeyExchangeHarnessWithSecond(t *testing.T, plainConfigure func(config *tls.Config), secondConfigure func(config *tls.Config), required func() bool) *testDohKeyExchangeHarness {
	t.Helper()
	return newTestDohKeyExchangeHarnessOf(t, plainConfigure, secondConfigure, required, true, true)
}

// The harness, with the plain server and the second each standing for a
// built-in resolver when its flag is set, and for a resolver the user chose
// otherwise.
func newTestDohKeyExchangeHarnessOf(
	t *testing.T,
	plainConfigure func(config *tls.Config),
	secondConfigure func(config *tls.Config),
	required func() bool,
	plainBuiltIn bool,
	secondBuiltIn bool,
) *testDohKeyExchangeHarness {
	t.Helper()
	rootCas, certificate := newTestTlsHelloCertificates(t, testDohKeyExchangeServerName)
	plain := newTestDohKeyExchangeServer(t, certificate, testDocAddr(4, 31), plainConfigure)
	hybrid := newTestDohKeyExchangeServer(t, certificate, testDocAddr(4, 32), secondConfigure)
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = 10 * time.Second
	settings.MaxServersPerQuery = 1
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{plain.url(), hybrid.url()},
		TlsConfig:         &tls.Config{RootCAs: rootCas, ServerName: testDohKeyExchangeServerName},
	}
	settings.PostQuantumRequired = required
	settings.testingBuiltInDohUrl = func(dohUrl string) bool {
		switch dohUrl {
		case plain.url():
			return plainBuiltIn
		case hybrid.url():
			return secondBuiltIn
		default:
			return dohEndpointBuiltIn(dohUrl)
		}
	}
	cache := NewDohCache(settings)
	t.Cleanup(cache.Close)
	// the plain server first, whatever the scores
	cache.remoteClient.stats.draw = func(dohUrl string) float64 {
		if dohUrl == plain.url() {
			return 0.999
		}
		return 0.001
	}
	return &testDohKeyExchangeHarness{
		plain:  plain,
		hybrid: hybrid,
		cache:  cache,
	}
}

// One A lookup of name, a name per lookup so none is answered from the cache.
func (self *testDohKeyExchangeHarness) lookup(t *testing.T, name string) []netip.Addr {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	addrs, _ := self.cache.QueryResult(ctx, "A", name)
	return addrs
}

// The plain servers a client with the setting on meets: one that settles on
// P-384 as Quad9, DNS.SB, Yandex, DNS4EU, ControlD and OpenDNS did from here on
// 2026-12-09, one that asks for X25519 by a hello retry, and one that speaks
// tls 1.2 as DNSPod did.
var testDohPlainServers = []struct {
	name      string
	configure func(config *tls.Config)
}{
	{name: "P-384", configure: func(config *tls.Config) { config.CurvePreferences = []tls.CurveID{tls.CurveP384} }},
	{name: "X25519 by a hello retry", configure: func(config *tls.Config) { config.CurvePreferences = []tls.CurveID{tls.X25519} }},
	{name: "tls 1.2", configure: func(config *tls.Config) { config.MaxVersion = tls.VersionTLS12 }},
}

// With the setting on, the first lookup's first pass dials the plain
// resolver, which is refused after its handshake: no query reaches it, and
// the refusal is counted under the host path; its next pass asks the hybrid
// resolver, which answers over X25519MLKEM768. The next lookups, an address
// lookup and a raw forward, leave the plain resolver out: it is not dialed
// again, and the hybrid one answers over its pooled connection.
func TestDohPostQuantumSkipsAPlainResolver(t *testing.T) {
	for _, c := range testDohPlainServers {
		harness := newTestDohKeyExchangeHarness(t, c.configure, func() bool { return true })
		before := GetDohKeyExchangeStats()

		if addrs := harness.lookup(t, "first.example"); !slices.Equal(addrs, []netip.Addr{harness.hybrid.record}) {
			t.Errorf("%s: the first lookup answered %v, want the hybrid resolver's %s", c.name, addrs, harness.hybrid.record)
		}
		plainHellos, plainGroups := harness.plain.seen()
		if plainHellos != 1 || len(plainGroups) != 0 {
			t.Errorf("%s: the plain resolver got %d hellos and requests over %v, want one hello and no request", c.name, plainHellos, plainGroups)
		}
		after := GetDohKeyExchangeStats()
		if after.HostRefusedCount != before.HostRefusedCount+1 || after.HostPlainLookupCount != before.HostPlainLookupCount {
			t.Errorf("%s: stats moved from %+v to %+v, want one host refusal and no plain lookup", c.name, before, after)
		}

		addrs := harness.lookup(t, "second.example")
		if !slices.Equal(addrs, []netip.Addr{harness.hybrid.record}) {
			t.Errorf("%s: the next lookup answered %v, want the hybrid resolver's %s", c.name, addrs, harness.hybrid.record)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		response, usable := harness.cache.Forward(ctx, dnsmessage.TypeA, "raw.example")
		cancel()
		if _, ok := parseDohWire(response, dnsmessage.TypeA).AddrTtls[harness.hybrid.record]; !usable || !ok {
			t.Errorf("%s: the raw forward answered usable %t %x, want the hybrid resolver's", c.name, usable, response)
		}
		if hybridHellos, hybridGroups := harness.hybrid.seen(); hybridHellos != 1 || !slices.Equal(hybridGroups, []tls.CurveID{tls.X25519MLKEM768, tls.X25519MLKEM768, tls.X25519MLKEM768}) {
			t.Errorf("%s: the hybrid resolver got %d hellos and requests over %v", c.name, hybridHellos, hybridGroups)
		}
		if plainHellos, plainGroups := harness.plain.seen(); plainHellos != 1 || len(plainGroups) != 0 {
			t.Errorf("%s: the plain resolver, left out, got %d hellos and requests over %v", c.name, plainHellos, plainGroups)
		}
	}
}

// With the setting on and no resolver of the list offering the hybrid, a
// lookup is carried plain rather than not at all: its held passes refuse each
// resolver once, then a plain pass answers, and the lookup is counted. The
// next lookup goes plain at once, over the pooled connection, with no held
// pass, and is counted too.
func TestDohPostQuantumCarriesPlainWhenNoResolverOffersTheHybrid(t *testing.T) {
	harness := newTestDohKeyExchangeHarnessWithSecond(t, testDohPlainServers[0].configure, testDohPlainServers[1].configure, func() bool { return true })
	before := GetDohKeyExchangeStats()

	if addrs := harness.lookup(t, "first.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
		t.Errorf("the first lookup answered %v, want the first plain resolver's %s", addrs, harness.plain.record)
	}
	// one refused handshake each, then the plain pass's handshake with the first
	firstHellos, firstGroups := harness.plain.seen()
	secondHellos, secondGroups := harness.hybrid.seen()
	if firstHellos != 2 || !slices.Equal(firstGroups, []tls.CurveID{tls.CurveP384}) || secondHellos != 1 || len(secondGroups) != 0 {
		t.Errorf("the first resolver got %d hellos and requests over %v, the second %d and %v", firstHellos, firstGroups, secondHellos, secondGroups)
	}
	after := GetDohKeyExchangeStats()
	if after.HostRefusedCount != before.HostRefusedCount+2 || after.HostPlainLookupCount != before.HostPlainLookupCount+1 {
		t.Errorf("stats moved from %+v to %+v, want two host refusals and one plain lookup", before, after)
	}

	if addrs := harness.lookup(t, "second.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
		t.Errorf("the next lookup answered %v, want the first plain resolver's %s", addrs, harness.plain.record)
	}
	if firstHellos, firstGroups := harness.plain.seen(); firstHellos != 2 || len(firstGroups) != 2 {
		t.Errorf("the next lookup: the first resolver got %d hellos and requests over %v, want its pooled connection", firstHellos, firstGroups)
	}
	if final := GetDohKeyExchangeStats(); final.HostRefusedCount != after.HostRefusedCount || final.HostPlainLookupCount != after.HostPlainLookupCount+1 {
		t.Errorf("stats moved from %+v to %+v, want no refusal and one more plain lookup", after, final)
	}
}

// With the setting off, or with no setting, the plain resolver answers as it
// always did, over its plain group, nothing is refused, settings without the
// setting have no post-quantum client, and settings whose setting stays off
// never make theirs.
func TestDohPostQuantumOffUsesAPlainResolver(t *testing.T) {
	for _, required := range []func() bool{nil, func() bool { return false }} {
		harness := newTestDohKeyExchangeHarness(t, testDohPlainServers[0].configure, required)
		before := GetDohKeyExchangeStats()
		addrs := harness.lookup(t, "first.example")
		if !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
			t.Errorf("setting %t: the lookup answered %v, want the plain resolver's %s", required != nil, addrs, harness.plain.record)
		}
		if _, plainGroups := harness.plain.seen(); !slices.Equal(plainGroups, []tls.CurveID{tls.CurveP384}) {
			t.Errorf("setting %t: the plain resolver's requests came over %v, want P-384", required != nil, plainGroups)
		}
		if after := GetDohKeyExchangeStats(); after != before {
			t.Errorf("setting %t: stats moved from %+v to %+v", required != nil, before, after)
		}
		if (harness.cache.remoteClient.postQuantumHttpClient == nil) != (required == nil) {
			t.Errorf("setting %t: post-quantum client %v", required != nil, harness.cache.remoteClient.postQuantumHttpClient)
		}
		// an owner whose setting stays off never makes it
		if postQuantumHttpClient := harness.cache.remoteClient.postQuantumHttpClient; postQuantumHttpClient != nil && postQuantumHttpClient.httpClient.Load() != nil {
			t.Errorf("setting %t: the post-quantum client was made", required != nil)
		}
	}
}

// The setting is read at each lookup. Off, the plain resolver answers and its
// connection is pooled. On, the next lookup is not carried by that pooled
// connection: it dials anew, is refused, and the plain resolver gets no
// query; the lookup after it goes to the hybrid resolver. Off again, the plain
// resolver answers over its pooled connection, as before.
func TestDohPostQuantumNeverCarriesALookupOnAPlainPooledConnection(t *testing.T) {
	var required atomic.Bool
	harness := newTestDohKeyExchangeHarness(t, testDohPlainServers[0].configure, required.Load)

	if addrs := harness.lookup(t, "off.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
		t.Fatalf("off: answered %v, want the plain resolver's", addrs)
	}
	if plainHellos, plainGroups := harness.plain.seen(); plainHellos != 1 || len(plainGroups) != 1 {
		t.Fatalf("off: the plain resolver got %d hellos and requests over %v", plainHellos, plainGroups)
	}

	required.Store(true)
	if addrs := harness.lookup(t, "on.example"); !slices.Equal(addrs, []netip.Addr{harness.hybrid.record}) {
		t.Errorf("on: answered %v, want the hybrid resolver's", addrs)
	}
	if plainHellos, plainGroups := harness.plain.seen(); plainHellos != 2 || len(plainGroups) != 1 {
		t.Errorf("on: the plain resolver got %d hellos and requests over %v, want a second hello and no new request", plainHellos, plainGroups)
	}
	if addrs := harness.lookup(t, "on-again.example"); !slices.Equal(addrs, []netip.Addr{harness.hybrid.record}) {
		t.Errorf("on: the next lookup answered %v, want the hybrid resolver's", addrs)
	}

	required.Store(false)
	if addrs := harness.lookup(t, "off-again.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
		t.Errorf("off again: answered %v, want the plain resolver's", addrs)
	}
	if plainHellos, plainGroups := harness.plain.seen(); plainHellos != 2 || len(plainGroups) != 2 {
		t.Errorf("off again: the plain resolver got %d hellos and requests over %v, want its pooled connection", plainHellos, plainGroups)
	}
}

// A one-shot lookup over a caller's http client, which cannot hold its key
// exchange, carries nothing to a built-in resolver while the setting is on.
func TestDohPostQuantumRefusesACallersClient(t *testing.T) {
	harness := newTestDohKeyExchangeHarness(t, testDohPlainServers[0].configure, func() bool { return true })
	settings := *harness.cache.settings
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpClient := httpClientWithDialer(&settings, settings.DialContext, &dohTlsNameCounts{}, nil)
	defer httpClient.CloseIdleConnections()
	if addrTtls := DohQueryWithClient(ctx, httpClient, 4, "A", &settings, "caller.example"); len(addrTtls) != 0 {
		t.Errorf("answered %v", addrTtls)
	}
	if plainHellos, _ := harness.plain.seen(); plainHellos != 0 {
		t.Errorf("the plain resolver got %d hellos", plainHellos)
	}
	if hybridHellos, _ := harness.hybrid.seen(); hybridHellos != 0 {
		t.Errorf("the hybrid resolver got %d hellos", hybridHellos)
	}
	client := &dohClient{httpClient: httpClient, postQuantumRequired: func() bool { return true }}
	builtInDohUrl := DefaultDnsResolverSettings().RemoteDohUrlsIpv4[0]
	if _, err := client.requestHttpClient(context.Background(), builtInDohUrl); !errors.Is(err, errDohKeyExchangeUnheldClient) {
		t.Errorf("err = %v", err)
	}
}

// With the setting on, the verification probe (DohCache.probe), which asks
// each server outside a lookup's passes, reports a plain built-in resolver as
// refused for its key exchange, and leaves it out of the next lookups, while
// the hybrid one answers. The refusal of a request outside a pass dereferenced
// the pass it does not have, a panic HandleError recovered, so the probe
// reported no answer and no error for the server.
func TestDohPostQuantumProbeReportsARefusedBuiltInResolver(t *testing.T) {
	harness := newTestDohKeyExchangeHarness(t, testDohPlainServers[0].configure, func() bool { return true })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	results := harness.cache.probe(ctx, "verify.example")
	if len(results) != 2 {
		t.Fatalf("the probe asked %d urls, want 2", len(results))
	}
	for _, result := range results {
		switch result.Url {
		case harness.plain.url():
			if result.Answered || !errors.Is(result.Err, ErrKeyExchangeNotPostQuantum) {
				t.Errorf("the plain resolver: answered %t, err %v; want refused for its key exchange", result.Answered, result.Err)
			}
		case harness.hybrid.url():
			if !result.Answered || !slices.Equal(result.Addrs, []netip.Addr{harness.hybrid.record}) {
				t.Errorf("the hybrid resolver: answered %t, addrs %v, err %v", result.Answered, result.Addrs, result.Err)
			}
		default:
			t.Errorf("the probe asked %s", DohUrlForLog(result.Url))
		}
	}
	if kept := harness.cache.remoteClient.stats.withoutPlain([]string{harness.plain.url(), harness.hybrid.url()}, time.Now()); !slices.Equal(kept, []string{harness.hybrid.url()}) {
		t.Errorf("after the probe the lookups ask %v, want the hybrid resolver alone", kept)
	}
}

// A refusal leaves its server out for DohServerPlainHoldoff, then it is in
// again; a zero holdoff leaves nothing out, and no stats hold nothing.
func TestDohServerStatsPlainHoldoff(t *testing.T) {
	now := time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)
	urls := []string{"https://192.0.2.1/dns-query", "https://192.0.2.2/dns-query"}
	stats := newServerStats(DefaultDohSettings())
	stats.plainHoldoff = 10 * time.Minute
	stats.recordPlainAt(urls[0], now)
	if kept := stats.withoutPlain(urls, now.Add(10*time.Minute-time.Second)); !slices.Equal(kept, urls[1:]) {
		t.Errorf("inside the holdoff: %v", kept)
	}
	if kept := stats.withoutPlain(urls, now.Add(10*time.Minute)); !slices.Equal(kept, urls) {
		t.Errorf("past the holdoff: %v", kept)
	}
	// an answer does not end it
	stats.recordPlainAt(urls[0], now)
	stats.recordAt(urls[0], true, now)
	if kept := stats.withoutPlain(urls, now); !slices.Equal(kept, urls[1:]) {
		t.Errorf("after an answer: %v", kept)
	}

	zero := newServerStats(DefaultDohSettings())
	zero.recordPlainAt(urls[0], now)
	if kept := zero.withoutPlain(urls, now); !slices.Equal(kept, urls) {
		t.Errorf("zero holdoff: %v", kept)
	}
	var none *serverStats
	none.recordPlain(urls[0])
	if kept := none.withoutPlain(urls, now); !slices.Equal(kept, urls) {
		t.Errorf("no stats: %v", kept)
	}
}

// A strategy whose platform dials a policy holds resolves its control names,
// and hands the extender bootstrap DoH settings, that follow the policy's post
// quantum setting, from construction and after its DoH settings are replaced.
// A strategy without a policy keeps settings with no setting, and the
// caller's settings are never written.
func TestClientStrategyDohFollowsThePolicysPostQuantumSetting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	policy := NewKeyExchangePolicy([]string{"api.platform.example"}, DefaultKeyExchangeSettings())
	settings := DefaultClientStrategySettings()
	settings.KeyExchangePolicy = policy
	settings.InternalDohDomains = []string{"platform.example"}
	callerDohSettings := settings.DohSettings
	strategy := NewClientStrategy(ctx, settings)
	defer strategy.Close()
	internalCache := func() *DohCache {
		strategy.internalDohResolver.stateLock.Lock()
		defer strategy.internalDohResolver.stateLock.Unlock()
		return strategy.internalDohResolver.cache
	}
	check := func(when string, want bool) {
		t.Helper()
		for name, dohSettings := range map[string]*DohSettings{
			"the strategy's": strategy.DohSettings(),
			"the internal":   internalCache().settings,
		} {
			if dohSettings.PostQuantumRequired == nil || dohSettings.PostQuantumRequired() != want {
				t.Errorf("%s: %s DoH settings do not report %t", when, name, want)
			}
		}
		if client := internalCache().remoteClient; client.postQuantumHttpClient == nil || client.postQuantumRequiredNow() != want {
			t.Errorf("%s: the internal cache's client does not hold to %t", when, want)
		}
	}
	check("at first", false)
	policy.SetPostQuantumRequired(true)
	check("on", true)
	strategy.SetInternalDohSettings(ControlDohSettings([]string{"https://192.0.2.53/dns-query"}, nil))
	check("replaced, on", true)
	policy.SetPostQuantumRequired(false)
	check("replaced, off", false)
	if callerDohSettings.PostQuantumRequired != nil {
		t.Error("the caller's DoH settings were written")
	}

	unheldSettings := DefaultClientStrategySettings()
	unheldSettings.InternalDohDomains = []string{"platform.example"}
	unheld := NewClientStrategy(ctx, unheldSettings)
	defer unheld.Close()
	if unheld.DohSettings().PostQuantumRequired != nil {
		t.Error("a strategy without a policy has a post quantum setting")
	}
}

// The DoH settings of the mux, which the tun's cache and the failover's are
// built from, and the host-side fallback's cache, follow the owner's post
// quantum setting in the live mux settings: a change, and a swap of the
// settings, hold from the next lookup.
func TestUpgradeMuxDohFollowsThePostQuantumSetting(t *testing.T) {
	var required atomic.Bool
	settings := DefaultUpgradeMuxSettings()
	settings.Dns.PostQuantumRequired = required.Load
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux := newUpgradeMuxState(ctx, cancel, TransferPath{}, protocol.ProvideMode_Network, settings, NewNoopLogger())
	tunnelDohSettings := mux.tunnelDohSettings(settings)
	fallbackDns := DefaultUpgradeMuxSettings().Dns
	fallbackDns.Fallback = &DnsResolverSettings{
		EnableLocalDoh:   true,
		LocalDohUrlsIpv4: []string{"https://192.0.2.53/dns-query"},
	}
	fallback := buildFallbackDohCache(fallbackDns, mux.postQuantumRequired)
	defer fallback.Close()
	if fallback.localClient.postQuantumHttpClient == nil {
		t.Fatal("the fallback has no post-quantum client")
	}
	check := func(when string, want bool) {
		t.Helper()
		if tunnelDohSettings.PostQuantumRequired() != want {
			t.Errorf("%s: the tunnel's DoH settings do not report %t", when, want)
		}
		if fallback.localClient.postQuantumRequiredNow() != want {
			t.Errorf("%s: the fallback does not report %t", when, want)
		}
	}
	check("off", false)
	required.Store(true)
	check("on", true)
	mux.settings.Store(DefaultUpgradeMuxSettings())
	check("swapped for settings without it", false)
	mux.settings.Store(settings)
	check("swapped back", true)
}

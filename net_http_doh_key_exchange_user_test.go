package connect

// The DoH resolvers a user chose, with post quantum on (owner, 2026-12-15:
// "the postquantum dns should be the defaults. however if a user adds a
// custom dns, we must use it, even if it's not post quantum and pq is on").
// A resolver of a custom list, of a preset or personal profile the user
// picked, or a bootstrap DoH server the user named, is used whatever its key
// exchange: it is neither refused nor left out, nor carried by the escape for
// a list with no hybrid, while the built-in resolvers beside it stay held
// (net_http_doh_key_exchange_test.go). Before the rule, a user's plain
// resolver was refused while the list had a built-in hybrid one, which a
// bootstrap DoH server's always has, and the verification probe of a plain
// personal profile was refused each time, so it stayed unverified. The
// servers are local tls servers; only .example names and documentation
// addresses appear.

import (
	"context"
	"crypto/tls"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// With the setting on, a plain resolver the user chose answers the lookups,
// over its plain group, ahead of a built-in hybrid one in the order: it is not
// refused, nothing is counted, and the built-in resolver is not asked. The
// next lookups, an address lookup and a raw forward, go over its pooled
// connection. Before the rule it was refused at its first handshake and the
// built-in hybrid resolver answered in its place.
func TestDohPostQuantumUsesAPlainResolverTheUserChose(t *testing.T) {
	for _, c := range testDohPlainServers {
		harness := newTestDohKeyExchangeHarnessOf(t, c.configure, func(config *tls.Config) {
			config.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
		}, func() bool { return true }, false, true)
		before := GetDohKeyExchangeStats()

		if addrs := harness.lookup(t, "first.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
			t.Errorf("%s: the first lookup answered %v, want the user's resolver's %s", c.name, addrs, harness.plain.record)
		}
		plainHellos, plainGroups := harness.plain.seen()
		if plainHellos != 1 || len(plainGroups) != 1 || IsPostQuantumKeyExchange(plainGroups[0]) {
			t.Errorf("%s: the user's resolver got %d hellos and requests over %v, want one hello and one plain request", c.name, plainHellos, plainGroups)
		}

		if addrs := harness.lookup(t, "second.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
			t.Errorf("%s: the next lookup answered %v, want the user's resolver's %s", c.name, addrs, harness.plain.record)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		response, usable := harness.cache.Forward(ctx, dnsmessage.TypeA, "raw.example")
		cancel()
		if _, ok := parseDohWire(response, dnsmessage.TypeA).AddrTtls[harness.plain.record]; !usable || !ok {
			t.Errorf("%s: the raw forward answered usable %t %x, want the user's resolver's", c.name, usable, response)
		}
		if plainHellos, plainGroups := harness.plain.seen(); plainHellos != 1 || len(plainGroups) != 3 {
			t.Errorf("%s: the user's resolver got %d hellos and requests over %v, want its pooled connection", c.name, plainHellos, plainGroups)
		}
		if hybridHellos, _ := harness.hybrid.seen(); hybridHellos != 0 {
			t.Errorf("%s: the built-in resolver got %d hellos, want none", c.name, hybridHellos)
		}
		if after := GetDohKeyExchangeStats(); after != before {
			t.Errorf("%s: stats moved from %+v to %+v, want no refusal and no plain lookup", c.name, before, after)
		}
	}
}

// With the setting on, a list of the user's own resolvers none of which
// offers the hybrid answers at once from its first resolver: one handshake, no
// refused one, and nothing counted, neither a refusal nor a lookup carried
// plain by the escape for a list without a hybrid. Before the rule each
// resolver was refused once, the lookup was answered by a plain pass after
// them, and both were counted.
func TestDohPostQuantumUsesAUserListWithoutAHybridAsItIs(t *testing.T) {
	harness := newTestDohKeyExchangeHarnessOf(t, testDohPlainServers[0].configure, testDohPlainServers[1].configure, func() bool { return true }, false, false)
	before := GetDohKeyExchangeStats()

	if addrs := harness.lookup(t, "first.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
		t.Errorf("the first lookup answered %v, want the first resolver's %s", addrs, harness.plain.record)
	}
	firstHellos, firstGroups := harness.plain.seen()
	secondHellos, secondGroups := harness.hybrid.seen()
	if firstHellos != 1 || !slices.Equal(firstGroups, []tls.CurveID{tls.CurveP384}) || secondHellos != 0 || len(secondGroups) != 0 {
		t.Errorf("the first resolver got %d hellos and requests over %v, the second %d and %v, want one hello and one P-384 request to the first", firstHellos, firstGroups, secondHellos, secondGroups)
	}
	if after := GetDohKeyExchangeStats(); after != before {
		t.Errorf("stats moved from %+v to %+v, want no refusal and no plain lookup", before, after)
	}
}

// With the setting on and a plain built-in resolver first in the order, the
// built-in one is still refused, and left out, while the plain resolver the
// user chose beside it answers: the rule leaves the built-in resolvers held.
// Before the rule the user's resolver was refused as well, and the lookup was
// carried plain to the built-in one.
func TestDohPostQuantumHoldsABuiltInResolverBesideTheUsers(t *testing.T) {
	harness := newTestDohKeyExchangeHarnessOf(t, testDohPlainServers[0].configure, testDohPlainServers[0].configure, func() bool { return true }, true, false)
	before := GetDohKeyExchangeStats()

	if addrs := harness.lookup(t, "first.example"); !slices.Equal(addrs, []netip.Addr{harness.hybrid.record}) {
		t.Errorf("the first lookup answered %v, want the user's resolver's %s", addrs, harness.hybrid.record)
	}
	if builtInHellos, builtInGroups := harness.plain.seen(); builtInHellos != 1 || len(builtInGroups) != 0 {
		t.Errorf("the built-in resolver got %d hellos and requests over %v, want one refused hello", builtInHellos, builtInGroups)
	}
	if userHellos, userGroups := harness.hybrid.seen(); userHellos != 1 || !slices.Equal(userGroups, []tls.CurveID{tls.CurveP384}) {
		t.Errorf("the user's resolver got %d hellos and requests over %v, want one P-384 request", userHellos, userGroups)
	}
	after := GetDohKeyExchangeStats()
	if after.HostRefusedCount != before.HostRefusedCount+1 || after.HostPlainLookupCount != before.HostPlainLookupCount {
		t.Errorf("stats moved from %+v to %+v, want one host refusal and no plain lookup", before, after)
	}

	// the built-in resolver is left out of the next lookup
	if addrs := harness.lookup(t, "second.example"); !slices.Equal(addrs, []netip.Addr{harness.hybrid.record}) {
		t.Errorf("the next lookup answered %v, want the user's resolver's %s", addrs, harness.hybrid.record)
	}
	if builtInHellos, _ := harness.plain.seen(); builtInHellos != 1 {
		t.Errorf("the built-in resolver, left out, got %d hellos", builtInHellos)
	}
}

// With the setting off, or with no setting, a plain resolver the user chose
// answers as before, nothing is counted, and settings whose setting stays off
// never make their post-quantum client.
func TestDohPostQuantumOffUsesAUsersPlainResolverAsBefore(t *testing.T) {
	for _, required := range []func() bool{nil, func() bool { return false }} {
		harness := newTestDohKeyExchangeHarnessOf(t, testDohPlainServers[0].configure, func(config *tls.Config) {
			config.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
		}, required, false, true)
		before := GetDohKeyExchangeStats()
		if addrs := harness.lookup(t, "first.example"); !slices.Equal(addrs, []netip.Addr{harness.plain.record}) {
			t.Errorf("setting %t: the lookup answered %v, want the user's resolver's %s", required != nil, addrs, harness.plain.record)
		}
		if _, plainGroups := harness.plain.seen(); !slices.Equal(plainGroups, []tls.CurveID{tls.CurveP384}) {
			t.Errorf("setting %t: the user's resolver's requests came over %v, want P-384", required != nil, plainGroups)
		}
		if after := GetDohKeyExchangeStats(); after != before {
			t.Errorf("setting %t: stats moved from %+v to %+v", required != nil, before, after)
		}
		if postQuantumHttpClient := harness.cache.remoteClient.postQuantumHttpClient; postQuantumHttpClient != nil && postQuantumHttpClient.httpClient.Load() != nil {
			t.Errorf("setting %t: the post-quantum client was made", required != nil)
		}
	}
}

// A personal profile as a NextDNS one is configured: a resolver of the user's
// own under a name, dialed at its pinned address, with the profile's id in the
// path, alone in its list, as a personal preset's list is (sdk dns_presets.go),
// and settling on a plain key exchange. With the setting on, the verification
// probe the device runs while the profile's status is unknown or unverified
// (sdk dns_resolver_status.go) is answered, so the verification can read it,
// and the lookups are answered with no refused handshake and nothing counted.
// Before the rule the probe was refused at every handshake, so the
// verification stayed "none", and each lookup paid a refusal before the
// escape carried it plain.
func TestDohPostQuantumAnswersAPersonalProfileAndItsProbe(t *testing.T) {
	rootCas, certificate := newTestTlsHelloCertificates(t, testDohKeyExchangeServerName)
	server := newTestDohKeyExchangeServer(t, certificate, testDocAddr(4, 33), testDohPlainServers[0].configure)
	port := strconv.Itoa(server.listener.Addr().(*net.TCPAddr).Port)
	profileUrl := "https://" + net.JoinHostPort(testDohKeyExchangeServerName, port) + "/abc123"
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = 10 * time.Second
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:    true,
		RemoteDohUrlsIpv4:  []string{profileUrl},
		DohServerHostAddrs: map[string][]string{testDohKeyExchangeServerName: {"127.0.0.1"}},
		TlsConfig:          &tls.Config{RootCAs: rootCas},
	}
	settings.PostQuantumRequired = func() bool { return true }
	cache := NewDohCache(settings)
	t.Cleanup(cache.Close)
	before := GetDohKeyExchangeStats()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	results := cache.probe(ctx, "verify.example")
	if len(results) == 0 {
		t.Fatal("the probe asked no url")
	}
	for _, result := range results {
		if !result.Answered || result.RCode != dnsmessage.RCodeSuccess || !slices.Equal(result.Addrs, []netip.Addr{server.record}) {
			t.Errorf("the probe of %s: answered %t, rcode %s, addrs %v, err %v; want the profile's answer", DohUrlForLog(result.Url), result.Answered, result.RCode, result.Addrs, result.Err)
		}
	}
	if addrs, _ := cache.QueryResult(ctx, "A", "lookup.example"); !slices.Equal(addrs, []netip.Addr{server.record}) {
		t.Errorf("the lookup answered %v, want the profile's %s", addrs, server.record)
	}
	if hellos, groups := server.seen(); hellos != 1 || len(groups) == 0 || slices.ContainsFunc(groups, IsPostQuantumKeyExchange) {
		t.Errorf("the profile got %d hellos and requests over %v, want one hello and plain requests", hellos, groups)
	}
	if after := GetDohKeyExchangeStats(); after != before {
		t.Errorf("stats moved from %+v to %+v, want no refusal and no plain lookup", before, after)
	}
}

// A one-shot lookup over a caller's http client, which cannot hold its key
// exchange, carries a lookup to a resolver the user chose while the setting
// is on, and a request to a built-in resolver still never goes out on it.
func TestDohPostQuantumCallersClientCarriesAUsersResolver(t *testing.T) {
	harness := newTestDohKeyExchangeHarnessOf(t, testDohPlainServers[0].configure, testDohPlainServers[0].configure, func() bool { return true }, false, false)
	settings := *harness.cache.settings
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{harness.plain.url()},
		TlsConfig:         settings.DnsResolverSettings.TlsConfig,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpClient := httpClientWithDialer(&settings, settings.DialContext, &dohTlsNameCounts{}, nil)
	defer httpClient.CloseIdleConnections()
	if addrTtls := DohQueryWithClient(ctx, httpClient, 4, "A", &settings, "caller.example"); len(addrTtls) != 1 || addrTtls[harness.plain.record] == 0 {
		t.Errorf("answered %v, want the user's resolver's %s", addrTtls, harness.plain.record)
	}

	client := &dohClient{httpClient: httpClient, postQuantumRequired: func() bool { return true }}
	if requestHttpClient, err := client.requestHttpClient(context.Background(), "https://192.0.2.71/dns-query"); err != nil || requestHttpClient != httpClient {
		t.Errorf("a user's resolver: client %p, err %v; want the caller's", requestHttpClient, err)
	}
}

// A bootstrap DoH server the user named for the control names (ControlDohSettings)
// on a network that black-holes the defaults: with the setting on, the named
// server, which settles on a plain key exchange, answers the space's names. The
// defaults, held to the hybrid, are dialed into the black hole. Before the rule
// the named server was refused while the defaults, which have a hybrid
// resolver, were in the list, so the lookup failed at its deadline, as the
// api lookups of a user whose network blocks the defaults would.
func TestControlDohPostQuantumAsksANamedPlainServer(t *testing.T) {
	rootCas, certificate := newTestTlsHelloCertificates(t, testDohKeyExchangeServerName)
	named := newTestDohKeyExchangeServer(t, certificate, testDocAddr(4, 34), testDohPlainServers[0].configure)
	namedAddress := named.listener.Addr().String()
	settings := ControlDohSettings([]string{named.url()}, nil)
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = 4 * time.Second
	settings.DnsResolverSettings.TlsConfig = &tls.Config{RootCAs: rootCas, ServerName: testDohKeyExchangeServerName}
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if address != namedAddress {
				// the defaults are black-holed
				<-ctx.Done()
				return nil, ctx.Err()
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, address)
		},
	}
	settings.PostQuantumRequired = func() bool { return true }
	cache := NewDohCache(settings)
	t.Cleanup(cache.Close)
	before := GetDohKeyExchangeStats()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if addrs, _ := cache.QueryResult(ctx, "A", "api.space.example"); !slices.Equal(addrs, []netip.Addr{named.record}) {
		t.Errorf("the control name answered %v, want the named server's %s", addrs, named.record)
	}
	if hellos, groups := named.seen(); hellos != 1 || !slices.Equal(groups, []tls.CurveID{tls.CurveP384}) {
		t.Errorf("the named server got %d hellos and requests over %v, want one P-384 request", hellos, groups)
	}
	if after := GetDohKeyExchangeStats(); after != before {
		t.Errorf("stats moved from %+v to %+v, want no refusal and no plain lookup", before, after)
	}
}

// Every resolver connect ships is held while post-quantum is required: the
// default lists, the mux's tunnel resolver, the fast dns fallback, which the
// failover and a preset's fast dns use (sdk dns_presets.go), and the regional
// bootstrap presets of every ingress country. A resolver a user or a preset
// names is not.
func TestDohPostQuantumHoldsEveryBuiltInResolver(t *testing.T) {
	client := &dohClient{}
	defaults := DefaultDnsResolverSettings()
	tunnel := DefaultUpgradeMuxSettings().Dns.Resolver
	fallback := DefaultDnsUpgradeFallbackSettings()
	builtInDohUrls := slices.Concat(
		defaults.RemoteDohUrlsIpv4, defaults.RemoteDohUrlsIpv6, defaults.LocalDohUrlsIpv4, defaults.LocalDohUrlsIpv6,
		tunnel.RemoteDohUrlsIpv4, tunnel.RemoteDohUrlsIpv6,
		fallback.LocalDohUrlsIpv4, fallback.LocalDohUrlsIpv6,
	)
	for _, countryCode := range IngressCountryCodes() {
		dohUrlsIpv4, dohUrlsIpv6 := RegionalControlDohUrls(countryCode)
		builtInDohUrls = slices.Concat(builtInDohUrls, dohUrlsIpv4, dohUrlsIpv6)
	}
	if len(builtInDohUrls) == 0 {
		t.Fatal("no built-in resolver")
	}
	for _, dohUrl := range builtInDohUrls {
		if !client.postQuantumHeld(dohUrl) {
			t.Errorf("%s is built in and not held", dohUrl)
		}
	}
	for _, dohUrl := range []string{
		"https://192.0.2.71/dns-query",
		"https://[2001:db8::71]/dns-query",
		"https://doh.example/abc123",
		"https://family.doh.example/dns-query",
	} {
		if client.postQuantumHeld(dohUrl) {
			t.Errorf("%s is the user's and held", dohUrl)
		}
	}
}

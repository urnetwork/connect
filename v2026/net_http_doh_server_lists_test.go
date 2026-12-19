package connect

// The DoH server lists of one owner (dohServerLists): built with the cache,
// not for every lookup and forward attempt. Rebuilding them was about 4 KB
// of garbage a query on the tunnel's dns path (dualStackList and
// familySiblings for the operator pairs, a url.Parse of each server in the
// fan-out, and of the server of each request for its log name and its
// built-in check), which memory_bound_ios_dns_path_test.go's churn tests
// found (owner 2026-12-17: cheap garbage fixes).

import (
	"fmt"
	"net/http"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The functions that build a server list or parse a server url. Measured by
// name, so a query that calls one of them, under any caller, is seen.
var dohServerListBuilders = map[string]bool{
	"remoteDohUrls":                true,
	"remoteDohUrlsWithIpv6":        true,
	"localDohUrls":                 true,
	"dohUrlsFor":                   true,
	"dualStackList":                true,
	"familySiblings":               true,
	"controlDohUrlsFirst":          true,
	"IngressDnsStrategyForCountry": true,
	"dohUrlFamily":                 true,
	"DohUrlForLog":                 true,
	"dohEndpointKey":               true,
	"dohEndpointBuiltIn":           true,
	"dohEndpointGuarded":           true,
}

// The builder above the allocation, nearest first, or "other".
func dohServerListSiteOf(frames []runtime.Frame) string {
	for _, frame := range frames {
		function, ok := strings.CutPrefix(frame.Function, "github.com/urnetwork/connect/v2026.")
		if !ok {
			continue
		}
		if dohServerListBuilders[function] {
			return "server list: " + function
		}
	}
	return "other"
}

// Settings with two synthetic operators, each a v4 and a v6 server, which
// pair by index as the defaults pair theirs, on both families (IpVersion 0)
// and with the remote path's ipv6 read live: the shape of the tunnel's
// settings. Remote DoH only.
func dohServerListsTestSettings(ipv6Unroutable func() bool) *DohSettings {
	settings := DefaultDohSettings()
	settings.IpVersion = 0
	settings.RemoteIpv6Unroutable = ipv6Unroutable
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{dnsFailoverServerA, dnsFailoverServerB},
		RemoteDohUrlsIpv6: []string{dnsFailoverServerA6, dnsFailoverServerB6},
	}
	return settings
}

// A lookup and a forward allocate nothing to build their server list or to
// parse a server's url: the cache built both when it was. For 64 names, each
// looked up (A) and forwarded (HTTPS) on a warm cache, answered by the
// synthetic transport: the bytes allocated under the list builders and the
// url parsers, from the memory profile, must be zero. Before the lists were
// the cache's, each lookup and each forward built its list and parsed its
// servers' urls, about 4 KB a query. Runs in a process of its own
// (allocationsInFreshProcess), so no lookup another test left running
// allocates in the window.
func TestDohCacheQueryBuildsNoServerList(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const nameCount = 64
	cache := NewDohCache(dohServerListsTestSettings(func() bool { return false }))
	defer cache.Close()
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"warm", "churn"}, nameCount)
	cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(answers.roundTrip)
	ask := func(prefix string) int {
		answered := 0
		for index := range nameCount {
			domain := fmt.Sprintf("%s-%03d.example", prefix, index)
			if 0 < len(cache.Query(t.Context(), "A", domain)) {
				answered += 1
			}
			if _, usable := cache.Forward(t.Context(), dnsTypeHttps, domain); usable {
				answered += 1
			}
		}
		return answered
	}
	if answered := ask("warm"); answered != 2*nameCount {
		t.Fatalf("warm-up: %d of %d queries answered", answered, 2*nameCount)
	}
	var answered int
	var allocatedByteCount int64
	var sites []memoryBoundIosDnsPathSite
	withMemoryBoundIosDnsPathProfile(func() {
		before := readMemoryBoundIosDnsPathProfile(dohServerListSiteOf)
		allocatedByteCount = memoryBoundPqAllocatedByteCount(func() {
			answered = ask("churn")
		})
		sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(dohServerListSiteOf), before, false)
	})
	if answered != 2*nameCount {
		t.Fatalf("%d of %d queries answered", answered, 2*nameCount)
	}
	listByteCount := int64(0)
	for _, site := range sites {
		if strings.HasPrefix(site.site, "server list: ") {
			listByteCount += site.allocByteCount
			t.Logf("%s: %d bytes, %d objects, %d a query", site.site, site.allocByteCount, site.allocObjectCount, site.allocByteCount/int64(answered))
		}
	}
	t.Logf("queries=%d allocated=%d (%d a query) server lists=%d (%d a query)",
		answered, allocatedByteCount, allocatedByteCount/int64(answered), listByteCount, listByteCount/int64(answered))
	if listByteCount != 0 {
		t.Errorf("%d queries allocated %d bytes building server lists and parsing server urls, %d a query, want none",
			answered, listByteCount, listByteCount/int64(answered))
	}
}

// The cache's lists are the lists the settings name, as remoteDohUrls and
// localDohUrls build them, for each ip version, with and without the
// regional presets, and for custom servers, and each listed url's parse is
// the parse of the url. Whether the remote path carries ipv6 is read at each
// call, not when the cache was built: the remote list follows it both ways.
func TestDohServerListsMatchTheSettings(t *testing.T) {
	type settingsCase struct {
		name      string
		configure func(settings *DohSettings)
	}
	cases := []settingsCase{
		{name: "defaults", configure: func(settings *DohSettings) {}},
		{name: "synthetic operators", configure: func(settings *DohSettings) {
			settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{dnsFailoverServerA, dnsFailoverServerB}
			settings.DnsResolverSettings.RemoteDohUrlsIpv6 = []string{dnsFailoverServerA6, dnsFailoverServerB6}
			settings.DnsResolverSettings.LocalDohUrlsIpv4 = []string{"https://198.51.100.21/dns-query"}
			settings.DnsResolverSettings.LocalDohUrlsIpv6 = []string{"https://[2001:db8::21]/dns-query"}
		}},
		{name: "a custom v4 server beside the default v6 list", configure: func(settings *DohSettings) {
			settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{"https://doh.example/dns-query"}
		}},
	}
	// every country with regional presets, ahead of the defaults
	for _, countryCode := range IngressCountryCodes() {
		if dohUrlsIpv4, dohUrlsIpv6 := RegionalControlDohUrls(countryCode); len(dohUrlsIpv4)+len(dohUrlsIpv6) == 0 {
			continue
		}
		cases = append(cases, settingsCase{name: "regional presets of " + countryCode, configure: func(settings *DohSettings) {
			settings.RegionalRemoteDoh = true
			settings.IngressCountryCode = countryCode
		}})
	}
	if len(cases) == 3 {
		t.Fatalf("no country has regional presets")
	}
	for _, c := range cases {
		for _, ipVersion := range []int{0, 4, 6} {
			ipv6Unroutable := false
			settings := DefaultDohSettings()
			resolverSettings := *settings.DnsResolverSettings
			settings.DnsResolverSettings = &resolverSettings
			c.configure(settings)
			settings.IpVersion = ipVersion
			settings.RemoteIpv6Unroutable = func() bool {
				return ipv6Unroutable
			}
			cache := NewDohCache(settings)
			for _, unroutable := range []bool{false, true, false} {
				ipv6Unroutable = unroutable
				want := remoteDohUrls(settings, ipVersion)
				if got := cache.servers.remoteDohUrls(settings); !slices.Equal(got, want) {
					t.Errorf("%s ipv%d unroutable=%t: remote servers %v, want %v", c.name, ipVersion, unroutable, got, want)
				}
			}
			if got, want := cache.servers.localDohUrls(settings), localDohUrls(settings, ipVersion); !slices.Equal(got, want) {
				t.Errorf("%s ipv%d: local servers %v, want %v", c.name, ipVersion, got, want)
			}
			for dohUrl, server := range cache.servers.urls {
				if server.family != dohUrlFamily(dohUrl) || server.logUrl != DohUrlForLog(dohUrl) || server.builtIn != dohEndpointBuiltIn(dohUrl) {
					t.Errorf("%s ipv%d: %s parsed as %+v, want family %d, log url %s, built in %t", c.name, ipVersion,
						dohUrl, server, dohUrlFamily(dohUrl), DohUrlForLog(dohUrl), dohEndpointBuiltIn(dohUrl))
				}
			}
			for _, dohUrl := range slices.Concat(remoteDohUrlsWithIpv6(settings, ipVersion, false), localDohUrls(settings, ipVersion)) {
				if _, ok := cache.servers.server(dohUrl); !ok {
					t.Errorf("%s ipv%d: the cache holds no parse of its server %s", c.name, ipVersion, dohUrl)
				}
			}
			cache.Close()
		}
	}
}

// Two caches with different servers, side by side, as two owners hold them
// (CODESTYLE, the DoH owner boundary): each asks only its own servers, and
// once one closes, the other still resolves over its own.
func TestDohServerListsBelongToTheirOwner(t *testing.T) {
	const nameCount = 4
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"first", "second", "after"}, nameCount)
	type owner struct {
		cache     *DohCache
		hostsLock sync.Mutex
		hosts     map[string]bool
	}
	newOwner := func(ipv4 string, ipv6 string) *owner {
		settings := dohServerListsTestSettings(func() bool { return false })
		settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{ipv4}
		settings.DnsResolverSettings.RemoteDohUrlsIpv6 = []string{ipv6}
		o := &owner{cache: NewDohCache(settings), hosts: map[string]bool{}}
		o.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			o.hostsLock.Lock()
			o.hosts[request.URL.Host] = true
			o.hostsLock.Unlock()
			return answers.roundTrip(request)
		})
		return o
	}
	first := newOwner(dnsFailoverServerA, dnsFailoverServerA6)
	defer first.cache.Close()
	second := newOwner(dnsFailoverServerB, dnsFailoverServerB6)
	defer second.cache.Close()
	ownHosts := func(o *owner, dohUrls ...string) {
		t.Helper()
		allowed := map[string]bool{}
		for _, dohUrl := range dohUrls {
			allowed[dnsFailoverHost(t, dohUrl)] = true
			allowed["["+dnsFailoverHost(t, dohUrl)+"]"] = true
		}
		o.hostsLock.Lock()
		defer o.hostsLock.Unlock()
		if len(o.hosts) == 0 {
			t.Fatalf("an owner asked no server")
		}
		for host := range o.hosts {
			if !allowed[host] {
				t.Errorf("an owner asked %s, a server of another owner's", host)
			}
		}
	}
	lookup := func(o *owner, prefix string) {
		t.Helper()
		for index := range nameCount {
			domain := fmt.Sprintf("%s-%03d.example", prefix, index)
			want := netip.AddrFrom4([4]byte{203, 0, 113, byte(index)})
			if addrs := o.cache.Query(t.Context(), "A", domain); !slices.Contains(addrs, want) {
				t.Fatalf("%s: %v, want %s", domain, addrs, want)
			}
			if _, usable := o.cache.Forward(t.Context(), dnsTypeHttps, domain); !usable {
				t.Fatalf("%s: no usable HTTPS answer", domain)
			}
		}
	}
	lookup(first, "first")
	lookup(second, "second")
	ownHosts(first, dnsFailoverServerA, dnsFailoverServerA6)
	ownHosts(second, dnsFailoverServerB, dnsFailoverServerB6)

	first.cache.Close()
	lookup(second, "after")
	ownHosts(second, dnsFailoverServerB, dnsFailoverServerB6)
}

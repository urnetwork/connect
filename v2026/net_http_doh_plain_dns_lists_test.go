package connect

// The plain dns servers of one DoH owner (dohServerLists): built with the
// cache, not for every resolver dial. The plain dns resolvers' dial hooks
// (NewDohCache) and the bootstrap fallback's (newBootstrapPlainDnsLookup)
// rebuilt the operator-paired list (dualStackList, familySiblings) on every
// dial of the Go resolver's "udp" and "tcp", which have no family; the DoH
// server lists were cached the same way before (net_http_doh_server_lists_test.go).

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// The functions that build a plain dns server list. Measured by name, so a
// dial that calls one of them, under any caller, is seen.
var dohPlainDnsListBuilders = map[string]bool{
	"dnsResolverAddrs":                 true,
	"dnsResolverAddrsWithIpv6":         true,
	"bootstrapPlainDnsServers":         true,
	"bootstrapPlainDnsServersWithIpv6": true,
	"dualStackList":                    true,
	"familySiblings":                   true,
	"IngressDnsStrategyForCountry":     true,
	"DefaultDnsResolverSettings":       true,
}

// The builder above the allocation, nearest first, or "other".
func dohPlainDnsListSiteOf(frames []runtime.Frame) string {
	for _, frame := range frames {
		function, ok := strings.CutPrefix(frame.Function, "github.com/urnetwork/connect/v2026.")
		if !ok {
			continue
		}
		if dohPlainDnsListBuilders[function] {
			return "plain dns list: " + function
		}
	}
	return "other"
}

// Settings with two synthetic plain dns operators on each path, a v4 and a v6
// server each, on both families (IpVersion 0), the remote path's ipv6 read
// live: the remote dials go to dial, the local and bootstrap dials' sockets
// to control, before they connect.
func dohPlainDnsListsTestSettings(
	ipv6Unroutable func() bool,
	dial DialContextFunction,
	control func(network string, address string, c syscall.RawConn) error,
) *DohSettings {
	settings := DefaultDohSettings()
	settings.IpVersion = 0
	settings.RemoteIpv6Unroutable = ipv6Unroutable
	if dial != nil {
		settings.DialContextSettings = &DialContextSettings{DialContext: dial}
	}
	settings.DialControl = control
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh: true,
		RemoteDnsIpv4:   []string{"192.0.2.53", "198.51.100.53"},
		RemoteDnsIpv6:   []string{"2001:db8::53", "2001:db8::153"},
		LocalDnsIpv4:    []string{"192.0.2.54", "198.51.100.54"},
		LocalDnsIpv6:    []string{"2001:db8::54", "2001:db8::154"},
	}
	return settings
}

// A plain dns dial allocates nothing to build its server list: the cache built
// it when it was. For 64 dials each of the remote and local resolvers on the
// Go resolver's "udp" and "tcp", and a bootstrap lookup, every dial refused
// before it connects (nothing leaves the host): the bytes allocated under the
// list builders, from the memory profile, must be zero, and every dial must
// have walked its list (its server is one of the settings'). Before the lists
// were the cache's, every dial paired the operators again (dualStackList,
// familySiblings). Runs in a process of its own (allocationsInFreshProcess).
func TestDohCachePlainDnsDialBuildsNoServerList(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const dialCount = 64
	refused := errors.New("refused by the test")
	var stateLock sync.Mutex
	dialedAddrs := map[string]int{}
	record := func(address string) {
		stateLock.Lock()
		defer stateLock.Unlock()
		dialedAddrs[address] += 1
	}
	settings := dohPlainDnsListsTestSettings(
		func() bool { return false },
		func(ctx context.Context, network string, address string) (net.Conn, error) {
			record(address)
			return nil, refused
		},
		func(network string, address string, c syscall.RawConn) error {
			record(address)
			return refused
		},
	)
	cache := NewDohCache(settings)
	defer cache.Close()
	dial := func() {
		for index := range dialCount {
			network := "udp"
			if index%2 == 1 {
				network = "tcp"
			}
			cache.remoteResolver.Dial(t.Context(), network, "203.0.113.1:53")
			cache.localResolver.Dial(t.Context(), network, "203.0.113.1:53")
		}
		cache.bootstrapLookupIP(t.Context(), "ip4", "bootstrap.example")
	}
	// warm-up: the first dials' one-time work stays out of the window
	dial()
	clear(dialedAddrs)

	var allocatedByteCount int64
	var sites []memoryBoundIosDnsPathSite
	withMemoryBoundIosDnsPathProfile(func() {
		before := readMemoryBoundIosDnsPathProfile(dohPlainDnsListSiteOf)
		allocatedByteCount = memoryBoundPqAllocatedByteCount(dial)
		sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(dohPlainDnsListSiteOf), before, false)
	})

	rs := settings.DnsResolverSettings
	configured := slices.Concat(rs.RemoteDnsIpv4, rs.RemoteDnsIpv6, rs.LocalDnsIpv4, rs.LocalDnsIpv6)
	dialCountTotal := 0
	for address, count := range dialedAddrs {
		host, _, err := net.SplitHostPort(address)
		if err != nil || !slices.Contains(configured, host) {
			t.Fatalf("a dial went to %s, not a configured server", address)
		}
		dialCountTotal += count
	}
	// the remote and local dials, and at least one of the bootstrap lookup
	if dialCountTotal <= 2*dialCount {
		t.Fatalf("%d dials walked their lists, want more than %d", dialCountTotal, 2*dialCount)
	}
	listByteCount := int64(0)
	for _, site := range sites {
		if strings.HasPrefix(site.site, "plain dns list: ") {
			listByteCount += site.allocByteCount
			t.Logf("%s: %d bytes, %d objects, %d a dial", site.site, site.allocByteCount, site.allocObjectCount, site.allocByteCount/int64(dialCountTotal))
		}
	}
	t.Logf("dials=%d allocated=%d (%d a dial) plain dns lists=%d (%d a dial)",
		dialCountTotal, allocatedByteCount, allocatedByteCount/int64(dialCountTotal), listByteCount, listByteCount/int64(dialCountTotal))
	if listByteCount != 0 {
		t.Errorf("%d plain dns dials allocated %d bytes building server lists, %d a dial, want none",
			dialCountTotal, listByteCount, listByteCount/int64(dialCountTotal))
	}
}

// The cache's plain dns lists are the lists dnsResolverAddrs and
// bootstrapPlainDnsServers build, for each network, path, ip version and
// ingress country, with the defaults and with synthetic servers. Whether the
// remote path carries ipv6 is read at each call, not when the cache was
// built: the remote and bootstrap lists follow it both ways.
func TestDohServerListsPlainDnsMatchTheSettings(t *testing.T) {
	networks := []string{"udp", "tcp", "udp4", "udp6", "tcp4", "tcp6"}
	type settingsCase struct {
		name      string
		configure func(settings *DohSettings)
	}
	cases := []settingsCase{
		{name: "defaults", configure: func(settings *DohSettings) {}},
		{name: "synthetic", configure: func(settings *DohSettings) {
			settings.DnsResolverSettings = dohPlainDnsListsTestSettings(nil, nil, nil).DnsResolverSettings
		}},
		{name: "v4 only", configure: func(settings *DohSettings) {
			settings.DnsResolverSettings = &DnsResolverSettings{
				RemoteDnsIpv4: []string{"192.0.2.53"},
				LocalDnsIpv4:  []string{"192.0.2.54"},
			}
		}},
		{name: "v6 only", configure: func(settings *DohSettings) {
			settings.DnsResolverSettings = &DnsResolverSettings{
				RemoteDnsIpv6: []string{"2001:db8::53"},
				LocalDnsIpv6:  []string{"2001:db8::54"},
			}
		}},
		{name: "no local", configure: func(settings *DohSettings) {
			settings.DnsResolverSettings = &DnsResolverSettings{
				RemoteDnsIpv4: []string{"192.0.2.53"},
				RemoteDnsIpv6: []string{"2001:db8::53"},
			}
		}},
	}
	for _, countryCode := range IngressCountryCodes() {
		cases = append(cases, settingsCase{name: "ingress " + countryCode, configure: func(settings *DohSettings) {
			settings.IngressCountryCode = countryCode
		}})
	}
	compared := 0
	for _, c := range cases {
		for _, ipVersion := range []int{0, 4, 6} {
			ipv6Unroutable := false
			settings := DefaultDohSettings()
			c.configure(settings)
			settings.IpVersion = ipVersion
			settings.RemoteIpv6Unroutable = func() bool { return ipv6Unroutable }
			servers := newDohServerLists(settings)
			for _, unroutable := range []bool{false, true, false} {
				ipv6Unroutable = unroutable
				for _, network := range networks {
					name := fmt.Sprintf("%s ip%d %s ipv6 unroutable %t", c.name, ipVersion, network, unroutable)
					for _, remote := range []bool{true, false} {
						got := servers.dnsResolverAddrs(settings, remote, network)
						want := dnsResolverAddrs(settings, remote, network)
						if !slices.Equal(got, want) {
							t.Errorf("%s remote %t: %v, want %v", name, remote, got, want)
						}
						compared += 1
					}
					got := servers.bootstrapPlainDnsServers(settings, network)
					want := bootstrapPlainDnsServers(settings, network)
					if !slices.Equal(got, want) {
						t.Errorf("%s bootstrap: %v, want %v", name, got, want)
					}
					compared += 1
				}
			}
		}
	}
	// no resolvers: the bootstrap falls back to the defaults, and the plain
	// lists build as before
	settings := DefaultDohSettings()
	settings.DnsResolverSettings = nil
	servers := newDohServerLists(settings)
	for _, network := range networks {
		if got, want := servers.bootstrapPlainDnsServers(settings, network), bootstrapPlainDnsServers(settings, network); !slices.Equal(got, want) {
			t.Errorf("no resolvers %s bootstrap: %v, want %v", network, got, want)
		}
	}
	t.Logf("%d lists compared", compared)
}

// Two caches with different plain dns servers each dial only their own.
func TestDohPlainDnsListsBelongToTheirOwner(t *testing.T) {
	refused := errors.New("refused by the test")
	newOwner := func(servers []string) (*DohCache, func() []string) {
		var stateLock sync.Mutex
		dialed := []string{}
		settings := dohPlainDnsListsTestSettings(
			func() bool { return false },
			func(ctx context.Context, network string, address string) (net.Conn, error) {
				stateLock.Lock()
				defer stateLock.Unlock()
				host, _, _ := net.SplitHostPort(address)
				dialed = append(dialed, host)
				return nil, refused
			},
			nil,
		)
		settings.DnsResolverSettings.RemoteDnsIpv4 = servers
		settings.DnsResolverSettings.RemoteDnsIpv6 = nil
		cache := NewDohCache(settings)
		return cache, func() []string {
			stateLock.Lock()
			defer stateLock.Unlock()
			return slices.Clone(dialed)
		}
	}
	a, dialedA := newOwner([]string{"192.0.2.10", "192.0.2.11"})
	b, dialedB := newOwner([]string{"198.51.100.20"})
	defer b.Close()
	for range 4 {
		a.remoteResolver.Dial(t.Context(), "udp", "203.0.113.1:53")
		b.remoteResolver.Dial(t.Context(), "udp", "203.0.113.1:53")
	}
	a.Close()
	b.remoteResolver.Dial(t.Context(), "udp", "203.0.113.1:53")
	if got := dialedA(); !slices.Equal(got, []string{"192.0.2.10", "192.0.2.11", "192.0.2.10", "192.0.2.11"}) {
		t.Fatalf("the first owner dialed %v", got)
	}
	if got := dialedB(); !slices.Equal(got, []string{"198.51.100.20", "198.51.100.20", "198.51.100.20", "198.51.100.20", "198.51.100.20"}) {
		t.Fatalf("the second owner dialed %v", got)
	}
}

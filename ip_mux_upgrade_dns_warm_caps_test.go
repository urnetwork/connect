package connect

// The caps the mux wires into its tunnel DoH resolver apply while the tunnel
// DoH is warm (DnsUpgradeSettings.WarmAttemptTimeout), and after a mid-session
// network change until the new path answers (NetworkChangeAttemptTimeout): a
// cold tunnel otherwise, still forming, keeps the whole budget for an attempt
// and the dialer's own timeout for a dial.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/protocol"
)

// A dial through a stalled exit ends at the warm dial cap, 5s; while cold no
// cap applies, and after the warm lease passes the tunnel is cold again.
func TestDnsWarmDialCapEndsAStalledDialAndSparesAColdOne(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, nil)
		defer harness.close()
		settings := harness.cache.settings
		if dialCap, requestCap := settings.DohDialCap(), settings.DohRequestCap(); dialCap != 0 || requestCap != 0 {
			t.Fatalf("cold caps dial %v request %v, want none", dialCap, requestCap)
		}
		harness.warm(0x0901)
		if dialCap, requestCap := settings.DohDialCap(), settings.DohRequestCap(); dialCap != 5*time.Second || requestCap != 4*time.Second {
			t.Fatalf("warm caps dial %v request %v, want 5s and 4s", dialCap, requestCap)
		}

		stalledDial := func(ctx context.Context, network string, address string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		dial := dohCappedDialContext(settings.DohDialCap, stalledDial)
		startTime := time.Now()
		_, err := dial(context.Background(), "tcp", "192.0.2.11:443")
		if elapsed := time.Since(startTime); elapsed != 5*time.Second || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("warm stalled dial ended after %v with %v, want 5s and a deadline", elapsed, err)
		}

		time.Sleep(31 * time.Second)
		if dialCap, requestCap := settings.DohDialCap(), settings.DohRequestCap(); dialCap != 0 || requestCap != 0 {
			t.Fatalf("caps after the warm lease dial %v request %v, want none", dialCap, requestCap)
		}
		coldCtx, coldCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer coldCancel()
		startTime = time.Now()
		dial(coldCtx, "tcp", "192.0.2.11:443")
		if elapsed := time.Since(startTime); elapsed != 20*time.Second {
			t.Fatalf("cold stalled dial ended after %v, want the dialer's own 20s", elapsed)
		}
	})
}

// Root cause: a network change made the tunnel DoH cold, and cold lifted both
// caps, so after a Wi-Fi/cellular change in the middle of a session one
// attempt could take the whole 60s budget and one dial the tun's 30s. Pinned:
// after a mid-session network change both caps are 8s until the new path
// answers, then warm; a network change before the tunnel DoH ever answered,
// during the first connect, keeps the first connect's uncapped cold phase,
// and so does a later cold phase of a generation that answered (the warm
// lease passing).
func TestDnsNetworkChangeCapsBoundAMidSessionChangeAndSpareAFirstConnect(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, nil)
		defer harness.close()
		settings := harness.cache.settings
		caps := func(phase string, wantDialCap time.Duration, wantRequestCap time.Duration) {
			t.Helper()
			if dialCap, requestCap := settings.DohDialCap(), settings.DohRequestCap(); dialCap != wantDialCap || requestCap != wantRequestCap {
				t.Fatalf("%s: caps dial %v request %v, want %v and %v", phase, dialCap, requestCap, wantDialCap, wantRequestCap)
			}
		}

		caps("first connect", 0, 0)
		harness.mux.NetworkChanged()
		caps("a network change during the first connect", 0, 0)
		harness.warm(0x0a01)
		caps("warm", 5*time.Second, 4*time.Second)

		harness.mux.NetworkChanged()
		caps("after a mid-session network change", 8*time.Second, 8*time.Second)
		stalledDial := func(ctx context.Context, network string, address string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		dial := dohCappedDialContext(settings.DohDialCap, stalledDial)
		startTime := time.Now()
		_, err := dial(context.Background(), "tcp", "192.0.2.11:443")
		if elapsed := time.Since(startTime); elapsed != 8*time.Second || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a stalled dial after the change ended after %v with %v, want 8s and a deadline", elapsed, err)
		}

		// the warm-up's answer is cached now, and a cache hit proves nothing
		servers.answer("newpath.example", dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.2")}, ttl: 300})
		harness.send("newpath.example", dnsmessage.TypeA, 0x0a02)
		synctest.Wait()
		if _, ok := harness.reply(0x0a02); !ok {
			t.Fatal("the new path did not answer")
		}
		caps("the new path answered", 5*time.Second, 4*time.Second)
		time.Sleep(31 * time.Second)
		caps("the warm lease passed", 0, 0)
	})
}

// A fan-out the warm cap ends demotes the servers it waited on before the
// mux retries, so the retry asks the other servers; a server that answers
// keeps its place.
func TestDnsCappedFanOutDemotesItsStalledServers(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
		servers.ride(dnsFailoverServerB, dnsFailoverStalledExit)
		servers.ride(dnsFailoverServerC, dnsFailoverHealthyExit)
		servers.ride(dnsFailoverServerD, dnsFailoverHealthyExit)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB, dnsFailoverServerC, dnsFailoverServerD}, nil, nil)
		defer harness.close()
		harness.order(dnsFailoverServerA, dnsFailoverServerB, dnsFailoverServerC, dnsFailoverServerD)
		harness.warm(0x0951)
		servers.stall(dnsFailoverStalledExit)
		harness.send("demote.example", dnsmessage.TypeA, 0x0952)
		time.Sleep(5 * time.Second)
		synctest.Wait()

		stats := harness.cache.remoteClient.stats
		now := time.Now()
		for _, dohUrl := range []string{dnsFailoverServerA, dnsFailoverServerB} {
			if !stats.stalled(dohUrl, now) {
				t.Errorf("%s was waited on to the cap but is not demoted", dohUrl)
			}
		}
		for _, dohUrl := range []string{dnsFailoverServerC, dnsFailoverServerD} {
			if stats.stalled(dohUrl, now) {
				t.Errorf("%s is demoted but never stalled", dohUrl)
			}
		}
		order := stats.order([]string{dnsFailoverServerA, dnsFailoverServerB, dnsFailoverServerC, dnsFailoverServerD})
		if order[2] != dnsFailoverServerA && order[2] != dnsFailoverServerB || order[3] != dnsFailoverServerA && order[3] != dnsFailoverServerB {
			t.Fatalf("order %v, want the stalled servers last", order)
		}
	})
}

// The tunnel DoH's and the host fallback's request slots, server stagger and
// hedging come from the mux's DNS settings (DnsUpgradeSettings.DohHttpWaveSize,
// DohHttpConcurrencyFloor, DohServerWarmStagger, DohServerRaceMaxInFlight,
// DohServerHedgeReserve, DohMaxServersPerQuery and the Fallback ones): the
// defaults are the values the mux fixed before, the wave caps the count the
// memory target allows, the floor is the count without one, and non-positive
// values leave the target's count, or with neither the DoH cache's default,
// and the DoH default of the others.
func TestDnsUpgradeSettingsSizeTheMuxDohCaches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := func() *MemoryTarget {
		return NewMemoryTarget(1024 * 1024)
	}
	defaults := DefaultDohSettings()
	type dohCaps struct {
		slotCount          int
		warmStagger        time.Duration
		raceMaxInFlight    int
		hedgeReserve       int
		maxServersPerQuery int
	}
	cases := []struct {
		label     string
		configure func(dns *DnsUpgradeSettings)
		tunnel    dohCaps
		// the fallback's slot count and servers per lookup
		fallback dohCaps
	}{
		{
			label:     "the defaults with a device's memory target",
			configure: func(dns *DnsUpgradeSettings) { dns.MemoryTarget = target() },
			tunnel:    dohCaps{slotCount: 12, warmStagger: 350 * time.Millisecond, raceMaxInFlight: 1, hedgeReserve: 2, maxServersPerQuery: 2},
			fallback:  dohCaps{slotCount: 12, maxServersPerQuery: 2},
		},
		{
			label:     "the defaults without a memory target",
			configure: func(dns *DnsUpgradeSettings) {},
			tunnel:    dohCaps{slotCount: 8, warmStagger: 350 * time.Millisecond, raceMaxInFlight: 1, hedgeReserve: 2, maxServersPerQuery: 2},
			fallback:  dohCaps{slotCount: 4, maxServersPerQuery: 2},
		},
		{
			label: "other values",
			configure: func(dns *DnsUpgradeSettings) {
				dns.MemoryTarget = target()
				dns.DohHttpWaveSize = 4
				dns.DohServerWarmStagger = 200 * time.Millisecond
				dns.DohServerRaceMaxInFlight = 3
				dns.DohServerHedgeReserve = 1
				dns.DohMaxServersPerQuery = 3
				dns.FallbackDohHttpWaveSize = 5
				dns.FallbackDohMaxServersPerQuery = 1
			},
			tunnel:   dohCaps{slotCount: 4, warmStagger: 200 * time.Millisecond, raceMaxInFlight: 3, hedgeReserve: 1, maxServersPerQuery: 3},
			fallback: dohCaps{slotCount: 5, maxServersPerQuery: 1},
		},
		{
			label: "a floor without a memory target",
			configure: func(dns *DnsUpgradeSettings) {
				dns.DohHttpConcurrencyFloor = 3
				dns.FallbackDohHttpConcurrencyFloor = 2
			},
			tunnel:   dohCaps{slotCount: 3, warmStagger: 350 * time.Millisecond, raceMaxInFlight: 1, hedgeReserve: 2, maxServersPerQuery: 2},
			fallback: dohCaps{slotCount: 2, maxServersPerQuery: 2},
		},
		{
			label: "non-positive with a memory target",
			configure: func(dns *DnsUpgradeSettings) {
				dns.MemoryTarget = target()
				dns.DohHttpWaveSize = 0
				dns.DohHttpConcurrencyFloor = 0
				dns.DohServerWarmStagger = -1
				dns.DohServerRaceMaxInFlight = 0
				dns.DohServerHedgeReserve = -1
				dns.DohMaxServersPerQuery = 0
				dns.FallbackDohHttpWaveSize = 0
				dns.FallbackDohHttpConcurrencyFloor = 0
				dns.FallbackDohMaxServersPerQuery = 0
			},
			// the target's 1 MiB over a request's reservation, its own
			// charge and its dial's (dohRequestReserveByteCount): 18
			tunnel:   dohCaps{slotCount: int(ByteCount(1024*1024) / dohRequestReserveByteCount(defaults)), warmStagger: defaults.DohServerWarmStagger, raceMaxInFlight: defaults.DohServerRaceMaxInFlight, hedgeReserve: defaults.DohServerHedgeReserve, maxServersPerQuery: defaults.MaxServersPerQuery},
			fallback: dohCaps{slotCount: int(ByteCount(1024*1024) / dohRequestReserveByteCount(defaults)), maxServersPerQuery: defaults.MaxServersPerQuery},
		},
		{
			label: "non-positive without a memory target",
			configure: func(dns *DnsUpgradeSettings) {
				dns.DohHttpWaveSize = 0
				dns.DohHttpConcurrencyFloor = 0
				dns.FallbackDohHttpWaveSize = 0
				dns.FallbackDohHttpConcurrencyFloor = 0
			},
			// the DoH cache's own default
			tunnel:   dohCaps{slotCount: maxConcurrentHttpRequests(defaults), warmStagger: 350 * time.Millisecond, raceMaxInFlight: 1, hedgeReserve: 2, maxServersPerQuery: 2},
			fallback: dohCaps{slotCount: maxConcurrentHttpRequests(defaults), maxServersPerQuery: 2},
		},
	}
	for _, c := range cases {
		settings := DefaultUpgradeMuxSettings()
		settings.Dns.Fallback = &DnsResolverSettings{EnableLocalDoh: true, LocalDohUrlsIpv4: []string{"https://192.0.2.93/dns-query"}}
		c.configure(settings.Dns)
		mux := newUpgradeMuxState(ctx, cancel, TransferPath{}, protocol.ProvideMode_Network, settings, NewNoopLogger())
		tunnel := mux.tunnelDohSettings(settings)
		got := dohCaps{
			slotCount:          maxConcurrentHttpRequests(tunnel),
			warmStagger:        tunnel.DohServerWarmStagger,
			raceMaxInFlight:    tunnel.DohServerRaceMaxInFlight,
			hedgeReserve:       tunnel.DohServerHedgeReserve,
			maxServersPerQuery: tunnel.MaxServersPerQuery,
		}
		if got != c.tunnel {
			t.Errorf("%s: tunnel %+v, expected %+v", c.label, got, c.tunnel)
		}
		if tunnel.MaxConcurrentResolutions != 2*tunnel.MaxConcurrentHttpRequests {
			t.Errorf("%s: tunnel %d resolutions for %d request slots, expected twice", c.label, tunnel.MaxConcurrentResolutions, tunnel.MaxConcurrentHttpRequests)
		}
		fallback := buildFallbackDohCache(settings.Dns, nil)
		fallbackGot := dohCaps{
			slotCount:          cap(fallback.localClient.httpSem),
			maxServersPerQuery: fallback.settings.MaxServersPerQuery,
		}
		fallback.Close()
		if fallbackGot != c.fallback {
			t.Errorf("%s: fallback %+v, expected %+v", c.label, fallbackGot, c.fallback)
		}
	}
}

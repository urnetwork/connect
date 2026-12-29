package connect

// cellular_dns_test.go -- the tunnel's DNS over a slow cellular link: the DoH
// client of the mux makes its own connections to the shipped servers, tcp
// connect, tls handshake and HTTP/2, and each of them crosses the link. The
// lookups of the platform transport's cases (cellularColdDoh) cross it as
// often but are answered in place of that client, so none of its timers runs
// there.

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A mux as newDnsFailoverMux builds it, whose tunnel DoH makes the product's
// own connections to the servers at dohUrls, over dial: serve is the far end
// of one, a DoH server that knows the names page-000.example to
// page-007.example. Build it inside a synctest bubble and close it before the
// bubble ends.
func newDnsDialedMux(t *testing.T, dohUrls []string, dial func(ctx context.Context, network string, address string, serve func(net.Conn)) (net.Conn, error)) *dnsFailoverMux {
	t.Helper()
	dohUrlsIpv4 := []string{}
	dohUrlsIpv6 := []string{}
	serverNames := []string{}
	for _, dohUrl := range dohUrls {
		addr := testDohUrlAddr(dohUrl)
		if addr.Is6() {
			dohUrlsIpv6 = append(dohUrlsIpv6, dohUrl)
		} else {
			dohUrlsIpv4 = append(dohUrlsIpv4, dohUrl)
		}
		if serverName, ok := DohTlsServerName(addr.String()); ok && testIsTlsHostName(serverName) {
			serverNames = append(serverNames, serverName)
		}
	}
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"page"}, 8)
	certificate, rootCas := memoryBoundIosDnsPathCertificate(t, dohUrls, serverNames...)
	harness := newDnsFailoverMux(t, newDnsFailoverServers(t), dohUrlsIpv4, dohUrlsIpv6, func(settings *UpgradeMuxSettings) {
		settings.Dns.MemoryTarget = NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
		settings.Dns.Resolver.TlsConfig = &tls.Config{RootCAs: rootCas}
	})
	// the harness's cache answers from a fake transport: this one dials
	cacheSettings := *harness.cache.settings
	dialSettings := *cacheSettings.DialContextSettings
	dialSettings.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		return dial(ctx, network, address, func(conn net.Conn) {
			memoryBoundIosDnsPathServe(conn, certificate, answers)
		})
	}
	cacheSettings.DialContextSettings = &dialSettings
	cache := NewDohCache(&cacheSettings)
	harness.mux.mux.tun.dohResolver.Store(cache)
	harness.cache.Close()
	harness.cache = cache
	return harness
}

// When the query with id was answered with its records, from startTime.
func (self *dnsFailoverMux) answeredAfter(id uint16, startTime time.Time) (time.Duration, bool) {
	self.t.Helper()
	reply, ok := self.reply(id)
	if !ok {
		return 0, false
	}
	parsed := dnsFailoverParse(self.t, reply.payload)
	return reply.time.Sub(startTime), 0 < len(parsed.addrs)+len(parsed.hints)
}

// A link whose round trip is a steady roundTrip without loss.
func cellularSteadyRoundTrip(roundTrip time.Duration) cellularLinkProfile {
	profile := cellularTwoSecondRoundTrip()
	profile.name = fmt.Sprintf("%v round trip", roundTrip)
	profile.rtt = roundTrip
	profile.queue = 2 * roundTrip
	return profile
}

// The first name a device asks through its tunnel, over each link and over
// steady round trips of 2 to 3.5s, is answered by the shipped servers. It
// takes three round trips, the connect's, the handshake's and the request's,
// and the handshake's timer used to run during the connect as well: from a
// round trip of 2s every connection was closed before its first answer, and no
// page loaded.
func TestCellularTunnelDnsIsAnsweredByTheShippedServers(t *testing.T) {
	dohUrls := testShippedIpAddressedDohUrls(t)
	type dnsBudget struct {
		profile cellularLinkProfile
		limit   time.Duration
	}
	budgets := []dnsBudget{
		{profile: cellularPoorLte(), limit: 6 * time.Second},
		{profile: cellularVeryPoor(), limit: 20 * time.Second},
	}
	for _, roundTrip := range []time.Duration{2 * time.Second, 2500 * time.Millisecond, 3500 * time.Millisecond} {
		// the three round trips, and a fourth for the radio's rate
		budgets = append(budgets, dnsBudget{profile: cellularSteadyRoundTrip(roundTrip), limit: 4 * roundTrip})
	}
	// one bubble for every row, so that each reports
	dnsFailoverSynctest(t, func(t *testing.T) {
		for _, budget := range budgets {
			answers := []time.Duration{}
			for _, seed := range cellularSeeds {
				func() {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					link := newCellularLink(ctx, budget.profile, seed)
					var dialCount atomic.Int32
					harness := newDnsDialedMux(t, dohUrls, func(ctx context.Context, network string, address string, serve func(net.Conn)) (net.Conn, error) {
						return link.dialStream(ctx, fmt.Sprintf("doh/%d", dialCount.Add(1)), serve)
					})
					defer harness.close()
					startTime := time.Now()
					harness.send("page-000.example", dnsmessage.TypeA, 0x1201)
					time.Sleep(budget.limit)
					synctest.Wait()
					if elapsed, ok := harness.answeredAfter(0x1201, startTime); ok {
						answers = append(answers, elapsed)
					} else {
						t.Errorf("%s, seed %d: no answer within %v, after %d dials", budget.profile.name, seed, budget.limit, dialCount.Load())
					}
				}()
			}
			t.Logf("%s: answered after %v", budget.profile.name, answers)
		}
	})
}

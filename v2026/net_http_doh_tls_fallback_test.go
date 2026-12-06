package connect

// The nameless retry of a named DoH handshake (net_http_doh_tls_name.go).
// Some networks reset or garble a tls handshake without a server name, which
// is why the dial of an operator's address sends its name; censors that block
// a well known DoH name do the opposite. So a named handshake that ends before
// the server's hello, and with no certificate seen, is retried once on the
// same server without a name, verified against the address, inside the
// handshake timer, and the connection that answers reports which way it was
// made. A certificate that does not verify for the name is never retried
// without it. The servers are local tls servers that act on each ClientHello
// by its server name (testDohNameServer); the resolvers are walked from the
// lists connect ships, and only documentation addresses and .example names
// appear here.

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// One lookup of dohUrl's family through a cache over settings: its addresses,
// the route its answer came over (nil for none), and the cache's counts of
// named handshakes and nameless retries.
func testDohFallbackLookup(t *testing.T, dohUrl string, settings *DohSettings) ([]netip.Addr, *DohRoute, *dohTlsNameCounts) {
	t.Helper()
	routes := make(chan *DohRoute, 8)
	settings.DohResultCallback = func(domain string, addrs []netip.Addr, route *DohRoute) {
		select {
		case routes <- route:
		default:
		}
	}
	cache := NewDohCache(settings)
	defer cache.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	recordType := "A"
	if testDohUrlAddr(dohUrl).Is6() {
		recordType = "AAAA"
	}
	addrs, _ := cache.QueryResult(ctx, recordType, "probe.example")
	var route *DohRoute
	if 0 < len(addrs) {
		select {
		case route = <-routes:
		case <-time.After(5 * time.Second):
		}
	}
	return addrs, route, cache.tlsNameCounts
}

// A server that resets every handshake without a name, as the provider
// fleets' egress has since 2026-12-02, is reached under the name, once,
// and the answer's route reports the name.
func TestDohDialReachesByNameAServerThatResetsNamelessHandshakes(t *testing.T) {
	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		server := newTestDohNameServer(t)
		server.actOnHellos(func(helloName string) testDohHelloAction {
			if helloName == "" {
				return testDohHelloReset
			}
			return testDohHelloServe
		})
		addrs, route, counts := testDohFallbackLookup(t, dohUrl, server.dohSettings(dohUrl))
		if len(addrs) == 0 {
			t.Errorf("%s: no answer from a server that resets only nameless handshakes (hellos %q)", dohUrl, server.recordedHelloNames())
			continue
		}
		if helloNames := server.recordedHelloNames(); slices.Contains(helloNames, "") || len(helloNames) == 0 || !testIsTlsHostName(helloNames[0]) {
			t.Errorf("%s: handshake server names %q, want the operator's name alone", dohUrl, helloNames)
		}
		if route == nil || !route.Tls || !testIsTlsHostName(route.TlsServerName) {
			t.Errorf("%s: the answer's route %+v, want the operator's name as its tls server name", dohUrl, route)
		}
		if counts.named.Load() == 0 || counts.namelessRetries.Load() != 0 {
			t.Errorf("%s: named %d, nameless retries %d, want named handshakes and no retry", dohUrl, counts.named.Load(), counts.namelessRetries.Load())
		}
	}
}

// A server whose network ends every named handshake before the server's
// hello, by a reset, an end of stream or a plaintext block page, as a censor
// of a DoH name does, is reached by one retry without a name, verified
// against the address; the answer's route and the counts say so.
func TestDohDialRetriesWithoutANameAServerThatEndsNamedHandshakes(t *testing.T) {
	for _, action := range []testDohHelloAction{testDohHelloReset, testDohHelloEnd, testDohHelloGarbage} {
		for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
			server := newTestDohNameServer(t)
			server.certifyAddrOnly(testDohUrlAddr(dohUrl))
			server.actOnHellos(func(helloName string) testDohHelloAction {
				if helloName != "" {
					return action
				}
				return testDohHelloServe
			})
			addrs, route, counts := testDohFallbackLookup(t, dohUrl, server.dohSettings(dohUrl))
			helloNames := server.recordedHelloNames()
			if len(addrs) == 0 {
				t.Errorf("action %d %s: no answer by the nameless retry (hellos %q)", action, dohUrl, helloNames)
				continue
			}
			if len(helloNames) != 2 || !testIsTlsHostName(helloNames[0]) || helloNames[1] != "" {
				t.Errorf("action %d %s: handshake server names %q, want the operator's name, then none", action, dohUrl, helloNames)
			}
			if route == nil || !route.Tls || route.TlsServerName != "" {
				t.Errorf("action %d %s: the answer's route %+v, want no tls server name", action, dohUrl, route)
			}
			if counts.named.Load() != 0 || counts.namelessRetries.Load() != 1 || counts.nameless.Load() != 1 {
				t.Errorf("action %d %s: named %d, nameless retries %d, nameless %d, want 0, 1, 1", action, dohUrl, counts.named.Load(), counts.namelessRetries.Load(), counts.nameless.Load())
			}
		}
	}
}

// A certificate that does not verify for the operator's name is never
// retried without the name, even where the address certificate would verify:
// the server answered under the name, and its failure is its own.
func TestDohDialNeverRetriesANameCertificateMismatchWithoutAName(t *testing.T) {
	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		server := newTestDohNameServer(t)
		server.certifyAddrOnly(testDohUrlAddr(dohUrl))
		server.actOnHellos(func(helloName string) testDohHelloAction {
			if helloName != "" {
				return testDohHelloWrongName
			}
			return testDohHelloServe
		})
		addrs, _, counts := testDohFallbackLookup(t, dohUrl, server.dohSettings(dohUrl))
		if len(addrs) != 0 {
			t.Errorf("%s: answered %v after a certificate for another name", dohUrl, addrs)
		}
		if helloNames := server.recordedHelloNames(); len(helloNames) == 0 || slices.Contains(helloNames, "") {
			t.Errorf("%s: handshake server names %q, want named handshakes only", dohUrl, helloNames)
		}
		if counts.namelessRetries.Load() != 0 {
			t.Errorf("%s: %d nameless retries after a certificate mismatch, want none", dohUrl, counts.namelessRetries.Load())
		}
	}
}

// A named handshake that a censor drops gets NamedTlsTimeout, then one
// nameless retry on the same server, and the two together end at TlsTimeout:
// one named and one nameless handshake, the second at NamedTlsTimeout, and
// the request ends at TlsTimeout as a stall.
func TestDohDialRetriesOnceWithoutANameInsideTheHandshakeBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tlsTimeout = 8 * time.Second
		const namedTlsTimeout = 3 * time.Second
		dohUrl := testShippedIpAddressedDohUrls(t)[0]
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.RequestTimeout = time.Hour
		settings.TlsTimeout = tlsTimeout
		settings.NamedTlsTimeout = namedTlsTimeout
		settings.DnsResolverSettings = &DnsResolverSettings{EnableRemoteDoh: true}
		recordType := "A"
		if testDohUrlAddr(dohUrl).Is6() {
			recordType = "AAAA"
			settings.DnsResolverSettings.RemoteDohUrlsIpv6 = []string{dohUrl}
		} else {
			settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{dohUrl}
		}

		type hello struct {
			name string
			at   time.Duration
		}
		var stateLock sync.Mutex
		hellos := []hello{}
		release := make(chan struct{})
		startTime := time.Now()
		serverConfig := &tls.Config{
			// reads every ClientHello and never answers it
			GetConfigForClient: func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					hellos = append(hellos, hello{name: clientHello.ServerName, at: time.Since(startTime)})
				}()
				<-release
				return nil, errors.New("released")
			},
		}
		peers := make(chan net.Conn, 8)
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				client, peer := net.Pipe()
				peers <- peer
				go tls.Server(peer, serverConfig).Handshake()
				return client, nil
			},
		}
		cache := NewDohCache(settings)
		defer cache.Close()
		defer func() {
			close(release)
			close(peers)
			for peer := range peers {
				peer.Close()
			}
			synctest.Wait()
		}()

		result := cache.remoteClient.queryResult(context.Background(), []string{dohUrl}, recordType, settings, "stalled.example")
		if elapsed := time.Since(startTime); elapsed != tlsTimeout {
			t.Errorf("the dropped handshakes ended after %v, want at TlsTimeout %v", elapsed, tlsTimeout)
		}
		if 0 < len(result.AddrTtls) || result.Miss {
			t.Errorf("dropped handshakes answered %+v", result)
		}
		recorded := func() []hello {
			stateLock.Lock()
			defer stateLock.Unlock()
			return slices.Clone(hellos)
		}()
		if len(recorded) != 2 || !testIsTlsHostName(recorded[0].name) || recorded[0].at != 0 || recorded[1].name != "" || recorded[1].at != namedTlsTimeout {
			t.Errorf("handshakes %+v, want the operator's name at 0 and one without a name at %v", recorded, namedTlsTimeout)
		}
		counts := cache.tlsNameCounts
		if counts.named.Load() != 0 || counts.namelessRetries.Load() != 1 || counts.nameless.Load() != 0 {
			t.Errorf("named %d, nameless retries %d, nameless %d, want 0, 1, 0", counts.named.Load(), counts.namelessRetries.Load(), counts.nameless.Load())
		}
		if !cache.remoteClient.stats.stalled(dohUrl, time.Now()) {
			t.Errorf("handshakes that ended at TlsTimeout did not demote %s as stalled", dohUrl)
		}
	})
}

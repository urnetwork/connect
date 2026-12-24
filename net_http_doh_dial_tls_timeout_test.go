// The bounds of one DoH connection a host may shorten: NamedTlsTimeout, which
// runs from the end of the tcp connect, and DialTlsTimeout, which bounds the
// connect and the handshakes together.
package connect

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// One lookup over a single operator's server whose every tcp connect takes
// connectTimeout and which never answers a hello: when the request ended, and
// whether the server was demoted as stalled.
// Must run inside a synctest bubble.
func testDohSlowSilentServerLookup(t *testing.T, connectTimeout time.Duration, configure func(*DohSettings)) (time.Duration, bool) {
	t.Helper()
	dohUrl := testShippedIpAddressedDohUrls(t)[0]
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = time.Hour
	settings.DnsResolverSettings = &DnsResolverSettings{EnableRemoteDoh: true}
	recordType := "A"
	if testDohUrlAddr(dohUrl).Is6() {
		recordType = "AAAA"
		settings.DnsResolverSettings.RemoteDohUrlsIpv6 = []string{dohUrl}
	} else {
		settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{dohUrl}
	}
	configure(settings)

	var stateLock sync.Mutex
	peers := []net.Conn{}
	startTime := time.Now()
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(connectTimeout):
			}
			client, peer := net.Pipe()
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				peers = append(peers, peer)
			}()
			go io.Copy(io.Discard, peer)
			return client, nil
		},
	}
	cache := NewDohCache(settings)
	defer cache.Close()
	defer func() {
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			for _, peer := range peers {
				peer.Close()
			}
		}()
		synctest.Wait()
	}()

	result := cache.remoteClient.queryResult(context.Background(), []string{dohUrl}, recordType, settings, "stalled.example")
	elapsed := time.Since(startTime)
	if 0 < len(result.AddrTtls) || result.Miss {
		t.Errorf("a server that answers nothing answered %+v", result)
	}
	return elapsed, cache.remoteClient.stats.stalled(dohUrl, time.Now())
}

// A short wait for the hello under the operator's name keeps the name over a
// distant exit: it runs from the end of the connect, so a round trip below it
// is enough, and the lookup is answered after its three round trips, the
// connect's, the handshake's and the request's, on one connection. A wait that
// ran from the dial would have to cover two of them.
func TestDohDialShortNamedWaitKeepsTheNameOverADistantExit(t *testing.T) {
	dohUrl, serverName := testDohNamedServer(t)
	const namedTlsTimeout, dialTlsTimeout = 1500 * time.Millisecond, 8 * time.Second
	synctest.Test(t, func(t *testing.T) {
		for _, roundTrip := range []time.Duration{50 * time.Millisecond, 600 * time.Millisecond, 900 * time.Millisecond, 1400 * time.Millisecond} {
			func() {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// a link that is slow and nothing else
				link := newCellularLink(ctx, cellularLinkProfile{
					name:              "distant exit",
					rtt:               roundTrip,
					downBitsPerSecond: 1000 * 1000 * 1000,
					upBitsPerSecond:   1000 * 1000 * 1000,
					mtu:               1380,
					queue:             time.Second,
				}, 1)
				answers := newMemoryBoundIosDnsPathAnswers(t, []string{"distant"}, 1)
				certificate, rootCas := memoryBoundIosDnsPathCertificate(t, []string{dohUrl}, serverName)
				settings := DefaultDohSettings()
				settings.Log = NewNoopLogger()
				settings.RequestTimeout = time.Minute
				settings.TlsTimeout = 30 * time.Second
				settings.NamedTlsTimeout = namedTlsTimeout
				settings.DialTlsTimeout = dialTlsTimeout
				settings.DnsResolverSettings = &DnsResolverSettings{
					EnableRemoteDoh:   true,
					RemoteDohUrlsIpv4: []string{dohUrl},
					TlsConfig:         &tls.Config{RootCAs: rootCas},
				}
				settings.DialContextSettings = &DialContextSettings{
					DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
						return link.dialStream(ctx, "doh", func(conn net.Conn) {
							memoryBoundIosDnsPathServe(conn, certificate, answers)
						})
					},
				}
				cache := NewDohCache(settings)
				defer func() {
					cache.Close()
					// past the http client's own request timer
					time.Sleep(2 * settings.RequestTimeout)
					synctest.Wait()
				}()
				startTime := time.Now()
				result := cache.remoteClient.queryResult(context.Background(), []string{dohUrl}, "A", settings, "distant-000.example")
				elapsed := time.Since(startTime)
				// what the bytes of the three take at the link's rate
				const airTime = 10 * time.Millisecond
				if len(result.AddrTtls) == 0 || elapsed < 3*roundTrip || 3*roundTrip+airTime < elapsed {
					t.Errorf("round trip %v: %d addresses after %v, want an answer after three round trips", roundTrip, len(result.AddrTtls), elapsed)
				}
				counts := cache.tlsNameCounts
				if counts.named.Load() != 1 || counts.namelessRetries.Load() != 0 {
					t.Errorf("round trip %v: %d handshakes under the name and %d retries without it, want 1 and 0", roundTrip, counts.named.Load(), counts.namelessRetries.Load())
				}
			}()
		}
	})
}

// A path that connects late and then stalls ends at DialTlsTimeout, whatever
// is left of the handshake's own bound, and demotes the server as stalled, so
// that the next lookup goes over another one. A path that never connects ends
// there too.
func TestDohDialConnectAndHandshakesEndAtDialTlsTimeout(t *testing.T) {
	const dialTlsTimeout = 8 * time.Second
	for _, connectTimeout := range []time.Duration{0, 5 * time.Second, time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			elapsed, stalled := testDohSlowSilentServerLookup(t, connectTimeout, func(settings *DohSettings) {
				settings.TlsTimeout = 30 * time.Second
				settings.DialTlsTimeout = dialTlsTimeout
			})
			if elapsed != dialTlsTimeout {
				t.Errorf("a server that connects after %s and answers nothing ended after %s, want at DialTlsTimeout %s", connectTimeout, elapsed, dialTlsTimeout)
			}
			if !stalled {
				t.Errorf("a server that connects after %s and answers nothing was not demoted as stalled", connectTimeout)
			}
		})
	}
}

// The tun's own bounds reach its resolver, each only when set: phones and
// desktop apps set neither and keep the defaults, which bound no whole dial.
func TestTunDohDialBoundsReachTheResolver(t *testing.T) {
	defaults := DefaultDohSettings()
	if defaults.DialTlsTimeout != 0 {
		t.Errorf("the default DialTlsTimeout = %s, want none", defaults.DialTlsTimeout)
	}
	resolverSettings := func(configure func(*TunSettings)) *DohSettings {
		tunSettings := DefaultTunSettings()
		configure(tunSettings)
		tun, err := CreateTun(t.Context(), tunSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer tun.Close()
		return tun.dohCacheSettings(nil, tunSettings.DohRequestTimeout)
	}
	unset := resolverSettings(func(*TunSettings) {})
	if unset.NamedTlsTimeout != defaults.NamedTlsTimeout || unset.DialTlsTimeout != defaults.DialTlsTimeout {
		t.Errorf("a tun that sets no bound has NamedTlsTimeout %s and DialTlsTimeout %s, want the defaults %s and %s", unset.NamedTlsTimeout, unset.DialTlsTimeout, defaults.NamedTlsTimeout, defaults.DialTlsTimeout)
	}
	set := resolverSettings(func(settings *TunSettings) {
		settings.DohNamedTlsTimeout = 1500 * time.Millisecond
		settings.DohDialTlsTimeout = 9 * time.Second
	})
	if set.NamedTlsTimeout != 1500*time.Millisecond || set.DialTlsTimeout != 9*time.Second {
		t.Errorf("the tun's resolver has NamedTlsTimeout %s and DialTlsTimeout %s, want 1.5s and 9s", set.NamedTlsTimeout, set.DialTlsTimeout)
	}
}

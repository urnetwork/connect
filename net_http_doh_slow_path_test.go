// The short bounds of a host whose lookups go through a provider's line
// (NamedTlsTimeout and DialTlsTimeout below the defaults, with
// NamedTlsConnectMultiple): that line can be a slow one, and a lookup over it
// is answered all the same.
package connect

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The bounds that server/proxy sets for a hosted device's resolver.
func testDohHostedBounds(settings *DohSettings) {
	settings.TlsTimeout = DefaultTunSettings().DohTlsTimeout
	settings.NamedTlsTimeout = 1500 * time.Millisecond
	settings.NamedTlsConnectMultiple = 1.5
	settings.DialTlsTimeout = 8 * time.Second
}

// One lookup over the servers at dohUrls, each across its own streams of a link
// with the profile: whether it was answered, after how long, and the handshakes
// under a name and the retries without one. In a synctest bubble.
func testDohLinkLookup(t *testing.T, dohUrls []string, serverNames []string, profile cellularLinkProfile, seed uint64, configure func(*DohSettings)) (answered bool, elapsed time.Duration, named uint64, retries uint64) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	link := newCellularLink(ctx, profile, seed)
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"slow"}, 1)
	certificate, rootCas := memoryBoundIosDnsPathCertificate(t, dohUrls, serverNames...)
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = time.Minute
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: dohUrls,
		TlsConfig:         &tls.Config{RootCAs: rootCas},
	}
	configure(settings)
	var dialCount atomic.Int32
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return link.dialStream(ctx, fmt.Sprintf("doh/%d", dialCount.Add(1)), func(conn net.Conn) {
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
	result := cache.remoteClient.queryResult(context.Background(), dohUrls, "A", settings, "slow-000.example")
	return 0 < len(result.AddrTtls), time.Since(startTime), uint64(cache.tlsNameCounts.named.Load()), uint64(cache.tlsNameCounts.namelessRetries.Load())
}

// Over a round trip of 2 to 3.5 s a lookup is answered under the name on its
// first connection, in its three round trips. A wait of 1.5 s alone ends every
// such handshake before its hello, and the retry's connect and handshake then
// run into the bound of the whole dial: from a round trip of 2.2 s no
// connection would ever stand.
func TestDohHostedBoundsAnswerOverASlowRoundTrip(t *testing.T) {
	dohUrl, serverName := testDohNamedServer(t)
	synctest.Test(t, func(t *testing.T) {
		for _, roundTrip := range []time.Duration{2 * time.Second, 2500 * time.Millisecond, 3500 * time.Millisecond} {
			answered, elapsed, named, retries := testDohLinkLookup(t, []string{dohUrl}, []string{serverName}, cellularSteadyRoundTrip(roundTrip), 1, testDohHostedBounds)
			if !answered || 4*roundTrip < elapsed {
				t.Errorf("round trip %v: answered %t after %v, want an answer within %v", roundTrip, answered, elapsed, 4*roundTrip)
			}
			if named != 1 || retries != 0 {
				t.Errorf("round trip %v: %d handshakes under the name and %d retries without it, want 1 and 0", roundTrip, named, retries)
			}
		}
	})
}

// Over the two slow cell links, with their losses and their jitter, a lookup is
// answered within the time a phone's own is held to
// (TestCellularTunnelDnsIsAnsweredByTheShippedServers).
func TestCellularDohHostedBoundsAnswer(t *testing.T) {
	dohUrls := []string{}
	serverNames := []string{}
	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		addr := testDohUrlAddr(dohUrl)
		if !addr.Is4() {
			continue
		}
		dohUrls = append(dohUrls, dohUrl)
		if serverName, ok := DohTlsServerName(addr.String()); ok && testIsTlsHostName(serverName) {
			serverNames = append(serverNames, serverName)
		}
	}
	limits := map[string]time.Duration{
		cellularPoorLte().name:  6 * time.Second,
		cellularVeryPoor().name: 20 * time.Second,
	}
	synctest.Test(t, func(t *testing.T) {
		for _, profile := range cellularProfiles() {
			for _, seed := range cellularSeeds {
				answered, elapsed, _, retries := testDohLinkLookup(t, dohUrls, serverNames, profile, seed, testDohHostedBounds)
				t.Logf("%s, seed %d: answered %t after %v, %d retries without a name", profile.name, seed, answered, elapsed, retries)
				if !answered || limits[profile.name] < elapsed {
					t.Errorf("%s, seed %d: answered %t after %v, want an answer within %v", profile.name, seed, answered, elapsed, limits[profile.name])
				}
			}
		}
	})
}

// The wait for a server that answers nothing under its name follows what the
// connect took, and is never below NamedTlsTimeout. Without a multiple it is
// NamedTlsTimeout, as before. DialTlsTimeout ends the whole dial either way.
func TestDohDialNamedWaitFollowsTheConnect(t *testing.T) {
	dohUrl, _ := testDohNamedServer(t)
	for _, test := range []struct {
		connectTime time.Duration
		multiple    float64
		// from the start of the first dial to the start of the retry's
		retryTime time.Duration
	}{
		{connectTime: 100 * time.Millisecond, multiple: 1.5, retryTime: 1600 * time.Millisecond},
		{connectTime: time.Second, multiple: 1.5, retryTime: 2500 * time.Millisecond},
		{connectTime: 2 * time.Second, multiple: 1.5, retryTime: 5 * time.Second},
		{connectTime: 2 * time.Second, multiple: 0, retryTime: 3500 * time.Millisecond},
	} {
		synctest.Test(t, func(t *testing.T) {
			var stateLock sync.Mutex
			dialTimes := []time.Duration{}
			peers := []net.Conn{}
			settings := DefaultDohSettings()
			settings.Log = NewNoopLogger()
			settings.RequestTimeout = time.Hour
			settings.DnsResolverSettings = &DnsResolverSettings{EnableRemoteDoh: true, RemoteDohUrlsIpv4: []string{dohUrl}}
			testDohHostedBounds(settings)
			settings.NamedTlsConnectMultiple = test.multiple
			startTime := time.Now()
			settings.DialContextSettings = &DialContextSettings{
				DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
					func() {
						stateLock.Lock()
						defer stateLock.Unlock()
						dialTimes = append(dialTimes, time.Since(startTime))
					}()
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(test.connectTime):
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
			result := cache.remoteClient.queryResult(context.Background(), []string{dohUrl}, "A", settings, "silent.example")
			elapsed := time.Since(startTime)
			cache.Close()
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				for _, peer := range peers {
					peer.Close()
				}
			}()
			synctest.Wait()
			if 0 < len(result.AddrTtls) || elapsed != settings.DialTlsTimeout {
				t.Errorf("connect %v, multiple %v: %d addresses after %v, want none at %v", test.connectTime, test.multiple, len(result.AddrTtls), elapsed, settings.DialTlsTimeout)
			}
			if !slices.Equal(dialTimes, []time.Duration{0, test.retryTime}) {
				t.Errorf("connect %v, multiple %v: dials at %v, want at 0s and %v", test.connectTime, test.multiple, dialTimes, test.retryTime)
			}
		})
	}
}

// The multiple reaches the tun's resolver when it is set. The apps set none,
// and a lookup of theirs waits as before.
func TestTunDohNamedConnectMultipleReachesTheResolver(t *testing.T) {
	for _, multiple := range []float64{0, 1.5} {
		tunSettings := DefaultTunSettings()
		tunSettings.DohNamedTlsConnectMultiple += multiple
		tun, err := CreateTun(t.Context(), tunSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer tun.Close()
		if settings := tun.dohCacheSettings(nil, tunSettings.DohRequestTimeout); settings.NamedTlsConnectMultiple != multiple {
			t.Errorf("the resolver's multiple is %v, want %v", settings.NamedTlsConnectMultiple, multiple)
		}
	}
	if multiple := DefaultDohSettings().NamedTlsConnectMultiple; multiple != 0 {
		t.Errorf("the default multiple is %v, want none", multiple)
	}
}

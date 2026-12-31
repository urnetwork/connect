// The short bounds of a host whose lookups go through a provider's line
// (NamedTlsTimeout and DialTlsTimeout below the defaults, with
// the multiples that let both follow the connect): that line can be a slow one,
// and a lookup over it is answered all the same.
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
	settings.DialTlsConnectMultiple = 5.5
}

// One lookup over the servers at dohUrls, each across its own streams of a link
// with the profile: whether it was answered, after how long, and the handshakes
// under a name and the retries without one. With dropNames the servers never
// answer a hello that carries a name. In a synctest bubble.
func testDohLinkLookup(t *testing.T, dohUrls []string, serverNames []string, profile cellularLinkProfile, seed uint64, dropNames bool, configure func(*DohSettings)) (answered bool, elapsed time.Duration, named uint64, retries uint64) {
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
			// the first connection to a server carries its name, the second
			// none: with one server that is the order of the dials
			dial := dialCount.Add(1)
			return link.dialStream(ctx, fmt.Sprintf("doh/%d", dial), func(conn net.Conn) {
				if dropNames && dial == 1 {
					io.Copy(io.Discard, conn)
					conn.Close()
					return
				}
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

// Over a round trip of 2 to 5 s a lookup is answered under the name on its
// first connection, in its three round trips. A wait of 1.5 s alone ends every
// such handshake before its hello, and the retry's connect and handshake then
// run into the bound of the whole dial: from a round trip of 2.2 s no
// connection would ever stand.
func TestDohHostedBoundsAnswerOverASlowRoundTrip(t *testing.T) {
	dohUrl, serverName := testDohNamedServer(t)
	synctest.Test(t, func(t *testing.T) {
		for _, roundTrip := range []time.Duration{2 * time.Second, 2500 * time.Millisecond, 3500 * time.Millisecond, 5 * time.Second} {
			answered, elapsed, named, retries := testDohLinkLookup(t, []string{dohUrl}, []string{serverName}, cellularSteadyRoundTrip(roundTrip), 1, false, testDohHostedBounds)
			if !answered || 4*roundTrip < elapsed {
				t.Errorf("round trip %v: answered %t after %v, want an answer within %v", roundTrip, answered, elapsed, 4*roundTrip)
			}
			if named != 1 || retries != 0 {
				t.Errorf("round trip %v: %d handshakes under the name and %d retries without it, want 1 and 0", roundTrip, named, retries)
			}
		}
	})
}

// Where the operator's name is dropped on the way, a slow round trip leaves the
// retry without the name time for its connect, its handshake and the request:
// a whole dial of 8 s would end it before the hello.
func TestDohHostedBoundsAnswerWithoutADroppedName(t *testing.T) {
	dohUrl, serverName := testDohNamedServer(t)
	synctest.Test(t, func(t *testing.T) {
		for _, roundTrip := range []time.Duration{300 * time.Millisecond, 2500 * time.Millisecond} {
			// the connect, the wait for the hello, and the retry's three round trips
			limit := roundTrip + max(1500*time.Millisecond, 3*roundTrip/2) + 4*roundTrip
			answered, elapsed, named, retries := testDohLinkLookup(t, []string{dohUrl}, []string{serverName}, cellularSteadyRoundTrip(roundTrip), 1, true, testDohHostedBounds)
			if !answered || limit < elapsed {
				t.Errorf("round trip %v: answered %t after %v, want an answer within %v", roundTrip, answered, elapsed, limit)
			}
			if named != 0 || retries != 1 {
				t.Errorf("round trip %v: %d handshakes under the name and %d retries without it, want 0 and 1", roundTrip, named, retries)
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
				answered, elapsed, _, retries := testDohLinkLookup(t, dohUrls, serverNames, profile, seed, false, testDohHostedBounds)
				t.Logf("%s, seed %d: answered %t after %v, %d retries without a name", profile.name, seed, answered, elapsed, retries)
				if !answered || limits[profile.name] < elapsed {
					t.Errorf("%s, seed %d: answered %t after %v, want an answer within %v", profile.name, seed, answered, elapsed, limits[profile.name])
				}
			}
		}
	})
}

// The wait for a server that answers nothing under its name follows what the
// connect took, and so does the end of the whole dial, neither ever below its
// timeout. Without the multiples both are the timeouts. A server that does not
// even connect ends at DialTlsTimeout.
func TestDohDialNamedWaitFollowsTheConnect(t *testing.T) {
	dohUrl, _ := testDohNamedServer(t)
	for _, test := range []struct {
		connectTime time.Duration
		noMultiples bool
		// from the start of the first dial
		dialTimes []time.Duration
		endTime   time.Duration
	}{
		{connectTime: 100 * time.Millisecond, dialTimes: []time.Duration{0, 1600 * time.Millisecond}, endTime: 8 * time.Second},
		{connectTime: time.Second, dialTimes: []time.Duration{0, 2500 * time.Millisecond}, endTime: 8 * time.Second},
		{connectTime: 2 * time.Second, dialTimes: []time.Duration{0, 5 * time.Second}, endTime: 11 * time.Second},
		{connectTime: 2 * time.Second, noMultiples: true, dialTimes: []time.Duration{0, 3500 * time.Millisecond}, endTime: 8 * time.Second},
		{connectTime: time.Hour, dialTimes: []time.Duration{0}, endTime: 8 * time.Second},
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
			if test.noMultiples {
				settings.NamedTlsConnectMultiple = 0
				settings.DialTlsConnectMultiple = 0
			}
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
			stalled := cache.remoteClient.stats.stalled(dohUrl, time.Now())
			cache.Close()
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				for _, peer := range peers {
					peer.Close()
				}
			}()
			synctest.Wait()
			if 0 < len(result.AddrTtls) || elapsed != test.endTime {
				t.Errorf("connect %v, no multiples %t: %d addresses after %v, want none at %v", test.connectTime, test.noMultiples, len(result.AddrTtls), elapsed, test.endTime)
			}
			if !slices.Equal(dialTimes, test.dialTimes) {
				t.Errorf("connect %v, no multiples %t: dials at %v, want at %v", test.connectTime, test.noMultiples, dialTimes, test.dialTimes)
			}
			if !stalled {
				t.Errorf("connect %v, no multiples %t: the server was not demoted as stalled", test.connectTime, test.noMultiples)
			}
		})
	}
}

// The multiples reach the tun's resolver when they are set. The apps set
// neither, and a lookup of theirs waits as before.
func TestTunDohConnectMultiplesReachTheResolver(t *testing.T) {
	for _, multiple := range []float64{0, 1.5} {
		tunSettings := DefaultTunSettings()
		tunSettings.DohNamedTlsConnectMultiple += multiple
		tunSettings.DohDialTlsConnectMultiple += 3 * multiple
		tun, err := CreateTun(t.Context(), tunSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer tun.Close()
		if settings := tun.dohCacheSettings(nil, tunSettings.DohRequestTimeout); settings.NamedTlsConnectMultiple != multiple || settings.DialTlsConnectMultiple != 3*multiple {
			t.Errorf("the resolver's multiples are %v and %v, want %v and %v", settings.NamedTlsConnectMultiple, settings.DialTlsConnectMultiple, multiple, 3*multiple)
		}
	}
	if defaults := DefaultDohSettings(); defaults.NamedTlsConnectMultiple != 0 || defaults.DialTlsConnectMultiple != 0 {
		t.Errorf("the default multiples are %v and %v, want none", defaults.NamedTlsConnectMultiple, defaults.DialTlsConnectMultiple)
	}
}

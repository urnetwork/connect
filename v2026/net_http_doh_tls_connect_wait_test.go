package connect

// The tls handshake of a DoH dial has its own time (DohSettings.TlsTimeout and
// NamedTlsTimeout), whatever its tcp connect took: over a slow path, and after
// a connect that waited for a tunnel to come back, the connection is as good
// as any other. The times are synctest's, so each is exact. The cases of a
// test share one bubble: a bubble that fails ends its test, and the cases after
// it would go unreported.

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A shipped DoH server at an ipv4 address, which is dialed under its
// operator's name, and that name.
func testDohNamedServer(t *testing.T) (string, string) {
	t.Helper()
	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		if addr := testDohUrlAddr(dohUrl); addr.Is4() {
			if serverName, ok := DohTlsServerName(addr.String()); ok && testIsTlsHostName(serverName) {
				return dohUrl, serverName
			}
		}
	}
	t.Fatal("no shipped server is dialed under a name")
	return "", ""
}

// One lookup of late-000.example at dohUrl alone, with the tunnel's handshake
// timers (DnsUpgradeSettings.DohTlsTimeout, and the default NamedTlsTimeout),
// over dial, whose connections answers is served on by the function it gets:
// the address, if it was answered, and how long the lookup took. In a synctest
// bubble.
func testDohLateLookup(t *testing.T, dohUrl string, serverName string, dial func(ctx context.Context, serve func(net.Conn)) (net.Conn, error)) (bool, time.Duration) {
	t.Helper()
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"late"}, 1)
	certificate, rootCas := memoryBoundIosDnsPathCertificate(t, []string{dohUrl}, serverName)
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = time.Minute
	settings.TlsTimeout = DefaultUpgradeMuxSettings().Dns.DohTlsTimeout
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{dohUrl},
		TlsConfig:         &tls.Config{RootCAs: rootCas},
	}
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return dial(ctx, func(conn net.Conn) {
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
	result := cache.remoteClient.queryResult(context.Background(), []string{dohUrl}, "A", settings, "late-000.example")
	elapsed := time.Since(startTime)
	_, ok := result.AddrTtls[netip.AddrFrom4([4]byte{203, 0, 113, 0})]
	return ok, elapsed
}

// Root cause: the timers of the handshake started with the dial, before the
// connect, so the connect used up the handshake's time. With the 4s a
// handshake under an operator's name has to the server's hello, which is every
// server we ship, a path whose round trip takes 2s or more never got a DNS
// answer: each connection was closed as its hello arrived. Without a name the
// same happened from 4s. Pinned: a lookup is answered after its three round
// trips, the connect's, the handshake's and the request's, over a round trip
// of 2.5s by a shipped server and of 5s by one without a name.
func TestDohLookupOverASlowRoundTripIsAnsweredAfterThree(t *testing.T) {
	namedUrl, serverName := testDohNamedServer(t)
	synctest.Test(t, func(t *testing.T) {
		for _, c := range []struct {
			label     string
			dohUrl    string
			roundTrip time.Duration
		}{
			{label: "a shipped server", dohUrl: namedUrl, roundTrip: 2500 * time.Millisecond},
			{label: "a server without a name", dohUrl: dnsFailoverServerA, roundTrip: 5 * time.Second},
		} {
			func() {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// a link that is slow and nothing else
				link := newCellularLink(ctx, cellularLinkProfile{
					name:              "slow round trip",
					rtt:               c.roundTrip,
					downBitsPerSecond: 1000 * 1000 * 1000,
					upBitsPerSecond:   1000 * 1000 * 1000,
					mtu:               1380,
					queue:             time.Second,
				}, 1)
				ok, elapsed := testDohLateLookup(t, c.dohUrl, serverName, func(ctx context.Context, serve func(net.Conn)) (net.Conn, error) {
					return link.dialStream(ctx, "doh", serve)
				})
				// what the bytes of the three take at the link's rate
				const airTime = 10 * time.Millisecond
				if !ok {
					t.Errorf("%s over a round trip of %v: no answer in %v", c.label, c.roundTrip, elapsed)
				} else if elapsed < 3*c.roundTrip || 3*c.roundTrip+airTime < elapsed {
					t.Errorf("%s over a round trip of %v: answered after %v, want three round trips", c.label, c.roundTrip, elapsed)
				}
				cancel()
				synctest.Wait()
			}()
		}
	})
}

// Root cause, the same: a connect that waited for a tunnel to come back left
// the handshake no time, so the lookup failed at the moment the tunnel was
// back. Pinned: after a connect of 9s, longer than the handshake's whole
// timer, a server that takes just less than its time to answer the hello, 3s
// of the 4s under a name and 7s of the 8s without one, answers the lookup, on
// that one connection.
func TestDohDialConnectedLateKeepsItsHandshakeTime(t *testing.T) {
	namedUrl, serverName := testDohNamedServer(t)
	const connectTime = 9 * time.Second
	synctest.Test(t, func(t *testing.T) {
		for _, c := range []struct {
			label         string
			dohUrl        string
			handshakeTime time.Duration
		}{
			{label: "a shipped server", dohUrl: namedUrl, handshakeTime: 3 * time.Second},
			{label: "a server without a name", dohUrl: dnsFailoverServerA, handshakeTime: 7 * time.Second},
		} {
			func() {
				dialCount := 0
				ok, elapsed := testDohLateLookup(t, c.dohUrl, serverName, func(ctx context.Context, serve func(net.Conn)) (net.Conn, error) {
					dialCount += 1
					select {
					case <-time.After(connectTime):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					client, server := net.Pipe()
					go func() {
						// the hello waits in the pipe until the server reads it
						time.Sleep(c.handshakeTime)
						serve(server)
					}()
					return client, nil
				})
				if want := connectTime + c.handshakeTime; !ok || elapsed != want {
					t.Errorf("%s: answered %v after %v, want after the %v of its connect and its handshake", c.label, ok, elapsed, want)
				}
				if dialCount != 1 {
					t.Errorf("%s: %d dials, want 1", c.label, dialCount)
				}
			}()
		}
	})
}

// Guard: a server that accepts the connection and never answers the hello
// still ends at the timers, counted from the connect. Under a name the
// connection is given up 4s after it, and the one retry without the name,
// connect included, by 8s after it; without a name at 8s. A connect of 3s
// tells these times from the dial's.
func TestDohDialOfASilentServerEndsAtItsTimersAfterTheConnect(t *testing.T) {
	namedUrl, serverName := testDohNamedServer(t)
	const connectTime = 3 * time.Second
	synctest.Test(t, func(t *testing.T) {
		for _, c := range []struct {
			label  string
			dohUrl string
			// when each connection is given up, from the start of the first dial
			ends []time.Duration
		}{
			{label: "a shipped server", dohUrl: namedUrl, ends: []time.Duration{connectTime + 4*time.Second, connectTime + 8*time.Second}},
			{label: "a server without a name", dohUrl: dnsFailoverServerA, ends: []time.Duration{connectTime + 8*time.Second}},
		} {
			func() {
				var stateLock sync.Mutex
				ends := []time.Duration{}
				startTime := time.Now()
				ok, elapsed := testDohLateLookup(t, c.dohUrl, serverName, func(ctx context.Context, serve func(net.Conn)) (net.Conn, error) {
					select {
					case <-time.After(connectTime):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					client, server := net.Pipe()
					go func() {
						// reads the hello and never answers it
						io.Copy(io.Discard, server)
						server.Close()
						stateLock.Lock()
						defer stateLock.Unlock()
						ends = append(ends, time.Since(startTime))
					}()
					return client, nil
				})
				if want := connectTime + 8*time.Second; ok || elapsed != want {
					t.Errorf("%s: answered %v, ended after %v, want no answer after %v", c.label, ok, elapsed, want)
				}
				stateLock.Lock()
				defer stateLock.Unlock()
				if !slices.Equal(ends, c.ends) {
					t.Errorf("%s: its connections were given up after %v, want %v", c.label, ends, c.ends)
				}
			}()
		}
	})
}

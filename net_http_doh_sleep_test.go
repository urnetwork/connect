package connect

// net_http_doh_sleep_test.go -- the first names a device asks after a sleep, over the
// connections to its DNS servers from before it. The mux and its DoH client are the
// product's; the tunnel under them is the model of ip_mux_upgrade_dns_outage_test.go.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const dohSleepTestRtt = 100 * time.Millisecond

// The connections of a mux's DoH client, which the tunnel can let go of while the device
// sleeps.
type dohSleepTestTunnel struct {
	path *dnsOutagePath

	stateLock  sync.Mutex
	dialCount  int
	generation int
	// how many connections from before the last sleep the device ended, by a reset and
	// otherwise
	resetCount int
	closeCount int
}

// One of its connections. Once the tunnel let go of it, what the device sends on it is
// answered by a reset, a round trip later.
type dohSleepTestConn struct {
	net.Conn
	tunnel     *dohSleepTestTunnel
	generation int
	letGoOnce  sync.Once
	endOnce    sync.Once
}

func (self *dohSleepTestConn) Close() error {
	self.end(false)
	return self.Conn.Close()
}

func (self *dohSleepTestConn) CloseWithReset() error {
	self.end(true)
	return self.Conn.Close()
}

func (self *dohSleepTestConn) end(reset bool) {
	self.endOnce.Do(func() {
		self.tunnel.stateLock.Lock()
		defer self.tunnel.stateLock.Unlock()
		if self.generation == self.tunnel.generation {
			return
		}
		if reset {
			self.tunnel.resetCount += 1
		} else {
			self.tunnel.closeCount += 1
		}
	})
}

func (self *dohSleepTestConn) Write(b []byte) (int, error) {
	if generation, _ := self.tunnel.state(); generation == self.generation {
		return self.Conn.Write(b)
	}
	self.letGoOnce.Do(func() {
		time.AfterFunc(dohSleepTestRtt, func() {
			self.Conn.Close()
		})
	})
	return len(b), nil
}

func (self *dohSleepTestTunnel) state() (generation int, dialCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.generation, self.dialCount
}

func (self *dohSleepTestTunnel) dial(ctx context.Context, network string, address string, serve func(net.Conn)) (net.Conn, error) {
	conn, err := self.path.dialContext(ctx, network, address, serve)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.dialCount += 1
	return &dohSleepTestConn{Conn: conn, tunnel: self, generation: self.generation}, nil
}

// The device slept for d just now, and the tunnel let go of its connections meanwhile
// when forgets is set.
func (self *dohSleepTestTunnel) sleep(cache *DohCache, d time.Duration, forgets bool) {
	synctest.Wait()
	func() {
		cache.lifecycle.stateLock.Lock()
		defer cache.lifecycle.stateLock.Unlock()
		for pathConn := range cache.lifecycle.pathConns {
			testingSleepSince(d, &pathConn.heardTime)
		}
	}()
	if forgets {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.generation += 1
	}
}

// Asks for a name before and after quiet, and wants the address and the HTTPS record of
// the second one within want, over new connections when wantDials is set and only then.
func runDohSleepTest(t *testing.T, quiet func(tunnel *dohSleepTestTunnel, cache *DohCache), want time.Duration, wantDials bool) {
	t.Helper()
	dnsFailoverSynctest(t, func(t *testing.T) {
		tunnel := &dohSleepTestTunnel{path: &dnsOutagePath{connectTime: dohSleepTestRtt}}
		harness := newDnsDialedMux(t, []string{dnsFailoverServerA, dnsFailoverServerB}, tunnel.dial)
		defer harness.close()
		harness.order(dnsFailoverServerA, dnsFailoverServerB)

		harness.send("page-000.example", dnsmessage.TypeA, 0x1401)
		harness.send("page-000.example", dnsTypeHttps, 0x1402)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if _, ok := harness.answeredAfter(0x1401, time.Now()); !ok {
			t.Fatal("premise: the name before the sleep was not answered")
		}
		quiet(tunnel, harness.cache)

		_, dialCount := tunnel.state()
		startTime := time.Now()
		harness.send("page-001.example", dnsmessage.TypeA, 0x1403)
		harness.send("page-001.example", dnsTypeHttps, 0x1404)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		for _, id := range []uint16{0x1403, 0x1404} {
			if took, ok := harness.answeredAfter(id, startTime); !ok || want < took {
				t.Errorf("question %#x after the sleep: answered %v after %v, want at most %v", id, ok, took, want)
			}
		}
		if _, got := tunnel.state(); wantDials != (dialCount < got) {
			t.Errorf("%d new connections after the sleep, want some = %v", got-dialCount, wantDials)
		}
	})
}

// Root cause: the tunnel had let go of the connections to the DNS servers while the
// device slept. The first name after it was asked over them all the same, and waited for
// their end and for the pause before the next try. Pinned: it is asked over a new
// connection at once.
func TestDnsNameAfterALongSleepIsAskedOverANewConnection(t *testing.T) {
	runDohSleepTest(t, func(tunnel *dohSleepTestTunnel, cache *DohCache) {
		tunnel.sleep(cache, 10*time.Minute, true)
	}, dohSleepTestRtt, true)
}

// A connection that the tunnel let go of ends by a reset: nothing else would be
// acknowledged, and the device would keep its socket until its retries run out.
func TestDnsConnectionThatSleptTooLongEndsByAReset(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		tunnel := &dohSleepTestTunnel{path: &dnsOutagePath{connectTime: dohSleepTestRtt}}
		harness := newDnsDialedMux(t, []string{dnsFailoverServerA}, tunnel.dial)
		defer harness.close()
		harness.send("page-000.example", dnsmessage.TypeA, 0x1501)
		time.Sleep(5 * time.Second)
		tunnel.sleep(harness.cache, 10*time.Minute, true)
		harness.send("page-001.example", dnsmessage.TypeA, 0x1502)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		tunnel.stateLock.Lock()
		defer tunnel.stateLock.Unlock()
		if tunnel.resetCount != 1 || tunnel.closeCount != 0 {
			t.Errorf("%d connections from before the sleep ended by a reset and %d otherwise, want 1 and 0", tunnel.resetCount, tunnel.closeCount)
		}
	})
}

// A connection counts as heard from when its dial ends. Without TLS nothing comes in on
// it before the first request, which would find each new one silent and dial on.
func TestDnsNameOverAPlainConnectionTakesOneDial(t *testing.T) {
	const ipVersion = 4
	answerAddr := netip.MustParseAddr("192.0.2.81")
	server := newFamilyHttptestServer(t, ipVersion, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeDohWire(w, r, []netip.Addr{answerAddr}, 60, false)
	}))
	defer server.Close()
	serverAddress := server.Listener.Addr().String()
	var dialCount atomic.Int32
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.DnsResolverSettings = remoteDohResolverSettings(ipVersion, server.URL+"/dns-query")
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if address != serverAddress {
				return nil, &net.AddrError{Err: "unexpected DoH address", Addr: address}
			}
			if 1 < dialCount.Add(1) {
				return nil, errors.New("a second dial")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	cache := NewDohCache(settings)
	defer cache.Close()
	addrs, _ := cache.QueryResult(context.Background(), "A", "plain.example")
	if len(addrs) != 1 || addrs[0] != answerAddr {
		t.Errorf("answered %v, want %s", addrs, answerAddr)
	}
	if count := dialCount.Load(); count != 1 {
		t.Errorf("%d dials, want 1", count)
	}
}

// After a sleep that the tunnel still holds the connection for, and after any quiet time
// awake, the open one is used.
func TestDnsNameAfterAShortSleepKeepsItsConnection(t *testing.T) {
	runDohSleepTest(t, func(tunnel *dohSleepTestTunnel, cache *DohCache) {
		tunnel.sleep(cache, 270*time.Second, false)
	}, 0, false)
}

func TestDnsNameAfterAQuietTimeAwakeKeepsItsConnection(t *testing.T) {
	runDohSleepTest(t, func(tunnel *dohSleepTestTunnel, cache *DohCache) {
		time.Sleep(10 * time.Minute)
	}, 0, false)
}

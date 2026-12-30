package connect

// The connections to DNS servers that stay open while nobody asks
// (dohCacheLifecycle.closeIdleConns). The servers are at documentation
// addresses behind a synthetic dialer, and time is virtual, so every time is
// exact.

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The dialer of a cache, and the servers behind it, which answer after
// answerTime.
type testDohIdleServers struct {
	stateLock  sync.Mutex
	answerTime time.Duration
	// they send an error in place of an answer
	fails bool
	// the addresses of the open connections, and how many were dialed in all
	openAddresses []string
	dialCount     int
}

type testDohIdleConn struct {
	net.Conn
	closeOnce sync.Once
	closed    func()
}

func (self *testDohIdleConn) Close() error {
	self.closeOnce.Do(self.closed)
	return self.Conn.Close()
}

func (self *testDohIdleServers) dial(_ context.Context, _ string, address string) (net.Conn, error) {
	conn, serverConn := net.Pipe()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.openAddresses = append(self.openAddresses, address)
	self.dialCount += 1
	answerTime := self.answerTime
	fails := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.fails
	}
	go func() {
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		for {
			request, err := http.ReadRequest(reader)
			if err != nil {
				return
			}
			time.Sleep(answerTime)
			recorder := httptest.NewRecorder()
			if fails() {
				recorder.WriteHeader(http.StatusInternalServerError)
			} else {
				writeDohWire(recorder, request, []netip.Addr{netip.MustParseAddr("203.0.113.70")}, 300, false)
			}
			response := recorder.Result()
			response.ContentLength = int64(recorder.Body.Len())
			if response.Write(serverConn) != nil {
				return
			}
		}
	}()
	return &testDohIdleConn{Conn: conn, closed: func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		index := slices.Index(self.openAddresses, address)
		self.openAddresses = slices.Delete(self.openAddresses, index, index+1)
	}}, nil
}

func (self *testDohIdleServers) url(server int) string {
	return fmt.Sprintf("http://192.0.2.%d/dns-query", 71+server)
}

// The servers with an open connection, as often as they have one, and the dials
// so far.
func (self *testDohIdleServers) open() ([]int, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	servers := []int{}
	for _, address := range self.openAddresses {
		addrPort := netip.MustParseAddrPort(address)
		servers = append(servers, int(addrPort.Addr().As4()[3])-71)
	}
	slices.Sort(servers)
	return servers, self.dialCount
}

func (self *testDohIdleServers) cache(serverCount int, maxServersPerQuery int) *DohCache {
	dohUrls := []string{}
	for server := range serverCount {
		dohUrls = append(dohUrls, self.url(server))
	}
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.MaxServersPerQuery = maxServersPerQuery
	settings.Http2ReadIdleTimeout = 10 * time.Second
	settings.RequestTimeout = time.Minute
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: dohUrls,
	}
	settings.DialContextSettings = &DialContextSettings{DialContext: self.dial}
	return NewDohCache(settings)
}

func (self *testDohIdleServers) ask(t *testing.T, cache *DohCache, server int) {
	t.Helper()
	if _, _, err := cache.remoteClient.queryWireRawDetailedWithRoute(t.Context(), self.url(server), dnsmessage.TypeA, "idle.example"); err != nil {
		t.Errorf("server %d gave no answer: %v", server, err)
	}
}

func (self *testDohIdleServers) expect(t *testing.T, label string, servers []int, dialCount int) {
	t.Helper()
	synctest.Wait()
	if open, dials := self.open(); !slices.Equal(open, servers) || dials != dialCount {
		t.Fatalf("%s: connections to servers %v are open after %d dials, expected %v after %d", label, open, dials, servers, dialCount)
	}
}

// When nobody asked for the health check's time, only the connections that
// answered last stay, as many as one lookup asks servers at most. A server
// without one is asked over a new one.
func TestDohKeepsTheConnectionsThatAnsweredLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		servers := &testDohIdleServers{}
		cache := servers.cache(5, 2)
		defer cache.Close()
		for server := range 5 {
			servers.ask(t, cache, server)
			time.Sleep(time.Second)
		}
		servers.ask(t, cache, 1)
		servers.expect(t, "asked", []int{0, 1, 2, 3, 4}, 5)
		// server 0's ten seconds end 5 s from now, and server 3's 8 s from now
		time.Sleep(4900 * time.Millisecond)
		servers.expect(t, "before the first one's time", []int{0, 1, 2, 3, 4}, 5)
		time.Sleep(200 * time.Millisecond)
		servers.expect(t, "after the first one's time", []int{1, 2, 3, 4}, 5)
		time.Sleep(3 * time.Second)
		servers.expect(t, "after all of their times", []int{1, 4}, 5)
		time.Sleep(time.Minute)
		servers.expect(t, "a minute later", []int{1, 4}, 5)
		servers.ask(t, cache, 4)
		servers.expect(t, "a server that kept its connection", []int{1, 4}, 5)
		servers.ask(t, cache, 0)
		time.Sleep(time.Millisecond)
		servers.expect(t, "a server that did not, in place of the one that answered before", []int{0, 4}, 6)
	})
}

// A connection that a request waits on stays, however long the answer takes, and
// so does every connection of a cache whose lookups ask all of their servers.
func TestDohKeepsConnectionsInUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		servers := &testDohIdleServers{}
		cache := servers.cache(4, 2)
		defer cache.Close()
		servers.answerTime = 25 * time.Second
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			servers.ask(t, cache, 0)
		}()
		synctest.Wait()
		func() {
			servers.stateLock.Lock()
			defer servers.stateLock.Unlock()
			servers.answerTime = 0
		}()
		for server := 1; server < 4; server += 1 {
			servers.ask(t, cache, server)
			time.Sleep(time.Second)
		}
		time.Sleep(20 * time.Second)
		servers.expect(t, "while the request waits", []int{0, 2, 3}, 4)
		<-answered
		time.Sleep(11 * time.Second)
		servers.expect(t, "after its answer", []int{0, 3}, 4)
	})
	synctest.Test(t, func(t *testing.T) {
		servers := &testDohIdleServers{}
		cache := servers.cache(4, 0)
		defer cache.Close()
		for server := range 4 {
			servers.ask(t, cache, server)
		}
		time.Sleep(time.Minute)
		servers.expect(t, "every server is asked", []int{0, 1, 2, 3}, 4)
	})
}

// A server's error is no answer: its connection does not stay in place of one
// that answered.
func TestDohKeepsNoConnectionForAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		servers := &testDohIdleServers{}
		cache := servers.cache(3, 2)
		defer cache.Close()
		for server := range 3 {
			servers.ask(t, cache, server)
			time.Sleep(time.Second)
		}
		func() {
			servers.stateLock.Lock()
			defer servers.stateLock.Unlock()
			servers.fails = true
		}()
		if _, _, err := cache.remoteClient.queryWireRawDetailedWithRoute(t.Context(), servers.url(0), dnsmessage.TypeA, "idle.example"); err == nil {
			t.Fatal("premise: the server's error passed for an answer")
		}
		servers.expect(t, "after the error", []int{0, 1, 2}, 3)
		time.Sleep(time.Minute)
		servers.expect(t, "a minute later", []int{1, 2}, 3)
	})
}

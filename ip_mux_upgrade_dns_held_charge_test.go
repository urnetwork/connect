package connect

// The charges a held dns question takes from its owner's dns memory target
// (DnsUpgradeSettings.MemoryTarget) beside its DoH requests': the flight's own
// (its pipeline goroutines, contexts and responders) before it starts, and
// each DoH connection's from before its dial until it closes. Root cause: only
// a DoH request's 16 KiB reservation was charged, so a burst held at a tunnel
// start retained about seven times what the target counted
// (TestMemoryBoundIosDnsHeldQueriesFitTheDnsLedger). Each test runs in a
// synctest bubble with synthetic servers and in-memory connections.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A question that finds no room in the dns target for its flight's charge
// starts no flight: it is dropped, as at MaxInflightQueries, and its client's
// retry once the room is back starts one and is answered. The flight's charge
// comes back when it retires, so the target holds only the cached answer's.
func TestDnsFlightTakesItsChargeFromTheDnsTargetBeforeItStarts(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		target := NewMemoryTarget(mib(1))
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
		})
		defer harness.close()
		answer := netip.MustParseAddr("203.0.113.61")
		servers.answer("charged.example", dnsFailoverAnswer{addrs: []netip.Addr{answer}, ttl: 300})
		inflightCount := func() int {
			harness.mux.inflightLock.Lock()
			defer harness.mux.inflightLock.Unlock()
			return len(harness.mux.inflight)
		}

		// another holder leaves the target a byte
		filledByteCount := target.Capacity() - 1
		if !target.TryReserve(filledByteCount) {
			t.Fatal("the target did not take the fill")
		}
		harness.send("charged.example", dnsmessage.TypeA, 0x0601)
		synctest.Wait()
		if n := inflightCount(); n != 0 {
			t.Fatalf("DNS_FLIGHT_STARTED_WITHOUT_ITS_CHARGE: %d flights started with a byte of the dns target free", n)
		}
		if used := target.Used(); used != filledByteCount {
			t.Fatalf("with the question dropped %d bytes of the target are used, want the fill's %d", used, filledByteCount)
		}

		// the room comes back: the client's retry is answered
		target.Release(filledByteCount)
		harness.send("charged.example", dnsmessage.TypeA, 0x0602)
		synctest.Wait()
		reply, ok := harness.reply(0x0602)
		if !ok {
			t.Fatal("the retry was not answered once the dns target had room")
		}
		if parsed := dnsFailoverParse(t, reply.payload); len(parsed.addrs) != 1 || parsed.addrs[0] != answer {
			t.Fatalf("the retry was answered %v, want %s", parsed.addrs, answer)
		}
		if _, ok := harness.reply(0x0601); ok {
			t.Fatal("the dropped question was answered")
		}
		_, cacheByteCount := dohCacheTargetTestCached(harness.cache)
		// the flight's charge is at least 4 KiB, the least its two goroutines'
		// stacks take, and the answer's cache entry and name are far less
		if n, used := inflightCount(), target.Used(); n != 0 || used < cacheByteCount || kib(4) <= used {
			t.Fatalf("after the answer %d flights and %d bytes of the target remain, want none and only the cached answer's %d and its name's", n, used, cacheByteCount)
		}
	})
}

// A connection a DoH cache's http client dials takes its charge from the dns
// target before its dial starts, without waiting, even with the target full:
// the requests it serves were admitted and hold their reservations while
// they wait for it. It holds the charge until it closes, and a dial that
// fails gives it back at once.
func TestDohConnectionHoldsItsChargeFromBeforeItsDialUntilItCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(mib(1))
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.MemoryTarget = target
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:   true,
			RemoteDohUrlsIpv4: []string{dnsFailoverServerA},
		}
		cache := NewDohCache(settings)
		defer cache.Close()

		var dialLock sync.Mutex
		var dialErr error
		// what the target held when each dial started
		dialUsedByteCounts := []ByteCount{}
		serverConns := []net.Conn{}
		defer func() {
			dialLock.Lock()
			defer dialLock.Unlock()
			for _, conn := range serverConns {
				conn.Close()
			}
		}()
		dial := cache.lifecycle.connDialContext(func(ctx context.Context, network string, address string) (net.Conn, error) {
			dialLock.Lock()
			defer dialLock.Unlock()
			dialUsedByteCounts = append(dialUsedByteCounts, target.Used())
			if dialErr != nil {
				return nil, dialErr
			}
			client, server := net.Pipe()
			serverConns = append(serverConns, server)
			return client, nil
		})

		// another holder leaves the target a byte: the dial does not wait
		filledByteCount := target.Capacity() - 1
		if !target.TryReserve(filledByteCount) {
			t.Fatal("the target did not take the fill")
		}
		conn, err := dial(context.Background(), "tcp", "192.0.2.11:443")
		if err != nil {
			t.Fatalf("the dial failed with the target full: %v", err)
		}
		func() {
			dialLock.Lock()
			defer dialLock.Unlock()
			if len(dialUsedByteCounts) != 1 || dialUsedByteCounts[0] <= filledByteCount {
				t.Fatalf("DOH_DIAL_STARTED_WITHOUT_ITS_CHARGE: the dial started with %v bytes of the dns target used, want more than the fill's %d", dialUsedByteCounts, filledByteCount)
			}
		}()
		chargeByteCount := target.Used() - filledByteCount
		if chargeByteCount <= 0 {
			t.Fatal("DOH_CONNECTION_NOT_CHARGED: an open DoH connection holds nothing of the dns target")
		}
		target.Release(filledByteCount)
		if used := target.Used(); used != chargeByteCount {
			t.Fatalf("the open connection holds %d bytes of the dns target, want its charge of %d", used, chargeByteCount)
		}
		conn.Close()
		if used := target.Used(); used != 0 {
			t.Fatalf("a closed DoH connection still holds %d bytes of the dns target", used)
		}

		// a failed dial gives its charge back
		func() {
			dialLock.Lock()
			defer dialLock.Unlock()
			dialErr = errors.New("synthetic dial failure")
		}()
		if conn, err := dial(context.Background(), "tcp", "192.0.2.11:443"); err == nil {
			conn.Close()
			t.Fatal("the failing dial returned a connection")
		}
		if used := target.Used(); used != 0 {
			t.Fatalf("a failed dial holds %d bytes of the dns target", used)
		}
	})
}

// A burst of new names on full caches keeps its concurrency: the cached
// answers, which can be asked for again, give way to the flights and their
// requests. At the iOS packet tunnel's settings, with the tunnel cache and
// another of the owner's caches holding three quarters of the dns target
// between them, MaxInflightQueries questions all start and every request slot
// is taken, and the target is not passed. Without the caches giving way the
// flights would drop questions, and the requests wait, at the quarter the
// caches leave.
func TestDnsBurstOnFullCachesKeepsItsConcurrency(t *testing.T) {
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
			servers.ride(dnsFailoverServerB, dnsFailoverStalledExit)
			servers.stall(dnsFailoverStalledExit)
			target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, memoryBoundIosDnsPathConfigure(target))
			defer harness.close()
			otherSettings := *harness.cache.settings
			other := NewDohCache(&otherSettings)
			defer other.Close()

			// fills a cache with the largest raw answers it keeps until they
			// displace its own
			response := make([]byte, harness.cache.settings.CacheMaxResponseBytes)
			fill := func(cache *DohCache, prefix string) ByteCount {
				cache.stateLock.Lock()
				defer cache.stateLock.Unlock()
				now := time.Now()
				for index := 0; ; index += 1 {
					before := cache.cacheChargeByteCount
					cache.storeLocked(NewDohKey("HTTPS", fmt.Sprintf("%s-%05d.example", prefix, index)), &DohResult{
						Time:       now.Add(time.Duration(index)),
						Response:   response,
						Expiration: now.Add(time.Hour),
					}, now)
					if cache.cacheChargeByteCount <= before {
						return cache.cacheChargeByteCount
					}
				}
			}
			cachedByteCount := fill(harness.cache, "tunnel") + fill(other, "other")
			if cachedByteCount < target.Capacity()*7/10 {
				t.Fatalf("the caches hold %d of the target's %d bytes: they are not full", cachedByteCount, target.Capacity())
			}

			maxFlightCount := harness.mux.settings.Load().Dns.MaxInflightQueries
			for index := range maxFlightCount {
				harness.send(fmt.Sprintf("burst-%02d.example", index), dnsmessage.TypeA, uint16(0x0701+index))
			}
			synctest.Wait()

			flightCount := func() int {
				harness.mux.inflightLock.Lock()
				defer harness.mux.inflightLock.Unlock()
				return len(harness.mux.inflight)
			}()
			if flightCount != maxFlightCount {
				t.Errorf("%d of %d questions started on full caches", flightCount, maxFlightCount)
			}
			httpSem := harness.cache.remoteClient.httpSem
			if requestCount := len(servers.recorded()); requestCount != cap(httpSem) {
				t.Errorf("%d requests reached the servers on full caches, want the %d slots taken", requestCount, cap(httpSem))
			}
			if used := target.Used(); target.Capacity() < used {
				t.Errorf("%d bytes of the target are used, past its %d", used, target.Capacity())
			}
			if _, remaining := dohCacheTargetTestCached(harness.cache); remaining == 0 {
				t.Error("the burst emptied the tunnel cache, more than it lacked")
			}
		})
	})
}

// Questions stalled on their requests leave the requests their quarter of the
// dns target, however many are asked: on a 1-MiB target whose question cap
// alone would let them hold 1.5 MiB, every request slot still reaches a
// server. Without that the questions, which are charged first, would hold
// the room their own requests wait for until their ResolveTimeout.
func TestDnsStalledQuestionsLeaveTheirRequestsRoom(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
		servers.ride(dnsFailoverServerB, dnsFailoverStalledExit)
		servers.stall(dnsFailoverStalledExit)
		target := NewMemoryTarget(mib(1))
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
			settings.Dns.MaxInflightQueries = 96
		})
		defer harness.close()
		for index := range 96 {
			harness.send(fmt.Sprintf("stalled-%02d.example", index), dnsmessage.TypeA, uint16(0x0901+index))
		}
		synctest.Wait()
		slotCount := cap(harness.cache.remoteClient.httpSem)
		if requestCount := len(servers.recorded()); requestCount != slotCount {
			t.Errorf("DNS_QUESTIONS_STARVE_THEIR_REQUESTS: %d requests reached the servers beside the stalled questions, want the %d slots taken", requestCount, slotCount)
		}
		if used := target.Used(); target.Capacity() < used {
			t.Errorf("%d bytes of the target are used, past its %d", used, target.Capacity())
		}
	})
}

// A listener of in-memory connections.
type dnsHeldChargeListener struct {
	conns chan net.Conn
}

func (self *dnsHeldChargeListener) Accept() (net.Conn, error) {
	conn, ok := <-self.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (self *dnsHeldChargeListener) Close() error {
	return nil
}

func (self *dnsHeldChargeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP(dnsFailoverStandInIp), Port: 53}
}

// A TCP/53 connection the mux terminates holds a charge of the dns target
// while it is open, and one that finds no room is refused. Root cause: its
// goroutine and the question it resolves were charged nowhere, as a UDP
// question's flight was not.
func TestDnsTcpConnectionHoldsItsChargeWhileOpen(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		target := NewMemoryTarget(mib(1))
		harness := newDnsFailoverMux(t, newDnsFailoverServers(t), []string{dnsFailoverServerA}, nil, memoryBoundIosDnsPathConfigure(target))
		defer harness.close()
		listener := &dnsHeldChargeListener{conns: make(chan net.Conn)}
		defer close(listener.conns)
		go harness.mux.serveDnsTcp(listener)
		connect := func() net.Conn {
			client, server := net.Pipe()
			listener.conns <- server
			synctest.Wait()
			return client
		}

		open := connect()
		if target.Used() <= 0 {
			t.Fatal("DNS_TCP_CONNECTION_NOT_CHARGED: an open TCP/53 connection holds nothing of the dns target")
		}
		open.Close()
		synctest.Wait()
		if used := target.Used(); used != 0 {
			t.Fatalf("a closed TCP/53 connection still holds %d bytes of the dns target", used)
		}

		filledByteCount := target.Capacity() - 1
		if !target.TryReserve(filledByteCount) {
			t.Fatal("the target did not take the fill")
		}
		refused := connect()
		defer refused.Close()
		if _, err := refused.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("a TCP/53 connection with no room in the dns target was not refused: %v", err)
		}
		if used := target.Used(); used != filledByteCount {
			t.Fatalf("with the connection refused %d bytes of the target are used, want the fill's %d", used, filledByteCount)
		}
		target.Release(filledByteCount)
	})
}

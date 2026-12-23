package connect

// Memory bounds of the dial races under the tun: raceTunDialContext (tun.go)
// and dialAddrsRaceWithResolution (net_dial_race.go), reached through
// dialAddrsRace for literal and caller-resolved addresses and through
// dialDohAddrsRace for names. After a Wi-Fi or cellular switch the phone's
// goroutines grew by 11 to 22 of each of the triple net/http dial,
// raceTunDialContext worker and dialAddrsRaceWithResolution worker: each DoH
// connection the tun's resolver dials is a net/http dial, whose context
// outlives its request, then a tun race of DialRace attempts staggered by
// DialRaceTimeout, then in each attempt an address race staggered by
// DefaultDialFallbackDelay. Neither race joins its workers on return on the
// static path: a worker ends when its dial does, and the race's return cancels
// every dial it started.
//
// These tests count the workers by creation site in a stack scan of the
// test's bubble, and the dials by a gauge in the dial, and show both bounded
// by the race settings whatever the number of races, kicks or resolved
// addresses, and zero once the races have returned. How many races run at
// once is the caller's bound: for the tun's resolver, the DoH transport's
// per-origin dial cap (TestDohCanceledQueriesBoundDetachedDials,
// TestDohDialLimitCoversDetachedTlsHandshakes).

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The creation sites of the races' workers in a goroutine dump: a tun
// attempt, an address dial, and a resolver query of a name's dial.
const (
	memoryBoundDialTunWorkerSite  = "created by github.com/urnetwork/connect.raceTunDialContext"
	memoryBoundDialAddrWorkerSite = "created by github.com/urnetwork/connect.dialAddrsRaceWithResolution"
	memoryBoundDialDohQuerySite   = "created by github.com/urnetwork/connect.dialDohAddrsRace"
)

// A dial stub's in-flight gauge, its most at once, and the connections it
// made.
type memoryBoundDialGauge struct {
	dialing     atomic.Int64
	mostDialing atomic.Int64

	stateLock sync.Mutex
	conns     []*trackedTunDialConn
}

// One dial of an address: blackholed until ctx ends, or, once connect closes,
// connected when the address is IPv4.
func (self *memoryBoundDialGauge) dial(ctx context.Context, addr netip.Addr, connect <-chan struct{}) (net.Conn, error) {
	dialing := self.dialing.Add(1)
	for {
		most := self.mostDialing.Load()
		if dialing <= most || self.mostDialing.CompareAndSwap(most, dialing) {
			break
		}
	}
	defer self.dialing.Add(-1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-connect:
	}
	if !addr.Is4() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	conn := &trackedTunDialConn{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.conns = append(self.conns, conn)
	}()
	return conn, nil
}

// The connections dialed that are still open.
func (self *memoryBoundDialGauge) openConns() []*trackedTunDialConn {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	open := []*trackedTunDialConn{}
	for _, conn := range self.conns {
		if !conn.closed.Load() {
			open = append(open, conn)
		}
	}
	return open
}

// A resolver that answers the pinned names from their pins, as the tun's
// resolver answers its DoH servers' names, with no network.
func newMemoryBoundDialPinnedCache(t *testing.T, hostAddrs map[string][]netip.Addr) *DohCache {
	t.Helper()
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	pins := map[string][]string{}
	for host, addrs := range hostAddrs {
		for _, addr := range addrs {
			pins[host] = append(pins[host], addr.String())
		}
	}
	settings.DnsResolverSettings = &DnsResolverSettings{DohServerHostAddrs: pins}
	cache := NewDohCache(settings)
	t.Cleanup(cache.Close)
	return cache
}

// How a round of memoryBoundDialTunRounds ends.
type memoryBoundDialRoundEnd int

const (
	// the caller's context ends, as a kick cancels a carrier's dial
	memoryBoundDialRoundKick memoryBoundDialRoundEnd = iota
	// the tun's context ends, as an underlay change replaces the stack
	memoryBoundDialRoundUnderlay
	// DialTimeout passes with every address blackholed
	memoryBoundDialRoundDeadline
	// the IPv4 address answers in both attempts of every race
	memoryBoundDialRoundConnect
	memoryBoundDialRoundEndCount
)

// Sixteen tun dials at once, the DoH transport's per-origin cap
// (MaxConcurrentHttpRequests), each a race of the tun's default DialRace
// attempts over an IPv6 and IPv4 address of its server, half as a literal pair
// (dialAddrsRace) and half as a pinned name (dialDohAddrsRace). Every round
// starts all sixteen, waits until each attempt and address is dialing, and
// ends them one of four ways in turn: a kick, an underlay change, the dial
// deadline, or a connection. Over 4 rounds and over 32:
//   - the tun workers dialing never pass races × DialRace, and the address
//     workers and dials never pass races × DialRace × addresses;
//   - once a round's races have returned, no worker, resolver query or dial
//     remains, and the only open connection of a race is the one it returned.
//
// Nothing grows with the number of rounds.
func TestMemoryBoundDialRaceTunWorkersAcrossRepeatedKicks(t *testing.T) {
	for _, roundCount := range []int{4, 32} {
		synctest.Test(t, func(t *testing.T) {
			memoryBoundDialTunRounds(t, roundCount)
		})
	}
}

// Runs roundCount rounds of TestMemoryBoundDialRaceTunWorkersAcrossRepeatedKicks.
func memoryBoundDialTunRounds(t *testing.T, roundCount int) {
	tunSettings := DefaultTunSettings()
	raceCount := DefaultDohSettings().MaxConcurrentHttpRequests
	ipv6 := netip.MustParseAddr("2001:db8::53")
	ipv4 := netip.MustParseAddr("192.0.2.53")
	addrs := []netip.Addr{ipv6, ipv4}
	host := "resolver.example"
	cache := newMemoryBoundDialPinnedCache(t, map[string][]netip.Addr{host: addrs})
	tunWorkerBound := raceCount * tunSettings.DialRace
	addrWorkerBound := tunWorkerBound * len(addrs)

	gauge := &memoryBoundDialGauge{}
	for round := range roundCount {
		end := memoryBoundDialRoundEnd(round % int(memoryBoundDialRoundEndCount))
		phase := fmt.Sprintf("round %d of %d (end %d)", round+1, roundCount, end)
		callerCtx, callerCancel := context.WithCancel(t.Context())
		tunCtx, tunCancel := context.WithCancel(t.Context())
		connect := make(chan struct{})
		type raceResult struct {
			conn net.Conn
			err  error
		}
		results := make(chan raceResult, raceCount)
		for race := range raceCount {
			attemptDial := func(ctx context.Context, network string, address string) (net.Conn, error) {
				dial := func(ctx context.Context, addr netip.Addr) (net.Conn, error) {
					return gauge.dial(ctx, addr, connect)
				}
				if race%2 == 0 {
					return dialAddrsRace(ctx, addrs, DefaultDialFallbackDelay, dial)
				}
				return dialDohAddrsRace(ctx, cache, network, host, tunSettings.DialFirstIpFamily, DefaultDialFallbackDelay, dial)
			}
			go func() {
				conn, err := raceTunDialContext(
					callerCtx,
					tunCtx,
					"tcp",
					net.JoinHostPort(host, "443"),
					tunSettings.DialRace,
					tunSettings.DialRaceTimeout,
					tunSettings.SecondConnectWait,
					tunSettings.DialTimeout,
					attemptDial,
				)
				results <- raceResult{conn: conn, err: err}
			}()
		}

		// past the tun's stagger and the address fallback: every attempt and
		// every address of every race is dialing
		time.Sleep(tunSettings.DialRaceTimeout + DefaultDialFallbackDelay)
		synctest.Wait()
		tunWorkers := memoryBoundBubbleGoroutines(memoryBoundDialTunWorkerSite)
		addrWorkers := memoryBoundBubbleGoroutines(memoryBoundDialAddrWorkerSite)
		dialing := int(gauge.dialing.Load())
		if tunWorkers != tunWorkerBound {
			t.Errorf("%s: %d tun workers for %d races of %d attempts, want %d", phase, tunWorkers, raceCount, tunSettings.DialRace, tunWorkerBound)
		}
		if addrWorkers != addrWorkerBound || dialing != addrWorkerBound {
			t.Errorf("%s: %d address workers and %d dials for %d attempts of %d addresses, want %d", phase, addrWorkers, dialing, tunWorkerBound, len(addrs), addrWorkerBound)
		}

		switch end {
		case memoryBoundDialRoundKick:
			callerCancel()
		case memoryBoundDialRoundUnderlay:
			tunCancel()
		case memoryBoundDialRoundDeadline:
			time.Sleep(tunSettings.DialTimeout)
		case memoryBoundDialRoundConnect:
			close(connect)
		}
		returned := map[*trackedTunDialConn]bool{}
		for range raceCount {
			result := <-results
			if end == memoryBoundDialRoundConnect {
				conn, ok := result.conn.(*trackedTunDialConn)
				if result.err != nil || !ok {
					t.Errorf("%s: a race ended with %v (%T), want its IPv4 connection", phase, result.err, result.conn)
					continue
				}
				returned[conn] = true
			} else if result.conn != nil || result.err == nil {
				t.Errorf("%s: a race ended with a connection, want its end's error", phase)
			}
		}
		synctest.Wait()
		if residue := memoryBoundBubbleGoroutines(memoryBoundDialTunWorkerSite, memoryBoundDialAddrWorkerSite, memoryBoundDialDohQuerySite); residue != 0 {
			t.Errorf("%s: %d race workers remain after every race returned", phase, residue)
		}
		if dialing := gauge.dialing.Load(); dialing != 0 {
			t.Errorf("%s: %d dials remain after every race returned", phase, dialing)
		}
		for _, conn := range gauge.openConns() {
			if !returned[conn] {
				t.Errorf("%s: a losing connection stays open", phase)
			}
			conn.Close()
		}
		callerCancel()
		tunCancel()
	}
	most := int(gauge.mostDialing.Load())
	if addrWorkerBound < most {
		t.Errorf("%d rounds: %d dials at once, want at most %d", roundCount, most, addrWorkerBound)
	}
	t.Logf("%d rounds of %d races: at most %d dials at once (bound %d)", roundCount, raceCount, most, addrWorkerBound)
}

// One tun dial of a name whose answer lists many addresses, none of which
// answers, as a name behind an exit that drops every SYN. The address race
// starts the next address every DefaultDialFallbackDelay and keeps every
// earlier one dialing, so the dials it holds grow with time, not with the
// answer: each attempt holds at most 1 + DialTimeout/DefaultDialFallbackDelay
// dials before the tun's deadline ends it, and the tun dial at most DialRace
// times that. 16 addresses are all dialed by both attempts; 512 and 2048 hold
// the same number of dials, under that bound. Once the deadline ends the
// dial, no worker, query or dial remains.
func TestMemoryBoundDialRaceAddressWorkersFollowTheDialTimeout(t *testing.T) {
	tunSettings := DefaultTunSettings()
	bound := tunSettings.DialRace * (1 + int(tunSettings.DialTimeout/DefaultDialFallbackDelay))
	mostDialing := map[int]int{}
	for _, addrCount := range []int{16, 512, 2048} {
		synctest.Test(t, func(t *testing.T) {
			mostDialing[addrCount] = memoryBoundDialManyAddrs(t, tunSettings, addrCount)
		})
	}
	t.Logf("dials at once by answer size: %v (bound %d)", mostDialing, bound)
	if got, want := mostDialing[16], tunSettings.DialRace*16; got != want {
		t.Errorf("16 addresses: %d dials at once, want every address of every attempt, %d", got, want)
	}
	for _, addrCount := range []int{512, 2048} {
		if bound < mostDialing[addrCount] {
			t.Errorf("%d addresses: %d dials at once, want at most %d", addrCount, mostDialing[addrCount], bound)
		}
	}
	// the deadline and a fallback launch can fall on one instant, so either
	// may come first in each attempt
	if delta := mostDialing[2048] - mostDialing[512]; delta < -tunSettings.DialRace || tunSettings.DialRace < delta {
		t.Errorf("the dials at once grew with the answer: %d for 512 addresses, %d for 2048", mostDialing[512], mostDialing[2048])
	}
}

// Dials a pinned name of addrCount blackholed addresses through the tun's
// race and returns the most dials at once. See
// TestMemoryBoundDialRaceAddressWorkersFollowTheDialTimeout.
func memoryBoundDialManyAddrs(t *testing.T, tunSettings *TunSettings, addrCount int) int {
	// documentation addresses only: three /24s of IPv4, then 2001:db8::/32
	addrs := []netip.Addr{}
	for _, prefix := range []string{"192.0.2.0", "198.51.100.0", "203.0.113.0"} {
		addr := netip.MustParseAddr(prefix)
		for range 254 {
			addr = addr.Next()
			if len(addrs) < addrCount/2 {
				addrs = append(addrs, addr)
			}
		}
	}
	addr := netip.MustParseAddr("2001:db8::")
	for len(addrs) < addrCount {
		addr = addr.Next()
		addrs = append(addrs, addr)
	}
	host := "wide.example"
	cache := newMemoryBoundDialPinnedCache(t, map[string][]netip.Addr{host: addrs})
	gauge := &memoryBoundDialGauge{}
	never := make(chan struct{})
	attemptDial := func(ctx context.Context, network string, address string) (net.Conn, error) {
		return dialDohAddrsRace(ctx, cache, network, host, tunSettings.DialFirstIpFamily, DefaultDialFallbackDelay, func(ctx context.Context, addr netip.Addr) (net.Conn, error) {
			return gauge.dial(ctx, addr, never)
		})
	}
	conn, err := raceTunDialContext(
		t.Context(),
		t.Context(),
		"tcp",
		net.JoinHostPort(host, "443"),
		tunSettings.DialRace,
		tunSettings.DialRaceTimeout,
		tunSettings.SecondConnectWait,
		tunSettings.DialTimeout,
		attemptDial,
	)
	if conn != nil || err == nil {
		t.Errorf("%d addresses: the dial ended with a connection, want the deadline", addrCount)
	}
	synctest.Wait()
	if residue := memoryBoundBubbleGoroutines(memoryBoundDialTunWorkerSite, memoryBoundDialAddrWorkerSite, memoryBoundDialDohQuerySite); residue != 0 {
		t.Errorf("%d addresses: %d race workers remain after the dial returned", addrCount, residue)
	}
	if dialing := gauge.dialing.Load(); dialing != 0 {
		t.Errorf("%d addresses: %d dials remain after the dial returned", addrCount, dialing)
	}
	return int(gauge.mostDialing.Load())
}

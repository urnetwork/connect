package connect

import (
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

func TestIpsInNet(t *testing.T) {
	_, ipNet, err := net.ParseCIDR("192.168.1.0/30")
	AssertEqual(t, err, nil)
	ips := []net.IP{}
	for ip := range IpsInNet(ipNet) {
		ips = append(ips, ip)
	}
	AssertEqual(t, len(ips), 4)
	AssertEqual(t, ips[0].To4(), net.ParseIP("192.168.1.1").To4())
	AssertEqual(t, ips[1].To4(), net.ParseIP("192.168.1.2").To4())
	AssertEqual(t, ips[2].To4(), net.ParseIP("192.168.1.3").To4())
	AssertEqual(t, ips[3].To4(), net.ParseIP("192.168.1.4").To4())
}

func TestAddrsInPrefix(t *testing.T) {
	prefix := netip.MustParsePrefix("192.168.1.0/30")
	addrs := []netip.Addr{}
	for addr := range AddrsInPrefix(prefix) {
		addrs = append(addrs, addr)
	}
	AssertEqual(t, len(addrs), 4)
	AssertEqual(t, addrs[0], netip.MustParseAddr("192.168.1.1"))
	AssertEqual(t, addrs[1], netip.MustParseAddr("192.168.1.2"))
	AssertEqual(t, addrs[2], netip.MustParseAddr("192.168.1.3"))
	AssertEqual(t, addrs[3], netip.MustParseAddr("192.168.1.4"))
}

func TestAddrGenerator(t *testing.T) {
	prefix := netip.MustParsePrefix("169.254.0.0/16")
	g := NewAddrGenerator(prefix)
	t.Cleanup(g.Close)
	addr, ok := g.Next()
	AssertEqual(t, ok, true)
	AssertEqual(t, addr, netip.MustParseAddr("169.254.0.1"))
	addr, ok = g.Next()
	AssertEqual(t, ok, true)
	AssertEqual(t, addr, netip.MustParseAddr("169.254.0.2"))
	addr, ok = g.Next()
	AssertEqual(t, ok, true)
	AssertEqual(t, addr, netip.MustParseAddr("169.254.0.3"))
	addr, ok = g.Next()
	AssertEqual(t, ok, true)
	AssertEqual(t, addr, netip.MustParseAddr("169.254.0.4"))
}

// A generator is a counter with no goroutine of its own: building one, taking
// from it and leaving it unclosed, as the process-wide tun allocators do,
// retains no stack.
func TestAddrGeneratorStartsNoGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewAddrGenerator(netip.MustParsePrefix("192.0.2.0/24"))
		defer g.Close()
		addr, ok := g.Next()
		AssertEqual(t, ok, true)
		AssertEqual(t, addr, netip.MustParseAddr("192.0.2.1"))
		synctest.Wait()
		if count := memoryBoundBubbleGoroutines("connect.(*AddrGenerator).", "connect.NewAddrGenerator"); count != 0 {
			t.Errorf("%d address generator goroutines, want none", count)
		}
	})
}

// A walk counts its prefix's addresses in 64 bits whatever the size of an int:
// the 2^32 of a /96 are zero in 32 bits, and the 2^64 of a /64 are zero in 64.
func TestAddrWalksOfLargePrefixesHaveAddrs(t *testing.T) {
	for _, c := range []struct {
		prefix string
		first  string
		second string
	}{
		{"10.0.0.0/8", "10.0.0.1", "10.0.0.2"},
		{"0.0.0.0/1", "0.0.0.1", "0.0.0.2"},
		{"0.0.0.0/0", "0.0.0.1", "0.0.0.2"},
		{localIpv6AllocatorPrefix.String(), "fd75:726e:6574::1", "fd75:726e:6574::2"},
		{"2001:db8::/65", "2001:db8::1", "2001:db8::2"},
		{"2001:db8::/64", "2001:db8::1", "2001:db8::2"},
		{"2001:db8::/32", "2001:db8::1", "2001:db8::2"},
		{"::/0", "::1", "::2"},
	} {
		want := []netip.Addr{netip.MustParseAddr(c.first), netip.MustParseAddr(c.second)}

		g := NewAddrGenerator(netip.MustParsePrefix(c.prefix))
		generatorAddrs := []netip.Addr{}
		for range want {
			if addr, ok := g.Next(); ok {
				generatorAddrs = append(generatorAddrs, addr)
			}
		}
		g.Close()
		if !slices.Equal(generatorAddrs, want) {
			t.Errorf("generator of %s starts with %v, want %v", c.prefix, generatorAddrs, want)
		}

		_, ipNet, err := net.ParseCIDR(c.prefix)
		AssertEqual(t, err, nil)
		netAddrs := []netip.Addr{}
		for ip := range IpsInNet(ipNet) {
			addr, _ := netip.AddrFromSlice(ip)
			netAddrs = append(netAddrs, addr)
			if len(netAddrs) == len(want) {
				break
			}
		}
		if !slices.Equal(netAddrs, want) {
			t.Errorf("walk of %s starts with %v, want %v", c.prefix, netAddrs, want)
		}
	}
}

// The pool of the tun allocator starts at its first host whatever the size of
// an int.
func TestLocalIpv6AddressAllocatorGivesAddrsOfDefaultPool(t *testing.T) {
	allocator := NewLocalIpv6AddressAllocator(localIpv6AllocatorPrefix, 128)
	for _, want := range []string{"fd75:726e:6574::1", "fd75:726e:6574::2"} {
		addr, ok := allocator.TakeAddr()
		AssertEqual(t, ok, true)
		AssertEqual(t, addr, netip.MustParseAddr(want))
	}
}

// The generator hands out exactly the walk of AddrsInPrefix, in order, then
// reports the prefix exhausted, every time it is asked.
func TestAddrGeneratorFollowsAddrsInPrefixToExhaustion(t *testing.T) {
	prefix := netip.MustParsePrefix("192.0.2.0/30")
	want := slices.Collect(AddrsInPrefix(prefix))
	AssertEqual(t, len(want), 4)
	g := NewAddrGenerator(prefix)
	t.Cleanup(g.Close)
	for _, wantAddr := range want {
		addr, ok := g.Next()
		AssertEqual(t, ok, true)
		AssertEqual(t, addr, wantAddr)
	}
	for range 2 {
		addr, ok := g.Next()
		AssertEqual(t, ok, false)
		AssertEqual(t, addr, netip.Addr{})
	}
}

// Close ends the generator: an unconsumed generator hands out nothing after
// it, and closing again is safe.
func TestAddrGeneratorCloseEndsTheWalk(t *testing.T) {
	g := NewAddrGenerator(netip.MustParsePrefix("192.0.2.0/24"))
	addr, ok := g.Next()
	AssertEqual(t, ok, true)
	AssertEqual(t, addr, netip.MustParseAddr("192.0.2.1"))
	g.Close()
	g.Close()
	addr, ok = g.Next()
	AssertEqual(t, ok, false)
	AssertEqual(t, addr, netip.Addr{})
}

// Concurrent takers each get a distinct address: the walk is shared, not
// repeated per caller.
func TestAddrGeneratorConcurrentTakersGetDistinctAddrs(t *testing.T) {
	const takerCount = 8
	const takeCount = 64
	g := NewAddrGenerator(netip.MustParsePrefix("198.51.100.0/22"))
	t.Cleanup(g.Close)
	var stateLock sync.Mutex
	seen := map[netip.Addr]bool{}
	var takers sync.WaitGroup
	for range takerCount {
		takers.Add(1)
		go func() {
			defer takers.Done()
			for range takeCount {
				addr, ok := g.Next()
				if !ok {
					t.Error("generator exhausted early")
					return
				}
				stateLock.Lock()
				if seen[addr] {
					t.Errorf("address %s handed out twice", addr)
				}
				seen[addr] = true
				stateLock.Unlock()
			}
		}()
	}
	takers.Wait()
	AssertEqual(t, len(seen), takerCount*takeCount)
}

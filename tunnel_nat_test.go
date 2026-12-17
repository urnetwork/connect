package connect

// The tunnel nat's list, its draws and its mapping rules. The per-packet
// transforms are in tunnel_nat_rewrite_test.go.

import (
	"bytes"
	"net/netip"
	"testing"
)

// The list is 8 IPv4 and 8 IPv6 addresses that no pool hands out and no tun
// address takes: not the process pools (169.254.0.0/16 and LocalIpv6Prefix's
// allocator), not TunnelLocalIpv4 for any set of networks, not the fixed tun
// addresses and not the probe sources.
func TestTunnelNatAddressesAreReservedFromEveryPool(t *testing.T) {
	addresses := TunnelNatAddresses()
	ipv4Count, ipv6Count := 0, 0
	listed := map[netip.Addr]bool{}
	for _, addr := range addresses {
		if listed[addr] {
			t.Errorf("%s is listed twice", addr)
		}
		listed[addr] = true
		if !IsTunnelNatAddress(addr) {
			t.Errorf("%s is listed but IsTunnelNatAddress is false", addr)
		}
		if addr.Is4() {
			ipv4Count += 1
		} else {
			ipv6Count += 1
		}
		if netip.MustParsePrefix("169.254.0.0/16").Contains(addr) || LocalIpv6Prefix.Contains(addr) {
			t.Errorf("%s is in a process pool", addr)
		}
	}
	if ipv4Count != 8 || ipv6Count != 8 {
		t.Fatalf("the list holds %d ipv4 and %d ipv6 addresses, want 8 and 8", ipv4Count, ipv6Count)
	}
	for _, addr := range []string{
		"10.0.0.1", "10.0.0.10", "10.0.0.150", "10.0.1.2",
		"fd00:7572:6e65:1::1", "fd00:7572:6e65:1::a", "fd00:7572:6e65::2", "fd00:7572:6e65:2::2",
	} {
		if IsTunnelNatAddress(netip.MustParseAddr(addr)) {
			t.Errorf("%s is not listed but IsTunnelNatAddress is true", addr)
		}
	}

	// TunnelLocalIpv4's addresses, whatever the device's networks
	networkSets := [][]netip.Prefix{
		nil,
		{netip.MustParsePrefix("192.168.1.0/24")},
		{netip.MustParsePrefix("10.0.0.0/24")},
		{netip.MustParsePrefix("172.16.5.0/24")},
		{netip.MustParsePrefix("10.0.0.0/23"), netip.MustParsePrefix("172.16.5.0/24")},
		{netip.MustParsePrefix("10.0.0.0/8")},
	}
	for _, networks := range networkSets {
		if addr := TunnelLocalIpv4(networks); IsTunnelNatAddress(addr) {
			t.Errorf("TunnelLocalIpv4(%v) = %s is listed", networks, addr)
		}
	}
	// the app tun's addresses and the probe sources
	fixed := []netip.Addr{TunnelLocalIpv4(nil), TunnelLocalAddressIpv6}
	for _, ip := range [][]byte{probeSourceIp4, probeSourceIp6} {
		addr, _ := netip.AddrFromSlice(ip)
		fixed = append(fixed, addr.Unmap())
	}
	for _, addr := range fixed {
		if IsTunnelNatAddress(addr) {
			t.Errorf("fixed address %s is listed", addr)
		}
	}

	// and the pools hand none out
	var ipv4Taken, ipv6Taken []netip.Addr
	defer func() {
		for _, addr := range ipv4Taken {
			ReturnLocalIpv4Address(addr)
		}
		for _, addr := range ipv6Taken {
			ReturnLocalIpv6Address(addr)
		}
	}()
	for range 256 {
		if addr, ok := TakeLocalIpv4Address(); ok {
			ipv4Taken = append(ipv4Taken, addr)
			if IsTunnelNatAddress(addr) {
				t.Errorf("the ipv4 pool handed out %s", addr)
			}
		}
		if addr, ok := TakeLocalIpv6Address(); ok {
			ipv6Taken = append(ipv6Taken, addr)
			if IsTunnelNatAddress(addr) {
				t.Errorf("the ipv6 pool handed out %s", addr)
			}
		}
	}
	if len(ipv4Taken) == 0 || len(ipv6Taken) == 0 {
		t.Fatalf("took %d ipv4 and %d ipv6 pool addresses", len(ipv4Taken), len(ipv6Taken))
	}
}

// The family's entries, by the order of the list.
func tunnelNatTestEntries(ipv6 bool) []netip.Addr {
	addresses := TunnelNatAddresses()
	if ipv6 {
		return addresses[8:]
	}
	return addresses[:8]
}

// A remote in the family of local.
func tunnelNatTestRemoteFor(local netip.Addr) netip.Addr {
	if local.Is6() {
		return netip.MustParseAddr("2001:db8::7")
	}
	return netip.MustParseAddr("203.0.113.7")
}

// Opens a UDP flow from local's port to remote's port 53, and returns the
// address and port it left from.
func tunnelNatTestOpen(t *testing.T, tunnelNat *TunnelNat, local netip.Addr, localPort uint16, remote netip.Addr) (netip.Addr, uint16) {
	t.Helper()
	packet := tunnelNatTestPacketWithPorts(t, "udp", local, localPort, remote, 53, nil)
	if !tunnelNat.Egress(packet) {
		t.Fatalf("a flow from %s port %d: egress refused", local, localPort)
	}
	return tunnelNatTestLeftAddr(t, packet), tunnelNatTestSourcePort(t, packet)
}

// Whether a reply from remote's port 53 to entry and port reaches local's
// port.
func tunnelNatTestReplyReaches(t *testing.T, tunnelNat *TunnelNat, remote netip.Addr, entry netip.Addr, port uint16, local netip.Addr, localPort uint16) bool {
	t.Helper()
	reply := tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, nil)
	if !tunnelNat.Return(reply) {
		return false
	}
	return bytes.Equal(reply, tunnelNatTestPacketWithPorts(t, "udp", remote, 53, local, localPort, nil))
}

// Each connection draws its entry fresh and uniformly, whatever its tun: 400
// connections from one tun reach every entry of its family (each is missed
// with probability (7/8)^400, about 1e-23).
func TestTunnelNatPicksReachEveryEntry(t *testing.T) {
	tunnelNat := NewTunnelNat()
	locals := []netip.Addr{
		netip.MustParseAddr("10.0.0.150"),
		netip.MustParseAddr("fd00:7572:6e65::2"),
	}
	if _, err := tunnelNat.Map(locals); err != nil {
		t.Fatal(err)
	}
	picked := map[netip.Addr]int{}
	for i := range 400 {
		for _, local := range locals {
			entry, _ := tunnelNatTestOpen(t, tunnelNat, local, uint16(10000+i), tunnelNatTestRemoteFor(local))
			picked[entry] += 1
		}
	}
	for _, entry := range TunnelNatAddresses() {
		if picked[entry] == 0 {
			t.Errorf("400 connections never reached %s: %v", entry, picked)
		}
	}
}

// No device, client or account id feeds a draw, and the api takes none:
// devices that open the same connection from the same tun address, as every
// app on the same kind of network does, spread over the entries. Each device
// is its own TunnelNat. 32 devices land on 4 or fewer of a family's 8 entries
// with probability about 70*(1/2)^32, 2e-8.
func TestTunnelNatDevicesOfOneAddressSpread(t *testing.T) {
	locals := []netip.Addr{
		netip.MustParseAddr("10.0.0.150"),
		netip.MustParseAddr("fd00:7572:6e65::2"),
	}
	entries := map[bool]map[netip.Addr]bool{false: {}, true: {}}
	for range 32 {
		tunnelNat := NewTunnelNat()
		if _, err := tunnelNat.Map(locals); err != nil {
			t.Fatal(err)
		}
		for _, local := range locals {
			entry, _ := tunnelNatTestOpen(t, tunnelNat, local, tunnelNatTestLocalPort, tunnelNatTestRemoteFor(local))
			entries[local.Is6()][entry] = true
		}
	}
	for ipv6, family := range entries {
		if len(family) < 5 {
			t.Errorf("32 devices took %d entries (ipv6 %t), want 5 or more: %v", len(family), ipv6, family)
		}
	}
}

// Map holds any number of tuns: no tun holds an entry, so none runs out, and
// each tun's connections leave from the list and return to the tun. A listed
// address cannot be mapped, alone or beside another, and a refused Map holds
// nothing. Unmap ends what the tun held: its address and its flows.
func TestTunnelNatMapsAnyNumberOfTuns(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		tunnelNat := NewTunnelNat()
		const tunCount = 64
		type opened struct {
			local netip.Addr
			entry netip.Addr
			port  uint16
		}
		flows := []opened{}
		unmaps := []func(){}
		for i := range tunCount {
			local := netip.AddrFrom4([4]byte{192, 168, 1, byte(101 + i)})
			if ipv6 {
				local = netip.AddrFrom16([16]byte{0xfd, 0x75, 0x72, 0x6e, 0x65, 0x74, 0, 0, 0, 0, 0, 0, 0, 0, 2, byte(1 + i)})
			}
			unmap, err := tunnelNat.Map([]netip.Addr{local})
			if err != nil {
				t.Fatalf("map tun %d, %s: %s", i, local, err)
			}
			unmaps = append(unmaps, unmap)
			entry, port := tunnelNatTestOpen(t, tunnelNat, local, tunnelNatTestLocalPort, tunnelNatTestRemoteFor(local))
			flows = append(flows, opened{local, entry, port})
		}
		for _, flow := range flows {
			if !tunnelNatTestReplyReaches(t, tunnelNat, tunnelNatTestRemoteFor(flow.local), flow.entry, flow.port, flow.local, tunnelNatTestLocalPort) {
				t.Fatalf("ipv6 %t: the reply to %s's flow at %s:%d did not reach it", ipv6, flow.local, flow.entry, flow.port)
			}
		}

		for _, listed := range tunnelNatTestEntries(ipv6) {
			other := netip.MustParseAddr("fd00:7572:6e65::2")
			if ipv6 {
				other = netip.MustParseAddr("10.0.0.150")
			}
			for _, locals := range [][]netip.Addr{{listed}, {other, listed}} {
				if _, err := tunnelNat.Map(locals); err == nil {
					t.Errorf("map of %v, with a listed address, succeeded", locals)
				}
			}
			if tunnelNat.Holds(listed) || tunnelNat.Holds(other) {
				t.Errorf("a refused map of %s left an address held", listed)
			}
		}

		// unmap is idempotent, and ends the tun's address and flows
		unmaps[0]()
		unmaps[0]()
		first := flows[0]
		if tunnelNat.Holds(first.local) {
			t.Fatalf("ipv6 %t: unmapped %s is still held", ipv6, first.local)
		}
		if tunnelNatTestReplyReaches(t, tunnelNat, tunnelNatTestRemoteFor(first.local), first.entry, first.port, first.local, tunnelNatTestLocalPort) {
			t.Fatalf("ipv6 %t: a reply to the flow of an unmapped tun was let through", ipv6)
		}
		packet := tunnelNatTestPacket(t, "udp", first.local, tunnelNatTestRemoteFor(first.local), nil)
		if tunnelNat.Egress(packet) {
			t.Fatalf("ipv6 %t: a packet from unmapped %s left", ipv6, first.local)
		}
		second := flows[1]
		if !tunnelNat.Holds(second.local) || !tunnelNatTestReplyReaches(t, tunnelNat, tunnelNatTestRemoteFor(second.local), second.entry, second.port, second.local, tunnelNatTestLocalPort) {
			t.Fatalf("ipv6 %t: another tun's unmap ended %s's flow", ipv6, second.local)
		}
	}
}

// One local address mapped twice is held until its last holder unmaps,
// whatever the order and however often each unmaps, and its flows with it.
func TestTunnelNatSharedLocalAddressKeepsItsEntry(t *testing.T) {
	tunnelNat := NewTunnelNat()
	local := netip.MustParseAddr("10.0.0.150")
	firstIpv6 := netip.MustParseAddr("fd00:7572:6e65::2")
	unmapFirst, err := tunnelNat.Map([]netip.Addr{local, firstIpv6})
	if err != nil {
		t.Fatal(err)
	}
	remote := tunnelNatTestRemoteFor(local)
	entry, port := tunnelNatTestOpen(t, tunnelNat, local, tunnelNatTestLocalPort, remote)
	unmapSecond, err := tunnelNat.Map([]netip.Addr{local})
	if err != nil {
		t.Fatal(err)
	}
	unmapFirst()
	unmapFirst()
	if !tunnelNat.Holds(local) {
		t.Fatalf("after the first holder unmapped twice, %s is not held", local)
	}
	if !tunnelNatTestReplyReaches(t, tunnelNat, remote, entry, port, local, tunnelNatTestLocalPort) {
		t.Fatalf("after the first holder unmapped, the flow's reply did not reach %s", local)
	}
	if againEntry, again := tunnelNatTestOpen(t, tunnelNat, local, tunnelNatTestLocalPort, remote); againEntry != entry || again != port {
		t.Fatalf("after the first holder unmapped, the flow moved from %s:%d to %s:%d", entry, port, againEntry, again)
	}
	if tunnelNat.Holds(firstIpv6) {
		t.Fatalf("the first holder's ipv6 address is still held")
	}
	unmapSecond()
	if tunnelNat.Holds(local) {
		t.Fatalf("%s is still held after its last holder unmapped", local)
	}
	if tunnelNatTestReplyReaches(t, tunnelNat, remote, entry, port, local, tunnelNatTestLocalPort) {
		t.Fatalf("a reply to the flow of an address no longer held was let through")
	}
}

// Map takes at most one address per family, at least one address, only
// addresses without a zone, and no listed address.
func TestTunnelNatMapRefusesWhatItCannotMap(t *testing.T) {
	tunnelNat := NewTunnelNat()
	refused := [][]netip.Addr{
		nil,
		{netip.MustParseAddr("192.168.1.10"), netip.MustParseAddr("192.168.1.11")},
		{netip.MustParseAddr("fd00:7572:6e65::2"), netip.MustParseAddr("fd75:726e:6574::9")},
		{netip.MustParseAddr("fe80::1%tun0")},
		{{}},
		{netip.MustParseAddr("10.0.0.5")},
		{netip.MustParseAddr("fd00:7572:6e65:1::3")},
		{netip.MustParseAddr("192.168.1.12"), netip.MustParseAddr("fd00:7572:6e65:1::9")},
	}
	for _, locals := range refused {
		if _, err := tunnelNat.Map(locals); err == nil {
			t.Errorf("map %v succeeded", locals)
		}
	}
	for _, locals := range refused {
		for _, local := range locals {
			if tunnelNat.Holds(local) {
				t.Fatalf("refused maps left %s held", local)
			}
		}
	}
	// a v4-mapped v6 address is its v4 address
	if _, err := tunnelNat.Map([]netip.Addr{netip.MustParseAddr("::ffff:192.168.1.10")}); err != nil {
		t.Fatal(err)
	}
	if !tunnelNat.Holds(netip.MustParseAddr("192.168.1.10")) {
		t.Fatalf("a v4-mapped address was not held as ipv4")
	}
}

// A hosted device maps its own tun, which is IPv4 only and takes
// TunnelLocalIpv4(nil), and its WireGuard peer, an address from the server's
// peer pool (which avoids 10.0.0.0/24), beside the device's platform tun
// mapping. Each maps, the tun sharing the platform tun's address, and each
// one's connections leave from the list; the platform tun's address and flows
// outlive the hosted device's unmaps.
func TestTunnelNatMapsHostedDeviceAddresses(t *testing.T) {
	tunnelNat := NewTunnelNat()
	platformTun := []netip.Addr{TunnelLocalIpv4(nil), TunnelLocalAddressIpv6}
	if _, err := tunnelNat.Map(platformTun); err != nil {
		t.Fatalf("platform tun: %s", err)
	}
	remote := tunnelNatTestRemoteFor(platformTun[0])
	platformEntry, platformPort := tunnelNatTestOpen(t, tunnelNat, platformTun[0], tunnelNatTestLocalPort, remote)
	hostedTun := []netip.Addr{TunnelLocalIpv4(nil)}
	unmapTun, err := tunnelNat.Map(hostedTun)
	if err != nil {
		t.Fatalf("hosted tun: %s", err)
	}
	// a peer-pool address, and the proxy's shared WireGuard source
	peer := netip.MustParseAddr("10.73.41.9")
	unmapPeer, err := tunnelNat.Map([]netip.Addr{peer})
	if err != nil {
		t.Fatalf("wireguard peer: %s", err)
	}
	natAddr := TunnelLocalIpv4([]netip.Prefix{netip.PrefixFrom(TunnelLocalIpv4(nil), 24).Masked()})
	unmapNatAddr, err := tunnelNat.Map([]netip.Addr{natAddr})
	if err != nil {
		t.Fatalf("wireguard nat address %s: %s", natAddr, err)
	}
	for _, local := range []netip.Addr{hostedTun[0], peer, natAddr} {
		tunnelNatTestOpen(t, tunnelNat, local, tunnelNatTestLocalPort+1, remote)
	}
	unmapPeer()
	unmapNatAddr()
	unmapTun()
	// the platform tun's mapping holds its address and its flow
	if !tunnelNat.Holds(TunnelLocalIpv4(nil)) || tunnelNat.Holds(peer) || tunnelNat.Holds(natAddr) {
		t.Fatalf("after the hosted device's unmaps, held: platform tun %t, peer %t, nat address %t", tunnelNat.Holds(TunnelLocalIpv4(nil)), tunnelNat.Holds(peer), tunnelNat.Holds(natAddr))
	}
	if !tunnelNatTestReplyReaches(t, tunnelNat, remote, platformEntry, platformPort, platformTun[0], tunnelNatTestLocalPort) {
		t.Fatalf("the platform tun's flow ended with the hosted device's unmaps")
	}
}

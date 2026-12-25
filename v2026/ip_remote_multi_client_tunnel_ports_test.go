package connect

// The tunnel nat's per-flow addresses and ports (tunnel_nat_ports.go) end to
// end: a device's connections to one destination, from one tun's neighbouring
// ports, carried by two providers of its window through a real multi client
// and its tunnel nat.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Connections a device opens one after another to one destination, from
// neighbouring ports, every other one refused by provider a, so that the
// window carries them on both its providers: each provider reads addresses
// drawn from the list, not one address for the tun, and ports drawn from the
// dynamic range, none a neighbour of the port of the connection opened before
// it, whichever provider carries that one. Each provider's SYN-ACK, to the
// address and port it read, reaches the device's port. (The restore of
// ICMP errors is tested in tunnel_nat_ports_test.go, byte for byte and against
// a real socket.)
func TestTunnelNatPortsUnlinkTwoProvidersConnectionsToOneDestination(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		t.Run(fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testTunnelNatPortsUnlinkTwoProviders(t, version)
			})
		})
	}
}

func testTunnelNatPortsUnlinkTwoProviders(t *testing.T, version int) {
	const connectionCount = 8
	paths := make([]*IpPath, connectionCount)
	// a provider reads the flow's port, so a refuses by the ISN
	refused := map[uint32]bool{}
	for i := range paths {
		paths[i] = reraceFlow(version, 0, tunnelNatTestLocalPort+i)
		if i%2 == 1 {
			refused[paths[i].SequenceNumber] = true
		}
	}
	local, ok := netip.AddrFromSlice(paths[0].SourceIp)
	if !ok {
		t.Fatal("bad source")
	}
	local = local.Unmap()
	nat := NewTunnelNat()
	unmap, err := nat.Map([]netip.Addr{local})
	if err != nil {
		t.Fatalf("map the tun: %s", err)
	}
	defer unmap()
	if !nat.Holds(local) {
		t.Fatal("the tun is not held")
	}

	harness := newReraceHarness(t, []reraceExitSpec{
		{name: "a", tier: 0, answer: func(path *IpPath) reraceAnswer {
			if refused[path.SequenceNumber] {
				return reraceSignal
			}
			return reraceAccept
		}},
		{name: "b", tier: 1},
	}, func(settings *MultiClientSettings) {
		settings.TunnelNat = nat
	})
	captures := map[string]*tunnelScrubTestCapture{}
	for _, name := range []string{"a", "b"} {
		capture := &tunnelScrubTestCapture{}
		harness.exit(name).provider.AddReceiveCallback(capture.receive)
		captures[name] = capture
	}

	for _, path := range paths {
		harness.send(tunnelScrubTestPathSegment(path, tcpFlagSyn, path.SequenceNumber, 0, nil, nil, 0, 0))
	}
	harness.sleep(10 * time.Millisecond)

	// a connection's carrier: b when b read its SYN, else a when a took it
	ports := make([]int, connectionCount)
	carriers := make([]string, connectionCount)
	carried := map[string]int{}
	entries := map[netip.Addr]bool{}
	for i, path := range paths {
		var entry netip.Addr
		if source, port, ok := captures["b"].synSource(t, path.SequenceNumber); ok {
			entry, ports[i], carriers[i] = source, port, "b"
		} else if source, port, ok := captures["a"].synSource(t, path.SequenceNumber); ok && !refused[path.SequenceNumber] {
			entry, ports[i], carriers[i] = source, port, "a"
		} else {
			t.Fatalf("no provider carries connection %d", i)
		}
		if !IsTunnelNatAddress(entry) {
			t.Fatalf("connection %d: provider %s read source %s, which is not listed", i, carriers[i], entry)
		}
		entries[entry] = true
		carried[carriers[i]] += 1
	}
	// one address for the tun's connections is one; independent draws give
	// all 8 one address with a probability under 1e-6
	if len(entries) < 2 {
		t.Errorf("the tun's %d connections reached their providers from one address, %v", connectionCount, entries)
	}
	if carried["a"] == 0 || carried["b"] == 0 {
		t.Fatalf("provider a carries %d connections and b %d, want both some", carried["a"], carried["b"])
	}
	neighbours := 0
	for i, port := range ports {
		if port < tunnelNatTestPortFirst {
			t.Errorf("connection %d, from port %d: provider %s read port %d", i, paths[i].SourcePort, carriers[i], port)
		}
		if 0 < i && (port == ports[i-1]+1 || port+1 == ports[i-1]) {
			neighbours += 1
		}
	}
	// ports in sequence make 7 neighbours; random ones make more than one
	// with a probability under 1e-6
	if 1 < neighbours {
		t.Errorf("%d of %d connections opened one after another left from a neighbour of the last one's port: %v", neighbours, connectionCount-1, ports)
	}

	for i, path := range paths {
		synAcks := 0
		for _, delivered := range harness.delivered(path) {
			packet, err := ParseIpPath(delivered.packet)
			if err == nil && packet.Protocol == IpProtocolTcp && packet.Syn && packet.Ack &&
				packet.DestinationIp.Equal(path.SourceIp) && packet.DestinationPort == path.SourcePort {
				synAcks += 1
			}
		}
		if synAcks == 0 {
			t.Errorf("connection %d: no SYN-ACK reached the device's port %d", i, path.SourcePort)
		}
	}
}

// Pings a device sends one after another to one destination, with the
// identifiers its stack gives them one after another, carried in turn by two
// providers, each the one provider of a window of the device: each provider
// reads identifiers drawn at random, few or none the stack's and none a
// neighbour of the identifier of the ping sent before it, whichever provider
// carries that one, from addresses drawn from the list, not one address for
// the tun.
func TestTunnelNatEchoUnlinksTwoProvidersPingsToOneDestination(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		t.Run(fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testTunnelNatEchoUnlinksTwoProviders(t, version)
			})
		})
	}
}

func testTunnelNatEchoUnlinksTwoProviders(t *testing.T, version int) {
	const pingCount = 8
	flow := reraceFlow(version, 0, 0)
	local, ok := netip.AddrFromSlice(flow.SourceIp)
	if !ok {
		t.Fatal("bad source")
	}
	local = local.Unmap()
	destination, _ := netip.AddrFromSlice(flow.DestinationIp)
	destination = destination.Unmap()
	nat := NewTunnelNat()
	unmap, err := nat.Map([]netip.Addr{local})
	if err != nil {
		t.Fatalf("map the tun: %s", err)
	}
	defer unmap()

	// the device's two windows share its nat; pings are off by default
	// (MultiClientSettings.EnableIcmp)
	harnesses := map[string]*reraceHarness{}
	captures := map[string]*tunnelScrubTestCapture{}
	for _, name := range []string{"a", "b"} {
		harness := newReraceHarness(t, []reraceExitSpec{{name: name, tier: 0}}, func(settings *MultiClientSettings) {
			settings.TunnelNat = nat
			settings.EnableIcmp = true
		})
		capture := &tunnelScrubTestCapture{}
		harness.exit(name).provider.AddReceiveCallback(capture.receive)
		harnesses[name] = harness
		captures[name] = capture
	}

	carriers := make([]string, pingCount)
	for i := range pingCount {
		carriers[i] = "a"
		if i%2 == 1 {
			carriers[i] = "b"
		}
		ping := tunnelNatTestPacketWithPorts(t, "icmp echo", local, uint16(tunnelNatTestEchoIdentifier+i), destination, 0, []byte(fmt.Sprintf("ping %d", i)))
		harnesses[carriers[i]].send(ping)
	}
	for _, harness := range harnesses {
		harness.sleep(10 * time.Millisecond)
	}

	identifiers := make([]uint16, pingCount)
	entries := map[netip.Addr]bool{}
	for i := range pingCount {
		found := false
		captures[carriers[i]].mutex.Lock()
		for _, packet := range captures[carriers[i]].packets {
			if bytes.HasSuffix(packet, []byte(fmt.Sprintf("ping %d", i))) {
				identifiers[i] = tunnelNatTestSourcePort(t, packet)
				entries[tunnelNatTestLeftAddr(t, packet)] = true
				found = true
			}
		}
		captures[carriers[i]].mutex.Unlock()
		if !found {
			t.Fatalf("provider %s read no ping %d", carriers[i], i)
		}
	}
	stacks := 0
	neighbours := 0
	for i, identifier := range identifiers {
		if identifier == uint16(tunnelNatTestEchoIdentifier+i) {
			stacks += 1
		}
		if 0 < i && (identifier == identifiers[i-1]+1 || identifier+1 == identifiers[i-1]) {
			neighbours += 1
		}
	}
	// the stack's identifiers make 8 and 7; random ones make more than one
	// with a probability under 1e-8
	if 1 < stacks {
		t.Errorf("%d of %d pings reached their provider with the stack's identifier: %#x", stacks, pingCount, identifiers)
	}
	if 1 < neighbours {
		t.Errorf("%d of %d pings sent one after another reached their providers with a neighbour of the last one's identifier: %#x", neighbours, pingCount-1, identifiers)
	}
	// one address for the tun's pings is one; independent draws give all 8
	// one address with a probability under 1e-6
	if len(entries) < 2 {
		t.Errorf("the tun's %d pings reached their providers from one address, %v", pingCount, entries)
	}
}

// Datagrams larger than one fragment, which the device's stack fragments, cross
// a real multi client and its tunnel nat whole: the provider reads every
// fragment of a datagram from one listed address, the first with a port drawn
// for the flow, all with one identification the fragment gate drew, not the
// stack's, and the flow's datagrams keep its address and port. The provider's
// fragmented reply, to that address and port, reaches the device's address
// and port, delivered fragment by fragment, singly or as a batch.
func TestTunnelNatFragmentsLeaveAndReturnWithTheirFlow(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("ipv%d batch %t", version, batch), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					testTunnelNatFragmentsLeaveAndReturn(t, version, batch)
				})
			})
		}
	}
}

// Splits a datagram at offset into a first and a later fragment with id.
func tunnelNatTestFragments(t *testing.T, packet []byte, offset int, id uint32) (first []byte, later []byte) {
	t.Helper()
	if packet[0]>>4 == 4 {
		return tunnelNatTestIpv4Fragments(t, packet, offset, uint16(id))
	}
	return tunnelNatTestIpv6FragmentsWithId(packet, offset, id)
}

// Where a fragment's share of the upper layer starts, and its offset in it:
// after the IPv4 header, or after the IPv6 base header and the Fragment header
// right after it.
func tunnelNatTestFragmentPayload(packet []byte) (payload []byte, offset int) {
	if packet[0]>>4 == 4 {
		headerSize := int(packet[0]&0x0f) * 4
		return packet[headerSize:], int(binary.BigEndian.Uint16(packet[6:8])&0x1fff) * 8
	}
	return packet[Ipv6HeaderSize+ipv6FragmentHeaderSize:], int(binary.BigEndian.Uint16(packet[Ipv6HeaderSize+2:Ipv6HeaderSize+4]) &^ 7)
}

func testTunnelNatFragmentsLeaveAndReturn(t *testing.T, version int, batch bool) {
	flow := reraceUdpFlow(version, 0, tunnelNatTestLocalPort)
	local, _ := netip.AddrFromSlice(flow.SourceIp)
	local = local.Unmap()
	remote, _ := netip.AddrFromSlice(flow.DestinationIp)
	remote = remote.Unmap()
	nat := NewTunnelNat()
	unmap, err := nat.Map([]netip.Addr{local})
	if err != nil {
		t.Fatalf("map the tun: %s", err)
	}
	defer unmap()
	harness := newReraceHarness(t, []reraceExitSpec{{name: "a", tier: 0}}, func(settings *MultiClientSettings) {
		settings.TunnelNat = nat
	})
	if batch {
		harness.multiClient.SetReceivePacketsCallback(func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packets [][]byte) {
			for _, packet := range packets {
				harness.receive(source, provideMode, ipPath, packet)
			}
		})
	}
	capture := &tunnelScrubTestCapture{}
	harness.exit("a").provider.AddReceiveCallback(capture.receive)

	// two datagrams of one flow, with neighbouring stack identifications,
	// each filled with its own byte
	stackIds := []uint32{0x4321, 0x4322}
	if version == 6 {
		stackIds = []uint32{0x01020304, 0x01020305}
	}
	for i, stackId := range stackIds {
		whole := tunnelNatTestPacketWithPorts(t, "udp", local, tunnelNatTestLocalPort, remote, 53, bytes.Repeat([]byte{byte(0x50 + i)}, 1400))
		first, later := tunnelNatTestFragments(t, whole, 1024, stackId)
		harness.send(first)
		harness.send(later)
	}
	harness.sleep(10 * time.Millisecond)

	type left struct {
		entry netip.Addr
		port  uint16
		count int
	}
	groups := map[uint32]*left{}
	stackIdsKept := 0
	capture.mutex.Lock()
	for _, packet := range capture.packets {
		if !isIpFragmentPacket(packet) {
			continue
		}
		id := tunnelNatTestFragmentId(packet)
		group := groups[id]
		if group == nil {
			group = &left{}
			groups[id] = group
		}
		group.count += 1
		source := tunnelNatTestLeftAddr(t, packet)
		if group.entry.IsValid() && group.entry != source {
			t.Fatalf("one datagram's fragments left from %s and %s", group.entry, source)
		}
		group.entry = source
		payload, offset := tunnelNatTestFragmentPayload(packet)
		if offset == 0 {
			group.port = binary.BigEndian.Uint16(payload[0:2])
		} else if index := int(payload[len(payload)-1]) - 0x50; 0 <= index && index < len(stackIds) && id == stackIds[index] {
			stackIdsKept += 1
		}
	}
	capture.mutex.Unlock()
	if len(groups) != 2 {
		t.Fatalf("the provider read %d datagrams' fragments, want 2: %v", len(groups), groups)
	}
	var entry netip.Addr
	var port uint16
	for id, group := range groups {
		if group.count != 2 || group.port < tunnelNatTestPortFirst {
			t.Fatalf("datagram %#x: the provider read %d fragments, the first from port %d", id, group.count, group.port)
		}
		if entry.IsValid() && (group.entry != entry || group.port != port) {
			t.Fatalf("the flow's datagrams left from %s:%d and %s:%d", entry, port, group.entry, group.port)
		}
		entry, port = group.entry, group.port
	}
	// the gate draws each datagram's identification; both keeping the
	// stack's happens with a probability under 1e-9
	if 1 < stackIdsKept {
		t.Errorf("both datagrams' fragments left with the stack's identification")
	}

	// the provider's fragmented reply to the flow's address and port
	replyPayload := bytes.Repeat([]byte{0x6b}, 1400)
	first, later := tunnelNatTestFragments(t, tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, replyPayload), 1024, 0x7777)
	harness.inject("a", first)
	harness.inject("a", later)
	harness.sleep(10 * time.Millisecond)

	want := tunnelNatTestPacketWithPorts(t, "udp", remote, 53, local, tunnelNatTestLocalPort, replyPayload)
	wantPath, err := ParseIpPath(want)
	if err != nil {
		t.Fatal(err)
	}
	upperOffset := Ipv4HeaderSizeWithoutExtensions
	if version == 6 {
		upperOffset = Ipv6HeaderSize
	}
	upper := make([]byte, len(want)-upperOffset)
	delivered := 0
	harness.mutex.Lock()
	for _, received := range harness.received {
		if !isIpFragmentPacket(received.packet) {
			continue
		}
		path := &IpPath{}
		if version == 4 {
			path.SourceIp = net.IP(received.packet[ipv4SourceOffset : ipv4SourceOffset+4])
			path.DestinationIp = net.IP(received.packet[ipv4DestinationOffset : ipv4DestinationOffset+4])
		} else {
			path.SourceIp = net.IP(received.packet[ipv6SourceOffset : ipv6SourceOffset+16])
			path.DestinationIp = net.IP(received.packet[ipv6DestinationOffset : ipv6DestinationOffset+16])
		}
		if !path.SourceIp.Equal(wantPath.SourceIp) || !path.DestinationIp.Equal(wantPath.DestinationIp) {
			t.Errorf("a fragment reached the device from %s to %s, want %s to %s", path.SourceIp, path.DestinationIp, wantPath.SourceIp, wantPath.DestinationIp)
			continue
		}
		payload, offset := tunnelNatTestFragmentPayload(received.packet)
		copy(upper[offset:], payload)
		delivered += 1
	}
	harness.mutex.Unlock()
	if delivered != 2 {
		t.Fatalf("%d fragments of the reply reached the device, want 2", delivered)
	}
	// the reassembled upper layer: the device's port, and a checksum over the
	// whole datagram that verifies
	if !bytes.Equal(upper, want[upperOffset:]) {
		t.Fatalf("the reply's fragments reassemble to a udp datagram other than the one to the device's port")
	}
}

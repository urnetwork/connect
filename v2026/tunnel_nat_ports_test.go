package connect

// The tunnel nat's per-flow addresses and ports (tunnel_nat_ports.go), as a
// provider and the device's own stack see them. These tests read nothing of
// the nat's insides, so the same file runs against a nat without them.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/urnetwork/connect/v2026/protocol"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	gvisoripv4 "gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	gvisoripv6 "gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
)

// A device's tun address, a remote and a router, in each family.
func tunnelNatPortsTestAddrs(ipv6 bool) (local netip.Addr, remote netip.Addr, router netip.Addr) {
	if ipv6 {
		return netip.MustParseAddr("2001:db8:1::10"), netip.MustParseAddr("2001:db8:2::7"), netip.MustParseAddr("2001:db8::1")
	}
	return netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("198.51.100.1")
}

// A TunnelNat that maps local.
func tunnelNatPortsTestNat(t *testing.T, local netip.Addr) *TunnelNat {
	t.Helper()
	tunnelNat := NewTunnelNat()
	if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
		t.Fatal(err)
	}
	return tunnelNat
}

// Sends a packet of kind from local's port to remote's through the nat, and
// returns the address and port the provider read.
func tunnelNatPortsTestSend(t *testing.T, tunnelNat *TunnelNat, kind string, local netip.Addr, localPort uint16, remote netip.Addr) (netip.Addr, uint16) {
	t.Helper()
	packet := tunnelNatTestPacketWithPorts(t, kind, local, localPort, remote, tunnelNatTestRemotePort(kind), nil)
	if !tunnelNat.Egress(packet) {
		t.Fatalf("%s from %s port %d: egress refused", kind, local, localPort)
	}
	return tunnelNatTestLeftAddr(t, packet), tunnelNatTestSourcePort(t, packet)
}

// An address and a port, or an identifier, that a flow left from.
type tunnelNatTestPair struct {
	addr netip.Addr
	port uint16
}

// How many entries of its family the pairs reached. 64 flows that each draw an
// entry uniformly reach 5 or fewer of the 8 with a probability under 1e-11.
func tunnelNatTestEntryCount(pairs []tunnelNatTestPair) int {
	entries := map[netip.Addr]bool{}
	for _, pair := range pairs {
		entries[pair.addr] = true
	}
	return len(entries)
}

// An ICMP or ICMPv6 error of kind from source to destination quoting quoted, as
// a router builds it: "unreachable" (port unreachable), "too big" (IPv4
// fragmentation needed, IPv6 packet too big, both with a next-hop mtu of 1280)
// or "time exceeded".
func tunnelNatPortsTestIcmpError(t *testing.T, kind string, source netip.Addr, destination netip.Addr, quoted []byte) []byte {
	t.Helper()
	if source.Is4() {
		icmp := &layers.ICMPv4{}
		switch kind {
		case "unreachable":
			icmp.TypeCode = layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodePort)
		case "too big":
			icmp.TypeCode = layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodeFragmentationNeeded)
			// the next-hop mtu is the second half of the rest of the header
			icmp.Seq = 1280
		case "time exceeded":
			icmp.TypeCode = layers.CreateICMPv4TypeCode(layers.ICMPv4TypeTimeExceeded, layers.ICMPv4CodeTTLExceeded)
		default:
			t.Fatalf("unknown error %s", kind)
		}
		return tunnelNatTestSerialize(t,
			&layers.IPv4{
				Version:  4,
				IHL:      5,
				TTL:      64,
				Flags:    layers.IPv4DontFragment,
				Protocol: layers.IPProtocolICMPv4,
				SrcIP:    net.IP(source.AsSlice()),
				DstIP:    net.IP(destination.AsSlice()),
			},
			icmp,
			gopacket.Payload(quoted),
		)
	}
	ip6 := &layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolICMPv6,
		SrcIP:      net.IP(source.AsSlice()),
		DstIP:      net.IP(destination.AsSlice()),
	}
	icmp := &layers.ICMPv6{}
	rest := make([]byte, 4)
	switch kind {
	case "unreachable":
		icmp.TypeCode = layers.CreateICMPv6TypeCode(layers.ICMPv6TypeDestinationUnreachable, layers.ICMPv6CodePortUnreachable)
	case "too big":
		icmp.TypeCode = layers.CreateICMPv6TypeCode(layers.ICMPv6TypePacketTooBig, 0)
		rest = []byte{0, 0, 0x05, 0x00}
	case "time exceeded":
		icmp.TypeCode = layers.CreateICMPv6TypeCode(layers.ICMPv6TypeTimeExceeded, layers.ICMPv6CodeHopLimitExceeded)
	default:
		t.Fatalf("unknown error %s", kind)
	}
	if err := icmp.SetNetworkLayerForChecksum(ip6); err != nil {
		t.Fatal(err)
	}
	return tunnelNatTestSerialize(t, ip6, icmp, gopacket.Payload(append(rest, quoted...)))
}

// The flows a device opens one after another, from one tun's neighbouring
// ports to one destination, leave from addresses drawn at random from the
// list and ports drawn at random from the dynamic range: no two pairs alike,
// most of the list reached, no port a neighbour of the last, and others on a
// device that opens the same flows. A retransmit keeps its flow's address and
// port.
func TestTunnelNatPortsDrawEachFlowAtRandom(t *testing.T) {
	const flowCount = 64
	for _, ipv6 := range []bool{false, true} {
		for _, kind := range []string{"tcp", "udp"} {
			local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
			draw := func() []tunnelNatTestPair {
				tunnelNat := tunnelNatPortsTestNat(t, local)
				pairs := []tunnelNatTestPair{}
				for i := range flowCount {
					localPort := uint16(tunnelNatTestLocalPort + i)
					entry, port := tunnelNatPortsTestSend(t, tunnelNat, kind, local, localPort, remote)
					if againEntry, again := tunnelNatPortsTestSend(t, tunnelNat, kind, local, localPort, remote); againEntry != entry || again != port {
						t.Fatalf("%s (ipv6 %t): a retransmit left from %s:%d, its flow from %s:%d", kind, ipv6, againEntry, again, entry, port)
					}
					pairs = append(pairs, tunnelNatTestPair{entry, port})
				}
				return pairs
			}
			pairs := draw()
			ports := make([]uint16, len(pairs))
			for i, pair := range pairs {
				ports[i] = pair.port
			}
			held := map[tunnelNatTestPair]bool{}
			neighbours := 0
			for i, pair := range pairs {
				port := pair.port
				if port < tunnelNatTestPortFirst {
					t.Fatalf("%s (ipv6 %t): the flow from port %d left from %d, outside the dynamic range", kind, ipv6, tunnelNatTestLocalPort+i, port)
				}
				if held[pair] {
					t.Fatalf("%s (ipv6 %t): two flows to one destination left from %s:%d", kind, ipv6, pair.addr, port)
				}
				held[pair] = true
				if 0 < i && (port == ports[i-1]+1 || port+1 == ports[i-1]) {
					neighbours += 1
				}
			}
			// one address for a tun's flows reaches one entry
			if count := tunnelNatTestEntryCount(pairs); count < 6 {
				t.Errorf("%s (ipv6 %t): %d flows left from %d of the %d listed addresses", kind, ipv6, flowCount, count, tunnelNatAddressCount)
			}
			// ports in sequence make 63 neighbours; random ones make more than
			// two with a probability under 1e-7
			if 2 < neighbours {
				t.Errorf("%s (ipv6 %t): %d of %d flows left from a neighbour of the last one's port", kind, ipv6, neighbours, flowCount-1)
			}
			other := draw()
			same := 0
			for i := range pairs {
				if pairs[i].port == other[i].port {
					same += 1
				}
			}
			if 2 < same {
				t.Errorf("%s (ipv6 %t): another device's same %d flows drew %d of the same ports", kind, ipv6, flowCount, same)
			}
		}
	}
}

// Two tuns of one device send from the same port to one remote: each flow
// leaves from an address and port of its own, and each reply reaches its own
// tun's flow.
func TestTunnelNatPortsNeverShareAPortTowardOneRemote(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		for _, kind := range []string{"tcp", "udp"} {
			local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
			other := local.Next()
			tunnelNat := NewTunnelNat()
			for _, addr := range []netip.Addr{local, other} {
				if _, err := tunnelNat.Map([]netip.Addr{addr}); err != nil {
					t.Fatal(err)
				}
			}
			pairs := map[netip.Addr]tunnelNatTestPair{}
			for _, addr := range []netip.Addr{local, other} {
				entry, port := tunnelNatPortsTestSend(t, tunnelNat, kind, addr, tunnelNatTestLocalPort, remote)
				pairs[addr] = tunnelNatTestPair{entry, port}
			}
			if pairs[local] == pairs[other] {
				t.Fatalf("%s (ipv6 %t): two tuns' flows to %s share %s:%d", kind, ipv6, remote, pairs[local].addr, pairs[local].port)
			}
			for _, addr := range []netip.Addr{local, other} {
				remotePort := tunnelNatTestRemotePort(kind)
				reply := tunnelNatTestPacketWithPorts(t, kind, remote, remotePort, pairs[addr].addr, pairs[addr].port, nil)
				if !tunnelNat.Return(reply) {
					t.Fatalf("%s (ipv6 %t): the reply to %s's flow was refused", kind, ipv6, addr)
				}
				assertTunnelNatPacket(t, reply, tunnelNatTestPacketWithPorts(t, kind, remote, remotePort, addr, tunnelNatTestLocalPort, nil), kind+" reply")
			}
		}
	}
}

// A provider reads the flow's port, not the device's, and a reply to it, and
// each ICMP error about the flow as the provider sent it, comes back to the
// device's port, byte for byte as a stack builds it: port unreachable, path
// mtu (fragmentation needed, packet too big) and time exceeded, whole and as
// much of the packet as a router quotes.
func TestTunnelNatPortsRestoreRepliesAndIcmpErrors(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		for _, kind := range []string{"tcp", "udp"} {
			local, remote, router := tunnelNatPortsTestAddrs(ipv6)
			tunnelNat := tunnelNatPortsTestNat(t, local)
			remotePort := tunnelNatTestRemotePort(kind)
			payload := bytes.Repeat([]byte{0x6b}, 600)
			packet := tunnelNatTestPacketWithPorts(t, kind, local, tunnelNatTestLocalPort, remote, remotePort, payload)
			if !tunnelNat.Egress(packet) {
				t.Fatalf("%s (ipv6 %t): egress refused", kind, ipv6)
			}
			entry := tunnelNatTestLeftAddr(t, packet)
			port := tunnelNatTestSourcePort(t, packet)
			if port < tunnelNatTestPortFirst {
				t.Fatalf("%s (ipv6 %t): the provider read the device's port %d", kind, ipv6, port)
			}

			reply := tunnelNatTestPacketWithPorts(t, kind, remote, remotePort, entry, port, nil)
			if !tunnelNat.Return(reply) {
				t.Fatalf("%s (ipv6 %t): the reply was refused", kind, ipv6)
			}
			assertTunnelNatPacket(t, reply, tunnelNatTestPacketWithPorts(t, kind, remote, remotePort, local, tunnelNatTestLocalPort, nil), kind+" reply")

			sent := tunnelNatTestPacketWithPorts(t, kind, entry, port, remote, remotePort, payload)
			original := tunnelNatTestPacketWithPorts(t, kind, local, tunnelNatTestLocalPort, remote, remotePort, payload)
			// a router quotes what fits: 576 bytes in all over IPv4 (RFC
			// 1812), 1280 over IPv6, and the 8 bytes RFC 792 asks for
			quoteLengths := []int{len(sent), 576 - 28}
			if ipv6 {
				quoteLengths = []int{len(sent), 1280 - 48}
			}
			// the ip header and the 8 bytes: both ports, not a tcp checksum
			headerLength := len(sent) - len(payload) - tunnelNatTestTransportLength(kind)
			quoteLengths = append(quoteLengths, headerLength+8)
			for _, errorKind := range []string{"unreachable", "too big", "time exceeded"} {
				for _, quoteLength := range quoteLengths {
					quoteLength = min(quoteLength, len(sent))
					what := kind + " " + errorKind
					icmpError := tunnelNatPortsTestIcmpError(t, errorKind, router, entry, sent[:quoteLength])
					if !tunnelNat.Return(icmpError) {
						t.Fatalf("%s (ipv6 %t, quote %d): the error was refused", what, ipv6, quoteLength)
					}
					assertTunnelNatPacket(t, icmpError, tunnelNatPortsTestIcmpError(t, errorKind, router, local, original[:quoteLength]), what+" back")
				}
			}
		}
	}
}

// The length of the upper-layer header of kind in these tests' packets.
func tunnelNatTestTransportLength(kind string) int {
	if kind == "tcp" {
		return TcpHeaderSizeWithoutExtensions
	}
	return 8
}

// A reply to an address and port that no live flow holds is dropped untouched,
// and so is an error about one, and an error the device sends about a packet
// to one: none belongs to a flow of the device. A tun's flows end with its
// mapping, so a later mapping of its address starts with none.
func TestTunnelNatPortsDropRepliesNoFlowHolds(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, router := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := NewTunnelNat()
		unmap, err := tunnelNat.Map([]netip.Addr{local})
		if err != nil {
			t.Fatal(err)
		}
		entry, port := tunnelNatPortsTestSend(t, tunnelNat, "udp", local, tunnelNatTestLocalPort, remote)
		unheld := uint16(tunnelNatTestPortFirst)
		if port == unheld {
			unheld += 1
		}
		otherEntry := tunnelNatTestEntries(ipv6)[0]
		if otherEntry == entry {
			otherEntry = tunnelNatTestEntries(ipv6)[1]
		}
		for what, packet := range map[string][]byte{
			"a reply to an unheld port":                       tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, unheld, nil),
			"a reply to the flow's port at another entry":     tunnelNatTestPacketWithPorts(t, "udp", remote, 53, otherEntry, port, nil),
			"an error about the flow's port at another entry": tunnelNatPortsTestIcmpError(t, "unreachable", router, otherEntry, tunnelNatTestPacketWithPorts(t, "udp", otherEntry, port, remote, 53, nil)),
			"a reply from another remote port":                tunnelNatTestPacketWithPorts(t, "udp", remote, 5353, entry, port, nil),
			"an error about an unheld port":                   tunnelNatPortsTestIcmpError(t, "unreachable", router, entry, tunnelNatTestPacketWithPorts(t, "udp", entry, unheld, remote, 53, nil)),
			"the device's error about an unheld port":         tunnelNatPortsTestIcmpError(t, "unreachable", local, remote, tunnelNatTestPacketWithPorts(t, "udp", remote, 53, local, tunnelNatTestLocalPort+1, nil)),
			"a tcp reply to the port of the udp flow":         tunnelNatTestPacketWithPorts(t, "tcp", remote, 53, entry, port, nil),
			"a reply to the flow's port at the device":        tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, tunnelNatTestLocalPort, nil),
		} {
			before := append([]byte{}, packet...)
			transform := tunnelNat.Return
			if what == "the device's error about an unheld port" {
				transform = tunnelNat.Egress
			}
			if transform(packet) {
				t.Errorf("ipv6 %t: %s was let through", ipv6, what)
			}
			assertTunnelNatPacket(t, packet, before, what)
		}

		unmap()
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		reply := tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, nil)
		if tunnelNat.Return(reply) {
			t.Errorf("ipv6 %t: a reply to the port of a flow that ended with its mapping was let through", ipv6)
		}
	}
}

// A path the multi client hands out follows the mapping: a path from the
// device leaves on its flow's entry and port, and a delivered path, from the
// entry, or a received one, to it, comes back on the device's address and
// port. A path of no live flow keeps its port.
func TestTunnelNatPortsPaths(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		entry, port := tunnelNatPortsTestSend(t, tunnelNat, "tcp", local, tunnelNatTestLocalPort, remote)
		if port < tunnelNatTestPortFirst {
			t.Fatalf("ipv6 %t: the flow left from the device's port %d", ipv6, port)
		}
		version := 4
		if ipv6 {
			version = 6
		}
		devicePath := &IpPath{
			Version:         version,
			Protocol:        IpProtocolTcp,
			SourceIp:        net.IP(local.AsSlice()),
			SourcePort:      tunnelNatTestLocalPort,
			DestinationIp:   net.IP(remote.AsSlice()),
			DestinationPort: 443,
		}
		left := tunnelNat.EgressPath(devicePath)
		if !left.SourceIp.Equal(net.IP(entry.AsSlice())) || left.SourcePort != int(port) {
			t.Fatalf("ipv6 %t: egress path %s:%d, want %s:%d", ipv6, left.SourceIp, left.SourcePort, entry, port)
		}
		if devicePath.SourcePort != tunnelNatTestLocalPort {
			t.Fatalf("ipv6 %t: egress path changed its input", ipv6)
		}
		inPlace := *devicePath
		inPlace.SourceIp = append(net.IP{}, devicePath.SourceIp...)
		tunnelNat.egressPathInPlace(&inPlace)
		if !inPlace.SourceIp.Equal(net.IP(entry.AsSlice())) || inPlace.SourcePort != int(port) {
			t.Fatalf("ipv6 %t: egress path in place %s:%d, want %s:%d", ipv6, inPlace.SourceIp, inPlace.SourcePort, entry, port)
		}

		delivered := tunnelNat.ReturnPath(left)
		if !delivered.SourceIp.Equal(net.IP(local.AsSlice())) || delivered.SourcePort != tunnelNatTestLocalPort {
			t.Fatalf("ipv6 %t: delivered path %s:%d, want %s:%d", ipv6, delivered.SourceIp, delivered.SourcePort, local, tunnelNatTestLocalPort)
		}
		received := tunnelNat.ReturnPath(left.Reverse())
		if !received.DestinationIp.Equal(net.IP(local.AsSlice())) || received.DestinationPort != tunnelNatTestLocalPort {
			t.Fatalf("ipv6 %t: received path %s:%d, want %s:%d", ipv6, received.DestinationIp, received.DestinationPort, local, tunnelNatTestLocalPort)
		}

		unknown := *devicePath
		unknown.SourcePort = tunnelNatTestLocalPort + 7
		if left := tunnelNat.EgressPath(&unknown); left != &unknown {
			t.Fatalf("ipv6 %t: a path of no flow left as %s:%d", ipv6, left.SourceIp, left.SourcePort)
		}
	}
}

// A UDP socket in a tun's own stack, behind the nat: the provider reads the
// flow's port, a reply to it reaches the socket, and an ICMP port unreachable
// about the flow, as the provider sent it, fails the socket's next read; a
// TCP connection from the stack opens when the SYN-ACK to its flow's port
// returns.
func TestTunnelNatPortsRepliesAndErrorsReachTheSocket(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		tun, err := CreateTun(ctx, DefaultTunSettings())
		if err != nil {
			t.Fatal(err)
		}
		var local netip.Addr
		for _, addr := range tun.LocalAddresses() {
			if addr.Is6() == ipv6 {
				local = addr
			}
		}
		if !local.IsValid() {
			t.Fatalf("the tun has no address of ipv6 %t", ipv6)
		}
		_, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)

		packets := make(chan []byte, 256)
		go func() {
			for {
				packet, err := tun.Read()
				if err != nil {
					return
				}
				select {
				case packets <- append([]byte{}, packet...):
				default:
				}
			}
		}()
		// the next packet the stack sends to remote's port, through the nat
		next := func(protocol layers.IPProtocol, remotePort uint16) []byte {
			t.Helper()
			timeout := time.After(10 * time.Second)
			for {
				select {
				case packet := <-packets:
					path, err := ParseIpPath(packet)
					if err != nil || path.DestinationPort != int(remotePort) || !path.DestinationIp.Equal(net.IP(remote.AsSlice())) {
						continue
					}
					if !tunnelNat.Egress(packet) {
						t.Fatalf("ipv6 %t: egress refused", ipv6)
					}
					return packet
				case <-timeout:
					t.Fatalf("ipv6 %t: the stack sent nothing to %s port %d", ipv6, remote, remotePort)
				}
			}
		}
		deliver := func(packet []byte, what string) {
			t.Helper()
			if !tunnelNat.Return(packet) {
				t.Fatalf("ipv6 %t: %s was refused", ipv6, what)
			}
			if _, err := tun.Write(packet); err != nil {
				t.Fatal(err)
			}
		}

		networkProtocol := gvisoripv4.ProtocolNumber
		if ipv6 {
			networkProtocol = gvisoripv6.ProtocolNumber
		}
		conn, err := gonet.DialUDP(
			tun.stack,
			&tcpip.FullAddress{NIC: tun.nicId, Addr: tcpip.AddrFromSlice(local.AsSlice()), Port: tunnelNatTestLocalPort},
			&tcpip.FullAddress{Addr: tcpip.AddrFromSlice(remote.AsSlice()), Port: 53},
			networkProtocol,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write([]byte("query")); err != nil {
			t.Fatal(err)
		}
		sent := next(layers.IPProtocolUDP, 53)
		entry := tunnelNatTestLeftAddr(t, sent)
		port := tunnelNatTestSourcePort(t, sent)
		if port == tunnelNatTestLocalPort || port < tunnelNatTestPortFirst {
			t.Fatalf("ipv6 %t: the provider read the socket's port %d", ipv6, port)
		}
		deliver(tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, []byte("answer")), "the reply")
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		buffer := make([]byte, 64)
		n, err := conn.Read(buffer)
		if err != nil || string(buffer[:n]) != "answer" {
			t.Fatalf("ipv6 %t: the socket read %q, %v, want the reply", ipv6, buffer[:n], err)
		}

		if _, err := conn.Write([]byte("again")); err != nil {
			t.Fatal(err)
		}
		sent = next(layers.IPProtocolUDP, 53)
		if againEntry, again := tunnelNatTestLeftAddr(t, sent), tunnelNatTestSourcePort(t, sent); againEntry != entry || again != port {
			t.Fatalf("ipv6 %t: the flow's next datagram left from %s:%d, its first from %s:%d", ipv6, againEntry, again, entry, port)
		}
		deliver(tunnelNatPortsTestIcmpError(t, "unreachable", remote, entry, sent), "the port unreachable")
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Read(buffer); err == nil || errors.Is(err, context.DeadlineExceeded) || tunnelNatPortsTestTimeout(err) {
			t.Fatalf("ipv6 %t: the socket read %v after the port unreachable, want the refusal", ipv6, err)
		}
		conn.Close()

		dialed := make(chan error, 1)
		go func() {
			address := net.JoinHostPort(remote.String(), "443")
			tcpConn, err := tun.DialContext(ctx, "tcp", address)
			if err == nil {
				tcpConn.Close()
			}
			dialed <- err
		}()
		syn := next(layers.IPProtocolTCP, 443)
		synEntry := tunnelNatTestLeftAddr(t, syn)
		synPort := tunnelNatTestSourcePort(t, syn)
		path, err := ParseIpPath(syn)
		if err != nil {
			t.Fatal(err)
		}
		synAck := tunnelNatPortsTestSynAck(t, remote, synEntry, synPort, path.SequenceNumber)
		deliver(synAck, "the SYN-ACK")
		select {
		case err := <-dialed:
			if err != nil {
				t.Fatalf("ipv6 %t: the connection did not open: %v", ipv6, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("ipv6 %t: the connection did not open", ipv6)
		}

		cancel()
		tun.Close()
	}
}

// Whether err is a deadline passing.
func tunnelNatPortsTestTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// A SYN-ACK from remote's port 443 to the entry's port, for a SYN with isn.
func tunnelNatPortsTestSynAck(t *testing.T, remote netip.Addr, entry netip.Addr, port uint16, isn uint32) []byte {
	t.Helper()
	tcp := &layers.TCP{SrcPort: 443, DstPort: layers.TCPPort(port), Seq: 7000, Ack: isn + 1, SYN: true, ACK: true, Window: 65535}
	if remote.Is4() {
		ip4 := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Flags: layers.IPv4DontFragment, Protocol: layers.IPProtocolTCP, SrcIP: net.IP(remote.AsSlice()), DstIP: net.IP(entry.AsSlice())}
		if err := tcp.SetNetworkLayerForChecksum(ip4); err != nil {
			t.Fatal(err)
		}
		return tunnelNatTestSerialize(t, ip4, tcp)
	}
	ip6 := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolTCP, SrcIP: net.IP(remote.AsSlice()), DstIP: net.IP(entry.AsSlice())}
	if err := tcp.SetNetworkLayerForChecksum(ip6); err != nil {
		t.Fatal(err)
	}
	return tunnelNatTestSerialize(t, ip6, tcp)
}

// The identifiers a device's stack gives its pings in these tests: one after
// another, as stacks derive them from a process id or a socket's port.
const tunnelNatTestEchoIdentifier = 0x1234

// Sends a ping from local with identifier to remote through the nat, and
// returns the address and identifier the provider read.
func tunnelNatEchoTestSend(t *testing.T, tunnelNat *TunnelNat, local netip.Addr, identifier uint16, remote netip.Addr) (netip.Addr, uint16) {
	t.Helper()
	packet := tunnelNatTestPacketWithPorts(t, "icmp echo", local, identifier, remote, 0, nil)
	if !tunnelNat.Egress(packet) {
		t.Fatalf("a ping from %s: egress refused", local)
	}
	return tunnelNatTestLeftAddr(t, packet), tunnelNatTestSourcePort(t, packet)
}

// The pings a device sends one after another to one destination, with the
// identifiers its stack gives them one after another, leave from addresses
// and with identifiers drawn at random: no two pairs alike, most of the list
// reached, no identifier a neighbour of the last, few or none the stack's,
// and others on a device that sends the same pings. A ping's next request
// keeps its address and identifier.
func TestTunnelNatEchoDrawsEachPingAtRandom(t *testing.T) {
	const pingCount = 64
	for _, ipv6 := range []bool{false, true} {
		local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		draw := func() []tunnelNatTestPair {
			tunnelNat := tunnelNatPortsTestNat(t, local)
			pairs := []tunnelNatTestPair{}
			for i := range pingCount {
				identifier := uint16(tunnelNatTestEchoIdentifier + i)
				entry, left := tunnelNatEchoTestSend(t, tunnelNat, local, identifier, remote)
				if againEntry, again := tunnelNatEchoTestSend(t, tunnelNat, local, identifier, remote); againEntry != entry || again != left {
					t.Fatalf("ipv6 %t: a ping's next request left from %s with %#x, its first from %s with %#x", ipv6, againEntry, again, entry, left)
				}
				pairs = append(pairs, tunnelNatTestPair{entry, left})
			}
			return pairs
		}
		pairs := draw()
		identifiers := make([]uint16, len(pairs))
		for i, pair := range pairs {
			identifiers[i] = pair.port
		}
		if count := tunnelNatTestEntryCount(pairs); count < 6 {
			t.Errorf("ipv6 %t: %d pings left from %d of the %d listed addresses", ipv6, pingCount, count, tunnelNatAddressCount)
		}
		held := map[tunnelNatTestPair]bool{}
		stacks := 0
		neighbours := 0
		for i, identifier := range identifiers {
			if held[pairs[i]] {
				t.Fatalf("ipv6 %t: two pings to one destination left from %s with %#x", ipv6, pairs[i].addr, identifier)
			}
			held[pairs[i]] = true
			if identifier == uint16(tunnelNatTestEchoIdentifier+i) {
				stacks += 1
			}
			if 0 < i && (identifier == identifiers[i-1]+1 || identifier+1 == identifiers[i-1]) {
				neighbours += 1
			}
		}
		// the stack's identifiers make 64 and 63; random ones make more than
		// two with a probability under 1e-7
		if 2 < stacks {
			t.Errorf("ipv6 %t: %d of %d pings left with the stack's identifier", ipv6, stacks, pingCount)
		}
		if 2 < neighbours {
			t.Errorf("ipv6 %t: %d of %d pings left with a neighbour of the last one's identifier", ipv6, neighbours, pingCount-1)
		}
		other := draw()
		same := 0
		for i := range identifiers {
			if identifiers[i] == other[i].port {
				same += 1
			}
		}
		if 2 < same {
			t.Errorf("ipv6 %t: another device's same %d pings drew %d of the same identifiers", ipv6, pingCount, same)
		}
	}
}

// A provider reads each ping's drawn identifier, not the stack's, and the echo
// reply to it, and each ICMP error about the ping as the provider sent it,
// comes back with the stack's identifier, byte for byte as a stack builds it.
func TestTunnelNatEchoRestoresRepliesAndErrors(t *testing.T) {
	const pingCount = 8
	for _, ipv6 := range []bool{false, true} {
		local, remote, router := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		stacks := 0
		for i := range pingCount {
			identifier := uint16(tunnelNatTestEchoIdentifier + i)
			entry, left := tunnelNatEchoTestSend(t, tunnelNat, local, identifier, remote)
			if left == identifier {
				stacks += 1
			}
			reply := tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, entry, left, nil)
			if !tunnelNat.Return(reply) {
				t.Fatalf("ipv6 %t: the echo reply was refused", ipv6)
			}
			assertTunnelNatPacket(t, reply, tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, local, identifier, nil), "echo reply")

			sent := tunnelNatTestPacketWithPorts(t, "icmp echo", entry, left, remote, 0, nil)
			original := tunnelNatTestPacketWithPorts(t, "icmp echo", local, identifier, remote, 0, nil)
			for _, errorKind := range []string{"unreachable", "too big", "time exceeded"} {
				icmpError := tunnelNatPortsTestIcmpError(t, errorKind, router, entry, sent)
				if !tunnelNat.Return(icmpError) {
					t.Fatalf("ipv6 %t: the %s about a ping was refused", ipv6, errorKind)
				}
				assertTunnelNatPacket(t, icmpError, tunnelNatPortsTestIcmpError(t, errorKind, router, local, original), "echo "+errorKind+" back")
			}

			// the device's own error about a reply to its ping
			icmpError := tunnelNatPortsTestIcmpError(t, "unreachable", local, remote, tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, local, identifier, nil))
			if !tunnelNat.Egress(icmpError) {
				t.Fatalf("ipv6 %t: the device's error about an echo reply was refused", ipv6)
			}
			assertTunnelNatPacket(t, icmpError, tunnelNatPortsTestIcmpError(t, "unreachable", entry, remote, tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, entry, left, nil)), "echo error out")
		}
		// the stack's identifiers make 8; random ones make more than one with
		// a probability under 1e-8
		if 1 < stacks {
			t.Errorf("ipv6 %t: %d of %d pings left with the stack's identifier", ipv6, stacks, pingCount)
		}
	}
}

// Two tuns of one device ping one remote with the same identifier: each ping
// leaves from an address and with an identifier of its own, and each reply
// reaches its own tun.
func TestTunnelNatEchoNeverSharesAnIdentifierTowardOneRemote(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		other := local.Next()
		tunnelNat := NewTunnelNat()
		for _, addr := range []netip.Addr{local, other} {
			if _, err := tunnelNat.Map([]netip.Addr{addr}); err != nil {
				t.Fatal(err)
			}
		}
		pairs := map[netip.Addr]tunnelNatTestPair{}
		for _, addr := range []netip.Addr{local, other} {
			entry, identifier := tunnelNatEchoTestSend(t, tunnelNat, addr, tunnelNatTestEchoIdentifier, remote)
			pairs[addr] = tunnelNatTestPair{entry, identifier}
		}
		if pairs[local] == pairs[other] {
			t.Fatalf("ipv6 %t: two tuns' pings to %s share %s and identifier %#x", ipv6, remote, pairs[local].addr, pairs[local].port)
		}
		for _, addr := range []netip.Addr{local, other} {
			reply := tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, pairs[addr].addr, pairs[addr].port, nil)
			if !tunnelNat.Return(reply) {
				t.Fatalf("ipv6 %t: the reply to %s's ping was refused", ipv6, addr)
			}
			assertTunnelNatPacket(t, reply, tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, addr, tunnelNatTestEchoIdentifier, nil), "echo reply")
		}
	}
}

// An echo reply with an identifier no live ping holds is dropped untouched, as
// is an error about one, and an echo request to an entry: nothing pings a
// device through its tunnel.
func TestTunnelNatEchoDropsWhatNoPingHolds(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, router := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		entry, left := tunnelNatEchoTestSend(t, tunnelNat, local, tunnelNatTestEchoIdentifier, remote)
		unheld := left + 1
		if unheld == 0 {
			unheld = 1
		}
		otherEntry := tunnelNatTestEntries(ipv6)[0]
		if otherEntry == entry {
			otherEntry = tunnelNatTestEntries(ipv6)[1]
		}
		for what, packet := range map[string][]byte{
			"a reply at another entry":                tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, otherEntry, left, nil),
			"a reply with an unheld identifier":       tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, entry, unheld, nil),
			"a reply with the stack's identifier":     tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, entry, tunnelNatTestEchoIdentifier, nil),
			"a reply from another remote":             tunnelNatTestPacketWithPorts(t, "icmp echo reply", router, 0, entry, left, nil),
			"an error about an unheld identifier":     tunnelNatPortsTestIcmpError(t, "time exceeded", router, entry, tunnelNatTestPacketWithPorts(t, "icmp echo", entry, unheld, remote, 0, nil)),
			"an echo request to the entry":            tunnelNatTestPacketWithPorts(t, "icmp echo", remote, left, entry, 0, nil),
			"an echo request with the ping's details": tunnelNatTestPacketWithPorts(t, "icmp echo", remote, tunnelNatTestEchoIdentifier, entry, 0, nil),
		} {
			if what == "a reply with the stack's identifier" && left == tunnelNatTestEchoIdentifier {
				continue
			}
			before := append([]byte{}, packet...)
			if tunnelNat.Return(packet) {
				t.Errorf("ipv6 %t: %s was let through", ipv6, what)
			}
			assertTunnelNatPacket(t, packet, before, what)
		}
	}
}

// A ping's path follows the mapping: a path from the device leaves on the
// ping's entry and identifier, and a delivered one comes back on the device's
// address and identifier.
func TestTunnelNatEchoPaths(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		// a drawn identifier is the stack's one time in 65535; two pings in a
		// row that both keep the stack's are the stack's identifiers
		var identifier uint16
		var entry netip.Addr
		var left uint16
		for i := range 2 {
			identifier = uint16(tunnelNatTestEchoIdentifier + i)
			if entry, left = tunnelNatEchoTestSend(t, tunnelNat, local, identifier, remote); left != identifier {
				break
			}
		}
		if left == identifier {
			t.Fatalf("ipv6 %t: the provider read the stack's identifiers", ipv6)
		}
		version := 4
		if ipv6 {
			version = 6
		}
		devicePath := &IpPath{
			Version:       version,
			Protocol:      IpProtocolIcmp,
			SourceIp:      net.IP(local.AsSlice()),
			SourcePort:    int(identifier),
			DestinationIp: net.IP(remote.AsSlice()),
		}
		mapped := tunnelNat.EgressPath(devicePath)
		if !mapped.SourceIp.Equal(net.IP(entry.AsSlice())) || mapped.SourcePort != int(left) {
			t.Fatalf("ipv6 %t: egress path %s:%#x, want %s:%#x", ipv6, mapped.SourceIp, mapped.SourcePort, entry, left)
		}
		delivered := tunnelNat.ReturnPath(mapped)
		if !delivered.SourceIp.Equal(net.IP(local.AsSlice())) || delivered.SourcePort != int(identifier) {
			t.Fatalf("ipv6 %t: delivered path %s:%#x, want %s:%#x", ipv6, delivered.SourceIp, delivered.SourcePort, local, identifier)
		}
	}
}

// A TCP segment the nat holds no connection for, from a mapped address, is
// dropped untouched: a connection opens only on a SYN, and never moves to a
// new port mid-flow or leaves from its own.
func TestTunnelNatPortsDropSegmentsOfConnectionsItDoesNotHold(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		for _, flags := range []bool{false, true} {
			tcp := &layers.TCP{SrcPort: tunnelNatTestLocalPort, DstPort: 443, Seq: 5000, Ack: 1, ACK: true, PSH: flags, Window: 4096}
			var packet []byte
			if ipv6 {
				ip6 := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolTCP, SrcIP: net.IP(local.AsSlice()), DstIP: net.IP(remote.AsSlice())}
				if err := tcp.SetNetworkLayerForChecksum(ip6); err != nil {
					t.Fatal(err)
				}
				packet = tunnelNatTestSerialize(t, ip6, tcp, gopacket.Payload([]byte("mid-flow")))
			} else {
				ip4 := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Flags: layers.IPv4DontFragment, Protocol: layers.IPProtocolTCP, SrcIP: net.IP(local.AsSlice()), DstIP: net.IP(remote.AsSlice())}
				if err := tcp.SetNetworkLayerForChecksum(ip4); err != nil {
					t.Fatal(err)
				}
				packet = tunnelNatTestSerialize(t, ip4, tcp, gopacket.Payload([]byte("mid-flow")))
			}
			before := append([]byte{}, packet...)
			if tunnelNat.Egress(packet) {
				t.Errorf("ipv6 %t: a segment of a connection the nat does not hold left", ipv6)
			}
			assertTunnelNatPacket(t, packet, before, "mid-flow segment")
		}
	}
}

// A socket that talks to two remotes has two flows, each with an address and a
// port of its own, so two providers that carry one each read unrelated ones.
func TestTunnelNatPortsGiveASocketOnePortPerRemote(t *testing.T) {
	const socketCount = 16
	for _, ipv6 := range []bool{false, true} {
		local, remote, other := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		samePorts := 0
		sameEntries := 0
		for i := range socketCount {
			port := uint16(tunnelNatTestLocalPort + i)
			firstEntry, first := tunnelNatPortsTestSend(t, tunnelNat, "udp", local, port, remote)
			secondEntry, second := tunnelNatPortsTestSend(t, tunnelNat, "udp", local, port, other)
			if first == second {
				samePorts += 1
			}
			if firstEntry == secondEntry {
				sameEntries += 1
			}
		}
		// one port per socket makes 16; independent draws make more than one
		// with a probability under 1e-6
		if 1 < samePorts {
			t.Errorf("ipv6 %t: %d of %d sockets showed one port to both remotes", ipv6, samePorts, socketCount)
		}
		// one address per socket makes 16; independent draws, each alike with
		// a probability of 1/8, make 12 or more with a probability under 1e-7
		if 12 <= sameEntries {
			t.Errorf("ipv6 %t: %d of %d sockets showed one address to both remotes", ipv6, sameEntries, socketCount)
		}
	}
}

// A packet group, built as the multi client builds one from a batch, leaves
// through the nat with every path on its flow's entry and port: the members,
// whose addresses alias their packets but whose ports are their own, and the
// canonical path. The multi client keys the flow by these paths, and the
// provider replies to the flow's port.
func TestTunnelNatEgressGroupGivesEveryPathItsFlowsPort(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		multi := &RemoteUserNatMultiClient{settings: &MultiClientSettings{TunnelNat: tunnelNat}}
		for _, kind := range []string{"tcp", "udp", "icmp echo"} {
			groups := []*ipPacketGroup{}
			groupsByKey := map[ipPacketFlowKey]*ipPacketGroup{}
			for i := range 3 {
				packet := tunnelNatTestPacketWithPorts(t, kind, local, tunnelNatTestLocalPort, remote, tunnelNatTestRemotePort(kind), []byte(fmt.Sprintf("member %d", i)))
				ipPath := &IpPath{}
				payload, err := parseIpPathWithPayloadBorrowed(packet, ipPath)
				if err != nil {
					t.Fatal(err)
				}
				if !appendIpPacketGroup(&groups, groupsByKey, ipPath, payload, packet) {
					t.Fatalf("%s: packet %d did not group", kind, i)
				}
			}
			if len(groups) != 1 {
				t.Fatalf("%s: %d groups, want one", kind, len(groups))
			}
			group := groups[0]
			if !multi.tunnelNatEgressGroup(TransferPath{}, protocol.ProvideMode_Network, group) {
				t.Fatalf("%s (ipv6 %t): the group was refused", kind, ipv6)
			}
			entry := tunnelNatTestLeftAddr(t, group.packets[0])
			port := int(tunnelNatTestSourcePort(t, group.packets[0]))
			if port == tunnelNatTestLocalPort {
				t.Fatalf("%s (ipv6 %t): the group left from the device's port", kind, ipv6)
			}
			paths := append([]IpPath{*group.ipPath}, group.ipPaths...)
			for i, path := range paths {
				if !path.SourceIp.Equal(net.IP(entry.AsSlice())) || path.SourcePort != port {
					t.Errorf("%s (ipv6 %t): path %d is on %s:%d, want the flow's %s:%d", kind, ipv6, i, path.SourceIp, path.SourcePort, entry, port)
				}
			}
		}
	}
}

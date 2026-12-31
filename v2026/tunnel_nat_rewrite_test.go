package connect

// The tunnel nat's per-packet transforms. Every expected packet is built by
// gopacket for the addresses the transform should leave, so a byte-for-byte
// match means every checksum, the IPv4 header's, the transport's and those in
// an ICMP error's quote, equals its full recomputation, independent of the
// incremental arithmetic in ip_nat_rewrite.go and ip_nat_rewrite_ipv6.go.
// The packets carry nothing the device scrub (ip_tunnel_scrub.go) changes:
// unfragmented IPv4 datagrams set DF with a zero id, TCP carries no
// timestamps, and IPv6 has no flow label. A TCP or UDP flow leaves from the
// address and port the nat drew for it, and a ping from the address and with
// the identifier it drew (tunnel_nat_ports.go), read from the packet that
// left, and their replies come back to them.

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
)

// The transports each entry is checked with.
var tunnelNatTestKinds = []string{"tcp", "udp", "icmp echo"}

// The device's port in these tests.
const tunnelNatTestLocalPort = 40000

// The first port of the dynamic range (RFC 6335 section 6), which the nat
// draws each flow's port from.
const tunnelNatTestPortFirst = 49152

// The remote's port of a flow of kind.
func tunnelNatTestRemotePort(kind string) uint16 {
	if kind == "udp" {
		return 53
	}
	return 443
}

// A packet of kind from source to destination, as a stack builds it, from the
// device's port to the remote's.
func tunnelNatTestPacket(t *testing.T, kind string, source netip.Addr, destination netip.Addr, payload []byte) []byte {
	t.Helper()
	return tunnelNatTestPacketWithPorts(t, kind, source, tunnelNatTestLocalPort, destination, tunnelNatTestRemotePort(kind), payload)
}

// The source port of a TCP or UDP packet, or the identifier of an echo
// message, as gopacket reads it.
func tunnelNatTestSourcePort(t *testing.T, packet []byte) uint16 {
	t.Helper()
	first := layers.LayerTypeIPv4
	if packet[0]>>4 == 6 {
		first = layers.LayerTypeIPv6
	}
	decoded := gopacket.NewPacket(packet, first, gopacket.Default)
	if tcp, ok := decoded.Layer(layers.LayerTypeTCP).(*layers.TCP); ok {
		return uint16(tcp.SrcPort)
	}
	if udp, ok := decoded.Layer(layers.LayerTypeUDP).(*layers.UDP); ok {
		return uint16(udp.SrcPort)
	}
	if icmp, ok := decoded.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4); ok {
		return icmp.Id
	}
	if echo, ok := decoded.Layer(layers.LayerTypeICMPv6Echo).(*layers.ICMPv6Echo); ok {
		return echo.Identifier
	}
	t.Fatal("no tcp, udp or echo header")
	return 0
}

// The source of a packet that left the nat, which must be a listed address.
func tunnelNatTestLeftAddr(t *testing.T, packet []byte) netip.Addr {
	t.Helper()
	var source netip.Addr
	switch packet[0] >> 4 {
	case 4:
		source = netip.AddrFrom4([4]byte(packet[ipv4SourceOffset : ipv4SourceOffset+4]))
	case 6:
		source = netip.AddrFrom16([16]byte(packet[ipv6SourceOffset : ipv6SourceOffset+16]))
	}
	if !IsTunnelNatAddress(source) {
		t.Fatalf("a packet left from %s, which is not listed", source)
	}
	return source
}

// The kind of a reply to a packet of kind.
func tunnelNatTestReplyKind(kind string) string {
	if kind == "icmp echo" {
		return "icmp echo reply"
	}
	return kind
}

// The port a packet of kind left from: the port the nat drew for its flow, in
// the dynamic range, or for an icmp echo the identifier it drew.
func tunnelNatTestLeftPort(t *testing.T, kind string, packet []byte) uint16 {
	t.Helper()
	if kind == "icmp echo" {
		return tunnelNatTestSourcePort(t, packet)
	}
	port := tunnelNatTestSourcePort(t, packet)
	if port < tunnelNatTestPortFirst {
		t.Fatalf("%s left from port %d, outside the dynamic range", kind, port)
	}
	return port
}

// A packet of kind from source's port to destination's, as a stack builds it.
// An icmp echo request carries source's port as its identifier, and an icmp
// echo reply destination's.
func tunnelNatTestPacketWithPorts(t *testing.T, kind string, source netip.Addr, sourcePort uint16, destination netip.Addr, destinationPort uint16, payload []byte) []byte {
	t.Helper()
	var ip4 *layers.IPv4
	var ip6 *layers.IPv6
	var network gopacket.NetworkLayer
	var serializable []gopacket.SerializableLayer
	if source.Is4() {
		ip4 = &layers.IPv4{
			Version: 4,
			IHL:     5,
			TTL:     64,
			Flags:   layers.IPv4DontFragment,
			SrcIP:   net.IP(source.AsSlice()),
			DstIP:   net.IP(destination.AsSlice()),
		}
		network = ip4
		serializable = append(serializable, ip4)
	} else {
		ip6 = &layers.IPv6{
			Version:  6,
			HopLimit: 64,
			SrcIP:    net.IP(source.AsSlice()),
			DstIP:    net.IP(destination.AsSlice()),
		}
		network = ip6
		serializable = append(serializable, ip6)
	}
	setProtocol := func(protocol layers.IPProtocol) {
		if ip4 != nil {
			ip4.Protocol = protocol
		} else {
			ip6.NextHeader = protocol
		}
	}
	switch kind {
	case "tcp":
		setProtocol(layers.IPProtocolTCP)
		// a SYN, which opens its flow (tunnel_nat_ports.go)
		tcp := &layers.TCP{SrcPort: layers.TCPPort(sourcePort), DstPort: layers.TCPPort(destinationPort), Seq: 1000, SYN: true, Window: 4096}
		if err := tcp.SetNetworkLayerForChecksum(network); err != nil {
			t.Fatal(err)
		}
		serializable = append(serializable, tcp)
	case "udp":
		setProtocol(layers.IPProtocolUDP)
		udp := &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}
		if err := udp.SetNetworkLayerForChecksum(network); err != nil {
			t.Fatal(err)
		}
		serializable = append(serializable, udp)
	case "icmp echo", "icmp echo reply":
		identifier, v4Type, v6Type := sourcePort, uint8(layers.ICMPv4TypeEchoRequest), uint8(layers.ICMPv6TypeEchoRequest)
		if kind == "icmp echo reply" {
			identifier, v4Type, v6Type = destinationPort, layers.ICMPv4TypeEchoReply, layers.ICMPv6TypeEchoReply
		}
		if ip4 != nil {
			setProtocol(layers.IPProtocolICMPv4)
			serializable = append(serializable, &layers.ICMPv4{
				TypeCode: layers.CreateICMPv4TypeCode(v4Type, 0),
				Id:       identifier,
				Seq:      1,
			})
		} else {
			setProtocol(layers.IPProtocolICMPv6)
			icmp := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(v6Type, 0)}
			if err := icmp.SetNetworkLayerForChecksum(network); err != nil {
				t.Fatal(err)
			}
			serializable = append(serializable, icmp, &layers.ICMPv6Echo{Identifier: identifier, SeqNumber: 1})
		}
	default:
		t.Fatalf("unknown kind %s", kind)
	}
	if payload == nil {
		payload = []byte("tunnel nat " + kind)
	}
	serializable = append(serializable, gopacket.Payload(payload))
	return tunnelNatTestSerialize(t, serializable...)
}

// An ICMP destination unreachable from source to destination quoting quoted,
// as a router builds it.
func tunnelNatTestIcmpError(t *testing.T, source netip.Addr, destination netip.Addr, quoted []byte) []byte {
	t.Helper()
	if source.Is4() {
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
			&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodePort)},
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
	icmp := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeDestinationUnreachable, layers.ICMPv6CodePortUnreachable)}
	if err := icmp.SetNetworkLayerForChecksum(ip6); err != nil {
		t.Fatal(err)
	}
	// the 4 unused bytes, then the quote
	return tunnelNatTestSerialize(t, ip6, icmp, gopacket.Payload(append(make([]byte, 4), quoted...)))
}

func tunnelNatTestSerialize(t *testing.T, serializable ...gopacket.SerializableLayer) []byte {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if err := gopacket.SerializeLayers(buffer, options, serializable...); err != nil {
		t.Fatal(err)
	}
	return append([]byte{}, buffer.Bytes()...)
}

// Inserts an IPv6 extension header after the base header. The upper-layer
// checksum is unchanged: its pseudo-header carries the upper-layer length,
// not the payload length.
func tunnelNatTestWithIpv6Header(packet []byte, headerType byte, header []byte) []byte {
	out := make([]byte, 0, len(packet)+len(header))
	out = append(out, packet[:Ipv6HeaderSize]...)
	out = append(out, header...)
	out = append(out, packet[Ipv6HeaderSize:]...)
	out[Ipv6HeaderSize] = packet[6]
	out[6] = headerType
	binary.BigEndian.PutUint16(out[4:6], uint16(len(out)-Ipv6HeaderSize))
	return out
}

// An 8 byte destination options header holding one PadN option.
func tunnelNatTestDestinationOptions() []byte {
	return []byte{0, 0, 1, 4, 0, 0, 0, 0}
}

// Splits an IPv6 packet's upper layer at offset into a first and a later
// fragment.
func tunnelNatTestIpv6Fragments(packet []byte, offset int) (first []byte, later []byte) {
	return tunnelNatTestIpv6FragmentsWithId(packet, offset, 0x01020304)
}

// Splits an IPv6 packet's upper layer at offset into a first and a later
// fragment with identification id.
func tunnelNatTestIpv6FragmentsWithId(packet []byte, offset int, id uint32) (first []byte, later []byte) {
	fragment := func(start int, end int, more bool) []byte {
		header := make([]byte, ipv6FragmentHeaderSize)
		fragmentOffset := uint16(start/8) << 3
		if more {
			fragmentOffset |= 1
		}
		binary.BigEndian.PutUint16(header[2:4], fragmentOffset)
		binary.BigEndian.PutUint32(header[4:8], id)
		unfragmented := append(append([]byte{}, packet[:Ipv6HeaderSize]...), packet[Ipv6HeaderSize+start:Ipv6HeaderSize+end]...)
		return tunnelNatTestWithIpv6Header(unfragmented, ipv6NextHeaderFragment, header)
	}
	upperLength := len(packet) - Ipv6HeaderSize
	return fragment(0, offset, true), fragment(offset, upperLength, false)
}

// Splits an IPv4 datagram's payload at offset, a multiple of 8, into a first
// and a later fragment with identification id, as a stack fragments it.
func tunnelNatTestIpv4Fragments(t *testing.T, packet []byte, offset int, id uint16) (first []byte, later []byte) {
	t.Helper()
	headerSize := int(packet[0]&0x0f) * 4
	fragment := func(start int, end int, more bool) []byte {
		ip4 := &layers.IPv4{
			Version:    4,
			IHL:        5,
			TTL:        packet[8],
			Id:         id,
			FragOffset: uint16(start / 8),
			Protocol:   layers.IPProtocol(packet[9]),
			SrcIP:      net.IP(append([]byte{}, packet[ipv4SourceOffset:ipv4SourceOffset+4]...)),
			DstIP:      net.IP(append([]byte{}, packet[ipv4DestinationOffset:ipv4DestinationOffset+4]...)),
		}
		if more {
			ip4.Flags = layers.IPv4MoreFragments
		}
		return tunnelNatTestSerialize(t, ip4, gopacket.Payload(packet[headerSize+start:headerSize+end]))
	}
	return fragment(0, offset, true), fragment(offset, len(packet)-headerSize, false)
}

// The identification of an IPv4 fragment, or of an IPv6 fragment's Fragment
// header right after the base header.
func tunnelNatTestFragmentId(packet []byte) uint32 {
	if packet[0]>>4 == 4 {
		return uint32(binary.BigEndian.Uint16(packet[4:6]))
	}
	return binary.BigEndian.Uint32(packet[Ipv6HeaderSize+4 : Ipv6HeaderSize+8])
}

func assertTunnelNatPacket(t *testing.T, got []byte, want []byte, what string) {
	t.Helper()
	if bytes.Equal(got, want) {
		return
	}
	if len(got) != len(want) {
		t.Errorf("%s: %d bytes, want %d", what, len(got), len(want))
		return
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("%s: byte %d is %#x, want %#x", what, i, got[i], want[i])
			return
		}
	}
}

// A TunnelNat with eight locals of the family, one for each entry.
func tunnelNatTestFull(t *testing.T, ipv6 bool) (*TunnelNat, []netip.Addr) {
	t.Helper()
	tunnelNat := NewTunnelNat()
	locals := []netip.Addr{}
	for i := range tunnelNatAddressCount {
		local := netip.AddrFrom4([4]byte{192, 168, 1, byte(101 + i)})
		if ipv6 {
			local = netip.AddrFrom16([16]byte{0xfd, 0x75, 0x72, 0x6e, 0x65, 0x74, 0, 0, 0, 0, 0, 0, 0, 0, 1, byte(1 + i)})
		}
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		locals = append(locals, local)
	}
	return tunnelNat, locals
}

// For every entry of both families, a tcp segment, a udp datagram and an icmp
// echo whose flows drew the entry leave from it, the first two from the port
// the nat drew for their flow, and their replies come back to the local
// address and port, and an ICMP error about each comes back with its quote
// restored, or leaves with its quote mapped, all byte for byte as a stack
// builds them. Each local's flows draw the entry of its index.
func TestTunnelNatRoundTripsEveryEntry(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		remote := netip.MustParseAddr("203.0.113.7")
		router := netip.MustParseAddr("198.51.100.1")
		if ipv6 {
			remote = netip.MustParseAddr("2001:db8::7")
			router = netip.MustParseAddr("2001:db8::1")
		}
		tunnelNat, locals := tunnelNatTestFull(t, ipv6)
		reached := map[netip.Addr]bool{}
		for index, local := range locals {
			entry := tunnelNatTestEntries(ipv6)[index]
			tunnelNat.ports.random = &tunnelNatPortsTestDraws{entries: bytes.Repeat([]byte{byte(index)}, len(tunnelNatTestKinds))}
			for _, kind := range tunnelNatTestKinds {
				what := func(step string) string {
					return kind + " " + step + " " + local.String() + " by " + entry.String()
				}
				remotePort := tunnelNatTestRemotePort(kind)
				packet := tunnelNatTestPacket(t, kind, local, remote, nil)
				if !tunnelNat.Egress(packet) {
					t.Fatalf("%s: egress refused", what("out"))
				}
				port := tunnelNatTestLeftPort(t, kind, packet)
				reached[tunnelNatTestLeftAddr(t, packet)] = true
				assertTunnelNatPacket(t, packet, tunnelNatTestPacketWithPorts(t, kind, entry, port, remote, remotePort, nil), what("out"))

				replyKind := tunnelNatTestReplyKind(kind)
				reply := tunnelNatTestPacketWithPorts(t, replyKind, remote, remotePort, entry, port, nil)
				if !tunnelNat.Return(reply) {
					t.Fatalf("%s: return refused", what("back"))
				}
				assertTunnelNatPacket(t, reply, tunnelNatTestPacketWithPorts(t, replyKind, remote, remotePort, local, tunnelNatTestLocalPort, nil), what("back"))

				// an error about the packet as the provider sent it
				icmpError := tunnelNatTestIcmpError(t, router, entry, tunnelNatTestPacketWithPorts(t, kind, entry, port, remote, remotePort, nil))
				if !tunnelNat.Return(icmpError) {
					t.Fatalf("%s: return refused", what("error back"))
				}
				assertTunnelNatPacket(t, icmpError, tunnelNatTestIcmpError(t, router, local, tunnelNatTestPacket(t, kind, local, remote, nil)), what("error back"))

				// an error the tun sends about a remote's packet, a reply
				icmpError = tunnelNatTestIcmpError(t, local, remote, tunnelNatTestPacketWithPorts(t, replyKind, remote, remotePort, local, tunnelNatTestLocalPort, nil))
				if !tunnelNat.Egress(icmpError) {
					t.Fatalf("%s: egress refused", what("error out"))
				}
				assertTunnelNatPacket(t, icmpError, tunnelNatTestIcmpError(t, entry, remote, tunnelNatTestPacketWithPorts(t, replyKind, remote, remotePort, entry, port, nil)), what("error out"))
			}
		}
		if len(reached) != tunnelNatAddressCount {
			t.Errorf("checked %d entries (ipv6 %t), want %d", len(reached), ipv6, tunnelNatAddressCount)
		}
	}
}

// IPv6 headers between the base header and the upper layer: a destination
// options header, and the Fragment header of a datagram larger than one
// fragment. The fragments leave together from their flow's address, the first,
// which carries the upper-layer header, with the flow's port, and both with
// the identification the fragment gate gave them; a later fragment's payload
// must not change. On return each fragment comes back by its datagram's path.
func TestTunnelNatIpv6ExtensionHeadersAndFragments(t *testing.T) {
	tunnelNat, locals := tunnelNatTestFull(t, true)
	remote := netip.MustParseAddr("2001:db8::7")
	for _, local := range locals {
		ports := map[string]uint16{}
		entries := map[string]netip.Addr{}
		for _, kind := range tunnelNatTestKinds {
			remotePort := tunnelNatTestRemotePort(kind)
			packet := tunnelNatTestWithIpv6Header(tunnelNatTestPacket(t, kind, local, remote, nil), ipv6NextHeaderDestinationOptions, tunnelNatTestDestinationOptions())
			if !tunnelNat.Egress(packet) {
				t.Fatalf("%s with destination options from %s: egress refused", kind, local)
			}
			entry := tunnelNatTestLeftAddr(t, packet)
			port := tunnelNatTestLeftPort(t, kind, packet)
			ports[kind] = port
			entries[kind] = entry
			assertTunnelNatPacket(t, packet, tunnelNatTestWithIpv6Header(tunnelNatTestPacketWithPorts(t, kind, entry, port, remote, remotePort, nil), ipv6NextHeaderDestinationOptions, tunnelNatTestDestinationOptions()), kind+" with destination options out")

			replyKind := tunnelNatTestReplyKind(kind)
			reply := tunnelNatTestWithIpv6Header(tunnelNatTestPacketWithPorts(t, replyKind, remote, remotePort, entry, port, nil), ipv6NextHeaderDestinationOptions, tunnelNatTestDestinationOptions())
			if !tunnelNat.Return(reply) {
				t.Fatalf("%s with destination options to %s: return refused", kind, entry)
			}
			assertTunnelNatPacket(t, reply, tunnelNatTestWithIpv6Header(tunnelNatTestPacketWithPorts(t, replyKind, remote, remotePort, local, tunnelNatTestLocalPort, nil), ipv6NextHeaderDestinationOptions, tunnelNatTestDestinationOptions()), kind+" with destination options back")
		}

		// a datagram larger than one fragment, of the udp flow above: the
		// first fragment carries its port, and the checksum in the first
		// fragment covers the whole datagram
		entry, port := entries["udp"], ports["udp"]
		payload := bytes.Repeat([]byte{0xa5}, 1200)
		whole := tunnelNatTestPacket(t, "udp", local, remote, payload)
		first, later := tunnelNatTestIpv6Fragments(whole, 1024)
		if tunnelNat.Egress(append([]byte{}, first...)) || tunnelNat.Egress(append([]byte{}, later...)) {
			t.Fatalf("a lone fragment from %s left", local)
		}
		if tunnelNat.egressFragments(whole, [][]byte{first, later}) != tunnelNatEgressLeft {
			t.Fatalf("fragments from %s: egress refused", local)
		}
		wantFirst, wantLater := tunnelNatTestIpv6Fragments(tunnelNatTestPacketWithPorts(t, "udp", entry, port, remote, 53, payload), 1024)
		assertTunnelNatPacket(t, first, wantFirst, "first fragment out")
		assertTunnelNatPacket(t, later, wantLater, "later fragment out")

		back := tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, payload)
		path, err := ParseIpPath(back)
		if err != nil {
			t.Fatal(err)
		}
		for _, delivered := range []*IpPath{path, path.Reverse()} {
			first, later = tunnelNatTestIpv6Fragments(back, 1024)
			wantFirst, wantLater = tunnelNatTestIpv6Fragments(tunnelNatTestPacketWithPorts(t, "udp", remote, 53, local, tunnelNatTestLocalPort, payload), 1024)
			if tunnelNat.Return(append([]byte{}, first...)) || tunnelNat.Return(append([]byte{}, later...)) {
				t.Fatalf("a fragment to %s came back without its datagram's path", entry)
			}
			if !tunnelNat.returnFragment(first, delivered) || !tunnelNat.returnFragment(later, delivered) {
				t.Fatalf("fragments to %s: return refused", entry)
			}
			assertTunnelNatPacket(t, first, wantFirst, "first fragment back")
			assertTunnelNatPacket(t, later, wantLater, "later fragment back")
		}
	}
}

// An IPv4 datagram larger than one fragment leaves with its flow: every
// fragment from the flow's address, the first, which carries the udp header,
// with the flow's port and a checksum over the whole datagram, and all with
// one identification, the next of the flow's, not the one the gate gave
// them. A later fragment's payload,
// bytes that read as a udp header if mistaken for one, never changes. A lone
// fragment through Egress or Return is dropped, and on return each fragment
// comes back by its datagram's path, in either direction.
func TestTunnelNatIpv4Fragments(t *testing.T) {
	tunnelNat, locals := tunnelNatTestFull(t, false)
	remote := netip.MustParseAddr("203.0.113.7")
	const gateId = 0x4321
	payload := bytes.Repeat([]byte{0x5a}, 1400)
	for _, local := range locals {
		whole := tunnelNatTestPacket(t, "udp", local, remote, payload)
		first, later := tunnelNatTestIpv4Fragments(t, whole, 1024, gateId)
		if tunnelNat.Egress(append([]byte{}, first...)) || tunnelNat.Egress(append([]byte{}, later...)) {
			t.Fatalf("a lone fragment from %s left", local)
		}
		if tunnelNat.egressFragments(whole, [][]byte{first, later}) != tunnelNatEgressLeft {
			t.Fatalf("fragments from %s: egress refused", local)
		}
		entry := tunnelNatTestLeftAddr(t, first)
		// gopacket reads no udp header in a fragment
		port := binary.BigEndian.Uint16(first[Ipv4HeaderSizeWithoutExtensions : Ipv4HeaderSizeWithoutExtensions+2])
		if port < tunnelNatTestPortFirst {
			t.Fatalf("the first fragment left from port %d, outside the dynamic range", port)
		}
		id := binary.BigEndian.Uint16(first[4:6])
		if id == 0 || binary.BigEndian.Uint16(later[4:6]) != id {
			t.Fatalf("the fragments left with ids %#x and %#x, want one nonzero id", id, binary.BigEndian.Uint16(later[4:6]))
		}
		wantFirst, wantLater := tunnelNatTestIpv4Fragments(t, tunnelNatTestPacketWithPorts(t, "udp", entry, port, remote, 53, payload), 1024, id)
		assertTunnelNatPacket(t, first, wantFirst, "first fragment out")
		assertTunnelNatPacket(t, later, wantLater, "later fragment out")
		// the datagram's reassembled form names the flow too
		if left := tunnelNatTestLeftAddr(t, whole); left != entry || tunnelNatTestSourcePort(t, whole) != port {
			t.Fatalf("the reassembled datagram left as %s:%d, its fragments as %s:%d", left, tunnelNatTestSourcePort(t, whole), entry, port)
		}

		back := tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, payload)
		path, err := ParseIpPath(back)
		if err != nil {
			t.Fatal(err)
		}
		for _, delivered := range []*IpPath{path, path.Reverse()} {
			first, later = tunnelNatTestIpv4Fragments(t, back, 1024, gateId)
			wantFirst, wantLater = tunnelNatTestIpv4Fragments(t, tunnelNatTestPacketWithPorts(t, "udp", remote, 53, local, tunnelNatTestLocalPort, payload), 1024, gateId)
			if tunnelNat.Return(append([]byte{}, first...)) || tunnelNat.Return(append([]byte{}, later...)) {
				t.Fatalf("a fragment to %s came back without its datagram's path", entry)
			}
			if !tunnelNat.returnFragment(first, delivered) || !tunnelNat.returnFragment(later, delivered) {
				t.Fatalf("fragments to %s: return refused", entry)
			}
			assertTunnelNatPacket(t, first, wantFirst, "first fragment back")
			assertTunnelNatPacket(t, later, wantLater, "later fragment back")
		}
		// a path of another flow restores nothing
		other := *path
		other.SourcePort = 5353
		first, _ = tunnelNatTestIpv4Fragments(t, back, 1024, gateId)
		if tunnelNat.returnFragment(first, &other) {
			t.Fatalf("a fragment to %s came back by the path of no flow", entry)
		}
	}
}

// A routing header with segments left puts the final destination in the
// upper-layer pseudo-header, so restoring the base header's destination
// leaves the upper-layer checksum as it is but for the restored port, which
// the upper-layer header holds.
func TestTunnelNatIpv6RoutingHeaderKeepsUpperLayerChecksum(t *testing.T) {
	tunnelNat, locals := tunnelNatTestFull(t, true)
	remote := netip.MustParseAddr("2001:db8::7")
	local := locals[0]
	// the flow the reply belongs to
	out := tunnelNatTestPacket(t, "udp", local, remote, nil)
	if !tunnelNat.Egress(out) {
		t.Fatal("egress refused")
	}
	entry := tunnelNatTestLeftAddr(t, out)
	port := tunnelNatTestLeftPort(t, "udp", out)
	// a type 2 routing header with one segment left, naming the final
	// destination
	routing := make([]byte, 24)
	routing[1], routing[2], routing[3] = 2, 2, 1
	final := netip.MustParseAddr("2001:db8::99").As16()
	copy(routing[8:], final[:])
	reply := tunnelNatTestWithIpv6Header(tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, nil), ipv6NextHeaderRouting, routing)
	want := tunnelNatTestWithIpv6Header(tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, tunnelNatTestLocalPort, nil), ipv6NextHeaderRouting, routing)
	localBytes := local.As16()
	copy(want[ipv6DestinationOffset:ipv6DestinationOffset+16], localBytes[:])
	if !tunnelNat.Return(reply) {
		t.Fatalf("return refused")
	}
	assertTunnelNatPacket(t, reply, want, "routing header back")
}

// An ICMP error quotes as much of the packet as fits, so the quote's own
// length runs past it; the quoted checksum is still repaired when the quote
// reaches it.
func TestTunnelNatTruncatedQuote(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		remote := netip.MustParseAddr("203.0.113.7")
		router := netip.MustParseAddr("198.51.100.1")
		quoteLength := 60
		if ipv6 {
			remote = netip.MustParseAddr("2001:db8::7")
			router = netip.MustParseAddr("2001:db8::1")
			quoteLength = 80
		}
		tunnelNat, locals := tunnelNatTestFull(t, ipv6)
		local := locals[3]
		payload := bytes.Repeat([]byte{0x3c}, 1000)
		out := tunnelNatTestPacket(t, "tcp", local, remote, payload)
		if !tunnelNat.Egress(out) {
			t.Fatal("egress refused")
		}
		entry := tunnelNatTestLeftAddr(t, out)
		port := tunnelNatTestLeftPort(t, "tcp", out)
		sent := tunnelNatTestPacketWithPorts(t, "tcp", entry, port, remote, 443, payload)[:quoteLength]
		icmpError := tunnelNatTestIcmpError(t, router, entry, sent)
		if !tunnelNat.Return(icmpError) {
			t.Fatalf("truncated quote (ipv6 %t): return refused", ipv6)
		}
		original := tunnelNatTestPacket(t, "tcp", local, remote, payload)[:quoteLength]
		assertTunnelNatPacket(t, icmpError, tunnelNatTestIcmpError(t, router, local, original), "truncated quote back")
	}
}

// An ICMP error to an entry whose quote is not of a packet from that entry
// cannot be restored whole: it is refused before anything changes.
func TestTunnelNatRefusesForeignQuoteBeforeMutation(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		remote := netip.MustParseAddr("203.0.113.7")
		router := netip.MustParseAddr("198.51.100.1")
		other := netip.MustParseAddr("192.168.1.250")
		if ipv6 {
			remote = netip.MustParseAddr("2001:db8::7")
			router = netip.MustParseAddr("2001:db8::1")
			other = netip.MustParseAddr("fd75:726e:6574::99")
		}
		tunnelNat, locals := tunnelNatTestFull(t, ipv6)
		entry := tunnelNatTestEntries(ipv6)[0]
		icmpError := tunnelNatTestIcmpError(t, router, entry, tunnelNatTestPacket(t, "udp", other, remote, nil))
		before := append([]byte{}, icmpError...)
		if tunnelNat.Return(icmpError) {
			t.Errorf("a foreign quote (ipv6 %t) was restored", ipv6)
		}
		assertTunnelNatPacket(t, icmpError, before, "refused foreign quote")

		// and an error the tun sends must quote a packet to the tun
		icmpError = tunnelNatTestIcmpError(t, locals[0], remote, tunnelNatTestPacket(t, "udp", remote, other, nil))
		before = append([]byte{}, icmpError...)
		if tunnelNat.Egress(icmpError) {
			t.Errorf("an error quoting a packet to %s (ipv6 %t) left", other, ipv6)
		}
		assertTunnelNatPacket(t, icmpError, before, "refused foreign quote out")
	}
}

// Return passes a packet to an address that is not listed untouched, and
// drops, untouched, one to a listed address that no live flow holds: to an
// entry no flow drew, or to the flow's entry from another remote. A nil
// TunnelNat passes everything both ways. A packet to a flow's entry too short
// to restore whole is refused. (What leaves from a source the nat does not
// hold is dropped: TestTunnelNatDropsSourcesItDoesNotHold.)
func TestTunnelNatPassesWhatItDoesNotHold(t *testing.T) {
	remote := netip.MustParseAddr("203.0.113.7")
	tunnelNat := NewTunnelNat()
	local := netip.MustParseAddr("192.168.1.101")
	if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
		t.Fatal(err)
	}
	out := tunnelNatTestPacket(t, "tcp", local, remote, nil)
	if !tunnelNat.Egress(out) {
		t.Fatal("egress refused")
	}
	entry := tunnelNatTestLeftAddr(t, out)
	port := tunnelNatTestSourcePort(t, out)
	var free netip.Addr
	for _, addr := range tunnelNatTestEntries(false) {
		if addr != entry {
			free = addr
			break
		}
	}
	unlisted := tunnelNatTestPacket(t, "udp", remote, local, nil)
	before := append([]byte{}, unlisted...)
	if !tunnelNat.Return(unlisted) || !bytes.Equal(unlisted, before) {
		t.Errorf("a packet to an address that is not listed was not passed untouched")
	}
	for what, packet := range map[string][]byte{
		"a packet to an entry no flow drew":        tunnelNatTestPacketWithPorts(t, "tcp", remote, 443, free, port, nil),
		"a packet to the flow's entry from afar":   tunnelNatTestPacketWithPorts(t, "tcp", netip.MustParseAddr("203.0.113.8"), 443, entry, port, nil),
		"a udp packet to the tcp flow's entry":     tunnelNatTestPacketWithPorts(t, "udp", remote, 443, entry, port, nil),
		"a packet with no ports to the flow entry": tunnelNatTestNoPorts(t, remote, entry),
	} {
		before := append([]byte{}, packet...)
		if tunnelNat.Return(packet) {
			t.Errorf("%s was let through", what)
		}
		assertTunnelNatPacket(t, packet, before, what)
	}
	var nilNat *TunnelNat
	for _, packet := range [][]byte{
		tunnelNatTestPacket(t, "udp", local, remote, nil),
		tunnelNatTestPacket(t, "udp", netip.MustParseAddr("192.168.1.102"), remote, nil),
	} {
		before := append([]byte{}, packet...)
		if !nilNat.Egress(packet) || !nilNat.Return(packet) || !bytes.Equal(packet, before) {
			t.Errorf("a nil TunnelNat changed a packet")
		}
	}
	// a tcp header cut short
	truncated := tunnelNatTestPacketWithPorts(t, "tcp", remote, 443, entry, port, nil)[:Ipv4HeaderSizeWithoutExtensions+10]
	binary.BigEndian.PutUint16(truncated[2:4], uint16(len(truncated)))
	if tunnelNat.Return(truncated) {
		t.Errorf("a truncated tcp header to a flow's entry was restored")
	}
}

// A GRE packet from source to destination: a protocol with no ports, which
// names no flow.
func tunnelNatTestNoPorts(t *testing.T, source netip.Addr, destination netip.Addr) []byte {
	t.Helper()
	return tunnelNatTestSerialize(t,
		&layers.IPv4{
			Version:  4,
			IHL:      5,
			TTL:      64,
			Flags:    layers.IPv4DontFragment,
			Protocol: layers.IPProtocolGRE,
			SrcIP:    net.IP(source.AsSlice()),
			DstIP:    net.IP(destination.AsSlice()),
		},
		gopacket.Payload(bytes.Repeat([]byte{0x11}, 24)),
	)
}

// What leaves from sources a TunnelNat does not hold, each with the family it
// is counted under: an address no tun mapped (a tun that skipped its Map, a
// peer attached without one, a platform's fallback address, a socket bound to
// a lan address), a family with no mapping at all, and anything that is no IP
// packet. Sent, each would show a provider an address of the device's,
// unscrubbed.
func tunnelNatTestUnheldSources(t *testing.T) (tunnelNat *TunnelNat, v4Only *TunnelNat, tests []tunnelNatTestUnheld) {
	t.Helper()
	tunnelNat = NewTunnelNat()
	if _, err := tunnelNat.Map([]netip.Addr{netip.MustParseAddr("10.0.1.150"), netip.MustParseAddr("fd00:7572:6e65::2")}); err != nil {
		t.Fatal(err)
	}
	v4Only = NewTunnelNat()
	if _, err := v4Only.Map([]netip.Addr{netip.MustParseAddr("10.0.1.150")}); err != nil {
		t.Fatal(err)
	}
	return tunnelNat, v4Only, []tunnelNatTestUnheld{
		{"a lan address", tunnelNat, tunnelNatTestPacket(t, "tcp", netip.MustParseAddr("192.168.1.23"), netip.MustParseAddr("203.0.113.7"), nil), 0},
		{"a global ipv6 address", tunnelNat, tunnelNatTestPacket(t, "tcp", netip.MustParseAddr("2001:db8:aaaa::1234"), netip.MustParseAddr("2001:db8:2::7"), nil), 1},
		{"an unmapped tun's pooled address", tunnelNat, tunnelNatTestPacket(t, "udp", netip.MustParseAddr("169.254.0.7"), netip.MustParseAddr("203.0.113.7"), nil), 0},
		{"a platform's fallback address", tunnelNat, tunnelNatTestPacket(t, "udp", netip.MustParseAddr("169.254.2.1"), netip.MustParseAddr("203.0.113.7"), nil), 0},
		{"an ipv6 packet with no ipv6 mapping", v4Only, tunnelNatTestPacket(t, "udp", netip.MustParseAddr("fd00:7572:6e65::2"), netip.MustParseAddr("2001:db8:2::7"), nil), 1},
		{"no ip packet", tunnelNat, []byte{0x55, 1, 2, 3, 4, 5, 6, 7}, 2},
	}
}

type tunnelNatTestUnheld struct {
	what      string
	tunnelNat *TunnelNat
	packet    []byte
	family    int
}

// With a TunnelNat set, Egress drops whatever leaves from a source it does not
// hold, untouched (tunnelNatTestUnheldSources).
func TestTunnelNatDropsSourcesItDoesNotHold(t *testing.T) {
	_, _, tests := tunnelNatTestUnheldSources(t)
	for _, test := range tests {
		before := append([]byte{}, test.packet...)
		if test.tunnelNat.Egress(test.packet) {
			t.Errorf("%s left", test.what)
		}
		assertTunnelNatPacket(t, test.packet, before, test.what)
	}
}

// A packet from a listed address is dropped, in each family: no mapping holds
// one (Map refuses it), and its replies would reach whichever flow drew the
// address. No tun takes a listed address, so only a misconfigured sender
// sends one.
func TestTunnelNatDropsUnmappedListedSources(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		remote := netip.MustParseAddr("203.0.113.7")
		local := netip.MustParseAddr("192.168.1.101")
		if ipv6 {
			remote = netip.MustParseAddr("2001:db8::7")
			local = netip.MustParseAddr("fd75:726e:6574::1:1")
		}
		tunnelNat := NewTunnelNat()
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		// the flow that draws one of them
		if !tunnelNat.Egress(tunnelNatTestPacket(t, "udp", local, remote, nil)) {
			t.Fatal("egress refused")
		}
		for _, listed := range tunnelNatTestEntries(ipv6) {
			if _, err := tunnelNat.Map([]netip.Addr{listed}); err == nil {
				t.Errorf("map of %s, a listed address, succeeded", listed)
			}
			packet := tunnelNatTestPacket(t, "udp", listed, remote, nil)
			before := append([]byte{}, packet...)
			if tunnelNat.Egress(packet) {
				t.Errorf("a packet from %s, a listed address, left", listed)
			}
			assertTunnelNatPacket(t, packet, before, "dropped listed source")
		}
	}
}

// The multi client answers a flow it cannot carry with an unreachable built
// from the flow's path, which is on the entry and the flow's port; delivery
// restores it whole.
func TestTunnelNatReturnRestoresSynthesizedUnreachables(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		remote := netip.MustParseAddr("203.0.113.7")
		if ipv6 {
			remote = netip.MustParseAddr("2001:db8::7")
		}
		tunnelNat, locals := tunnelNatTestFull(t, ipv6)
		for _, local := range locals {
			for _, kind := range []string{"udp", "tcp"} {
				protocol := IpProtocolUdp
				if kind == "tcp" {
					protocol = IpProtocolTcp
				}
				version := 4
				if ipv6 {
					version = 6
				}
				// the flow
				out := tunnelNatTestPacketWithPorts(t, kind, local, tunnelNatTestLocalPort, remote, 443, nil)
				if !tunnelNat.Egress(out) {
					t.Fatal("egress refused")
				}
				entry := tunnelNatTestLeftAddr(t, out)
				port := tunnelNatTestLeftPort(t, kind, out)
				path := func(source netip.Addr, sourcePort uint16) *IpPath {
					return &IpPath{
						Version:         version,
						Protocol:        protocol,
						SourceIp:        net.IP(source.AsSlice()),
						SourcePort:      int(sourcePort),
						DestinationIp:   net.IP(remote.AsSlice()),
						DestinationPort: 443,
						SequenceNumber:  1000,
					}
				}
				packet, ok := ipOosUnreachable(path(entry, port))
				if !ok {
					t.Fatalf("no unreachable for %v", path(entry, port))
				}
				want, _ := ipOosUnreachable(path(local, tunnelNatTestLocalPort))
				if !tunnelNat.Return(packet) {
					t.Fatalf("unreachable to %s: return refused", entry)
				}
				assertTunnelNatPacket(t, packet, want, "synthesized unreachable back")
			}
		}
	}
}

// A delivered path, which carries its flow's egress direction, comes back on
// the local address and port of the flow it names; a path from a held local
// address leaves on its flow's entry and port. Each returns a copy when it
// changes, and the path itself when not: a path of no live flow, at an entry
// or from a held address, and one the nat does not hold.
func TestTunnelNatPaths(t *testing.T) {
	tunnelNat := NewTunnelNat()
	local := netip.MustParseAddr("10.0.0.150")
	if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
		t.Fatal(err)
	}
	remote := net.ParseIP("203.0.113.7").To4()
	out := tunnelNatTestPacketWithPorts(t, "udp", local, 40000, netip.AddrFrom4([4]byte(remote)), 53, nil)
	if !tunnelNat.Egress(out) {
		t.Fatal("egress refused")
	}
	entry := tunnelNatTestLeftAddr(t, out)
	port := int(tunnelNatTestSourcePort(t, out))
	delivered := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourceIp: net.IP(entry.AsSlice()), SourcePort: port, DestinationIp: remote, DestinationPort: 53}
	restored := tunnelNat.ReturnPath(delivered)
	if restored == delivered || !restored.SourceIp.Equal(net.IP(local.AsSlice())) || restored.SourcePort != 40000 || !restored.DestinationIp.Equal(remote) {
		t.Fatalf("return path %v from %v", restored, delivered)
	}
	if !delivered.SourceIp.Equal(net.IP(entry.AsSlice())) || delivered.SourcePort != port {
		t.Fatalf("return path changed its input: %v", delivered)
	}
	if mapped := tunnelNat.EgressPath(restored); mapped == restored || !mapped.SourceIp.Equal(net.IP(entry.AsSlice())) || mapped.SourcePort != port {
		t.Fatalf("egress path %v from %v", mapped, restored)
	}
	noFlow := *delivered
	noFlow.DestinationPort = 5353
	unheld := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourceIp: net.ParseIP("192.168.1.9").To4(), DestinationIp: remote}
	heldNoFlow := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourceIp: net.IP(local.AsSlice()), SourcePort: 40001, DestinationIp: remote, DestinationPort: 53}
	if tunnelNat.ReturnPath(&noFlow) != &noFlow || tunnelNat.ReturnPath(unheld) != unheld || tunnelNat.EgressPath(unheld) != unheld || tunnelNat.EgressPath(heldNoFlow) != heldNoFlow {
		t.Fatalf("a path of no live flow was copied")
	}
}

// Per-packet transforms allocate nothing once a flow is open.
func TestTunnelNatTransformsDoNotAllocate(t *testing.T) {
	tunnelNat, locals := tunnelNatTestFull(t, false)
	remote := netip.MustParseAddr("203.0.113.7")
	tunnelNat6, locals6 := tunnelNatTestFull(t, true)
	remote6 := netip.MustParseAddr("2001:db8::7")
	// opens each flow and returns its packets, there and back, and its entry
	flow := func(tunnelNat *TunnelNat, local netip.Addr, remote netip.Addr) (out []byte, back []byte, entry netip.Addr) {
		out = tunnelNatTestPacket(t, "tcp", local, remote, nil)
		left := append([]byte{}, out...)
		if !tunnelNat.Egress(left) {
			t.Fatal("egress refused")
		}
		entry = tunnelNatTestLeftAddr(t, left)
		back = tunnelNatTestPacketWithPorts(t, "tcp", remote, 443, entry, tunnelNatTestSourcePort(t, left), nil)
		if !tunnelNat.Return(append([]byte{}, back...)) {
			t.Fatal("return refused")
		}
		return out, back, entry
	}
	out, back, entry := flow(tunnelNat, locals[0], remote)
	out6, back6, entry6 := flow(tunnelNat6, locals6[0], remote6)
	packets := [][]byte{out, back, out6, back6}
	buffers := [][]byte{}
	for _, packet := range packets {
		buffers = append(buffers, make([]byte, len(packet)))
	}
	allocs := testing.AllocsPerRun(100, func() {
		for i, packet := range packets {
			copy(buffers[i], packet)
		}
		tunnelNat.Egress(buffers[0])
		tunnelNat.Return(buffers[1])
		RewriteIpv4Source(buffers[0], locals[0])
		RewriteIpv4Destination(buffers[1], entry)
		tunnelNat6.Egress(buffers[2])
		tunnelNat6.Return(buffers[3])
		RewriteIpv6Source(buffers[2], locals6[0])
		RewriteIpv6Destination(buffers[3], entry6)
	})
	if allocs != 0 {
		t.Fatalf("%.1f allocations per packet", allocs)
	}
}

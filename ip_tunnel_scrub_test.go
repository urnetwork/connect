package connect

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// The device side of the test flows. Addresses are RFC 5737 and RFC 3849
// documentation addresses.
var (
	tunnelScrubTestLocal4  = netip.MustParseAddr("192.0.2.10")
	tunnelScrubTestRemote4 = netip.MustParseAddr("203.0.113.7")
	tunnelScrubTestLocal6  = netip.MustParseAddr("2001:db8:1::10")
	tunnelScrubTestRemote6 = netip.MustParseAddr("2001:db8:2::7")
)

func tunnelScrubTestAddrs(version int) (local netip.Addr, remote netip.Addr) {
	if version == 4 {
		return tunnelScrubTestLocal4, tunnelScrubTestRemote4
	}
	return tunnelScrubTestLocal6, tunnelScrubTestRemote6
}

// Options as Linux lays them out: NOP, NOP, timestamp.
func tunnelScrubTestTimestamp(value uint32, echo uint32) []byte {
	options := []byte{1, 1, 8, 10, 0, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(options[4:8], value)
	binary.BigEndian.PutUint32(options[8:12], echo)
	return options
}

// A SYN's options as Linux lays them out: MSS, SACK permitted, timestamp,
// NOP, window scale.
func tunnelScrubTestSynOptions(value uint32) []byte {
	options := []byte{2, 4, 0x05, 0xb4, 4, 2, 8, 10, 0, 0, 0, 0, 0, 0, 0, 0, 1, 3, 3, 7}
	binary.BigEndian.PutUint32(options[8:12], value)
	return options
}

// A timestamp at an odd offset: one NOP before it.
func tunnelScrubTestOddTimestamp(value uint32, echo uint32) []byte {
	options := []byte{1, 8, 10, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 0}
	binary.BigEndian.PutUint32(options[3:7], value)
	binary.BigEndian.PutUint32(options[7:11], echo)
	return options
}

type tunnelScrubTestSegment struct {
	version  int
	outbound bool
	// the device's port and the provider side's port
	localPort  uint16
	remotePort uint16
	flags      byte
	seq        uint32
	ack        uint32
	options    []byte
	payload    []byte
	// IPv4 only
	identification uint16
	dontFragment   bool
	fragmentFlags  uint16
	// IPv6 only
	flowLabel uint32
	// IPv6 only: a destination options header before the TCP header
	destinationOptions bool
	// the device's address as the segment names it, when it is not the
	// device's own: a provider's segment to the device names its entry
	deviceAddr netip.Addr
}

// Builds the segment with valid checksums.
func (self tunnelScrubTestSegment) packet() []byte {
	local, remote := tunnelScrubTestAddrs(self.version)
	if self.deviceAddr.IsValid() {
		local = self.deviceAddr
	}
	source, destination := netip.AddrPortFrom(local, self.localPort), netip.AddrPortFrom(remote, self.remotePort)
	if !self.outbound {
		source, destination = destination, source
	}
	tcpByteCount := TcpHeaderSizeWithoutExtensions + len(self.options) + len(self.payload)
	var packet []byte
	var tcp []byte
	switch self.version {
	case 4:
		packet = make([]byte, Ipv4HeaderSizeWithoutExtensions+tcpByteCount)
		writeIpv4Header(packet, ipProtocolNumberTcp, net.IP(source.Addr().AsSlice()), net.IP(destination.Addr().AsSlice()))
		flags := self.fragmentFlags
		if self.dontFragment {
			flags |= ipv4FlagDontFragment
		}
		binary.BigEndian.PutUint16(packet[4:6], self.identification)
		binary.BigEndian.PutUint16(packet[6:8], flags)
		writeIpv4HeaderChecksum(packet[:Ipv4HeaderSizeWithoutExtensions])
		tcp = packet[Ipv4HeaderSizeWithoutExtensions:]
	default:
		extensionByteCount := 0
		if self.destinationOptions {
			extensionByteCount = 8
		}
		packet = make([]byte, Ipv6HeaderSize+extensionByteCount+tcpByteCount)
		writeIpv6Header(packet, ipProtocolNumberTcp, net.IP(source.Addr().AsSlice()), net.IP(destination.Addr().AsSlice()))
		packet[1] |= byte(self.flowLabel >> 16 & 0x0f)
		packet[2] = byte(self.flowLabel >> 8)
		packet[3] = byte(self.flowLabel)
		if self.destinationOptions {
			packet[6] = ipv6NextHeaderDestinationOptions
			// next header TCP, length 0 (8 bytes), a PadN option of 4 bytes
			copy(packet[Ipv6HeaderSize:], []byte{byte(ipProtocolNumberTcp), 0, 1, 4, 0, 0, 0, 0})
		}
		tcp = packet[Ipv6HeaderSize+extensionByteCount:]
	}
	binary.BigEndian.PutUint16(tcp[0:2], source.Port())
	binary.BigEndian.PutUint16(tcp[2:4], destination.Port())
	binary.BigEndian.PutUint32(tcp[4:8], self.seq)
	binary.BigEndian.PutUint32(tcp[8:12], self.ack)
	tcp[12] = byte((TcpHeaderSizeWithoutExtensions+len(self.options))/4) << 4
	tcp[13] = self.flags
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	copy(tcp[TcpHeaderSizeWithoutExtensions:], self.options)
	copy(tcp[TcpHeaderSizeWithoutExtensions+len(self.options):], self.payload)
	binary.BigEndian.PutUint16(tcp[16:18], transportChecksum(ipProtocolNumberTcp, net.IP(source.Addr().AsSlice()), net.IP(destination.Addr().AsSlice()), tcp))
	return packet
}

// The TCP segment of a packet built by tunnelScrubTestSegment.
func tunnelScrubTestTcpOf(t *testing.T, packet []byte) []byte {
	t.Helper()
	switch packet[0] >> 4 {
	case 4:
		return packet[int(packet[0]&0x0f)*4:]
	default:
		walk, ok := walkIpv6ExtensionHeaders(packet)
		if !ok || walk.nextHeader != ipProtocolNumberTcp {
			t.Fatalf("not a TCP packet")
		}
		return packet[walk.transportOffset:walk.payloadEnd]
	}
}

// The first timestamp option's TSval and TSecr.
func tunnelScrubTestTimestamps(t *testing.T, packet []byte) (value uint32, echo uint32) {
	t.Helper()
	tcp := tunnelScrubTestTcpOf(t, packet)
	index := tcpTimestampOptionIndex(tcp, int(tcp[12]>>4)*4, 0)
	if index < 0 {
		t.Fatalf("no timestamp option")
	}
	return binary.BigEndian.Uint32(tcp[index+2 : index+6]), binary.BigEndian.Uint32(tcp[index+6 : index+10])
}

// Recomputes the IPv4 header checksum and the TCP checksum in full.
func tunnelScrubTestAssertChecksums(t *testing.T, packet []byte, what string) {
	t.Helper()
	var source, destination net.IP
	switch packet[0] >> 4 {
	case 4:
		if got := checksumFinish(checksumAdd(0, packet[:int(packet[0]&0x0f)*4])); got != 0 {
			t.Fatalf("%s: the IPv4 header checksum does not verify (%#x)", what, got)
		}
		source, destination = net.IP(packet[12:16]), net.IP(packet[16:20])
	default:
		source, destination = net.IP(packet[8:24]), net.IP(packet[24:40])
	}
	if got := transportChecksum(ipProtocolNumberTcp, source, destination, tunnelScrubTestTcpOf(t, packet)); got != 0 {
		t.Fatalf("%s: the TCP checksum does not verify (%#x)", what, got)
	}
}

// The scrub runs in the tunnel nat, which keeps each connection's offset on
// its flow (tunnel_nat_ports.go): a TunnelNat that maps the device addresses
// of the test flows.
func tunnelScrubTestNat(t *testing.T) *TunnelNat {
	t.Helper()
	tunnelNat := NewTunnelNat()
	for _, local := range []netip.Addr{tunnelScrubTestLocal4, tunnelScrubTestLocal6} {
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
	}
	return tunnelNat
}

// A segment the device sends, as its provider reads it.
func tunnelScrubTestEgress(t *testing.T, tunnelNat *TunnelNat, segment tunnelScrubTestSegment) []byte {
	t.Helper()
	segment.outbound = true
	packet := segment.packet()
	if !tunnelNat.Egress(packet) {
		t.Fatalf("egress refused")
	}
	tunnelScrubTestAssertChecksums(t, packet, "egress")
	return packet
}

// A segment to the device, as its provider sends it, to the entry and the port
// the nat drew for the flow, and as the device reads it.
func tunnelScrubTestIngress(t *testing.T, tunnelNat *TunnelNat, segment tunnelScrubTestSegment) []byte {
	t.Helper()
	packet := tunnelScrubTestProviderSegment(t, tunnelNat, segment)
	if !tunnelNat.Return(packet) {
		t.Fatalf("return refused")
	}
	tunnelScrubTestAssertChecksums(t, packet, "ingress")
	return packet
}

// A segment to the device as its provider sends it: to the entry and the port
// the nat drew for the flow, or to the family's first entry and the device's
// own port when no live flow has them.
func tunnelScrubTestProviderSegment(t *testing.T, tunnelNat *TunnelNat, segment tunnelScrubTestSegment) []byte {
	t.Helper()
	local, remote := tunnelScrubTestAddrs(segment.version)
	left := tunnelNat.EgressPath(&IpPath{
		Version:         segment.version,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IP(local.AsSlice()),
		SourcePort:      int(segment.localPort),
		DestinationIp:   net.IP(remote.AsSlice()),
		DestinationPort: int(segment.remotePort),
	})
	entry, _ := netip.AddrFromSlice(left.SourceIp)
	entry = entry.Unmap()
	if !IsTunnelNatAddress(entry) {
		entry = tunnelNatTestEntries(local.Is6())[0]
	}
	segment.outbound = false
	segment.deviceAddr = entry
	segment.localPort = uint16(left.SourcePort)
	return segment.packet()
}

// Two connections from one tun to one destination, with the timestamps a
// stack writes when it keys its offset on the address pair: one clock, one
// offset. After the scrub each connection runs on an offset of its own,
// fresh for every connection, including a new connection on an old tuple.
func TestTunnelScrubGivesEachConnectionAFreshTimestampOffset(t *testing.T) {
	for _, version := range []int{4, 6} {
		tunnelNat := tunnelScrubTestNat(t)
		// the stack's clock, with the offset it keys on the address pair
		const stackOffset = uint32(0x5ca1ab1e)
		clock := func(ms uint32) uint32 { return stackOffset + ms }

		offsets := map[uint32]uint16{}
		for i := range 64 {
			port := uint16(40000 + i)
			value := clock(uint32(1000 + i))
			out := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
				version: version, localPort: port, remotePort: 443,
				flags: tcpFlagSyn, seq: uint32(7000 + i), options: tunnelScrubTestSynOptions(value),
				dontFragment: true,
			})
			scrubbed, _ := tunnelScrubTestTimestamps(t, out)
			offset := scrubbed - value
			if offset == 0 {
				t.Fatalf("version=%d: connection %d kept the stack's own clock", version, i)
			}
			if earlier, found := offsets[offset]; found {
				t.Fatalf("version=%d: connections from ports %d and %d share offset %#x", version, earlier, port, offset)
			}
			offsets[offset] = port
		}

		// both connections' segments at one instant
		first := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: version, localPort: 40000, remotePort: 443,
			flags: tcpFlagAck, seq: 7001, ack: 1, options: tunnelScrubTestTimestamp(clock(5000), 1),
			dontFragment: true,
		})
		second := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: version, localPort: 40001, remotePort: 443,
			flags: tcpFlagAck, seq: 7002, ack: 1, options: tunnelScrubTestTimestamp(clock(5000), 1),
			dontFragment: true,
		})
		firstValue, _ := tunnelScrubTestTimestamps(t, first)
		secondValue, _ := tunnelScrubTestTimestamps(t, second)
		if firstValue == secondValue {
			t.Fatalf("version=%d: two connections show one clock at one instant (%d)", version, firstValue)
		}

		// a new connection on the tuple of an old one: a new ISN
		reopened := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: version, localPort: 40000, remotePort: 443,
			flags: tcpFlagSyn, seq: 9000, options: tunnelScrubTestSynOptions(clock(6000)),
			dontFragment: true,
		})
		reopenedValue, _ := tunnelScrubTestTimestamps(t, reopened)
		if reopenedValue-clock(6000) == firstValue-clock(5000) {
			t.Fatalf("version=%d: a new connection on an old tuple kept the old connection's offset", version)
		}
	}
}

// Within one connection the offset never changes: TSval stays monotonic, a
// retransmitted segment maps to the same bytes, a SYN retry keeps its ISN's
// offset (and still pairs with its SYN), and every echo restores exactly.
func TestTunnelScrubKeepsAConnectionsTimestampsMonotonicAndExact(t *testing.T) {
	for _, version := range []int{4, 6} {
		for _, layout := range []string{"linux", "odd"} {
			tunnelNat := tunnelScrubTestNat(t)
			timestamp := tunnelScrubTestTimestamp
			if layout == "odd" {
				timestamp = tunnelScrubTestOddTimestamp
			}
			segment := func(flags byte, seq uint32, ack uint32, options []byte, payload []byte, identification uint16) tunnelScrubTestSegment {
				return tunnelScrubTestSegment{
					version: version, localPort: 41000, remotePort: 443,
					flags: flags, seq: seq, ack: ack, options: options, payload: payload,
					identification: identification, dontFragment: true,
					flowLabel: 0x12345, destinationOptions: layout == "odd",
				}
			}

			syn := tunnelScrubTestEgress(t, tunnelNat, segment(tcpFlagSyn, 5000, 0, tunnelScrubTestSynOptions(100), nil, 11))
			// the stack refreshes TSval and the IPv4 id on a SYN retry
			synRetry := tunnelScrubTestEgress(t, tunnelNat, segment(tcpFlagSyn, 5000, 0, tunnelScrubTestSynOptions(1100), nil, 12))
			if !sameSynRetryMetadata(syn, synRetry) {
				t.Fatalf("version=%d layout=%s: the scrubbed SYN retry no longer pairs with its SYN", version, layout)
			}
			synValue, _ := tunnelScrubTestTimestamps(t, syn)
			synRetryValue, _ := tunnelScrubTestTimestamps(t, synRetry)
			offset := synValue - 100
			if synRetryValue-1100 != offset {
				t.Fatalf("version=%d layout=%s: the SYN retry changed offset", version, layout)
			}

			// the provider's SYN-ACK echoes the retry's scrubbed TSval
			synAck := tunnelScrubTestIngress(t, tunnelNat, segment(tcpFlagSyn|tcpFlagAck, 90000, 5001, timestamp(777, synRetryValue), nil, 0))
			if _, echo := tunnelScrubTestTimestamps(t, synAck); echo != 1100 {
				t.Fatalf("version=%d layout=%s: the SYN-ACK echo restored to %d, not 1100", version, layout, echo)
			}

			var previous uint32
			var sent [][]byte
			for i, value := range []uint32{2000, 2001, 2001, 2500, 9000} {
				out := tunnelScrubTestEgress(t, tunnelNat, segment(tcpFlagAck|tcpFlagPsh, 5001+uint32(100*i), 90001, timestamp(value, 777), []byte("payload"), uint16(20+i)))
				scrubbed, echo := tunnelScrubTestTimestamps(t, out)
				if scrubbed != value+offset {
					t.Fatalf("version=%d layout=%s: segment %d changed offset", version, layout, i)
				}
				if echo != 777 {
					t.Fatalf("version=%d layout=%s: the device's echo of the provider clock changed to %d", version, layout, echo)
				}
				if 0 < i && int32(scrubbed-previous) < 0 {
					t.Fatalf("version=%d layout=%s: TSval went backward at segment %d", version, layout, i)
				}
				previous = scrubbed
				sent = append(sent, out)

				ack := tunnelScrubTestIngress(t, tunnelNat, segment(tcpFlagAck, 90001, 5101+uint32(100*i), timestamp(778+uint32(i), scrubbed), nil, 0))
				if _, restored := tunnelScrubTestTimestamps(t, ack); restored != value {
					t.Fatalf("version=%d layout=%s: the echo of segment %d restored to %d, not %d", version, layout, i, restored, value)
				}
			}

			// a retransmit: the stack resends the same segment
			retransmit := tunnelScrubTestEgress(t, tunnelNat, segment(tcpFlagAck|tcpFlagPsh, 5101, 90001, timestamp(2001, 777), []byte("payload"), 21))
			if !bytes.Equal(retransmit, sent[1]) {
				t.Fatalf("version=%d layout=%s: a retransmitted segment was scrubbed to different bytes", version, layout)
			}

			// zero echoes nothing, and stays zero
			empty := tunnelScrubTestIngress(t, tunnelNat, segment(tcpFlagAck, 90001, 5101, timestamp(779, 0), nil, 0))
			if _, echo := tunnelScrubTestTimestamps(t, empty); echo != 0 {
				t.Fatalf("version=%d layout=%s: an empty echo became %d", version, layout, echo)
			}
		}
	}
}

// The IPv4 id of an unfragmented datagram carries nothing: zero with DF set,
// and otherwise the fragment generator's next id. A fragment keeps the id of
// its group.
func TestTunnelScrubIpv4IdentificationCarriesNothing(t *testing.T) {
	tunnelNat := tunnelScrubTestNat(t)
	// a stack that counts ids per destination
	for i := range 16 {
		flags := byte(tcpFlagAck)
		if i == 0 {
			flags = tcpFlagSyn
		}
		out := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: 42000, remotePort: 443,
			flags: flags, seq: uint32(100 * i), options: tunnelScrubTestTimestamp(uint32(i+1), 1),
			identification: uint16(3000 + i), dontFragment: true,
		})
		if id := binary.BigEndian.Uint16(out[4:6]); id != 0 {
			t.Fatalf("an atomic datagram kept id %d", id)
		}
		if binary.BigEndian.Uint16(out[6:8]) != ipv4FlagDontFragment {
			t.Fatalf("the scrub changed the flags")
		}
	}

	seen := map[uint16]bool{}
	for i := range 1000 {
		flags := byte(tcpFlagAck)
		if i == 0 {
			flags = tcpFlagSyn
		}
		out := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: 42001, remotePort: 443,
			flags: flags, seq: uint32(100 * i),
			identification: uint16(3000 + i),
		})
		id := binary.BigEndian.Uint16(out[4:6])
		if id == 0 {
			t.Fatalf("a datagram without DF got id zero")
		}
		if seen[id] {
			t.Fatalf("id %d repeated within one generator cycle", id)
		}
		seen[id] = true
	}
	stackIds := 0
	for i := range 1000 {
		if seen[uint16(3000+i)] {
			stackIds += 1
		}
	}
	if 100 < stackIds {
		t.Fatalf("%d of 1000 scrubbed ids are the stack's own", stackIds)
	}

	// UDP datagrams too
	udp := ipOosUdpPacket(&IpPath{
		Version: 4, Protocol: IpProtocolUdp,
		SourceIp: net.IP(tunnelScrubTestLocal4.AsSlice()), SourcePort: 42002,
		DestinationIp: net.IP(tunnelScrubTestRemote4.AsSlice()), DestinationPort: 443,
	}, []byte("datagram"))
	binary.BigEndian.PutUint16(udp[4:6], 4321)
	binary.BigEndian.PutUint16(udp[6:8], ipv4FlagDontFragment)
	writeIpv4HeaderChecksum(udp[:Ipv4HeaderSizeWithoutExtensions])
	if !tunnelNat.Egress(udp) {
		t.Fatal("the UDP datagram was refused")
	}
	if id := binary.BigEndian.Uint16(udp[4:6]); id != 0 {
		t.Fatalf("an atomic UDP datagram kept id %d", id)
	}
	if got := checksumFinish(checksumAdd(0, udp[:Ipv4HeaderSizeWithoutExtensions])); got != 0 {
		t.Fatalf("the UDP datagram's header checksum does not verify")
	}

	// a lone fragment of an open connection, including gVisor's DF and MF
	// form, is dropped untouched: fragments leave with their datagram, with
	// the id the fragment gate drew for them (TunnelNat.egressFragments)
	tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
		version: 4, localPort: 42003, remotePort: 443,
		flags: tcpFlagSyn, options: tunnelScrubTestSynOptions(5), dontFragment: true,
	})
	for _, fragmentFlags := range []uint16{0x2000, 0x0010, 0x2000 | ipv4FlagDontFragment} {
		segment := tunnelScrubTestSegment{
			version: 4, localPort: 42003, remotePort: 443,
			flags: tcpFlagAck, options: tunnelScrubTestTimestamp(5, 1),
			identification: 999, fragmentFlags: fragmentFlags,
		}
		segment.outbound = true
		packet := segment.packet()
		original := bytes.Clone(packet)
		if tunnelNat.Egress(packet) {
			t.Fatalf("flags=%#x: a lone fragment left", fragmentFlags)
		}
		if !bytes.Equal(packet, original) {
			t.Fatalf("flags=%#x: a dropped fragment was changed", fragmentFlags)
		}
	}
}

// The IPv6 flow label is zeroed on every packet the device sends. The traffic
// class stays, and no checksum covers the label. The provider's label is the
// provider's.
func TestTunnelScrubZeroesTheIpv6FlowLabel(t *testing.T) {
	tunnelNat := tunnelScrubTestNat(t)
	segment := tunnelScrubTestSegment{
		version: 6, localPort: 43000, remotePort: 443,
		flags: tcpFlagSyn, seq: 1,
		flowLabel: 0xabcde,
	}
	segment.outbound = true
	packet := segment.packet()
	// DSCP 46 and ECT(0)
	packet[0] |= 0x0b
	packet[1] |= 0xa0
	if !tunnelNat.Egress(packet) {
		t.Fatal("egress refused")
	}
	if label := uint32(packet[1]&0x0f)<<16 | uint32(packet[2])<<8 | uint32(packet[3]); label != 0 {
		t.Fatalf("the flow label is %#x", label)
	}
	if trafficClass := packet[0]<<4 | packet[1]>>4; trafficClass != 0xba {
		t.Fatalf("the traffic class changed to %#x", trafficClass)
	}
	tunnelScrubTestAssertChecksums(t, packet, "flow label")

	reply := segment
	reply.flags = tcpFlagSyn | tcpFlagAck
	reply.ack = 2
	returning := tunnelScrubTestIngress(t, tunnelNat, reply)
	if label := uint32(returning[1]&0x0f)<<16 | uint32(returning[2])<<8 | uint32(returning[3]); label != 0xabcde {
		t.Fatalf("the return path changed the provider's flow label to %#x", label)
	}
}

// A connection's offset lives and ends with its flow: a close timeout after a
// reset or a FIN each way, or an idle timeout after its last packet. A new
// connection on the tuple then gets a fresh offset, and a provider's segment to
// an ended one is dropped.
func TestTunnelScrubForgetsEndedAndIdleConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tunnelNat := tunnelScrubTestNat(t)
		open := func(port uint16, seq uint32) uint32 {
			out := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
				version: 4, localPort: port, remotePort: 443,
				flags: tcpFlagSyn, seq: seq, options: tunnelScrubTestSynOptions(1), dontFragment: true,
			})
			value, _ := tunnelScrubTestTimestamps(t, out)
			return value - 1
		}
		// whether a provider's segment to the connection still reaches it
		live := func(port uint16) bool {
			return tunnelNat.Return(tunnelScrubTestProviderSegment(t, tunnelNat, tunnelScrubTestSegment{
				version: 4, localPort: port, remotePort: 443, flags: tcpFlagAck, seq: 1, ack: 1,
				options: tunnelScrubTestTimestamp(3, 2),
			}))
		}

		offsets := map[uint16]uint32{}
		for _, port := range []uint16{44000, 44001, 44002, 44003} {
			offsets[port] = open(port, uint32(port))
		}
		// 44000: reset by the device
		tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: 44000, remotePort: 443, flags: tcpFlagRst, seq: 44001, dontFragment: true,
		})
		// 44001: a FIN each way
		tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: 44001, remotePort: 443, flags: tcpFlagFin | tcpFlagAck, seq: 44002, ack: 1,
			options: tunnelScrubTestTimestamp(2, 1), dontFragment: true,
		})
		tunnelScrubTestIngress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: 44001, remotePort: 443, flags: tcpFlagFin | tcpFlagAck, seq: 1, ack: 44003,
			options: tunnelScrubTestTimestamp(2, 1),
		})
		// 44002: a FIN from the device only; the provider may still send
		tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: 44002, remotePort: 443, flags: tcpFlagFin | tcpFlagAck, seq: 44003, ack: 1,
			options: tunnelScrubTestTimestamp(2, 1), dontFragment: true,
		})
		// 44003 stays open and idle

		time.Sleep(DefaultTunnelNatSettings().TcpCloseTimeout)
		for port, want := range map[uint16]bool{44000: false, 44001: false, 44002: true, 44003: true} {
			if got := live(port); got != want {
				t.Fatalf("after the close timeout: the connection from %d live %t, want %t", port, got, want)
			}
		}
		if offset := open(44000, 50000); offset == offsets[44000] {
			t.Fatalf("a new connection on a reset one's tuple kept its offset")
		}

		time.Sleep(DefaultTunnelNatSettings().TcpIdleTimeout)
		for _, port := range []uint16{44002, 44003} {
			if live(port) {
				t.Fatalf("after the idle timeout: the connection from %d is still live", port)
			}
		}
		if offset := open(44003, 50001); offset == offsets[44003] {
			t.Fatalf("a new connection on an idle one's tuple kept its offset")
		}
	})
}

// A full flow table, here its share for TCP connections, evicts a sixteenth of
// its cap, the unanswered connections that were least recently active first,
// and stays bounded; a connection active since keeps its offset, and an
// evicted one's next segment is dropped.
func TestTunnelScrubBoundsItsFlowTable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tunnelNat := tunnelScrubTestNat(t)
		share := tunnelNat.ports.tcpMaxFlowCount()
		offsets := map[uint16]uint32{}
		for i := range share {
			port := uint16(1 + i)
			out := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
				version: 4, localPort: port, remotePort: 443,
				flags: tcpFlagSyn, seq: 1, options: tunnelScrubTestSynOptions(10), dontFragment: true,
			})
			value, _ := tunnelScrubTestTimestamps(t, out)
			offsets[port] = value - 10
			time.Sleep(time.Millisecond)
		}
		tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: 60000, remotePort: 80,
			flags: tcpFlagSyn, seq: 1, options: tunnelScrubTestSynOptions(10), dontFragment: true,
		})
		tunnelNat.ports.stateLock.Lock()
		n := len(tunnelNat.ports.flows)
		tunnelNat.ports.stateLock.Unlock()
		if want := share - tunnelNatPortMaxFlowCount/16 + 1; n != want {
			t.Fatalf("%d flows after a full tcp share took one more, not %d", n, want)
		}
		newest := tunnelScrubTestEgress(t, tunnelNat, tunnelScrubTestSegment{
			version: 4, localPort: uint16(share), remotePort: 443,
			flags: tcpFlagAck, seq: 2, ack: 1, options: tunnelScrubTestTimestamp(20, 1), dontFragment: true,
		})
		if value, _ := tunnelScrubTestTimestamps(t, newest); value-20 != offsets[uint16(share)] {
			t.Fatalf("the most recently active connection lost its offset")
		}
		oldest := tunnelScrubTestSegment{
			version: 4, outbound: true, localPort: 1, remotePort: 443,
			flags: tcpFlagAck, seq: 2, ack: 1, options: tunnelScrubTestTimestamp(20, 1), dontFragment: true,
		}.packet()
		if tunnelNat.Egress(oldest) {
			t.Fatalf("the least recently active connection survived a full table")
		}
	})
}

// What the nat cannot parse from a device address is dropped untouched, and
// nothing panics. An opening SYN whose TCP header is malformed past its first
// 20 bytes still leaves, with its id scrubbed and its options as they were.
func TestTunnelScrubLeavesMalformedPacketsAlone(t *testing.T) {
	tunnelNat := tunnelScrubTestNat(t)
	valid := tunnelScrubTestSegment{
		version: 4, outbound: true, localPort: 45000, remotePort: 443,
		flags: tcpFlagSyn, seq: 1, options: tunnelScrubTestTimestamp(1, 1), dontFragment: true,
		identification: 77,
	}.packet()
	shortIpv6 := make([]byte, 20)
	shortIpv6[0] = 0x60
	for name, packet := range map[string][]byte{
		"empty":                   {},
		"version 5":               append([]byte{0x50}, valid[1:]...),
		"short IPv4 header":       bytes.Clone(valid[:12]),
		"shorter than its length": bytes.Clone(valid[:len(valid)-1]),
		"short IPv6 header":       shortIpv6,
	} {
		original := bytes.Clone(packet)
		if tunnelNat.Egress(packet) {
			t.Fatalf("%s: left", name)
		}
		if !bytes.Equal(packet, original) {
			t.Fatalf("%s: changed", name)
		}
	}

	tcpOffset := Ipv4HeaderSizeWithoutExtensions
	optionsOffset := tcpOffset + TcpHeaderSizeWithoutExtensions
	badDataOffset := bytes.Clone(valid)
	badDataOffset[tcpOffset+12] = 0xf0
	badOptionLength := bytes.Clone(valid)
	// the timestamp option's length byte (after two NOPs and its kind)
	badOptionLength[optionsOffset+3] = 40
	for name, packet := range map[string][]byte{
		"data offset past the end":      badDataOffset,
		"option length past the header": badOptionLength,
	} {
		original := bytes.Clone(packet)
		if !tunnelNat.Egress(packet) {
			t.Fatalf("%s: refused", name)
		}
		if !bytes.Equal(packet[optionsOffset:], original[optionsOffset:]) {
			t.Fatalf("%s: the TCP options changed", name)
		}
		if id := binary.BigEndian.Uint16(packet[4:6]); id != 0 {
			t.Fatalf("%s: the atomic datagram kept id %d", name, id)
		}
		if got := checksumFinish(checksumAdd(0, packet[:tcpOffset])); got != 0 {
			t.Fatalf("%s: the IPv4 header checksum does not verify", name)
		}
	}
}

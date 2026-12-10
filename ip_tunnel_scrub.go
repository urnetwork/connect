package connect

// Scrubs the header fields that a device's own network stack writes and that
// providers would otherwise read to link the device's connections: the TCP
// timestamp clock, the IPv4 identification, the IPv6 flow label and an IPv6
// atomic fragment's identification.
//
// The stack that writes them is the OS for the app tun, gVisor for the
// socket, probe and hosted tunnels, and a WireGuard peer's own OS behind the
// hosted bridge. Linux (since 4.11) and gVisor (tsOffset) key the TCP
// timestamp offset on the address pair, so every connection from one tun to
// one destination runs on one clock. When two providers carry two such
// connections, each sees the same TSval at the same instant, which links both
// connections to one device whatever addresses they show. Linux also counts
// the ids of unfragmented non-DF IPv4 datagrams per destination, some stacks
// count ids across all destinations, and an OS's IPv6 flow label is a keyed
// hash of the flow.
//
// The device NAT runs the scrub in the same pass as its address rewrite, so
// each packet is scrubbed exactly once, and only when its address is
// rewritten. A TCP connection's offset lives on its flow in the NAT's flow
// table (tunnel_nat_ports.go), with the flow's port and for the flow's life:
//
//   - TCP timestamps: every connection gets a fresh offset from crypto/rand
//     when its flow opens, added to each TSval the device sends and taken from
//     each TSecr it receives. The device's stack still sees its own clock, and
//     each provider sees an unrelated one. The offset stays fixed for the life
//     of the connection, so TSval stays monotonic (PAWS), echoes restore
//     exactly (RTT), a retransmitted segment maps to the same bytes, and a SYN
//     retry keeps the offset of its ISN, so sameSynRetryMetadata still pairs
//     it.
//   - The IPv4 identification of an unfragmented datagram: zero when DF is
//     set, since no one may read the id of an atomic datagram (RFC 6864).
//     Without DF, the datagram gets the next id of its flow's own keyed
//     permutation (tunnel_nat_ports.go): a counter from a random start, behind
//     a Feistel network with a random key, both drawn when the flow opens. The
//     ids are nonzero and unique within the flow across a full cycle, so its
//     datagrams stay safe to fragment, and unrelated to any other flow's. The
//     fragments of a datagram share one id, the next of their flow's.
//   - The IPv6 flow label: zero, meaning unlabeled (RFC 6437). No hop inside
//     the tunnel balances on it, and the provider re-originates the flow.
//   - The identification of an IPv6 atomic fragment, a Fragment header with
//     offset 0 and no more fragments (RFC 6946), which leaves as a whole
//     packet: the next id from the IPv6 fragment generator, as every
//     fragment of a datagram the reassembler completes gets
//     (ip_ipv6_fragment.go). Stacks number fragments from a counter, so the
//     stack's id would link a device's datagrams as an IPv4 id would.
//
// None of these values comes from a device, client or destination id.

import (
	cryptorand "crypto/rand"
	"encoding/binary"
)

// The IPv4 flags and fragment offset field (bytes 6 and 7).
const (
	ipv4FlagDontFragment         = uint16(0x4000)
	ipv4FlagsMoreFragmentsOffset = uint16(0x3fff)
)

// A fresh TCP timestamp offset from crypto/rand (RFC 7323 section 5.4).
func newTcpTimestampOffset() uint32 {
	var b [4]byte
	// never returns an error since go 1.24: a failing source crashes the program
	cryptorand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

// Scrubs one packet that the device sends, in place, after the NAT rewrote
// it: the IPv4 identification or the IPv6 flow label, and when the packet is
// a TCP segment, each TSval it carries, by its flow's timestamp offset.
func tunnelScrubEgress(packet []byte, timestampOffset uint32, ipv4Id uint16) {
	tcp, ok := tunnelScrubTcp(packet, true, ipv4Id)
	if !ok {
		return
	}
	headerByteCount := int(tcp[12]>>4) * 4
	for index := tcpTimestampOptionIndex(tcp, headerByteCount, 0); 0 <= index; index = tcpTimestampOptionIndex(tcp, headerByteCount, index+10) {
		value := binary.BigEndian.Uint32(tcp[index+2 : index+6])
		setTcpUint32(tcp, index+2, value+timestampOffset)
	}
}

// Restores one TCP segment that a provider sends to a flow of the device, in
// place, before the device reads it: each TSecr it carries, by the flow's
// timestamp offset. TSecr holds an echo only when ACK is set (RFC 7323
// section 3.2), and zero is how a stack says it has nothing to echo.
func tunnelScrubIngress(packet []byte, timestampOffset uint32) {
	tcp, ok := tunnelScrubTcp(packet, false, 0)
	if !ok || tcp[13]&tcpFlagAck == 0 {
		return
	}
	headerByteCount := int(tcp[12]>>4) * 4
	for index := tcpTimestampOptionIndex(tcp, headerByteCount, 0); 0 <= index; index = tcpTimestampOptionIndex(tcp, headerByteCount, index+10) {
		if echo := binary.BigEndian.Uint32(tcp[index+6 : index+10]); echo != 0 {
			setTcpUint32(tcp, index+6, echo-timestampOffset)
		}
	}
}

// The TCP segment of an unfragmented packet. On egress it also scrubs the IP
// header of any packet: the IPv4 identification, or the IPv6 flow label and an
// atomic fragment's identification.
func tunnelScrubTcp(packet []byte, egress bool, ipv4Id uint16) (tcp []byte, ok bool) {
	if len(packet) == 0 {
		return
	}
	switch packet[0] >> 4 {
	case 4:
		if len(packet) < Ipv4HeaderSizeWithoutExtensions {
			return
		}
		headerByteCount := int(packet[0]&0x0f) * 4
		totalByteCount := int(binary.BigEndian.Uint16(packet[2:4]))
		if headerByteCount < Ipv4HeaderSizeWithoutExtensions || totalByteCount < headerByteCount || len(packet) < totalByteCount {
			return
		}
		flags := binary.BigEndian.Uint16(packet[6:8])
		if flags&ipv4FlagsMoreFragmentsOffset != 0 {
			// a fragment keeps the id of its group (ip_fragment.go)
			return
		}
		if egress {
			scrubIpv4Identification(packet[:headerByteCount], flags, ipv4Id)
		}
		if ipProtocolNumber(packet[9]) != ipProtocolNumberTcp {
			return
		}
		tcp = packet[headerByteCount:totalByteCount]
	case 6:
		if len(packet) < Ipv6HeaderSize {
			return
		}
		if egress {
			// traffic class (DSCP and ECN) is kept
			packet[1] &= 0xf0
			packet[2] = 0
			packet[3] = 0
		}
		walk, walkOk := walkIpv6ExtensionHeaders(packet)
		if !walkOk {
			return
		}
		if egress && walk.fragmentPresent && !walk.fragmented {
			// An atomic fragment (offset 0, no more fragments; RFC 6946)
			// leaves as a whole packet, with the identification its stack
			// chose. It takes one from the keyed permutation that names every
			// datagram the fragment gate completes (ip_ipv6_fragment.go), so
			// the stack's never shows. No checksum covers the Fragment header.
			at := walk.fragment.headerOffset + 4
			binary.BigEndian.PutUint32(packet[at:at+4], nextIpv6FragmentIdentification())
		}
		if walk.fragmented || walk.nextHeader != ipProtocolNumberTcp {
			return
		}
		tcp = packet[walk.transportOffset:walk.payloadEnd]
	default:
		return
	}
	if len(tcp) < TcpHeaderSizeWithoutExtensions {
		return
	}
	if headerByteCount := int(tcp[12]>>4) * 4; headerByteCount < TcpHeaderSizeWithoutExtensions || len(tcp) < headerByteCount {
		return
	}
	ok = true
	return
}

// Rewrites the identification of an unfragmented IPv4 datagram and repairs
// the header checksum: zero under DF, else id, the next of the datagram's
// flow's. `header` is the IPv4 header with its options.
func scrubIpv4Identification(header []byte, flags uint16, id uint16) {
	if flags&ipv4FlagDontFragment != 0 {
		id = 0
	}
	setIpv4Identification(header, id)
}

// Sets an IPv4 header's identification and repairs its checksum. `header` is
// the IPv4 header with its options.
func setIpv4Identification(header []byte, id uint16) {
	if id == binary.BigEndian.Uint16(header[4:6]) {
		return
	}
	var old [2]byte
	copy(old[:], header[4:6])
	binary.BigEndian.PutUint16(header[4:6], id)
	binary.BigEndian.PutUint16(header[10:12], incrementalChecksum(binary.BigEndian.Uint16(header[10:12]), old[:], header[4:6]))
}

// The index in `tcp` of the first well-formed timestamp option (kind 8,
// length 10) at or after option index `from`, or -1. The walk follows
// parseTcpOptions: an end of options or a malformed length ends it.
func tcpTimestampOptionIndex(tcp []byte, headerByteCount int, from int) int {
	for index := TcpHeaderSizeWithoutExtensions; index < headerByteCount; {
		switch tcp[index] {
		case 0:
			return -1
		case 1:
			index += 1
			continue
		}
		if headerByteCount < index+2 {
			return -1
		}
		optionByteCount := int(tcp[index+1])
		if optionByteCount < 2 || headerByteCount < index+optionByteCount {
			return -1
		}
		if from <= index && tcp[index] == 8 && optionByteCount == 10 {
			return index
		}
		index += optionByteCount
	}
	return -1
}

// Writes `value` at `tcp[index:index+4]` and repairs the TCP checksum with
// incrementalChecksum. An option can start at an odd index, so the repair
// covers the aligned words around the field.
func setTcpUint32(tcp []byte, index int, value uint32) {
	start := index &^ 1
	end := (index + 5) &^ 1
	var old [6]byte
	n := copy(old[:], tcp[start:end])
	binary.BigEndian.PutUint32(tcp[index:index+4], value)
	binary.BigEndian.PutUint16(tcp[16:18], incrementalChecksum(binary.BigEndian.Uint16(tcp[16:18]), old[:n], tcp[start:end]))
}

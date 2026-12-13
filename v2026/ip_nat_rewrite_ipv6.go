package connect

// In-place IPv6 address substitution for NAT, with incremental checksum
// repair: the IPv6 counterpart of ip_nat_rewrite.go, for the tunnel nat
// (tunnel_nat.go).
//
// IPv6 has no header checksum, but each upper-layer checksum covers a
// pseudo-header with both addresses (RFC 8200 8.1), so a rewrite repairs the
// checksum of the upper-layer header the packet carries: TCP, UDP, UDP-Lite,
// DCCP, ICMPv6, and the Mobility and HIP headers, which end the chain (their
// next header is always "no next header"). A zero UDP checksum is invalid on
// IPv6 rather than "not computed", so it is repaired like any other value.
//
// The extension chain is walked to the upper-layer header. A fragment other
// than the first carries none, so only its address changes; the first carries
// it whole (RFC 7112). A Routing header with segments left puts the final
// destination in the pseudo-header, so a destination rewrite leaves the
// upper-layer checksum alone. An ICMPv6 error (types 1 to 4) quotes the packet
// that caused it, and the quote follows the mapping too, validated before
// anything changes.

import (
	"bytes"
	"encoding/binary"
	"net/netip"
)

// Fixed in the IPv6 base header; extension headers follow it.
const (
	ipv6SourceOffset      = 8
	ipv6DestinationOffset = 24
)

// RewriteIpv6Source replaces an IPv6 packet's source address in place and
// repairs the upper-layer checksum where the packet carries it. Reports
// whether the packet was rewritten.
//
// Returns false only when the packet is structurally unusable: too short, not
// IPv6, shorter than its payload length, an extension header truncated, or an
// upper-layer header too short for its checksum. Nothing is changed then. A
// caller that drops on false is correct; one that forwards on false forwards
// the old address.
func RewriteIpv6Source(packet []byte, source netip.Addr) bool {
	return rewriteIpv6Addr(packet, ipv6SourceOffset, source, 0)
}

// RewriteIpv6Destination is the return-path counterpart of
// `RewriteIpv6Source`. For an ICMPv6 error it also restores the quoted
// packet's source, so the receiving socket can recognize its failed packet.
func RewriteIpv6Destination(packet []byte, destination netip.Addr) bool {
	return rewriteIpv6Addr(packet, ipv6DestinationOffset, destination, ipv6SourceOffset)
}

// What a rewrite needs from an IPv6 header chain.
type ipv6NatHeaders struct {
	// the upper-layer protocol, or the header the walk stopped at
	protocol ipProtocolNumber
	// where `protocol` starts
	transportOffset int
	// a fragment other than the first, with no upper-layer header
	laterFragment bool
	// a Routing header with segments left: the pseudo-header holds the final
	// destination, not the base header's
	routingSegmentsLeft bool
}

// Walks the extension chain of packet[:end], stopping at the upper-layer
// header. ok is false when a header is truncated or the chain is longer than
// ipv6MaxExtensionHeaderCount. end may be shorter than the payload length, for
// an ICMPv6 error's quote. Allocation free.
func walkIpv6NatHeaders(packet []byte, end int) (headers ipv6NatHeaders, ok bool) {
	nextHeader := packet[6]
	offset := Ipv6HeaderSize
	for range ipv6MaxExtensionHeaderCount {
		switch nextHeader {
		case ipv6NextHeaderHopByHop,
			ipv6NextHeaderRouting,
			ipv6NextHeaderDestinationOptions,
			ipv6NextHeaderShim6:
			// next header, then length in 8-octet units past the first 8
			if end < offset+8 {
				return
			}
			headerByteCount := (int(packet[offset+1]) + 1) * 8
			if end < offset+headerByteCount {
				return
			}
			if nextHeader == ipv6NextHeaderRouting && packet[offset+3] != 0 {
				headers.routingSegmentsLeft = true
			}
			nextHeader = packet[offset]
			offset += headerByteCount
		case ipv6NextHeaderAuthentication:
			// rfc 4302: length in 4-octet units minus 2
			if end < offset+8 {
				return
			}
			headerByteCount := (int(packet[offset+1]) + 2) * 4
			if end < offset+headerByteCount {
				return
			}
			nextHeader = packet[offset]
			offset += headerByteCount
		case ipv6NextHeaderFragment:
			if end < offset+ipv6FragmentHeaderSize {
				return
			}
			fragmentOffset := binary.BigEndian.Uint16(packet[offset+2:offset+4]) &^ 0x7
			nextHeader = packet[offset]
			offset += ipv6FragmentHeaderSize
			if fragmentOffset != 0 {
				headers.protocol = ipProtocolNumber(nextHeader)
				headers.transportOffset = offset
				headers.laterFragment = true
				return headers, true
			}
		default:
			headers.protocol = ipProtocolNumber(nextHeader)
			headers.transportOffset = offset
			return headers, true
		}
	}
	return
}

// The offset of the pseudo-header checksum in an upper-layer header, or false
// for a protocol whose checksum does not cover the addresses (ESP, AH, GRE,
// SCTP's CRC32c, Shim6) or that has none.
func ipv6NatChecksumOffset(protocol ipProtocolNumber) (int, bool) {
	switch protocol {
	case ipProtocolNumberTcp:
		return 16, true
	case ipProtocolNumberUdp, ipProtocolNumberUdpLite, ipProtocolNumberDccp:
		return 6, true
	case ipProtocolNumberIcmp6:
		return 2, true
	case ipv6NextHeaderMobility, ipv6NextHeaderHostIdentity:
		// rfc 6275 6.1.1, rfc 7401 5.1.1
		return 4, true
	}
	return 0, false
}

// Applies an address change to the checksum at checksum[0:2]. A computed zero
// UDP or UDP-Lite checksum is sent as all ones (RFC 768, RFC 3828).
func repairIpv6Checksum(protocol ipProtocolNumber, checksum []byte, prior []byte, next []byte) {
	updated := incrementalChecksum(binary.BigEndian.Uint16(checksum), prior, next)
	if updated == 0 && (protocol == ipProtocolNumberUdp || protocol == ipProtocolNumberUdpLite) {
		updated = 0xffff
	}
	binary.BigEndian.PutUint16(checksum, updated)
}

// Rewrites the address at offset. A nonzero quoteOffset names the field of an
// ICMPv6 error's quoted header that holds the same address and follows it: the
// quoted source when the destination changes on return, the quoted
// destination when a sender's source changes (tunnel_nat.go).
func rewriteIpv6Addr(packet []byte, offset int, addr netip.Addr, quoteOffset int) bool {
	if len(packet) < Ipv6HeaderSize || packet[0]>>4 != 6 || !addr.Is6() || addr.Is4In6() {
		return false
	}
	end := Ipv6HeaderSize + int(binary.BigEndian.Uint16(packet[4:6]))
	if len(packet) < end {
		return false
	}
	headers, ok := walkIpv6NatHeaders(packet, end)
	if !ok {
		return false
	}

	next := addr.As16()
	var prior [16]byte
	copy(prior[:], packet[offset:offset+16])
	if prior == next {
		return true
	}

	checksumAt := -1
	if !headers.laterFragment {
		if checksumOffset, ok := ipv6NatChecksumOffset(headers.protocol); ok {
			if end < headers.transportOffset+checksumOffset+2 {
				return false
			}
			// the source is always in the pseudo-header; the destination is
			// unless a routing header still names the final destination
			if offset == ipv6SourceOffset || !headers.routingSegmentsLeft {
				checksumAt = headers.transportOffset + checksumOffset
			}
		}
		if quoteOffset != 0 && headers.protocol == ipProtocolNumberIcmp6 &&
			!rewriteIpv6IcmpErrorQuote(packet[headers.transportOffset:end], quoteOffset, prior[:], next[:]) {
			return false
		}
	}

	copy(packet[offset:offset+16], next[:])
	if 0 <= checksumAt {
		repairIpv6Checksum(headers.protocol, packet[checksumAt:checksumAt+2], prior[:], next[:])
	}
	return true
}

// Follows an address change into an ICMPv6 error's quote: the quoted header's
// field at quoteOffset must hold prior, and becomes next, with the quoted
// upper-layer checksum when the quote reaches it, and the ICMPv6 checksum for
// both. The quote is as much of the packet as fit, so its own payload length
// may run past it. Validates before changing anything; anything but an error
// passes untouched.
func rewriteIpv6IcmpErrorQuote(icmp []byte, quoteOffset int, prior []byte, next []byte) bool {
	switch icmp[0] {
	case 1, 2, 3, 4: // destination unreachable, packet too big, time exceeded, parameter problem
	default:
		return true
	}
	if len(icmp) < 8+Ipv6HeaderSize {
		return false
	}
	quote := icmp[8:]
	if quote[0]>>4 != 6 || !bytes.Equal(quote[quoteOffset:quoteOffset+16], prior) {
		return false
	}
	quoteEnd := min(len(quote), Ipv6HeaderSize+int(binary.BigEndian.Uint16(quote[4:6])))
	checksumAt := -1
	var quoteProtocol ipProtocolNumber
	if headers, ok := walkIpv6NatHeaders(quote, quoteEnd); ok && !headers.laterFragment &&
		(quoteOffset == ipv6SourceOffset || !headers.routingSegmentsLeft) {
		if checksumOffset, ok := ipv6NatChecksumOffset(headers.protocol); ok &&
			headers.transportOffset+checksumOffset+2 <= quoteEnd {
			checksumAt = headers.transportOffset + checksumOffset
			quoteProtocol = headers.protocol
		}
	}

	icmpChecksum := incrementalChecksum(binary.BigEndian.Uint16(icmp[2:4]), prior, next)
	copy(quote[quoteOffset:quoteOffset+16], next)
	if 0 <= checksumAt {
		var before [2]byte
		copy(before[:], quote[checksumAt:checksumAt+2])
		repairIpv6Checksum(quoteProtocol, quote[checksumAt:checksumAt+2], prior, next)
		icmpChecksum = incrementalChecksum(icmpChecksum, before[:], quote[checksumAt:checksumAt+2])
	}
	binary.BigEndian.PutUint16(icmp[2:4], icmpChecksum)
	return true
}

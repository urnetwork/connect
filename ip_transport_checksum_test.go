// Independently checks the NAT's transport checksums, including precisely the
// header and bytes the production TCP return packet builder emits.
package connect

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"testing"
)

// Builds the distinct wire pseudo headers and adds each big-endian word with
// an immediate carry, independently of the production partial-sum algorithm.
func referenceNatTransportChecksum(kind ipProtocolNumber, sourceIp, destinationIp net.IP, transport []byte) uint16 {
	var pseudoHeader [40]byte
	headerSize := len(pseudoHeader)
	switch len(sourceIp) {
	case net.IPv4len:
		headerSize = 12
		copy(pseudoHeader[0:4], sourceIp)
		copy(pseudoHeader[4:8], destinationIp)
		pseudoHeader[9] = byte(kind)
		binary.BigEndian.PutUint16(pseudoHeader[10:12], uint16(len(transport)))
	case net.IPv6len:
		copy(pseudoHeader[0:16], sourceIp)
		copy(pseudoHeader[16:32], destinationIp)
		binary.BigEndian.PutUint32(pseudoHeader[32:36], uint32(len(transport)))
		pseudoHeader[39] = byte(kind)
	}
	message := append(pseudoHeader[:headerSize:headerSize], transport...)
	var sum uint32
	for i, value := range message {
		word := uint32(value)
		if i%2 == 0 {
			word <<= 8
		}
		sum += word
		if sum > math.MaxUint16 {
			sum -= math.MaxUint16
		}
	}
	return ^uint16(sum)
}

// Inputs are the reserved documentation addresses in their exact wire width.
func natChecksumAddresses(version int) (sourceIp, destinationIp net.IP) {
	if version == 4 {
		return net.IPv4(192, 0, 2, 11).To4(), net.IPv4(198, 51, 100, 53).To4()
	}
	return net.ParseIP("2001:db8:12::11").To16(), net.ParseIP("2001:db8:34::53").To16()
}

// Word boundaries, unaligned spans, odd tails, zero, and carry-heavy input
// must agree with the independent oracle in both protocol families.
func TestNatTransportChecksumMatchesWirePseudoHeader(t *testing.T) {
	for _, protocol := range []struct {
		version int
		kind    ipProtocolNumber
	}{
		{version: 4, kind: ipProtocolNumberTcp},
		{version: 4, kind: ipProtocolNumberUdp},
		{version: 6, kind: ipProtocolNumberTcp},
		{version: 6, kind: ipProtocolNumberUdp},
		{version: 6, kind: ipProtocolNumberIcmp6},
	} {
		sourceIp, destinationIp := natChecksumAddresses(protocol.version)
		zeroChecksum := make([]byte, 2)
		binary.BigEndian.PutUint16(zeroChecksum, referenceNatTransportChecksum(protocol.kind, sourceIp, destinationIp, zeroChecksum))
		if got := transportChecksum(protocol.kind, sourceIp, destinationIp, zeroChecksum); got != 0 {
			t.Fatalf("IPv%d protocol %d: checksum %04x where the folded sum should be all ones", protocol.version, protocol.kind, got)
		}
		for _, size := range []int{0, 1, 7, 8, 9, 15, 16, 17, 31, 32, 33, 63, 64, 65, 1239, 1240, 1260, math.MaxUint16} {
			storage := make([]byte, size+7)
			for offset := range 8 {
				transport := storage[offset : offset+size]
				for _, fill := range []byte{0, 1, 0xff} {
					for i := range transport {
						transport[i] = fill
						if fill == 1 {
							transport[i] = byte(i*37 + 11)
						}
					}
					want := referenceNatTransportChecksum(protocol.kind, sourceIp, destinationIp, transport)
					if got := transportChecksum(protocol.kind, sourceIp, destinationIp, transport); got != want {
						t.Fatalf("IPv%d protocol %d: len %d, offset %d, fill %x: checksum %04x, want %04x",
							protocol.version, protocol.kind, size, offset, fill, got, want)
					}
				}
			}
		}
	}
}

// The live NAT return builder keeps the wire checksum, advertised TCP header,
// payload, and single pooled owner across odd and MTU-sized data.
func TestNatTcpReturnPacketsKeepTheirWireChecksum(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		sourceIp, destinationIp := natChecksumAddresses(version)
		ipHeaderSize := Ipv4HeaderSizeWithoutExtensions
		if version == 6 {
			ipHeaderSize = Ipv6HeaderSize
		}
		for _, timestamp := range []bool{false, true} {
			state := ConnectionState{
				ipVersion:       version,
				sourceIp:        sourceIp,
				destinationIp:   destinationIp,
				sourcePort:      42000,
				destinationPort: 443,
				enableTimestamp: timestamp,
			}
			headerSize := TcpHeaderSizeWithoutExtensions
			if timestamp {
				headerSize += tcpTimestampOptionByteCount
			}
			for _, size := range []int{0, 65, DefaultMtu - ipHeaderSize - headerSize} {
				payload := bytes.Repeat([]byte{0x3c}, size)
				packet := state.tcpPacket(tcpFlagAck, 17, payload)
				transport := packet[ipHeaderSize:]
				wireChecksum := referenceNatTransportChecksum(ipProtocolNumberTcp, destinationIp, sourceIp, transport)
				match := int(transport[12]>>4)*4 == headerSize && bytes.Equal(transport[headerSize:], payload)
				returned := MessagePoolReturn(packet)
				if wireChecksum != 0 || !match || !returned {
					t.Errorf("IPv%d timestamp=%t payload %d: checksum residue %04x, matching frame=%t, pooled=%t",
						version, timestamp, size, wireChecksum, match, returned)
				}
			}
		}
	}
}

// Measures production pseudo-header plus segment work for ACKs, short
// payloads, and a full-size tunnel packet in both IP families.
func BenchmarkNatTransportChecksum(b *testing.B) {
	for _, version := range []int{4, 6} {
		sourceIp, destinationIp := natChecksumAddresses(version)
		ipHeaderSize := Ipv4HeaderSizeWithoutExtensions
		if version == 6 {
			ipHeaderSize = Ipv6HeaderSize
		}
		for _, size := range []int{20, 32, 65, DefaultMtu - ipHeaderSize} {
			b.Run(fmt.Sprintf("ipv%d/%d", version, size), func(b *testing.B) {
				packet := bytes.Repeat([]byte{0x3c}, ipHeaderSize+size)
				transport := packet[ipHeaderSize:]
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					transportChecksum(ipProtocolNumberTcp, sourceIp, destinationIp, transport)
				}
			})
		}
	}
}

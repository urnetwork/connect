package connect

import (
	"encoding/binary"
	"math/rand/v2"
	"net"
	"testing"
)

// The byte-pair sum checksumAdd used before: the oracle.
func checksumAddPairwise(sum uint32, b []byte) uint32 {
	for ; 1 < len(b); b = b[2:] {
		sum += uint32(binary.BigEndian.Uint16(b))
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	return sum
}

func transportChecksumPairwise(ipProtocol ipProtocolNumber, source net.IP, destination net.IP, transport []byte) uint16 {
	sum := checksumAddPairwise(checksumAddPairwise(0, source), destination) + uint32(ipProtocol) + uint32(len(transport))
	return checksumFinish(checksumAddPairwise(sum, transport))
}

// Every length to 2 KiB and random ones to 64 KiB at eight alignments, random
// bytes after random sums, all-zero and all-ones bytes, alone and under v4/v6
// tcp, udp and icmpv6 pseudo headers: every checksum the NAT writes.
func TestChecksumMatchesPairwiseSum(t *testing.T) {
	r := rand.New(rand.NewPCG(1071, 1624))
	backing, addresses := make([]byte, 8+65535), make([]byte, 32)
	for k := range 2048 + 64 {
		n := k
		if 2048 <= k {
			n = r.IntN(65536)
		}
		for offset := range 8 + 2 {
			b, sum := backing[offset%8:offset%8+n], r.Uint32N(1<<21)
			for i := range b {
				b[i] = byte(r.Uint32())
				if 8 <= offset {
					b[i], sum = byte(0xff*(offset-8)), 0
				}
			}
			for i := range addresses {
				addresses[i] = byte(r.Uint32())
			}
			size := 4 + 12*(offset&1)
			source, destination := net.IP(addresses[:size]), net.IP(addresses[16:16+size])
			protocol := []ipProtocolNumber{ipProtocolNumberTcp, ipProtocolNumberUdp, ipProtocolNumberIcmp6}[k%3]
			if checksumFinish(checksumAdd(sum, b)) != checksumFinish(checksumAddPairwise(sum, b)) ||
				transportChecksum(protocol, source, destination, b) != transportChecksumPairwise(protocol, source, destination, b) {
				t.Fatal(n, offset, sum, size, protocol)
			}
		}
	}
}

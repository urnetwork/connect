package connect

import (
	"context"
	"fmt"
	"testing"
)

// A channel's accounting of a SYN-bearing group from its admission to its
// completion: the connect offer, its evidence clock and, with the
// no-receive-syn destination bar, the destination scalar the offer carries and
// the attempt's distinct-destination count. Each group is a SYN to a fresh
// destination port, so every offer is new evidence of the same attempt;
// Transfer's queue is an immediate seam that completes each group at once.
// A data group (no SYN) is the control: the bar must leave it untouched. A
// CPU/allocation microbenchmark, not a network-performance claim.
func BenchmarkConnectSynSendAccounting(b *testing.B) {
	for _, packet := range []string{"syn", "data"} {
		for _, destinations := range []int{1, 4} {
			b.Run(fmt.Sprintf("packet=%s/destinations=%d", packet, destinations), func(b *testing.B) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				channel := newPacketTransferTestChannel()
				channel.ctx = ctx
				channel.sendTransferForTest = func(completed func(error)) (bool, error) {
					completed(nil)
					return true, nil
				}
				flags := byte(tcpFlagAck)
				if packet == "syn" {
					flags = tcpFlagSyn
				}
				templates := make([][]byte, destinations)
				paths := make([]*IpPath, destinations)
				for i := range destinations {
					path := icmpTcpTestPath(4)
					path.DestinationPort = 1000 + i
					templates[i] = ipOosTcpPacketSequence(path, flags, 100, nil)
					parsed, err := ParseIpPath(templates[i])
					if err != nil || parsed.Syn != (packet == "syn") {
						b.Fatalf("benchmark packet metadata does not match its template: %v", err)
					}
					paths[i] = parsed
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					index := i % destinations
					group := &parsedPacketGroup{
						packets:   []parsedPacket{{packet: MessagePoolCopy(templates[index]), ipPath: paths[index]}},
						ipPath:    paths[index],
						byteCount: ByteCount(len(templates[index])),
					}
					if accepted, err := channel.SendGroupDetailedWithAck(group, 0, true); !accepted || err != nil {
						b.Fatalf("admission failed: %v", err)
					}
					MessagePoolReturn(group.packets[0].packet)
				}
			})
		}
	}
}

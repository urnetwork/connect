package connect

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The per-flow send path with its channel accounting, for an ordinary flow
// and for a flow pinned to one exit (a measurement, which books no evidence;
// ip_remote_multi_client_exit_pin.go). Fresh parsed packets and group
// descriptors, the real collapse gate, the MultiClient accounting, raw frame
// construction and the completion closure, with Transfer's queue an immediate
// ownership-taking seam that completes each group at once. The ordinary flow's
// cost is what the measurement exemption must leave unchanged: it reads one
// field of a flow the path already holds, with no lock or allocation. A
// CPU/allocation microbenchmark, not a network-performance claim.
func BenchmarkFlowSendAccounting(b *testing.B) {
	for _, flow := range []string{"ordinary", "pinned"} {
		for _, count := range []int{1, 8} {
			b.Run(fmt.Sprintf("flow=%s/packets=%d", flow, count), func(b *testing.B) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				settings := DefaultMultiClientSettings()
				settings.TcpCollapsePrevention = true
				settings.ProtocolVersion = DefaultProtocolVersion
				parent := &RemoteUserNatMultiClient{ctx: ctx, settings: settings, log: NewNoopLogger()}
				update := newMultiClientChannelUpdate(ctx, nil)
				defer update.Close()
				update.exitPinned = flow == "pinned"
				selected := newPacketTransferTestChannel()
				selected.ctx, selected.settings = ctx, settings
				update.client.Store(selected)
				parent.sendClientPathForTest = func(_ *IpPath, _ flowPin, cb func(*multiClientChannelUpdate, *multiClientChannel)) {
					cb(update, selected)
				}
				var owned []parsedPacket
				selected.sendTransferForTest = func(completed func(error)) (bool, error) {
					completed(nil)
					for _, packet := range owned {
						MessagePoolReturn(packet.packet)
					}
					return true, nil
				}
				paths := make([]IpPath, count)
				path := icmpTcpTestPath(4)
				template := ipOosTcpPacketSequence(path, tcpFlagAck, 100, []byte{1})
				parsedPath, err := ParseIpPath(template)
				if err != nil || parsedPath == nil || parsedPath.Syn || !parsedPath.Ack {
					b.Fatalf("healthy TCP benchmark metadata does not match its ACK-only template: %v", err)
				}
				for i := range paths {
					paths[i] = *parsedPath
				}
				source := SourceId(NewId())
				sequence := uint32(100)
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					owned = make([]parsedPacket, count)
					for i := range owned {
						packet := MessagePoolCopy(template)
						binary.BigEndian.PutUint32(packet[24:28], sequence)
						paths[i].SequenceNumber = sequence
						sequence++
						owned[i] = parsedPacket{packet: packet, ipPath: &paths[i], payload: packet[len(packet)-1:]}
					}
					group := &parsedPacketGroup{packets: owned, ipPath: &paths[0], byteCount: ByteCount(len(template) * count)}
					if !parent.sendParsedPacketGroup(source, protocol.ProvideMode_Network, group, 0) {
						b.Fatal("new contiguous data admission failed")
					}
				}
			})
		}
	}
}

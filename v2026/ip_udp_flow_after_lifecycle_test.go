package connect

import (
	"context"
	"net"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A UDP buffer whose context has ended opens no flow. Its shared flows'
// lifecycle worker removes every flow as the context ends and then stops, so
// a flow opened after that sweep stayed in the index, and its claim was never
// given back. The local nat's send shard may still hand a buffer a packet
// after its context ends: the shard's wait picks a queued packet or the end
// at random.
func TestUdpFlowAfterItsBufferEndedOpensNone(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	budget := NewTransferMemoryBudget(mib(1))
	settings := DefaultUdpBufferSettingsWithBufferSize(4)
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = budget
	settings.SocketReadShardCount = 1
	settings.SharedSocketLifecycle = true
	settings.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp4", upstream.LocalAddr().String())
	}}
	buffer := NewUdp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings)
	send := func(sourcePort uint16) bool {
		packet := MessagePoolGet(32)
		udp := &parsedUdp{
			sourceIp:        net.IPv4(192, 0, 2, 2).To4(),
			destinationIp:   net.IPv4(203, 0, 113, 89).To4(),
			ttl:             64,
			sourcePort:      sourcePort,
			destinationPort: 443,
			payload:         packet[:2],
		}
		success, _ := buffer.send(SourceId(NewId()), protocol.ProvideMode_Network, udp, 0, packet)
		if !success {
			MessagePoolReturn(packet)
		}
		return success
	}

	// the first flow starts the lifecycle worker
	if !send(42000) {
		t.Fatal("the buffer refused the first flow's datagram")
	}
	cancel()
	// the worker's last sweep is done
	buffer.sharedLifecycleWaitGroup.Wait()
	if send(42001) {
		t.Error("the ended buffer took a new flow's datagram")
	}
	buffer.waitForLifecycle()
	if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
		t.Fatalf("the ended buffer's charges did not balance: %+v", stats)
	}
}

package connect

import (
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A call through a phone comes through while a dozen downloads go through it too. The memory
// of what waits is counted, and given back.
func TestCallComesThroughWhileOthersDownload(t *testing.T) {
	assertMessagePoolOwnership(t)
	const acknowledgementCount = 70
	port, stop := startUdpLoopbackEcho(t, 4)
	defer stop()
	budget := NewTransferMemoryBudget(mib(2))
	nat := newNatProviderMemoryNat(t, budget)
	handling, goOn := make(chan struct{}), make(chan struct{})
	handled := 0
	nat.beforeSendPacketForTest = func(*SendPacket) {
		if handled += 1; handled == 1 {
			close(handling)
			<-goOn
		}
	}
	came := make(chan struct{}, 1)
	nat.AddReceivePacketCallback(func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {
		select {
		case came <- struct{}{}:
		default:
		}
	})
	source := SourceId(NewId())
	counted := budget.CountedByteCount()
	acknowledge := func(index int) {
		path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1).To4(), SourcePort: 40000 + index%12,
			DestinationIp: net.IPv4(203, 0, 113, 1).To4(), DestinationPort: 443}
		packet := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, uint32(100+index), nil))
		if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, 0) {
			MessagePoolReturn(packet)
			t.Errorf("acknowledgement %d was refused", index)
		}
	}
	acknowledge(0)
	<-handling
	for index := range acknowledgementCount {
		acknowledge(1 + index)
	}
	if waiting := budget.CountedByteCount() - counted; waiting < acknowledgementCount*smallPacketPoolSize {
		t.Errorf("%d bytes are counted for %d acknowledgements that wait", waiting, acknowledgementCount)
	}
	path := udpTestPath(4)
	path.DestinationIp, path.DestinationPort = net.IPv4(127, 0, 0, 1), int(port)
	packet := MessagePoolCopy(ipOosUdpPacket(path, make([]byte, 240)))
	if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, 0) {
		MessagePoolReturn(packet)
		t.Error("the call's packet was refused")
	}
	close(goOn)
	select {
	case <-came:
	case <-time.After(5 * time.Second):
		t.Error("the call's packet did not come to the other end and back")
	}
	for end := time.Now().Add(5 * time.Second); budget.CountedByteCount() != counted && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if left := budget.CountedByteCount() - counted; left != 0 {
		t.Errorf("%d bytes stay counted after the last one left", left)
	}
}

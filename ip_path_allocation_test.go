package connect

import (
	"context"
	"net"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

var ipPathAllocationSink *IpPath
var ipPathPortAllocationSink int

func TestTcpAckOnlyPacketClassificationIsAllocationFree(t *testing.T) {
	path := &IpPath{
		Version:           4,
		Protocol:          IpProtocolTcp,
		SourceIp:          net.IPv4(10, 0, 0, 2).To4(),
		SourcePort:        47001,
		DestinationIp:     net.IPv4(203, 0, 113, 10).To4(),
		DestinationPort:   443,
		SequenceNumber:    100,
		AckSequenceNumber: 200,
		Ack:               true,
	}
	ack := ipOosTcpPacket(path, tcpFlagAck, nil)
	if !IsTcpAckOnlyPacket(ack) {
		t.Fatal("pure TCP ACK was not classified as ACK-only")
	}
	for name, packet := range map[string][]byte{
		"payload":   ipOosTcpPacket(path, tcpFlagAck|tcpFlagPsh, []byte("data")),
		"syn":       ipOosTcpPacket(path, tcpFlagSyn|tcpFlagAck, nil),
		"fin":       ipOosTcpPacket(path, tcpFlagFin|tcpFlagAck, nil),
		"rst":       ipOosTcpPacket(path, tcpFlagRst|tcpFlagAck, nil),
		"udp":       testingUdp4Packet("10.0.0.2", "203.0.113.10", 443, nil),
		"malformed": {0x45},
	} {
		if IsTcpAckOnlyPacket(packet) {
			t.Fatalf("%s packet was classified as ACK-only", name)
		}
	}
	if allocations := testing.AllocsPerRun(1000, func() {
		if !IsTcpAckOnlyPacket(ack) {
			panic("ACK-only classification changed")
		}
	}); allocations != 0 {
		t.Fatalf("ACK-only classification allocated %.0f objects, want 0", allocations)
	}
}

func TestBorrowedIpPathAvoidsAddressAllocations(t *testing.T) {
	packet := testingUdp4Packet("10.0.0.1", "203.0.113.7", 443, []byte("payload"))

	ownedAllocs := testing.AllocsPerRun(1000, func() {
		ipPath, _, err := ParseIpPathWithPayload(packet)
		if err != nil {
			panic(err)
		}
		ipPathAllocationSink = ipPath
	})
	borrowedAllocs := testing.AllocsPerRun(1000, func() {
		var ipPath IpPath
		if _, err := parseIpPathWithPayloadBorrowed(packet, &ipPath); err != nil {
			panic(err)
		}
		ipPathPortAllocationSink = ipPath.DestinationPort
	})

	if borrowedAllocs != 0 {
		t.Fatalf("borrowed IP path allocated %.0f times, want 0", borrowedAllocs)
	}
	if ownedAllocs <= borrowedAllocs {
		t.Fatalf("borrowed IP path did not reduce allocations: owned=%.0f borrowed=%.0f",
			ownedAllocs, borrowedAllocs)
	}

	var borrowed IpPath
	if _, err := parseIpPathWithPayloadBorrowed(packet, &borrowed); err != nil {
		t.Fatal(err)
	}
	if !borrowed.SourceIp.Equal(net.ParseIP("10.0.0.1")) ||
		!borrowed.DestinationIp.Equal(net.ParseIP("203.0.113.7")) {
		t.Fatalf("unexpected borrowed path: %s -> %s", borrowed.SourceIp, borrowed.DestinationIp)
	}
}

func TestMultiClientFlowPathOwnsBorrowedPacketAddresses(t *testing.T) {
	packet := testingUdp4Packet("10.0.0.1", "203.0.113.7", 443, []byte("payload"))
	var borrowed IpPath
	if _, err := parseIpPathWithPayloadBorrowed(packet, &borrowed); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	update := newMultiClientChannelUpdate(ctx, &borrowed)
	defer func() {
		update.Close()
		cancel()
	}()

	for i := range packet {
		packet[i] = 0
	}
	if !update.ipPath.SourceIp.Equal(net.ParseIP("10.0.0.1")) ||
		!update.ipPath.DestinationIp.Equal(net.ParseIP("203.0.113.7")) {
		t.Fatalf("retained flow path aliases packet storage: %s -> %s",
			update.ipPath.SourceIp, update.ipPath.DestinationIp)
	}
}

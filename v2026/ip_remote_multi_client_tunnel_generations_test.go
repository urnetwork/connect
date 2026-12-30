package connect

// Two connections of one tuple in one device batch, through a real multi
// client and its tunnel nat: a stack that reuses a port for a new connection
// to the same remote right after the last one ended, so that the last one's
// final segment and the new SYN are read together. The batch splits at the
// new SYN (splitAffinitySynGroups), and the nat gives the new connection an
// address and port of its own (tunnel_nat_ports.go: a SYN with another ISN
// opens a new flow). Each part must leave keyed by its own nat path, the path
// its provider answers.

import (
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The new connection's flow is held where its answers return, so its SYN
// resolves a race like any new connection's: one SYN-ACK reaches the app, the
// exits that lost are reset, and its first data goes to the exit that won
// alone. Before, the multi client keyed the new connection by the earlier
// generation's nat address with the device's own port, a path no packet
// carries: every racing exit's SYN-ACK reached the app as unsolicited inbound,
// none was reset, and the first data was raced again to every exit.
func TestTunnelNatNewConnectionOnAReusedTupleInOneBatchKeepsItsOwnFlow(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		// the last connection aborted as the new one opens, or a connect
		// abandoned in SYN-SENT and the next from the same port
		for _, prefix := range []string{"reset", "syn"} {
			// the native batch the apps read, the device batch, and the
			// upgrade mux's batch
			for _, entry := range []string{"native", "batch", "mux"} {
				t.Run(fmt.Sprintf("ipv%d/%s/%s", version, prefix, entry), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						testTunnelNatNewConnectionOnAReusedTuple(t, version, prefix, entry)
					})
				})
			}
		}
	}
}

func testTunnelNatNewConnectionOnAReusedTuple(t *testing.T, version int, prefix string, entry string) {
	path := reraceFlow(version, 0, 40000)
	local, ok := netip.AddrFromSlice(path.SourceIp)
	if !ok {
		t.Fatal("bad source")
	}
	nat := NewTunnelNat()
	unmap, err := nat.Map([]netip.Addr{local.Unmap()})
	if err != nil {
		t.Fatalf("map the tun: %s", err)
	}
	defer unmap()
	harness := newReraceHarness(t, []reraceExitSpec{
		{name: "a", tier: 0},
		{name: "b", tier: 0},
		{name: "c", tier: 0},
	}, func(settings *MultiClientSettings) {
		settings.TunnelNat = nat
	})
	exits := harness.generator.exitList()

	send := func(packets ...[]byte) {
		owned := make([][]byte, len(packets))
		for i, packet := range packets {
			owned[i] = MessagePoolCopy(packet)
		}
		var count int
		switch entry {
		case "native":
			count = harness.multiClient.SendNativePacketBatch(harness.source, protocol.ProvideMode_Network, owned, reraceSendTimeout)
		case "batch":
			count = harness.multiClient.SendPacketBatch(harness.source, protocol.ProvideMode_Network, owned, reraceSendTimeout)
		case "mux":
			mux := &IpMux{upstream: harness.multiClient.SendPacket, upstreamGroupSend: harness.multiClient.sendPacketGroup}
			count = mux.SendPacketBatch(harness.source, protocol.ProvideMode_Network, owned, reraceSendTimeout)
		}
		if count != len(packets) {
			t.Fatalf("%d of %d packets sent", count, len(packets))
		}
		harness.sleep(10 * time.Millisecond)
	}

	isn := path.SequenceNumber
	newIsn := isn + 50000
	switch prefix {
	case "reset":
		send(reraceTcpPacket(path, tcpFlagSyn, isn, 0, nil))
		send(reraceTcpPacket(path, tcpFlagAck, isn+1, reraceServerIsn+1, nil))
		send(
			reraceTcpPacket(path, tcpFlagRst|tcpFlagAck, isn+1, reraceServerIsn+1, nil),
			reraceTcpPacket(path, tcpFlagSyn, newIsn, 0, nil),
		)
	case "syn":
		send(
			reraceTcpPacket(path, tcpFlagSyn, isn, 0, nil),
			reraceTcpPacket(path, tcpFlagSyn, newIsn, 0, nil),
		)
	}

	// the path the exits read the new connection from
	var natPath *IpPath
	for _, exit := range exits {
		exit.mutex.Lock()
		for _, packet := range exit.packets {
			if natPath == nil && packet.path.Protocol == IpProtocolTcp && packet.path.Syn && !packet.path.Ack &&
				packet.path.SequenceNumber == newIsn {
				natPath = reraceProviderFlowPath(packet.path)
			}
		}
		exit.mutex.Unlock()
	}
	if natPath == nil {
		t.Fatal("no exit read the new connection's SYN")
	}
	if source, _ := netip.AddrFromSlice(natPath.SourceIp); !IsTunnelNatAddress(source.Unmap()) {
		t.Fatalf("an exit read the new connection from %s, which is not listed", natPath.SourceIp)
	}

	if harness.update(natPath) == nil {
		t.Errorf("the multi client holds no flow at %s:%d, where the new connection's answers return", natPath.SourceIp, natPath.SourcePort)
	}
	func() {
		harness.multiClient.stateLock.Lock()
		defer harness.multiClient.stateLock.Unlock()
		for key := range harness.multiClient.ip4PathUpdates {
			if key.SourcePort == path.SourcePort {
				t.Errorf("a flow is keyed at %v with the device's port %d, a path no packet carries", netip.AddrFrom4(key.SourceIp), key.SourcePort)
			}
		}
		for key := range harness.multiClient.ip6PathUpdates {
			if key.SourcePort == path.SourcePort {
				t.Errorf("a flow is keyed at %v with the device's port %d, a path no packet carries", netip.AddrFrom16(key.SourceIp), key.SourcePort)
			}
		}
	}()

	synAckCount := 0
	for _, packet := range harness.delivered(path) {
		parsed, err := ParseIpPath(packet.packet)
		if err == nil && parsed.Protocol == IpProtocolTcp && parsed.Syn && parsed.Ack && parsed.AckSequenceNumber == newIsn+1 {
			synAckCount += 1
		}
	}
	if synAckCount != 1 {
		t.Errorf("%d SYN-ACKs of the new connection reached the app, want the race's one", synAckCount)
	}
	resetCount := 0
	for _, exit := range exits {
		for _, packet := range exit.received(natPath) {
			if packet.path.Rst {
				resetCount += 1
			}
		}
	}
	if resetCount != len(exits)-1 {
		t.Errorf("%d of the %d exits that lost the new connection's race were reset", resetCount, len(exits)-1)
	}

	send(reraceTcpPacket(path, tcpFlagAck|tcpFlagPsh, newIsn+1, reraceServerIsn+1, []byte("request")))
	carrierCount := 0
	for _, exit := range exits {
		for _, packet := range exit.received(natPath) {
			if 0 < len(packet.payload) {
				carrierCount += 1
				break
			}
		}
	}
	if carrierCount != 1 {
		t.Errorf("the new connection's first data reached %d exits, want the one that won its race", carrierCount)
	}
}

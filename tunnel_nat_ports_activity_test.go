package connect

// A full table evicts by recent activity, whatever the protocol: an active
// video call outlasts the connections idle since their page loaded.

import (
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// At the cap the iOS extension's tunnel nat share holds (1,169 flows at 32
// MiB), live TCP connections, answered and then idle, fill the TCP share,
// 1,096, and answered UDP flows the last sixteenth, 73, one of them a video
// call sending and receiving every 20 ms. A new UDP flow evicts the least
// recently active flow, a connection idle since it opened, and every UDP flow
// keeps its port, the call's too. Before, the table evicted a sixteenth of
// its flows, every flow that was not a live connection first: all 73 UDP
// flows, the call with them, so the call's next packet left from a new port
// and the call reset (owner 2026-12-19: least active first).
func TestTunnelNatFullTableKeepsAnActiveCallOverIdleConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, _, _ := tunnelNatPortsTestAddrs(false)
		settings := DefaultTunnelNatSettings()
		settings.MemoryBudget = NewTransferMemoryBudget(512 * 1024)
		tunnelNat := NewTunnelNatWithSettings(settings)
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		const maxFlowCount = 1169
		if got := tunnelNat.MaxFlowCount(); got != maxFlowCount {
			t.Fatalf("the nat holds up to %d flows, want %d", got, maxFlowCount)
		}
		tunnelNat.ports.random = &tunnelNatPortsTestDraws{}
		entry := tunnelNatTestEntries(false)[0]
		sixteenth := maxFlowCount / 16
		tcpShare := maxFlowCount - sixteenth
		remoteOf := func(i int) netip.Addr {
			return netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + i%200)})
		}
		flowCounts := func() (tcp int, udp int) {
			tunnelNat.ports.stateLock.Lock()
			defer tunnelNat.ports.stateLock.Unlock()
			for _, flow := range tunnelNat.ports.flows {
				switch flow.key.protocol {
				case ipProtocolNumberTcp:
					tcp += 1
				case ipProtocolNumberUdp:
					udp += 1
				}
			}
			return
		}

		// the connections: answered, then idle
		for i := range tcpShare {
			syn := tunnelNatPortsTestSegment(t, local, uint16(1024+i), remoteOf(i), 443, tcpFlagSyn, 1)
			if !tunnelNat.Egress(syn) {
				t.Fatalf("connection %d was refused", i)
			}
			port := tunnelNatTestSourcePort(t, syn)
			if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remoteOf(i), 443, entry, port, tcpFlagSyn|tcpFlagAck, 7000)) {
				t.Fatalf("connection %d's SYN-ACK was refused", i)
			}
		}
		time.Sleep(10 * time.Second)

		// the UDP flows, each answered; the first is the call
		exchange := func(sourcePort uint16, remote netip.Addr) uint16 {
			t.Helper()
			datagram := tunnelNatTestPacketWithPorts(t, "udp", local, sourcePort, remote, 3478, nil)
			if !tunnelNat.Egress(datagram) {
				t.Fatalf("a datagram from %d was refused", sourcePort)
			}
			port := tunnelNatTestSourcePort(t, datagram)
			if !tunnelNat.Return(tunnelNatTestPacketWithPorts(t, "udp", remote, 3478, entry, port, nil)) {
				t.Fatalf("the reply to %d was refused", sourcePort)
			}
			return port
		}
		const callSourcePort = 40000
		callRemote := netip.MustParseAddr("198.51.100.20")
		udpPorts := map[uint16]uint16{}
		udpPorts[callSourcePort] = exchange(callSourcePort, callRemote)
		for i := 1; i < sixteenth; i += 1 {
			udpPorts[uint16(callSourcePort+i)] = exchange(uint16(callSourcePort+i), remoteOf(i))
		}
		if tcp, udp := flowCounts(); tcp != tcpShare || udp != sixteenth {
			t.Fatalf("%d connections and %d udp flows, want a full table of %d and %d", tcp, udp, tcpShare, sixteenth)
		}
		// the call goes on
		for range 100 {
			time.Sleep(20 * time.Millisecond)
			if port := exchange(callSourcePort, callRemote); port != udpPorts[callSourcePort] {
				t.Fatalf("the call moved from port %d to %d", udpPorts[callSourcePort], port)
			}
		}

		// a new UDP flow at the full table
		exchange(50000, remoteOf(7))

		tcp, udp := flowCounts()
		if port := exchange(callSourcePort, callRemote); port != udpPorts[callSourcePort] {
			t.Fatalf("TUNNEL_NAT_EVICTS_AN_ACTIVE_CALL: a new flow at the full table evicted the call (its port %d is now %d) with %d connections idle 12 s; %d connections and %d udp flows left",
				udpPorts[callSourcePort], port, tcpShare, tcp, udp)
		}
		if tcp != tcpShare-1 || udp != sixteenth+1 {
			t.Fatalf("after the new flow: %d connections and %d udp flows, want %d and %d", tcp, udp, tcpShare-1, sixteenth+1)
		}
		for sourcePort, port := range udpPorts {
			if sourcePort == callSourcePort {
				continue
			}
			if got := exchange(sourcePort, remoteOf(int(sourcePort-callSourcePort))); got != port {
				t.Fatalf("the active udp flow from %d moved from port %d to %d", sourcePort, port, got)
			}
		}
	})
}

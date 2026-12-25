package connect

// A table that live TCP connections fill: DNS and the other UDP flows keep a
// sixteenth of it, and a new connection takes the place of the least recently
// active one.

import (
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// Live connections fill the TCP share of a table of 4,096 flows, fifteen
// sixteenths of it. A DNS query, and UDP flows past the last sixteenth, still
// find room. A connection past the share takes the place of the least
// recently active connection and never of a UDP flow; a connection that
// closes makes room before any live one goes, and past the provider's reaper
// the idle connections go a sixteenth at a time.
func TestTunnelNatPortsKeepRoomForUdpWhenTcpFillsTheTable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 4 * 1024
		sixteenth := maxFlowCount / 16
		share := maxFlowCount - sixteenth
		local, _, _ := tunnelNatPortsTestAddrs(false)
		tunnelNat := NewTunnelNatWithMaxFlowCount(maxFlowCount)
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		tunnelNat.ports.random = &tunnelNatPortsTestDraws{}
		entry := tunnelNatTestEntries(false)[0]
		remoteOf := func(i int) netip.Addr {
			return netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + i%200)})
		}
		resolver := netip.MustParseAddr("198.51.100.53")
		openLive := func(i int) {
			t.Helper()
			syn := tunnelNatPortsTestSegment(t, local, uint16(1024+i), remoteOf(i), 443, tcpFlagSyn, 1)
			if !tunnelNat.Egress(syn) {
				t.Fatalf("connection %d was refused", i)
			}
			port := tunnelNatTestSourcePort(t, syn)
			if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remoteOf(i), 443, entry, port, tcpFlagSyn|tcpFlagAck, 7000)) {
				t.Fatalf("connection %d's SYN-ACK was refused", i)
			}
		}
		// the connections and UDP flows held, and of the connections those
		// opened at the start
		counts := func() (tcp int, udp int, first int) {
			tunnelNat.ports.stateLock.Lock()
			defer tunnelNat.ports.stateLock.Unlock()
			for _, flow := range tunnelNat.ports.flows {
				switch flow.key.protocol {
				case ipProtocolNumberTcp:
					tcp += 1
					if port := int(flow.key.local.port); 1024 <= port && port < 1024+share {
						first += 1
					}
				case ipProtocolNumberUdp:
					udp += 1
				}
			}
			return
		}

		for i := range share {
			openLive(i)
		}
		if tcp, _, _ := counts(); tcp != share {
			t.Fatalf("%d live connections fill the tcp share, want %d", tcp, share)
		}

		// DNS resolves, and UDP flows past the sixteenth evict the least
		// recently active
		if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, 50000, resolver, 53, nil)) {
			t.Fatal("a DNS query was refused with live connections filling the table")
		}
		for i := range 2 * sixteenth {
			time.Sleep(time.Millisecond)
			if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, uint16(50001+i), remoteOf(i), 53, nil)) {
				t.Fatalf("udp flow %d was refused with udp flows to evict", i)
			}
		}
		tcp, udp, _ := counts()
		if tcp != share || udp == 0 {
			t.Fatalf("%d connections and %d udp flows, want %d and some", tcp, udp, share)
		}

		// a connection past the share takes the place of a connection opened
		// at the start, the least recently active, and of no UDP flow
		openLive(share)
		if gotTcp, gotUdp, first := counts(); gotTcp != share || gotUdp != udp || first != share-1 {
			t.Fatalf("after a connection past the share: %d connections, %d of them opened at the start, and %d udp flows; want %d, %d and %d",
				gotTcp, first, gotUdp, share, share-1, udp)
		}

		// a connection the device resets makes room before any live one goes
		reset := tunnelNatPortsTestSegment(t, local, uint16(1024+share), remoteOf(share), 443, tcpFlagRst|tcpFlagAck, 2)
		if !tunnelNat.Egress(reset) {
			t.Fatal("the device's reset was refused")
		}
		openLive(share + 1)
		if gotTcp, gotUdp, first := counts(); gotTcp != share || gotUdp != udp || first != share-1 {
			t.Fatalf("after a connection closed: %d connections, %d of them opened at the start, and %d udp flows; want %d, %d and %d",
				gotTcp, first, gotUdp, share, share-1, udp)
		}

		// past the provider's reaper the idle connections go a sixteenth at
		// a time
		time.Sleep(DefaultTunnelNatSettings().TcpReapTimeout)
		openLive(share + 2)
		if gotTcp, _, _ := counts(); gotTcp != share-sixteenth+1 {
			t.Fatalf("%d connections after one with every one idle past the reaper, want %d", gotTcp, share-sixteenth+1)
		}
	})
}

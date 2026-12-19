package connect

// A table that live TCP connections fill: DNS and the other UDP flows keep a
// sixteenth of it, and a refused connection costs no rescan of the table.

import (
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// Live connections fill the TCP share of a table at the low-memory cap,
// fifteen sixteenths of it, and the next is refused. A DNS query, and UDP
// flows past the last sixteenth, still find room. A refused connection
// allocates nothing, so it scans nothing, until a connection closes, which
// makes room at once, or the oldest connections idle past the provider's
// reaper.
func TestTunnelNatPortsKeepRoomForUdpWhenTcpFillsTheTable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 4 * 1024
		sixteenth := maxFlowCount / 16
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
		ports := map[int]uint16{}
		openLive := func(i int) bool {
			t.Helper()
			syn := tunnelNatPortsTestSegment(t, local, uint16(1024+i), remoteOf(i), 443, tcpFlagSyn, 1)
			if !tunnelNat.Egress(syn) {
				return false
			}
			port := tunnelNatTestSourcePort(t, syn)
			if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remoteOf(i), 443, entry, port, tcpFlagSyn|tcpFlagAck, 7000)) {
				t.Fatalf("connection %d's SYN-ACK was refused", i)
			}
			ports[i] = port
			return true
		}

		opened := 0
		for openLive(opened) {
			opened += 1
			if maxFlowCount < opened {
				t.Fatalf("the table took more than %d live connections", maxFlowCount)
			}
		}
		if opened != maxFlowCount-sixteenth {
			t.Errorf("%d live connections filled the table, want %d", opened, maxFlowCount-sixteenth)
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

		// a refused connection costs no scan of the table, which allocates
		syn := tunnelNatPortsTestSegment(t, local, 65000, remoteOf(7), 443, tcpFlagSyn, 1)
		buffer := make([]byte, len(syn))
		allocs := testing.AllocsPerRun(100, func() {
			copy(buffer, syn)
			if tunnelNat.Egress(buffer) {
				t.Fatal("a connection past the tcp share was taken")
			}
		})
		if allocs != 0 {
			t.Errorf("a refused connection allocated %.1f times, want none", allocs)
		}

		// a connection the device resets makes room at once
		reset := tunnelNatPortsTestSegment(t, local, 1024, remoteOf(0), 443, tcpFlagRst|tcpFlagAck, 2)
		if !tunnelNat.Egress(reset) {
			t.Fatal("the device's reset was refused")
		}
		if !openLive(opened) {
			t.Fatal("a connection was refused after another closed")
		}
		opened += 1

		// past the provider's reaper the idle connections may go
		if openLive(opened) {
			t.Fatal("a connection past the tcp share was taken")
		}
		time.Sleep(tunnelNatPortTcpReapTimeout)
		if !openLive(opened + 1) {
			t.Fatal("a connection was refused with connections idle past the reaper")
		}
	})
}

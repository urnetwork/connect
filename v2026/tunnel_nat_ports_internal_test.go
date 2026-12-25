package connect

// The tunnel nat's flow lifetimes and address and port draws
// (tunnel_nat_ports.go), with the draws chosen by the test.

import (
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gopacket/gopacket/layers"
)

// Draws the values in turn, then 1, 2, 3 and on, for the ports, and the
// entries in turn, then the first entry, 0, for the addresses: the nat draws
// an entry with a one byte read and a port with a two byte one. The nat
// leaves a flow from the entry of its index, and from port tunnelNatPortFirst
// plus its draw, or a ping with identifier 1 plus its draw.
type tunnelNatPortsTestDraws struct {
	values  []uint16
	next    uint16
	entries []byte
}

func (self *tunnelNatPortsTestDraws) Read(b []byte) (int, error) {
	if len(b) == 1 {
		b[0] = 0
		if 0 < len(self.entries) {
			b[0], self.entries = self.entries[0], self.entries[1:]
		}
		return 1, nil
	}
	for i := 0; i+1 < len(b); i += 2 {
		var value uint16
		if 0 < len(self.values) {
			value, self.values = self.values[0], self.values[1:]
		} else {
			self.next += 1
			value = self.next
		}
		binary.BigEndian.PutUint16(b[i:i+2], value)
	}
	return len(b), nil
}

// A TunnelNat that maps local and draws from tunnelNatPortsTestDraws, so that
// every flow leaves from the first entry of local's family, which it returns,
// and from ports drawn in turn.
func tunnelNatPortsTestScriptedNat(t *testing.T, local netip.Addr) (*TunnelNat, netip.Addr) {
	t.Helper()
	tunnelNat := tunnelNatPortsTestNat(t, local)
	tunnelNat.ports.random = &tunnelNatPortsTestDraws{}
	return tunnelNat, tunnelNatTestEntries(local.Is6())[0]
}

// A TCP segment with flags from source's port to destination's.
func tunnelNatPortsTestSegment(t *testing.T, source netip.Addr, sourcePort uint16, destination netip.Addr, destinationPort uint16, flags byte, seq uint32) []byte {
	t.Helper()
	tcp := &layers.TCP{
		SrcPort: layers.TCPPort(sourcePort),
		DstPort: layers.TCPPort(destinationPort),
		Seq:     seq,
		SYN:     flags&tcpFlagSyn != 0,
		ACK:     flags&tcpFlagAck != 0,
		FIN:     flags&tcpFlagFin != 0,
		RST:     flags&tcpFlagRst != 0,
		Window:  4096,
	}
	if tcp.ACK {
		tcp.Ack = 1
	}
	if source.Is4() {
		ip4 := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Flags: layers.IPv4DontFragment, Protocol: layers.IPProtocolTCP, SrcIP: net.IP(source.AsSlice()), DstIP: net.IP(destination.AsSlice())}
		if err := tcp.SetNetworkLayerForChecksum(ip4); err != nil {
			t.Fatal(err)
		}
		return tunnelNatTestSerialize(t, ip4, tcp)
	}
	ip6 := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolTCP, SrcIP: net.IP(source.AsSlice()), DstIP: net.IP(destination.AsSlice())}
	if err := tcp.SetNetworkLayerForChecksum(ip6); err != nil {
		t.Fatal(err)
	}
	return tunnelNatTestSerialize(t, ip6, tcp)
}

// A flow keeps its port for its life, and a new flow on its tuple gets
// another: a SYN retry keeps the SYN's port, and a SYN with another ISN does
// not; TCP ends 60 s after a FIN each way, or after 15 minutes idle, and a
// segment of an ended connection is dropped rather than given a new port;
// UDP, a QUIC connection's datagrams for one, ends after 5 minutes idle, and
// its replies keep it alive. A reply to the port of a flow that ended is
// dropped.
func TestTunnelNatPortsHoldForAFlowsLife(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
			// each new flow's port follows the last one's, on one entry
			tunnelNat, entry := tunnelNatPortsTestScriptedNat(t, local)
			left := func(flags byte, seq uint32) bool {
				t.Helper()
				return tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, tunnelNatTestLocalPort, remote, 443, flags, seq))
			}
			send := func(flags byte, seq uint32) uint16 {
				t.Helper()
				packet := tunnelNatPortsTestSegment(t, local, tunnelNatTestLocalPort, remote, 443, flags, seq)
				if !tunnelNat.Egress(packet) {
					t.Fatal("egress refused")
				}
				return tunnelNatTestSourcePort(t, packet)
			}
			receive := func(port uint16, flags byte) bool {
				t.Helper()
				return tunnelNat.Return(tunnelNatPortsTestSegment(t, remote, 443, entry, port, flags, 7000))
			}

			first := send(tcpFlagSyn, 1000)
			if retry := send(tcpFlagSyn, 1000); retry != first {
				t.Fatalf("ipv6 %t: a SYN retry left from %d, the SYN from %d", ipv6, retry, first)
			}
			if !receive(first, tcpFlagSyn|tcpFlagAck) {
				t.Fatalf("ipv6 %t: the SYN-ACK was refused", ipv6)
			}
			if port := send(tcpFlagAck, 1001); port != first {
				t.Fatalf("ipv6 %t: the connection's ACK left from %d, its SYN from %d", ipv6, port, first)
			}

			// a new connection on the tuple
			second := send(tcpFlagSyn, 9000)
			if second == first {
				t.Fatalf("ipv6 %t: a SYN with another ISN kept port %d", ipv6, first)
			}
			if receive(first, tcpFlagAck) {
				t.Fatalf("ipv6 %t: a reply to the port of the connection the SYN replaced was let through", ipv6)
			}

			time.Sleep(DefaultTunnelNatSettings().TcpIdleTimeout - time.Second)
			if port := send(tcpFlagAck, 9001); port != second {
				t.Fatalf("ipv6 %t: a connection idle under 15 minutes moved from %d to %d", ipv6, second, port)
			}
			time.Sleep(DefaultTunnelNatSettings().TcpIdleTimeout)
			if receive(second, tcpFlagAck) {
				t.Fatalf("ipv6 %t: a reply to a connection idle 15 minutes was let through", ipv6)
			}
			if left(tcpFlagAck, 9001) {
				t.Fatalf("ipv6 %t: a segment of a connection idle 15 minutes left", ipv6)
			}
			third := send(tcpFlagSyn, 9100)
			if third == second {
				t.Fatalf("ipv6 %t: a new connection kept the idle one's port %d", ipv6, second)
			}

			send(tcpFlagFin|tcpFlagAck, 9101)
			if !receive(third, tcpFlagFin|tcpFlagAck) {
				t.Fatalf("ipv6 %t: the remote's FIN was refused", ipv6)
			}
			time.Sleep(DefaultTunnelNatSettings().TcpCloseTimeout - time.Second)
			if port := send(tcpFlagAck, 9102); port != third {
				t.Fatalf("ipv6 %t: the last ACK left from %d, its connection from %d", ipv6, port, third)
			}
			time.Sleep(DefaultTunnelNatSettings().TcpCloseTimeout)
			if left(tcpFlagAck, 9102) {
				t.Fatalf("ipv6 %t: a segment of a connection closed a minute ago left", ipv6)
			}

			// a QUIC connection: datagrams every 30 s for 20 minutes, then
			// replies alone for 20 more
			sendUdp := func() uint16 {
				t.Helper()
				packet := tunnelNatTestPacketWithPorts(t, "udp", local, tunnelNatTestLocalPort, remote, 443, nil)
				if !tunnelNat.Egress(packet) {
					t.Fatal("egress refused")
				}
				return tunnelNatTestSourcePort(t, packet)
			}
			replyUdp := func(port uint16) bool {
				t.Helper()
				return tunnelNat.Return(tunnelNatTestPacketWithPorts(t, "udp", remote, 443, entry, port, nil))
			}
			quic := sendUdp()
			for range 40 {
				time.Sleep(30 * time.Second)
				if port := sendUdp(); port != quic {
					t.Fatalf("ipv6 %t: a live udp flow moved from %d to %d", ipv6, quic, port)
				}
			}
			for range 40 {
				time.Sleep(30 * time.Second)
				if !replyUdp(quic) {
					t.Fatalf("ipv6 %t: a reply to a live udp flow was refused", ipv6)
				}
			}
			if port := sendUdp(); port != quic {
				t.Fatalf("ipv6 %t: a udp flow its replies kept alive moved from %d to %d", ipv6, quic, port)
			}
			time.Sleep(DefaultTunnelNatSettings().UdpIdleTimeout)
			if replyUdp(quic) {
				t.Fatalf("ipv6 %t: a reply to a udp flow idle 5 minutes was let through", ipv6)
			}
			if port := sendUdp(); port == quic {
				t.Fatalf("ipv6 %t: a udp flow idle 5 minutes kept port %d", ipv6, quic)
			}
		})
	}
}

// A draw that a live flow to the same remote holds is drawn again, and after
// tunnelNatPortDrawCount such draws a scan from a drawn port takes the next
// free one. A flow to another remote may hold the same port. Each reply
// reaches its own flow.
func TestTunnelNatPortsDrawAgainOnACollision(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, other := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat, _ := tunnelNatPortsTestScriptedNat(t, local)
		entries := tunnelNatTestEntries(ipv6)
		send := func(localPort uint16, to netip.Addr, drawnEntries []byte, draws ...uint16) (netip.Addr, uint16) {
			t.Helper()
			tunnelNat.ports.random = &tunnelNatPortsTestDraws{values: draws, entries: drawnEntries}
			return tunnelNatPortsTestSend(t, tunnelNat, "tcp", local, localPort, to)
		}
		type pair struct {
			entry netip.Addr
			port  uint16
		}
		check := func(what string, got pair, want pair) {
			t.Helper()
			if got != want {
				t.Fatalf("ipv6 %t: %s left from %s:%d, want %s:%d", ipv6, what, got.entry, got.port, want.entry, want.port)
			}
		}
		left := func(entry netip.Addr, port uint16) pair {
			return pair{entry, port}
		}
		check("the first flow, which drew entry 0 and 5,", left(send(40000, remote, nil, 5)), pair{entries[0], tunnelNatPortFirst + 5})
		check("a flow that drew the first's pair, then 6,", left(send(40001, remote, nil, 5, 6)), pair{entries[0], tunnelNatPortFirst + 6})
		collisions := make([]uint16, tunnelNatPortDrawCount+1)
		for i := range collisions {
			collisions[i] = 5
		}
		check("a flow whose every draw collided", left(send(40002, remote, nil, collisions...)), pair{entries[0], tunnelNatPortFirst + 7})
		check("a flow to another remote that drew the first's pair", left(send(40003, other, nil, 5)), pair{entries[0], tunnelNatPortFirst + 5})
		// the check covers the pair: the first's port at another entry is free
		check("a flow that drew the first's port at entry 3", left(send(40004, remote, []byte{3}, 5)), pair{entries[3], tunnelNatPortFirst + 5})
		for i, want := range []struct {
			from  netip.Addr
			entry netip.Addr
			port  uint16
		}{
			{remote, entries[0], tunnelNatPortFirst + 5},
			{remote, entries[0], tunnelNatPortFirst + 6},
			{remote, entries[0], tunnelNatPortFirst + 7},
			{other, entries[0], tunnelNatPortFirst + 5},
			{remote, entries[3], tunnelNatPortFirst + 5},
		} {
			reply := tunnelNatTestPacketWithPorts(t, "tcp", want.from, 443, want.entry, want.port, nil)
			if !tunnelNat.Return(reply) || tunnelNatTestDestinationPort(t, reply) != uint16(40000+i) {
				t.Fatalf("ipv6 %t: the reply from %s to %s:%d did not reach port %d", ipv6, want.from, want.entry, want.port, 40000+i)
			}
		}
	}
}

// The destination port of a TCP or UDP packet.
func tunnelNatTestDestinationPort(t *testing.T, packet []byte) uint16 {
	t.Helper()
	path, err := ParseIpPath(packet)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(path.DestinationPort)
}

// When every pair of an entry and a port toward a remote is held, the scan
// finds none, and a flow that finds none is dropped; the one pair that frees
// is found. Another protocol to the remote is unaffected.
func TestTunnelNatPortsFindTheLastFreePort(t *testing.T) {
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat := tunnelNatPortsTestNat(t, local)
	ports := tunnelNat.ports
	remoteAddr := remote.As16()
	key := func(entry int, port int) tunnelNatPortReturnKey {
		return tunnelNatPortReturnKey{protocol: ipProtocolNumberTcp, entry: uint8(entry), port: uint16(port), remote: remoteAddr}
	}
	holder := &tunnelNatPortFlow{}
	func() {
		ports.stateLock.Lock()
		defer ports.stateLock.Unlock()
		for entry := range tunnelNatAddressCount {
			for i := range tunnelNatPortCount {
				ports.returns[key(entry, tunnelNatPortFirst+i)] = holder
			}
		}
		if entry, port, ok := ports.allocateWithLock(ipProtocolNumberTcp, remoteAddr); ok {
			t.Fatalf("entry %d port %d was found with every pair held", entry, port)
		}
		if _, _, ok := ports.allocateWithLock(ipProtocolNumberUdp, remoteAddr); !ok {
			t.Fatal("no udp pair was found toward a remote whose tcp pairs are all held")
		}
	}()
	packet := tunnelNatTestPacket(t, "tcp", local, remote, nil)
	if tunnelNat.Egress(packet) {
		t.Fatal("a flow that found no free pair left")
	}
	func() {
		ports.stateLock.Lock()
		defer ports.stateLock.Unlock()
		delete(ports.returns, key(5, 60000))
		if entry, port, ok := ports.allocateWithLock(ipProtocolNumberTcp, remoteAddr); !ok || entry != 5 || port != 60000 {
			t.Fatalf("found entry %d port %d, %t, want the one free pair, entry 5 port 60000", entry, port, ok)
		}
	}()
}

// A ping keeps its identifier while it sends, or hears replies, within 5
// minutes, and a ping idle 5 minutes gets another; a reply to the identifier
// of a ping that ended is dropped.
func TestTunnelNatEchoHoldsForAPingsLife(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
			tunnelNat, entry := tunnelNatPortsTestScriptedNat(t, local)
			send := func() uint16 {
				t.Helper()
				_, identifier := tunnelNatEchoTestSend(t, tunnelNat, local, tunnelNatTestEchoIdentifier, remote)
				return identifier
			}
			reply := func(identifier uint16) bool {
				t.Helper()
				return tunnelNat.Return(tunnelNatTestPacketWithPorts(t, "icmp echo reply", remote, 0, entry, identifier, nil))
			}
			ping := send()
			// a ping a second for 10 minutes
			for range 600 {
				time.Sleep(time.Second)
				if identifier := send(); identifier != ping {
					t.Fatalf("ipv6 %t: a live ping moved from %#x to %#x", ipv6, ping, identifier)
				}
				if !reply(ping) {
					t.Fatalf("ipv6 %t: a reply to a live ping was refused", ipv6)
				}
			}
			// replies alone for 10 more
			for range 20 {
				time.Sleep(30 * time.Second)
				if !reply(ping) {
					t.Fatalf("ipv6 %t: a reply to a ping its replies keep alive was refused", ipv6)
				}
			}
			time.Sleep(DefaultTunnelNatSettings().UdpIdleTimeout)
			if reply(ping) {
				t.Fatalf("ipv6 %t: a reply to a ping idle 5 minutes was let through", ipv6)
			}
			if identifier := send(); identifier == ping {
				t.Fatalf("ipv6 %t: a ping idle 5 minutes kept identifier %#x", ipv6, ping)
			}
		})
	}
}

// A ping's identifier is drawn from 1 to 65535: a draw of 65535, past the last
// whole multiple of the 65535 values, is drawn again. A draw that a live ping
// to the same remote holds is drawn again too.
func TestTunnelNatEchoDrawsFromOneTo65535(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, other := tunnelNatPortsTestAddrs(ipv6)
		tunnelNat := tunnelNatPortsTestNat(t, local)
		send := func(identifier uint16, to netip.Addr, draws ...uint16) uint16 {
			t.Helper()
			tunnelNat.ports.random = &tunnelNatPortsTestDraws{values: draws}
			_, left := tunnelNatEchoTestSend(t, tunnelNat, local, identifier, to)
			return left
		}
		if left := send(1, remote, 0xffff, 0); left != 1 {
			t.Fatalf("ipv6 %t: draws of 65535 then 0 left with %#x, want 1", ipv6, left)
		}
		if left := send(2, remote, 0xfffe); left != 0xffff {
			t.Fatalf("ipv6 %t: a draw of 65534 left with %#x, want 65535", ipv6, left)
		}
		if left := send(3, remote, 7); left != 8 {
			t.Fatalf("ipv6 %t: a draw of 7 left with %#x, want 8", ipv6, left)
		}
		if left := send(4, remote, 7, 9); left != 10 {
			t.Fatalf("ipv6 %t: a ping that drew the last one's identifier, then 9, left with %#x, want 10", ipv6, left)
		}
		if left := send(5, other, 7); left != 8 {
			t.Fatalf("ipv6 %t: a ping to another remote that drew 7 left with %#x, want 8", ipv6, left)
		}
	}
}

// Each source a TunnelNat drops for not holding it is counted once, under its
// family (tunnelNatTestUnheldSources).
func TestTunnelNatCountsTheSourcesItDrops(t *testing.T) {
	_, _, tests := tunnelNatTestUnheldSources(t)
	for _, test := range tests {
		var before, after [3]uint64
		before[0], before[1], before[2] = test.tunnelNat.UnheldSourceDropCounts()
		test.tunnelNat.Egress(test.packet)
		after[0], after[1], after[2] = test.tunnelNat.UnheldSourceDropCounts()
		for family := range after {
			want := before[family]
			if family == test.family {
				want += 1
			}
			if after[family] != want {
				t.Errorf("%s: drop counts %v, want family %d counted once", test.what, after, test.family)
			}
		}
	}
}

// A DNS query ends 30 s after its last packet once its reply has come, so a
// burst of lookups leaves the table; one still waiting for its reply keeps the
// UDP lifetime, as does any other UDP flow.
func TestTunnelNatPortsEndAnsweredDnsQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, remote, _ := tunnelNatPortsTestAddrs(false)
		tunnelNat, entry := tunnelNatPortsTestScriptedNat(t, local)
		flowCount := func() int {
			tunnelNat.ports.stateLock.Lock()
			defer tunnelNat.ports.stateLock.Unlock()
			for _, flow := range tunnelNat.ports.flows {
				if flow.expired(time.Now(), &tunnelNat.ports.settings) {
					tunnelNat.ports.removeWithLock(flow)
				}
			}
			return len(tunnelNat.ports.flows)
		}
		const queryCount = 1000
		for i := range queryCount {
			query := tunnelNatTestPacketWithPorts(t, "udp", local, uint16(20000+i), remote, 53, nil)
			if !tunnelNat.Egress(query) {
				t.Fatal("a query was refused")
			}
			if i%10 != 0 {
				answer := tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, tunnelNatTestSourcePort(t, query), nil)
				if !tunnelNat.Return(answer) {
					t.Fatal("an answer was refused")
				}
			}
		}
		// a flow to another port answered too
		other := tunnelNatTestPacketWithPorts(t, "udp", local, 30000, remote, 443, nil)
		if !tunnelNat.Egress(other) {
			t.Fatal("a datagram was refused")
		}
		if !tunnelNat.Return(tunnelNatTestPacketWithPorts(t, "udp", remote, 443, entry, tunnelNatTestSourcePort(t, other), nil)) {
			t.Fatal("its reply was refused")
		}
		if n := flowCount(); n != queryCount+1 {
			t.Fatalf("%d flows, want %d", n, queryCount+1)
		}
		time.Sleep(DefaultTunnelNatSettings().DnsAnsweredTimeout)
		// the 100 unanswered queries and the other flow remain
		if n := flowCount(); n != queryCount/10+1 {
			t.Fatalf("%s after the burst: %d flows, want the %d unanswered and the other flow", DefaultTunnelNatSettings().DnsAnsweredTimeout, n, queryCount/10)
		}
		time.Sleep(DefaultTunnelNatSettings().UdpIdleTimeout)
		if n := flowCount(); n != 0 {
			t.Fatalf("%d flows after the udp idle timeout", n)
		}
	})
}

// A full table evicts the cheapest flows to lose by their recent activity: a
// sixteenth of its cap by count of the closed connections first, then of the
// flows with no reply and those idle past the provider's reaper, the least
// recently active first; a live flow only when it holds none of those, one at
// a time, so a TCP share full of live connections takes a new connection in
// place of its least recently active one.
func TestTunnelNatPortsEvictTheCheapestFlowsFirst(t *testing.T) {
	testTunnelNatPortsEvictTheCheapestFlowsFirst(t, DefaultTunnelNatSettings, TunnelNatMaxFlowCount)
}

// At the cap the iOS extension's and the hosted devices' tunnel nat share
// holds (sdk deviceTunnelNatSettings, 512 KiB at 32 MiB), the table stops at
// 1,169 flows, the share less an open over a flow's 448 bytes, and evicts in
// the same order as at the default cap, a sixteenth of its own cap at a time,
// with every new flow admitted by its ledger.
func TestTunnelNatLedgerCappedTableEvictsTheCheapestFlowsFirst(t *testing.T) {
	testTunnelNatPortsEvictTheCheapestFlowsFirst(t, func() *TunnelNatSettings {
		settings := DefaultTunnelNatSettings()
		settings.MemoryBudget = NewTransferMemoryBudget(512 * 1024)
		return settings
	}, 1169)
}

func testTunnelNatPortsEvictTheCheapestFlowsFirst(t *testing.T, newSettings func() *TunnelNatSettings, maxFlowCount int) {
	synctest.Test(t, func(t *testing.T) {
		local, _, _ := tunnelNatPortsTestAddrs(false)
		tunnelNat := NewTunnelNatWithSettings(newSettings())
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		if got := tunnelNat.MaxFlowCount(); got != maxFlowCount {
			t.Fatalf("the nat holds up to %d flows, want %d", got, maxFlowCount)
		}
		// every flow on the first entry, from ports drawn in turn
		tunnelNat.ports.random = &tunnelNatPortsTestDraws{}
		entry := tunnelNatTestEntries(false)[0]
		sixteenth := maxFlowCount / 16
		// spread over remotes, so no remote's ports run out
		remoteOf := func(i int) netip.Addr {
			return netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + i%200)})
		}
		openLive := func(i int) uint16 {
			t.Helper()
			syn := tunnelNatPortsTestSegment(t, local, uint16(1024+i), remoteOf(i), 443, tcpFlagSyn, 1)
			if !tunnelNat.Egress(syn) {
				t.Fatalf("connection %d was refused", i)
			}
			port := tunnelNatTestSourcePort(t, syn)
			if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remoteOf(i), 443, entry, port, tcpFlagSyn|tcpFlagAck, 7000)) {
				t.Fatalf("connection %d's SYN-ACK was refused", i)
			}
			return port
		}
		count := func() int {
			tunnelNat.ports.stateLock.Lock()
			defer tunnelNat.ports.stateLock.Unlock()
			return len(tunnelNat.ports.flows)
		}

		// live connections fill all but two sixteenths; a sixteenth of closed
		// ones and a sixteenth of UDP flows the rest
		liveCount := maxFlowCount - 2*sixteenth
		for i := range liveCount {
			openLive(i)
		}
		for i := range sixteenth {
			j := liveCount + i
			port := openLive(j)
			if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remoteOf(j), 443, entry, port, tcpFlagRst, 7001)) {
				t.Fatal("a reset was refused")
			}
		}
		for i := range sixteenth {
			if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, uint16(40000+i), remoteOf(i), 53, nil)) {
				t.Fatal("a datagram was refused")
			}
		}
		if n := count(); n != maxFlowCount {
			t.Fatalf("%d flows, want a full table of %d", n, maxFlowCount)
		}

		// one more evicts the closed connections, not the UDP flows
		if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, 50000, remoteOf(0), 53, nil)) {
			t.Fatal("a new flow was refused with closed connections to evict")
		}
		if n := count(); n != maxFlowCount-sixteenth+1 {
			t.Fatalf("%d flows after evicting a sixteenth, want %d", n, maxFlowCount-sixteenth+1)
		}
		tunnelNat.ports.stateLock.Lock()
		closed, udp := 0, 0
		for _, flow := range tunnelNat.ports.flows {
			if flow.closed() {
				closed += 1
			}
			if flow.key.protocol == ipProtocolNumberUdp {
				udp += 1
			}
		}
		tunnelNat.ports.stateLock.Unlock()
		if closed != 0 || udp != sixteenth+1 {
			t.Fatalf("after eviction: %d closed connections and %d udp flows, want 0 and %d", closed, udp, sixteenth+1)
		}

		// fill again with UDP flows, then evict them, oldest first
		for i := range sixteenth - 1 {
			time.Sleep(time.Millisecond)
			if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, uint16(50001+i), remoteOf(i), 53, nil)) {
				t.Fatal("a datagram was refused")
			}
		}
		if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, 60000, remoteOf(1), 53, nil)) {
			t.Fatal("a new flow was refused with udp flows to evict")
		}
		if n := count(); n != maxFlowCount-sixteenth+1 {
			t.Fatalf("%d flows after evicting udp flows, want %d", n, maxFlowCount-sixteenth+1)
		}
		// the least recently active went: of the sixteenth and one flows
		// opened at the start one is left, and every later one is
		tunnelNat.ports.stateLock.Lock()
		oldest, later := 0, 0
		for _, flow := range tunnelNat.ports.flows {
			if flow.key.protocol != ipProtocolNumberUdp {
				continue
			}
			switch port := int(flow.key.local.port); {
			case 40000 <= port && port < 40000+sixteenth || port == 50000:
				oldest += 1
			case 50001 <= port && port < 50000+sixteenth:
				later += 1
			}
		}
		tunnelNat.ports.stateLock.Unlock()
		if oldest != 1 || later != sixteenth-1 {
			t.Fatalf("after evicting udp flows: %d of the oldest and %d later ones left, want 1 and %d", oldest, later, sixteenth-1)
		}

		// only live connections in the tcp share: the new connection takes
		// the place of the least recently active, one opened at the start
		for i := range sixteenth - 1 {
			openLive(liveCount + sixteenth + i)
		}
		if n := count(); n != maxFlowCount {
			t.Fatalf("%d flows, want a full table of %d", n, maxFlowCount)
		}
		tunnelNat.ports.stateLock.Lock()
		for _, flow := range tunnelNat.ports.flows {
			if flow.key.protocol == ipProtocolNumberUdp {
				tunnelNat.ports.removeWithLock(flow)
			}
		}
		tunnelNat.ports.stateLock.Unlock()
		share := maxFlowCount - sixteenth
		for i := range share - count() {
			openLive(liveCount + 2*sixteenth - 1 + i)
		}
		firstCount := func() int {
			tunnelNat.ports.stateLock.Lock()
			defer tunnelNat.ports.stateLock.Unlock()
			n := 0
			for _, flow := range tunnelNat.ports.flows {
				if port := int(flow.key.local.port); flow.key.protocol == ipProtocolNumberTcp && 1024 <= port && port < 1024+liveCount {
					n += 1
				}
			}
			return n
		}
		if n := firstCount(); n != liveCount {
			t.Fatalf("%d of the connections opened at the start are held, want all %d", n, liveCount)
		}
		if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 65000, remoteOf(7), 443, tcpFlagSyn, 1)) {
			t.Fatal("a new connection was refused with live connections to evict")
		}
		if n := count(); n != share {
			t.Fatalf("%d flows after a new connection, want the tcp share of %d", n, share)
		}
		if n := firstCount(); n != liveCount-1 {
			t.Fatalf("%d of the connections opened at the start are held, want all but the one evicted, %d", n, liveCount-1)
		}
		// past the provider's reaper the idle connections go a sixteenth at
		// a time
		time.Sleep(DefaultTunnelNatSettings().TcpReapTimeout)
		if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 65001, remoteOf(8), 443, tcpFlagSyn, 1)) {
			t.Fatal("a new connection was refused with connections idle past the reaper")
		}
		if n := count(); n != share-sixteenth+1 {
			t.Fatalf("%d flows after a new connection with every one idle past the reaper, want %d", n, share-sixteenth+1)
		}
	})
}

// Map and unmap, Egress, Return and the path lookups, from many goroutines at
// once, for the race detector: every flow keeps one port, whatever runs beside
// it.
func TestTunnelNatPortsAreSafeForConcurrentUse(t *testing.T) {
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat, entry := tunnelNatPortsTestScriptedNat(t, local)
	var flows sync.WaitGroup
	for g := range 8 {
		flows.Add(1)
		go func() {
			defer flows.Done()
			localPort := uint16(40000 + g)
			syn := tunnelNatPortsTestSegment(t, local, localPort, remote, 443, tcpFlagSyn, uint32(g))
			if !tunnelNat.Egress(syn) {
				t.Errorf("goroutine %d: the SYN was refused", g)
				return
			}
			port := tunnelNatTestSourcePort(t, syn)
			for i := range 200 {
				out := tunnelNatPortsTestSegment(t, local, localPort, remote, 443, tcpFlagAck, uint32(g+1+i))
				if !tunnelNat.Egress(out) || tunnelNatTestSourcePort(t, out) != port {
					t.Errorf("goroutine %d: segment %d left from another port", g, i)
					return
				}
				back := tunnelNatPortsTestSegment(t, remote, 443, entry, port, tcpFlagAck, 7000)
				if !tunnelNat.Return(back) {
					t.Errorf("goroutine %d: reply %d was refused", g, i)
					return
				}
				tunnelNat.ReturnPath(&IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IP(entry.AsSlice()), SourcePort: int(port), DestinationIp: net.IP(remote.AsSlice()), DestinationPort: 443})
			}
		}()
	}
	var churn sync.WaitGroup
	churn.Add(1)
	go func() {
		defer churn.Done()
		for i := range 200 {
			other := netip.AddrFrom4([4]byte{192, 0, 2, byte(100 + i%50)})
			unmap, err := tunnelNat.Map([]netip.Addr{other})
			if err != nil {
				continue
			}
			tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", other, 5353, remote, 53, nil))
			unmap()
		}
	}()
	flows.Wait()
	churn.Wait()
}

// A packet Egress drops from a mapped address is counted: here a TCP segment
// of no connection the nat holds.
func TestTunnelNatCountsTheMappedPacketsItDrops(t *testing.T) {
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat := tunnelNatPortsTestNat(t, local)
	before := tunnelNat.MappedSourceDropCount()
	if tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, tunnelNatTestLocalPort, remote, 443, tcpFlagAck, 5000)) {
		t.Fatal("a segment of a connection the nat does not hold left")
	}
	if after := tunnelNat.MappedSourceDropCount(); after != before+1 {
		t.Fatalf("mapped drop count %d, want %d", after, before+1)
	}
}

package connect

// A local user nat's flow counters (LocalUserNat.FlowStats) and the multi
// client's local nat stats (RemoteUserNatMultiClient.LocalNatStats): the flows
// held and their peaks, the flows and packets a full ledger refuses, telling a
// refusal by a parent ledger apart, the flows a flow cap evicts, and the local
// route's drops while the ledger has not admitted the nat.
//
// The flows go through the multi client's local route over in-memory
// upstreams (newMultiClientLocalNatClient), so the counts are those a device
// reads from its connected client.

import (
	"testing"
)

// The all-protocol peak is its own high-water mark, not the sum of the
// protocols' peaks, and a buffer outside a nat counts nothing.
func TestNatFlowCountersPeakIsTheAllProtocolHighWaterMark(t *testing.T) {
	var counters natFlowCounters
	counters.init()
	counters.udp.indexed()
	counters.udp.indexed()
	counters.udp.unindexed()
	counters.udp.unindexed()
	counters.tcp.indexed()
	counters.icmp.indexed()
	counters.icmp.unindexed()

	if udp, tcp, icmp, all := counters.udp.flowCount.Load(), counters.tcp.flowCount.Load(),
		counters.icmp.flowCount.Load(), counters.flowCount.Load(); udp != 0 || tcp != 1 || icmp != 0 || all != 1 {
		t.Fatalf("flows udp %d, tcp %d, icmp %d, all %d; want 0, 1, 0, 1", udp, tcp, icmp, all)
	}
	if udp, tcp, icmp, all := counters.udp.peakFlowCount.Load(), counters.tcp.peakFlowCount.Load(),
		counters.icmp.peakFlowCount.Load(), counters.peakFlowCount.Load(); udp != 2 || tcp != 1 || icmp != 1 || all != 2 {
		t.Fatalf("peaks udp %d, tcp %d, icmp %d, all %d; want 2, 1, 1, 2", udp, tcp, icmp, all)
	}

	var unowned *natProtocolFlowCounters
	unowned.indexed()
	unowned.unindexed()
	unowned.flowLedgerRefused(NewTransferMemoryBudget(1), 2, 0)
	unowned.flowLimitEvicted()
	unowned.packetLedgerRefused(NewTransferMemoryBudget(1), 2)
}

// The local nat counts each flow it holds and its peaks, and each new flow its
// full ledger refuses by protocol. The ledger is the owner's root, so no
// refusal is a parent's. Its use and limit are the ledger's. Once the client
// is joined it holds no flows and keeps its peaks.
func TestMultiClientLocalNatStatsCountFlowsAndLedgerRefusals(t *testing.T) {
	budget := NewTransferMemoryBudget(16 * 1024 * 1024)
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = multiClientLocalNatOwnerSettings(budget)
	})
	nat := client.multi.localUserNat
	if nat == nil {
		t.Fatal("the ledger refused the nat")
	}
	if stats := client.multi.LocalNatStats(); !stats.Admitted || stats.FlowCount != 0 || stats.PeakFlowCount != 0 ||
		stats.LedgerUsedByteCount != natMemoryFixedBytes || stats.LedgerTotalByteCount != 16*1024*1024 {
		t.Fatalf("a new nat reads %+v", stats)
	}

	// room for one udp and one tcp flow beside the fixed claim and the room
	// flows leave for data, and less than half a flow more for their packets
	udpClaim := natUdpFlowMemoryByteCount(nat.settings.UdpBufferSettings)
	tcpClaim := natTcpFlowMemoryByteCount(nat.settings.TcpBufferSettings)
	total := natMemoryFixedBytes + natFlowDataRoomBytes + udpClaim + tcpClaim + min(udpClaim, tcpClaim)/2
	budget.SetTotalByteCount(total)
	for i, c := range []struct {
		ipProtocol IpProtocol
		port       int
		admitted   bool
	}{
		{ipProtocol: IpProtocolUdp, port: 1101, admitted: true},
		{ipProtocol: IpProtocolTcp, port: 1102, admitted: true},
		{ipProtocol: IpProtocolUdp, port: 1103, admitted: false},
		{ipProtocol: IpProtocolTcp, port: 1104, admitted: false},
	} {
		if !client.send(c.ipProtocol, 44000+i, c.port) {
			t.Fatalf("flow %d: the client refused the packet", i)
		}
		client.waitProcessed(t)
		if c.admitted {
			client.waitDial(t, c.port)
		}
	}
	client.requireNoDial(t)

	stats := client.multi.LocalNatStats()
	if !stats.Admitted || stats.UnadmittedDropPacketCount != 0 {
		t.Fatalf("the admitted nat reads admitted %t with %d unadmitted drops", stats.Admitted, stats.UnadmittedDropPacketCount)
	}
	if stats.UdpFlowCount != 1 || stats.TcpFlowCount != 1 || stats.IcmpFlowCount != 0 || stats.FlowCount != 2 {
		t.Fatalf("flows udp %d, tcp %d, icmp %d, all %d; want 1, 1, 0, 2",
			stats.UdpFlowCount, stats.TcpFlowCount, stats.IcmpFlowCount, stats.FlowCount)
	}
	if stats.UdpPeakFlowCount != 1 || stats.TcpPeakFlowCount != 1 || stats.PeakFlowCount != 2 {
		t.Fatalf("peaks udp %d, tcp %d, all %d; want 1, 1, 2", stats.UdpPeakFlowCount, stats.TcpPeakFlowCount, stats.PeakFlowCount)
	}
	if stats.UdpFlowLedgerRefusalCount != 1 || stats.TcpFlowLedgerRefusalCount != 1 || stats.IcmpFlowLedgerRefusalCount != 0 {
		t.Fatalf("flow refusals udp %d, tcp %d, icmp %d; want 1, 1, 0",
			stats.UdpFlowLedgerRefusalCount, stats.TcpFlowLedgerRefusalCount, stats.IcmpFlowLedgerRefusalCount)
	}
	if stats.PacketLedgerRefusalCount != 0 || stats.ParentLedgerRefusalCount != 0 {
		t.Fatalf("packet refusals %d and parent refusals %d; want none", stats.PacketLedgerRefusalCount, stats.ParentLedgerRefusalCount)
	}
	if stats.UdpFlowLimitEvictionCount != 0 || stats.TcpFlowLimitEvictionCount != 0 {
		t.Fatal("a flow cap evicted a flow")
	}
	if stats.LedgerTotalByteCount != total || stats.LedgerUsedByteCount < natMemoryFixedBytes+udpClaim+tcpClaim ||
		total < stats.LedgerUsedByteCount {
		t.Fatalf("the ledger reads %d of %d, want at least the nat and its two flows, %d, of %d",
			stats.LedgerUsedByteCount, stats.LedgerTotalByteCount, natMemoryFixedBytes+udpClaim+tcpClaim, total)
	}
	if natStats := nat.FlowStats(); natStats.FlowCount != stats.FlowCount ||
		natStats.UdpFlowLedgerRefusalCount != stats.UdpFlowLedgerRefusalCount {
		t.Fatalf("the nat reads %+v and the client %+v", natStats, stats.LocalUserNatFlowStats)
	}

	client.close(t)
	joinedStats := nat.FlowStats()
	if joinedStats.UdpFlowCount != 0 || joinedStats.TcpFlowCount != 0 || joinedStats.FlowCount != 0 {
		t.Fatalf("the joined nat holds udp %d, tcp %d, all %d flows",
			joinedStats.UdpFlowCount, joinedStats.TcpFlowCount, joinedStats.FlowCount)
	}
	if joinedStats.PeakFlowCount != 2 {
		t.Fatalf("the joined nat's peak is %d, want 2", joinedStats.PeakFlowCount)
	}
}

// A nat ledger under a full parent (the owner's transfer root) refuses a new
// flow it has room for itself: that refusal is counted as the parent's.
func TestMultiClientLocalNatStatsTellAParentsRefusal(t *testing.T) {
	root := NewTransferMemoryBudget(16 * 1024 * 1024)
	budget := NewTransferMemoryBudgetWithParent(4*1024*1024, root)
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = multiClientLocalNatOwnerSettings(budget)
	})
	nat := client.multi.localUserNat
	if nat == nil {
		t.Fatal("the ledger refused the nat")
	}
	// the root keeps room for the opening packet but not for the flow
	udpClaim := natUdpFlowMemoryByteCount(nat.settings.UdpBufferSettings)
	held := root.Available() - udpClaim/2
	if !root.TryReserve(held) {
		t.Fatal("the root refused the test's hold")
	}
	defer root.Release(held)
	if available := budget.Available(); udpClaim <= available {
		t.Fatalf("the ledger has room %d for the flow's claim %d under the held root", available, udpClaim)
	}

	if !client.send(IpProtocolUdp, 45000, 1201) {
		t.Fatal("the client refused the packet")
	}
	client.waitProcessed(t)
	client.requireNoDial(t)
	stats := client.multi.LocalNatStats()
	if stats.UdpFlowLedgerRefusalCount != 1 || stats.ParentLedgerRefusalCount != 1 || stats.PacketLedgerRefusalCount != 0 {
		t.Fatalf("flow refusals %d, parent refusals %d, packet refusals %d; want 1, 1, 0",
			stats.UdpFlowLedgerRefusalCount, stats.ParentLedgerRefusalCount, stats.PacketLedgerRefusalCount)
	}
	if stats.FlowCount != 0 || stats.PeakFlowCount != 0 {
		t.Fatalf("the refused flow is counted: flows %d, peak %d", stats.FlowCount, stats.PeakFlowCount)
	}
}

// A nat ledger under a parent with room has room for a new flow's claim but
// not for the claim and the room it must leave for one flow's progress
// (reserveNatFlowMemory): the ledger refuses the flow itself, so the refusal
// is not counted as its parent's.
func TestMultiClientLocalNatStatsCountAProgressRoomRefusalAsTheLedgers(t *testing.T) {
	root := NewTransferMemoryBudget(16 * 1024 * 1024)
	budget := NewTransferMemoryBudgetWithParent(4*1024*1024, root)
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = multiClientLocalNatOwnerSettings(budget)
	})
	nat := client.multi.localUserNat
	if nat == nil {
		t.Fatal("the ledger refused the nat")
	}
	udpClaim := natUdpFlowMemoryByteCount(nat.settings.UdpBufferSettings)
	progress := natFlowProgressByteCount(nat.settings.UdpBufferSettings.Mtu)
	// the opening packet's claim and the flow's fit; the progress room after
	// them does not
	budget.SetTotalByteCount(budget.UsedByteCount() + udpClaim + progress/2)
	if root.Available() < udpClaim+progress {
		t.Fatalf("the root has room %d, less than the flow's claim and its room %d", root.Available(), udpClaim+progress)
	}

	if !client.send(IpProtocolUdp, 45100, 1211) {
		t.Fatal("the client refused the packet")
	}
	client.waitProcessed(t)
	client.requireNoDial(t)
	stats := client.multi.LocalNatStats()
	if stats.UdpFlowLedgerRefusalCount != 1 || stats.ParentLedgerRefusalCount != 0 || stats.PacketLedgerRefusalCount != 0 {
		t.Fatalf("flow refusals %d, parent refusals %d, packet refusals %d; want 1, 0, 0",
			stats.UdpFlowLedgerRefusalCount, stats.ParentLedgerRefusalCount, stats.PacketLedgerRefusalCount)
	}
}

// A ledger with room for the nat but not for a packet refuses the packet at
// the nat's send queue: the client refuses the send, and the nat counts one
// packet refusal and no flow.
func TestMultiClientLocalNatStatsCountPacketRefusals(t *testing.T) {
	// the nat's fixed claim leaves the flows' progress room
	// (reserveNatFixedMemory); the ledger then shrinks to 64 bytes past it
	budget := NewTransferMemoryBudget(natMemoryFixedBytes + natFlowProgressByteCount(DefaultTunnelMtu))
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = multiClientLocalNatOwnerSettings(budget)
	})
	if client.multi.localUserNat == nil {
		t.Fatal("the ledger refused the nat")
	}
	budget.SetTotalByteCount(natMemoryFixedBytes + 64)
	if client.send(IpProtocolUdp, 46000, 1301) {
		t.Fatal("the client took a packet its ledger has no room for")
	}
	client.requireNoDial(t)
	stats := client.multi.LocalNatStats()
	if stats.PacketLedgerRefusalCount != 1 || stats.ParentLedgerRefusalCount != 0 ||
		stats.UdpFlowLedgerRefusalCount != 0 || stats.FlowCount != 0 {
		t.Fatalf("packet refusals %d, parent refusals %d, flow refusals %d, flows %d; want 1, 0, 0, 0",
			stats.PacketLedgerRefusalCount, stats.ParentLedgerRefusalCount, stats.UdpFlowLedgerRefusalCount, stats.FlowCount)
	}
}

// A nat refused at construction is not admitted in the stats, which count the
// local route's drops and still read the ledger; once a send admits it, its
// flows are counted.
func TestMultiClientLocalNatStatsCountUnadmittedDrops(t *testing.T) {
	budget := NewTransferMemoryBudget(natMemoryFixedBytes - 1)
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = multiClientLocalNatOwnerSettings(budget)
	})
	if client.multi.localUserNatAdmission == nil {
		t.Fatal("the ledger did not refuse the nat at construction")
	}
	for i := range 2 {
		if client.send(IpProtocolUdp, 47000+i, 1400+i) {
			t.Fatalf("send %d: the client took a local packet with no local nat", i)
		}
	}
	stats := client.multi.LocalNatStats()
	if stats.Admitted || stats.UnadmittedDropPacketCount != 2 || stats.FlowCount != 0 ||
		stats.LedgerTotalByteCount != natMemoryFixedBytes-1 || stats.LedgerUsedByteCount != 0 {
		t.Fatalf("the refused nat reads %+v", stats)
	}

	budget.SetTotalByteCount(4 * 1024 * 1024)
	if !client.send(IpProtocolUdp, 47010, 1410) {
		t.Fatal("the client refused a local packet once its ledger had room")
	}
	client.waitDial(t, 1410)
	stats = client.multi.LocalNatStats()
	if !stats.Admitted || stats.UnadmittedDropPacketCount != 2 || stats.UdpFlowCount != 1 || stats.PeakFlowCount != 1 {
		t.Fatalf("the admitted nat reads admitted %t, unadmitted drops %d, udp flows %d, peak %d; want true, 2, 1, 1",
			stats.Admitted, stats.UnadmittedDropPacketCount, stats.UdpFlowCount, stats.PeakFlowCount)
	}
}

// A flow cap closes the least recently active flow to open a new one: each
// such close is an eviction, and the flows held and their peak stay at the cap.
func TestMultiClientLocalNatStatsCountFlowLimitEvictions(t *testing.T) {
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		ownerSettings := multiClientLocalNatOwnerSettings(NewTransferMemoryBudget(16 * 1024 * 1024))
		ownerSettings.UdpBufferSettings.GlobalLimit = 2
		settings.LocalUserNatSettings = ownerSettings
	})
	for i := range 3 {
		if !client.send(IpProtocolUdp, 48000+i, 1500+i) {
			t.Fatalf("flow %d: the client refused the packet", i)
		}
		client.waitProcessed(t)
		client.waitDial(t, 1500+i)
	}
	stats := client.multi.LocalNatStats()
	if stats.UdpFlowLimitEvictionCount != 1 || stats.UdpFlowCount != 2 || stats.UdpPeakFlowCount != 2 || stats.PeakFlowCount != 2 {
		t.Fatalf("evictions %d, udp flows %d, udp peak %d, peak %d; want 1, 2, 2, 2",
			stats.UdpFlowLimitEvictionCount, stats.UdpFlowCount, stats.UdpPeakFlowCount, stats.PeakFlowCount)
	}
	if stats.UdpFlowLedgerRefusalCount != 0 || stats.PacketLedgerRefusalCount != 0 {
		t.Fatal("the ledger refused under a flow cap")
	}
}

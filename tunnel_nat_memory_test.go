package connect

// The tunnel nat's ledger (tunnel_nat_ports.go, "Memory"): each flow is
// counted its own state for its life and the tables their entries at the most
// flows they have held, the cap is what the ledger holds, a full table evicts
// within it, a full ledger never refuses a new flow, a closed nat counts and
// holds nothing, and what a table really holds is within its count. A new flow at a full table makes its room in one
// pass over the flows, which drops, evicts, counts and keeps exactly what the
// sweep and the scan it replaced did, held to a copy of them kept here, and
// what a new flow at a full table costs at the iOS and the default cap.

import (
	"encoding/binary"
	"math/rand/v2"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"runtime/metrics"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A nat that maps local, its flows charged to budget at the default charges,
// every flow on the first entry from ports drawn in turn.
func tunnelNatMemoryTestNat(t *testing.T, budget *TransferMemoryBudget, local netip.Addr) (*TunnelNat, func()) {
	t.Helper()
	settings := DefaultTunnelNatSettings()
	settings.MemoryBudget = budget
	settings.Log = NewNoopLogger()
	tunnelNat := NewTunnelNatWithSettings(settings)
	unmap, err := tunnelNat.Map([]netip.Addr{local})
	if err != nil {
		t.Fatal(err)
	}
	tunnelNat.ports.random = &tunnelNatPortsTestDraws{}
	return tunnelNat, unmap
}

// The flows the nat holds, and the most its tables have held at once.
func tunnelNatMemoryTestCounts(tunnelNat *TunnelNat) (flowCount int, tableChargedFlowCount int) {
	tunnelNat.ports.stateLock.Lock()
	defer tunnelNat.ports.stateLock.Unlock()
	return len(tunnelNat.ports.flows), tunnelNat.ports.tableChargedFlowCount
}

// A ledger of 64 KiB holds (64 KiB - 576) / (96 + 352) = 145 flows. Each new
// flow counts the open's 576 bytes and keeps 448 while the tables grow, 96
// once they have held as many; a flow that ends gives back its 96, by
// expiry, by a new connection on its tuple, or with its tun's mapping, and the
// tables keep theirs, as Go's maps keep their size. A packet of a live flow
// counts nothing, and the ledger admits nothing for the flows.
func TestTunnelNatCountsEachFlowItsMeasuredCost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defaults := DefaultTunnelNatSettings()
		flowBytes, tableBytes, openBytes := defaults.FlowMemoryByteCount, defaults.FlowTableMemoryByteCount, defaults.FlowOpenMemoryByteCount
		budget := NewTransferMemoryBudget(64 * 1024)
		local, remote, _ := tunnelNatPortsTestAddrs(false)
		tunnelNat, unmap := tunnelNatMemoryTestNat(t, budget, local)
		if want := int((64*1024 - openBytes) / (flowBytes + tableBytes)); tunnelNat.MaxFlowCount() != want {
			t.Fatalf("the nat holds up to %d flows, want %d", tunnelNat.MaxFlowCount(), want)
		}
		check := func(what string) {
			t.Helper()
			flowCount, tableChargedFlowCount := tunnelNatMemoryTestCounts(tunnelNat)
			want := ByteCount(flowCount)*flowBytes + ByteCount(tableChargedFlowCount)*tableBytes
			if counted := budget.CountedByteCount(); counted != want {
				t.Fatalf("%s: the ledger counts %d, want %d for %d flows and tables that have held %d", what, counted, want, flowCount, tableChargedFlowCount)
			}
			if reserved, _ := budget.Counts(); reserved != 0 || budget.UsedByteCount() != 0 {
				t.Fatalf("%s: %d admitted in all, %d held, want none", what, reserved, budget.UsedByteCount())
			}
		}
		datagram := func(port uint16) bool {
			t.Helper()
			return tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, port, remote, 443, nil))
		}

		for i := range 10 {
			if !datagram(uint16(40000 + i)) {
				t.Fatalf("flow %d was refused", i)
			}
		}
		check("10 flows")
		if !datagram(40000) {
			t.Fatal("a live flow's datagram was refused")
		}
		check("a live flow's datagram")

		// a SYN with another ISN on a connection's tuple replaces it: the old
		// flow gives back its own charge and the new one keeps one, in tables
		// that have held as many
		syn := func(seq uint32) {
			t.Helper()
			if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagSyn, seq)) {
				t.Fatal("a SYN was refused")
			}
		}
		syn(1)
		check("a connection")
		syn(2)
		check("a connection replaced on its tuple")
		if flowCount, tableChargedFlowCount := tunnelNatMemoryTestCounts(tunnelNat); flowCount != 11 || tableChargedFlowCount != 11 {
			t.Fatalf("%d flows in tables that have held %d, want 11 in tables that have held 11", flowCount, tableChargedFlowCount)
		}

		// the datagrams' flows expire, and the next new flow sweeps them
		time.Sleep(tunnelNatPortUdpIdleTimeout)
		if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 1025, remote, 443, tcpFlagSyn, 1)) {
			t.Fatal("a SYN was refused")
		}
		check("the idle flows expired")
		if flowCount, tableChargedFlowCount := tunnelNatMemoryTestCounts(tunnelNat); flowCount != 2 || tableChargedFlowCount != 11 {
			t.Fatalf("%d flows in tables that have held %d, want 2 in tables that have held 11", flowCount, tableChargedFlowCount)
		}

		// the tun's mapping ends with its flows
		unmap()
		check("the mapping ended")
		if counted := budget.CountedByteCount(); counted != 11*tableBytes {
			t.Fatalf("the ledger counts %d after the mapping ended, want the tables' %d", counted, 11*tableBytes)
		}
	})
}

// Once a cap's worth of flows has ended, the next new flow remakes the tables
// at the size of the flows they hold: the tables' charge for more is given
// back, and the live flows keep their addresses and ports both ways.
func TestTunnelNatRemakesItsTablesOnceACapOfFlowsHasEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defaults := DefaultTunnelNatSettings()
		budget := NewTransferMemoryBudget(64 * 1024)
		local, remote, _ := tunnelNatPortsTestAddrs(false)
		tunnelNat, _ := tunnelNatMemoryTestNat(t, budget, local)
		entry := tunnelNatTestEntries(false)[0]
		maxFlowCount := tunnelNat.MaxFlowCount()

		// a connection that stays live through the remake
		syn := tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagSyn, 1)
		if !tunnelNat.Egress(syn) {
			t.Fatal("a connection was refused")
		}
		connectionPort := tunnelNatTestSourcePort(t, syn)
		if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remote, 443, entry, connectionPort, tcpFlagSyn|tcpFlagAck, 7000)) {
			t.Fatal("the SYN-ACK was refused")
		}
		// the table fills with datagrams' flows, which then idle out
		for i := range maxFlowCount - 1 {
			if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, uint16(10000+i), remote, 443, nil)) {
				t.Fatalf("flow %d was refused", i)
			}
		}
		if _, tableChargedFlowCount := tunnelNatMemoryTestCounts(tunnelNat); tableChargedFlowCount != maxFlowCount {
			t.Fatalf("tables that have held %d flows, want the cap of %d", tableChargedFlowCount, maxFlowCount)
		}
		time.Sleep(tunnelNatPortUdpIdleTimeout)
		if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagAck, 2)) {
			t.Fatal("the live connection's segment was refused")
		}
		// one more ended flow makes a cap's worth: the sweep the next new flow
		// runs ends the rest, and its add remakes the tables
		if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 1025, remote, 443, tcpFlagSyn, 1)) {
			t.Fatal("a connection was refused")
		}
		if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 1025, remote, 443, tcpFlagSyn, 2)) {
			t.Fatal("a connection on the tuple was refused")
		}
		flowCount, tableChargedFlowCount := tunnelNatMemoryTestCounts(tunnelNat)
		if flowCount != 2 || tableChargedFlowCount != 2 {
			t.Fatalf("%d flows in tables that have held %d, want 2 in remade tables that have held 2", flowCount, tableChargedFlowCount)
		}
		if counted, want := budget.CountedByteCount(), 2*(defaults.FlowMemoryByteCount+defaults.FlowTableMemoryByteCount); counted != want {
			t.Fatalf("the ledger counts %d after the remake, want %d", counted, want)
		}
		segment := tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagAck, 3)
		if !tunnelNat.Egress(segment) || tunnelNatTestSourcePort(t, segment) != connectionPort {
			t.Fatal("the live connection did not keep its port through the remake")
		}
		if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remote, 443, entry, connectionPort, tcpFlagAck, 7001)) {
			t.Fatal("the live connection's reply was refused after the remake")
		}
	})
}

// A closed nat holds nothing for its flows: the flows of a tun that never
// unmapped end, and the tables go with their count, which an ended flow alone
// leaves (TestTunnelNatCountsEachFlowItsMeasuredCost), so its ledger and the
// root over it count nothing. A send that comes after the close opens no flow
// and counts nothing, a new flow's or a live one's, and is owed no reset; a
// late unmap gives nothing back twice. Root cause: a nat had no end, so a
// closed device's kept its flows' tables, 352 bytes for each flow they had
// held, and its own tun's flows, for as long as anything referenced the
// device.
func TestTunnelNatCloseGivesBackItsFlowsAndTheirTables(t *testing.T) {
	defaults := DefaultTunnelNatSettings()
	root := NewTransferMemoryBudget(1024 * 1024)
	budget := NewTransferMemoryBudgetWithParent(64*1024, root)
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat, _ := tunnelNatMemoryTestNat(t, budget, local)
	hostLocal := netip.AddrFrom4([4]byte{198, 51, 100, 77})
	unmapHost, err := tunnelNat.Map([]netip.Addr{hostLocal})
	if err != nil {
		t.Fatal(err)
	}
	datagram := func(source netip.Addr, port uint16) bool {
		t.Helper()
		return tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", source, port, remote, 443, nil))
	}
	for i := range 10 {
		if !datagram(local, uint16(40000+i)) || !datagram(hostLocal, uint16(40000+i)) {
			t.Fatalf("flow %d was refused", i)
		}
	}
	syn := tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagSyn, 1)
	if !tunnelNat.Egress(syn) {
		t.Fatal("a connection was refused")
	}
	if counted, want := budget.CountedByteCount(), 21*(defaults.FlowMemoryByteCount+defaults.FlowTableMemoryByteCount); counted != want || root.CountedByteCount() != want {
		t.Fatalf("the ledger counts %d and its root %d for 21 flows, want %d", counted, root.CountedByteCount(), want)
	}

	check := func(what string) {
		t.Helper()
		if budget.CountedByteCount() != 0 || root.CountedByteCount() != 0 {
			t.Errorf("CLOSED_TUNNEL_NAT_COUNTED: %s: the ledger counts %d and its root %d, want none", what, budget.CountedByteCount(), root.CountedByteCount())
		}
		if flowCount, tableChargedFlowCount := tunnelNatMemoryTestCounts(tunnelNat); flowCount != 0 || tableChargedFlowCount != 0 {
			t.Errorf("CLOSED_TUNNEL_NAT_COUNTED: %s: %d flows in tables that have held %d, want none", what, flowCount, tableChargedFlowCount)
		}
	}
	tunnelNat.Close()
	check("the close")

	// a send already past its multi client's close
	drops := tunnelNat.MappedSourceDropCount()
	if datagram(local, 41000) || datagram(hostLocal, 40000) {
		t.Error("a closed nat let a datagram leave")
	}
	if result := tunnelNat.egress(tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagAck, 2)); result != tunnelNatEgressDropped {
		t.Errorf("a closed nat made %d of a connection's segment, want it dropped with no reset owed", result)
	}
	if got := tunnelNat.MappedSourceDropCount() - drops; got != 3 {
		t.Errorf("a closed nat counted %d drops of 3 packets", got)
	}
	check("the late sends")
	unmapHost()
	tunnelNat.Close()
	check("the late unmap and a second close")

	// a device built without one
	var none *TunnelNat
	none.Close()
}

// A full table evicts a sixteenth of its cap as one without a ledger does,
// and its count stays within the ledger, which holds the cap less an open:
// offered four times its cap, the nat drops nothing and holds at most its
// cap. With no ledger the count cap stands and nothing is counted, and a
// ledger caps the table at most at the count cap.
func TestTunnelNatFullTableEvictsWithinItsLedger(t *testing.T) {
	budget := NewTransferMemoryBudget(64 * 1024)
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat, _ := tunnelNatMemoryTestNat(t, budget, local)
	maxFlowCount := tunnelNat.MaxFlowCount()
	for i := range 4 * maxFlowCount {
		if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, uint16(10000+i), remote, 443, nil)) {
			t.Fatalf("flow %d of a full table was dropped", i)
		}
	}
	if drops := tunnelNat.MappedSourceDropCount(); drops != 0 {
		t.Fatalf("%d packets dropped", drops)
	}
	defaults := DefaultTunnelNatSettings()
	flowCount, tableChargedFlowCount := tunnelNatMemoryTestCounts(tunnelNat)
	if maxFlowCount < flowCount || maxFlowCount < tableChargedFlowCount {
		t.Fatalf("%d flows in tables that have held %d, past the cap of %d", flowCount, tableChargedFlowCount, maxFlowCount)
	}
	if counted, want := budget.CountedByteCount(), ByteCount(flowCount)*defaults.FlowMemoryByteCount+ByteCount(tableChargedFlowCount)*defaults.FlowTableMemoryByteCount; counted != want {
		t.Fatalf("the ledger counts %d, want %d for %d flows in tables that have held %d", counted, want, flowCount, tableChargedFlowCount)
	}
	if budget.TotalByteCount() < budget.CountedByteCount()+defaults.FlowOpenMemoryByteCount {
		t.Fatalf("the ledger counts %d of %d, leaving no room for an open", budget.CountedByteCount(), budget.TotalByteCount())
	}

	unbudgeted := NewTunnelNatWithSettings(DefaultTunnelNatSettings())
	if unbudgeted.MaxFlowCount() != TunnelNatMaxFlowCount {
		t.Fatalf("with no ledger the nat holds up to %d flows, want %d", unbudgeted.MaxFlowCount(), TunnelNatMaxFlowCount)
	}
	if _, err := unbudgeted.Map([]netip.Addr{local}); err != nil {
		t.Fatal(err)
	}
	if !unbudgeted.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, 10000, remote, 443, nil)) {
		t.Fatal("a flow was dropped with no ledger")
	}

	settings := DefaultTunnelNatSettings()
	settings.MemoryBudget = NewTransferMemoryBudget(1024 * 1024)
	settings.MaxFlowCount = 100
	if got := NewTunnelNatWithSettings(settings).MaxFlowCount(); got != 100 {
		t.Fatalf("a ledger for more than the count cap of 100 holds up to %d flows", got)
	}
}

// A device's tunnel nat share is a child of its transfer root, which other
// owners fill. A flow is small work, counted and never refused: a new flow in
// a full root opens and drops nothing, and the packets of live flows, both
// ways, count nothing more. The strict charging dropped the new flow.
func TestTunnelNatFullRootNeverRefusesANewFlow(t *testing.T) {
	root := NewTransferMemoryBudget(64 * 1024)
	ledger := NewTransferMemoryBudgetWithParent(16*1024, root)
	other := NewTransferMemoryBudgetWithParent(64*1024, root)
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat, _ := tunnelNatMemoryTestNat(t, ledger, local)
	entry := tunnelNatTestEntries(false)[0]
	defaults := DefaultTunnelNatSettings()

	datagram := tunnelNatTestPacketWithPorts(t, "udp", local, 40000, remote, 443, nil)
	if !tunnelNat.Egress(datagram) {
		t.Fatal("a flow was refused")
	}
	datagramPort := tunnelNatTestSourcePort(t, datagram)
	syn := tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagSyn, 1)
	if !tunnelNat.Egress(syn) {
		t.Fatal("a connection was refused")
	}
	connectionPort := tunnelNatTestSourcePort(t, syn)
	if !tunnelNat.Return(tunnelNatPortsTestSegment(t, remote, 443, entry, connectionPort, tcpFlagSyn|tcpFlagAck, 7000)) {
		t.Fatal("the SYN-ACK was refused")
	}

	fill := root.Available()
	if !other.TryReserve(fill) {
		t.Fatal("the other owner could not fill the root")
	}
	counted := ledger.CountedByteCount()
	if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, 40001, remote, 443, nil)) {
		t.Fatal("a new flow was refused in a full root")
	}
	if drops := tunnelNat.MappedSourceDropCount(); drops != 0 {
		t.Fatalf("%d packets counted dropped, want none", drops)
	}
	if want := counted + defaults.FlowMemoryByteCount + defaults.FlowTableMemoryByteCount; ledger.CountedByteCount() != want || root.CountedByteCount() != want {
		t.Fatalf("the ledger counts %d and the root %d after the new flow, want %d", ledger.CountedByteCount(), root.CountedByteCount(), want)
	}
	counted = ledger.CountedByteCount()
	if !tunnelNat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, 40000, remote, 443, nil)) {
		t.Fatal("a live flow's datagram was dropped in a full root")
	}
	if !tunnelNat.Return(tunnelNatTestPacketWithPorts(t, "udp", remote, 443, entry, datagramPort, nil)) {
		t.Fatal("a live flow's reply was dropped in a full root")
	}
	if !tunnelNat.Egress(tunnelNatPortsTestSegment(t, local, 1024, remote, 443, tcpFlagAck, 2)) {
		t.Fatal("a live connection's segment was dropped in a full root")
	}
	if ledger.CountedByteCount() != counted || ledger.UsedByteCount() != 0 {
		t.Fatalf("the ledger counts %d and admits %d after live flows' packets, want %d and none", ledger.CountedByteCount(), ledger.UsedByteCount(), counted)
	}
	other.Release(fill)
}

// What a tunnel nat really holds is within its charge, measured at the caps of
// the sdk's tunnel nat shares at 28, 32 and 64 MiB (448 KiB, 512 KiB and 1 MiB):
// an open allocates no more than it reserves, over every flow the table opens
// before it is full, and the live heap of the table, full and evicting with
// thirty-two times its cap offered, its tables remade along the way, is
// within what its ledger holds, less what Go's maps hold however few entries
// they have. Runs in a process of its own, so no other test's work is in its
// readings.
func TestTunnelNatFlowMemory(t *testing.T) {
	if tunnelNatMemoryTestIsolated(t) {
		return
	}
	// a map's directory and table headers, whatever its entries
	const allowance = 16 * 1024
	samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		metrics.Read(samples)
		return int64(samples[0].Value.Uint64())
	}
	var memStats runtime.MemStats
	allocated := func() int64 {
		runtime.ReadMemStats(&memStats)
		return int64(memStats.TotalAlloc)
	}
	local := netip.AddrFrom4([4]byte{10, 77, 0, 2})
	for _, share := range []ByteCount{448 * 1024, 512 * 1024, 1024 * 1024} {
		budget := NewTransferMemoryBudget(share)
		settings := DefaultTunnelNatSettings()
		settings.MemoryBudget = budget
		settings.Log = NewNoopLogger()
		tunnelNat := NewTunnelNatWithSettings(settings)
		unmap, err := tunnelNat.Map([]netip.Addr{local})
		if err != nil {
			t.Fatal(err)
		}
		maxFlowCount := tunnelNat.MaxFlowCount()
		// a new flow per datagram, built before any reading
		packets := make([][]byte, tunnelNatMemoryTestOfferedFactor*maxFlowCount)
		for i := range packets {
			packet := make([]byte, Ipv4HeaderSizeWithoutExtensions+UdpHeaderSize)
			packet[0] = 0x45
			binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
			packet[8] = 64
			packet[9] = byte(ipProtocolNumberUdp)
			copy(packet[12:16], local.AsSlice())
			copy(packet[16:20], []byte{198, 51, 100, 7})
			binary.BigEndian.PutUint16(packet[20:22], uint16(10000+i%50000))
			binary.BigEndian.PutUint16(packet[22:24], uint16(443+i/50000))
			binary.BigEndian.PutUint16(packet[24:26], UdpHeaderSize)
			packets[i] = packet
		}
		egress := func(packet []byte) {
			if !tunnelNat.Egress(packet) {
				t.Fatalf("share %d: a new flow was dropped", share)
			}
		}

		const warmCount = 64
		heapBefore := heap()
		for _, packet := range packets[:warmCount] {
			egress(packet)
		}
		allocatedBefore := allocated()
		for _, packet := range packets[warmCount:maxFlowCount] {
			egress(packet)
		}
		openCount := int64(maxFlowCount - warmCount)
		allocatedPerOpen := (allocated() - allocatedBefore) / openCount
		// each open counts its charge before it opens
		reservedPerOpen := int64(DefaultTunnelNatSettings().FlowOpenMemoryByteCount)
		for _, packet := range packets[maxFlowCount:] {
			egress(packet)
		}
		held := heap() - heapBefore
		charged := int64(budget.CountedByteCount())
		flowCount, _ := tunnelNatMemoryTestCounts(tunnelNat)
		t.Logf("share=%d cap=%d open: allocated/op=%d reserved/op=%d; full with %d offered: flows=%d heap=%d (%.0f a flow) charged=%d",
			share, maxFlowCount, allocatedPerOpen, reservedPerOpen, len(packets), flowCount, held, float64(held)/float64(flowCount), charged)
		if reservedPerOpen < allocatedPerOpen {
			t.Errorf("share %d: an open allocates %d bytes, past the %d it reserves", share, allocatedPerOpen, reservedPerOpen)
		}
		if charged+allowance < held {
			t.Errorf("share %d: the table holds %d bytes, past the %d its ledger holds (+%d allowance)", share, held, charged, allowance)
		}
		unmap()
		runtime.KeepAlive(packets)
	}
}

// How many times its cap a full table is offered: enough ended flows to grow
// tables that were never remade past their charge.
const tunnelNatMemoryTestOfferedFactor = 32

// The variable that names the test a process of this binary runs alone.
const tunnelNatMemoryTestIsolatedEnv = "URNETWORK_TEST_TUNNEL_NAT_MEMORY_ISOLATED"

// Runs the test in a process of its own and reports true, unless this is
// that process.
func tunnelNatMemoryTestIsolated(t *testing.T) bool {
	t.Helper()
	if os.Getenv(tunnelNatMemoryTestIsolatedEnv) == t.Name() {
		return false
	}
	command := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	command.Env = append(os.Environ(), tunnelNatMemoryTestIsolatedEnv+"="+t.Name())
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated test failed: %v\n%s", err, output)
	}
	t.Logf("isolated test:\n%s", output)
	return true
}

// The full table's room as makeRoomWithLock made it at 89a1966b: a sweep of
// the expired flows, then, when the table or its TCP share was still full, a
// second pass over what was left that ranked it for eviction. The reference
// the one pass is held to (TestTunnelNatOnePassRoomMatchesTheSweepAndScan),
// kept in the test alone. It shares with the table the flows' expiry and rank,
// the table's fullness and the removal of a flow, which the one pass left as
// they were.
func tunnelNatPortsTestReferenceMakeRoomWithLock(ports *tunnelNatPorts, now time.Time, tcp bool) bool {
	sweep := func() {
		ports.sweepTime = now
		for _, flow := range ports.flows {
			if flow.expired(now) {
				ports.removeWithLock(flow)
			}
		}
	}
	evict := func(tcpOnly bool) {
		candidates := ports.evictionCandidates[:0]
		var leastActiveLive *tunnelNatPortFlow
		for _, flow := range ports.flows {
			if tcpOnly && flow.key.protocol != ipProtocolNumberTcp {
				continue
			}
			if rank := flow.evictionRank(now); rank < tunnelNatPortLiveRank {
				candidates = append(candidates, tunnelNatPortEvictionCandidate{flow: flow, rank: rank})
			} else if leastActiveLive == nil || flow.activeTime.Before(leastActiveLive.activeTime) {
				leastActiveLive = flow
			}
		}
		if len(candidates) == 0 {
			if leastActiveLive != nil {
				ports.removeWithLock(leastActiveLive)
			}
			return
		}
		slices.SortFunc(candidates, func(a tunnelNatPortEvictionCandidate, b tunnelNatPortEvictionCandidate) int {
			if a.rank != b.rank {
				return a.rank - b.rank
			}
			return a.flow.activeTime.Compare(b.flow.activeTime)
		})
		for _, candidate := range candidates[:min(len(candidates), max(1, ports.maxFlowCount/16))] {
			ports.removeWithLock(candidate.flow)
		}
		clear(candidates)
		ports.evictionCandidates = candidates[:0]
	}
	full, tcpFull := ports.fullWithLock(tcp)
	if !full {
		if tunnelNatPortSweepInterval <= now.Sub(ports.sweepTime) {
			sweep()
		}
		return true
	}
	sweep()
	if full, tcpFull = ports.fullWithLock(tcp); !full {
		return true
	}
	evict(tcpFull)
	full, _ = ports.fullWithLock(tcp)
	return !full
}

// A new flow at a full table drops the expired flows and ranks the rest for
// eviction in one pass (makeRoomWithLock). Over 2,000 seeded tables at caps
// from 16 to the iOS share's 1,169, the one pass and the reference, the sweep
// and the scan it replaced, each given the same table, report the same room,
// drop the same expired flows, evict the same flows, and leave the same ledger
// count, counters and sweep time, and eviction candidates of the same
// capacity, cleared. A seed's table holds live flows alone, answered and
// active within the reaper, as a phone's apps keep theirs; or flows of every
// protocol and state, idle at, a nanosecond or a second either side of, and
// between every timeout; or more flows than its cap, its TCP share just full
// and a few connections more that expire, so the drop frees the share and
// leaves the table full by count, which no table reaches but which the one
// pass still meets as the scan did.
// Three seeds in four play their table on through 16 rooms, with activity,
// time and a new flow between them, every flow active at a time of its own, so
// every rank is strict and both tables must stay the same. The fourth gives
// many flows one time, so ties fall at the eviction's cut, where either table
// may take any of the tied flows as its map's order has it: there each room
// starts from a new table, and the evicted flows must match by rank and time.
// Every path is reached: a table not full, with and without its interval's
// sweep, a sweep that makes room, a live flow evicted, candidates within and
// past their capacity, the TCP share alone, a tie at the cut, and a table past
// its cap whose drop frees its TCP share. A failure names its seed.
func TestTunnelNatOnePassRoomMatchesTheSweepAndScan(t *testing.T) {
	// the rooms of each kind the seeds made, every one of which must be some
	var coverage struct {
		notFull             int
		notFullSweep        int
		sweptRoom           int
		evictLive           int
		evictRanked         int
		evictPastCapacity   int
		evictTcpOnly        int
		pastCapTcpShareFree int
		tiedCut             int
	}
	defaults := DefaultTunnelNatSettings()
	timeouts := []time.Duration{
		tunnelNatPortDnsAnsweredTimeout,
		tunnelNatPortTcpCloseTimeout,
		tunnelNatPortTcpReapTimeout,
		tunnelNatPortUdpIdleTimeout,
		tunnelNatPortTcpIdleTimeout,
	}
	for seed := uint64(1); seed <= 2000; seed += 1 {
		// a fixed generator, so that a seed replays its tables and activity
		r := rand.New(rand.NewPCG(seed, 0x74756e6e656c6e61))
		ties := seed%4 == 0
		pastCap := seed%20 == 7
		allLive := !pastCap && r.IntN(10) < 3
		tcpPercent := 50
		if r.IntN(4) == 0 {
			tcpPercent = 95
		}
		var maxFlowCount int
		switch p := r.IntN(100); {
		case p < 5:
			maxFlowCount = tunnelNatPortMinFlowCount
		case p < 55:
			maxFlowCount = 17 + r.IntN(48)
		case p < 95:
			maxFlowCount = 65 + r.IntN(192)
		case p < 99:
			maxFlowCount = 257 + r.IntN(912)
		default:
			maxFlowCount = 1169
		}
		trialCount, stepCount := 1, 16
		if ties {
			// which tied flow goes is the map's order, so a tie seed's
			// tables never play on past a room
			trialCount, stepCount = 6, 1
		}
		for trial := range trialCount {
			newTable := func() *tunnelNatPorts {
				return newTunnelNatPortsWithMemory(maxFlowCount, tunnelNatPortMemory{
					budget:         NewTransferMemoryBudget(1024 * 1024 * 1024),
					flowByteCount:  defaults.FlowMemoryByteCount,
					tableByteCount: defaults.FlowTableMemoryByteCount,
					openByteCount:  defaults.FlowOpenMemoryByteCount,
				})
			}
			reference, onePass := newTable(), newTable()
			tables := []*tunnelNatPorts{reference, onePass}
			now := time.Unix(1_800_000_000, 0)
			// in a strict seed, the times flows have been active at, each
			// one flow's
			activeTimes := map[int64]bool{}
			// a time no flow has been active at, from at, moving by step
			unique := func(at time.Time, step time.Duration) time.Time {
				if ties {
					return at
				}
				for activeTimes[at.UnixNano()] {
					at = at.Add(step)
				}
				activeTimes[at.UnixNano()] = true
				return at
			}
			// the flows the tables hold, as they were added
			var live []*tunnelNatPortFlow
			flowIndex := 0
			// a flow both tables hold, the same flow: a room only removes
			// flows, leaving each as it was, and activity reaches it in both
			newFlow := func(tcp bool, activeTime time.Time, settled bool) *tunnelNatPortFlow {
				flowIndex += 1
				protocol, remotePort := ipProtocolNumberTcp, uint16(443)
				if !tcp {
					switch p := r.IntN(100); {
					case p < 45:
						protocol, remotePort = ipProtocolNumberUdp, 53
					case p < 80:
						protocol, remotePort = ipProtocolNumberUdp, 443
					default:
						protocol, remotePort = ipProtocolNumberIcmp4, 0
					}
				}
				local := tunnelNatPortEndpointOf([]byte{10, 0, 0, 2}, binary.BigEndian.AppendUint16(nil, uint16(flowIndex)))
				remote := tunnelNatPortEndpointOf([]byte{203, 0, 113, byte(1 + r.IntN(8))}, binary.BigEndian.AppendUint16(nil, remotePort))
				flow := &tunnelNatPortFlow{
					key:        tunnelNatPortKey{protocol: protocol, local: local, remote: remote},
					entry:      uint8(flowIndex % tunnelNatAddressCount),
					ipv4:       true,
					port:       uint16(tunnelNatPortFirst + flowIndex/tunnelNatAddressCount),
					activeTime: activeTime,
				}
				switch {
				case settled && allLive:
					flow.replied = true
				case settled:
					// as its packets left it
					flow.replied = r.IntN(100) < 70
					if tcp {
						flow.finOut = r.IntN(100) < 15
						flow.finIn = r.IntN(100) < 15
						flow.reset = r.IntN(100) < 8
					}
				}
				for _, ports := range tables {
					ports.countOpenWithLock()
					ports.addWithLock(flow)
				}
				live = append(live, flow)
				return flow
			}
			func() {
				for _, ports := range tables {
					ports.stateLock.Lock()
					defer ports.stateLock.Unlock()
				}

				// how long a flow has been idle: at a timeout or a nanosecond
				// or a second either side of it, a few seconds, or to 20
				// minutes; a live flow well within the reaper; and in a tie
				// seed in whole seconds, few of them
				idle := func() time.Duration {
					d := time.Duration(r.Int64N(int64(10 * time.Second)))
					switch p := r.IntN(100); {
					case allLive && p < 10:
						d = tunnelNatPortDnsAnsweredTimeout + time.Duration(r.IntN(3)-1)
					case allLive && p < 50:
						d = time.Duration(r.Int64N(int64(tunnelNatPortTcpReapTimeout / 2)))
					case allLive:
					case p < 40:
						d = timeouts[r.IntN(len(timeouts))] + []time.Duration{0, -time.Nanosecond, time.Nanosecond, -time.Second, time.Second}[r.IntN(5)]
					case p < 70:
					default:
						d = time.Duration(r.Int64N(int64(20 * time.Minute)))
					}
					if ties {
						return d.Truncate(10 * time.Second)
					}
					return d
				}
				if pastCap {
					// the TCP share just full of live connections, a few more
					// reset long enough ago to expire, and unanswered flows of
					// the other protocols past the cap by more than those: the
					// drop frees the TCP share and leaves the table full by
					// count, so the eviction takes the unanswered flows, of
					// every protocol, before any live connection
					const otherKind, liveKind, expiringKind = 0, 1, 2
					liveCount := reference.tcpMaxFlowCount() - 1 - r.IntN(2)
					expiringCount := reference.tcpMaxFlowCount() - liveCount + r.IntN(2)
					kinds := make([]int, maxFlowCount+expiringCount+r.IntN(maxFlowCount/4+1))
					for i := range liveCount + expiringCount {
						kinds[i] = liveKind
						if i < expiringCount {
							kinds[i] = expiringKind
						}
					}
					r.Shuffle(len(kinds), func(i int, j int) {
						kinds[i], kinds[j] = kinds[j], kinds[i]
					})
					for _, kind := range kinds {
						d := time.Duration(r.Int64N(int64(10 * time.Second)))
						if kind == expiringKind {
							d += tunnelNatPortTcpCloseTimeout
						}
						flow := newFlow(kind != otherKind, unique(now.Add(-d), -time.Nanosecond), false)
						flow.replied = kind != otherKind
						flow.reset = kind == expiringKind
					}
				} else {
					fillCount := maxFlowCount
					switch p := r.IntN(100); {
					case p < 15:
						fillCount = maxFlowCount - 1 - r.IntN(3)
					case p < 25:
						fillCount = r.IntN(maxFlowCount)
					}
					for range fillCount {
						newFlow(r.IntN(100) < tcpPercent, unique(now.Add(-idle()), -time.Nanosecond), true)
					}
				}
				// the candidates' capacity earlier evictions left
				capacity := 0
				switch r.IntN(4) {
				case 1:
					capacity = r.IntN(maxFlowCount/4 + 1)
				case 2:
					capacity = maxFlowCount
				case 3:
					capacity = 1 + r.IntN(2*maxFlowCount)
				}
				for _, ports := range tables {
					if 0 < capacity {
						ports.evictionCandidates = make([]tunnelNatPortEvictionCandidate, 0, capacity)
					}
				}
				if r.IntN(2) == 0 {
					sweepTime := now.Add(-time.Duration(r.Int64N(int64(time.Minute))))
					reference.sweepTime, onePass.sweepTime = sweepTime, sweepTime
				}

				var step int
				var tcp bool
				fail := func(format string, a ...any) {
					t.Helper()
					t.Fatalf("seed %d trial %d room %d (cap %d, tcp %t, ties %t, live %t, past cap %t): "+format,
						append([]any{seed, trial, step, maxFlowCount, tcp, ties, allLive, pastCap}, a...)...)
				}
				for step = range stepCount {
					if 0 < step {
						// time passes, and some flows are active
						var d time.Duration
						switch p := r.IntN(100); {
						case p < 55 || allLive && p < 85:
							d = time.Duration(r.Int64N(int64(2 * time.Second)))
						case p < 80 || allLive:
							d = time.Duration(r.Int64N(int64(time.Minute)))
						case p < 93:
							d = time.Duration(r.Int64N(int64(400 * time.Second)))
						default:
							d = time.Duration(r.Int64N(int64(20 * time.Minute)))
						}
						now = now.Add(d)
						for range r.IntN(6) {
							if len(live) == 0 {
								break
							}
							flow := live[r.IntN(len(live))]
							now = unique(now.Add(time.Duration(1+r.Int64N(int64(500*time.Millisecond)))), time.Nanosecond)
							var flags byte
							if flow.key.protocol == ipProtocolNumberTcp {
								switch p := r.IntN(100); {
								case allLive:
									flags = tcpFlagAck
								case p < 10:
									flags = tcpFlagFin | tcpFlagAck
								case p < 13:
									flags = tcpFlagRst
								default:
									flags = tcpFlagAck
								}
							}
							flow.observe(flags, r.IntN(2) == 0, now)
						}
						now = now.Add(time.Nanosecond)
						// a room that falls on a flow's timeout, or a
						// nanosecond either side of it
						if 0 < len(live) && r.IntN(5) == 0 {
							flow := live[r.IntN(len(live))]
							at := flow.activeTime.Add(timeouts[r.IntN(len(timeouts))] + time.Duration(r.IntN(3)-1))
							if now.Before(at) {
								now = at
							}
						}
					}
					// the time the new flow is active at
					now = unique(now, time.Nanosecond)
					tcp = r.IntN(100) < tcpPercent || pastCap && r.IntN(100) < 95

					// what the room takes, read from the table before it
					full, tcpFull := reference.fullWithLock(tcp)
					if !full {
						if tunnelNatPortSweepInterval <= now.Sub(reference.sweepTime) {
							coverage.notFullSweep += 1
						} else {
							coverage.notFull += 1
						}
					} else {
						flowCount, tcpFlowCount := len(reference.flows), reference.tcpFlowCount
						for _, flow := range live {
							if flow.expired(now) {
								flowCount -= 1
								if flow.key.protocol == ipProtocolNumberTcp {
									tcpFlowCount -= 1
								}
							}
						}
						tcpFullAfter := tcp && reference.tcpMaxFlowCount() <= tcpFlowCount
						if !tcpFullAfter && flowCount < reference.maxFlowCount {
							coverage.sweptRoom += 1
						} else {
							if tcpFullAfter != tcpFull {
								coverage.pastCapTcpShareFree += 1
							}
							if tcpFullAfter {
								coverage.evictTcpOnly += 1
							}
							// the eviction's keys, rank and time, of what is left
							var candidateKeys []time.Time
							var liveTimes []time.Time
							for _, flow := range live {
								if flow.expired(now) || tcpFullAfter && flow.key.protocol != ipProtocolNumberTcp {
									continue
								}
								switch rank := flow.evictionRank(now); {
								case rank < tunnelNatPortLiveRank:
									// a rank's flows come before every later rank's
									candidateKeys = append(candidateKeys, flow.activeTime.Add(time.Duration(rank)*1000*time.Hour))
								default:
									liveTimes = append(liveTimes, flow.activeTime)
								}
							}
							switch {
							case len(candidateKeys) == 0:
								coverage.evictLive += 1
							case len(candidateKeys) <= cap(reference.evictionCandidates):
								coverage.evictRanked += 1
							default:
								coverage.evictPastCapacity += 1
							}
							if ties {
								slices.SortFunc(candidateKeys, time.Time.Compare)
								slices.SortFunc(liveTimes, time.Time.Compare)
								cut := min(len(candidateKeys), max(1, reference.maxFlowCount/16))
								if cut < len(candidateKeys) && candidateKeys[cut-1].Equal(candidateKeys[cut]) ||
									len(candidateKeys) == 0 && 2 <= len(liveTimes) && liveTimes[0].Equal(liveTimes[1]) {
									coverage.tiedCut += 1
								}
							}
						}
					}

					// both make room, each with a new flow's open counted
					for _, ports := range tables {
						ports.countOpenWithLock()
					}
					referenceOk := tunnelNatPortsTestReferenceMakeRoomWithLock(reference, now, tcp)
					ok := onePass.makeRoomWithLock(now, tcp)

					if ok != referenceOk {
						fail("room %t, the sweep and scan's %t", ok, referenceOk)
					}
					for i, ports := range tables {
						if len(ports.flows) != len(ports.returns) {
							fail("table %d holds %d flows and %d returns", i, len(ports.flows), len(ports.returns))
						}
						tcpFlowCount := 0
						for _, flow := range ports.flows {
							if ports.returns[flow.returnKey()] != flow {
								fail("table %d lost the return of a flow it holds", i)
							}
							if flow.key.protocol == ipProtocolNumberTcp {
								tcpFlowCount += 1
							}
						}
						if tcpFlowCount != ports.tcpFlowCount {
							fail("table %d counts %d connections and holds %d", i, ports.tcpFlowCount, tcpFlowCount)
						}
						if len(ports.evictionCandidates) != 0 {
							fail("table %d keeps %d eviction candidates", i, len(ports.evictionCandidates))
						}
						for _, candidate := range ports.evictionCandidates[:cap(ports.evictionCandidates)] {
							if candidate.flow != nil {
								fail("table %d keeps a flow in its candidates' capacity", i)
							}
						}
					}
					if onePass.removedFlowCount != reference.removedFlowCount {
						fail("%d flows ended, the sweep and scan's %d", onePass.removedFlowCount, reference.removedFlowCount)
					}
					if counted, referenceCounted := onePass.memory.budget.CountedByteCount(), reference.memory.budget.CountedByteCount(); counted != referenceCounted {
						fail("the ledger counts %d, the sweep and scan's %d", counted, referenceCounted)
					}
					if !onePass.sweepTime.Equal(reference.sweepTime) {
						fail("swept at %v, the sweep and scan at %v", onePass.sweepTime, reference.sweepTime)
					}
					if cap(onePass.evictionCandidates) != cap(reference.evictionCandidates) {
						fail("candidates of capacity %d, the sweep and scan's %d", cap(onePass.evictionCandidates), cap(reference.evictionCandidates))
					}
					// the flows each dropped: every expired one alike, and by
					// eviction the same flows, or in a tie seed the same ranks
					// and times
					var evictedKeys, referenceEvictedKeys []time.Time
					sameFlows := true
					for _, flow := range live {
						held, referenceHeld := onePass.flows[flow.key] == flow, reference.flows[flow.key] == flow
						if flow.expired(now) {
							if held != referenceHeld {
								fail("an expired flow held %t, by the sweep and scan %t", held, referenceHeld)
							}
							continue
						}
						if held != referenceHeld {
							sameFlows = false
						}
						key := flow.activeTime.Add(time.Duration(flow.evictionRank(now)) * 1000 * time.Hour)
						if !held {
							evictedKeys = append(evictedKeys, key)
						}
						if !referenceHeld {
							referenceEvictedKeys = append(referenceEvictedKeys, key)
						}
					}
					if !ties && !sameFlows {
						fail("evicted other flows than the sweep and scan")
					}
					slices.SortFunc(evictedKeys, time.Time.Compare)
					slices.SortFunc(referenceEvictedKeys, time.Time.Compare)
					if !slices.EqualFunc(evictedKeys, referenceEvictedKeys, time.Time.Equal) {
						fail("evicted %d flows of ranks and times %v, the sweep and scan %d of %v",
							len(evictedKeys), evictedKeys, len(referenceEvictedKeys), referenceEvictedKeys)
					}

					if !ok {
						for _, ports := range tables {
							ports.uncountOpenWithLock()
						}
					}
					live = slices.DeleteFunc(live, func(flow *tunnelNatPortFlow) bool {
						return reference.flows[flow.key] != flow
					})
					if ok && step+1 < stepCount {
						flow := newFlow(tcp, now, false)
						flags := byte(0)
						if tcp {
							flags = tcpFlagSyn
						}
						flow.observe(flags, true, now)
						// its answer, in a table of live flows, and for half of
						// the others
						if allLive || r.IntN(2) == 0 {
							now = unique(now.Add(time.Duration(1+r.Int64N(int64(50*time.Millisecond)))), time.Nanosecond)
							if tcp {
								flags = tcpFlagSyn | tcpFlagAck
							}
							flow.observe(flags, false, now)
						}
					}
				}
			}()
		}
	}
	t.Logf("rooms: %+v", coverage)
	if coverage.notFull == 0 || coverage.notFullSweep == 0 || coverage.sweptRoom == 0 ||
		coverage.evictLive == 0 || coverage.evictRanked == 0 || coverage.evictPastCapacity == 0 ||
		coverage.evictTcpOnly == 0 || coverage.pastCapTcpShareFree == 0 || coverage.tiedCut == 0 {
		t.Fatalf("a kind of room no seed made: %+v", coverage)
	}
}

// A new flow at a full table of live flows, each answered and active within
// the provider's reaper, as a phone's apps keep theirs: each new flow evicts
// the least recently active flow, and is answered in turn, so the table stays
// full of live flows and every new flow passes over all of them. At the cap of
// the iOS packet tunnel's share (1,169 flows at 32 MiB) and at the default cap
// (16,384), through Egress and Return as the device's packets take them.
func BenchmarkTunnelNatNewFlowAtAFullTableIosCap(b *testing.B) {
	settings := DefaultTunnelNatSettings()
	settings.MemoryBudget = NewTransferMemoryBudget(512 * 1024)
	benchmarkTunnelNatNewFlowAtAFullTable(b, settings, 1169)
}

func BenchmarkTunnelNatNewFlowAtAFullTableDefaultCap(b *testing.B) {
	benchmarkTunnelNatNewFlowAtAFullTable(b, DefaultTunnelNatSettings(), TunnelNatMaxFlowCount)
}

func benchmarkTunnelNatNewFlowAtAFullTable(b *testing.B, settings *TunnelNatSettings, maxFlowCount int) {
	settings.Log = NewNoopLogger()
	tunnelNat := NewTunnelNatWithSettings(settings)
	local := [4]byte{10, 77, 0, 2}
	if _, err := tunnelNat.Map([]netip.Addr{netip.AddrFrom4(local)}); err != nil {
		b.Fatal(err)
	}
	if got := tunnelNat.MaxFlowCount(); got != maxFlowCount {
		b.Fatalf("the nat holds up to %d flows, want %d", got, maxFlowCount)
	}
	datagram := make([]byte, Ipv4HeaderSizeWithoutExtensions+UdpHeaderSize)
	reply := make([]byte, len(datagram))
	// flow i's datagram, from port 10000 + i%50000 to 198.51.100.(1 +
	// i/50000), and its reply to the entry and port it left from
	open := func(i int) {
		header := func(packet []byte, source []byte, sourcePort uint16, destination []byte, destinationPort uint16) {
			clear(packet)
			packet[0] = 0x45
			binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
			packet[8] = 64
			packet[9] = byte(ipProtocolNumberUdp)
			copy(packet[12:16], source)
			copy(packet[16:20], destination)
			binary.BigEndian.PutUint16(packet[20:22], sourcePort)
			binary.BigEndian.PutUint16(packet[22:24], destinationPort)
			binary.BigEndian.PutUint16(packet[24:26], UdpHeaderSize)
		}
		remote := [4]byte{198, 51, 100, byte(1 + i/50000)}
		header(datagram, local[:], uint16(10000+i%50000), remote[:], 443)
		if !tunnelNat.Egress(datagram) {
			b.Fatalf("flow %d was dropped", i)
		}
		header(reply, remote[:], 443, datagram[12:16], binary.BigEndian.Uint16(datagram[20:22]))
		if !tunnelNat.Return(reply) {
			b.Fatalf("flow %d's reply was dropped", i)
		}
	}
	for i := range maxFlowCount {
		open(i)
	}
	b.ReportAllocs()
	// a flow's tuple comes again three caps of new flows on, long after the
	// table evicted its flow
	for i := 0; b.Loop(); i += 1 {
		open(maxFlowCount + i%(3*maxFlowCount))
	}
	flowCount, _ := tunnelNatMemoryTestCounts(tunnelNat)
	if flowCount != maxFlowCount || tunnelNat.MappedSourceDropCount() != 0 {
		b.Fatalf("%d flows of a cap of %d, %d packets dropped", flowCount, maxFlowCount, tunnelNat.MappedSourceDropCount())
	}
}

package connect

// The tunnel nat's ledger (tunnel_nat_ports.go, "Memory"): each flow is
// counted its own state for its life and the tables their entries at the most
// flows they have held, the cap is what the ledger holds, a full table evicts
// within it, a full ledger never refuses a new flow, and what a table really
// holds is within its count.

import (
	"encoding/binary"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"runtime/metrics"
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

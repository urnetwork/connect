// Memory bounds of the tunnel nat (tunnel_nat.go, tunnel_nat_ports.go) and of
// the remote multi client's per-flow and per-exit state that sits behind it
// (ip_remote_multi_client_tunnel_nat.go, ip_remote_multi_client_affinity_sources.go,
// the quarantine fields of multiClientChannel). A device runs for days, so
// none of this may grow with the flows, sources, tuns or episodes it sees:
//   - the port table holds at most its cap of flows, and its flows of a tun
//     end with the tun's last mapping;
//   - a drop from a source no tun mapped is counted in a fixed array, logged at
//     most once an interval per family, and allocates nothing;
//   - one flow records at most affinitySourceMaxCount distinct sources;
//   - a quarantine episode is a handful of scalars on its channel, and a set
//     and lift allocate nothing.
package connect

import (
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A UDP datagram of the device from local's port to remote's port 443.
func memoryBoundTunnelNatUdp(local netip.Addr, localPort int, remote netip.Addr) []byte {
	version := 4
	if local.Is6() {
		version = 6
	}
	return ipOosUdpPacket(&IpPath{
		Version:         version,
		Protocol:        IpProtocolUdp,
		SourceIp:        net.IP(local.AsSlice()),
		SourcePort:      localPort,
		DestinationIp:   net.IP(remote.AsSlice()),
		DestinationPort: 443,
	}, []byte("ping"))
}

// A SYN of the device from local's port to remote's port 443.
func memoryBoundTunnelNatSyn(local netip.Addr, localPort int, remote netip.Addr) []byte {
	return ipOosTcpPacketSequence(&IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IP(local.AsSlice()),
		SourcePort:      localPort,
		DestinationIp:   net.IP(remote.AsSlice()),
		DestinationPort: 443,
	}, tcpFlagSyn, 1000, nil)
}

// The port table's flows, return entries and TCP connections.
func memoryBoundTunnelNatCounts(tunnelNat *TunnelNat) (flowCount int, returnCount int, tcpFlowCount int) {
	tunnelNat.ports.stateLock.Lock()
	defer tunnelNat.ports.stateLock.Unlock()
	return len(tunnelNat.ports.flows), len(tunnelNat.ports.returns), tunnelNat.ports.tcpFlowCount
}

// The port table under flow churn, in rounds of 4, 16 and 64 times its cap of
// new UDP flows and unanswered SYNs spread over 200 remotes. After every
// packet the table holds at most its cap of flows and return entries, and TCP
// at most its fifteen-sixteenths share. Each round fills the table to exactly
// its cap whatever the input, and once every flow has idled past its lifetime
// the next new flow sweeps the table down to itself.
func TestMemoryBoundTunnelNatFlowTableUnderChurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 256
		local, _, _ := tunnelNatPortsTestAddrs(false)
		tunnelNat := NewTunnelNatWithMaxFlowCount(maxFlowCount)
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		tcpMaxFlowCount := tunnelNat.ports.tcpMaxFlowCount()
		remoteOf := func(i int) netip.Addr {
			return netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + i%200)})
		}

		peakFlowCounts := []int{}
		for _, scale := range []int{4, 16, 64} {
			packetCount := scale * maxFlowCount
			peakFlowCount := 0
			for i := range packetCount {
				localPort := 1024 + i%60000
				if i%2 == 0 {
					tunnelNat.Egress(memoryBoundTunnelNatUdp(local, localPort, remoteOf(i)))
				} else {
					tunnelNat.Egress(memoryBoundTunnelNatSyn(local, localPort, remoteOf(i)))
				}
				flowCount, returnCount, tcpFlowCount := memoryBoundTunnelNatCounts(tunnelNat)
				if maxFlowCount < flowCount || maxFlowCount < returnCount {
					t.Fatalf("x%d packet %d: %d flows and %d return entries, over the cap %d", scale, i, flowCount, returnCount, maxFlowCount)
				}
				if tcpMaxFlowCount < tcpFlowCount {
					t.Fatalf("x%d packet %d: %d connections, over the TCP share %d", scale, i, tcpFlowCount, tcpMaxFlowCount)
				}
				peakFlowCount = max(peakFlowCount, flowCount)
			}
			if peakFlowCount != maxFlowCount {
				t.Fatalf("x%d: peak %d flows, want the cap %d", scale, peakFlowCount, maxFlowCount)
			}
			peakFlowCounts = append(peakFlowCounts, peakFlowCount)

			// every flow idles past its lifetime; the next new flow sweeps them
			time.Sleep(DefaultTunnelNatSettings().TcpIdleTimeout + DefaultTunnelNatSettings().SweepInterval)
			if !tunnelNat.Egress(memoryBoundTunnelNatUdp(local, 65000, remoteOf(0))) {
				t.Fatalf("x%d: a new flow was refused by an expired table", scale)
			}
			if flowCount, returnCount, tcpFlowCount := memoryBoundTunnelNatCounts(tunnelNat); flowCount != 1 || returnCount != 1 || tcpFlowCount != 0 {
				t.Fatalf("x%d: %d flows, %d return entries and %d connections after the sweep, want only the new flow", scale, flowCount, returnCount, tcpFlowCount)
			}
		}
		t.Logf("peak flows by round %v at a cap of %d", peakFlowCounts, maxFlowCount)
	})
}

// Tuns come and go for days: 4,096 local addresses, at most four mapped at a
// time, each sending eight flows before its unmap. The nat holds a mapping
// only for each address still mapped, and flows only of those addresses; when
// the last address is unmapped it holds nothing.
func TestMemoryBoundTunnelNatMapChurnForgetsEveryLocal(t *testing.T) {
	const localCount = 4096
	const mappedCount = 4
	const flowsPerLocal = 8
	tunnelNat := NewTunnelNatWithMaxFlowCount(1024)
	_, remote, _ := tunnelNatPortsTestAddrs(true)
	localOf := func(k int) netip.Addr {
		return netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0x01, 0, 0, 0, 0, 0, 0, 0, 0, byte(k >> 8), byte(k)})
	}

	type mapping struct {
		local netip.Addr
		unmap func()
	}
	mappings := []mapping{}
	check := func(k int) {
		t.Helper()
		mapped := map[netip.Addr]bool{}
		for _, m := range mappings {
			mapped[m.local] = true
		}
		tunnelNat.stateLock.Lock()
		localMappingCount := len(tunnelNat.localMappings)
		tunnelNat.stateLock.Unlock()
		if len(mapped) < localMappingCount {
			t.Fatalf("local %d: %d local mappings held, %d mapped", k, localMappingCount, len(mapped))
		}
		tunnelNat.ports.stateLock.Lock()
		defer tunnelNat.ports.stateLock.Unlock()
		for _, flow := range tunnelNat.ports.flows {
			if !mapped[flow.localAddr()] {
				t.Fatalf("local %d: a flow of the unmapped %s outlived its tun", k, flow.localAddr())
			}
		}
		if len(mapped)*flowsPerLocal < len(tunnelNat.ports.flows) || len(tunnelNat.ports.flows) < len(tunnelNat.ports.returns) {
			t.Fatalf("local %d: %d flows and %d return entries for %d mapped locals", k, len(tunnelNat.ports.flows), len(tunnelNat.ports.returns), len(mapped))
		}
	}
	for k := range localCount {
		local := localOf(k + 1)
		unmap, err := tunnelNat.Map([]netip.Addr{local})
		if err != nil {
			t.Fatal(err)
		}
		mappings = append(mappings, mapping{local: local, unmap: unmap})
		for f := range flowsPerLocal {
			if !tunnelNat.Egress(memoryBoundTunnelNatUdp(local, 40000+f, remote)) {
				t.Fatalf("local %d flow %d: egress refused", k, f)
			}
		}
		if mappedCount < len(mappings) {
			mappings[0].unmap()
			mappings = mappings[1:]
		}
		check(k)
	}
	for _, m := range mappings {
		m.unmap()
	}
	mappings = nil
	check(localCount)
	tunnelNat.stateLock.Lock()
	localMappingCount := len(tunnelNat.localMappings)
	tunnelNat.stateLock.Unlock()
	flowCount, returnCount, _ := memoryBoundTunnelNatCounts(tunnelNat)
	held := tunnelNat.held.Load()
	if localMappingCount != 0 || flowCount != 0 || returnCount != 0 || len(held.locals[0]) != 0 || len(held.locals[1]) != 0 {
		t.Fatalf("with every tun gone the nat holds %d mappings, %d flows, %d return entries and %d+%d held locals",
			localMappingCount, flowCount, returnCount, len(held.locals[0]), len(held.locals[1]))
	}
}

// A packet from a source no tun mapped: an IPv4 or IPv6 datagram from the
// given host, or a packet of neither family.
func memoryBoundTunnelNatUnheld(family int, host int, port int) []byte {
	_, remote, _ := tunnelNatPortsTestAddrs(false)
	switch family {
	case 0:
		return memoryBoundTunnelNatUdp(netip.AddrFrom4([4]byte{198, 51, 100, byte(host)}), port, remote)
	case 1:
		_, remote6, _ := tunnelNatPortsTestAddrs(true)
		source := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0xbb, 0xbb, 0, 0, 0, 0, 0, 0, byte(port >> 8), byte(port), byte(host >> 8), byte(host)})
		return memoryBoundTunnelNatUdp(source, port, remote6)
	default:
		return tunnelNatDropTestOther()
	}
}

// Ten minutes of drops from about 38,000 distinct sources no tun mapped, 64 a
// second over the three families. Every drop is counted, under its family,
// in the nat's fixed counters, and the nat logs at most one line a family an
// interval: no state follows the sources or the drop count.
func TestMemoryBoundTunnelNatUnheldDropsKeepFixedState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &tunnelNatDropTestLogger{}
		settings := DefaultTunnelNatSettings()
		settings.Log = log
		tunnelNat := NewTunnelNatWithSettings(settings)
		local, _, _ := tunnelNatPortsTestAddrs(false)
		if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
			t.Fatal(err)
		}
		const duration = 10 * time.Minute
		const dropsPerSecond = 64
		var want [3]uint64
		for second := range int(duration / time.Second) {
			for j := range dropsPerSecond {
				family := j % 3
				if tunnelNat.Egress(memoryBoundTunnelNatUnheld(family, 1+j, 1024+second)) {
					t.Fatalf("second %d: a packet from an unmapped source left", second)
				}
				want[family] += 1
			}
			time.Sleep(time.Second)
		}
		var got [3]uint64
		got[0], got[1], got[2] = tunnelNat.UnheldSourceDropCounts()
		if got != want {
			t.Fatalf("drop counts %v, want %v", got, want)
		}
		lineCount := len(log.unheldLines())
		intervalCount := int(duration / settings.UnheldSourceDropLogInterval)
		if lineCount < 3 || 3*(1+intervalCount) < lineCount {
			t.Fatalf("%d lines for %v of drops, want 3 to %d (a line a family an interval)", lineCount, duration, 3*(1+intervalCount))
		}
	})

	// between lines, a drop allocates nothing, whichever source sent it
	settings := DefaultTunnelNatSettings()
	settings.Log = NewNoopLogger()
	settings.UnheldSourceDropLogInterval = time.Hour
	tunnelNat := NewTunnelNatWithSettings(settings)
	packets := [][]byte{}
	for host := range 96 {
		packets = append(packets, memoryBoundTunnelNatUnheld(host%3, 1+host, 2000+host))
	}
	// the first drop of each family logs
	for family := range 3 {
		tunnelNat.Egress(packets[family])
	}
	i := 0
	if allocations := testing.AllocsPerRun(1000, func() {
		tunnelNat.Egress(packets[i%len(packets)])
		i += 1
	}); allocations != 0 {
		t.Fatalf("a drop from an unmapped source allocated %v objects", allocations)
	}
}

// The multi client's side of the same drops: each is counted in the packet
// stats by family (countTunnelNatUnheldDrops) and allocates nothing, so a tun
// that skipped its Map costs counters, not memory.
func TestMemoryBoundMultiClientTunnelNatDropCountersKeepFixedState(t *testing.T) {
	tunnelNatSettings := DefaultTunnelNatSettings()
	tunnelNatSettings.Log = NewNoopLogger()
	tunnelNatSettings.UnheldSourceDropLogInterval = time.Hour
	settings := DefaultMultiClientSettings()
	settings.TunnelNat = NewTunnelNatWithSettings(tunnelNatSettings)
	parent := &RemoteUserNatMultiClient{
		settings:            settings,
		log:                 NewNoopLogger(),
		packetStatsCounters: &packetStatsCounters{},
	}
	source := SourceId(NewId())
	packets := [][]byte{}
	for host := range 96 {
		packets = append(packets, memoryBoundTunnelNatUnheld(host%3, 1+host, 3000+host))
	}
	var want [3]int64
	for family := range 3 {
		parent.tunnelNatEgress(source, protocol.ProvideMode_Network, packets[family])
		want[family] += 1
	}
	const runCount = 10000
	i := 0
	if allocations := testing.AllocsPerRun(runCount, func() {
		if parent.tunnelNatEgress(source, protocol.ProvideMode_Network, packets[i%len(packets)]) {
			panic("a packet from an unmapped source left")
		}
		i += 1
	}); allocations != 0 {
		t.Fatalf("a counted drop allocated %v objects", allocations)
	}
	// AllocsPerRun runs once more than it measures
	for j := range i {
		want[j%len(packets)%3] += 1
	}
	if got := tunnelNatDropTestStatsCounts(parent.packetStatsCounters.snapshot()); got != want {
		t.Fatalf("packet stats drop counts %v, want %v", got, want)
	}
}

// One flow meets 10,000 distinct sources, in three ways: all unresolved at
// once, one at a time settling, and eight unresolved at a time settling in
// turn. A flow records at most affinitySourceMaxCount sources and refuses an
// offer past that; a settled source frees its slot, so churn reuses the slots
// rather than growing the spill.
func TestMemoryBoundMultiClientAffinitySourcesPerFlow(t *testing.T) {
	const sourceCount = 10000
	newKey := func() multiClientAffinitySourceKey {
		return multiClientAffinitySourceKey{source: NewId(), destination: NewId()}
	}
	spill := func(update *multiClientChannelUpdate) (int, int) {
		return len(update.affinitySources.spill), cap(update.affinitySources.spill)
	}
	settle := func(update *multiClientChannelUpdate, registration uint64) {
		group := &parsedPacketGroup{
			affinitySourceRegistration: registration,
			affinitySourceState:        affinitySourceReturned,
			collapseAdmission:          tcpCollapseAdmission{update: update},
		}
		update.stateLock.Lock()
		defer update.stateLock.Unlock()
		group.settleAffinitySourceWithLock()
	}
	enroll := func(update *multiClientChannelUpdate, key multiClientAffinitySourceKey) uint64 {
		update.stateLock.Lock()
		defer update.stateLock.Unlock()
		return update.affinitySources.enrollWithLock(key)
	}

	// every source unresolved at once
	unresolved := &multiClientChannelUpdate{}
	enrolledCount := 0
	for range sourceCount {
		if enroll(unresolved, newKey()) != 0 {
			enrolledCount += 1
		}
	}
	spillLen, spillCap := spill(unresolved)
	if enrolledCount != affinitySourceMaxCount || affinitySourceMaxCount-1 < spillLen || affinitySourceMaxCount-1 < spillCap {
		t.Fatalf("%d sources enrolled, spill %d of capacity %d, want %d enrolled and at most %d spilled", enrolledCount, spillLen, spillCap, affinitySourceMaxCount, affinitySourceMaxCount-1)
	}

	// one at a time: the inline slot serves every source
	sequential := &multiClientChannelUpdate{}
	for i := range sourceCount {
		registration := enroll(sequential, newKey())
		if registration == 0 {
			t.Fatalf("source %d was refused by a flow with no unresolved source", i)
		}
		settle(sequential, registration)
	}
	if spillLen, spillCap := spill(sequential); spillLen != 0 || spillCap != 0 {
		t.Fatalf("one source at a time spilled %d of capacity %d", spillLen, spillCap)
	}

	// eight at a time
	const concurrentCount = 8
	windowed := &multiClientChannelUpdate{}
	registrations := []uint64{}
	for i := range sourceCount {
		registration := enroll(windowed, newKey())
		if registration == 0 {
			t.Fatalf("source %d was refused with %d unresolved", i, len(registrations))
		}
		registrations = append(registrations, registration)
		if concurrentCount <= len(registrations) {
			settle(windowed, registrations[0])
			registrations = registrations[1:]
		}
		if spillLen, _ := spill(windowed); concurrentCount-1 < spillLen {
			t.Fatalf("source %d: %d spilled with at most %d unresolved", i, spillLen, concurrentCount)
		}
	}
}

// 10,000 quarantine episodes of one channel, the reason changing within each,
// with flap damping off and on. An episode is the channel's fixed fields, so
// a set and a lift allocate nothing, and the bench an episode earns stays at
// its third step however many came before.
func TestMemoryBoundQuarantineEpisodesKeepFixedChannelState(t *testing.T) {
	for _, dampening := range []bool{false, true} {
		client := stallTestChannel()
		reliabilitySettings := ReliabilitySettingsFrom(client.settings)
		reliabilitySettings.QuarantineDampening = dampening
		// as the parent wires it: one published settings value
		client.reliabilitySettingsFunc = func() *ReliabilitySettings {
			return reliabilitySettings
		}
		reasons := []blackholeReason{blackholeNoReceiveAck, blackholeNoReceiveSyn, blackholeNoSendAck}
		i := 0
		episode := func() {
			client.setQuarantined(reasons[i%len(reasons)])
			client.setQuarantined(reasons[(i+1)%len(reasons)])
			client.clearQuarantine()
			i += 1
		}
		if allocations := testing.AllocsPerRun(10000, episode); allocations != 0 {
			t.Fatalf("dampening %t: a quarantine episode allocated %v objects", dampening, allocations)
		}
		if client.isQuarantined() {
			t.Fatalf("dampening %t: a lifted channel is still quarantined", dampening)
		}
		base := time.Minute
		if bench := benchDuration(client.quarantineReconvictionCount(), base, dampening); 4*base < bench {
			t.Fatalf("dampening %t: after %d episodes the bench is %v, over its third step", dampening, i, bench)
		}
	}
}

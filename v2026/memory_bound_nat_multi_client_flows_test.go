// Memory bound of the remote multi client's flow table (ip_remote_multi_client.go
// sendUpdate, detachIdleFlows) behind the device's tunnel nat. The tunnel nat
// holds at most TunnelNatSettings.MaxFlowCount flows (4,096 on the iOS
// extension), evicting the cheapest when full and ending an answered DNS
// query after 30 s. Every flow it drops left its multi client generation in
// flowUpdates and the path, client and affinity indexes until the shared
// reaper found it idle, five minutes for UDP and ten for TCP: nothing counted
// the table, so it followed the rate of new flows times the idle timeout, not
// a setting. MultiClientSettings.MaxFlowCount, lowered to the tunnel nat's cap,
// now bounds it (ip_remote_multi_client_flow_table_cap.go).
package connect

import (
	"net"
	"net/netip"
	"runtime"
	"testing"
	"testing/synctest"
	"unsafe"
)

// Rounds of 4 and 16 times the tunnel nat's cap of new UDP flows from one tun,
// sent within seconds through a real multi client. The tunnel nat stays at its
// cap; the multi client must too, since a flow the device can no longer send
// on has nothing left to carry.
func TestMemoryBoundMultiClientFlowTableFollowsTheTunnelNat(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 256
		nat := NewTunnelNatWithMaxFlowCount(maxFlowCount)
		harness, held := tunnelNatDropTestHarness(t, nat)
		local, _ := netip.AddrFromSlice(held.SourceIp)
		flowCount := func() int {
			harness.multiClient.stateLock.Lock()
			defer harness.multiClient.stateLock.Unlock()
			return len(harness.multiClient.flowUpdates)
		}
		natFlowCount := func() int {
			nat.ports.stateLock.Lock()
			defer nat.ports.stateLock.Unlock()
			return len(nat.ports.flows)
		}
		// the test exits record every packet; the multi client's share is
		// measured without them. The heap also holds the send queues of the
		// burst's first packets, whose acknowledgements wait on timers that
		// synctest time does not reach, up to the transfer's budget.
		heapByteCount := func() uint64 {
			for _, exit := range harness.generator.exits {
				exit.mutex.Lock()
				exit.packets = nil
				exit.mutex.Unlock()
			}
			runtime.GC()
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			return stats.HeapAlloc
		}
		baseFlowCount := flowCount()
		baseHeapByteCount := heapByteCount()
		port := 20000
		for _, scale := range []int{4, 16} {
			for range scale * maxFlowCount {
				packet := ipOosUdpPacket(&IpPath{
					Version:         4,
					Protocol:        IpProtocolUdp,
					SourceIp:        net.IP(local.Unmap().AsSlice()),
					SourcePort:      port,
					DestinationIp:   held.DestinationIp,
					DestinationPort: 9000,
				}, []byte("ping"))
				port += 1
				if !harness.send(packet) {
					t.Fatalf("flow %d was not sent", port)
				}
			}
			natFlowCount := natFlowCount()
			multiClientFlowCount := flowCount() - baseFlowCount
			grownByteCount := int64(heapByteCount()) - int64(baseHeapByteCount)
			t.Logf("x%d: the tunnel nat holds %d flows, the multi client %d (heap +%d bytes; a generation is %d bytes before its indexes)",
				scale, natFlowCount, multiClientFlowCount, grownByteCount, unsafe.Sizeof(multiClientChannelUpdate{}))
			if maxFlowCount < natFlowCount {
				t.Fatalf("x%d: the tunnel nat holds %d flows, over its cap %d", scale, natFlowCount, maxFlowCount)
			}
			if maxFlowCount < multiClientFlowCount {
				t.Fatalf("x%d: the multi client holds %d flows for a tunnel nat capped at %d", scale, multiClientFlowCount, maxFlowCount)
			}
		}
	})
}

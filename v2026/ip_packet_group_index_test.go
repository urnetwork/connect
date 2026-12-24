package connect

import (
	"fmt"
	mathrand "math/rand/v2"
	"slices"
	"testing"
)

// The packets of flowCount new udp flows of ip version, one each.
func packetGroupIndexTestPackets(version int, flowCount int) [][]byte {
	packets := make([][]byte, flowCount)
	for i := range packets {
		path := *udpTestPath(version)
		path.SourcePort = 20000 + i
		packets[i] = ipOosUdpPacket(&path, []byte{byte(i)})
	}
	return packets
}

// A burst of new flows, one packet each, built a map of the batch's flows
// that was garbage once they were grouped: 240 bytes a flow, more than any
// group's own state. The grouping must allocate what its groups keep alone:
// each group, its path with its addresses, its packet and its payload, and the
// list of groups, which doubles as it grows.
func TestGroupingNewFlowsAllocatesTheirGroupsAlone(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const flowCount = 64
	const groupObjectCount = 5
	// a list grown one group at a time to 64: 1, 2, 4, ..., 64
	const listObjectCount = 7
	for _, version := range []int{4, 6} {
		packets := packetGroupIndexTestPackets(version, flowCount)
		allocs := testing.AllocsPerRun(100, func() {
			if groups, rejected := groupIpPackets(packets); len(groups) != flowCount || len(rejected) != 0 {
				panic(fmt.Sprintf("%d groups and %d rejected", len(groups), len(rejected)))
			}
		})
		if want := float64(flowCount*groupObjectCount + listObjectCount); want < allocs {
			t.Errorf("v%d: grouping %d new flows allocated %g objects, want at most %g", version, flowCount, allocs, want)
		}
	}
}

// The grouping of batches of every size and mix of flows, with the bounds
// that split a flow into several groups, against the map of groups by flow
// key it was written with (batchResultLegacyGrouping): the same groups of the
// same packets in the same order, and each input's position with its group.
func TestGroupingMatchesAMapOfTheBatchsFlows(t *testing.T) {
	random := mathrand.New(mathrand.NewPCG(1, 2))
	for range 400 {
		packetCount := 1 + random.IntN(300)
		flowCount := 1 + random.IntN(packetCount)
		packets := make([][]byte, packetCount)
		for i := range packets {
			path := *udpTestPath([]int{4, 6}[random.IntN(2)])
			path.SourcePort = 1000 + random.IntN(flowCount)
			packets[i] = ipOosUdpPacket(&path, make([]byte, random.IntN(1200)))
			if random.IntN(50) == 0 {
				// no ip packet
				packets[i] = []byte{0x01}
			}
		}
		wantGroups, wantRejected := batchResultLegacyGrouping(packets)
		packetIndexes := map[*ipPacketGroup][]int{}
		groups, rejected := groupIpPacketsBoundedIndexed(packets, 64, 96*1024, packetIndexes)
		same := func(a []byte, b []byte) bool { return &a[0] == &b[0] }
		if len(groups) != len(wantGroups) || !slices.EqualFunc(rejected, wantRejected, same) {
			t.Fatalf("%d packets of %d flows: %d groups and %d rejected, want %d and %d",
				packetCount, flowCount, len(groups), len(rejected), len(wantGroups), len(wantRejected))
		}
		for i, group := range groups {
			want := wantGroups[i]
			if !slices.EqualFunc(group.packets, want.packets, same) || group.byteCount != want.byteCount ||
				len(group.ipPaths) != len(group.packets) || len(group.payloads) != len(group.packets) {
				t.Fatalf("%d packets of %d flows: group %d holds %d packets of %d bytes, want %d of %d",
					packetCount, flowCount, i, len(group.packets), group.byteCount, len(want.packets), want.byteCount)
			}
			if len(packetIndexes[group]) != len(group.packets) {
				t.Fatalf("group %d has %d positions for %d packets", i, len(packetIndexes[group]), len(group.packets))
			}
			for j, packetIndex := range packetIndexes[group] {
				if !same(packets[packetIndex], group.packets[j]) {
					t.Fatalf("group %d: packet %d is not the input's %d", i, j, packetIndex)
				}
			}
		}
	}
}

// Batches of 64 packets, of one flow and of a flow each.
func BenchmarkGroupIpPackets(b *testing.B) {
	oneFlow := make([][]byte, 64)
	for i := range oneFlow {
		oneFlow[i] = ipOosUdpPacket(udpTestPath(4), []byte{byte(i)})
	}
	for _, batch := range []struct {
		name    string
		packets [][]byte
	}{
		{name: "OnePacket", packets: oneFlow[:1]},
		{name: "OneFlow", packets: oneFlow},
		{name: "NewFlows", packets: packetGroupIndexTestPackets(4, 64)},
	} {
		b.Run(batch.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				groupIpPackets(batch.packets)
			}
		})
	}
}

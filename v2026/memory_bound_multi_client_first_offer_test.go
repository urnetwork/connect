package connect

// Memory bound of a new flow's first offer to the remote multi client while
// its windows have no provider, the state of a device's packet tunnel between
// its start and its first providers, when the OS hands it the phone's queued
// flows at once (sdk memory_bound_ios_flow_path_test.go). The first offer of
// each flow opens its generation (sendUpdate), which joins the flow's
// affinity groups, and is refused; the app's stack retransmits it. The
// generation is held until a provider takes the flow or the reaper retires
// it, so what the offer leaves in it is retained a held flow, and what the
// offer builds and drops is a burst's garbage, which only the collector
// bounds.
//
// Each test builds a multi client from connect's defaults (destination
// affinity with hard affinity, the server name bridge and the cluster
// fallback, as the device's) with an empty generator, and offers each flow's
// SYN through the native entry the device's packet tunnel uses
// (SendNativePacketBatch), every flow to a destination address of its own on
// 443, with every allocation in the memory profile. Each reads the bytes of
// its own sites, a flow. Each runs in a process of its own
// (allocationsInFreshProcess): the profile is the process's, so in the suite's
// a multi client another test left running would allocate under the same
// sites in the window.

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The flows each measured burst offers.
const memoryBoundMultiClientFirstOfferFlowCount = 256

// A multi client from connect's defaults with no provider. The local route
// refuses its dials: no flow here routes locally.
func newMemoryBoundMultiClientFirstOfferClient(t *testing.T) *RemoteUserNatMultiClient {
	t.Helper()
	return newMemoryBoundMultiClientFirstOfferClientWithSettings(t, DefaultMultiClientSettings())
}

func newMemoryBoundMultiClientFirstOfferClientWithSettings(t *testing.T, settings *MultiClientSettings) *RemoteUserNatMultiClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings.LocalDialContextSettings, _ = testRefusingLocalDialContextSettings()
	multiClient := NewRemoteUserNatMultiClient(
		ctx,
		&testingEmptyMultiClientGenerator{},
		func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {},
		protocol.ProvideMode_Network,
		settings,
	)
	t.Cleanup(func() {
		cancel()
		join, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := multiClient.CloseAndWait(join); err != nil {
			t.Errorf("join the multi client: %v", err)
		}
	})
	return multiClient
}

// The SYNs of flowCount new flows of ip version, each from its own source
// port from sourcePortBase, each to its own documentation address from
// addressIndex (192.0.2.0/24, 198.51.100.0/24 and 203.0.113.0/24, 254 each,
// or 2001:db8::/32), as pooled messages the offer takes.
func memoryBoundMultiClientFirstOfferSyns(version int, flowCount int, sourcePortBase int, addressIndex int) [][]byte {
	packets := make([][]byte, 0, flowCount)
	for i := range flowCount {
		path := &IpPath{
			Version:         version,
			Protocol:        IpProtocolTcp,
			SourcePort:      sourcePortBase + i,
			DestinationPort: 443,
			SequenceNumber:  uint32(100000 + i),
			Syn:             true,
		}
		index := addressIndex + i
		switch version {
		case 4:
			path.SourceIp = net.IPv4(10, 1, 0, 2).To4()
			prefix := [][3]byte{{192, 0, 2}, {198, 51, 100}, {203, 0, 113}}[(index/254)%3]
			path.DestinationIp = net.IPv4(prefix[0], prefix[1], prefix[2], byte(1+index%254)).To4()
		default:
			path.SourceIp = net.ParseIP("fd00:1::2")
			path.DestinationIp = net.ParseIP("2001:db8::")
			path.DestinationIp[13] = byte(index / 254)
			path.DestinationIp[15] = byte(1 + index%254)
		}
		packet := reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber, 0, nil)
		packets = append(packets, MessagePoolCopy(packet))
	}
	return packets
}

// Offers the SYNs at once, as the device's native ingress does, with every
// allocation in the memory profile; returns each site's growth over the
// offer. Every SYN must be refused: no exit is on offer.
func memoryBoundMultiClientFirstOfferProfile(
	t *testing.T,
	multiClient *RemoteUserNatMultiClient,
	packets [][]byte,
	classify memoryBoundIosDnsPathClassifier,
) map[string]memoryBoundIosDnsPathSite {
	t.Helper()
	sites := map[string]memoryBoundIosDnsPathSite{}
	withMemoryBoundIosDnsPathProfile(func() {
		before := readMemoryBoundIosDnsPathProfile(classify)
		accepted := multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network, packets, 0)
		after := readMemoryBoundIosDnsPathProfile(classify)
		if accepted != 0 {
			t.Fatalf("the multi client took %d of %d SYNs with no exit on offer", accepted, len(packets))
		}
		for _, site := range memoryBoundIosDnsPathSitesSince(after, before, false) {
			sites[site.site] = site
		}
	})
	return sites
}

// The innermost function of an allocation's stack outside the runtime: the
// function whose own statement allocated, an inlined one included.
func memoryBoundMultiClientFirstOfferLeafOf(frames []runtime.Frame) string {
	for _, frame := range frames {
		if strings.HasPrefix(frame.Function, "runtime.") || strings.HasPrefix(frame.Function, "internal/") {
			continue
		}
		return strings.TrimPrefix(frame.Function, "github.com/urnetwork/connect/v2026.")
	}
	return "other"
}

// A key's bytes in its allocation class: 48 for an Ip4Path, 80 for an Ip6Path.
func memoryBoundMultiClientFirstOfferKeyByteCount(version int) int64 {
	size := unsafe.Sizeof(Ip4Path{})
	if version == 6 {
		size = unsafe.Sizeof(Ip6Path{})
	}
	return int64((size + 15) / 16 * 16)
}

// A held flow's generation records the groups it joined. It recorded them in
// two maps, one a version, whose first entry allocates a table of eight slots
// (576 bytes for Ip4Path keys, beside two 48-byte map headers), for the one
// group a new flow joins. Its offer must allocate nothing in sendUpdate's own
// statements, and its group list one key a group: one key a flow here, each
// flow to a destination of its own on 443 (a destination group).
func TestMemoryBoundMultiClientFirstOfferGenerationListsItsGroups(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, version := range []int{4, 6} {
		multiClient := newMemoryBoundMultiClientFirstOfferClient(t)
		// the first flows build what any flow needs once
		if accepted := multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network,
			memoryBoundMultiClientFirstOfferSyns(version, 8, 60000, 600), 0); accepted != 0 {
			t.Fatalf("v%d: the multi client took %d warm-up SYNs with no exit on offer", version, accepted)
		}
		packets := memoryBoundMultiClientFirstOfferSyns(version, memoryBoundMultiClientFirstOfferFlowCount, 20000, 0)
		sites := memoryBoundMultiClientFirstOfferProfile(t, multiClient, packets, memoryBoundMultiClientFirstOfferLeafOf)

		sendUpdateByteCount := int64(0)
		groupListByteCount := int64(0)
		for name, site := range sites {
			switch {
			case strings.HasSuffix(name, "(*RemoteUserNatMultiClient).sendUpdate"):
				sendUpdateByteCount += site.allocByteCount
			case strings.Contains(name, "(*affinityGroupSet[") && strings.HasSuffix(name, "]).add"):
				groupListByteCount += site.allocByteCount
			}
		}
		flowCount := int64(memoryBoundMultiClientFirstOfferFlowCount)
		keyByteCount := memoryBoundMultiClientFirstOfferKeyByteCount(version)
		t.Logf("[memory-bound-multi-client] v%d first offer of %d new flows: sendUpdate's own %d bytes (%d a flow), group lists %d bytes (%d a flow, bound %d)",
			version, flowCount, sendUpdateByteCount, sendUpdateByteCount/flowCount, groupListByteCount, groupListByteCount/flowCount, keyByteCount)
		if sendUpdateByteCount != 0 {
			t.Errorf("v%d: the first offers of %d new flows allocated %d bytes in sendUpdate's own statements (%d a flow): a generation's groups recorded in a map",
				version, flowCount, sendUpdateByteCount, sendUpdateByteCount/flowCount)
		}
		if keyByteCount*flowCount < groupListByteCount {
			t.Errorf("v%d: the generations of %d new flows listed their groups in %d bytes (%d a flow), past one %d-byte key a flow",
				version, flowCount, groupListByteCount, groupListByteCount/flowCount, keyByteCount)
		}
	}
}

// The affinity groups a new flow joins and the destination groups it may
// adopt an exit from (affinityIpPathsWithLock, affinityFallbackIpPathsWithLock,
// destinationAffinityIpPathWithLock) were built as IpPath pointers and slices
// of them for every new flow, 160 bytes a path, and dropped once the flow's
// keys were made of them. Their builders must allocate nothing on a first
// offer: the paths are values in arrays of the sender's stack.
func TestMemoryBoundMultiClientFirstOfferBuildsItsAffinityKeysOnTheStack(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, version := range []int{4, 6} {
		checkMemoryBoundMultiClientFirstOfferAffinityKeys(t, version, newMemoryBoundMultiClientFirstOfferClient(t), func([][]byte) {})
	}
}

// A new flow to an address that is used together with others joins their
// group, whose key has the address of one of them (clusterAffinityRepresentative).
// Each such flow made a slice of that address, 4 or 16 bytes, for each of the
// two builders. Those addresses are values like the rest of the keys.
func TestMemoryBoundMultiClientFirstOfferBuildsAClustersAffinityKeysOnTheStack(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, version := range []int{4, 6} {
		settings := DefaultMultiClientSettings()
		// the association publishes nothing itself during the test
		settings.IpAssocSettings.ClusterEpoch = time.Hour
		multiClient := newMemoryBoundMultiClientFirstOfferClientWithSettings(t, settings)
		checkMemoryBoundMultiClientFirstOfferAffinityKeys(t, version, multiClient, func(packets [][]byte) {
			paths := []*IpPath{}
			members := []netip.Addr{}
			for _, packet := range packets {
				path, err := ParseIpPath(packet)
				if err != nil {
					t.Fatal(err)
				}
				addr, ok := ipAssocAddr(path.DestinationIp)
				if !ok {
					t.Fatalf("no address in %s", path.DestinationIp)
				}
				paths = append(paths, path)
				members = append(members, addr)
			}
			clusters := &ipAssocClusters{version: 1, members: map[netip.Addr][]netip.Addr{}}
			for _, member := range members {
				clusters.members[member] = members
			}
			multiClient.ipAssoc.clusters.Store(clusters)
			representative, _ := clusterAffinityRepresentative(members)
			group := multiClient.affinityIpPathsWithLock(paths[len(paths)-1])
			if len(group) != 1 || !group[0].DestinationIp.Equal(representative.AsSlice()) {
				t.Fatalf("v%d: a flow to one of %d addresses used together joins %v, want the group of %s", version, len(members), group, representative)
			}
		})
	}
}

// Offers new flows of ip version, once prepare has seen their packets, and
// checks that the builders of their affinity keys allocate nothing.
func checkMemoryBoundMultiClientFirstOfferAffinityKeys(
	t *testing.T,
	version int,
	multiClient *RemoteUserNatMultiClient,
	prepare func(packets [][]byte),
) {
	t.Helper()
	builders := []string{
		"(*RemoteUserNatMultiClient).affinityIpPathsWithLock",
		"(*RemoteUserNatMultiClient).appendAffinityIpPathsWithLock",
		"(*RemoteUserNatMultiClient).affinityFallbackIpPathsWithLock",
		"(*RemoteUserNatMultiClient).appendAffinityFallbackIpPathsWithLock",
		"(*RemoteUserNatMultiClient).destinationAffinityIpPathWithLock",
		"affinityIpPathPointers",
	}
	classify := func(frames []runtime.Frame) string {
		for _, frame := range frames {
			for _, builder := range builders {
				if strings.HasSuffix(frame.Function, "connect."+builder) {
					return builder
				}
			}
		}
		return "other"
	}
	if accepted := multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network,
		memoryBoundMultiClientFirstOfferSyns(version, 8, 60000, 600), 0); accepted != 0 {
		t.Fatalf("v%d: the multi client took %d warm-up SYNs with no exit on offer", version, accepted)
	}
	packets := memoryBoundMultiClientFirstOfferSyns(version, memoryBoundMultiClientFirstOfferFlowCount, 20000, 0)
	prepare(packets)
	sites := memoryBoundMultiClientFirstOfferProfile(t, multiClient, packets, classify)

	flowCount := int64(memoryBoundMultiClientFirstOfferFlowCount)
	byteCount := int64(0)
	perBuilder := []string{}
	for _, builder := range builders {
		if site, ok := sites[builder]; ok && site.allocByteCount != 0 {
			byteCount += site.allocByteCount
			perBuilder = append(perBuilder, fmt.Sprintf("%s %d", builder, site.allocByteCount/flowCount))
		}
	}
	t.Logf("[memory-bound-multi-client] v%d first offer of %d new flows: the affinity key builders allocated %d bytes (%d a flow) %v",
		version, flowCount, byteCount, byteCount/flowCount, perBuilder)
	if byteCount != 0 {
		t.Errorf("v%d: the first offers of %d new flows allocated %d bytes building their affinity keys (%d a flow: %s)",
			version, flowCount, byteCount, byteCount/flowCount, strings.Join(perBuilder, ", "))
	}
}

// An affinity group had a map, whose first entry allocates a table of eight
// slots (640 bytes for Ip4Path keys), and a join log with its first array: four
// objects for a new destination's first flow. A new group must be one object,
// its entry in it, and the next flow to the destination must not pay for the
// map instead: one object, the list grown by one. Each flow here has a
// destination of its own on 443, so it joins one group; what the index itself
// grows by is a few objects for the whole burst.
func TestMemoryBoundMultiClientFirstOfferAffinityGroupIsOneObject(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, version := range []int{4, 6} {
		join := fmt.Sprintf("connect.(*RemoteUserNatMultiClient).joinAffinityIp%dWithLock", version)
		classify := func(frames []runtime.Frame) string {
			for _, frame := range frames {
				if strings.HasSuffix(frame.Function, join) {
					return "join"
				}
			}
			return "other"
		}
		multiClient := newMemoryBoundMultiClientFirstOfferClient(t)
		// a flow joins its own destination's group in both bursts: the ip
		// association may cluster the first burst's destinations before the
		// second, whose flows would then share the cluster's group
		override := ReliabilitySettingsFrom(multiClient.settings)
		override.ClusterAffinityFallback = false
		multiClient.SetReliabilitySettings(override)
		if accepted := multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network,
			memoryBoundMultiClientFirstOfferSyns(version, 8, 60000, 600), 0); accepted != 0 {
			t.Fatalf("v%d: the multi client took %d warm-up SYNs with no exit on offer", version, accepted)
		}
		for i, destinations := range []string{"new", "known"} {
			packets := memoryBoundMultiClientFirstOfferSyns(version, memoryBoundMultiClientFirstOfferFlowCount, 20000+1000*i, 0)
			site := memoryBoundMultiClientFirstOfferProfile(t, multiClient, packets, classify)["join"]

			flowCount := int64(memoryBoundMultiClientFirstOfferFlowCount)
			t.Logf("[memory-bound-multi-client] v%d first offer of %d flows to %s destinations: joining their groups allocated %d bytes in %d objects (%d a flow), %d in use",
				version, flowCount, destinations, site.allocByteCount, site.allocObjectCount, site.allocByteCount/flowCount, site.inUseByteCount)
			if site.allocObjectCount < flowCount {
				t.Fatalf("v%d: the profile has %d objects of the joins of %d flows, so it did not see them", version, site.allocObjectCount, flowCount)
			}
			if 2*flowCount <= site.allocObjectCount {
				t.Errorf("v%d: the first offers of %d flows, each to a %s destination of its own, allocated %d objects (%d bytes a flow) joining their groups, want one a flow",
					version, flowCount, destinations, site.allocObjectCount, site.allocByteCount/flowCount)
			}
		}
	}
}

// Each generation made its own context, a child of the multi client's
// (context.WithCancel in newMultiClientChannelUpdate), whose allocations and
// entry in the parent's children it kept for its life, though a held flow's
// generation has no race, discovery or probe to use it. A first offer with no
// exit on offer must make no context.
func TestMemoryBoundMultiClientFirstOfferGenerationMakesNoContext(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	classify := func(frames []runtime.Frame) string {
		inContext, inGeneration := false, false
		for _, frame := range frames {
			if strings.HasPrefix(frame.Function, "context.") {
				inContext = true
			}
			if strings.HasSuffix(frame.Function, "connect.newMultiClientChannelUpdate") {
				inGeneration = true
			}
		}
		if inContext && inGeneration {
			return "generation context"
		}
		return "other"
	}
	for _, version := range []int{4, 6} {
		multiClient := newMemoryBoundMultiClientFirstOfferClient(t)
		if accepted := multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network,
			memoryBoundMultiClientFirstOfferSyns(version, 8, 60000, 600), 0); accepted != 0 {
			t.Fatalf("v%d: the multi client took %d warm-up SYNs with no exit on offer", version, accepted)
		}
		packets := memoryBoundMultiClientFirstOfferSyns(version, memoryBoundMultiClientFirstOfferFlowCount, 20000, 0)
		sites := memoryBoundMultiClientFirstOfferProfile(t, multiClient, packets, classify)

		flowCount := int64(memoryBoundMultiClientFirstOfferFlowCount)
		site := sites["generation context"]
		t.Logf("[memory-bound-multi-client] v%d first offer of %d new flows: the generations' contexts allocated %d bytes in %d objects (%d a flow), %d in use",
			version, flowCount, site.allocByteCount, site.allocObjectCount, site.allocByteCount/flowCount, site.inUseByteCount)
		if site.allocByteCount != 0 {
			t.Errorf("v%d: the first offers of %d new flows made contexts for their generations: %d bytes in %d objects (%d a flow), %d still in use",
				version, flowCount, site.allocByteCount, site.allocObjectCount, site.allocByteCount/flowCount, site.inUseByteCount)
		}
	}
}

// A new flow's first packet had its path four times, 160 bytes each: the
// packet group's canonical path and its packet's own, the send's copy of that
// one and the generation's of the first. The one path the group owns must
// serve all four, and alias no packet: the generation holds it for the flow's
// life, long after the packet's buffer is another packet's.
func TestMultiClientFirstOfferHoldsOnePathAFlow(t *testing.T) {
	for _, version := range []int{4, 6} {
		multiClient := newMemoryBoundMultiClientFirstOfferClient(t)
		pooled := memoryBoundMultiClientFirstOfferSyns(version, 1, 20000, 0)[0]
		packet := append([]byte(nil), pooled...)
		MessagePoolReturn(pooled)
		want, err := ParseIpPath(packet)
		if err != nil {
			t.Fatal(err)
		}
		var generationPath, groupPath, packetPath *IpPath
		multiClient.beforePacketGroupGateForTest = func(update *multiClientChannelUpdate, _ *multiClientChannel, group *parsedPacketGroup) {
			generationPath, groupPath, packetPath = update.ipPath, group.ipPath, group.packets[0].ipPath
		}
		multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network, [][]byte{packet}, 0)
		if generationPath == nil {
			t.Fatalf("v%d: the SYN reached no generation", version)
		}
		if generationPath != groupPath || packetPath != groupPath {
			t.Errorf("v%d: the generation's path %p, the group's %p and the packet's %p are copies", version, generationPath, groupPath, packetPath)
		}
		clear(packet)
		if !generationPath.SourceIp.Equal(want.SourceIp) || !generationPath.DestinationIp.Equal(want.DestinationIp) ||
			generationPath.SourcePort != want.SourcePort || generationPath.DestinationPort != want.DestinationPort {
			t.Errorf("v%d: the generation's path is %v once its packet's buffer is written again, want %v", version, generationPath, want)
		}
	}
}

// A group of several packets keeps a path a packet beside its canonical one,
// which its flow's generation holds: the native ingress clears the paths of
// the packets it drops from a group (sendNativePacketGroupWithResults), and
// the generation's must not be one of them.
func TestMultiClientFirstOfferOfAPacketRunKeepsTheGenerationsPathApart(t *testing.T) {
	for _, version := range []int{4, 6} {
		multiClient := newMemoryBoundMultiClientFirstOfferClient(t)
		syn := memoryBoundMultiClientFirstOfferSyns(version, 1, 20000, 0)[0]
		packets := [][]byte{syn, MessagePoolCopy(syn), MessagePoolCopy(syn)}
		var generationPath *IpPath
		var packetPaths []*IpPath
		multiClient.beforePacketGroupGateForTest = func(update *multiClientChannelUpdate, _ *multiClientChannel, group *parsedPacketGroup) {
			generationPath = update.ipPath
			for index := range group.packets {
				packetPaths = append(packetPaths, group.packets[index].ipPath)
			}
		}
		multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network, packets, 0)
		if generationPath == nil || len(packetPaths) != len(packets) {
			t.Fatalf("v%d: %d packets reached the generation %p, want %d in one group", version, len(packetPaths), generationPath, len(packets))
		}
		held := map[*IpPath]bool{generationPath: true}
		for index, path := range packetPaths {
			if held[path] {
				t.Errorf("v%d: packet %d shares its path", version, index)
			}
			held[path] = true
		}
	}
}

// The flow's generation is an object of over 512 bytes with pointers, which
// the runtime allocates with an 8-byte header, so its 896-byte class holds
// 888. Its eight times as time.Time are 24 bytes each: at 1016 bytes each
// generation took 1024.
func TestMultiClientGenerationFitsItsAllocationClass(t *testing.T) {
	const headerByteCount = 8
	const classByteCount = 896
	if byteCount := unsafe.Sizeof(multiClientChannelUpdate{}) + headerByteCount; classByteCount < byteCount {
		t.Fatalf("a generation takes %d bytes with its header, past its %d-byte class: the next class costs every flow 128 more", byteCount, classByteCount)
	}
}

// Every packet group sent is one parsedPacketGroup, which has no header at its
// size, so its 288-byte class holds 288. A pointer more, the held loser
// reset's, made it 296 and each send took 320.
func TestParsedPacketGroupFitsItsAllocationClass(t *testing.T) {
	const classByteCount = 288
	if byteCount := unsafe.Sizeof(parsedPacketGroup{}); classByteCount < byteCount {
		t.Fatalf("a parsed packet group takes %d bytes, past its %d-byte class: the next class costs every send 32 more", byteCount, classByteCount)
	}
}

// Ip4Path keys the flow and affinity tables, whose smallest table is eight
// slots: a padded key costs each new flow and destination its padding many
// times over.
func TestIp4PathHasNoPadding(t *testing.T) {
	path := Ip4Path{}
	want := unsafe.Sizeof(path.Protocol) + unsafe.Sizeof(path.SourceIp) + unsafe.Sizeof(path.SourcePort) +
		unsafe.Sizeof(path.DestinationIp) + unsafe.Sizeof(path.DestinationPort) + unsafe.Sizeof(path.ServerName)
	if byteCount := unsafe.Sizeof(path); byteCount != want {
		t.Fatalf("an Ip4Path is %d bytes for %d bytes of fields", byteCount, want)
	}
}

// The send's callback was handed to a function value, the test hook of
// sendClientPath, so the callback, the one it wraps and the variables it
// writes were on the heap for every packet group, 232 bytes. A first offer
// must allocate nothing in the statements of the functions that pass them.
func TestMemoryBoundMultiClientFirstOfferCallsBackFromTheStack(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, version := range []int{4, 6} {
		multiClient := newMemoryBoundMultiClientFirstOfferClient(t)
		if accepted := multiClient.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network,
			memoryBoundMultiClientFirstOfferSyns(version, 8, 60000, 600), 0); accepted != 0 {
			t.Fatalf("v%d: the multi client took %d warm-up SYNs with no exit on offer", version, accepted)
		}
		packets := memoryBoundMultiClientFirstOfferSyns(version, memoryBoundMultiClientFirstOfferFlowCount, 20000, 0)
		sites := memoryBoundMultiClientFirstOfferProfile(t, multiClient, packets, memoryBoundMultiClientFirstOfferLeafOf)

		flowCount := int64(memoryBoundMultiClientFirstOfferFlowCount)
		if _, ok := sites["newMultiClientChannelUpdate"]; !ok {
			t.Fatalf("v%d: the profile has no generation, so it did not see the offers: %v", version, sites)
		}
		for _, function := range []string{
			"(*RemoteUserNatMultiClient).sendParsedPacketGroupAttempt",
			"(*RemoteUserNatMultiClient).sendAffinityClientPath",
			"(*RemoteUserNatMultiClient).sendClientPath",
		} {
			if site := sites[function]; site.allocByteCount != 0 {
				t.Errorf("v%d: the first offers of %d new flows allocated %d bytes in %s (%d a flow)",
					version, flowCount, site.allocByteCount, function, site.allocByteCount/flowCount)
			}
		}
	}
}

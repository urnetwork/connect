package connect

// Memory bound of the multi client's ip association matrix (ip_assoc.go) on
// the iOS packet tunnel. The multi client builds an IpAssoc from
// MultiClientSettings.IpAssocSettings, which DefaultMultiClientSettings sets
// and the sdk's iOS policy leaves alone. Every egress packet's destination and
// every ingress packet's source is an entity: local apps choose them through
// the tun (blocked traffic included, the association is fed before the
// security decision), and a window provider chooses the ingress sources. The
// matrix keeps AssociationBlockCount blocks of AssociationBlockDuration, each
// up to MaxEntityCount entities and MaxAssociationCount pairs, every entity's
// base names, and a clustering workspace sized to all blocks at once. No
// ledger charges any of it; only host memory pressure (ShedMemory) drops it.

import (
	"context"
	"net"
	"net/netip"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// One round's measures, taken in its bubble and judged outside it.
type memoryBoundIosIpAssocRound struct {
	shape               string
	addressCount        int
	blockCount          int
	maxEntityCount      int
	maxAssociationCount int
	entityCount         int
	pairCount           int
	lastActiveCount     int
	baseNameCount       int
	scratchEntityCount  int
	scratchPairCapacity int
	clusterMemberCount  int
	knownByteCount      int64
	retained            memoryBoundIosRetained
}

func (self memoryBoundIosIpAssocRound) perEntityByteCount() int64 {
	return max(self.knownByteCount, self.retained.byteCount()) / int64(max(1, self.entityCount))
}

// A distinct documentation address for each index.
func memoryBoundIosIpAssocAddr(index int) netip.Addr {
	var ip [16]byte
	ip[0], ip[1], ip[2], ip[3] = 0x20, 0x01, 0x0d, 0xb8
	ip[12], ip[13], ip[14], ip[15] = byte(index>>24), byte(index>>16), byte(index>>8), byte(index)
	return netip.AddrFrom16(ip)
}

// One egress packet to the address, through the public entry point.
func memoryBoundIosIpAssocSend(ipAssoc *IpAssoc, index int) {
	ipAssoc.AddEgressPacket(&IpPath{
		Version:         6,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.ParseIP("2001:db8:ffff::1"),
		SourcePort:      49152,
		DestinationIp:   net.IP(memoryBoundIosIpAssocAddr(index).AsSlice()),
		DestinationPort: 443,
	})
}

// The bytes the matrix's own slots, slices and published clusters take:
// element sizes times lengths and capacities, without map overhead, so a
// floor of what the matrix retains.
func memoryBoundIosIpAssocKnownByteCount(ipAssoc *IpAssoc) int64 {
	addrSize := int64(unsafe.Sizeof(netip.Addr{}))
	timeSize := int64(unsafe.Sizeof(time.Time{}))
	sliceSize := int64(unsafe.Sizeof([]string{}))
	stringSize := int64(unsafe.Sizeof(""))
	pairSize := int64(unsafe.Sizeof(ipAssocAggPair{}))
	byteCount := int64(0)

	ipAssoc.stateLock.Lock()
	for _, block := range ipAssoc.blocks {
		byteCount += int64(len(block.indexes)) * (addrSize + 2)
		byteCount += int64(cap(block.addrs))*addrSize + int64(cap(block.counts))*4
		byteCount += int64(len(block.coCounts)) * 8
	}
	byteCount += int64(len(ipAssoc.lastActive)) * (addrSize + timeSize)
	for _, baseNames := range ipAssoc.baseNames {
		byteCount += addrSize + sliceSize + int64(cap(baseNames))*stringSize
	}
	ipAssoc.stateLock.Unlock()

	ipAssoc.scratchLock.Lock()
	scratch := &ipAssoc.scratch
	byteCount += int64(len(scratch.indexes)) * (addrSize + 4)
	byteCount += int64(cap(scratch.addrs))*addrSize + int64(cap(scratch.counts))*8
	byteCount += int64(cap(scratch.baseNames))*sliceSize + int64(cap(scratch.clustered))
	byteCount += int64(cap(scratch.pairs)+cap(scratch.nodePairs)) * pairSize
	byteCount += 4 * int64(cap(scratch.remap)+cap(scratch.newestCounts)+
		cap(scratch.nodeIds)+cap(scratch.nodeMemberInit)+cap(scratch.nodeMembers)+
		cap(scratch.memberFill)+cap(scratch.parent)+cap(scratch.compSizes)+
		cap(scratch.compIds)+cap(scratch.compInit)+cap(scratch.compNodes)+
		cap(scratch.degrees)+cap(scratch.adjInit)+cap(scratch.adjNodes))
	byteCount += int64(cap(scratch.newestChanged) + cap(scratch.compChanged) + cap(scratch.splitInCluster))
	byteCount += 8 * int64(cap(scratch.nodeCounts)+cap(scratch.adjPs)+cap(scratch.splitSums))
	ipAssoc.scratchLock.Unlock()

	clusterAddrs := map[*netip.Addr]bool{}
	for _, members := range ipAssoc.clusters.Load().members {
		byteCount += addrSize + sliceSize
		if 0 < len(members) && !clusterAddrs[&members[0]] {
			clusterAddrs[&members[0]] = true
			byteCount += int64(cap(members)) * addrSize
		}
	}
	return byteCount
}

// The settings are the multi client's default under the packet tunnel's
// process memory budget, as the iOS device builds them. Rounds of 128, 2048
// (MaxEntityCount) and 4096 distinct addresses in each of the
// AssociationBlockCount blocks, every block's addresses new. "burst" sends
// a block's addresses at once, so each pairs with the most partners and the
// pairs reach MaxAssociationCount; "cliques" sends them in groups of
// MaxPairPartnersPerActivity a little over PacketAssociationTime apart, so
// every group is a cluster and the published clusters are the largest. The
// entities must be exactly min(addresses, MaxEntityCount) a block, and what
// the matrix retains, and what its caps allow it to retain, must fit
// memoryBoundIosUnledgeredByteCount. The bytes are a structural floor (element
// sizes times lengths and capacities) and the live heap of the bubble; the
// rounds past the caps grow the heap by megabytes, far above the noise.
func TestMemoryBoundIosIpAssocFitsTheUnledgeredAllowance(t *testing.T) {
	t.Skip("UNBOUNDED on main: the iOS multi client keeps connect's IpAssoc caps (8 blocks of 2048 entities and 16384 pairs) " +
		"and no ledger charges the matrix: at the caps it holds 16384 entities, 131072 pairs and about 11 to 15 MiB")
	GetMessagePoolAggregateStats()
	var settings *IpAssocSettings
	rounds := []memoryBoundIosIpAssocRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		settings = DefaultMultiClientSettings().IpAssocSettings
	})
	for _, shape := range []string{"burst", "cliques"} {
		for _, addressCount := range []int{128, 2048, 4096} {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				before := readMemoryBoundIosRetained()
				ipAssoc := NewIpAssoc(ctx, settings)
				index := 0
				for range settings.AssociationBlockCount {
					blockStart := time.Now()
					switch shape {
					case "burst":
						for range addressCount {
							memoryBoundIosIpAssocSend(ipAssoc, index)
							index += 1
						}
					case "cliques":
						for sent := 0; sent < addressCount; {
							for range min(settings.MaxPairPartnersPerActivity, addressCount-sent) {
								memoryBoundIosIpAssocSend(ipAssoc, index)
								index += 1
								sent += 1
							}
							time.Sleep(settings.PacketAssociationTime + 100*time.Millisecond)
						}
					}
					// the next block starts with the next block's first address;
					// the clustering pass runs an epoch after the last activity
					time.Sleep(settings.AssociationBlockDuration - time.Since(blockStart) + time.Second)
					synctest.Wait()
				}

				round := memoryBoundIosIpAssocRound{
					shape:               shape,
					addressCount:        addressCount,
					maxEntityCount:      settings.MaxEntityCount,
					maxAssociationCount: settings.MaxAssociationCount,
				}
				ipAssoc.stateLock.Lock()
				round.blockCount = len(ipAssoc.blocks)
				for _, block := range ipAssoc.blocks {
					round.entityCount += len(block.addrs)
					round.pairCount += len(block.coCounts)
				}
				round.lastActiveCount = len(ipAssoc.lastActive)
				round.baseNameCount = len(ipAssoc.baseNames)
				ipAssoc.stateLock.Unlock()
				ipAssoc.scratchLock.Lock()
				round.scratchEntityCount = len(ipAssoc.scratch.indexes)
				round.scratchPairCapacity = cap(ipAssoc.scratch.nodePairs)
				ipAssoc.scratchLock.Unlock()
				round.clusterMemberCount = len(ipAssoc.clusters.Load().members)
				round.knownByteCount = memoryBoundIosIpAssocKnownByteCount(ipAssoc)
				round.retained = readMemoryBoundIosRetained().since(before)
				runtime.KeepAlive(ipAssoc)
				rounds = append(rounds, round)

				cancel()
				synctest.Wait()
			})
		}
	}

	for _, round := range rounds {
		t.Logf("[memory-bound-ios] ip assoc %s addresses_per_block=%d blocks=%d entities=%d pairs=%d last_active=%d base_names=%d scratch_entities=%d scratch_pair_capacity=%d cluster_members=%d known=%d heap=%d stack=%d per_entity=%d limit_bound=%d allowance=%d",
			round.shape, round.addressCount, round.blockCount, round.entityCount, round.pairCount,
			round.lastActiveCount, round.baseNameCount, round.scratchEntityCount, round.scratchPairCapacity,
			round.clusterMemberCount, round.knownByteCount, round.retained.heapByteCount, round.retained.stackByteCount,
			round.perEntityByteCount(), int64(settings.AssociationBlockCount*settings.MaxEntityCount)*round.perEntityByteCount(),
			memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.blockCount != settings.AssociationBlockCount {
			t.Errorf("%s %d: the matrix holds %d blocks, want AssociationBlockCount %d",
				round.shape, round.addressCount, round.blockCount, settings.AssociationBlockCount)
		}
		if want := round.blockCount * min(round.addressCount, round.maxEntityCount); round.entityCount != want {
			t.Errorf("%s %d: the matrix holds %d entities, want %d (min(addresses, MaxEntityCount %d) a block)",
				round.shape, round.addressCount, round.entityCount, want, round.maxEntityCount)
		}
		if bound := round.blockCount * round.maxAssociationCount; bound < round.pairCount {
			t.Errorf("%s %d: the matrix holds %d pairs, past MaxAssociationCount %d a block",
				round.shape, round.addressCount, round.pairCount, round.maxAssociationCount)
		}
		if retained := max(round.knownByteCount, round.retained.byteCount()); memoryBoundIosUnledgeredByteCount < retained {
			t.Errorf("%s %d addresses a block: the ip association matrix holds %d entities and %d pairs in %d blocks and retains %d bytes (%d known), past the %d an unledgered count may hold on iOS",
				round.shape, round.addressCount, round.entityCount, round.pairCount, round.blockCount,
				retained, round.knownByteCount, memoryBoundIosUnledgeredByteCount)
		}
		// a round that reaches MaxEntityCount measures what the caps allow
		// directly; a smaller one's fixed workspace would overstate it
		if round.addressCount < round.maxEntityCount {
			continue
		}
		if bound := int64(settings.AssociationBlockCount*settings.MaxEntityCount) * round.perEntityByteCount(); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("%s %d addresses a block: AssociationBlockCount %d x MaxEntityCount %d allows %d bytes (%d an entity), past the %d an unledgered count may hold on iOS",
				round.shape, round.addressCount, settings.AssociationBlockCount, settings.MaxEntityCount,
				bound, round.perEntityByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

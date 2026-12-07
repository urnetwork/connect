package connect

// The clustering pass as it was before a pass kept anything for the next one,
// word for word except for the names. It reads the whole matrix again on every
// call. The tests run it next to the current pass, on the same states, and
// compare every output. Do not change it along with the current pass.

import (
	"context"
	"net/netip"
	"slices"
)

// referenceIpAssoc is one association's clustering with its own workspace and
// its own publication.
type referenceIpAssoc struct {
	scratch  referenceIpAssocScratch
	clusters *ipAssocClusters
	// the pairs of the last pass, on node ids, sorted and coalesced
	nodePairs []referenceIpAssocAggPair
}

func newReferenceIpAssoc() *referenceIpAssoc {
	return &referenceIpAssoc{
		clusters: &ipAssocClusters{
			members: map[netip.Addr][]netip.Addr{},
		},
	}
}

// updateClusters runs the old pass over the association's matrix. It leaves the
// association as it is, so the current pass can read the same state after it.
func (self *referenceIpAssoc) updateClusters(assoc *IpAssoc) {
	scratch := &self.scratch
	dirty := func() bool {
		assoc.stateLock.Lock()
		defer assoc.stateLock.Unlock()

		if !assoc.dirty {
			return false
		}

		scratch.resetAggregate()
		for _, block := range assoc.blocks {
			remap := scratch.remap[:0]
			for i, addr := range block.addrs {
				aggIdx := scratch.index(addr)
				scratch.counts[aggIdx] += uint64(block.counts[i])
				scratch.baseNames[aggIdx] = assoc.baseNames[addr]
				remap = append(remap, aggIdx)
			}
			scratch.remap = remap
			for packed, coCount := range block.coCounts {
				i := remap[uint16(packed>>16)]
				j := remap[uint16(packed)]
				scratch.pairs = append(scratch.pairs, referenceIpAssocAggPair{
					key:   ipAssocPackNodePair(i, j),
					count: coCount,
				})
			}
		}
		return true
	}()
	if !dirty {
		return
	}

	rawPairCount := len(scratch.pairs)
	members := referenceClusterIpAssocScratch(assoc.ctx, scratch, assoc.settings.MinMeanAssociation, assoc.maxComponentNodes())
	self.nodePairs = scratch.pairs
	scratch.finishPass(rawPairCount)
	if members == nil {
		// aborted by teardown
		return
	}

	previous := self.clusters
	if referenceIpAssocClustersEqual(previous.members, members) {
		return
	}
	self.clusters = &ipAssocClusters{
		version: previous.version + 1,
		members: members,
	}
}

// shedMemory is the old publication and workspace release of ShedMemory.
func (self *referenceIpAssoc) shedMemory() {
	previous := self.clusters
	if 0 < len(previous.members) {
		self.clusters = &ipAssocClusters{
			version: previous.version + 1,
			members: map[netip.Addr][]netip.Addr{},
		}
	}
	self.scratch = referenceIpAssocScratch{}
}

// referenceIpAssocAggPair is one aggregated pair observation: a packed pair key and its
// summed co-occurrence count. The aggregate keeps pairs as a flat slice, sorted and
// coalesced outside the state lock — the clustering only ever iterates pairs, and a
// slice is several times smaller than a map at the same fill.
type referenceIpAssocAggPair struct {
	key   uint64
	count uint32
}

// referenceIpAssocScratch is the reusable aggregation and clustering workspace: the map is
// cleared and refilled (buckets are kept), slices are truncated and regrown, so a
// steady-state clustering pass allocates almost nothing. finishPass shrinks storage
// whose fill collapsed well below its high water, so one burst does not pin its
// peak footprint.
type referenceIpAssocScratch struct {
	// aggregate matrix: entity -> dense aggregate index
	indexes map[netip.Addr]uint32
	// aggregate index -> entity / summed count / base names (shared, read-only)
	addrs     []netip.Addr
	counts    []uint64
	baseNames [][]string
	// pair observations on packed aggregate index pairs; sorted and coalesced by the
	// clustering pass, and remapped in place onto node pairs after the name merge
	pairs []referenceIpAssocAggPair
	// block index -> aggregate index, reused per block
	remap []uint32

	// clustering workspace, sized to the aggregate per pass
	parent         []uint32
	nodeIds        []int32
	nodeCounts     []uint64
	nodeMemberInit []int32
	nodeMembers    []uint32
	memberFill     []int32
	compParent     []uint32
	compSizes      []int32
	compIds        []int32
	compInit       []int32
	compNodes      []uint32
	degrees        []int32
	adjInit        []int32
	adjNodes       []uint32
	adjPs          []float64
	splitInCluster []bool
	splitSums      []float64

	entityHighWater int
}

func (self *referenceIpAssocScratch) resetAggregate() {
	if self.indexes == nil {
		self.indexes = map[netip.Addr]uint32{}
	}
	clear(self.indexes)
	self.addrs = self.addrs[:0]
	self.counts = self.counts[:0]
	self.baseNames = self.baseNames[:0]
	self.pairs = self.pairs[:0]
}

// index returns the dense aggregate index for addr, interning it on first use.
func (self *referenceIpAssocScratch) index(addr netip.Addr) uint32 {
	if i, ok := self.indexes[addr]; ok {
		return i
	}
	i := uint32(len(self.addrs))
	self.indexes[addr] = i
	self.addrs = append(self.addrs, addr)
	self.counts = append(self.counts, 0)
	self.baseNames = append(self.baseNames, nil)
	return i
}

// finishPass tracks fill high water and shrinks storage whose fill collapsed well
// below it (a cleared map keeps its buckets and a truncated slice its backing array,
// which would otherwise pin a burst's peak footprint).
func (self *referenceIpAssocScratch) finishPass(rawPairCount int) {
	if self.entityHighWater < len(self.indexes) {
		self.entityHighWater = len(self.indexes)
	}
	if ipAssocScratchShrinkMin <= self.entityHighWater && len(self.indexes)*4 < self.entityHighWater {
		fresh := make(map[netip.Addr]uint32, len(self.indexes))
		for addr, i := range self.indexes {
			fresh[addr] = i
		}
		self.indexes = fresh
		self.entityHighWater = len(self.indexes)
	}
	if ipAssocScratchShrinkMin <= cap(self.pairs) && rawPairCount*4 < cap(self.pairs) {
		self.pairs = make([]referenceIpAssocAggPair, 0, rawPairCount)
	}
}

// referenceCoalesceIpAssocPairs sorts the pair observations by key and sums duplicates in
// place, returning the compacted slice.
func referenceCoalesceIpAssocPairs(pairs []referenceIpAssocAggPair) []referenceIpAssocAggPair {
	slices.SortFunc(pairs, func(x referenceIpAssocAggPair, y referenceIpAssocAggPair) int {
		switch {
		case x.key < y.key:
			return -1
		case y.key < x.key:
			return 1
		default:
			return 0
		}
	})
	coalesced := pairs[:0]
	for _, pair := range pairs {
		if n := len(coalesced); 0 < n && coalesced[n-1].key == pair.key {
			coalesced[n-1].count += pair.count
		} else {
			coalesced = append(coalesced, pair)
		}
	}
	return coalesced
}

// find is path-compressing union-find over the aggregate indexes.
func (self *referenceIpAssocScratch) find(i uint32) uint32 {
	for self.parent[i] != i {
		self.parent[i] = self.parent[self.parent[i]]
		i = self.parent[i]
	}
	return i
}

func (self *referenceIpAssocScratch) union(a uint32, b uint32) {
	ra := self.find(a)
	rb := self.find(b)
	if ra != rb {
		self.parent[rb] = ra
	}
}

// referenceClusterIpAssocScratch runs the clustering pass over the filled aggregate scratch.
// It checks ctx between phases and returns nil when aborted (teardown), so a pass
// over a large matrix stops promptly instead of running out.
func referenceClusterIpAssocScratch(
	ctx context.Context,
	scratch *referenceIpAssocScratch,
	minMeanAssociation float64,
	maxComponentNodes int,
) map[netip.Addr][]netip.Addr {
	entityCount := len(scratch.addrs)
	members := map[netip.Addr][]netip.Addr{}
	if entityCount == 0 {
		return members
	}

	// aggregate duplicate pair observations (the same pair seen in several blocks)
	scratch.pairs = referenceCoalesceIpAssocPairs(scratch.pairs)
	if ctx.Err() != nil {
		return nil
	}

	// merge entities that share a base name (union-find; transitive across names)
	scratch.parent = growUint32(scratch.parent, entityCount)
	for i := range entityCount {
		scratch.parent[i] = uint32(i)
	}
	merged := false
	nameFirst := map[string]uint32{}
	for i := range entityCount {
		for _, baseName := range scratch.baseNames[i] {
			if first, ok := nameFirst[baseName]; ok {
				scratch.union(first, uint32(i))
				merged = true
			} else {
				nameFirst[baseName] = uint32(i)
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}

	// dense node ids per union root, node counts, and node -> member entities (csr)
	scratch.nodeIds = growInt32(scratch.nodeIds, entityCount)
	for i := range entityCount {
		scratch.nodeIds[i] = -1
	}
	nodeCount := 0
	for i := range entityCount {
		root := scratch.find(uint32(i))
		if scratch.nodeIds[root] < 0 {
			scratch.nodeIds[root] = int32(nodeCount)
			nodeCount += 1
		}
		scratch.nodeIds[i] = scratch.nodeIds[root]
	}
	scratch.nodeCounts = growUint64(scratch.nodeCounts, nodeCount)
	clear(scratch.nodeCounts)
	// nodeMemberInit doubles as the running fill cursor while nodeMembers is built
	scratch.nodeMemberInit = growInt32(scratch.nodeMemberInit, nodeCount+1)
	clear(scratch.nodeMemberInit)
	for i := range entityCount {
		node := scratch.nodeIds[i]
		scratch.nodeCounts[node] += scratch.counts[i]
		scratch.nodeMemberInit[node+1] += 1
	}
	for node := range nodeCount {
		scratch.nodeMemberInit[node+1] += scratch.nodeMemberInit[node]
	}
	scratch.nodeMembers = growUint32(scratch.nodeMembers, entityCount)
	scratch.memberFill = growInt32(scratch.memberFill, nodeCount)
	copy(scratch.memberFill, scratch.nodeMemberInit[:nodeCount])
	for i := range entityCount {
		node := scratch.nodeIds[i]
		scratch.nodeMembers[scratch.memberFill[node]] = uint32(i)
		scratch.memberFill[node] += 1
	}
	if ctx.Err() != nil {
		return nil
	}

	// remap the pairs onto node pairs. without a name merge the node ids are the
	// identity, so the coalesced entity pairs already are the node pairs
	if merged {
		remapped := scratch.pairs[:0]
		for _, pair := range scratch.pairs {
			a := scratch.nodeIds[uint32(pair.key>>32)]
			b := scratch.nodeIds[uint32(pair.key)]
			if a == b {
				continue
			}
			remapped = append(remapped, referenceIpAssocAggPair{
				key:   ipAssocPackNodePair(uint32(a), uint32(b)),
				count: pair.count,
			})
		}
		scratch.pairs = referenceCoalesceIpAssocPairs(remapped)
	}
	if ctx.Err() != nil {
		return nil
	}

	// connected components via union-find over the node pairs, discovered before any
	// adjacency is built: a degenerate component (a burst clique beyond
	// maxComponentNodes) is then skipped without paying for its edges at all
	scratch.compParent = growUint32(scratch.compParent, nodeCount)
	for node := range nodeCount {
		scratch.compParent[node] = uint32(node)
	}
	compFind := func(i uint32) uint32 {
		for scratch.compParent[i] != i {
			scratch.compParent[i] = scratch.compParent[scratch.compParent[i]]
			i = scratch.compParent[i]
		}
		return i
	}
	pairNodes := func(pair referenceIpAssocAggPair) (uint32, uint32, bool) {
		a := uint32(pair.key >> 32)
		b := uint32(pair.key)
		return a, b, 0 < pair.count && 0 < min(scratch.nodeCounts[a], scratch.nodeCounts[b])
	}
	for _, pair := range scratch.pairs {
		if a, b, ok := pairNodes(pair); ok {
			ra := compFind(a)
			rb := compFind(b)
			if ra != rb {
				scratch.compParent[rb] = ra
			}
		}
	}
	scratch.compSizes = growInt32(scratch.compSizes, nodeCount)
	clear(scratch.compSizes)
	for node := range nodeCount {
		scratch.compSizes[compFind(uint32(node))] += 1
	}
	keepNode := func(node uint32) bool {
		size := int(scratch.compSizes[compFind(node)])
		return 2 <= size && size <= maxComponentNodes
	}
	if ctx.Err() != nil {
		return nil
	}

	// association edges as csr adjacency (node -> (neighbor, p)), kept components only
	scratch.degrees = growInt32(scratch.degrees, nodeCount)
	clear(scratch.degrees)
	edgeCount := 0
	for _, pair := range scratch.pairs {
		if a, b, ok := pairNodes(pair); ok && keepNode(a) {
			scratch.degrees[a] += 1
			scratch.degrees[b] += 1
			edgeCount += 1
		}
	}
	scratch.adjInit = growInt32(scratch.adjInit, nodeCount+1)
	scratch.adjInit[0] = 0
	for node := range nodeCount {
		scratch.adjInit[node+1] = scratch.adjInit[node] + scratch.degrees[node]
	}
	scratch.adjNodes = growUint32(scratch.adjNodes, 2*edgeCount)
	scratch.adjPs = growFloat64(scratch.adjPs, 2*edgeCount)
	adjFill := scratch.degrees
	clear(adjFill)
	for _, pair := range scratch.pairs {
		a, b, ok := pairNodes(pair)
		if !ok || !keepNode(a) {
			continue
		}
		// coalesced counts can overlap; cap at 1
		p := min(float64(pair.count)/float64(min(scratch.nodeCounts[a], scratch.nodeCounts[b])), 1.0)
		ai := scratch.adjInit[a] + adjFill[a]
		scratch.adjNodes[ai] = b
		scratch.adjPs[ai] = p
		adjFill[a] += 1
		bi := scratch.adjInit[b] + adjFill[b]
		scratch.adjNodes[bi] = a
		scratch.adjPs[bi] = p
		adjFill[b] += 1
	}
	if ctx.Err() != nil {
		return nil
	}

	emit := func(clusterNodes []uint32) {
		clusterAddrs := []netip.Addr{}
		for _, node := range clusterNodes {
			for m := scratch.nodeMemberInit[node]; m < scratch.nodeMemberInit[node+1]; m += 1 {
				clusterAddrs = append(clusterAddrs, scratch.addrs[scratch.nodeMembers[m]])
			}
		}
		// This new backing is canonical before any immutable reader receives it.
		slices.SortFunc(clusterAddrs, func(a, b netip.Addr) int { return a.Compare(b) })
		for _, addr := range clusterAddrs {
			members[addr] = clusterAddrs
		}
	}

	// gather the kept components (csr by dense component id)
	scratch.compIds = growInt32(scratch.compIds, nodeCount)
	for node := range nodeCount {
		scratch.compIds[node] = -1
	}
	compCount := 0
	for node := range nodeCount {
		if !keepNode(uint32(node)) {
			continue
		}
		root := compFind(uint32(node))
		if scratch.compIds[root] < 0 {
			scratch.compIds[root] = int32(compCount)
			compCount += 1
		}
		scratch.compIds[node] = scratch.compIds[root]
	}
	scratch.compInit = growInt32(scratch.compInit, compCount+1)
	clear(scratch.compInit)
	for node := range nodeCount {
		if 0 <= scratch.compIds[node] {
			scratch.compInit[scratch.compIds[node]+1] += 1
		}
	}
	for comp := range compCount {
		scratch.compInit[comp+1] += scratch.compInit[comp]
	}
	scratch.compNodes = growUint32(scratch.compNodes, int(scratch.compInit[compCount]))
	scratch.memberFill = growInt32(scratch.memberFill, compCount)
	copy(scratch.memberFill, scratch.compInit[:compCount])
	for node := range nodeCount {
		if comp := scratch.compIds[node]; 0 <= comp {
			scratch.compNodes[scratch.memberFill[comp]] = uint32(node)
			scratch.memberFill[comp] += 1
		}
	}

	// greedy split within each component, re-clustering the split-off pool
	for comp := range compCount {
		if ctx.Err() != nil {
			return nil
		}
		pool := scratch.compNodes[scratch.compInit[comp]:scratch.compInit[comp+1]]
		for 2 <= len(pool) {
			cluster, rest := referenceSplitIpAssocCluster(scratch, pool, minMeanAssociation)
			if 2 <= len(cluster) {
				emit(cluster)
			}
			if len(rest) == len(pool) {
				// no progress
				break
			}
			pool = rest
		}
	}

	// base-name merged nodes are a cluster on their own if not already clustered
	for node := range nodeCount {
		first := scratch.nodeMemberInit[node]
		end := scratch.nodeMemberInit[node+1]
		if 2 <= end-first {
			if _, ok := members[scratch.addrs[scratch.nodeMembers[first]]]; !ok {
				emit([]uint32{uint32(node)})
			}
		}
	}

	return members
}

// referenceSplitIpAssocCluster removes the member with the lowest mean association until all
// members have mean association >= minMeanAssociation, returning the surviving
// cluster and removed members in removal order. It partitions pool in place and
// uses node-indexed reusable scratch so the bounded component split does not
// allocate or add map work to every clustering epoch.
func referenceSplitIpAssocCluster(
	scratch *referenceIpAssocScratch,
	pool []uint32,
	minMeanAssociation float64,
) (cluster []uint32, rest []uint32) {
	scratch.splitInCluster = growBool(scratch.splitInCluster, len(scratch.nodeCounts))
	scratch.splitSums = growFloat64(scratch.splitSums, len(scratch.nodeCounts))
	for _, node := range pool {
		scratch.splitInCluster[node] = true
		scratch.splitSums[node] = 0
	}
	// sum of associations to other members
	for _, node := range pool {
		for ai := scratch.adjInit[node]; ai < scratch.adjInit[node+1]; ai += 1 {
			if scratch.splitInCluster[scratch.adjNodes[ai]] {
				scratch.splitSums[node] += scratch.adjPs[ai]
			}
		}
	}

	activeCount := len(pool)
	for 2 <= activeCount {
		minIndex := 0
		minMean := 0.0
		for i, node := range pool[:activeCount] {
			mean := scratch.splitSums[node] / float64(activeCount-1)
			if i == 0 || mean < minMean {
				minIndex = i
				minMean = mean
			}
		}
		if minMeanAssociation <= minMean {
			// all members satisfy the threshold
			slices.Reverse(pool[activeCount:])
			for _, node := range pool[:activeCount] {
				scratch.splitInCluster[node] = false
			}
			return pool[:activeCount], pool[activeCount:]
		}
		// split off the weakest member
		minNode := pool[minIndex]
		scratch.splitInCluster[minNode] = false
		for ai := scratch.adjInit[minNode]; ai < scratch.adjInit[minNode+1]; ai += 1 {
			neighbor := scratch.adjNodes[ai]
			if scratch.splitInCluster[neighbor] {
				scratch.splitSums[neighbor] -= scratch.adjPs[ai]
			}
		}
		copy(pool[minIndex:activeCount-1], pool[minIndex+1:activeCount])
		activeCount -= 1
		pool[activeCount] = minNode
	}
	scratch.splitInCluster[pool[0]] = false
	slices.Reverse(pool)
	return nil, pool
}

// referenceIpAssocClustersEqual compares two cluster snapshots. cluster member slices are
// shared among their members, so each distinct cluster pairing is verified once
// (set compare) and every further member key checks by backing-array identity —
// O(keys + total members) instead of a set per key.
func referenceIpAssocClustersEqual(a map[netip.Addr][]netip.Addr, b map[netip.Addr][]netip.Addr) bool {
	if len(a) != len(b) {
		return false
	}
	matched := map[*netip.Addr]*netip.Addr{}
	for addr, aMembers := range a {
		bMembers, ok := b[addr]
		if !ok || len(aMembers) != len(bMembers) {
			return false
		}
		aFirst := &aMembers[0]
		bFirst := &bMembers[0]
		if prev, ok := matched[aFirst]; ok {
			if prev != bFirst {
				return false
			}
			continue
		}
		aSet := make(map[netip.Addr]bool, len(aMembers))
		for _, member := range aMembers {
			aSet[member] = true
		}
		for _, member := range bMembers {
			if !aSet[member] {
				return false
			}
		}
		matched[aFirst] = bFirst
	}
	return true
}

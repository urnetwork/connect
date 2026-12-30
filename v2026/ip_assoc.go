package connect

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/publicsuffix"
)

// IpAssoc is a time-blocked co-association matrix that tracks clusters
// of IpPaths by ip address and server base names.
// The core association is packet activity that occurs within `PacketAssociationTime`
// of each other on each path. The association probability in a time block is
// `P(a|b) = (co-occuring packets of a with b)/min(total packets of a, total packets of b)`
// The clustering uses an agglomative clustering with a mean inter-entity co-association threshold,
// which means each member has a mean of at least the inter-entity co-association threshold.
// The algorithm is greedy to build the largest clusters that satisfy the mean inter-entity co-association threshold,
// starting with all paths in one cluster and recursively splitting off paths to keep the largest amount that satisfy the mean inter-entity co-association threshold.
// the association clustering should use data from all available time blocks, not just the latest
//
// implementation notes:
// - an entity is a remote endpoint ip (egress destination, ingress source).
//   entities that share a server base name (eTLD+1, resolved via the optional
//   `ServerNameLookup`) are merged before clustering, since they are the same site.
// - packet activity is coalesced per `ActivityGranule` so the per-packet hot path is
//   one lock + map probe in the steady state. co-occurrence therefore counts active
//   granules, not raw packets, which bounds the pair-update cost under load and is
//   robust to packet-rate skew between paths.
// - each activity pairs with at most `MaxPairPartnersPerActivity` co-active entities
//   (a uniform sample via randomized map iteration), so a burst of n concurrent
//   endpoints cannot mint n^2 pairs; persistent co-activity still accumulates the
//   highest counts over a block.
// - a block stores entities on a dense uint16 index (addresses interned once per
//   block) and pairs on a packed uint32 index-pair key, so the matrix costs a few
//   bytes per pair instead of two addresses per pair.
// - clustering runs on the `ClusterEpoch` only when new activity was recorded (with
//   none, the run loop parks until the next activity instead of waking each epoch),
//   over reusable scratch (the aggregate is refilled, not reallocated), and only over
//   connected components of the co-association graph with at most
//   `MaxComponentNodeCount` nodes — a larger component is a degenerate burst clique
//   with quadratic split cost and little affinity value, and is skipped.
// - a pass keeps two things for the next one, and publishes exactly what a pass that
//   reads everything again would publish. The pair list stays summed and sorted: a
//   block never changes after a newer one starts, so only the newest block's changed
//   pairs are sorted and merged in. And a connected component keeps its clusters when
//   none of its entities was active since the last pass. Both are dropped when a block
//   starts, when the matrix is shed, when an entity that was already read gets names,
//   and when a pass is aborted.
// - a clustering pass checks the assoc ctx between phases, so teardown aborts an
//   in-flight pass instead of letting it run out over a large matrix. the run loop
//   drops the matrix and unregisters the memory shedder on exit (Close or parent
//   ctx cancel), and `ShedMemory` (registered with `AddMemoryShedder`) drops it
//   under host memory pressure; both publish empty clusters so consumers do not act
//   on stale members.

type IpAssocSettings struct {
	AssociationBlockDuration time.Duration
	AssociationBlockCount    int

	// activity on two paths within this time counts as co-occurring
	PacketAssociationTime time.Duration
	// per-entity activity is coalesced to at most one count per granule
	ActivityGranule time.Duration

	MinMeanAssociation float64

	ClusterEpoch time.Duration

	// bounds per block. entities/pairs beyond these are not counted.
	// MaxEntityCount is clamped to 65535 (entities are block-indexed on uint16).
	MaxEntityCount      int
	MaxAssociationCount int

	// MaxPairPartnersPerActivity caps how many co-active entities one activity pairs
	// with — a uniform sample of the active set (randomized map iteration order) — so
	// a burst of concurrent endpoints grows pairs linearly, not quadratically.
	// 0 uses a default.
	MaxPairPartnersPerActivity int

	// MaxComponentNodeCount skips clustering a connected component larger than this
	// many nodes: a degenerate burst clique has quadratic split cost and little
	// affinity value. 0 uses a default.
	MaxComponentNodeCount int
}

// No ledger charges the matrix, so its caps are low-tier counts
// (MemoryLowTierCount). Unscaled, 8 blocks of 2048 entities and 16384 pairs
// hold 11 to 16 MiB at their caps; in the low-memory tier (the iOS packet
// tunnel's 32 MiB), 4 blocks (20 minutes) of 512 entities and 4096 pairs
// hold 1.4 to 1.9 MiB (TestMemoryBoundIosIpAssocFitsTheUnledgeredAllowance).
// Browsing touches 100 to 400 endpoints a block, and 4096 pairs is the full
// co-activity of 90 endpoints.
func DefaultIpAssocSettings() *IpAssocSettings {
	return &IpAssocSettings{
		AssociationBlockDuration:   300 * time.Second,
		AssociationBlockCount:      MemoryLowTierCount(8, 4),
		PacketAssociationTime:      1 * time.Second,
		ActivityGranule:            1 * time.Second,
		MinMeanAssociation:         0.9,
		ClusterEpoch:               1 * time.Second,
		MaxEntityCount:             MemoryLowTierCount(2048, 512),
		MaxAssociationCount:        MemoryLowTierCount(16384, 4096),
		MaxPairPartnersPerActivity: defaultMaxPairPartnersPerActivity,
		MaxComponentNodeCount:      defaultMaxComponentNodeCount,
	}
}

const (
	// defaultMaxPairPartnersPerActivity is the MaxPairPartnersPerActivity default.
	defaultMaxPairPartnersPerActivity = 16
	// defaultMaxComponentNodeCount is the MaxComponentNodeCount default.
	defaultMaxComponentNodeCount = 256
	// maxIpAssocEntityCount is the hard entity-per-block bound (dense uint16 index).
	maxIpAssocEntityCount = 65535
	// ipAssocPruneScanMin is the minimum lastActive entries an activity's pair scan
	// visits before it may stop early, so pruning of expired activity stays amortized
	// even when the pair-partner cap is reached immediately.
	ipAssocPruneScanMin = 64
	// ipAssocScratchShrinkMin is the scratch map fill above which a large-then-idle
	// pass replaces the map (clear keeps buckets, which would pin a burst's footprint).
	ipAssocScratchShrinkMin = 4096
)

// canonical pair key with a < b. used by the map-input convenience form of
// clustering (see clusterIpAssoc); blocks store pairs on packed dense indexes.
type ipAssocPair struct {
	a netip.Addr
	b netip.Addr
}

func newIpAssocPair(a netip.Addr, b netip.Addr) ipAssocPair {
	if b.Less(a) {
		a, b = b, a
	}
	return ipAssocPair{a: a, b: b}
}

// ipAssocPackIndexPair packs two block entity indexes into the canonical (low, high)
// pair key.
func ipAssocPackIndexPair(i uint16, j uint16) uint32 {
	if j < i {
		i, j = j, i
	}
	return uint32(i)<<16 | uint32(j)
}

// ipAssocPackNodePair packs two dense ids into the canonical (low, high) pair key.
func ipAssocPackNodePair(a uint32, b uint32) uint64 {
	if b < a {
		a, b = b, a
	}
	return uint64(a)<<32 | uint64(b)
}

// ipAssocBlock stores one time block of the matrix on a dense entity index:
// an address is interned once (indexes/addrs), activity is a plain slice, and a
// pair is a packed index pair — a few bytes per pair instead of two addresses.
// An entity holds an index (and counts toward `MaxEntityCount`) once it records
// activity or appears as a pair partner.
// Only the newest block is ever written. A clustering pass relies on that, and on this:
// entities are only added at the end, and counts only rise.
type ipAssocBlock struct {
	endTime time.Time
	// entity -> dense index into addrs/counts
	indexes map[netip.Addr]uint16
	// index -> entity
	addrs []netip.Addr
	// index -> active granule count (0 for a pure pair partner)
	counts []uint32
	// packed index pair -> co-occurring granule count
	coCounts map[uint32]uint32
}

func newIpAssocBlock(endTime time.Time) *ipAssocBlock {
	return &ipAssocBlock{
		endTime:  endTime,
		indexes:  map[netip.Addr]uint16{},
		coCounts: map[uint32]uint32{},
	}
}

// index returns the dense index for addr, interning it if there is entity capacity.
func (self *ipAssocBlock) index(addr netip.Addr, maxEntityCount int) (uint16, bool) {
	if i, ok := self.indexes[addr]; ok {
		return i, true
	}
	if maxEntityCount <= len(self.addrs) {
		return 0, false
	}
	i := uint16(len(self.addrs))
	self.indexes[addr] = i
	self.addrs = append(self.addrs, addr)
	self.counts = append(self.counts, 0)
	return i, true
}

// countFor returns the entity's active granule count in this block (0 if absent).
func (self *ipAssocBlock) countFor(addr netip.Addr) uint32 {
	if i, ok := self.indexes[addr]; ok {
		return self.counts[i]
	}
	return 0
}

// immutable clustering snapshot, read lock-free on the packet path
type ipAssocClusters struct {
	version uint64
	// entity -> cluster member entities (including the entity), for clusters with 2+ members
	members map[netip.Addr][]netip.Addr
}

type IpAssoc struct {
	ctx    context.Context
	cancel context.CancelFunc

	settings *IpAssocSettings

	serverNameLookup atomic.Pointer[serverNameLookupHolder]

	stateLock sync.Mutex
	// newest last
	blocks []*ipAssocBlock
	// entities active within `PacketAssociationTime`, entity -> last activity
	lastActive map[netip.Addr]time.Time
	// entity -> server base names (eTLD+1), bounded small
	baseNames map[netip.Addr][]string
	// increments when an entity gets names, so a pass knows to compare the names it kept
	baseNamesVersion uint64
	dirty            bool
	// signaled when `dirty` rises, so the parked run loop resumes
	dirtyWake chan struct{}
	// generation increments when the matrix is dropped (shed or teardown), so an
	// in-flight clustering pass does not publish a stale result over the freshly
	// emptied clusters
	generation uint64

	unregisterShed func()
	// Immutable after construction; runs after source and scratch locks are released.
	afterShed func()

	clusters atomic.Pointer[ipAssocClusters]

	// scratchLock serializes clustering with pressure release, not packet activity.
	// Never wait for it while holding stateLock: a running pass needs stateLock to
	// check its generation before publishing.
	scratchLock sync.Mutex
	scratch     ipAssocScratch

	// Observes each epoch wake of the run loop. Nil in production.
	epochWakeForTest atomic.Pointer[func()]
}

// indirection so a nil interface can be stored/cleared atomically
type serverNameLookupHolder struct {
	lookup ServerNameLookup
}

func NewIpAssoc(ctx context.Context, settings *IpAssocSettings) *IpAssoc {
	return newIpAssoc(ctx, settings, nil)
}

// Installs the owning cache retirement before the association worker or pressure callback can run.
func newIpAssoc(ctx context.Context, settings *IpAssocSettings, afterShed func()) *IpAssoc {
	cancelCtx, cancel := context.WithCancel(ctx)

	ipAssoc := &IpAssoc{
		ctx:        cancelCtx,
		cancel:     cancel,
		settings:   settings,
		afterShed:  afterShed,
		lastActive: map[netip.Addr]time.Time{},
		baseNames:  map[netip.Addr][]string{},
		dirtyWake:  make(chan struct{}, 1),
	}
	ipAssoc.clusters.Store(&ipAssocClusters{
		version: 0,
		members: map[netip.Addr][]netip.Addr{},
	})
	// drop the matrix under host memory pressure, and at a pause in the traffic, as no
	// ledger charges it; the signal rebuilds from live traffic
	unregisterPressure := AddMemoryShedder(ipAssoc.ShedMemory)
	unregisterQuiet := AddQuietMemoryShedder(ipAssoc.ShedMemory)
	ipAssoc.unregisterShed = func() {
		unregisterPressure()
		unregisterQuiet()
	}

	go HandleError(ipAssoc.run, cancel)

	return ipAssoc
}

// maxEntityCount is the per-block entity bound, clamped to the dense index range.
func (self *IpAssoc) maxEntityCount() int {
	return min(self.settings.MaxEntityCount, maxIpAssocEntityCount)
}

// maxPairPartners is the per-activity pair fan-out bound (0 settings value = default).
func (self *IpAssoc) maxPairPartners() int {
	if 0 < self.settings.MaxPairPartnersPerActivity {
		return self.settings.MaxPairPartnersPerActivity
	}
	return defaultMaxPairPartnersPerActivity
}

// maxComponentNodes is the clustering component bound (0 settings value = default).
func (self *IpAssoc) maxComponentNodes() int {
	if 0 < self.settings.MaxComponentNodeCount {
		return self.settings.MaxComponentNodeCount
	}
	return defaultMaxComponentNodeCount
}

// SetServerNameLookup installs (or clears, with nil) the lookup used to resolve
// entity ips to server base names. Safe to call at runtime.
func (self *IpAssoc) SetServerNameLookup(serverNameLookup ServerNameLookup) {
	self.serverNameLookup.Store(&serverNameLookupHolder{
		lookup: serverNameLookup,
	})
}

func (self *IpAssoc) AddEgressPacket(path *IpPath) {
	if addr, ok := ipAssocAddr(path.DestinationIp); ok {
		self.addActivity(addr)
	}
}

// the ingress path is the return packet as received, before reverse
// (the remote endpoint is the source)
func (self *IpAssoc) AddIngressPacket(path *IpPath) {
	if addr, ok := ipAssocAddr(path.SourceIp); ok {
		self.addActivity(addr)
	}
}

func ipAssocAddr(ip []byte) (netip.Addr, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func (self *IpAssoc) addActivity(addr netip.Addr) {
	now := time.Now()

	needBaseNames := false
	wake := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		if last, ok := self.lastActive[addr]; ok && now.Sub(last) < self.settings.ActivityGranule {
			// coalesced into the current granule. steady-state fast path
			return
		}

		block := self.blockWithLock(now)

		idx, ok := block.index(addr, self.maxEntityCount())
		if !ok {
			// the block is at entity capacity
			return
		}
		// a pair count only ever rises together with the count of one of its entities.
		// The clustering pass finds what changed by the counts alone
		block.counts[idx] += 1

		// pair with a bounded sample of the entities active within the association
		// time, pruning expired entries during the same scan. map iteration starts
		// at a random position, so the sample is uniform and the amortized pruning
		// (at least ipAssocPruneScanMin entries per scan) reaches every entry.
		maxPartners := self.maxPairPartners()
		partners := 0
		visited := 0
		for other, otherLast := range self.lastActive {
			visited += 1
			if other != addr {
				if self.settings.PacketAssociationTime < now.Sub(otherLast) {
					delete(self.lastActive, other)
				} else if partners < maxPartners {
					if otherIdx, ok := block.index(other, self.maxEntityCount()); ok {
						key := ipAssocPackIndexPair(idx, otherIdx)
						if _, ok := block.coCounts[key]; ok || len(block.coCounts) < self.settings.MaxAssociationCount {
							block.coCounts[key] += 1
						}
						partners += 1
					}
				}
			}
			if maxPartners <= partners && ipAssocPruneScanMin <= visited {
				break
			}
		}
		self.lastActive[addr] = now

		if _, ok := self.baseNames[addr]; !ok {
			// mark looked-up so nameless entities do not repeat the lookup.
			// names observed later refresh after the entity ages out of all blocks
			self.baseNames[addr] = nil
			needBaseNames = true
		}

		wake = !self.dirty
		self.dirty = true
	}()
	if wake {
		select {
		case self.dirtyWake <- struct{}{}:
		default:
		}
	}

	if needBaseNames {
		// the lookup calls an external object, so it must not hold the state lock
		if baseNames := self.lookupBaseNames(addr); baseNames != nil {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.baseNames[addr] = baseNames
			self.baseNamesVersion += 1
		}
	}
}

func (self *IpAssoc) lookupBaseNames(addr netip.Addr) []string {
	holder := self.serverNameLookup.Load()
	if holder == nil || holder.lookup == nil {
		return nil
	}
	serverNames := holder.lookup.ServerNames(addr.String())
	if len(serverNames) == 0 {
		return nil
	}
	var baseNames []string
	seen := map[string]bool{}
	for _, serverName := range serverNames {
		baseName := serverName
		if rootDomain, err := publicsuffix.EffectiveTLDPlusOne(serverName); err == nil {
			baseName = rootDomain
		}
		if !seen[baseName] {
			seen[baseName] = true
			baseNames = append(baseNames, baseName)
		}
	}
	return baseNames
}

// called with stateLock
func (self *IpAssoc) blockWithLock(now time.Time) *ipAssocBlock {
	if n := len(self.blocks); 0 < n && now.Before(self.blocks[n-1].endTime) {
		return self.blocks[n-1]
	}
	block := newIpAssocBlock(now.Add(self.settings.AssociationBlockDuration))
	self.blocks = append(self.blocks, block)
	if self.settings.AssociationBlockCount < len(self.blocks) {
		dropCount := len(self.blocks) - self.settings.AssociationBlockCount
		// An interior slice still keeps its whole backing array alive. Clear
		// the expired owners before advancing so discarded matrices cannot
		// survive outside the visible history until the next slice growth.
		clear(self.blocks[:dropCount])
		self.blocks = self.blocks[dropCount:]
		// prune base names for entities no longer in any block
		liveAddrs := map[netip.Addr]bool{}
		for _, block := range self.blocks {
			for addr := range block.indexes {
				liveAddrs[addr] = true
			}
		}
		for addr := range self.baseNames {
			if !liveAddrs[addr] {
				delete(self.baseNames, addr)
			}
		}
	}
	return block
}

func (self *IpAssoc) run() {
	defer self.cancel()
	// teardown (Close or parent ctx cancel): a stopped assoc must not hold the
	// matrix or stay registered for memory shedding. ShedMemory releases scratch too.
	defer func() {
		self.unregisterShed()
		self.ShedMemory()
	}()

	// one timer for the loop's life. With no new activity the loop parks until
	// the next activity, then clusters an epoch after it
	epochTimer := time.NewTimer(self.settings.ClusterEpoch)
	defer epochTimer.Stop()
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-epochTimer.C:
		}
		if wake := self.epochWakeForTest.Load(); wake != nil {
			(*wake)()
		}

		self.updateClusters()
		if !self.isDirty() {
			select {
			case <-self.ctx.Done():
				return
			case <-self.dirtyWake:
			}
		}
		epochTimer.Reset(self.settings.ClusterEpoch)
	}
}

func (self *IpAssoc) isDirty() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.dirty
}

// ShedMemory drops the association matrix, published clusters, and reusable workspace
// under host memory pressure (or at teardown). The signal rebuilds
// from live traffic; consumers see empty clusters rather than stale members.
func (self *IpAssoc) ShedMemory() {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		self.blocks = nil
		clear(self.lastActive)
		clear(self.baseNames)
		self.dirty = false
		self.generation += 1
		previous := self.clusters.Load()
		if 0 < len(previous.members) {
			self.clusters.Store(&ipAssocClusters{
				version: previous.version + 1,
				members: map[netip.Addr][]netip.Addr{},
			})
		}
	}()
	// Invalidate the in-flight generation first, then wait without stateLock so
	// that pass can finish. No reusable backing arrays remain after shedding.
	self.scratchLock.Lock()
	self.scratch = ipAssocScratch{}
	self.scratchLock.Unlock()
	if self.afterShed != nil {
		self.afterShed()
	}
}

func (self *IpAssoc) updateClusters() {
	self.scratchLock.Lock()
	defer self.scratchLock.Unlock()
	scratch := &self.scratch
	var generation uint64
	dirty := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		if !self.dirty {
			return false
		}
		self.dirty = false
		generation = self.generation
		// pairs collect as a flat slice here (cheap under the lock, and several times
		// smaller than a map); the clustering pass sorts and coalesces them outside
		// the lock.
		scratch.readMatrixWithLock(self.blocks, self.baseNames, self.baseNamesVersion)
		return true
	}()
	if !dirty {
		return
	}

	// Coalescing and merging same-site addresses compact pairs in place.
	// The next pass still needs the raw input capacity, not that smaller output.
	rawPairCount := len(scratch.pairs)
	previous := self.clusters.Load()
	clusters := clusterIpAssocScratch(self.ctx, scratch, previous, self.settings.MinMeanAssociation, self.maxComponentNodes())
	scratch.finishPass(rawPairCount)
	if clusters == nil {
		// aborted by teardown
		return
	}

	if clusters != previous {
		// do not publish over a shed/teardown that raced this pass
		published := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if generation != self.generation {
				return false
			}
			self.clusters.Store(clusters)
			return true
		}()
		if !published {
			return
		}
	}
	if clusters != previous || len(clusters.members) == 0 {
		// the next pass may keep clusters only out of a publication built here
		scratch.clusters = clusters
	}
	scratch.complete = true
}

// ipAssocAggPair is one aggregated pair: a packed pair key and its co-occurrence count
// in two parts, what the ended blocks hold and what the newest block holds. The ended
// part stays while the newest block is the same. The aggregate keeps pairs as flat
// slices: the clustering only ever iterates pairs, and a slice is several times smaller
// than a map at the same fill.
type ipAssocAggPair struct {
	key         uint64
	endedCount  uint32
	newestCount uint32
}

// count is the pair's count over all blocks.
func (self ipAssocAggPair) count() uint32 {
	return self.endedCount + self.newestCount
}

// ipAssocScratch is the reusable aggregation and clustering workspace: the map is
// cleared and refilled (buckets are kept), slices are truncated and regrown, so a
// steady-state clustering pass allocates almost nothing. finishPass shrinks storage
// whose fill collapsed well below its high water, so one burst does not pin its
// peak footprint.
//
// The aggregate also carries over from one pass to the next (kept), so a pass only does
// the work that the activity since the last one calls for.
type ipAssocScratch struct {
	// aggregate matrix: entity -> dense aggregate index
	indexes map[netip.Addr]uint32
	// aggregate index -> entity / summed count
	addrs  []netip.Addr
	counts []uint64
	// aggregate index -> base names (shared, read-only). The entities past the end have
	// none, so without any names this is empty
	baseNames [][]string
	// aggregate index -> is in a cluster of `clusters`
	clustered []bool
	// the newest block's pairs as this pass read them, on packed aggregate index pairs;
	// the clustering pass remaps them onto node pairs, sorts and coalesces them in
	// place, and merges them into nodePairs
	pairs []ipAssocAggPair
	// the pairs of all blocks on packed node pairs, sorted and coalesced. A pass that
	// keeps nothing starts with the ended blocks' pairs here, as pairs are read
	nodePairs []ipAssocAggPair
	// newest block index -> aggregate index / count as last read / whether the count
	// rose since the last pass
	remap         []uint32
	newestCounts  []uint32
	newestChanged []bool

	// what the last pass read and published. Nothing carries over unless it completed
	complete           bool
	newestBlock        *ipAssocBlock
	baseNamesVersion   uint64
	clusters           *ipAssocClusters
	minMeanAssociation float64
	maxComponentNodes  int
	// whether this pass continues from the last one
	kept bool

	// the nodes of the entities. They stay until there is a new entity
	merged         bool
	nodeIds        []int32
	nodeMemberInit []int32
	nodeMembers    []uint32

	// clustering workspace, sized to the aggregate per pass
	nodeCounts     []uint64
	memberFill     []int32
	parent         []uint32
	compSizes      []int32
	compChanged    []bool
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

func (self *ipAssocScratch) resetAggregate() {
	if self.indexes == nil {
		self.indexes = map[netip.Addr]uint32{}
	}
	clear(self.indexes)
	self.addrs = self.addrs[:0]
	self.counts = self.counts[:0]
	self.baseNames = self.baseNames[:0]
	self.clustered = self.clustered[:0]
	self.pairs = self.pairs[:0]
	self.nodePairs = self.nodePairs[:0]
	self.remap = self.remap[:0]
	self.newestCounts = self.newestCounts[:0]
	self.newestChanged = self.newestChanged[:0]
}

// index returns the dense aggregate index for addr, interning it on first use.
func (self *ipAssocScratch) index(addr netip.Addr) uint32 {
	if i, ok := self.indexes[addr]; ok {
		return i
	}
	i := uint32(len(self.addrs))
	self.indexes[addr] = i
	self.addrs = append(self.addrs, addr)
	self.counts = append(self.counts, 0)
	self.clustered = append(self.clustered, false)
	return i
}

// setBaseNames gives an entity its base names.
func (self *ipAssocScratch) setBaseNames(i uint32, baseNames []string) {
	if len(baseNames) == 0 {
		return
	}
	for len(self.baseNames) <= int(i) {
		self.baseNames = append(self.baseNames, nil)
	}
	self.baseNames[i] = baseNames
}

// readMatrixWithLock brings the aggregate up to the current matrix: the matrix summed on
// dense aggregate indexes, base names carried by reference. While the newest block is
// the one that the last pass read, every other block is too, and as that pass read it
// (a block never changes after a newer one starts), so only the newest block is read.
// Otherwise all blocks are read again, oldest first. The order of the entities is the
// same either way: the newest block only ever adds entities at its end.
func (self *ipAssocScratch) readMatrixWithLock(
	blocks []*ipAssocBlock,
	baseNames map[netip.Addr][]string,
	baseNamesVersion uint64,
) {
	var newestBlock *ipAssocBlock
	if n := len(blocks); 0 < n {
		newestBlock = blocks[n-1]
	}

	self.kept = self.complete && newestBlock != nil && self.newestBlock == newestBlock
	if self.kept && self.baseNamesVersion != baseNamesVersion {
		// an entity got names. Drop everything if it is one that was read without them
		for i, addr := range self.addrs {
			var readNames []string
			if i < len(self.baseNames) {
				readNames = self.baseNames[i]
			}
			names := baseNames[addr]
			if len(readNames) != len(names) || 0 < len(names) && &readNames[0] != &names[0] {
				self.kept = false
				break
			}
		}
	}
	self.complete = false
	self.newestBlock = newestBlock
	self.baseNamesVersion = baseNamesVersion

	indexEntity := func(addr netip.Addr) uint32 {
		if aggIdx, ok := self.indexes[addr]; ok {
			return aggIdx
		}
		aggIdx := self.index(addr)
		self.setBaseNames(aggIdx, baseNames[addr])
		return aggIdx
	}

	self.pairs = self.pairs[:0]
	if newestBlock == nil {
		self.resetAggregate()
		return
	}
	if !self.kept {
		self.resetAggregate()
		endedBlocks := blocks[:len(blocks)-1]
		endedPairCount := 0
		for _, block := range endedBlocks {
			endedPairCount += len(block.coCounts)
		}
		if cap(self.nodePairs) < endedPairCount {
			// let go of the old list before the new one is allocated
			self.nodePairs = nil
			self.nodePairs = make([]ipAssocAggPair, 0, endedPairCount)
		}
		for _, block := range endedBlocks {
			remap := self.remap[:0]
			for i, addr := range block.addrs {
				aggIdx := indexEntity(addr)
				self.counts[aggIdx] += uint64(block.counts[i])
				remap = append(remap, aggIdx)
			}
			self.remap = remap
			for packed, coCount := range block.coCounts {
				self.nodePairs = append(self.nodePairs, ipAssocAggPair{
					key:        ipAssocPackNodePair(remap[uint16(packed>>16)], remap[uint16(packed)]),
					endedCount: coCount,
				})
			}
		}
		self.remap = self.remap[:0]
	}

	for _, addr := range newestBlock.addrs[len(self.remap):] {
		self.remap = append(self.remap, indexEntity(addr))
		self.newestCounts = append(self.newestCounts, 0)
	}
	self.newestChanged = growBool(self.newestChanged, len(newestBlock.counts))
	for i, count := range newestBlock.counts {
		lastCount := self.newestCounts[i]
		self.newestChanged[i] = count != lastCount
		if count != lastCount {
			self.counts[self.remap[i]] += uint64(count) - uint64(lastCount)
			self.newestCounts[i] = count
		}
	}
	// A pair whose entities both kept their counts kept its count too (see addActivity),
	// and nodePairs has it. With names a node pair sums several entity pairs, so then
	// all of them are read.
	everyPair := !self.kept || 0 < len(self.baseNames)
	if everyPair {
		self.pairs = growIpAssocPairs(self.pairs, len(newestBlock.coCounts))
	}
	for packed, coCount := range newestBlock.coCounts {
		i := uint16(packed >> 16)
		j := uint16(packed)
		if everyPair || self.newestChanged[i] || self.newestChanged[j] {
			self.pairs = append(self.pairs, ipAssocAggPair{
				key:         ipAssocPackNodePair(self.remap[i], self.remap[j]),
				newestCount: coCount,
			})
		}
	}
}

// finishPass tracks fill high water and shrinks storage whose fill collapsed well
// below it (a cleared map keeps its buckets and a truncated slice its backing array,
// which would otherwise pin a burst's peak footprint).
func (self *ipAssocScratch) finishPass(rawPairCount int) {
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
		self.pairs = make([]ipAssocAggPair, 0, rawPairCount)
	}
}

// coalesceIpAssocPairs sorts the pair observations by key and sums duplicates in
// place, returning the compacted slice.
func coalesceIpAssocPairs(pairs []ipAssocAggPair) []ipAssocAggPair {
	slices.SortFunc(pairs, func(x ipAssocAggPair, y ipAssocAggPair) int {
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
			coalesced[n-1].endedCount += pair.endedCount
			coalesced[n-1].newestCount += pair.newestCount
		} else {
			coalesced = append(coalesced, pair)
		}
	}
	return coalesced
}

// remapIpAssocPairs moves each pair onto the new ids of its two ends, in place, and
// drops the pairs whose ends are now the same. The result is not sorted.
func remapIpAssocPairs(pairs []ipAssocAggPair, newIds []int32) []ipAssocAggPair {
	remapped := pairs[:0]
	for _, pair := range pairs {
		a := newIds[uint32(pair.key>>32)]
		b := newIds[uint32(pair.key)]
		if a == b {
			continue
		}
		pair.key = ipAssocPackNodePair(uint32(a), uint32(b))
		remapped = append(remapped, pair)
	}
	return remapped
}

// growIpAssocPairs makes room for pairCount pairs. The pair lists are most of the
// workspace, so they grow with less to spare than append leaves.
func growIpAssocPairs(pairs []ipAssocAggPair, pairCount int) []ipAssocAggPair {
	if pairCount <= cap(pairs) {
		return pairs
	}
	return append(make([]ipAssocAggPair, 0, pairCount+pairCount/32), pairs...)
}

// mergePairs puts the newest block's pairs into the list of all pairs, both sorted and
// coalesced. A pair that the list has takes its new newest count; the others are
// inserted.
func (self *ipAssocScratch) mergePairs() {
	nodePairs := self.nodePairs
	insertPairs := self.pairs[:0]
	k := 0
	for _, pair := range self.pairs {
		for k < len(nodePairs) && nodePairs[k].key < pair.key {
			k += 1
		}
		if k < len(nodePairs) && nodePairs[k].key == pair.key {
			nodePairs[k].newestCount = pair.newestCount
		} else {
			insertPairs = append(insertPairs, pair)
		}
	}
	if len(insertPairs) == 0 {
		return
	}

	k = len(nodePairs) - 1
	nodePairs = growIpAssocPairs(nodePairs, len(nodePairs)+len(insertPairs))
	nodePairs = append(nodePairs, insertPairs...)
	// from the end down, so that each pair of the list moves at most once
	for w := len(nodePairs) - 1; 0 < len(insertPairs); w -= 1 {
		last := len(insertPairs) - 1
		if 0 <= k && insertPairs[last].key < nodePairs[k].key {
			nodePairs[w] = nodePairs[k]
			k -= 1
		} else {
			nodePairs[w] = insertPairs[last]
			insertPairs = insertPairs[:last]
		}
	}
	self.nodePairs = nodePairs
}

// find is path-compressing union-find, over the aggregate indexes for the name merge and
// then over the nodes for the components.
func (self *ipAssocScratch) find(i uint32) uint32 {
	for self.parent[i] != i {
		self.parent[i] = self.parent[self.parent[i]]
		i = self.parent[i]
	}
	return i
}

func (self *ipAssocScratch) union(a uint32, b uint32) {
	ra := self.find(a)
	rb := self.find(b)
	if ra != rb {
		self.parent[rb] = ra
	}
}

// growUint32 / growInt32 / growUint64 / growBool size a reusable slice to n, reusing
// the backing array when it is large enough.
func growUint32(s []uint32, n int) []uint32 {
	if cap(s) < n {
		return make([]uint32, n)
	}
	return s[:n]
}

func growInt32(s []int32, n int) []int32 {
	if cap(s) < n {
		return make([]int32, n)
	}
	return s[:n]
}

func growUint64(s []uint64, n int) []uint64 {
	if cap(s) < n {
		return make([]uint64, n)
	}
	return s[:n]
}

func growFloat64(s []float64, n int) []float64 {
	if cap(s) < n {
		return make([]float64, n)
	}
	return s[:n]
}

func growBool(s []bool, n int) []bool {
	if cap(s) < n {
		return make([]bool, n)
	}
	return s[:n]
}

// clusterIpAssoc merges entities by shared base name into nodes, then greedily
// clusters the nodes: starting from each connected component of the co-association
// graph, the node with the lowest mean association is split off until every member's
// mean association with the rest of the cluster is at least `minMeanAssociation`.
// split-off nodes re-cluster among themselves the same way.
// returns entity -> cluster member entities, for clusters with 2+ entities.
//
// this map-input form is a convenience over the dense scratch pass that
// updateClusters uses directly (it builds a one-off scratch from the maps).
func clusterIpAssoc(
	counts map[netip.Addr]uint32,
	coCounts map[ipAssocPair]uint32,
	baseNames map[netip.Addr][]string,
	minMeanAssociation float64,
) map[netip.Addr][]netip.Addr {
	scratch := &ipAssocScratch{}
	scratch.resetAggregate()
	for addr, count := range counts {
		i := scratch.index(addr)
		scratch.counts[i] += uint64(count)
		scratch.setBaseNames(i, baseNames[addr])
	}
	for pair, coCount := range coCounts {
		// pairs for entities without counts are dropped (they aged out of all blocks)
		i, iOk := scratch.indexes[pair.a]
		j, jOk := scratch.indexes[pair.b]
		if !iOk || !jOk {
			continue
		}
		scratch.pairs = append(scratch.pairs, ipAssocAggPair{
			key:         ipAssocPackNodePair(i, j),
			newestCount: coCount,
		})
	}
	return clusterIpAssocScratch(
		context.Background(),
		scratch,
		&ipAssocClusters{},
		minMeanAssociation,
		defaultMaxComponentNodeCount,
	).members
}

// clusterIpAssocScratch runs the clustering pass over the filled aggregate scratch.
// It returns the clusters to publish after `previous`, or `previous` itself when the
// clusters did not change. It checks ctx between phases and returns nil when aborted
// (teardown), so a pass over a large matrix stops promptly instead of running out.
//
// A pass that continues from the last one (kept) has its nodes and its pair list, and
// splits only the components that changed. What it returns is what a pass over the
// whole matrix returns.
func clusterIpAssocScratch(
	ctx context.Context,
	scratch *ipAssocScratch,
	previous *ipAssocClusters,
	minMeanAssociation float64,
	maxComponentNodes int,
) *ipAssocClusters {
	// clusters stay only while they are the published ones and were split the same way
	keepClusters := scratch.kept && scratch.clusters == previous &&
		scratch.minMeanAssociation == minMeanAssociation &&
		scratch.maxComponentNodes == maxComponentNodes
	scratch.minMeanAssociation = minMeanAssociation
	scratch.maxComponentNodes = maxComponentNodes

	entityCount := len(scratch.addrs)
	if entityCount == 0 {
		if len(previous.members) == 0 {
			return previous
		}
		return &ipAssocClusters{
			version: previous.version + 1,
			members: map[netip.Addr][]netip.Addr{},
		}
	}

	keptEntityCount := 0
	if scratch.kept {
		keptEntityCount = len(scratch.nodeIds)
	}
	if keptEntityCount < entityCount {
		// merge entities that share a base name (union-find; transitive across names)
		scratch.parent = growUint32(scratch.parent, entityCount)
		for i := range entityCount {
			scratch.parent[i] = uint32(i)
		}
		scratch.merged = false
		nameFirst := map[string]uint32{}
		for i, baseNames := range scratch.baseNames {
			for _, baseName := range baseNames {
				if first, ok := nameFirst[baseName]; ok {
					scratch.union(first, uint32(i))
					scratch.merged = true
				} else {
					nameFirst[baseName] = uint32(i)
				}
			}
		}
		if ctx.Err() != nil {
			return nil
		}

		// dense node ids per union root. The component ids of the last pass are done
		// with, so their storage takes the new node ids
		keptNodeIds := scratch.nodeIds
		scratch.nodeIds = growInt32(scratch.compIds, entityCount)
		scratch.compIds = keptNodeIds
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
		if !slices.Equal(keptNodeIds[:keptEntityCount], scratch.nodeIds[:keptEntityCount]) {
			// a new entity's names join nodes that were apart. Each old node is now
			// one new node or a part of one, so the kept pairs move over
			newNodeIds := growInt32(scratch.memberFill, keptEntityCount)
			for i, node := range keptNodeIds[:keptEntityCount] {
				newNodeIds[node] = scratch.nodeIds[i]
			}
			scratch.memberFill = newNodeIds
			scratch.nodePairs = coalesceIpAssocPairs(remapIpAssocPairs(scratch.nodePairs, newNodeIds))
			keepClusters = false
		}

		// node -> member entities (csr)
		// nodeMemberInit doubles as the running fill cursor while nodeMembers is built
		scratch.nodeMemberInit = growInt32(scratch.nodeMemberInit, nodeCount+1)
		clear(scratch.nodeMemberInit)
		for _, node := range scratch.nodeIds {
			scratch.nodeMemberInit[node+1] += 1
		}
		for node := range nodeCount {
			scratch.nodeMemberInit[node+1] += scratch.nodeMemberInit[node]
		}
		scratch.nodeMembers = growUint32(scratch.nodeMembers, entityCount)
		scratch.memberFill = growInt32(scratch.memberFill, nodeCount)
		copy(scratch.memberFill, scratch.nodeMemberInit[:nodeCount])
		for i, node := range scratch.nodeIds {
			scratch.nodeMembers[scratch.memberFill[node]] = uint32(i)
			scratch.memberFill[node] += 1
		}
	}
	if ctx.Err() != nil {
		return nil
	}

	// node counts
	nodeCount := len(scratch.nodeMemberInit) - 1
	scratch.nodeCounts = growUint64(scratch.nodeCounts, nodeCount)
	clear(scratch.nodeCounts)
	for i, node := range scratch.nodeIds {
		scratch.nodeCounts[node] += scratch.counts[i]
	}

	// remap the pairs that were read onto node pairs, and aggregate duplicate
	// observations (the same pair seen in several blocks or between several entities of
	// two nodes). Without a name merge the node ids are the identity, so the entity
	// pairs already are the node pairs
	if !scratch.kept {
		if scratch.merged {
			scratch.nodePairs = remapIpAssocPairs(scratch.nodePairs, scratch.nodeIds)
		}
		scratch.nodePairs = coalesceIpAssocPairs(scratch.nodePairs)
		if len(scratch.nodePairs)*4 < cap(scratch.nodePairs)*3 {
			// the raw pairs need no room again before the next block starts
			scratch.nodePairs = append(
				make([]ipAssocAggPair, 0, len(scratch.nodePairs)),
				scratch.nodePairs...,
			)
		}
		if ctx.Err() != nil {
			return nil
		}
	}
	if scratch.merged {
		scratch.pairs = remapIpAssocPairs(scratch.pairs, scratch.nodeIds)
	}
	scratch.pairs = coalesceIpAssocPairs(scratch.pairs)
	scratch.mergePairs()
	if ctx.Err() != nil {
		return nil
	}

	// connected components via union-find over the node pairs, discovered before any
	// adjacency is built: a degenerate component (a burst clique beyond
	// maxComponentNodes) is then skipped without paying for its edges at all
	scratch.parent = growUint32(scratch.parent, nodeCount)
	for node := range nodeCount {
		scratch.parent[node] = uint32(node)
	}
	pairNodes := func(pair ipAssocAggPair) (uint32, uint32, bool) {
		a := uint32(pair.key >> 32)
		b := uint32(pair.key)
		return a, b, 0 < pair.count() && 0 < min(scratch.nodeCounts[a], scratch.nodeCounts[b])
	}
	for _, pair := range scratch.nodePairs {
		if a, b, ok := pairNodes(pair); ok {
			scratch.union(a, b)
		}
	}
	// from here on each node's parent is the root of its component
	scratch.compSizes = growInt32(scratch.compSizes, nodeCount)
	clear(scratch.compSizes)
	for node := range nodeCount {
		root := scratch.find(uint32(node))
		scratch.parent[node] = root
		scratch.compSizes[root] += 1
	}

	// Counts and pairs only rise while the blocks stay the same, and whatever rises or
	// joins a component comes with a changed entity in it. So a component without one
	// has the nodes, counts and pairs of the last pass, and its clusters stay.
	scratch.compChanged = growBool(scratch.compChanged, nodeCount)
	for node := range nodeCount {
		scratch.compChanged[node] = !keepClusters
	}
	if keepClusters {
		for i, changed := range scratch.newestChanged {
			if changed {
				scratch.compChanged[scratch.parent[scratch.nodeIds[scratch.remap[i]]]] = true
			}
		}
		for _, node := range scratch.nodeIds[keptEntityCount:] {
			scratch.compChanged[scratch.parent[node]] = true
		}
	}
	changedNode := func(node uint32) bool {
		return scratch.compChanged[scratch.parent[node]]
	}
	splitNode := func(node uint32) bool {
		size := int(scratch.compSizes[scratch.parent[node]])
		return 2 <= size && size <= maxComponentNodes && changedNode(node)
	}
	if ctx.Err() != nil {
		return nil
	}

	// gather the components to split (csr by dense component id)
	scratch.compIds = growInt32(scratch.compIds, nodeCount)
	for node := range nodeCount {
		scratch.compIds[node] = -1
	}
	compCount := 0
	for node := range nodeCount {
		if !splitNode(uint32(node)) {
			continue
		}
		root := scratch.parent[node]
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

	// association edges as csr adjacency (node -> (neighbor, p)), components to split only
	if 0 < compCount {
		scratch.degrees = growInt32(scratch.degrees, nodeCount)
		clear(scratch.degrees)
		edgeCount := 0
		for _, pair := range scratch.nodePairs {
			if a, b, ok := pairNodes(pair); ok && 0 <= scratch.compIds[a] {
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
		for _, pair := range scratch.nodePairs {
			a, b, ok := pairNodes(pair)
			if !ok || scratch.compIds[a] < 0 {
				continue
			}
			// coalesced counts can overlap; cap at 1
			p := min(float64(pair.count())/float64(min(scratch.nodeCounts[a], scratch.nodeCounts[b])), 1.0)
			ai := scratch.adjInit[a] + adjFill[a]
			scratch.adjNodes[ai] = b
			scratch.adjPs[ai] = p
			adjFill[a] += 1
			bi := scratch.adjInit[b] + adjFill[b]
			scratch.adjNodes[bi] = a
			scratch.adjPs[bi] = p
			adjFill[b] += 1
		}
	}
	if ctx.Err() != nil {
		return nil
	}

	// the entities of the changed components start without a cluster
	clusteredCount := 0
	if keepClusters {
		clusteredCount = len(previous.members)
	}
	for i, node := range scratch.nodeIds {
		if changedNode(uint32(node)) {
			if keepClusters && scratch.clustered[i] {
				clusteredCount -= 1
			}
			scratch.clustered[i] = false
		}
	}
	var newClusters [][]netip.Addr
	emit := func(clusterNodes []uint32) {
		clusterSize := 0
		for _, node := range clusterNodes {
			clusterSize += int(scratch.nodeMemberInit[node+1] - scratch.nodeMemberInit[node])
		}
		clusteredCount += clusterSize

		// it stays as published if all of its entities, and no others, share one
		// published slice
		same := keepClusters
		var sameAddr *netip.Addr
		for _, node := range clusterNodes {
			for _, i := range scratch.nodeMembers[scratch.nodeMemberInit[node]:scratch.nodeMemberInit[node+1]] {
				scratch.clustered[i] = true
				if same {
					publishedAddrs := previous.members[scratch.addrs[i]]
					same = len(publishedAddrs) == clusterSize && (sameAddr == nil || sameAddr == &publishedAddrs[0])
					if same {
						sameAddr = &publishedAddrs[0]
					}
				}
			}
		}
		if same {
			return
		}

		clusterAddrs := make([]netip.Addr, 0, clusterSize)
		for _, node := range clusterNodes {
			for _, i := range scratch.nodeMembers[scratch.nodeMemberInit[node]:scratch.nodeMemberInit[node+1]] {
				clusterAddrs = append(clusterAddrs, scratch.addrs[i])
			}
		}
		// This new backing is canonical before any immutable reader receives it.
		slices.SortFunc(clusterAddrs, func(a, b netip.Addr) int { return a.Compare(b) })
		newClusters = append(newClusters, clusterAddrs)
	}

	// greedy split within each component, re-clustering the split-off pool
	for comp := range compCount {
		if ctx.Err() != nil {
			return nil
		}
		pool := scratch.compNodes[scratch.compInit[comp]:scratch.compInit[comp+1]]
		for 2 <= len(pool) {
			cluster, rest := splitIpAssocCluster(scratch, pool, minMeanAssociation)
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
	if scratch.merged {
		for node := range nodeCount {
			first := scratch.nodeMemberInit[node]
			end := scratch.nodeMemberInit[node+1]
			if 2 <= end-first && !scratch.clustered[scratch.nodeMembers[first]] {
				emit([]uint32{uint32(node)})
			}
		}
	}

	if keepClusters && len(newClusters) == 0 && clusteredCount == len(previous.members) {
		return previous
	}
	members := make(map[netip.Addr][]netip.Addr, clusteredCount)
	if keepClusters {
		for addr, clusterAddrs := range previous.members {
			if scratch.clustered[scratch.indexes[addr]] {
				members[addr] = clusterAddrs
			}
		}
	}
	for _, clusterAddrs := range newClusters {
		for _, addr := range clusterAddrs {
			members[addr] = clusterAddrs
		}
	}
	if !keepClusters && ipAssocClustersEqual(previous.members, members) {
		return previous
	}
	return &ipAssocClusters{
		version: previous.version + 1,
		members: members,
	}
}

// splitIpAssocCluster removes the member with the lowest mean association until all
// members have mean association >= minMeanAssociation, returning the surviving
// cluster and removed members in removal order. It partitions pool in place and
// uses node-indexed reusable scratch so the bounded component split does not
// allocate or add map work to every clustering epoch.
func splitIpAssocCluster(
	scratch *ipAssocScratch,
	pool []uint32,
	minMeanAssociation float64,
) (cluster []uint32, rest []uint32) {
	scratch.splitInCluster = growBool(scratch.splitInCluster, len(scratch.nodeCounts))
	scratch.splitSums = growFloat64(scratch.splitSums, len(scratch.nodeCounts))
	// most of a pass is in these loops, so they run over local slices
	inCluster := scratch.splitInCluster
	sums := scratch.splitSums
	edges := func(node uint32) (neighbors []uint32, ps []float64) {
		start, end := scratch.adjInit[node], scratch.adjInit[node+1]
		return scratch.adjNodes[start:end], scratch.adjPs[start:end]
	}
	for _, node := range pool {
		inCluster[node] = true
	}
	// sum of associations to other members
	for _, node := range pool {
		neighbors, ps := edges(node)
		sum := 0.0
		for i, neighbor := range neighbors {
			if inCluster[neighbor] {
				sum += ps[i]
			}
		}
		sums[node] = sum
	}

	activeCount := len(pool)
	for 2 <= activeCount {
		// the means all divide by the same count, and dividing keeps the order, so only a
		// lower sum can have a lower mean
		minIndex := 0
		minSum := sums[pool[0]]
		minMean := minSum / float64(activeCount-1)
		for i, node := range pool[:activeCount] {
			if sum := sums[node]; sum < minSum {
				minSum = sum
				if mean := sum / float64(activeCount-1); mean < minMean {
					minIndex = i
					minMean = mean
				}
			}
		}
		if minMeanAssociation <= minMean {
			// all members satisfy the threshold
			slices.Reverse(pool[activeCount:])
			for _, node := range pool[:activeCount] {
				inCluster[node] = false
			}
			return pool[:activeCount], pool[activeCount:]
		}
		// split off the weakest member
		minNode := pool[minIndex]
		inCluster[minNode] = false
		neighbors, ps := edges(minNode)
		for i, neighbor := range neighbors {
			if inCluster[neighbor] {
				sums[neighbor] -= ps[i]
			}
		}
		copy(pool[minIndex:activeCount-1], pool[minIndex+1:activeCount])
		activeCount -= 1
		pool[activeCount] = minNode
	}
	inCluster[pool[0]] = false
	slices.Reverse(pool)
	return nil, pool
}

// ipAssocClustersEqual compares two cluster snapshots. cluster member slices are
// shared among their members, so each distinct cluster pairing is verified once
// (set compare) and every further member key checks by backing-array identity —
// O(keys + total members) instead of a set per key.
func ipAssocClustersEqual(a map[netip.Addr][]netip.Addr, b map[netip.Addr][]netip.Addr) bool {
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

// ClusterVersion changes whenever the clustering output changes,
// so callers can cache cluster-derived decisions
func (self *IpAssoc) ClusterVersion() uint64 {
	return self.clusters.Load().version
}

// this is consulted when applying a routing rule that needs to match against an entire cluster not just a single path
func (self *IpAssoc) GetCluster(path *IpPath) []*IpPath {
	addr, ok := ipAssocAddr(path.DestinationIp)
	if !ok {
		return nil
	}
	members := self.clusters.Load().members[addr]
	if len(members) == 0 {
		return nil
	}
	memberPaths := make([]*IpPath, 0, len(members))
	for _, member := range members {
		version := 4
		if member.Is6() {
			version = 6
		}
		memberPaths = append(memberPaths, &IpPath{
			Version:       version,
			DestinationIp: member.AsSlice(),
		})
	}
	return memberPaths
}

// Borrows immutable members and their version from one atomic publication.
// Internal readers must not write or expose this backing to public callers.
func (self *IpAssoc) clusterMembers(addr netip.Addr) (uint64, []netip.Addr) {
	clusters := self.clusters.Load()
	return clusters.version, clusters.members[addr.Unmap()]
}

// Returns caller-owned cluster member ips, or nil for an unclustered entity.
func (self *IpAssoc) GetClusterAddrs(addr netip.Addr) []netip.Addr {
	_, members := self.clusterMembers(addr)
	return slices.Clone(members)
}

func (self *IpAssoc) Close() {
	self.cancel()
}

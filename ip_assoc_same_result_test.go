package connect

// The clustering pass keeps work from one pass to the next. These tests prove that it
// publishes exactly what a pass that keeps nothing publishes: they run it next to the
// old pass (see ip_assoc_reference_test.go) on the same generated states and compare
// the outputs, the version, the readers, and every value the outputs are made from, bit
// for bit. Every choice comes from a seeded generator, so a failure repeats.

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"net/netip"
	"reflect"
	"slices"
	"testing"
	"time"
)

// ipAssocHistory is one association without a run loop, on its own clock, with the old
// pass beside it.
type ipAssocHistory struct {
	t         testing.TB
	label     string
	random    *rand.Rand
	assoc     *IpAssoc
	reference *referenceIpAssoc
	now       time.Time
	// the addresses active within the association time
	actives []ipAssocHistoryActive
	// the names that an address gets with its first activity
	addrNames map[netip.Addr][]string
	// hold names back until deliverNames
	holdNames bool
	heldAddrs []netip.Addr
	// every address that was ever active
	addrs     []netip.Addr
	seenAddrs map[netip.Addr]bool
	passCount int
	// how often each shortcut was taken, so a test can tell that it was
	keptCount        int
	keptClusterCount int
	changeCount      int
}

type ipAssocHistoryActive struct {
	addr netip.Addr
	last time.Time
}

func newIpAssocHistory(t testing.TB, label string, seed uint64, settings *IpAssocSettings) *ipAssocHistory {
	assoc := &IpAssoc{
		ctx:        context.Background(),
		settings:   settings,
		lastActive: map[netip.Addr]time.Time{},
		baseNames:  map[netip.Addr][]string{},
	}
	assoc.clusters.Store(&ipAssocClusters{members: map[netip.Addr][]netip.Addr{}})
	return &ipAssocHistory{
		t:     t,
		label: label,
		// a fixed seed, so that a failing history can be run again
		random:    rand.New(rand.NewPCG(seed, 0x1204)),
		assoc:     assoc,
		reference: newReferenceIpAssoc(),
		now:       time.Unix(1_000_000, 0),
		addrNames: map[netip.Addr][]string{},
		seenAddrs: map[netip.Addr]bool{},
	}
}

func (self *ipAssocHistory) fatalf(format string, args ...any) {
	self.t.Helper()
	self.t.Fatalf("%s pass %d: %s", self.label, self.passCount, fmt.Sprintf(format, args...))
}

// activity is addActivity on the history's clock. The one difference: the sample of
// the active entities comes from the seeded generator, not from the order of a map.
func (self *ipAssocHistory) activity(addr netip.Addr) {
	assoc := self.assoc
	settings := assoc.settings
	needNames := false
	counted := func() bool {
		assoc.stateLock.Lock()
		defer assoc.stateLock.Unlock()

		if last, ok := assoc.lastActive[addr]; ok && self.now.Sub(last) < settings.ActivityGranule {
			return false
		}
		block := assoc.blockWithLock(self.now)
		idx, ok := block.index(addr, assoc.maxEntityCount())
		if !ok {
			return false
		}
		block.counts[idx] += 1

		actives := self.actives[:0]
		for _, active := range self.actives {
			if self.now.Sub(active.last) <= settings.PacketAssociationTime {
				actives = append(actives, active)
			} else {
				delete(assoc.lastActive, active.addr)
			}
		}
		self.actives = actives
		self.random.Shuffle(len(actives), func(i int, j int) {
			actives[i], actives[j] = actives[j], actives[i]
		})
		partners := 0
		for _, active := range actives {
			if active.addr == addr || assoc.maxPairPartners() <= partners {
				continue
			}
			if otherIdx, ok := block.index(active.addr, assoc.maxEntityCount()); ok {
				key := ipAssocPackIndexPair(idx, otherIdx)
				if _, ok := block.coCounts[key]; ok || len(block.coCounts) < settings.MaxAssociationCount {
					block.coCounts[key] += 1
				}
				partners += 1
			}
		}
		assoc.lastActive[addr] = self.now
		self.actives = slices.DeleteFunc(self.actives, func(active ipAssocHistoryActive) bool {
			return active.addr == addr
		})
		self.actives = append(self.actives, ipAssocHistoryActive{addr: addr, last: self.now})

		if _, ok := assoc.baseNames[addr]; !ok {
			assoc.baseNames[addr] = nil
			needNames = true
		}
		assoc.dirty = true
		return true
	}()
	if !counted {
		return
	}
	if !self.seenAddrs[addr] {
		self.seenAddrs[addr] = true
		self.addrs = append(self.addrs, addr)
	}
	if needNames {
		if self.holdNames {
			self.heldAddrs = append(self.heldAddrs, addr)
		} else {
			self.setNames(addr)
		}
	}
}

// setNames is the end of addActivity, where the looked up names arrive.
func (self *ipAssocHistory) setNames(addr netip.Addr) {
	if names := self.addrNames[addr]; names != nil {
		self.assoc.stateLock.Lock()
		defer self.assoc.stateLock.Unlock()
		self.assoc.baseNames[addr] = names
		self.assoc.baseNamesVersion += 1
	}
}

// deliverNames lets the names that were held back arrive.
func (self *ipAssocHistory) deliverNames() {
	for _, addr := range self.heldAddrs {
		self.setNames(addr)
	}
	self.heldAddrs = nil
}

func (self *ipAssocHistory) shed() {
	self.t.Helper()
	self.assoc.ShedMemory()
	self.reference.shedMemory()
	self.actives = nil
	if !reflect.DeepEqual(self.assoc.scratch, ipAssocScratch{}) {
		self.fatalf("the shed left kept work reachable")
	}
}

// publish puts a publication in place that no pass built.
func (self *ipAssocHistory) publish(members map[netip.Addr][]netip.Addr) {
	clusters := &ipAssocClusters{
		version: self.assoc.clusters.Load().version + 1,
		members: members,
	}
	self.assoc.clusters.Store(clusters)
	self.reference.clusters = clusters
}

// pass runs the old and the new pass on the current state and compares them.
func (self *ipAssocHistory) pass() {
	self.t.Helper()
	self.passCount += 1
	before := self.reference.clusters
	dirty := self.assoc.dirty
	self.reference.updateClusters(self.assoc)
	self.assoc.updateClusters()
	if self.assoc.dirty {
		self.fatalf("the pass left the matrix dirty")
	}
	self.comparePublished()
	if dirty {
		self.compareWork()
	}
	if self.reference.clusters != before {
		self.changeCount += 1
	}
}

// abortedPass runs a pass whose context ends at its errCount-th check. It must not
// publish, and it must leave nothing behind that a later pass takes as kept.
func (self *ipAssocHistory) abortedPass(errCount int) {
	self.t.Helper()
	if !self.assoc.dirty {
		return
	}
	published := self.assoc.clusters.Load()
	self.assoc.ctx = &ipAssocEndingContext{Context: context.Background(), errCount: errCount}
	self.assoc.updateClusters()
	self.assoc.ctx = context.Background()
	aborted := !self.assoc.scratch.complete
	if aborted && self.assoc.clusters.Load() != published {
		self.fatalf("an aborted pass published")
	}
	self.assoc.dirty = true
	if !aborted {
		// it ended after the last check, as a pass that was not aborted
		self.reference.updateClusters(self.assoc)
		self.assoc.dirty = false
		self.comparePublished()
		self.assoc.dirty = true
	}
}

// ipAssocEndingContext is canceled from its errCount-th Err call on.
type ipAssocEndingContext struct {
	context.Context
	errCount int
}

func (self *ipAssocEndingContext) Err() error {
	self.errCount -= 1
	if self.errCount <= 0 {
		return context.Canceled
	}
	return nil
}

// comparePublished compares everything that a reader can see.
func (self *ipAssocHistory) comparePublished() {
	self.t.Helper()
	got := self.assoc.clusters.Load()
	want := self.reference.clusters
	if got.version != want.version || self.assoc.ClusterVersion() != want.version {
		self.fatalf("version %d, want %d (members %v, want %v)", got.version, want.version, got.members, want.members)
	}
	if len(got.members) != len(want.members) {
		self.fatalf("%d clustered addresses, want %d", len(got.members), len(want.members))
	}
	// the same addresses in the same order, shared between the same members
	gotFirsts := map[*netip.Addr]*netip.Addr{}
	wantFirsts := map[*netip.Addr]*netip.Addr{}
	for addr, wantAddrs := range want.members {
		gotAddrs := got.members[addr]
		if !slices.Equal(gotAddrs, wantAddrs) {
			self.fatalf("%s is with %v, want %v", addr, gotAddrs, wantAddrs)
		}
		gotFirst, wantFirst := &gotAddrs[0], &wantAddrs[0]
		if first, ok := gotFirsts[wantFirst]; ok && first != gotFirst {
			self.fatalf("%s does not share the slice of its cluster", addr)
		}
		if first, ok := wantFirsts[gotFirst]; ok && first != wantFirst {
			self.fatalf("%s shares a slice with another cluster", addr)
		}
		gotFirsts[wantFirst] = gotFirst
		wantFirsts[gotFirst] = wantFirst
	}

	// every reader, also of an address that was never seen
	for _, addr := range append(slices.Clone(self.addrs), netip.MustParseAddr("203.0.113.254")) {
		wantAddrs := want.members[addr]
		version, gotAddrs := self.assoc.clusterMembers(addr)
		if version != want.version || !slices.Equal(gotAddrs, wantAddrs) {
			self.fatalf("clusterMembers(%s) = %d %v, want %d %v", addr, version, gotAddrs, want.version, wantAddrs)
		}
		if gotAddrs := self.assoc.GetClusterAddrs(addr); !slices.Equal(gotAddrs, wantAddrs) {
			self.fatalf("GetClusterAddrs(%s) = %v, want %v", addr, gotAddrs, wantAddrs)
		}
		ipPaths := self.assoc.GetCluster(&IpPath{DestinationIp: addr.AsSlice()})
		if len(ipPaths) != len(wantAddrs) {
			self.fatalf("GetCluster(%s) has %d paths, want %d", addr, len(ipPaths), len(wantAddrs))
		}
		for i, ipPath := range ipPaths {
			version := 4
			if wantAddrs[i].Is6() {
				version = 6
			}
			if ipPath.Version != version || !slices.Equal([]byte(ipPath.DestinationIp), wantAddrs[i].AsSlice()) {
				self.fatalf("GetCluster(%s)[%d] = %d %s, want %s", addr, i, ipPath.Version, ipPath.DestinationIp, wantAddrs[i])
			}
		}
	}
}

// compareWork compares what the outputs are made from: the entities and their order,
// the counts, the nodes, the pair list, and for each component that the new pass split
// the edges, the order in which its members were removed and the sums.
func (self *ipAssocHistory) compareWork() {
	self.t.Helper()
	got := &self.assoc.scratch
	want := &self.reference.scratch
	if !got.complete {
		self.fatalf("the pass did not complete")
	}
	if !slices.Equal(got.addrs, want.addrs) || !slices.Equal(got.counts, want.counts) {
		self.fatalf("entities %v %v, want %v %v", got.addrs, got.counts, want.addrs, want.counts)
	}
	if got.kept {
		self.keptCount += 1
	}
	if len(want.addrs) == 0 {
		return
	}
	if !slices.Equal(got.nodeIds, want.nodeIds) ||
		!slices.Equal(got.nodeCounts, want.nodeCounts) ||
		!slices.Equal(got.nodeMemberInit, want.nodeMemberInit) ||
		!slices.Equal(got.nodeMembers, want.nodeMembers) {
		self.fatalf("nodes %v %v, want %v %v", got.nodeIds, got.nodeCounts, want.nodeIds, want.nodeCounts)
	}
	wantPairs := self.reference.nodePairs
	if len(got.nodePairs) != len(wantPairs) {
		self.fatalf("%d pairs, want %d", len(got.nodePairs), len(wantPairs))
	}
	for i, pair := range got.nodePairs {
		if pair.key != wantPairs[i].key || pair.count() != wantPairs[i].count {
			self.fatalf("pair %d is %x %d, want %x %d", i, pair.key, pair.count(), wantPairs[i].key, wantPairs[i].count)
		}
	}

	gotCompCount := len(got.compInit) - 1
	wantCompCount := len(want.compInit) - 1
	if wantCompCount < gotCompCount {
		self.fatalf("split %d components of %d", gotCompCount, wantCompCount)
	}
	if gotCompCount < wantCompCount {
		self.keptClusterCount += 1
	}
	for comp := range gotCompCount {
		gotNodes := got.compNodes[got.compInit[comp]:got.compInit[comp+1]]
		wantComp := want.compIds[gotNodes[0]]
		if wantComp < 0 {
			self.fatalf("split a component that the old pass skips")
		}
		wantNodes := want.compNodes[want.compInit[wantComp]:want.compInit[wantComp+1]]
		if !slices.Equal(gotNodes, wantNodes) {
			self.fatalf("component %d ends as %v, want %v", comp, gotNodes, wantNodes)
		}
		for _, node := range gotNodes {
			gotNeighbors := got.adjNodes[got.adjInit[node]:got.adjInit[node+1]]
			wantNeighbors := want.adjNodes[want.adjInit[node]:want.adjInit[node+1]]
			if !slices.Equal(gotNeighbors, wantNeighbors) {
				self.fatalf("node %d has neighbors %v, want %v", node, gotNeighbors, wantNeighbors)
			}
			wantPs := want.adjPs[want.adjInit[node]:want.adjInit[node+1]]
			for i, p := range got.adjPs[got.adjInit[node]:got.adjInit[node+1]] {
				if math.Float64bits(p) != math.Float64bits(wantPs[i]) {
					self.fatalf("edge %d-%d has p %x, want %x", node, gotNeighbors[i], math.Float64bits(p), math.Float64bits(wantPs[i]))
				}
			}
			if math.Float64bits(got.splitSums[node]) != math.Float64bits(want.splitSums[node]) {
				self.fatalf("node %d ends with sum %v, want %v", node, got.splitSums[node], want.splitSums[node])
			}
		}
	}
}

// ipAssocHistoryNetwork is a set of sites for a history: groups of addresses that are
// active together, some with names, some names shared between sites.
type ipAssocHistoryNetwork struct {
	siteAddrs [][]netip.Addr
}

func (self *ipAssocHistory) newNetwork(siteCount int, maxSiteAddrCount int, nameRate float64) *ipAssocHistoryNetwork {
	network := &ipAssocHistoryNetwork{}
	for range siteCount {
		self.addSite(network, 1+self.random.IntN(maxSiteAddrCount), nameRate)
	}
	return network
}

func (self *ipAssocHistory) addSite(network *ipAssocHistoryNetwork, addrCount int, nameRate float64) {
	site := len(network.siteAddrs)
	addrs := []netip.Addr{}
	for i := range addrCount {
		addr := netip.AddrFrom4([4]byte{198, byte(18 + self.random.IntN(2)), byte(site), byte(i)})
		if self.random.IntN(5) == 0 {
			addr = netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, byte(self.random.IntN(256)), byte(site), 15: byte(i)})
		}
		addrs = append(addrs, addr)
		if self.random.Float64() < nameRate {
			names := []string{fmt.Sprintf("site%d.example", self.random.IntN(2*(site+1)))}
			if self.random.IntN(3) == 0 {
				// an address of several sites joins them
				names = append(names, fmt.Sprintf("site%d.example", self.random.IntN(2*(site+1))))
			}
			self.addrNames[addr] = slices.Compact(names)
		}
	}
	network.siteAddrs = append(network.siteAddrs, addrs)
}

// randomIpAssocSettings picks bounds that are small enough to be hit often.
func randomIpAssocSettings(random *rand.Rand) *IpAssocSettings {
	pick := func(values ...int) int {
		return values[random.IntN(len(values))]
	}
	settings := DefaultIpAssocSettings()
	settings.AssociationBlockDuration = time.Duration(pick(5, 20, 60)) * time.Second
	settings.AssociationBlockCount = pick(1, 2, 3, 8)
	settings.MinMeanAssociation = float64(pick(0, 5, 30, 50, 75, 90, 100)) / 100
	settings.MaxEntityCount = pick(3, 24, 2048)
	settings.MaxAssociationCount = pick(4, 100, 16384)
	settings.MaxPairPartnersPerActivity = pick(1, 3, 16)
	settings.MaxComponentNodeCount = pick(2, 4, 9, 256)
	return settings
}

// runRandom plays stepCount random steps.
func (self *ipAssocHistory) runRandom(stepCount int) {
	self.t.Helper()
	random := self.random
	nameRate := []float64{0, 0, 0.3, 1}[random.IntN(4)]
	network := self.newNetwork(1+random.IntN(12), 1+random.IntN(8), nameRate)
	for range stepCount {
		switch step := random.IntN(100); {
		case step < 2:
			// a block ends, or the whole history does
			self.now = self.now.Add(self.assoc.settings.AssociationBlockDuration * time.Duration(1+random.IntN(2*self.assoc.settings.AssociationBlockCount)))
		case step < 3:
			self.shed()
			if random.IntN(2) == 0 {
				// a pass over an empty matrix
				self.assoc.dirty = true
				self.pass()
			}
		case step < 5:
			self.addSite(network, 1+random.IntN(6), nameRate)
		case step < 8:
			self.holdNames = !self.holdNames
		case step < 12:
			self.deliverNames()
		case step < 13:
			self.assoc.settings.MinMeanAssociation = float64(random.IntN(101)) / 100
		case step < 14:
			self.assoc.settings.MaxComponentNodeCount = 2 + random.IntN(12)
		case step < 15:
			// nothing happened, and the pass runs all the same
			self.assoc.dirty = true
		case step < 17:
			self.abortedPass(1 + random.IntN(12))
		case step < 18:
			// an address gets other names, as from two lookups around a shed
			if 0 < len(self.addrs) && 0 < nameRate {
				addr := self.addrs[random.IntN(len(self.addrs))]
				self.addrNames[addr] = []string{fmt.Sprintf("site%d.example", random.IntN(2*len(network.siteAddrs)))}
				self.setNames(addr)
				self.assoc.dirty = true
			}
		case step < 19:
			// a publication from elsewhere: as it is but in no order and not shared,
			// or something else
			members := map[netip.Addr][]netip.Addr{}
			for addr, addrs := range self.assoc.clusters.Load().members {
				addrs := slices.Clone(addrs)
				random.Shuffle(len(addrs), func(i int, j int) {
					addrs[i], addrs[j] = addrs[j], addrs[i]
				})
				members[addr] = addrs
			}
			if random.IntN(2) == 0 {
				site := network.siteAddrs[random.IntN(len(network.siteAddrs))]
				members[site[0]] = site
			}
			self.publish(members)
		default:
			// some sites are active at once, all or some of their addresses
			for range 1 + random.IntN(3) {
				site := network.siteAddrs[random.IntN(len(network.siteAddrs))]
				whole := random.IntN(2) == 0
				for _, addr := range site {
					if whole || random.IntN(2) == 0 {
						self.activity(addr)
					}
				}
			}
			self.now = self.now.Add(time.Duration(random.IntN(1500)) * time.Millisecond)
		}
		if random.IntN(10) < 7 {
			self.pass()
		}
	}
	self.deliverNames()
	self.assoc.dirty = true
	self.pass()
}

// Many small histories: blocks that start and end, names that merge, arrive late and
// join merged sites, equal counts (ties), bounds that are hit, sheds, aborted passes,
// empty matrices, changed settings, and publications from elsewhere.
func TestIpAssocPassSameAsReference(t *testing.T) {
	seedCount := 600
	if testing.Short() || raceEnabled {
		seedCount = 60
	}
	keptCount, keptClusterCount, changeCount, passCount := 0, 0, 0, 0
	for seed := range seedCount {
		// a fixed seed, so that a failing history can be run again
		settingsRandom := rand.New(rand.NewPCG(uint64(seed), 0x5e77))
		history := newIpAssocHistory(t, fmt.Sprintf("seed %d", seed), uint64(seed), randomIpAssocSettings(settingsRandom))
		history.runRandom(150)
		keptCount += history.keptCount
		keptClusterCount += history.keptClusterCount
		changeCount += history.changeCount
		passCount += history.passCount
	}
	t.Logf("%d passes: %d continued from the last, %d kept clusters, %d changed the publication", passCount, keptCount, keptClusterCount, changeCount)
	// the histories must reach the shortcuts, or they prove nothing
	if keptCount < passCount/4 || keptClusterCount < passCount/20 || changeCount < passCount/20 {
		t.Fatalf("%d passes: %d continued from the last, %d kept clusters, %d changed the publication", passCount, keptCount, keptClusterCount, changeCount)
	}
}

// The full size: the default bounds, grown to 8 blocks of 2048 entities and 16384 pairs,
// then rotated, shed and grown again.
func TestIpAssocPassSameAsReferenceAtBounds(t *testing.T) {
	if testing.Short() || raceEnabled {
		// one goroutine, so there is nothing for -race to find, and it would take minutes
		t.Skip("full size histories skipped in -short and under -race")
	}
	for seed := range 2 {
		settings := DefaultIpAssocSettings()
		history := newIpAssocHistory(t, fmt.Sprintf("bounds seed %d", seed), uint64(seed), settings)
		random := history.random
		// small sites that repeat in every block, and bursts that fill the bounds
		network := history.newNetwork(60, 12, 0)
		fillBlock := func(block int) {
			for i := range 2 * settings.MaxEntityCount {
				history.activity(netip.AddrFrom4([4]byte{10, byte(block), byte(i >> 8), byte(i)}))
				if i%64 == 63 {
					history.now = history.now.Add(time.Duration(random.IntN(300)) * time.Millisecond)
				}
			}
		}
		for block := range settings.AssociationBlockCount + 2 {
			// the sites are active apart from the burst, so that they stay components
			for range 6 {
				for _, site := range network.siteAddrs {
					if random.IntN(3) == 0 {
						history.now = history.now.Add(1100 * time.Millisecond)
						for _, addr := range site {
							history.activity(addr)
						}
					}
				}
				history.pass()
			}
			history.now = history.now.Add(1100 * time.Millisecond)
			fillBlock(block)
			history.pass()
			for range 4 {
				history.now = history.now.Add(1100 * time.Millisecond)
				for _, addr := range network.siteAddrs[random.IntN(len(network.siteAddrs))] {
					history.activity(addr)
				}
				history.pass()
			}
			blocks := history.assoc.blocks
			newestBlock := blocks[len(blocks)-1]
			if len(newestBlock.addrs) != settings.MaxEntityCount || len(newestBlock.coCounts) != settings.MaxAssociationCount {
				t.Fatalf("block %d has %d entities and %d pairs, want the bounds", block, len(newestBlock.addrs), len(newestBlock.coCounts))
			}
			history.now = history.now.Add(settings.AssociationBlockDuration)
		}
		if len(history.assoc.blocks) != settings.AssociationBlockCount {
			t.Fatalf("%d blocks, want %d", len(history.assoc.blocks), settings.AssociationBlockCount)
		}
		history.shed()
		history.assoc.dirty = true
		history.pass()
		for _, site := range network.siteAddrs {
			for _, addr := range site {
				history.activity(addr)
			}
			history.pass()
		}
		if history.keptCount < history.passCount/2 || history.keptClusterCount == 0 {
			t.Fatalf("%d passes: %d continued from the last, %d kept clusters", history.passCount, history.keptCount, history.keptClusterCount)
		}
	}
}

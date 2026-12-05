package connect

// What a clustering pass keeps for the next one: how little a pass does when little
// changed, when the kept parts are dropped, what they cost in memory, and the same
// through the real entry points. Each pass also compares with the old pass (see
// ip_assoc_same_result_test.go).

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// newIpAssocSites fills every block of a history with the same sites. The addresses of
// a site are active together, and no two sites are active at once, so each site is a
// component of its own.
func newIpAssocSites(t testing.TB, siteCount int, siteAddrCount int) (*ipAssocHistory, [][]netip.Addr) {
	t.Helper()
	settings := DefaultIpAssocSettings()
	history := newIpAssocHistory(t, "sites", 1, settings)
	sites := [][]netip.Addr{}
	for site := range siteCount {
		addrs := []netip.Addr{}
		for i := range siteAddrCount {
			addrs = append(addrs, netip.AddrFrom4([4]byte{198, 18, byte(site), byte(i)}))
		}
		sites = append(sites, addrs)
	}
	for range settings.AssociationBlockCount {
		for _, addrs := range sites {
			history.now = history.now.Add(2 * time.Second)
			for _, addr := range addrs {
				history.activity(addr)
			}
		}
		// the next activity starts the next block
		history.now = history.now.Add(settings.AssociationBlockDuration)
	}
	if len(history.assoc.blocks) != settings.AssociationBlockCount {
		t.Fatalf("%d blocks, want %d", len(history.assoc.blocks), settings.AssociationBlockCount)
	}
	// stay within the newest block from here on
	history.now = history.assoc.blocks[settings.AssociationBlockCount-1].endTime.Add(-200 * time.Second)
	return history, sites
}

// work runs a compared pass and returns what it did: whether it continued from the last
// pass, how many pairs it sorted, and how many components it split.
func (self *ipAssocHistory) work() (kept bool, sortedPairCount int, splitCount int) {
	self.t.Helper()
	self.pass()
	scratch := &self.assoc.scratch
	return scratch.kept, len(scratch.pairs), len(scratch.compInit) - 1
}

// A pass sorts only the pairs of the addresses that were active, splits only their
// components, and reads no ended block.
func TestIpAssocPassDoesOnlyTheChangedWork(t *testing.T) {
	const siteCount, siteAddrCount = 20, 6
	const sitePairCount = siteAddrCount * (siteAddrCount - 1) / 2
	history, sites := newIpAssocSites(t, siteCount, siteAddrCount)

	// the first pass does everything
	kept, sortedPairCount, splitCount := history.work()
	if kept || sortedPairCount != siteCount*sitePairCount || splitCount != siteCount {
		t.Fatalf("first pass: kept %t, sorted %d pairs, split %d components", kept, sortedPairCount, splitCount)
	}
	published := history.assoc.clusters.Load()
	if len(published.members) != siteCount*siteAddrCount {
		t.Fatalf("%d clustered addresses, want %d", len(published.members), siteCount*siteAddrCount)
	}

	for site, addrs := range sites {
		// one site is active
		history.now = history.now.Add(2 * time.Second)
		for _, addr := range addrs {
			history.activity(addr)
		}
		kept, sortedPairCount, splitCount = history.work()
		if !kept || sitePairCount < sortedPairCount || splitCount != 1 {
			t.Fatalf("site %d: kept %t, sorted %d pairs, want at most %d, split %d components, want 1", site, kept, sortedPairCount, sitePairCount, splitCount)
		}
		// one address is active, alone
		history.now = history.now.Add(2 * time.Second)
		history.activity(addrs[0])
		kept, sortedPairCount, splitCount = history.work()
		if !kept || siteAddrCount-1 < sortedPairCount || splitCount != 1 {
			t.Fatalf("site %d: kept %t, sorted %d pairs, want at most %d, split %d components, want 1", site, kept, sortedPairCount, siteAddrCount-1, splitCount)
		}
		// nothing is active
		history.assoc.dirty = true
		kept, sortedPairCount, splitCount = history.work()
		if !kept || sortedPairCount != 0 || splitCount != 0 {
			t.Fatalf("site %d: kept %t, sorted %d pairs, split %d components, want none", site, kept, sortedPairCount, splitCount)
		}
	}

	// a site that joins another makes one component of two, and leaves the rest
	history.now = history.now.Add(2 * time.Second)
	history.activity(sites[0][0])
	history.activity(sites[1][0])
	if kept, _, splitCount = history.work(); !kept || splitCount != 1 {
		t.Fatalf("joined sites: kept %t, split %d components, want 1", kept, splitCount)
	}
}

// A pass that changes no cluster allocates nothing and publishes nothing.
func TestIpAssocPassWithoutChangeAllocatesNothing(t *testing.T) {
	history, sites := newIpAssocSites(t, 20, 6)
	history.pass()
	newestBlock := history.assoc.blocks[len(history.assoc.blocks)-1]
	touch := func() {
		// every address of one site and their pairs, as their activity counts them
		for i, addr := range sites[3] {
			index := newestBlock.indexes[addr]
			newestBlock.counts[index] += 1
			for _, other := range sites[3][:i] {
				newestBlock.coCounts[ipAssocPackIndexPair(index, newestBlock.indexes[other])] += 1
			}
		}
		history.assoc.dirty = true
	}
	touch()
	history.assoc.updateClusters()
	published := history.assoc.clusters.Load()
	allocCount := testing.AllocsPerRun(20, func() {
		touch()
		history.assoc.updateClusters()
	})
	if !raceEnabled && allocCount != 0 {
		t.Fatalf("a pass that changed nothing allocated %v times", allocCount)
	}
	if history.assoc.clusters.Load() != published {
		t.Fatal("a pass that changed nothing published")
	}
}

// A new block drops the kept parts once, and the pass after it continues again.
func TestIpAssocRotationDropsKeptWork(t *testing.T) {
	history, sites := newIpAssocSites(t, 12, 4)
	history.pass()
	for range 2 * history.assoc.settings.AssociationBlockCount {
		history.now = history.now.Add(history.assoc.settings.AssociationBlockDuration)
		history.activity(sites[5][0])
		history.activity(sites[5][1])
		if kept, _, splitCount := history.work(); kept || splitCount == 0 {
			t.Fatalf("after a rotation: kept %t, split %d components", kept, splitCount)
		}
		history.now = history.now.Add(2 * time.Second)
		history.activity(sites[6][0])
		history.activity(sites[6][1])
		if kept, _, splitCount := history.work(); !kept || splitCount != 1 {
			t.Fatalf("second pass after a rotation: kept %t, split %d components, want 1", kept, splitCount)
		}
	}
}

// A shed drops the kept parts, and the pass after it builds from nothing.
func TestIpAssocShedDropsKeptWork(t *testing.T) {
	history, sites := newIpAssocSites(t, 12, 4)
	history.pass()
	history.shed()
	if len(history.assoc.clusters.Load().members) != 0 {
		t.Fatal("clusters survive the shed")
	}
	history.activity(sites[0][0])
	history.activity(sites[0][1])
	if kept, sortedPairCount, splitCount := history.work(); kept || sortedPairCount != 1 || splitCount != 1 {
		t.Fatalf("after a shed: kept %t, sorted %d pairs, split %d components", kept, sortedPairCount, splitCount)
	}
}

// Names that arrive for an address that a pass already read drop the kept parts. Names
// of an address that no pass has read yet do not.
func TestIpAssocLateNameDropsKeptWork(t *testing.T) {
	history, sites := newIpAssocSites(t, 12, 4)
	history.pass()

	// a new address, read without its names
	late := netip.MustParseAddr("198.18.200.1")
	history.addrNames[late] = []string{"late.example"}
	history.holdNames = true
	history.now = history.now.Add(2 * time.Second)
	history.activity(late)
	if kept, _, _ := history.work(); !kept {
		t.Fatal("a new address dropped the kept parts")
	}
	// its names arrive
	history.deliverNames()
	history.assoc.dirty = true
	if kept, _, splitCount := history.work(); kept || splitCount != len(sites) {
		t.Fatalf("late names: kept %t, split %d components, want all %d", kept, splitCount, len(sites))
	}

	// a new address of the same site, with its names at once
	history.holdNames = false
	sibling := netip.MustParseAddr("198.18.200.2")
	history.addrNames[sibling] = []string{"late.example"}
	history.now = history.now.Add(2 * time.Second)
	history.activity(sibling)
	if kept, _, _ := history.work(); !kept {
		t.Fatal("the names of an address that no pass had read dropped the kept parts")
	}
	if addrs := history.assoc.GetClusterAddrs(late); !slices.Equal(addrs, []netip.Addr{late, sibling}) {
		t.Fatalf("the site is %v, want both addresses", addrs)
	}
}

// A new address whose names join two sites that were apart, with both sites' pairs kept
// from ended blocks: the pairs move onto the joined site.
func TestIpAssocNamesJoinKeptSites(t *testing.T) {
	settings := DefaultIpAssocSettings()
	settings.MinMeanAssociation = 0.5
	history := newIpAssocHistory(t, "join", 1, settings)
	addr := func(i int) netip.Addr {
		return netip.AddrFrom4([4]byte{198, 18, 0, byte(i)})
	}
	for i := range 12 {
		history.addrNames[addr(i)] = []string{fmt.Sprintf("site%d.example", i/3)}
	}
	for range 3 {
		for i := range 12 {
			history.activity(addr(i))
			if i%2 == 1 {
				history.now = history.now.Add(700 * time.Millisecond)
			}
		}
		// two more that are a component of their own
		history.now = history.now.Add(2 * time.Second)
		history.activity(addr(200))
		history.activity(addr(201))
		history.pass()
		history.now = history.now.Add(settings.AssociationBlockDuration)
	}
	history.activity(addr(0))
	history.pass()
	for i, c := range []struct {
		names      []string
		splitCount int
	}{
		// the pairs are kept. The clusters are not, so the other component is split too
		{[]string{"site1.example", "site3.example"}, 2},
		{[]string{"site0.example", "site2.example"}, 2},
		// all sites are now one node, which has nothing to split
		{[]string{"site1.example", "site2.example"}, 1},
	} {
		join := addr(100 + i)
		history.addrNames[join] = c.names
		history.activity(join)
		if kept, _, splitCount := history.work(); !kept || splitCount != c.splitCount {
			t.Fatalf("join %d: kept %t, split %d components, want %d", i, kept, splitCount, c.splitCount)
		}
	}
	if addrs := history.assoc.GetClusterAddrs(addr(0)); len(addrs) != 15 {
		t.Fatalf("the joined sites are %v, want all 15 addresses", addrs)
	}
}

// An address can first show up as a pair partner, with no activity of its own in any
// block. If it has names, it joins its site at once, also where no pair says so.
func TestIpAssocNewPartnerJoinsItsSite(t *testing.T) {
	settings := DefaultIpAssocSettings()
	settings.MaxAssociationCount = 1
	history := newIpAssocHistory(t, "partner", 1, settings)
	assoc := history.assoc
	addr := func(i int) netip.Addr {
		return netip.AddrFrom4([4]byte{198, 18, 0, byte(i)})
	}
	// the block's one pair is taken
	history.activity(addr(1))
	history.activity(addr(2))
	history.now = history.now.Add(2 * time.Second)
	history.addrNames[addr(3)] = []string{"site.example"}
	history.activity(addr(3))
	history.pass()

	// what addActivity does when the partner's own activity was in a block that is gone
	partner := func(addr netip.Addr, partner netip.Addr, names []string) {
		block := assoc.blocks[0]
		block.counts[block.indexes[addr]] += 1
		assoc.baseNames[partner] = names
		if _, ok := block.index(partner, settings.MaxEntityCount); !ok {
			t.Fatal("the block has no room for the partner")
		}
		assoc.dirty = true
		history.addrs = append(history.addrs, partner)
	}
	partner(addr(1), addr(4), []string{"site.example"})
	if kept, _, _ := history.work(); !kept {
		t.Fatal("a new partner dropped the kept parts")
	}
	if addrs := assoc.GetClusterAddrs(addr(3)); !slices.Equal(addrs, []netip.Addr{addr(3), addr(4)}) {
		t.Fatalf("the site is %v, want the active address and the partner", addrs)
	}
	// and one more, now that the site is a cluster
	partner(addr(1), addr(7), []string{"site.example"})
	history.pass()
	if addrs := assoc.GetClusterAddrs(addr(3)); !slices.Equal(addrs, []netip.Addr{addr(3), addr(4), addr(7)}) {
		t.Fatalf("the site is %v, want the active address and both partners", addrs)
	}

	// two partners of a site that has no activity at all
	partner(addr(1), addr(5), []string{"idle.example"})
	history.pass()
	partner(addr(1), addr(6), []string{"idle.example"})
	history.pass()
	if addrs := assoc.GetClusterAddrs(addr(5)); !slices.Equal(addrs, []netip.Addr{addr(5), addr(6)}) {
		t.Fatalf("the idle site is %v, want both partners", addrs)
	}
}

// A pass that ended early leaves nothing that the next one continues from.
func TestIpAssocAbortedPassDropsKeptWork(t *testing.T) {
	for errCount := 1; errCount < 40; errCount += 1 {
		history, sites := newIpAssocSites(t, 12, 4)
		history.pass()
		for _, addr := range sites[0] {
			history.activity(addr)
		}
		history.abortedPass(errCount)
		aborted := !history.assoc.scratch.complete
		if kept, _, _ := history.work(); kept == aborted {
			t.Fatalf("aborted at check %d (%t): the next pass continued %t", errCount, aborted, kept)
		}
		for _, addr := range sites[1] {
			history.activity(addr)
		}
		history.pass()
	}
}

// A publication that no pass built is never kept from, even one that says the same.
func TestIpAssocForeignPublicationIsNotKept(t *testing.T) {
	history, sites := newIpAssocSites(t, 6, 3)
	history.pass()
	members := map[netip.Addr][]netip.Addr{}
	for addr, addrs := range history.assoc.clusters.Load().members {
		addrs := slices.Clone(addrs)
		slices.Reverse(addrs)
		members[addr] = addrs
	}
	history.publish(members)
	version := history.assoc.ClusterVersion()
	for _, addrs := range sites {
		history.now = history.now.Add(2 * time.Second)
		for _, addr := range addrs {
			history.activity(addr)
		}
		if _, _, splitCount := history.work(); splitCount != len(sites) {
			t.Fatalf("split %d components, want all %d", splitCount, len(sites))
		}
	}
	if history.assoc.ClusterVersion() != version {
		t.Fatal("the same clusters were published again")
	}
}

// The pair sum wraps as it did: two ended blocks whose counts add up to nothing hold no
// edge, and one more observation brings it back.
func TestIpAssocPairCountsWrapAsBefore(t *testing.T) {
	settings := DefaultIpAssocSettings()
	settings.MinMeanAssociation = 0
	history := newIpAssocHistory(t, "wrap", 1, settings)
	a := netip.MustParseAddr("198.18.0.1")
	b := netip.MustParseAddr("198.18.0.2")
	for range 2 {
		history.activity(a)
		history.activity(b)
		block := history.assoc.blocks[len(history.assoc.blocks)-1]
		block.coCounts[ipAssocPackIndexPair(block.indexes[a], block.indexes[b])] = 1 << 31
		history.now = history.now.Add(settings.AssociationBlockDuration)
	}
	history.activity(netip.MustParseAddr("198.18.0.3"))
	history.pass()
	if addrs := history.assoc.GetClusterAddrs(a); len(addrs) != 0 {
		t.Fatalf("counts that wrap to nothing made the cluster %v", addrs)
	}
	history.now = history.now.Add(2 * time.Second)
	history.activity(a)
	history.activity(b)
	history.pass()
	if addrs := history.assoc.GetClusterAddrs(a); len(addrs) != 2 {
		t.Fatalf("cluster %v, want both addresses", addrs)
	}
}

// referenceIpAssocScratchBytes is the storage of the old pass's slices.
func referenceIpAssocScratchBytes(s *referenceIpAssocScratch) int64 {
	return sliceCapacityBytes(s.addrs) + sliceCapacityBytes(s.counts) +
		sliceCapacityBytes(s.baseNames) + sliceCapacityBytes(s.pairs) + sliceCapacityBytes(s.remap) +
		sliceCapacityBytes(s.parent) + sliceCapacityBytes(s.nodeIds) + sliceCapacityBytes(s.nodeCounts) +
		sliceCapacityBytes(s.nodeMemberInit) + sliceCapacityBytes(s.nodeMembers) + sliceCapacityBytes(s.memberFill) +
		sliceCapacityBytes(s.compParent) + sliceCapacityBytes(s.compSizes) + sliceCapacityBytes(s.compIds) +
		sliceCapacityBytes(s.compInit) + sliceCapacityBytes(s.compNodes) + sliceCapacityBytes(s.degrees) +
		sliceCapacityBytes(s.adjInit) + sliceCapacityBytes(s.adjNodes) + sliceCapacityBytes(s.adjPs) +
		sliceCapacityBytes(s.splitInCluster) + sliceCapacityBytes(s.splitSums)
}

// The kept parts fit in what the old pass's raw pair list took. The workspace is no
// larger than before, whether the pairs repeat in every block or never do, with names
// and without.
func TestIpAssocKeptWorkTakesNoMoreMemory(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("workspace sizes skipped in -short and under -race")
	}
	for _, c := range []struct {
		label string
		// addresses and pairs per block
		addrCount, pairCount int
		// whether each block has addresses of its own
		distinct bool
		// whether every address is active in every pass
		allActive bool
		// whether every address has a name of its own
		named bool
	}{
		{"typical", 40, 120, false, false, false},
		{"typical, all active", 40, 120, false, true, false},
		{"typical, own addresses", 40, 120, true, false, false},
		{"typical, names", 40, 120, false, false, true},
		{"busy", 400, 3000, false, false, false},
		{"busy, own addresses", 400, 3000, true, false, false},
		{"busy, own addresses, names", 400, 3000, true, false, true},
		{"bounds", 2048, 16384, false, false, false},
		{"bounds, all active", 2048, 16384, false, true, false},
		{"bounds, own addresses", 2048, 16384, true, false, false},
		{"bounds, own addresses, all active", 2048, 16384, true, true, false},
		{"bounds, own addresses, all active, names", 2048, 16384, true, true, true},
	} {
		settings := DefaultIpAssocSettings()
		history := newIpAssocHistory(t, c.label, 1, settings)
		assoc := history.assoc
		const stepCount = 16
		for b := range 2 * settings.AssociationBlockCount {
			block := assoc.blockWithLock(history.now)
			history.now = history.now.Add(settings.AssociationBlockDuration)
			indexes := []uint16{}
			for i := range c.addrCount {
				addr := netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})
				if c.distinct {
					addr = netip.AddrFrom4([4]byte{10, byte(1 + b), byte(i >> 8), byte(i)})
				}
				index, _ := block.index(addr, settings.MaxEntityCount)
				indexes = append(indexes, index)
				if c.named && assoc.baseNames[addr] == nil {
					assoc.baseNames[addr] = []string{addr.String() + ".example"}
				}
			}
			// the block fills in steps with a pass after each
			for step := range stepCount {
				for i := c.pairCount * step / stepCount; i < c.pairCount*(step+1)/stepCount; i += 1 {
					a := indexes[i%c.addrCount]
					b := indexes[(i%c.addrCount+1+i/c.addrCount)%c.addrCount]
					block.counts[a] += 1
					block.counts[b] += 1
					block.coCounts[ipAssocPackIndexPair(a, b)] += 1
				}
				if c.allActive {
					for _, index := range indexes {
						block.counts[index] += 1
					}
				}
				assoc.dirty = true
				if step == stepCount-1 {
					history.reference.updateClusters(assoc)
				}
				assoc.updateClusters()
			}
			if len(block.coCounts) != c.pairCount {
				t.Fatalf("%s: %d pairs in the block, want %d", c.label, len(block.coCounts), c.pairCount)
			}
		}
		history.compareWork()
		before := referenceIpAssocScratchBytes(&history.reference.scratch)
		after := assoc.MemoryOwnerCensus().KnownScratchSliceBytes
		t.Logf("%s: workspace %d bytes, was %d (%+.1f%%)", c.label, after, before, 100*(float64(after)/float64(before)-1))
		if before < after {
			t.Errorf("%s: workspace %d bytes, was %d", c.label, after, before)
		}
	}
}

// Real activity through the packet entry points, on a virtual clock, with names that
// arrive after a pass already read their address.
func TestIpAssocPassSameAsReferenceOnRealActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		settings := DefaultIpAssocSettings()
		settings.AssociationBlockDuration = 60 * time.Second
		settings.MinMeanAssociation = 0.6
		// the test runs the passes
		settings.ClusterEpoch = 10000 * time.Hour

		history := newIpAssocHistory(t, "real", 1, settings)
		assoc := NewIpAssoc(ctx, settings)
		history.assoc = assoc
		network := history.newNetwork(10, 8, 0.7)
		lateCount := 0
		lookup := &ipAssocLateLookup{names: history.addrNames, beforeAnswer: func() {
			// the address was counted and has no names yet. A pass reads it now
			if lateCount += 1; lateCount%3 == 0 {
				history.pass()
			}
		}}
		assoc.SetServerNameLookup(lookup)

		for step := range 600 {
			site := network.siteAddrs[history.random.IntN(len(network.siteAddrs))]
			for _, addr := range site {
				if !history.seenAddrs[addr] {
					history.seenAddrs[addr] = true
					history.addrs = append(history.addrs, addr)
				}
				if history.random.IntN(2) == 0 {
					assoc.AddEgressPacket(&IpPath{DestinationIp: addr.AsSlice()})
				} else {
					assoc.AddIngressPacket(&IpPath{SourceIp: addr.AsSlice()})
				}
			}
			history.pass()
			time.Sleep(time.Duration(100+history.random.IntN(1500)) * time.Millisecond)
			if step == 400 {
				history.shed()
			}
			if step%50 == 0 {
				history.addSite(network, 1+history.random.IntN(6), 0.7)
			}
		}
		if lateCount < 10 || history.keptCount < history.passCount/4 {
			t.Fatalf("%d lookups, %d of %d passes continued", lateCount, history.keptCount, history.passCount)
		}
		assoc.Close()
		synctest.Wait()
		if census := assoc.MemoryOwnerCensus(); census != (IpAssocOwnerCensus{}) {
			t.Fatalf("a closed association still holds %+v", census)
		}
	})
}

// ipAssocLateLookup answers only after beforeAnswer has run.
type ipAssocLateLookup struct {
	names        map[netip.Addr][]string
	beforeAnswer func()
}

func (self *ipAssocLateLookup) ServerNames(ip string) []string {
	names := self.names[netip.MustParseAddr(ip)]
	if names != nil {
		self.beforeAnswer()
	}
	return names
}

// Packets, passes, sheds, the census and readers at once. Afterwards the state is the
// one that the old pass gives. This is for the race detector.
func TestIpAssocKeptWorkConcurrent(t *testing.T) {
	settings := DefaultIpAssocSettings()
	settings.ActivityGranule = 100 * time.Microsecond
	settings.PacketAssociationTime = 2 * time.Millisecond
	settings.AssociationBlockDuration = 20 * time.Millisecond
	settings.AssociationBlockCount = 3
	settings.MinMeanAssociation = 0.3
	settings.ClusterEpoch = time.Millisecond
	assoc := NewIpAssoc(t.Context(), settings)
	defer assoc.Close()
	names := map[string][]string{}
	addrs := []netip.Addr{}
	for i := range 60 {
		addr := netip.AddrFrom4([4]byte{198, 18, 0, byte(i)})
		addrs = append(addrs, addr)
		if i%4 == 0 {
			names[addr.String()] = []string{fmt.Sprintf("site%d.example", i%7), fmt.Sprintf("site%d.example", i%5)}
		}
	}
	assoc.SetServerNameLookup(&testingServerNameLookup{serverNames: names})

	var wait sync.WaitGroup
	for worker := range 4 {
		wait.Go(func() {
			for i := range 4000 {
				addr := addrs[(i*(worker+1)+worker*13)%len(addrs)]
				assoc.AddEgressPacket(&IpPath{DestinationIp: addr.AsSlice()})
				if i%100 == 0 {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
	wait.Go(func() {
		for i := range 400 {
			assoc.updateClusters()
			if i%80 == 79 {
				assoc.ShedMemory()
			}
			time.Sleep(50 * time.Microsecond)
		}
	})
	wait.Go(func() {
		for i := range 4000 {
			addr := addrs[i%len(addrs)]
			version, members := assoc.clusterMembers(addr)
			if 0 < len(members) && !slices.Contains(members, addr) {
				t.Errorf("version %d: %s is not in its own cluster %v", version, addr, members)
				return
			}
			if !slices.IsSortedFunc(members, func(a netip.Addr, b netip.Addr) int { return a.Compare(b) }) {
				t.Errorf("version %d: the cluster of %s is not in order: %v", version, addr, members)
				return
			}
			assoc.GetClusterAddrs(addr)
			assoc.MemoryOwnerCensus()
		}
	})
	wait.Wait()

	// the matrix is still now. One more pass and the old one agree
	assoc.Close()
	reference := newReferenceIpAssoc()
	still := &IpAssoc{
		ctx:        context.Background(),
		settings:   settings,
		lastActive: map[netip.Addr]time.Time{},
		baseNames:  map[netip.Addr][]string{},
	}
	still.clusters.Store(&ipAssocClusters{members: map[netip.Addr][]netip.Addr{}})
	still.SetServerNameLookup(&testingServerNameLookup{serverNames: names})
	for i := range 500 {
		still.AddEgressPacket(&IpPath{DestinationIp: addrs[i*7%len(addrs)].AsSlice()})
		if i%50 == 0 {
			time.Sleep(time.Millisecond)
		}
		reference.updateClusters(still)
		still.updateClusters()
		got, want := still.clusters.Load(), reference.clusters
		if got.version != want.version || !referenceIpAssocClustersEqual(got.members, want.members) {
			t.Fatalf("step %d: version %d %v, want %d %v", i, got.version, got.members, want.version, want.members)
		}
	}
}

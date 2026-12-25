package connect

// Memory-pressure regression tests for IpAssoc.
//
// The risk shape on a memory-constrained host (the iOS network extension runs under a
// 24MiB Go memory limit) is the matrix at its caps: before the dense block storage,
// bounded pair fan-out, reusable clustering scratch, and component bound, a saturated
// default matrix held ~30MiB live, allocated ~82MiB per dirty clustering epoch, and an
// in-flight pass kept churning for ~10s after Close. These tests pin the saturated
// cost so it cannot regress.

import (
	"context"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func testingIpAssocFeed(ipAssoc *IpAssoc, i int) {
	ipAssoc.AddEgressPacket(&IpPath{
		Version:       4,
		Protocol:      IpProtocolUdp,
		DestinationIp: netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).AsSlice(),
	})
}

// testingIpAssocAdvance ages the matrix by duration, in place of a wait. The end of a
// block and the last activity of each entity are all it knows of time.
func testingIpAssocAdvance(ipAssoc *IpAssoc, duration time.Duration) {
	ipAssoc.stateLock.Lock()
	defer ipAssoc.stateLock.Unlock()
	for _, block := range ipAssoc.blocks {
		block.endTime = block.endTime.Add(-duration)
	}
	for addr, last := range ipAssoc.lastActive {
		ipAssoc.lastActive[addr] = last.Add(-duration)
	}
}

// TestIpAssocSaturationMemoryPressure drives the matrix to its per-block caps across
// the full block history — clique bursts of MaxEntityCount entities per block — while
// keeping the clustering epoch dirty, and bounds what saturation may cost. The test
// ends each block itself, so a slow burst stays in its block and the history holds
// exactly the blocks that were filled:
//
//   - the run loop's own passes keep clustering while the history fills and is full
//   - every block respects its structural caps (entities, pairs)
//   - retained heap stays bounded (skipped under -race, which inflates memory)
//   - a dirty clustering epoch allocates a bounded amount (scratch is reused)
//   - Close drops the matrix promptly and the run goroutine exits (no post-Close
//     churn tail)
func TestIpAssocSaturationMemoryPressure(t *testing.T) {
	if testing.Short() {
		t.Skip("memory pressure saturation test skipped in -short")
	}

	const retainedBudgetBytes = 16 * 1024 * 1024 // measured ~11.6MiB after the rework; ~30MiB before (and that under-filled the caps)
	const epochBudgetBytes = 8 * 1024 * 1024     // measured ~0.2MiB/epoch after the rework; ~82MiB before
	const mibBytes = float64(1024 * 1024)

	baselineMemory := heapAndStackInuse()
	baselineGoroutines := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultIpAssocSettings()
	// a block and the association window are far longer than the test runs, so both end
	// only where testingIpAssocAdvance ends them; granule small so every feed counts
	settings.AssociationBlockDuration = 1 * time.Hour
	settings.ActivityGranule = 1 * time.Millisecond
	settings.PacketAssociationTime = 10 * time.Minute
	settings.ClusterEpoch = 100 * time.Millisecond

	ipAssoc := NewIpAssoc(ctx, settings)
	defer ipAssoc.Close()

	// waits until a pass of the run loop has read all activity so far and is over
	waitForPass := func() {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ipAssoc.isDirty(); time.Sleep(time.Millisecond) {
			if deadline.Before(time.Now()) {
				t.Fatal("the run loop stopped clustering")
			}
		}
		// a pass holds the lock until its clusters are published
		ipAssoc.scratchLock.Lock()
		defer ipAssoc.scratchLock.Unlock()
	}

	// an isolated co-active pair, fed before the saturation cliques and outside their
	// association window: it must still cluster, which proves the clustering passes
	// keep running (and keep working) while the degenerate components are skipped
	pairA := netip.AddrFrom4([4]byte{10, 99, 99, 1})
	pairB := netip.AddrFrom4([4]byte{10, 99, 99, 2})
	ipAssoc.AddEgressPacket(&IpPath{Version: 4, Protocol: IpProtocolUdp, DestinationIp: pairA.AsSlice()})
	ipAssoc.AddEgressPacket(&IpPath{Version: 4, Protocol: IpProtocolUdp, DestinationIp: pairB.AsSlice()})
	waitForPass()
	testingIpAssocAdvance(ipAssoc, settings.PacketAssociationTime+100*time.Millisecond)

	// fill each block with a clique burst at the entity cap. A new block makes the next
	// pass cluster the whole history again, the pair included
	for block := range settings.AssociationBlockCount {
		for i := range settings.MaxEntityCount {
			testingIpAssocFeed(ipAssoc, block*settings.MaxEntityCount+i)
		}
		waitForPass()
		testingIpAssocAdvance(ipAssoc, settings.AssociationBlockDuration)
	}

	// the isolated pair clustered; the saturated cliques were skipped as degenerate
	if len(ipAssoc.GetClusterAddrs(pairA)) != 2 {
		t.Fatalf("isolated pair cluster = %v, want the pair (clustering must keep running under saturation)", ipAssoc.GetClusterAddrs(pairA))
	}
	if 0 < len(ipAssoc.GetClusterAddrs(netip.AddrFrom4([4]byte{10, 0, 0, 1}))) {
		t.Fatal("a saturated clique entity clustered; degenerate components should be skipped")
	}

	// the history is full, and every block is exactly at its structural caps
	func() {
		ipAssoc.stateLock.Lock()
		defer ipAssoc.stateLock.Unlock()
		if len(ipAssoc.blocks) != settings.AssociationBlockCount {
			t.Fatalf("blocks = %d after saturation, want the full history of %d", len(ipAssoc.blocks), settings.AssociationBlockCount)
		}
		for _, block := range ipAssoc.blocks {
			if len(block.addrs) != settings.MaxEntityCount {
				t.Fatalf("block entities = %d, want the cap %d", len(block.addrs), settings.MaxEntityCount)
			}
			if len(block.coCounts) != settings.MaxAssociationCount {
				t.Fatalf("block pairs = %d, want the cap %d", len(block.coCounts), settings.MaxAssociationCount)
			}
		}
	}()

	// keep the matrix dirty across epochs and measure the per-epoch allocation churn
	// (the first epoch also fills the reusable scratch, so the retained measurement
	// below covers it)
	var m0 runtime.MemStats
	runtime.ReadMemStats(&m0)
	epochs := 10
	for range epochs {
		testingIpAssocFeed(ipAssoc, 0)
		time.Sleep(settings.ClusterEpoch + 20*time.Millisecond)
	}
	var m1 runtime.MemStats
	runtime.ReadMemStats(&m1)
	perEpoch := (m1.TotalAlloc - m0.TotalAlloc) / uint64(epochs)
	t.Logf("saturated dirty epoch: %.2fMiB allocated", float64(perEpoch)/mibBytes)
	// -race instruments allocations, so byte bounds only hold without it
	if !raceEnabled && epochBudgetBytes < perEpoch {
		t.Fatalf("saturated dirty epoch allocates %.1fMiB, budget %.0fMiB",
			float64(perEpoch)/mibBytes, float64(epochBudgetBytes)/mibBytes)
	}

	// retained covers the blocks, activity/name maps, and the reusable scratch
	retained := heapAndStackInuse()
	t.Logf("saturated retained: %.2fMiB over a %.2fMiB baseline", float64(retained)/mibBytes, float64(baselineMemory)/mibBytes)
	if !raceEnabled && baselineMemory+retainedBudgetBytes < retained {
		t.Fatalf("saturated retained heap+stack = %.1fMiB over a %.1fMiB baseline, budget %.0fMiB",
			float64(retained)/mibBytes, float64(baselineMemory)/mibBytes, float64(retainedBudgetBytes)/mibBytes)
	}

	// teardown: the matrix drops, the run goroutine exits, and allocation churn stops
	ipAssoc.Close()
	blocksDropped := func() bool {
		ipAssoc.stateLock.Lock()
		defer ipAssoc.stateLock.Unlock()
		return ipAssoc.blocks == nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for !blocksDropped() && time.Now().Before(deadline) {
		select {
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !blocksDropped() {
		t.Fatal("the matrix was not dropped after Close")
	}
	for runtime.NumGoroutine() > baselineGoroutines && time.Now().Before(deadline) {
		select {
		case <-time.After(50 * time.Millisecond):
		}
	}
	var m2 runtime.MemStats
	runtime.ReadMemStats(&m2)
	time.Sleep(1 * time.Second)
	var m3 runtime.MemStats
	runtime.ReadMemStats(&m3)
	// no clustering tail: after the drop, at most stray test noise allocates
	if tail := m3.TotalAlloc - m2.TotalAlloc; !raceEnabled && 1024*1024 < tail {
		t.Fatalf("allocation continued after Close: %.1fMiB in 1s", float64(tail)/mibBytes)
	}
	// the dropped matrix is collectable: live heap returns near the baseline
	afterClose := heapAndStackInuse()
	t.Logf("after Close: %.2fMiB", float64(afterClose)/mibBytes)
	if !raceEnabled && baselineMemory+4*1024*1024 < afterClose {
		t.Fatalf("heap after Close = %.1fMiB over a %.1fMiB baseline; the matrix should be dropped",
			float64(afterClose)/mibBytes, float64(baselineMemory)/mibBytes)
	}
}

// TestIpAssocPairPartnerCap: a burst of n concurrently active entities mints at most
// n*MaxPairPartnersPerActivity pairs (a bounded sample), not the n^2/2 clique.
func TestIpAssocPairPartnerCap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultIpAssocSettings()
	settings.ActivityGranule = 1 * time.Millisecond
	settings.PacketAssociationTime = 10 * time.Second
	settings.ClusterEpoch = 60 * time.Second
	settings.MaxPairPartnersPerActivity = 4

	ipAssoc := NewIpAssoc(ctx, settings)
	defer ipAssoc.Close()

	const n = 100
	for i := range n {
		testingIpAssocFeed(ipAssoc, i)
	}

	func() {
		ipAssoc.stateLock.Lock()
		defer ipAssoc.stateLock.Unlock()
		pairs := len(ipAssoc.blocks[0].coCounts)
		if pairs == 0 {
			t.Fatal("no pairs recorded")
		}
		if n*settings.MaxPairPartnersPerActivity < pairs {
			t.Fatalf("pairs = %d, want at most n*k = %d (clique would be %d)",
				pairs, n*settings.MaxPairPartnersPerActivity, n*(n-1)/2)
		}
	}()
}

// No ledger charges the matrix, so a pause in the traffic drops it without memory
// pressure (ShedQuietMemory), while what is registered for pressure alone stays, on
// the low-memory tier's limits and on the full ones. A closed assoc is registered for
// neither.
func TestIpAssocQuietShedDropsTheMatrixAlone(t *testing.T) {
	low, full := DefaultIpAssocSettings(), DefaultIpAssocSettings()
	low.AssociationBlockCount, low.MaxEntityCount, low.MaxAssociationCount = 4, 512, 4096
	full.AssociationBlockCount, full.MaxEntityCount, full.MaxAssociationCount = 8, 2048, 16384
	for _, settings := range []*IpAssocSettings{low, full} {
		var pressureSheds atomic.Int32
		unregister := AddMemoryShedder(func() { pressureSheds.Add(1) })
		defer unregister()
		settings.ActivityGranule = 1 * time.Millisecond
		settings.PacketAssociationTime = 10 * time.Second
		settings.ClusterEpoch = 60 * time.Second
		ipAssoc := NewIpAssoc(t.Context(), settings)
		defer ipAssoc.Close()
		for i := range settings.MaxEntityCount {
			testingIpAssocFeed(ipAssoc, i)
		}
		ipAssoc.updateClusters()
		held := func() (blockCount int, activityCount int) {
			ipAssoc.stateLock.Lock()
			defer ipAssoc.stateLock.Unlock()
			return len(ipAssoc.blocks), len(ipAssoc.lastActive) + len(ipAssoc.baseNames)
		}
		if blockCount, activityCount := held(); blockCount == 0 || activityCount == 0 {
			t.Fatalf("the matrix holds %d blocks and %d addresses before the pause", blockCount, activityCount)
		}

		ShedQuietMemory()

		if blockCount, activityCount := held(); 0 < blockCount || 0 < activityCount {
			t.Fatalf("a pause kept %d blocks and %d addresses of the matrix", blockCount, activityCount)
		}
		if count := pressureSheds.Load(); count != 0 {
			t.Fatalf("a pause ran %d shedders of memory pressure", count)
		}

		pressureCount, quietCount := len(memoryShedders.Get()), len(quietMemoryShedders.Get())
		ipAssoc.Close()
		for deadline := time.Now().Add(30 * time.Second); pressureCount <= len(memoryShedders.Get()) || quietCount <= len(quietMemoryShedders.Get()); time.Sleep(time.Millisecond) {
			if deadline.Before(time.Now()) {
				t.Fatal("a closed assoc is still registered to shed")
			}
		}
	}
}

// TestIpAssocShedMemory: the host memory-pressure hook drops the matrix and publishes
// empty clusters (with a version bump so consumers re-evaluate), and the assoc keeps
// working afterward.
func TestIpAssocShedMemory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultIpAssocSettings()
	settings.ActivityGranule = 1 * time.Millisecond
	settings.PacketAssociationTime = 10 * time.Second
	settings.ClusterEpoch = 60 * time.Second

	ipAssoc := NewIpAssoc(ctx, settings)
	defer ipAssoc.Close()

	testingIpAssocFeed(ipAssoc, 1)
	testingIpAssocFeed(ipAssoc, 2)
	ipAssoc.updateClusters()
	if len(ipAssoc.GetClusterAddrs(netip.AddrFrom4([4]byte{10, 0, 0, 1}))) == 0 {
		t.Fatal("expected a cluster before shed")
	}
	version := ipAssoc.ClusterVersion()

	ipAssoc.ShedMemory()

	if 0 < len(ipAssoc.GetClusterAddrs(netip.AddrFrom4([4]byte{10, 0, 0, 1}))) {
		t.Fatal("clusters survive shed")
	}
	if ipAssoc.ClusterVersion() == version {
		t.Fatal("shed must bump the cluster version so consumers re-evaluate")
	}
	func() {
		ipAssoc.stateLock.Lock()
		defer ipAssoc.stateLock.Unlock()
		if ipAssoc.blocks != nil {
			t.Fatal("blocks survive shed")
		}
		if 0 < len(ipAssoc.baseNames) || 0 < len(ipAssoc.lastActive) {
			t.Fatal("activity state survives shed")
		}
	}()

	// the matrix rebuilds from new activity
	testingIpAssocFeed(ipAssoc, 3)
	testingIpAssocFeed(ipAssoc, 4)
	ipAssoc.updateClusters()
	if len(ipAssoc.GetClusterAddrs(netip.AddrFrom4([4]byte{10, 0, 0, 3}))) == 0 {
		t.Fatal("expected a cluster to rebuild after shed")
	}
}

// TestIpAssocCloseDropsMatrix: teardown (Close or parent ctx cancel) drops the matrix
// via the run loop's exit path.
func TestIpAssocCloseDropsMatrix(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultIpAssocSettings()
	settings.ActivityGranule = 1 * time.Millisecond
	settings.ClusterEpoch = 20 * time.Millisecond

	ipAssoc := NewIpAssoc(ctx, settings)
	for i := range 10 {
		testingIpAssocFeed(ipAssoc, i)
	}
	ipAssoc.Close()

	dropped := func() bool {
		ipAssoc.stateLock.Lock()
		defer ipAssoc.stateLock.Unlock()
		return ipAssoc.blocks == nil
	}
	deadline := time.Now().Add(5 * time.Second)
	for !dropped() && time.Now().Before(deadline) {
		select {
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !dropped() {
		t.Fatal("the matrix was not dropped after Close; blocks remain")
	}
}

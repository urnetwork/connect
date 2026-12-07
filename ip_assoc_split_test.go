package connect

// The split alone, next to the old one (see ip_assoc_reference_test.go), on the same
// edges: the same cluster, the same order of removal, and the same sums to the bit.

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

// ipAssocSplitPair is one set of edges for the split and for the old split.
type ipAssocSplitPair struct {
	scratch   *ipAssocScratch
	reference *referenceIpAssocScratch
}

// newIpAssocSplitPair takes the edges as a symmetric matrix. 0 is no edge.
func newIpAssocSplitPair(ps [][]float64) *ipAssocSplitPair {
	nodeCounts := make([]uint64, len(ps))
	adjInit := []int32{0}
	adjNodes := []uint32{}
	adjPs := []float64{}
	for _, nodePs := range ps {
		for neighbor, p := range nodePs {
			if p != 0 {
				adjNodes = append(adjNodes, uint32(neighbor))
				adjPs = append(adjPs, p)
			}
		}
		adjInit = append(adjInit, int32(len(adjNodes)))
	}
	return &ipAssocSplitPair{
		scratch:   &ipAssocScratch{nodeCounts: nodeCounts, adjInit: adjInit, adjNodes: adjNodes, adjPs: adjPs},
		reference: &referenceIpAssocScratch{nodeCounts: nodeCounts, adjInit: adjInit, adjNodes: adjNodes, adjPs: adjPs},
	}
}

// compare splits a pool until no more comes off, as a pass does.
func (self *ipAssocSplitPair) compare(t *testing.T, label string, minMeanAssociation float64) {
	t.Helper()
	pool := []uint32{}
	for node := range self.scratch.nodeCounts {
		pool = append(pool, uint32(node))
	}
	wantPool := slices.Clone(pool)
	for 2 <= len(pool) {
		cluster, rest := splitIpAssocCluster(self.scratch, pool, minMeanAssociation)
		wantCluster, wantRest := referenceSplitIpAssocCluster(self.reference, wantPool, minMeanAssociation)
		if !slices.Equal(cluster, wantCluster) || !slices.Equal(rest, wantRest) {
			t.Fatalf("%s: split into %v and %v, want %v and %v", label, cluster, rest, wantCluster, wantRest)
		}
		for node, sum := range self.scratch.splitSums {
			if math.Float64bits(sum) != math.Float64bits(self.reference.splitSums[node]) {
				t.Fatalf("%s: node %d ends with sum %v, want %v", label, node, sum, self.reference.splitSums[node])
			}
			if self.scratch.splitInCluster[node] {
				t.Fatalf("%s: node %d is left marked", label, node)
			}
		}
		if len(rest) == len(pool) {
			return
		}
		pool, wantPool = rest, wantRest
	}
}

// Two sums can differ in the last bit and have the same mean. Then the first member is
// the one to remove, not the one with the lower sum.
func TestSplitIpAssocClusterTakesTheFirstOfEqualMeans(t *testing.T) {
	foundCount := 0
	for i := range 1000 {
		low := 0.75 + float64(i)/4001
		high := math.Nextafter(low, 1)
		// four members, so each sum divides by three
		if low/3 != high/3 {
			continue
		}
		foundCount += 1
		pair := newIpAssocSplitPair([][]float64{
			{0, 0, high, 0},
			{0, 0, 0, low},
			{high, 0, 0, 0},
			{0, low, 0, 0},
		})
		_, rest := splitIpAssocCluster(pair.scratch, []uint32{0, 1, 2, 3}, 2)
		if rest[0] != 0 {
			t.Fatalf("sums %v and %v: member %d was removed first, want 0", high, low, rest[0])
		}
		pair.compare(t, fmt.Sprintf("sums %v and %v", high, low), 2)
		pair.compare(t, fmt.Sprintf("sums %v and %v", high, low), 0.3)
	}
	if foundCount == 0 {
		t.Fatal("no two sums with the same mean")
	}
}

// Random edges, with few distinct values so that many sums tie.
func TestSplitIpAssocClusterSameAsReference(t *testing.T) {
	for seed := range 3000 {
		// a fixed seed, so that a failing graph can be split again
		random := rand.New(rand.NewPCG(uint64(seed), 0x5b11))
		nodeCount := 2 + random.IntN(40)
		edgeRate := random.Float64()
		maxCount := 1 + random.IntN(20)
		ps := make([][]float64, nodeCount)
		for node := range ps {
			ps[node] = make([]float64, nodeCount)
		}
		for a := range nodeCount {
			for b := range a {
				if random.Float64() < edgeRate {
					count := 1 + random.IntN(maxCount)
					p := min(float64(1+random.IntN(2*count))/float64(count), 1)
					ps[a][b], ps[b][a] = p, p
				}
			}
		}
		pair := newIpAssocSplitPair(ps)
		for _, minMeanAssociation := range []float64{0, 0.3, 0.9, 1} {
			pair.compare(t, fmt.Sprintf("seed %d threshold %v", seed, minMeanAssociation), minMeanAssociation)
		}
	}
}

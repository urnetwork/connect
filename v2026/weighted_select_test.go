package connect

import (
	"slices"
	"testing"

	mathrand "math/rand/v2"
)

const weightedSelectTestSeed uint64 = 0x5745494748544f4e

// weightedSelectEveryStepReference is the selection as it was before the
// weights were read once: it calls weight for the sum and again at every step
// of each pick's scan. It is the reference for the picks the selection must
// keep.
func weightedSelectEveryStepReference[T any, R weightedRandomSource](values []T, n int, weight func(T) float32, entropy float32, random R) {
	n = min(n, len(values))

	netRemaining := float32(0)
	for j := 0; j < len(values); j += 1 {
		netRemaining += weight(values[j])
	}

	for i := 0; i < n; i += 1 {
		j := func() int {
			r := random.Float32()
			rnet := r * netRemaining
			net := entropy * netRemaining
			j := i + (random.IntN(len(values)-i) % (len(values) - i))
			for c := 0; c < len(values)-i; c += 1 {
				w := weight(values[j])
				net += w
				if rnet < net {
					netRemaining -= w
					return j
				}
				j = i + (random.IntN(len(values)-i) % (len(values) - i))
			}
			return j
		}()
		values[i], values[j] = values[j], values[i]
	}
}

// The api's provider draw selects a few tens of providers out of pools of
// thousands. The selection called the weight function (two map lookups in the
// api) once per value for the sum and again at every step of each pick's
// scan, about half the remaining pool per pick: tens of thousands of calls for
// one draw. Each value's weight must be read exactly once.
func TestWeightedSelectFuncReadsEachWeightOnce(t *testing.T) {
	poolSize := 2000
	n := 40

	values := make([]int, poolSize)
	weights := make(map[int]float32, poolSize)
	for i := range poolSize {
		values[i] = i
		// synthetic weights: every value positive, a few large
		weights[i] = float32(1 + (i*7919)%97)
	}

	calls := map[int]int{}
	weight := func(value int) float32 {
		calls[value] += 1
		return weights[value]
	}

	random := mathrand.New(mathrand.NewPCG(weightedSelectTestSeed, 0))
	weightedSelectFuncWithEntropy(values, n, weight, float32(0), random)

	netCalls := 0
	for _, count := range calls {
		netCalls += count
	}
	if netCalls != poolSize {
		t.Fatalf("weight called %d times for a pool of %d (want exactly one call per value)", netCalls, poolSize)
	}
	for value := range poolSize {
		if calls[value] != 1 {
			t.Fatalf("weight of value %d read %d times (want 1)", value, calls[value])
		}
	}
}

// Reading the weights once must not change a single pick: for the same random
// stream the selection leaves values in exactly the order the every-step
// reference leaves them, across pool sizes, pick counts, entropies, and pools
// with zero weights (where a pick falls back to the scan's last position).
func TestWeightedSelectFuncPicksMatchReadingWeightsAtEveryStep(t *testing.T) {
	type selectCase struct {
		poolSize  int
		n         int
		entropy   float32
		zeroEvery int
	}
	cases := []selectCase{
		{poolSize: 1, n: 1, entropy: 0},
		{poolSize: 2, n: 1, entropy: 0},
		{poolSize: 50, n: 5, entropy: 0},
		{poolSize: 50, n: 50, entropy: 0},
		{poolSize: 50, n: 80, entropy: 0},
		{poolSize: 2000, n: 40, entropy: 0},
		{poolSize: 2000, n: 40, entropy: 0.25},
		{poolSize: 500, n: 100, entropy: 0.5},
		{poolSize: 300, n: 30, entropy: 0, zeroEvery: 3},
		{poolSize: 300, n: 300, entropy: 0, zeroEvery: 1},
		{poolSize: 300, n: 60, entropy: 1, zeroEvery: 2},
	}

	for caseIndex, c := range cases {
		weights := make(map[int]float32, c.poolSize)
		for i := range c.poolSize {
			if 0 < c.zeroEvery && i%c.zeroEvery == 0 {
				weights[i] = 0
			} else {
				weights[i] = float32(1+(i*104729)%1009) / 7
			}
		}
		weight := func(value int) float32 {
			return weights[value]
		}

		for round := range 20 {
			seed := weightedSelectTestSeed + uint64(caseIndex)*1000 + uint64(round)

			want := make([]int, c.poolSize)
			got := make([]int, c.poolSize)
			for i := range c.poolSize {
				want[i] = i
				got[i] = i
			}

			weightedSelectEveryStepReference(want, c.n, weight, c.entropy, mathrand.New(mathrand.NewPCG(seed, 0)))
			weightedSelectFuncWithEntropy(got, c.n, weight, c.entropy, mathrand.New(mathrand.NewPCG(seed, 0)))

			if !slices.Equal(want, got) {
				t.Fatalf("case %d (pool %d, n %d, entropy %v, zero every %d) round %d: picks differ from reading weights at every step\nwant %v\ngot  %v", caseIndex, c.poolSize, c.n, c.entropy, c.zeroEvery, round, want[:min(c.n, c.poolSize)], got[:min(c.n, c.poolSize)])
			}
		}
	}
}

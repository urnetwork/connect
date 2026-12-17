package connect

// The cost of the clustering pass, before (the old pass, see ip_assoc_reference_test.go)
// and after, on the same generated devices. One op is ten minutes of one device, two
// blocks, so the passes that start a block count as often as they happen. Each second has
// its activity, which is not timed, and its pass, which is.

import (
	"fmt"
	"net/netip"
	"runtime"
	"testing"
	"time"
)

// ipAssocDevice makes one second of a device's traffic at a time.
type ipAssocDevice func(history *ipAssocHistory)

// newIpAssocDevices are the modeled devices, from small to the bounds.
func newIpAssocDevices() []struct {
	label  string
	device func(history *ipAssocHistory) ipAssocDevice
} {
	addr := func(kind int, i int) netip.Addr {
		return netip.AddrFrom4([4]byte{10, byte(kind), byte(i >> 8), byte(i)})
	}
	return []struct {
		label  string
		device func(history *ipAssocHistory) ipAssocDevice
	}{
		{
			// the same few services all the time
			"few services", func(history *ipAssocHistory) ipAssocDevice {
				return func(history *ipAssocHistory) {
					for i := range 10 {
						if history.random.IntN(3) == 0 {
							history.activity(addr(0, i))
						}
					}
				}
			},
		},
		{
			// pages of several sites with shared services, and background connections
			"pages", func(history *ipAssocHistory) ipAssocDevice {
				second := 0
				pageEnd := 0
				site := 0
				return func(history *ipAssocHistory) {
					random := history.random
					second += 1
					if pageEnd <= second && random.IntN(12) == 0 {
						pageEnd = second + 2 + random.IntN(4)
						// the first sites are visited the most
						site = min(random.IntN(14), random.IntN(14))
					}
					if second < pageEnd {
						for i := range 7 {
							if random.IntN(2) == 0 {
								history.activity(addr(1+site, i))
							}
						}
						for i := range 6 {
							if random.IntN(6) == 0 {
								history.activity(addr(0, i))
							}
						}
					}
					for i := range 3 {
						if random.IntN(15) == 0 {
							history.activity(addr(100, i))
						}
					}
				}
			},
		},
		{
			// the same, and most pages start a stream over three addresses that goes on
			// until the next page
			"pages and streams", func(history *ipAssocHistory) ipAssocDevice {
				second := 0
				pageEnd := 0
				site := 0
				return func(history *ipAssocHistory) {
					random := history.random
					second += 1
					if pageEnd <= second && random.IntN(40) == 0 {
						pageEnd = second + 2 + random.IntN(4)
						site = min(random.IntN(14), random.IntN(14))
					}
					if second < pageEnd {
						for i := range 7 {
							if random.IntN(2) == 0 {
								history.activity(addr(1+site, i))
							}
						}
						for i := range 6 {
							if random.IntN(6) == 0 {
								history.activity(addr(0, i))
							}
						}
					} else if site%4 != 0 {
						for i := range 3 {
							if random.IntN(10) != 0 {
								history.activity(addr(1+site, i))
							}
						}
					}
					for i := range 3 {
						if random.IntN(15) == 0 {
							history.activity(addr(100, i))
						}
					}
				}
			},
		},
		{
			// a few requests at a time over many sites, one after the other
			"many sites", func(history *ipAssocHistory) ipAssocDevice {
				site := 0
				return func(history *ipAssocHistory) {
					random := history.random
					if random.IntN(3) == 0 {
						site = random.IntN(60)
					}
					for i := range 3 {
						if random.IntN(2) == 0 {
							history.activity(addr(1, 4*site+i))
						}
					}
				}
			},
		},
		{
			// sites that are never active together
			"separate sites", func(history *ipAssocHistory) ipAssocDevice {
				second := 0
				return func(history *ipAssocHistory) {
					if second += 1; second%3 == 0 {
						site := history.random.IntN(30)
						for i := range 8 {
							if history.random.IntN(4) != 0 {
								history.activity(addr(1, 8*site+i))
							}
						}
					}
				}
			},
		},
		{
			// new addresses all the time
			"crawl", func(history *ipAssocHistory) ipAssocDevice {
				next := 0
				return func(history *ipAssocHistory) {
					for range 2 {
						history.activity(addr(64+next>>16, next&0xffff))
						next += 1
					}
					history.activity(addr(0, 0))
					if history.random.IntN(2) == 0 {
						history.activity(addr(0, 1))
					}
				}
			},
		},
		{
			// the bounds: 2048 entities and 16384 pairs in every block, and a few
			// addresses that stay active
			"bounds", func(history *ipAssocHistory) ipAssocDevice {
				second := 0
				return func(history *ipAssocHistory) {
					block := second / 300
					for i := range 14 {
						history.activity(addr(1+block, 14*(second%300)+i))
					}
					for i := range 3 {
						if history.random.IntN(2) == 0 {
							history.activity(addr(0, i))
						}
					}
					second += 1
				}
			},
		},
	}
}

func BenchmarkIpAssocPass(b *testing.B) {
	const opSecondCount = 600
	for _, c := range newIpAssocDevices() {
		for _, before := range []bool{true, false} {
			side := "after"
			if before {
				side = "before"
			}
			b.Run(fmt.Sprintf("%s/%s", c.label, side), func(b *testing.B) {
				history := newIpAssocHistory(b, c.label, 1, DefaultIpAssocSettings())
				assoc := history.assoc
				device := c.device(history)
				pass := assoc.updateClusters
				if before {
					pass = func() {
						history.reference.updateClusters(assoc)
						assoc.dirty = false
					}
				}
				second := func() bool {
					device(history)
					history.now = history.now.Add(time.Second)
					return assoc.dirty
				}
				// fill the history
				for range 8 * 300 {
					second()
				}
				pass()

				var passTime time.Duration
				passCount, entityCount, pairCount := 0, 0, 0
				for b.Loop() {
					for range opSecondCount {
						if !second() {
							continue
						}
						start := time.Now()
						pass()
						passTime += time.Since(start)
						passCount += 1
						for _, block := range assoc.blocks {
							pairCount += len(block.coCounts)
						}
						entityCount += len(assoc.baseNames)
					}
				}
				b.ReportMetric(float64(passTime.Nanoseconds())/float64(passCount), "ns/pass")
				b.ReportMetric(float64(entityCount)/float64(passCount), "entities")
				b.ReportMetric(float64(pairCount)/float64(passCount), "blockpairs")

				// what a pass allocates, apart from its activity
				var allocBytes uint64
				allocPassCount := 0
				var m0, m1 runtime.MemStats
				for range 300 {
					if second() {
						runtime.ReadMemStats(&m0)
						pass()
						runtime.ReadMemStats(&m1)
						allocBytes += m1.TotalAlloc - m0.TotalAlloc
						allocPassCount += 1
					}
				}
				b.ReportMetric(float64(allocBytes)/float64(allocPassCount), "B/pass")
				retainedBytes := referenceIpAssocScratchBytes(&history.reference.scratch)
				if !before {
					retainedBytes = assoc.MemoryOwnerCensus().KnownScratchSliceBytes
				}
				b.ReportMetric(float64(retainedBytes), "workspace-B")
			})
		}
	}
}

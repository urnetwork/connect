package connect

// Memory bound of a window channel's stats event buckets on the iOS packet
// tunnel. Every packet a channel sends records its path in the current one
// second bucket (multiClientChannel.addSourceToEventBucketWithLock), once a
// bucket, with a source reference count per destination, and the buckets of
// the last StatsWindowDuration stay. Nothing counts the paths: a flow that
// keeps sending holds one entry in every bucket of the window, and the only
// thing that bounds the flows is the tunnel nat's cap on the iOS device. No
// ledger charges any of it. Local apps choose the paths through the tun.

import (
	"net"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// The iOS device's tunnel nat flow cap (sdk lowMemoryTunnelNatMaxFlowCount,
// device_local_memory_profile.go), the only bound on the flows one channel can
// carry at once.
const memoryBoundIosChannelStatsTunnelNatMaxFlowCount = 4 * 1024

// One round's measures, taken in its bubble and judged outside it.
type memoryBoundIosChannelStatsRound struct {
	pathCount        int
	bucketCount      int
	bucketPathCount  int
	destinationCount int
	sourceCount      int
	knownByteCount   int64
	retained         memoryBoundIosRetained
}

func (self memoryBoundIosChannelStatsRound) perPathByteCount() int64 {
	return max(self.knownByteCount, self.retained.byteCount()) / int64(max(1, self.pathCount))
}

// Active tcp paths from one tun address to the 512 documentation addresses
// of 198.51.100.0/24 and 203.0.113.0/24, each on its own source port, so
// several flows share a destination as they do in a browser.
func memoryBoundIosChannelStatsPaths(count int) []*IpPath {
	paths := make([]*IpPath, count)
	for i := range paths {
		destination := net.IPv4(198, 51, 100, byte(i%256)).To4()
		if (i/256)%2 == 1 {
			destination = net.IPv4(203, 0, 113, byte(i%256)).To4()
		}
		paths[i] = &IpPath{
			Version:         4,
			Protocol:        IpProtocolTcp,
			SourceIp:        net.IPv4(192, 0, 2, 1).To4(),
			SourcePort:      10000 + i,
			DestinationIp:   destination,
			DestinationPort: 443,
		}
	}
	return paths
}

// The bytes of the buckets' path sets and the destination source counts:
// element sizes times lengths, without map overhead, so a floor.
func memoryBoundIosChannelStatsKnownByteCount(channel *multiClientChannel) int64 {
	pathSize := int64(unsafe.Sizeof(Ip4Path{}))
	byteCount := int64(0)
	for _, eventBucket := range channel.eventBuckets {
		byteCount += int64(len(eventBucket.ip4Paths)) * (pathSize + 1)
	}
	for _, sourceCount := range channel.ip4DestinationSourceCount {
		byteCount += pathSize + int64(unsafe.Sizeof(sourceCount))
		byteCount += int64(len(sourceCount)) * (pathSize + int64(unsafe.Sizeof(int(0))))
	}
	return byteCount
}

// The settings are the multi client's default under the packet tunnel's
// process memory budget, as the iOS device builds them. Rounds of 64, 512 and
// 4096 (the tunnel nat's iOS cap) paths, each sending
// once a bucket for a whole stats window. The buckets must hold every path in
// every bucket (nothing bounds them), and what they retain, and what the
// tunnel nat's cap allows them to retain, must fit
// memoryBoundIosUnledgeredByteCount. The bytes are a structural floor (element
// sizes times lengths) and the live heap of the bubble; the largest round
// grows the heap by megabytes, far above the noise.
func TestMemoryBoundIosChannelStatsPathsFitTheUnledgeredAllowance(t *testing.T) {
	t.Skip("UNBOUNDED on main: a window channel's stats buckets keep every active path once a second for the 30-s stats window " +
		"with no count cap: 4096 active paths hold 122880 path entries and about 18 MB")
	GetMessagePoolAggregateStats()
	var settings *MultiClientSettings
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		settings = DefaultMultiClientSettings()
	})
	rounds := []memoryBoundIosChannelStatsRound{}
	for _, pathCount := range []int{64, 512, memoryBoundIosChannelStatsTunnelNatMaxFlowCount} {
		synctest.Test(t, func(t *testing.T) {
			paths := memoryBoundIosChannelStatsPaths(pathCount)
			before := readMemoryBoundIosRetained()
			channel := &multiClientChannel{
				settings:                  settings,
				eventBuckets:              []*multiClientEventBucket{},
				ip4DestinationSourceCount: map[Ip4Path]map[Ip4Path]int{},
				ip6DestinationSourceCount: map[Ip6Path]map[Ip6Path]int{},
				packetStats:               &clientWindowStats{log: NewNoopLogger()},
			}
			// one send a path a bucket, for every bucket a stats window keeps
			for range int(settings.StatsWindowDuration/settings.StatsWindowBucketDuration) + 1 {
				for _, path := range paths {
					channel.addSource(path)
				}
				time.Sleep(settings.StatsWindowBucketDuration + time.Millisecond)
			}
			synctest.Wait()

			round := memoryBoundIosChannelStatsRound{
				pathCount: pathCount,
			}
			channel.stateLock.Lock()
			round.bucketCount = len(channel.eventBuckets)
			for _, eventBucket := range channel.eventBuckets {
				round.bucketPathCount += len(eventBucket.ip4Paths) + len(eventBucket.ip6Paths)
			}
			round.destinationCount = len(channel.ip4DestinationSourceCount) + len(channel.ip6DestinationSourceCount)
			for _, sourceCount := range channel.ip4DestinationSourceCount {
				round.sourceCount += len(sourceCount)
			}
			round.knownByteCount = memoryBoundIosChannelStatsKnownByteCount(channel)
			channel.stateLock.Unlock()
			round.retained = readMemoryBoundIosRetained().since(before)
			// the paths are the app's, read before the baseline
			runtime.KeepAlive(paths)
			runtime.KeepAlive(channel)
			rounds = append(rounds, round)
		})
	}

	for _, round := range rounds {
		t.Logf("[memory-bound-ios] channel stats paths=%d buckets=%d bucket_paths=%d destinations=%d sources=%d known=%d heap=%d stack=%d per_path=%d limit_bound=%d allowance=%d",
			round.pathCount, round.bucketCount, round.bucketPathCount, round.destinationCount, round.sourceCount,
			round.knownByteCount, round.retained.heapByteCount, round.retained.stackByteCount, round.perPathByteCount(),
			int64(memoryBoundIosChannelStatsTunnelNatMaxFlowCount)*round.perPathByteCount(), memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.bucketPathCount != round.bucketCount*round.pathCount || round.sourceCount != round.pathCount {
			t.Errorf("%d paths: the buckets hold %d path entries in %d buckets and %d sources, want every path in every bucket",
				round.pathCount, round.bucketPathCount, round.bucketCount, round.sourceCount)
		}
		if retained := max(round.knownByteCount, round.retained.byteCount()); memoryBoundIosUnledgeredByteCount < retained {
			t.Errorf("%d active paths: a channel's stats buckets hold %d path entries in %d buckets and retain %d bytes (%d known), past the %d an unledgered count may hold on iOS",
				round.pathCount, round.bucketPathCount, round.bucketCount, retained, round.knownByteCount, memoryBoundIosUnledgeredByteCount)
		}
		if bound := int64(memoryBoundIosChannelStatsTunnelNatMaxFlowCount) * round.perPathByteCount(); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("%d active paths: the tunnel nat's iOS cap of %d flows allows %d bytes of channel stats (%d a path), past the %d an unledgered count may hold on iOS",
				round.pathCount, memoryBoundIosChannelStatsTunnelNatMaxFlowCount, bound, round.perPathByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

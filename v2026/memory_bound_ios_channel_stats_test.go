package connect

// Memory bound of a window channel's stats paths on the iOS packet tunnel.
// Every packet a channel sends notes its path in the stats window
// (multiClientChannel.addSourceToEventBucketWithLock), one entry a path with a
// source count per destination, until the bucket it was last sent in leaves
// the window, and at most StatsWindowMaxPathCount of them; the sends of the
// rest are counted, not keyed. Before the cap, a path took an entry in every
// one-second bucket of the window and only the tunnel nat's cap bounded the
// paths. No ledger charges any of it. Local apps choose the paths through the
// tun.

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
	pathCount              int
	bucketCount            int
	heldPathCount          int
	untrackedPathSendCount int
	destinationCount       int
	sourceCount            int
	knownByteCount         int64
	retained               memoryBoundIosRetained
}

func (self memoryBoundIosChannelStatsRound) perPathByteCount() int64 {
	return max(self.knownByteCount, self.retained.byteCount()) / int64(max(1, self.heldPathCount))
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

// The bytes of the window's path entries and the destination source counts:
// element sizes times lengths, without map overhead, so a floor.
func memoryBoundIosChannelStatsKnownByteCount(channel *multiClientChannel) int64 {
	pathSize := int64(unsafe.Sizeof(Ip4Path{}))
	byteCount := int64(channel.ip4WindowPaths.len()) *
		(pathSize + int64(unsafe.Sizeof(uintptr(0))+unsafe.Sizeof(multiClientWindowPath[Ip4Path]{})))
	byteCount += int64(len(channel.ip4DestinationSourceCount)) * (pathSize + int64(unsafe.Sizeof(int(0))))
	return byteCount
}

// The settings are the multi client's default under the packet tunnel's
// process memory budget, as the iOS device builds them. Rounds of 64, 512 and
// 4096 (the tunnel nat's iOS cap) paths, each sending
// once a bucket for a whole stats window. The window must hold exactly
// min(paths, StatsWindowMaxPathCount) paths, one entry each, and count the
// sends of the rest in every bucket; what it retains, and what the cap allows
// it to retain, must fit memoryBoundIosUnledgeredByteCount. The bytes are a
// structural floor (element sizes times lengths) and the live heap of the
// bubble; before the cap the largest round grew the heap by megabytes, far
// above the noise.
func TestMemoryBoundIosChannelStatsPathsFitTheUnledgeredAllowance(t *testing.T) {
	GetMessagePoolAggregateStats()
	var settings *MultiClientSettings
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		settings = DefaultMultiClientSettings()
	})
	// the paths one channel can hold at once
	limit := memoryBoundIosChannelStatsTunnelNatMaxFlowCount
	if 0 < settings.StatsWindowMaxPathCount {
		limit = min(limit, settings.StatsWindowMaxPathCount)
	}
	rounds := []memoryBoundIosChannelStatsRound{}
	for _, pathCount := range []int{64, 512, memoryBoundIosChannelStatsTunnelNatMaxFlowCount} {
		synctest.Test(t, func(t *testing.T) {
			paths := memoryBoundIosChannelStatsPaths(pathCount)
			before := readMemoryBoundIosRetained()
			channel := &multiClientChannel{
				settings:                  settings,
				eventBuckets:              []*multiClientEventBucket{},
				ip4DestinationSourceCount: map[Ip4Path]int{},
				ip6DestinationSourceCount: map[Ip6Path]int{},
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
			round.heldPathCount = channel.ip4WindowPaths.len() + channel.ip6WindowPaths.len()
			round.untrackedPathSendCount = channel.packetStats.untrackedPathSendCount
			round.destinationCount = len(channel.ip4DestinationSourceCount) + len(channel.ip6DestinationSourceCount)
			for _, sourceCount := range channel.ip4DestinationSourceCount {
				round.sourceCount += sourceCount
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
		t.Logf("[memory-bound-ios] channel stats paths=%d buckets=%d limit=%d held_paths=%d untracked_sends=%d destinations=%d sources=%d known=%d heap=%d stack=%d per_path=%d limit_bound=%d allowance=%d",
			round.pathCount, round.bucketCount, limit, round.heldPathCount, round.untrackedPathSendCount,
			round.destinationCount, round.sourceCount, round.knownByteCount, round.retained.heapByteCount,
			round.retained.stackByteCount, round.perPathByteCount(), int64(limit)*round.perPathByteCount(),
			memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		heldPathCount := min(round.pathCount, limit)
		if round.heldPathCount != heldPathCount || round.sourceCount != heldPathCount {
			t.Errorf("%d paths: the window holds %d paths and %d sources, want min(paths, %d) = %d",
				round.pathCount, round.heldPathCount, round.sourceCount, limit, heldPathCount)
		}
		if want := (round.pathCount - heldPathCount) * round.bucketCount; round.untrackedPathSendCount != want {
			t.Errorf("%d paths: the window counts %d untracked sends in %d buckets, want %d, a send of each path past the cap a bucket",
				round.pathCount, round.untrackedPathSendCount, round.bucketCount, want)
		}
		if retained := max(round.knownByteCount, round.retained.byteCount()); memoryBoundIosUnledgeredByteCount < retained {
			t.Errorf("%d active paths: a channel's stats window holds %d paths in %d buckets and retains %d bytes (%d known), past the %d an unledgered count may hold on iOS",
				round.pathCount, round.heldPathCount, round.bucketCount, retained, round.knownByteCount, memoryBoundIosUnledgeredByteCount)
		}
		if bound := int64(limit) * round.perPathByteCount(); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("%d active paths: the cap of %d paths allows %d bytes of channel stats (%d a path), past the %d an unledgered count may hold on iOS",
				round.pathCount, limit, bound, round.perPathByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

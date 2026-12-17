// Memory bounds of the multi-client window: its window clients (each a full
// Client with its own goroutines and sequences), its channels' goroutines, and
// the per-flow updates and event-bucket sources its packet path records
// (newMultiClientChannelUpdate, addSourceToEventBucketWithLock).
//
// A real RemoteUserNatMultiClient runs over in-memory test providers (the
// rerace harness) inside a synctest bubble. Counts come from the multi
// client's own owner census and from a scan of the bubble's goroutines, read
// after a quiescence barrier.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// Goroutines that belong to a window channel and to nothing else.
var memoryBoundWindowChannelFrames = []string{
	"connect.newMultiClientChannel",
	"connect.(*multiClientChannel)",
}

// The window sizes the window, not the supply. With 6 providers on offer and
// with 48, given time to resize and expand, the multi client holds the same
// window clients, the same send and receive sequences inside them and the same
// channel goroutines, and never more clients than the windows' hard maxima.
func TestMemoryBoundTransferWindowClientsWithProviders(t *testing.T) {
	assertMessagePoolOwnership(t)
	type windowSize struct {
		clients, sendWorkers, receiveWorkers, channelGoroutines int64
	}
	sizes := map[int]windowSize{}
	hardMax := 0
	for _, providerCount := range []int{6, 48} {
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultMultiClientSettings()
			hardMax = 0
			for _, windowSize := range settings.WindowSizes {
				hardMax += windowSize.WindowSizeHardMax
			}
			quality := settings.WindowSizes[WindowTypeQuality].WindowSizeMax
			specs := []reraceExitSpec{}
			for index := range quality {
				specs = append(specs, reraceExitSpec{name: string(rune('a' + index)), tier: index})
			}
			harness := newReraceHarness(t, specs, nil)
			for index := quality; index < providerCount; index++ {
				harness.addExit(reraceExitSpec{name: string(rune('a'+index%26)) + string(rune('0'+index/26)), tier: index})
			}
			// time for the windows' resize, expand and evaluation loops
			for range 12 {
				time.Sleep(10 * time.Second)
			}
			synctest.Wait()
			census := harness.multiClient.MemoryOwnerCensus()
			size := windowSize{
				clients:           census.Transfer.Clients,
				sendWorkers:       census.Transfer.SendWorkers,
				receiveWorkers:    census.Transfer.ReceiveWorkers,
				channelGoroutines: int64(memoryBoundBubbleGoroutineCount(t, memoryBoundWindowChannelFrames...)),
			}
			sizes[providerCount] = size
			t.Logf("[memory-bound-window-clients] providers=%d %+v hard_max=%d omitted=%d", providerCount, size, hardMax, census.ClientEntriesOmitted)

			if size.clients == 0 {
				t.Fatal("the multi client holds no window client")
			}
			if int64(hardMax) < size.clients || census.ClientEntriesOmitted != 0 {
				t.Fatalf("%d window clients (%d omitted) with %d providers on offer, more than the windows' hard maxima %d",
					size.clients, census.ClientEntriesOmitted, providerCount, hardMax)
			}
		})
	}
	if sizes[6] != sizes[48] {
		t.Fatalf("window state grew with the providers on offer: %+v for 6, %+v for 48", sizes[6], sizes[48])
	}
}

// A flow costs an update and, for each event bucket it was seen in, a source
// entry on its channel; neither gets a goroutine or a timer. However many
// flows an app opened, once they go quiet for the TCP sequence idle timeout
// the reaper retires every update and the channels' stats window forgets every
// source: 16 flows and 256 return to the same empty tables, and the window's
// channel goroutines never move.
func TestMemoryBoundTransferWindowFlowsRetireWhenIdle(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, flowCount := range []int{16, 256} {
		synctest.Test(t, func(t *testing.T) {
			harness := newReraceHarness(t, []reraceExitSpec{
				{name: "a", tier: 0},
				{name: "b", tier: 1},
			}, nil)
			channelSources := func() (sources int, buckets int) {
				for _, channel := range harness.multiClient.windows[WindowTypeQuality].unorderedClients() {
					channel.stateLock.Lock()
					for _, sourceCounts := range channel.ip4DestinationSourceCount {
						sources += len(sourceCounts)
					}
					buckets += len(channel.eventBuckets)
					channel.stateLock.Unlock()
				}
				return
			}
			synctest.Wait()
			baseline := harness.multiClient.MemoryOwnerCensus()
			baselineGoroutines := memoryBoundBubbleGoroutineCount(t, memoryBoundWindowChannelFrames...)

			for index := range flowCount {
				harness.syn(reraceFlow(4, index%8, 40000+index))
			}
			synctest.Wait()
			live := harness.multiClient.MemoryOwnerCensus()
			liveSources, liveBuckets := channelSources()
			liveGoroutines := memoryBoundBubbleGoroutineCount(t, memoryBoundWindowChannelFrames...)
			if live.Flows-baseline.Flows != int64(flowCount) || liveSources == 0 {
				t.Fatalf("%d flows and %d event-bucket sources live for %d opened flows", live.Flows-baseline.Flows, liveSources, flowCount)
			}
			if liveGoroutines != baselineGoroutines {
				t.Fatalf("%d flows changed the window's channel goroutines from %d to %d", flowCount, baselineGoroutines, liveGoroutines)
			}

			reliability := harness.multiClient.reliabilitySettings()
			idle := sequenceIdleTimeoutWithSettings(reraceFlow(4, 0, 40000), reliability)
			stats := harness.multiClient.settings.StatsWindowDuration
			for elapsed := time.Duration(0); elapsed < idle+stats+time.Minute; elapsed += 10 * time.Second {
				time.Sleep(10 * time.Second)
			}
			synctest.Wait()
			retired := harness.multiClient.MemoryOwnerCensus()
			retiredSources, retiredBuckets := channelSources()
			retiredGoroutines := memoryBoundBubbleGoroutineCount(t, memoryBoundWindowChannelFrames...)
			t.Logf("[memory-bound-window-flows] flows=%d live_flows=%d live_paths=%d live_sources=%d live_buckets=%d retired_flows=%d retired_paths=%d retired_sources=%d retired_buckets=%d channel_goroutines=%d->%d->%d idle=%s",
				flowCount, live.Flows, live.PathEntries, liveSources, liveBuckets, retired.Flows, retired.PathEntries,
				retiredSources, retiredBuckets, baselineGoroutines, liveGoroutines, retiredGoroutines, idle)
			if retired.Flows != baseline.Flows || retired.PathEntries != baseline.PathEntries || retired.CanceledFlows != 0 {
				t.Fatalf("quiet flows kept updates past the idle timeout: %+v", retired)
			}
			if retiredSources != 0 {
				t.Fatalf("the stats window kept %d event-bucket sources after it passed", retiredSources)
			}
			if retiredGoroutines != baselineGoroutines {
				t.Fatalf("channel goroutines moved from %d to %d", baselineGoroutines, retiredGoroutines)
			}
		})
	}
}

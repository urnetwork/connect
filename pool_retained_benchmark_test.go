package connect

import (
	"sync"
	"testing"
	"time"
)

// What emptying the pools costs the traffic that refills them: transfer's own
// benchmarks with the pools at their caps for a 32-MiB budget, with no
// crossing of the backstop's line, and with storms of them: 4 a second, the
// memory brake's samples; 40, a crossing with every collection of a process
// at its limit; and 500, ten times what the backstop's 10-ms readings allow
// (a crossing takes a reading under the line and one over it).
func BenchmarkPoolTrimStorm(b *testing.B) {
	workloads := []struct {
		name string
		run  func(b *testing.B)
	}{
		// full-size packets grouped onto one H1 carrier
		{name: "h1-mtu-burst", run: func(b *testing.B) { benchmarkH1Burst(b, true, DefaultMtu) }},
		// packets through the multi client, its transfer clients and back
		{name: "multi-client", run: BenchmarkMultiClientBidirectional},
		// 256 packets in flight at once, as a download's window holds them
		{name: "256-in-flight", run: func(b *testing.B) {
			messages := make([][]byte, 256)
			b.SetBytes(int64(len(messages) * DefaultMtu))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				for i := range messages {
					messages[i] = MessagePoolGet(DefaultMtu)
				}
				for _, message := range messages {
					MessagePoolReturn(message)
				}
			}
		}},
	}
	for _, workload := range workloads {
		for _, storm := range []struct {
			name     string
			interval time.Duration
		}{
			{name: "none"},
			{name: "4-a-second", interval: 250 * time.Millisecond},
			{name: "40-a-second", interval: 25 * time.Millisecond},
			{name: "500-a-second", interval: 2 * time.Millisecond},
		} {
			b.Run(workload.name+"/"+storm.name, func(b *testing.B) {
				keepMessagePoolSizesForTest(b)
				ResizeMessagePoolsForMemoryBudget(mib(32))
				ClearMessagePools()
				line := ByteCount(1024)
				backstop, reading := newMemoryBackstopTest(line, 0)
				done := make(chan struct{})
				var storming sync.WaitGroup
				if 0 < storm.interval {
					storming.Add(1)
					go func() {
						defer storming.Done()
						ticker := time.NewTicker(storm.interval)
						defer ticker.Stop()
						for {
							select {
							case <-done:
								return
							case <-ticker.C:
								reading.byteCount.Store(int64(line + 1))
								backstop.Over()
								reading.byteCount.Store(int64(line))
								backstop.Over()
							}
						}
					}()
				}
				b.ReportAllocs()
				startTime := time.Now()
				workload.run(b)
				b.StopTimer()
				seconds := time.Since(startTime).Seconds()
				close(done)
				storming.Wait()
				stats := backstop.Stats()
				b.ReportMetric(float64(stats.PoolTrimCount)/seconds, "trims/s")
				b.ReportMetric(float64(stats.PoolTrimByteCount)/float64(max(1, stats.PoolTrimCount))/1024, "KiB/trim")
			})
		}
	}
}

// One crossing that empties pools at their caps for a 32-MiB budget: the time
// the caller that reads the backstop spends in it.
func BenchmarkPoolTrim(b *testing.B) {
	keepMessagePoolSizesForTest(b)
	ResizeMessagePoolsForMemoryBudget(mib(32))
	for range b.N {
		b.StopTimer()
		memoryBackstopTrimTestFillToCaps()
		b.StartTimer()
		trimRetainedPools()
	}
}

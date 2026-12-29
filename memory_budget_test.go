package connect

import (
	"net/http"
	"testing"
)

func TestMemoryBudgetUnsetDefaults(t *testing.T) {
	// no budget leaves every default unscaled
	SetMemoryBudget(0)
	defer SetMemoryBudget(0)

	AssertEqual(t, DefaultSendBufferSettings().ResendQueueMaxByteCount, mib(2))
	AssertEqual(t, DefaultReceiveBufferSettings().ReceiveQueueMaxByteCount, mib(2)+kib(512))
	AssertEqual(t, DefaultWebRtcSettings().ReceiveBufferSize, kib(512))
	AssertEqual(t, DefaultDohSettings().CacheMaxEntries, 4096)
	clientStrategySettings := DefaultClientStrategySettings()
	AssertEqual(t, clientStrategySettings.HttpReadBufferSize, 0)
	AssertEqual(t, clientStrategySettings.HttpWriteBufferSize, 0)
	AssertEqual(t, clientStrategySettings.WebSocketReadBufferSize, 0)
	AssertEqual(t, clientStrategySettings.WebSocketWriteBufferSize, 0)
	AssertEqual(t, clientStrategySettings.Http2MaxDecoderHeaderTableSize, 0)
	AssertEqual(t, clientStrategySettings.Http2MaxReceiveBufferPerConnection, 0)
	platformBudget := DefaultPlatformTransportBudget()
	if platformBudget == nil {
		t.Fatal("unscaled defaults did not install the aggregate platform budget")
	}
	AssertEqual(t, platformBudget.Stats().TotalByteCount, mib(16))
	AssertEqual(t, platformBudget.Stats().MaxTransportCount, 16)
	firstPlatformBudget := DefaultPlatformTransportSettings().PlatformTransportBudget
	secondPlatformBudget := DefaultPlatformTransportSettings().PlatformTransportBudget
	if firstPlatformBudget == secondPlatformBudget || firstPlatformBudget.root != firstPlatformBudget || secondPlatformBudget.root != secondPlatformBudget {
		t.Fatal("default platform settings share an admission budget")
	}
	AssertEqual(t, DefaultMultiClientSettings().EvaluationPoolMultiple, 2)
	tunSettings := DefaultTunSettings()
	AssertEqual(t, tunSettings.UdpReceiveBufferByteCount, int(mib(1)))
	// 2026-08: raised so a single stream's auto-tuned window can cover the
	// tunnel's bandwidth-delay product (see DefaultTunSettingsWithBufferSize)
	AssertEqual(t, tunSettings.TcpReceiveBuffer.Default, int(mib(1)))
	AssertEqual(t, tunSettings.TcpReceiveBuffer.Max, int(mib(4)))
}

func TestMemoryBudgetScaledSettings(t *testing.T) {
	// Half the reference budget scales ordinary defaults by half; the finite
	// H3 profile additionally accounts for its retained non-receive owners.
	SetMemoryBudget(mib(32))
	defer SetMemoryBudget(0)

	AssertEqual(t, DefaultSendBufferSettings().ResendQueueMaxByteCount, mib(1))
	// The receive hold is no longer a scaled constant. With the window rule
	// shipping on (`f8d564b`) it is a draw on the budget — the same eighth the
	// send side draws — so at 32 MiB it is 4 MiB rather than half of 2.5.
	// `ResendQueueMaxByteCount` above is still the scaled constant because
	// under the rule it is the window's FLOOR; the ceiling is read from the
	// queue's budget at estimate time and is the same 4 MiB. Both facts are
	// kept here: what the rule derives, and what the rollback still produces.
	AssertEqual(t, DefaultReceiveBufferSettings().ReceiveQueueMaxByteCount, transferBudgetShareByteCount())
	AssertEqual(t, DefaultSendBufferSettings().ResendQueueBudget.TotalByteCount(), transferBudgetShareByteCount())
	func() {
		defer SetWindowSizing(DefaultWindowSizing())
		SetWindowSizing(WindowSizingConstant)
		AssertEqual(t, DefaultReceiveBufferSettings().ReceiveQueueMaxByteCount, (mib(2)+kib(512))/2)
		AssertEqual(t, DefaultSendBufferSettings().ResendQueueMaxByteCount, mib(1))
	}()
	AssertEqual(t, DefaultWebRtcSettings().ReceiveBufferSize, kib(256))
	AssertEqual(t, DefaultDohSettings().CacheMaxEntries, 2048)
	clientStrategySettings := DefaultClientStrategySettings()
	AssertEqual(t, clientStrategySettings.HttpReadBufferSize, 2*1024)
	AssertEqual(t, clientStrategySettings.HttpWriteBufferSize, 2*1024)
	AssertEqual(t, clientStrategySettings.WebSocketReadBufferSize, 2*1024)
	AssertEqual(t, clientStrategySettings.WebSocketWriteBufferSize, 2*1024)
	AssertEqual(t, clientStrategySettings.Http2MaxDecoderHeaderTableSize, 2*1024)
	AssertEqual(t, clientStrategySettings.Http2MaxEncoderHeaderTableSize, 2*1024)
	AssertEqual(t, clientStrategySettings.Http2MaxReceiveBufferPerConnection, int(kib(512)))
	AssertEqual(t, clientStrategySettings.Http2MaxReceiveBufferPerStream, int(kib(256)))
	dialer := &clientDialer{settings: clientStrategySettings}
	webSocketDialer := dialer.WsDialer(clientStrategySettings)
	AssertEqual(t, webSocketDialer.ReadBufferSize, 2*1024)
	AssertEqual(t, webSocketDialer.WriteBufferSize, 2*1024)
	httpTransport, ok := dialer.HttpClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("HTTP transport type = %T", dialer.HttpClient().Transport)
	}
	AssertEqual(t, httpTransport.ReadBufferSize, 2*1024)
	AssertEqual(t, httpTransport.WriteBufferSize, 2*1024)
	if httpTransport.HTTP2 == nil {
		t.Fatal("scaled client strategy did not install HTTP/2 memory bounds")
	}
	AssertEqual(t, httpTransport.HTTP2.MaxDecoderHeaderTableSize, 2*1024)
	AssertEqual(t, httpTransport.HTTP2.MaxReceiveBufferPerConnection, int(kib(512)))
	platformBudget := DefaultPlatformTransportBudget()
	if platformBudget == nil {
		t.Fatal("scaled defaults did not create a platform transport budget")
	}
	platformStats := platformBudget.Stats()
	AssertEqual(t, platformStats.TotalByteCount, mib(8))
	AssertEqual(t, platformStats.MaxTransportCount, 16)
	platformSettings := testingDefaultPlatformTransportSettings()
	if platformSettings.PlatformTransportBudget == platformBudget || platformSettings.PlatformTransportBudget.Stats().TotalByteCount != platformStats.TotalByteCount {
		t.Fatal("platform settings did not copy the current limit into an independent budget")
	}
	AssertEqual(t, platformSettings.H1BudgetByteCount, kib(256))
	// With no explicit owner, the process target selects the 32-MiB H3
	// profile: since R20 the phone sizes, 256 KiB of receive credit plus
	// what the carrier's queues and buffers bound, so nine fit the 8-MiB
	// budget.
	AssertEqual(t, platformSettings.H3BudgetByteCount, testPhoneH3ClaimByteCount)
	AssertEqual(t, platformSettings.H3SocketReadBufferByteCount, kib(32))
	AssertEqual(t, platformSettings.H3SocketWriteBufferByteCount, kib(16))
	quicConfig := newPlatformQuicConfig(platformSettings, 1)
	AssertEqual(t, ByteCount(quicConfig.MaxConnectionReceiveWindow), kib(256))
	AssertEqual(t, ByteCount(quicConfig.MaxStreamReceiveWindow), kib(192))
	AssertEqual(t, ByteCount(quicConfig.InitialConnectionReceiveWindow), kib(256))
	AssertEqual(t, ByteCount(quicConfig.InitialStreamReceiveWindow), kib(128))
	AssertEqual(t, platformSettings.H3BudgetByteCount,
		ByteCount(quicConfig.MaxConnectionReceiveWindow)+platformSettings.h3FixedMemoryByteCount())
	if !platformSettings.h3RetainedByteAccounting || quicConfig.Allow0RTT {
		t.Fatal("finite H3 defaults bypassed retained-send accounting")
	}
	if platformStats.TotalByteCount <
		platformSettings.H1BudgetByteCount+platformSettings.H3BudgetByteCount {
		t.Fatal("32 MiB Auto budget cannot fit one H1 and one H3 carrier")
	}
	AssertEqual(t, DefaultMultiClientSettings().EvaluationPoolMultiple, 1)
	packetTranslationSettings := DefaultPacketTranslationSettings()
	AssertEqual(t, packetTranslationSettings.DnsMaxCombineBytes, mib(1))
	AssertEqual(t, packetTranslationSettings.DnsMaxCombineBytesPerAddress, kib(128))
	AssertEqual(t, packetTranslationSettings.DnsMaxPumpHostsPerAddress, 512)
	AssertEqual(t, packetTranslationSettings.DnsMaxPumpHosts, int64(4096))
	tunSettings := DefaultTunSettings()
	AssertEqual(t, tunSettings.UdpReceiveBufferByteCount, int(kib(512)))
	AssertEqual(t, tunSettings.TcpReceiveBuffer.Default, int(kib(512)))
	// the maximum is a draw on the budget rather than a scaled constant
	// (THROUGHPUTFIX §43.1), so it is one eighth of it here
	AssertEqual(t, tunSettings.TcpReceiveBuffer.Max, int(mib(4)))
	AssertEqual(t, tunSettings.TcpSendBuffer.Max, int(mib(4)))
}

func TestMemoryBudgetFloors(t *testing.T) {
	// a tiny budget clamps every scaled setting to its working floor
	SetMemoryBudget(mib(1))
	defer SetMemoryBudget(0)

	AssertEqual(t, DefaultSendBufferSettings().ResendQueueMaxByteCount, kib(256))
	AssertEqual(t, DefaultReceiveBufferSettings().ReceiveQueueMaxByteCount, kib(320))
	AssertEqual(t, DefaultWebRtcSettings().ReceiveBufferSize, kib(256))
	AssertEqual(t, DefaultDohSettings().CacheMaxEntries, 512)
	clientStrategySettings := DefaultClientStrategySettings()
	AssertEqual(t, clientStrategySettings.HttpReadBufferSize, 2*1024)
	AssertEqual(t, clientStrategySettings.WebSocketReadBufferSize, 2*1024)
	AssertEqual(t, clientStrategySettings.Http2MaxDecoderHeaderTableSize, 2*1024)
	AssertEqual(t, clientStrategySettings.Http2MaxReceiveBufferPerConnection, int(kib(256)))
	AssertEqual(t, clientStrategySettings.Http2MaxReceiveBufferPerStream, int(kib(128)))
	AssertEqual(t, DefaultTunSettings().TcpReceiveBuffer.Max, int(kib(512)))

	// The smallest supported host target can still admit one explicitly
	// selected H3 carrier: its aggregate budget keeps the 3 MiB floor. Since
	// R20 the mobile claim is the phone sizes', about 0.88 MiB, so the H1 an
	// Auto transport requires now fits beside it.
	SetMemoryBudget(mib(8))
	legacyPlatformBudget := DefaultPlatformTransportBudget().Stats()
	legacyPlatformSettings := testingDefaultPlatformTransportSettings()
	AssertEqual(t, legacyPlatformBudget.TotalByteCount, mib(3))
	AssertEqual(t, legacyPlatformSettings.H3BudgetByteCount, testPhoneH3ClaimByteCount)
	if legacyPlatformBudget.TotalByteCount <
		legacyPlatformSettings.H1BudgetByteCount+legacyPlatformSettings.H3BudgetByteCount {
		t.Fatal("8 MiB Auto budget cannot admit H1 and H3 together")
	}

	// budgets above the reference never scale up
	SetMemoryBudget(mib(1024))
	AssertEqual(t, DefaultSendBufferSettings().ResendQueueMaxByteCount, mib(2))
}

// Puts the pools back to the sizes they have now once the test is over. Later tests
// in the process count on them.
func keepMessagePoolSizesForTest(t testing.TB) {
	t.Helper()
	pools := orderedMessagePools()
	capacities := make([]int, len(pools))
	for index, pool := range pools {
		capacities[index] = pool.capacity()
	}
	t.Cleanup(func() {
		for index, pool := range pools {
			pool.Resize(capacities[index])
		}
	})
}

func TestResizeMessagePoolsSplitsBudget(t *testing.T) {
	// The small/full packet classes split the packet budget 1:3; the large
	// object classes preserve old floors and split only residual allowance.
	keepMessagePoolSizesForTest(t)

	ResizeMessagePools(mib(4), mib(2))
	pools := orderedMessagePools()
	AssertEqual(t, len(pools), 5)
	for _, pool := range pools {
		switch pool.size {
		case smallPacketPoolSize:
			AssertEqual(t, pool.capacity(), int(mib(1))/pool.size)
		case packetPoolSize:
			AssertEqual(t, pool.capacity(), int(mib(3))/pool.size)
		case 4096, 8192:
			AssertEqual(t, pool.capacity(), int(3*mib(1)/4)/pool.size)
		case 12288:
			AssertEqual(t, pool.capacity(), int(mib(1)/2)/pool.size)
		}
	}

	// tiny budgets clamp to the retention floors
	ResizeMessagePools(0, 0)
	for _, pool := range pools {
		if isPacketPoolSize(pool.size) {
			AssertEqual(t, pool.capacity(), packetPoolFloorCount(pool.size))
		} else {
			AssertEqual(t, pool.capacity(), largeObjectPoolFloorCount(pool.size))
		}
	}

	// The historical one-argument API keeps both old large caps; the new class
	// has zero free retention. The old classes receive the supplied cap
	// while the two packet classes share one supplied cap.
	ResizeMessagePools(mib(3))
	for _, pool := range pools {
		switch pool.size {
		case smallPacketPoolSize:
			AssertEqual(t, pool.capacity(), int(3*mib(1)/4)/pool.size)
		case packetPoolSize:
			AssertEqual(t, pool.capacity(), int(9*mib(1)/4)/pool.size)
		case 4096, 8192:
			AssertEqual(t, pool.capacity(), int(mib(3))/pool.size)
		case 12288:
			AssertEqual(t, pool.capacity(), 0)
		}
	}
}

// A process memory budget sizes every class's free list from a sixteenth of
// it, the same rule on every platform: at the iOS packet tunnel's 32 MiB, 512
// small, 384 full-MTU, 16 4-KiB, 16 8-KiB and 80 12-KiB buffers, the 2-MiB
// share; a larger budget scales each class with it, and every class keeps
// at least one buffer a shard. A burst past the capacity retains exactly the
// capacity and drops the rest, counted.
func TestResizeMessagePoolsForMemoryBudgetSplitsTheShare(t *testing.T) {
	keepMessagePoolSizesForTest(t)
	defer ClearMessagePools()

	pools := orderedMessagePools()
	capacities := func() map[int]int {
		capacities := map[int]int{}
		for _, pool := range pools {
			capacities[pool.size] = pool.capacity()
		}
		return capacities
	}

	budget := mib(32)
	capacityByteCount := ResizeMessagePoolsForMemoryBudget(budget)
	AssertEqual(t, MessagePoolMemoryBudgetShareByteCount(budget), mib(2))
	AssertEqual(t, capacities(), map[int]int{256: 512, 2048: 384, 4096: 16, 8192: 16, 12288: 80})
	AssertEqual(t, capacityByteCount, mib(2))
	if MessagePoolMemoryBudgetShareByteCount(budget) < capacityByteCount {
		t.Fatalf("the classes may retain %d, past the %d share", capacityByteCount, MessagePoolMemoryBudgetShareByteCount(budget))
	}
	AssertEqual(t, GetMessagePoolAggregateStats().CapacityByteCount, capacityByteCount)

	for _, scale := range []ByteCount{2, 12} {
		scaledByteCount := ResizeMessagePoolsForMemoryBudget(scale * budget)
		if MessagePoolMemoryBudgetShareByteCount(scale*budget) < scaledByteCount {
			t.Fatalf("at %d the classes may retain %d, past the %d share", scale*budget, scaledByteCount, MessagePoolMemoryBudgetShareByteCount(scale*budget))
		}
		for size, capacity := range capacities() {
			base := map[int]int{256: 512, 2048: 384, 4096: 16, 8192: 16, 12288: 80}[size]
			if capacity < int(scale)*base || int(scale)*base+int(scale) < capacity {
				t.Fatalf("at %d the %d-byte class keeps %d, want %d times %d", scale*budget, size, capacity, scale, base)
			}
		}
	}

	// below the share every class keeps one buffer a shard
	for _, tiny := range []ByteCount{0, -1, mib(1)} {
		ResizeMessagePoolsForMemoryBudget(tiny)
		for size, capacity := range capacities() {
			if capacity < messagePoolShardCount {
				t.Fatalf("at %d the %d-byte class keeps %d", tiny, size, capacity)
			}
		}
	}

	// a burst of twice the capacity retains the capacity and drops the rest,
	// in whole rounds over the shards
	ResizeMessagePoolsForMemoryBudget(budget)
	ClearMessagePools()
	for _, pool := range pools {
		before := pool.snapshot()
		rounds := 2 * ((pool.capacity() + messagePoolShardCount - 1) / messagePoolShardCount)
		count := rounds * messagePoolShardCount
		messages := make([][]byte, count)
		for i := range messages {
			messages[i] = pool.take(pool.size, 0)
		}
		for _, message := range messages {
			pool.release(message[:cap(message)])
		}
		after := pool.snapshot()
		AssertEqual(t, after.retained, pool.capacity())
		AssertEqual(t, after.dropped-before.dropped, uint64(count-pool.capacity()))
	}
}

func TestTrimMessagePoolsToWarmPreservesCapacity(t *testing.T) {
	keepMessagePoolSizesForTest(t)
	defer ClearMessagePools()

	ResizeMessagePools(mib(4), mib(2))
	pools := orderedMessagePools()
	for _, pool := range pools {
		pool.Clear()
		messages := make([][]byte, pool.capacity())
		for i := range messages {
			messages[i] = pool.take(pool.size, 0)
		}
		for _, message := range messages {
			pool.release(message[:cap(message)])
		}
	}

	capacities := make([]int, len(pools))
	for i, pool := range pools {
		capacities[i] = pool.capacity()
	}
	TrimMessagePoolsToWarm()

	for i, pool := range pools {
		snapshot := pool.snapshot()
		AssertEqual(t, snapshot.capacity, capacities[i])
		switch pool.size {
		case smallPacketPoolSize:
			AssertEqual(t, snapshot.retained, min(capacities[i]/2, int(mib(1)/2)/pool.size))
		case packetPoolSize:
			AssertEqual(t, snapshot.retained, min(capacities[i]/4, int(mib(1)/2)/pool.size))
		default:
			AssertEqual(t, snapshot.retained, largeObjectPoolFloorCount(pool.size))
		}

		// Trimming is not a permanent cap reduction: one take/return can grow
		// the free list again, up to the unchanged configured capacity.
		messages := make([][]byte, snapshot.retained+1)
		for j := range messages {
			messages[j] = pool.take(pool.size, 0)
		}
		for _, message := range messages {
			pool.release(message[:cap(message)])
		}
		AssertEqual(t, pool.snapshot().retained, snapshot.retained+1)
	}
}

func TestMobileMessagePoolWarmSetIsParameterized(t *testing.T) {
	keepMessagePoolSizesForTest(t)
	defer ClearMessagePools()

	ResizeMessagePools(mib(4), mib(2))
	pools := orderedMessagePools()
	for _, pool := range pools {
		pool.Clear()
		messages := make([][]byte, pool.capacity())
		for i := range messages {
			messages[i] = pool.take(pool.size, 0)
		}
		for _, message := range messages {
			pool.release(message[:cap(message)])
		}
	}

	const mobileWarmByteCount = ByteCount(256 * 1024)
	TrimMessagePoolsTo(mobileWarmByteCount)
	for _, pool := range pools {
		snapshot := pool.snapshot()
		switch pool.size {
		case smallPacketPoolSize, packetPoolSize:
			AssertEqual(t, snapshot.retained, int(mobileWarmByteCount/2)/pool.size)
		default:
			AssertEqual(t, snapshot.retained, largeObjectPoolFloorCount(pool.size))
		}
	}

	for _, pool := range pools {
		pool.Clear()
	}
	WarmMessagePoolsTo(mobileWarmByteCount)
	for _, pool := range pools {
		snapshot := pool.snapshot()
		switch pool.size {
		case smallPacketPoolSize, packetPoolSize:
			AssertEqual(t, snapshot.retained, int(mobileWarmByteCount/2)/pool.size)
		default:
			AssertEqual(t, snapshot.retained, 0)
		}
	}
}

func TestTinyPacketPoolWarmsAndTrimsToItsFullCapacity(t *testing.T) {
	keepMessagePoolSizesForTest(t)
	defer ClearMessagePools()

	const tinyPacketByteCount = ByteCount(256 * 1024)
	ResizeMessagePools(tinyPacketByteCount, 512*1024)
	ClearMessagePools()
	WarmMessagePoolsTo(tinyPacketByteCount)

	var retainedPacketByteCount ByteCount
	for _, pool := range orderedMessagePools() {
		snapshot := pool.snapshot()
		if isPacketPoolSize(pool.size) {
			AssertEqual(t, snapshot.retained, snapshot.capacity)
			retainedPacketByteCount += ByteCount(snapshot.retained * pool.size)
		} else {
			AssertEqual(t, snapshot.retained, 0)
		}
	}
	AssertEqual(t, retainedPacketByteCount, tinyPacketByteCount)

	TrimMessagePoolsTo(tinyPacketByteCount)
	for _, pool := range orderedMessagePools() {
		if isPacketPoolSize(pool.size) {
			snapshot := pool.snapshot()
			AssertEqual(t, snapshot.retained, snapshot.capacity)
		}
	}
}

func TestMessagePoolCapacitySlotsGrowLazilyAndReclaim(t *testing.T) {
	const logicalCapacity = 1 << 20
	pool := newMessagePool(packetPoolSize, logicalCapacity)
	AssertEqual(t, pool.capacity(), logicalCapacity)
	for shardIndex := range messagePoolShardCount {
		AssertEqual(t, len(pool.shards[shardIndex].pool), 0)
	}

	message := pool.take(pool.size, 0)
	pool.release(message[:cap(message)])
	allocatedSlotCount := 0
	for shardIndex := range messagePoolShardCount {
		allocatedSlotCount += len(pool.shards[shardIndex].pool)
	}
	AssertEqual(t, allocatedSlotCount, 1)

	pool.trim(0)
	AssertEqual(t, pool.capacity(), logicalCapacity)
	for shardIndex := range messagePoolShardCount {
		AssertEqual(t, len(pool.shards[shardIndex].pool), 0)
	}

	message = pool.take(pool.size, 0)
	pool.release(message[:cap(message)])
	pool.Clear()
	AssertEqual(t, pool.capacity(), logicalCapacity)
	for shardIndex := range messagePoolShardCount {
		AssertEqual(t, len(pool.shards[shardIndex].pool), 0)
	}

	boundedPool := newMessagePool(packetPoolSize, messagePoolShardCount)
	messages := make([][]byte, 2*messagePoolShardCount)
	for index := range messages {
		messages[index] = boundedPool.take(boundedPool.size, 0)
	}
	for _, boundedMessage := range messages {
		boundedPool.release(boundedMessage[:cap(boundedMessage)])
	}
	AssertEqual(t, boundedPool.snapshot().retained, messagePoolShardCount)
	AssertEqual(t, boundedPool.capacity(), messagePoolShardCount)
}

func TestMessagePoolAggregateStatsDoesNotAllocate(t *testing.T) {
	var stats MessagePoolAggregateStats
	allocations := testing.AllocsPerRun(100, func() {
		stats = GetMessagePoolAggregateStats()
	})
	if stats.CapacityByteCount <= 0 {
		t.Fatal("aggregate pool stats reported no configured capacity")
	}
	if allocations != 0 {
		t.Fatalf("GetMessagePoolAggregateStats allocated %.0f objects, want 0", allocations)
	}
}

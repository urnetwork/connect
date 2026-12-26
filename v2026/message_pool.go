// Message buffers share bounded free lists while live owners retain exact roots.
package connect

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math"
	"math/bits"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"maps"

	"google.golang.org/protobuf/proto"

	quic "github.com/urnetwork/quic-go/v2026"
)

// new byte allocations in the connect package use pooled message buffers,
// either via `MessagePoolCopy` or `MessagePoolGet`.
// There are three rules for pooled messages:
// - an owner of a message should return the message to the pool with `MessagePoolReturn`
//   when no longer used.
// - message ownership is handed off on send/channel write.
//   If the caller wants to retain the passed message, it should call `MessagePoolShareReadOnly`
//   before calling send/channel write.
// - messages are valid only for duration of a receive callback.
//   If the receiver wants to keep the message longer, it shoudl call `MessagePoolShareReadOnly`
//   before the callback returns.
// Shared messages are returned to the pool the same as normal messages.
// `MessagePoolReturn`/`MessagePoolShareReadOnly` is a noop when using a `[]byte` that is not part of the pool.

// set this to true to tag messages with useful debugging information e.g. the creation site
const debugTags = false

// [8 byte id][1 byte tag][1 byte flags][2 byte ref count]
const MessagePoolMetaByteCount = 12
const (
	MessagePoolFlagShared          = uint8(0x01)
	messagePoolFlagDeviceTunEgress = uint8(0x02)
	messagePoolFlagSmallUnordered  = uint8(0x04)
)

// InitialMessagePoolByteCount is the initial total free-list byte budget. One
// third backs the small/full packet classes and two thirds backs the three large
// protocol-frame classes (see orderedMessagePools and ResizeMessagePools).
var InitialMessagePoolByteCount = mib(2)

const (
	// Four shards cut the measured pool-return convoy. Per-tag counters are
	// allocated only while tag stats are on (SetMessagePoolTagStats), so the
	// shards add no fixed per-tag state. The count is a power of two because
	// the immutable buffer id carries the shard in its low bits.
	messagePoolShardCount = 4
	messagePoolShardBits  = 2
	messagePoolShardMask  = messagePoolShardCount - 1
)

type messagePoolShard struct {
	stateLock sync.Mutex
	pool      [][]byte
	count     int
	maxCount  int
	// outstanding is mobile root ownership, independent of the resettable
	// diagnostic tag counters. Mobile builds maintain it inside the Get/Return
	// lock already held by the hot path; server builds compile those writes out.
	outstanding uint64
	// Device TUN egress is a subset of packet-root ownership. It is marked by
	// the SDK after acquisition and follows the root through read-only shares,
	// allowing mobile ACK admission to ignore unrelated inbound packet roots.
	deviceTunEgressOutstanding uint64
	// Cumulative since process start or ResetMessagePoolStats, kept on every
	// platform: pool balance (MessagePoolCounts, the outstanding
	// reconciliation) and the class stats read them.
	taken    uint64
	returned uint64
	created  uint64
	// Final returns the free list had no room for: garbage for the collector.
	dropped uint64
	// The per-tag split of the three counts, nil unless tag stats are on.
	tagCounts *messagePoolTagCounts
	nextId    uint64
}

// The per-tag split of a shard's taken/returned/created counts: 6 KiB a shard,
// 120 KiB over the five classes, that only the per-tag diagnostics read
// (MessagePoolStats and the V(1) pool log). The tag is the caller's uint8.
type messagePoolTagCounts struct {
	taken    [256]uint64
	returned [256]uint64
	created  [256]uint64
}

// Whether pools keep per-tag counters, guarded by messagePoolTagStatsLock.
// The pools are a process resource, so their diagnostics switch is too. The
// lock orders before every shard lock.
var (
	messagePoolTagStatsLock    sync.Mutex
	messagePoolTagStatsEnabled bool
)

// SetMessagePoolTagStats turns the per-tag split of the pool counters on or
// off and returns whether it was on. Off by default: the split costs 120 KiB
// that a mobile extension cannot spare, and only diagnostics read it
// (MessagePoolStats and the pool log, which turns it on when its V(1) level is
// enabled). Turning it on starts every tag at zero; turning it off drops the
// split. The aggregate counts are kept either way.
func SetMessagePoolTagStats(enabled bool) bool {
	// create the pools before taking the lock: their creation takes it
	pools := orderedMessagePools()
	messagePoolTagStatsLock.Lock()
	defer messagePoolTagStatsLock.Unlock()
	previous := messagePoolTagStatsEnabled
	messagePoolTagStatsEnabled = enabled
	setMessagePoolTagStatsWithLock(pools, enabled)
	return previous
}

// Allocates or drops the per-tag counters of pools.
func setMessagePoolTagStatsWithLock(pools []*messagePool, enabled bool) {
	for _, pool := range pools {
		for shardIndex := range messagePoolShardCount {
			shard := &pool.shards[shardIndex]
			shard.stateLock.Lock()
			switch {
			case enabled && shard.tagCounts == nil:
				shard.tagCounts = &messagePoolTagCounts{}
			case !enabled:
				shard.tagCounts = nil
			}
			shard.stateLock.Unlock()
		}
	}
}

type messagePool struct {
	size int

	// Administrative operations are rare and serialize capacity redistribution
	// across shards. Packet-path Get/Return operations never take this lock.
	adminLock sync.Mutex
	shards    [messagePoolShardCount]messagePoolShard
	nextShard atomic.Uint64
	// The stats schedule whose passes this pool's operations run, set before
	// the pool is shared. Nil runs none.
	stats *poolStatsSchedule
}

func newMessagePool(size int, maxCount int) *messagePool {
	mp := &messagePool{size: size}
	mp.Resize(maxCount)
	messagePoolTagStatsLock.Lock()
	defer messagePoolTagStatsLock.Unlock()
	if messagePoolTagStatsEnabled {
		setMessagePoolTagStatsWithLock([]*messagePool{mp}, true)
	}
	return mp
}

func (self *messagePool) Resize(maxCount int) {
	self.adminLock.Lock()
	defer self.adminLock.Unlock()

	for shardIndex := range messagePoolShardCount {
		shardCapacity := maxCount / messagePoolShardCount
		if shardIndex < maxCount%messagePoolShardCount {
			shardCapacity += 1
		}
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		if shardCapacity < shard.count {
			shard.count = shardCapacity
		}
		if shardCapacity < len(shard.pool) {
			// Capacity is a logical bound, not a reason to preallocate one
			// slice header per possible retained buffer. This matters for the
			// multi-GiB server limits, where an empty dense index consumed
			// hundreds of MiB before the first packet arrived.
			newPool := make([][]byte, shard.count)
			copy(newPool, shard.pool[:shard.count])
			shard.pool = newPool
		}
		shard.maxCount = shardCapacity
		shard.stateLock.Unlock()
	}
}

func (self *messagePool) capacity() int {
	capacity := 0
	for shardIndex := range messagePoolShardCount {
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		capacity += shard.maxCount
		shard.stateLock.Unlock()
	}
	return capacity
}

type messagePoolSnapshot struct {
	capacity                   int
	retained                   int
	deviceTunEgressOutstanding uint64
	taken                      uint64
	returned                   uint64
	created                    uint64
	dropped                    uint64
}

// snapshot samples one shard at a time. Fields within a shard describe one
// locked cut; their class aggregate is not one simultaneous cross-shard cut.
// Never hold an earlier packet Get/Return shard while waiting for a later one.
// This changes telemetry only: ownership/refcounts and every free-list capacity
// remain governed by the original single-shard packet operations.
func (self *messagePool) snapshot() messagePoolSnapshot {
	var snapshot messagePoolSnapshot
	for shardIndex := range messagePoolShardCount {
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		snapshot.capacity += shard.maxCount
		snapshot.retained += shard.count
		snapshot.deviceTunEgressOutstanding += shard.deviceTunEgressOutstanding
		snapshot.taken += shard.taken
		snapshot.returned += shard.returned
		snapshot.created += shard.created
		snapshot.dropped += shard.dropped
		shard.stateLock.Unlock()
	}
	return snapshot
}

// The per-tag counts summed over the shards, one shard at a time as snapshot
// samples. False when tag stats are off in any shard: a split that covers only
// some shards would read as low counts.
func (self *messagePool) tagSnapshot() (*messagePoolTagCounts, bool) {
	tagCounts := &messagePoolTagCounts{}
	for shardIndex := range messagePoolShardCount {
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		shardTagCounts := shard.tagCounts
		if shardTagCounts == nil {
			shard.stateLock.Unlock()
			return nil, false
		}
		for tag := range 256 {
			tagCounts.taken[tag] += shardTagCounts.taken[tag]
			tagCounts.returned[tag] += shardTagCounts.returned[tag]
			tagCounts.created[tag] += shardTagCounts.created[tag]
		}
		shard.stateLock.Unlock()
	}
	return tagCounts, true
}

func (self *messagePool) resetStats() {
	for shardIndex := range messagePoolShardCount {
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		shard.taken = 0
		shard.returned = 0
		shard.created = 0
		shard.dropped = 0
		if shard.tagCounts != nil {
			*shard.tagCounts = messagePoolTagCounts{}
		}
		shard.stateLock.Unlock()
	}
}

func (self *messagePool) warm(count int) {
	self.adminLock.Lock()
	defer self.adminLock.Unlock()

	count = min(count, self.capacity())
	for shardIndex := range messagePoolShardCount {
		targetCount := count / messagePoolShardCount
		if shardIndex < count%messagePoolShardCount {
			targetCount += 1
		}
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		targetCount = min(targetCount, shard.maxCount)
		for shard.count < targetCount {
			poolMessage := make([]byte, self.size+MessagePoolMetaByteCount)
			shard.nextId += 1
			id := shard.nextId<<messagePoolShardBits | uint64(shardIndex)
			binary.BigEndian.PutUint64(poolMessage[self.size:], id)
			poolMessage[self.size+8] = 255
			if shard.count < len(shard.pool) {
				shard.pool[shard.count] = poolMessage
			} else {
				shard.pool = append(shard.pool, poolMessage)
			}
			shard.count += 1
		}
		shard.stateLock.Unlock()
	}
}

func (self *messagePool) Clear() {
	self.adminLock.Lock()
	defer self.adminLock.Unlock()

	for shardIndex := range messagePoolShardCount {
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		shard.pool = nil
		shard.count = 0
		shard.stateLock.Unlock()
	}
}

// trim drops free buffers above maxRetained without shrinking the configured
// capacity. A later burst can therefore refill the same bounded free list;
// unlike Resize, this is decay of an idle high-water mark rather than a new
// packet-path policy.
func (self *messagePool) trim(maxRetained int) int {
	self.adminLock.Lock()
	defer self.adminLock.Unlock()

	maxRetained = max(0, min(maxRetained, self.capacity()))
	dropped := 0
	for shardIndex := range messagePoolShardCount {
		shardTarget := maxRetained / messagePoolShardCount
		if shardIndex < maxRetained%messagePoolShardCount {
			shardTarget += 1
		}
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		if shardTarget < shard.count {
			dropped += shard.count - shardTarget
			shard.count = shardTarget
		}
		if shard.count < len(shard.pool) {
			// Preserve the configured maxCount while releasing the dense index
			// that described an earlier high-water mark. It will grow lazily on
			// later returns, just like the buffer working set itself.
			newPool := make([][]byte, shard.count)
			copy(newPool, shard.pool[:shard.count])
			shard.pool = newPool
		}
		shard.stateLock.Unlock()
	}
	return dropped
}

func (self *messagePool) shardFor(poolMessage []byte) (*messagePoolShard, uint64) {
	id := binary.BigEndian.Uint64(poolMessage[self.size:])
	return &self.shards[id&messagePoolShardMask], id
}

// take removes and initializes one buffer under one of four bounded shard
// locks. Metadata and stats stay in the same critical section; allocation on
// a miss remains outside it. The payload is intentionally not zeroed.
func (self *messagePool) take(n int, tag uint8) []byte {
	shardIndex := int((self.nextShard.Add(1) - 1) & messagePoolShardMask)
	shard := &self.shards[shardIndex]
	shard.stateLock.Lock()
	if 0 < shard.count {
		poolMessage := shard.pool[shard.count-1]
		shard.pool[shard.count-1] = nil
		shard.count -= 1

		id := binary.BigEndian.Uint64(poolMessage[self.size:])
		count := binary.BigEndian.Uint16(poolMessage[self.size+10:])
		if count != 0 {
			shard.stateLock.Unlock()
			err := fmt.Errorf("message[%d] already taken", id)
			DefaultLogger().Errorf("[mp]%s", ErrorJson(err, debug.Stack()))
			panic(err)
		}
		tagCounts := shard.tagCounts
		if poolMessage[self.size+8] == 255 {
			shard.created += 1
			if tagCounts != nil {
				tagCounts.created[tag] += 1
			}
		}
		shard.taken += 1
		if tagCounts != nil {
			tagCounts.taken[tag] += 1
		}
		if messagePoolTrackPacketOutstanding && isPacketPoolSize(self.size) {
			shard.outstanding += 1
		}
		poolMessage[self.size+8] = tag
		poolMessage[self.size+9] = 0
		binary.BigEndian.PutUint16(poolMessage[self.size+10:], 1)
		checkStats := shard.taken&poolStatsCheckMask == 0
		shard.stateLock.Unlock()
		if checkStats && self.stats != nil {
			self.stats.check()
		}
		return poolMessage[:n]
	}

	// Reserve the unique id and update stats under the lock, but allocate after
	// unlocking: a pool miss must not convoy unrelated returns behind the
	// runtime allocator or a GC assist.
	shard.nextId += 1
	id := shard.nextId<<messagePoolShardBits | uint64(shardIndex)
	shard.created += 1
	shard.taken += 1
	if tagCounts := shard.tagCounts; tagCounts != nil {
		tagCounts.created[tag] += 1
		tagCounts.taken[tag] += 1
	}
	if messagePoolTrackPacketOutstanding && isPacketPoolSize(self.size) {
		shard.outstanding += 1
	}
	checkStats := shard.taken&poolStatsCheckMask == 0
	shard.stateLock.Unlock()

	poolMessage := make([]byte, self.size+MessagePoolMetaByteCount)
	binary.BigEndian.PutUint64(poolMessage[self.size:], id)
	poolMessage[self.size+8] = tag
	binary.BigEndian.PutUint16(poolMessage[self.size+10:], 1)
	if checkStats && self.stats != nil {
		self.stats.check()
	}
	return poolMessage[:n]
}

// release decrements the reference count and, on its final return, inserts the
// buffer into its acquisition shard in the same critical section. The
// immutable id chooses the shard without a global lock.
func (self *messagePool) release(poolMessage []byte) bool {
	shard, id := self.shardFor(poolMessage)
	shard.stateLock.Lock()
	tag := poolMessage[self.size+8]
	count := binary.BigEndian.Uint16(poolMessage[self.size+10:])
	if count == 0 {
		shard.stateLock.Unlock()
		// Double-return: log unconditionally so production sees it, but do the
		// stack capture/log write outside the hot pool lock.
		err := fmt.Errorf("[mp]return message[%d] not taken", id)
		stack := debug.Stack()
		DefaultLogger().Errorf("[mp]%s", ErrorJson(err, stack))
		messagePoolViolation(err, stack)
		return false
	}
	if 1 < count {
		binary.BigEndian.PutUint16(poolMessage[self.size+10:], count-1)
		shard.stateLock.Unlock()
		return false
	}

	flags := poolMessage[self.size+9]
	poolMessage[self.size+8] = 0
	poolMessage[self.size+9] = 0
	binary.BigEndian.PutUint16(poolMessage[self.size+10:], 0)
	shard.returned += 1
	if tagCounts := shard.tagCounts; tagCounts != nil {
		tagCounts.returned[tag] += 1
	}
	if messagePoolTrackPacketOutstanding && isPacketPoolSize(self.size) {
		shard.outstanding -= 1
	}
	if flags&messagePoolFlagDeviceTunEgress != 0 {
		if shard.deviceTunEgressOutstanding == 0 {
			shard.stateLock.Unlock()
			panic("negative device TUN egress packet ownership")
		}
		shard.deviceTunEgressOutstanding -= 1
	}
	if shard.count < len(shard.pool) {
		// The payload does not need to be zeroed.
		shard.pool[shard.count] = poolMessage
		shard.count += 1
	} else if shard.count < shard.maxCount {
		// Grow only when a returned high-water mark needs another slot. The
		// ordinary take/return cycle continues to use the branch above, so
		// multi-GiB logical limits add no allocation to the steady hot path.
		shard.pool = append(shard.pool, poolMessage)
		shard.count += 1
	} else {
		shard.dropped += 1
	}
	checkStats := shard.returned&poolStatsCheckMask == 0
	shard.stateLock.Unlock()
	if checkStats && self.stats != nil {
		self.stats.check()
	}
	return true
}

const (
	// The small packet/control class fits ordinary IPv4/IPv6 TCP ACKs,
	// including TCP options, without making every 40--100 byte ACK retain a
	// 2-KiB packet root. It is also useful for the compact Transfer ACK and
	// other control frames selected by the generic MessagePoolGet path.
	smallPacketPoolSize = 256
	// The full packet class is sized to hold a device MTU packet (see
	// `DefaultMtu`) plus headers.
	packetPoolSize = 2048

	// Keep the packet classes within the historical packet-byte budget. One
	// quarter is ample for thousands of small ACK/control roots while the
	// remaining three quarters preserve the full-MTU working set.
	smallPacketPoolBudgetDivisor = 4
)

func isPacketPoolSize(poolSize int) bool {
	return poolSize == smallPacketPoolSize || poolSize == packetPoolSize
}

func splitPacketPoolByteCount(byteCount ByteCount) (small ByteCount, full ByteCount) {
	byteCount = max(0, byteCount)
	small = byteCount / smallPacketPoolBudgetDivisor
	return small, byteCount - small
}

// free list retention floors preserve a working reuse set on the hot paths
// even under a tiny budget. there is no in-flight cap here; `Get` always
// allocates on an empty list, so a zeroed class costs reuse, not liveness.
const packetPoolFloorByteCount = 256 * 1024

func packetPoolFloorCount(poolSize int) int {
	smallBytes, fullBytes := splitPacketPoolByteCount(packetPoolFloorByteCount)
	if poolSize == smallPacketPoolSize {
		return int(smallBytes) / poolSize
	}
	return int(fullBytes) / poolSize
}

// Keep the large-class floor constant in bytes, not buffers. That prevents a
// newly-added larger class from multiplying the minimum retained footprint.
const largeObjectPoolFloorByteCount = 256 * 1024

func largeObjectPoolFloorCount(poolSize int) int {
	// Preserve the two existing floors. The extended class can reuse only
	// the caller's remaining large-object allowance and trims to zero.
	if 8192 < poolSize {
		return 0
	}
	return max(1, largeObjectPoolFloorByteCount/poolSize)
}

var orderedMessagePools = sync.OnceValue(func() []*messagePool {
	// Preserve the historical one-third packet / two-thirds large-object
	// initial split. The packet third is now divided between the small and
	// full-MTU classes; the large classes share their existing aggregate cap.
	// Keep 4096 and 8192 so existing roots retain their allocation geometry.
	// 12288 payload bytes plus the 12-byte metadata tail expose cap 12300,
	// distinct from ordinary allocator-rounded append/protobuf capacities.
	// This covers eight 1280-byte IP packets plus complete Transfer and AEAD
	// metadata; full contract proofs can be larger. The existing aggregate
	// free allowance and zero extended-class floor stay unchanged.
	// Larger encodings remain unpooled; no wire or admission cap is raised.
	poolSizes := []int{smallPacketPoolSize, packetPoolSize, 4096, 8192, 12288}
	initialPacketBytes := InitialMessagePoolByteCount / 3
	initialSmallPacketBytes, initialFullPacketBytes :=
		splitPacketPoolByteCount(initialPacketBytes)
	initialLargeClassBytes := (InitialMessagePoolByteCount - initialPacketBytes) / ByteCount(len(poolSizes)-2)
	pools := []*messagePool{}
	for _, poolSize := range poolSizes {
		poolByteCount := initialLargeClassBytes
		switch poolSize {
		case smallPacketPoolSize:
			poolByteCount = initialSmallPacketBytes
		case packetPoolSize:
			poolByteCount = initialFullPacketBytes
		}
		pools = append(
			pools,
			newMessagePool(poolSize, int(poolByteCount/ByteCount(poolSize))),
		)
	}

	// The per-tag pool log reads the split: an operator who enables it gets
	// counts from pool creation on.
	if DefaultLogger().V(1).Enabled() {
		func() {
			messagePoolTagStatsLock.Lock()
			defer messagePoolTagStatsLock.Unlock()
			messagePoolTagStatsEnabled = true
			setMessagePoolTagStatsWithLock(pools, true)
		}()
	}

	startPoolStats(pools, poolStatsInterval, poolStatsEnabled, poolStats)

	return pools
})

// The pause between two pool stats passes.
const poolStatsInterval = 60 * time.Second

// Every this many takes, and final returns, of a pool shard, the operation
// checks whether a pool stats pass is due. A power of two less one, so a
// check is a mask of the shard's count, which the operation updates anyway
// under its lock.
const poolStatsCheckMask = 15

// A pool stats schedule: a pass over the pools at their first use, then again
// once interval has passed since the last pass ended, run by the pool
// operation that finds it due. No goroutine runs it or waits for it: a loop
// parked between passes held about 16 KiB of stack, and a timer callback
// (time.AfterFunc) started a goroutine for every pass, for a log that is off
// unless the operator raises the level.
//
// A pass is due only while enabled reads true; poolStats logs nothing
// otherwise, so a schedule that is not enabled skips the pass and its clock
// read, and its operations pay one level read per check. Each check reads the
// level, as each pass did, so a level raised at runtime (sdk SetLogVerbosity)
// starts the lines with the next check. Counts change only through operations,
// and every one in poolStatsCheckMask+1 of a shard checks, so a pass reports
// the counts as they are within that many operations of each shard; while the
// pools are idle there is no new count to report, and the pass that would
// repeat the last one runs with the next operation instead. A pass that panics
// ends the passes. Safe for concurrent use: one pass runs at a time, and a
// check that finds one running skips.
type poolStatsSchedule struct {
	pools    []*messagePool
	interval time.Duration
	enabled  func() bool
	pass     func(pools []*messagePool)

	// The schedule's clock origin. The next pass is due at this plus
	// nextPassOffset, in its monotonic reading.
	startTime      time.Time
	nextPassOffset atomic.Int64
	passing        atomic.Bool
	ended          atomic.Bool
}

// Runs pass over the pools now, when enabled reads true, and attaches the
// schedule to the pools, whose operations run the next passes. Called before
// the pools are shared.
func startPoolStats(
	pools []*messagePool,
	interval time.Duration,
	enabled func() bool,
	pass func(pools []*messagePool),
) {
	schedule := &poolStatsSchedule{
		pools:     pools,
		interval:  interval,
		enabled:   enabled,
		pass:      pass,
		startTime: time.Now(),
	}
	for _, pool := range pools {
		pool.stats = schedule
	}
	schedule.check()
}

// Runs a pass when one is due. Called with no pool lock held.
func (self *poolStatsSchedule) check() {
	if self.ended.Load() || !self.enabled() {
		return
	}
	if time.Since(self.startTime) < time.Duration(self.nextPassOffset.Load()) {
		return
	}
	if !self.passing.CompareAndSwap(false, true) {
		return
	}
	defer self.passing.Store(false)
	// a pass that ended since the read above moved the next one
	if self.ended.Load() || time.Since(self.startTime) < time.Duration(self.nextPassOffset.Load()) {
		return
	}
	if r := HandleError(func() { self.pass(self.pools) }); r != nil {
		self.ended.Store(true)
		return
	}
	self.nextPassOffset.Store(int64(time.Since(self.startTime) + self.interval))
}

// Whether poolStats logs: the default logger's V(1).
func poolStatsEnabled() bool {
	return DefaultLogger().V(1).Enabled()
}

// poolStats is one pass: the per-tag pool lines, when the default logger's
// V(1) is enabled.
func poolStats(pools []*messagePool) {
	// Per-tag pool efficiency is developer diagnostics: one line per pool
	// per tag per cycle, which made this the largest single log source in
	// the embedding services. Skip the whole pass unless the operator opts
	// in, so the snapshots, the caller joins, and the debug lock are not
	// paid for either. Embedders that need the aggregate without the
	// volume read `MessagePoolCounts`/`MessagePoolUnpooledCounts`.
	if v := DefaultLogger().V(1); v.Enabled() {
		// The split is off by default. A level enabled later turns it on,
		// and the lines start with the next pass.
		func() {
			messagePoolTagStatsLock.Lock()
			defer messagePoolTagStatsLock.Unlock()
			if !messagePoolTagStatsEnabled {
				messagePoolTagStatsEnabled = true
				setMessagePoolTagStatsWithLock(pools, true)
			}
		}()
		for _, pool := range pools {
			tagCounts, ok := pool.tagSnapshot()
			if !ok {
				continue
			}
			for tag := range 256 {
				taken := tagCounts.taken[tag]
				returned := tagCounts.returned[tag]
				created := tagCounts.created[tag]
				if 0 < taken {
					ratio := float32(returned) / float32(taken)
					reuse := float32(taken-created) / float32(taken)
					var caller string
					func() {
						debugStateLock.Lock()
						defer debugStateLock.Unlock()
						caller = strings.Join(slices.Collect(maps.Keys(tagCallers[uint8(tag)])), "/")
					}()

					v.Infof("pool[%d] tag=%d [%s] r=%d/t=%d/c=%d = %.2f%% return / %.2f%% reuse\n", pool.size, tag, caller, returned, taken, created, 100*ratio, 100*reuse)
				}
			}
		}

		if taken, byteCount := MessagePoolUnpooledCounts(); 0 < taken {
			v.Infof("pool[unpooled] t=%d bytes=%d\n", taken, byteCount)
		}
	}
}

// ResizeMessagePools bounds free retention, never live owners. The two-argument
// form first funds the existing 4/8-KiB floors, then splits the remaining large
// allowance across all three large classes. The extended class has no floor.
// The one-argument compatibility form keeps its two historical large caps;
// the added class retains no free roots under that form. Packet caps keep 1:3.
// Safe to call at runtime; outstanding shares keep their original lifetime.
func ResizeMessagePools(packetByteCount ByteCount, largeObjectByteCounts ...ByteCount) {
	pools := orderedMessagePools()
	largeObjectPoolCount := 0
	largeObjectFloorByteCount := ByteCount(0)
	for _, pool := range pools {
		if !isPacketPoolSize(pool.size) {
			largeObjectPoolCount += 1
			largeObjectFloorByteCount += ByteCount(largeObjectPoolFloorCount(pool.size) * pool.size)
		}
	}
	largeObjectExtraByteCount := ByteCount(0)
	if 0 < len(largeObjectByteCounts) {
		largeObjectExtraByteCount = max(0, max(0, largeObjectByteCounts[0])-largeObjectFloorByteCount) / ByteCount(largeObjectPoolCount)
	}
	smallPacketByteCount, fullPacketByteCount := splitPacketPoolByteCount(packetByteCount)
	for _, pool := range pools {
		switch pool.size {
		case smallPacketPoolSize:
			pool.Resize(max(
				packetPoolFloorCount(pool.size),
				int(smallPacketByteCount/ByteCount(pool.size)),
			))
		case packetPoolSize:
			pool.Resize(max(
				packetPoolFloorCount(pool.size),
				int(fullPacketByteCount/ByteCount(pool.size)),
			))
		default:
			floorCount := largeObjectPoolFloorCount(pool.size)
			if len(largeObjectByteCounts) == 0 {
				capacity := 0
				if 0 < floorCount {
					capacity = max(floorCount, int(max(0, packetByteCount)/ByteCount(pool.size)))
				}
				pool.Resize(capacity)
			} else {
				pool.Resize(floorCount + int(largeObjectExtraByteCount/ByteCount(pool.size)))
			}
		}
	}
}

// The free lists' share of a process memory budget
// (ResizeMessagePoolsForMemoryBudget): together they retain at most a
// sixteenth of it, 2 MiB at the iOS packet tunnel's 32 MiB.
const messagePoolMemoryBudgetShareDivisor = 16

// Each class's part of the share, in 32nds. The parts follow what the
// transfer path takes in a tunnel start's burst: the 12-KiB class holds a
// coalesced 8-frame Pack, its wire and its opened root, 15; the 2-KiB class
// holds every tun packet the device sends and each single-frame Pack, 12; the
// 256-byte class the acknowledgements and control frames, 2; the 4- and 8-KiB
// classes the Packs of 2 to 5 frames, which the measured starts barely used,
// 1 and 2. At 32 MiB: 80, 384, 512, 16 and 16 buffers.
const messagePoolMemoryBudgetClassPartCount = 32

func messagePoolMemoryBudgetClassParts(poolSize int) ByteCount {
	switch poolSize {
	case smallPacketPoolSize:
		return 2
	case packetPoolSize:
		return 12
	case 4096:
		return 1
	case 8192:
		return 2
	case 12288:
		return 15
	default:
		return 0
	}
}

// MessagePoolMemoryBudgetShareByteCount is the bytes the free lists may
// retain at a process memory budget (ResizeMessagePoolsForMemoryBudget): a
// sixteenth of it. Zero for a nonpositive budget.
func MessagePoolMemoryBudgetShareByteCount(budgetByteCount ByteCount) ByteCount {
	return max(0, budgetByteCount) / messagePoolMemoryBudgetShareDivisor
}

// The free-list capacity of a class at a process memory budget, in buffers:
// its part of the share, and at least one buffer a shard, so no class drops
// every buffer returned to it.
func messagePoolMemoryBudgetCapacity(poolSize int, budgetByteCount ByteCount) int {
	shareByteCount := MessagePoolMemoryBudgetShareByteCount(budgetByteCount)
	parts := messagePoolMemoryBudgetClassParts(poolSize)
	classByteCount := shareByteCount/messagePoolMemoryBudgetClassPartCount*parts +
		shareByteCount%messagePoolMemoryBudgetClassPartCount*parts/messagePoolMemoryBudgetClassPartCount
	return max(messagePoolShardCount, int(classByteCount/ByteCount(poolSize)))
}

// ResizeMessagePoolsForMemoryBudget sizes every class's free list from a
// process memory budget, the same rule on every platform: the classes
// together may retain a sixteenth of the budget
// (MessagePoolMemoryBudgetShareByteCount), split by
// messagePoolMemoryBudgetClassParts, and each at least one buffer a shard (4
// buffers, 105 KiB over the five classes, which binds only for the 4- and
// 8-KiB classes below an 8-MiB budget). Returns the bytes the classes may
// retain.
//
// The share is what lets the steady receive and send working set and a
// start's burst reuse their roots instead of dropping them for the collector.
// At the iOS packet tunnel's 32 MiB the earlier mobile caps (256 KiB of
// packet classes, 512 KiB of large) went to the 4- and 8-KiB floors and left
// the 12-KiB class none: every coalesced 8-frame Pack the device received
// allocated and dropped a fresh 12-KiB root, about 9 MB of garbage over a
// start of 5,000 frames, and a 64-Pack burst dropped 2-KiB roots past the
// 96 buffers that class kept. What is retained is bounded by the share; what
// a burst holds past it is still allocated, and dropped when it returns.
//
// Like ResizeMessagePools it bounds free retention, never live owners, and is
// safe to call at runtime.
func ResizeMessagePoolsForMemoryBudget(budgetByteCount ByteCount) ByteCount {
	var capacityByteCount ByteCount
	for _, pool := range orderedMessagePools() {
		capacity := messagePoolMemoryBudgetCapacity(pool.size, budgetByteCount)
		pool.Resize(capacity)
		capacityByteCount += ByteCount(capacity * pool.size)
	}
	return capacityByteCount
}

func messagePoolPacketWarmByteCounts(packetByteCount ByteCount) (
	smallWarmByteCount ByteCount,
	fullWarmByteCount ByteCount,
) {
	packetByteCount = max(0, packetByteCount)
	smallWarmByteCount = packetByteCount / 2
	fullWarmByteCount = packetByteCount - smallWarmByteCount
	var smallCapacityByteCount ByteCount
	var fullCapacityByteCount ByteCount
	for _, pool := range orderedMessagePools() {
		switch pool.size {
		case smallPacketPoolSize:
			smallCapacityByteCount = ByteCount(pool.capacity() * pool.size)
		case packetPoolSize:
			fullCapacityByteCount = ByteCount(pool.capacity() * pool.size)
		}
	}
	smallWarmByteCount = min(smallWarmByteCount, smallCapacityByteCount)
	fullWarmByteCount = min(fullWarmByteCount, fullCapacityByteCount)
	remainingByteCount := packetByteCount - smallWarmByteCount - fullWarmByteCount
	additionalSmallByteCount := min(
		remainingByteCount,
		smallCapacityByteCount-smallWarmByteCount,
	)
	smallWarmByteCount += additionalSmallByteCount
	remainingByteCount -= additionalSmallByteCount
	fullWarmByteCount += min(
		remainingByteCount,
		fullCapacityByteCount-fullWarmByteCount,
	)
	return
}

// WarmMessagePoolsTo pre-allocates at most packetByteCount across the small and
// full-MTU packet classes. The warm bytes split evenly until one class reaches
// its configured capacity, then its unused share moves to the other class.
// This lets a tiny mobile cap warm its entire 1:3-sized reuse set instead of
// accidentally keeping only one quarter of it.
// Large protocol-frame classes are not on the same cold-start path and stay cold.
//
// This parameterized form lets memory-constrained mobile embedders retain a
// smaller reuse set without changing the server default or the configured
// burst capacity. Call once at process start after sizing the pools; do not
// call directly from a memory-pressure path.
func WarmMessagePoolsTo(packetByteCount ByteCount) {
	smallWarmByteCount, fullWarmByteCount :=
		messagePoolPacketWarmByteCounts(packetByteCount)
	for _, pool := range orderedMessagePools() {
		switch pool.size {
		case smallPacketPoolSize:
			pool.warm(min(pool.capacity(), int(smallWarmByteCount/ByteCount(pool.size))))
		case packetPoolSize:
			pool.warm(min(pool.capacity(), int(fullWarmByteCount/ByteCount(pool.size))))
		}
	}
}

// WarmMessagePools preserves the historical 1-MiB startup reuse set used by
// desktop and server processes.
func WarmMessagePools() {
	WarmMessagePoolsTo(mib(1))
}

// TrimMessagePoolsTo drops an idle burst's excess free buffers while
// preserving a caller-selected packet reuse set and every class's configured
// capacity. The existing 4/8-KiB classes retain their 256-KiB floors; the
// extended class trims to zero. Buffers held by consumers are untouched; returns
// may refill the original capacity during the next burst.
func TrimMessagePoolsTo(packetByteCount ByteCount) ByteCount {
	smallWarmByteCount, fullWarmByteCount :=
		messagePoolPacketWarmByteCounts(packetByteCount)
	var droppedByteCount ByteCount
	for _, pool := range orderedMessagePools() {
		switch pool.size {
		case smallPacketPoolSize:
			droppedByteCount += ByteCount(
				pool.trim(min(pool.capacity(), int(smallWarmByteCount/ByteCount(pool.size)))) * pool.size,
			)
		case packetPoolSize:
			droppedByteCount += ByteCount(
				pool.trim(min(pool.capacity(), int(fullWarmByteCount/ByteCount(pool.size)))) * pool.size,
			)
		default:
			droppedByteCount += ByteCount(
				pool.trim(largeObjectPoolFloorCount(pool.size)) * pool.size,
			)
		}
	}
	return droppedByteCount
}

// TrimMessagePoolsToWarm preserves the historical 1-MiB packet reuse set for
// desktop and server callers.
func TrimMessagePoolsToWarm() ByteCount {
	return TrimMessagePoolsTo(mib(1))
}

// Drops every free list the packet path keeps for reuse, for an idle trim, the
// host's memory pressure or a memory backstop that trips (pool_retained.go).
// Buffers and owners in use are untouched.
func ClearMessagePools() {
	for _, pool := range orderedMessagePools() {
		pool.Clear()
	}
	// ACK-lifetime metadata and the uncommon H1 callback tails are also bounded,
	// recoverable packet-path pools. Drop them under the same host memory-
	// pressure signal; they repopulate lazily and never affect in-flight items.
	clearSendItemPool()
	// The receive side's decoded Pack owners, and the transfer frames they are
	// decoded in, are the same kind of free list.
	inboundDecodedPackOwners.clear()
	inboundDecodedTransferFrames.clear()
}

var seed = maphash.MakeSeed()
var debugStateLock sync.Mutex
var tagCallers = map[uint8]map[string]bool{}

func debugTag() uint8 {
	_, file2, line2, ok := runtime.Caller(2)
	if !ok {
		return 0
	}
	_, file3, line3, ok := runtime.Caller(3)
	if !ok {
		return 0
	}
	caller := fmt.Sprintf("%s:%d->%s:%d", file3, line3, file2, line2)
	tag := uint8(maphash.String(seed, caller))
	func() {
		debugStateLock.Lock()
		defer debugStateLock.Unlock()

		callers, ok := tagCallers[tag]
		if !ok {
			callers = map[string]bool{}
			tagCallers[tag] = callers
		}
		callers[caller] = true
	}()
	return tag
}

func ResetMessagePoolStats() {
	for _, pool := range orderedMessagePools() {
		pool.resetStats()
	}
	unpooledTakenCount.Store(0)
	unpooledTakenByteCount.Store(0)
}

// MessagePoolCounts returns the cumulative taken/returned/created message counts summed
// across all pools and tags. taken-returned is the number of pool messages currently held
// by consumers: it returns to a stable baseline when every taken buffer is eventually
// returned, so growth across a load-then-teardown cycle attributes a lost return (a buffer
// leak) even though the heap does not move (the GC quietly collects lost buffers). This is
// always tracked (independent of debugTags and of tag stats), so tests can assert pool
// balance in any build.
func MessagePoolCounts() (taken uint64, returned uint64, created uint64) {
	stats := GetMessagePoolAggregateStats()
	return stats.Taken, stats.Returned, stats.Created
}

// MessagePoolPacketOutstandingCount returns the number of small and full-MTU
// packet-class roots that consumers currently own. Shares do not increase this
// count: a buffer remains outstanding until its final MessagePoolReturn. Use
// MessagePoolPacketOutstandingByteCount for memory admission, because a small
// root costs one eighth of a full root.
//
// The call is allocation-free, but it takes each packet-pool shard lock. It is
// therefore intended for sampled admission control and telemetry, not every
// packet on unconstrained server paths.
func messagePoolPacketOutstandingSnapshot(fast bool) (uint64, ByteCount) {
	var outstandingCount uint64
	var outstandingBytes ByteCount
	for _, pool := range orderedMessagePools() {
		if !isPacketPoolSize(pool.size) {
			continue
		}
		for shardIndex := range messagePoolShardCount {
			shard := &pool.shards[shardIndex]
			shard.stateLock.Lock()
			owned := shard.outstanding
			if !fast {
				owned = 0
				if shard.returned < shard.taken {
					owned = shard.taken - shard.returned
				}
			}
			shard.stateLock.Unlock()
			outstandingCount += owned
			outstandingBytes += ByteCount(owned) * ByteCount(pool.size)
		}
	}
	return outstandingCount, outstandingBytes
}

// A pool ownership violation is a buffer returned or shared that no owner
// held. Production only logs these, because a pool cannot tell a stale return
// from a bug without knowing which owner was supposed to return the buffer.
// The violating call, though, is the one point where the offending call site is
// still on the stack, so a test may install a handler that fails there.
//
// The handler is consulted only inside the branches that already capture a
// stack and write an error log, so nothing on the take or return hot path
// changes and a nil handler leaves production byte identical.
//
// A leak has no such point: it is the absence of a return, and only
// reconciliation at a boundary can see it. MessagePoolOutstandingByteCount is
// that instrument.
var messagePoolViolationHandler atomic.Pointer[messagePoolViolationFunction]
var messagePoolViolationCount atomic.Uint64

type messagePoolViolationFunction func(err error, stack []byte)

// SetMessagePoolViolationHandler installs the handler called at each ownership
// violation, or removes it when nil, and returns the previous one. Test only:
// production installs none and keeps the log-and-continue behavior.
func SetMessagePoolViolationHandler(
	handler messagePoolViolationFunction,
) messagePoolViolationFunction {
	var previous messagePoolViolationFunction
	if previousHandler := messagePoolViolationHandler.Swap(handlerPointer(handler)); previousHandler != nil {
		previous = *previousHandler
	}
	return previous
}

func handlerPointer(handler messagePoolViolationFunction) *messagePoolViolationFunction {
	if handler == nil {
		return nil
	}
	return &handler
}

// MessagePoolViolationCount is how many ownership violations this process has
// detected since it started. Test only; production reads the log.
func MessagePoolViolationCount() uint64 {
	return messagePoolViolationCount.Load()
}

// Called outside every pool lock, from the branches that already log.
func messagePoolViolation(err error, stack []byte) {
	messagePoolViolationCount.Add(1)
	if handler := messagePoolViolationHandler.Load(); handler != nil {
		(*handler)(err, stack)
	}
}

// Outstanding roots over every size class, not only the packet classes: a
// large-object leak is invisible to the packet-only counter, and the leak that
// motivated this instrument was 1,504 buffers of one non-packet class. Always
// computed from the cumulative take and return counts, which every pool keeps
// unconditionally on every platform, so it adds nothing to the hot path.
//
// It is a reconciliation, not an ownership record: a buffer whose return is
// still in flight on another goroutine reads as outstanding, so a consumer
// must allow a bounded settle before calling a nonzero delta a leak.
func messagePoolOutstandingSnapshot() (uint64, ByteCount) {
	var outstandingCount uint64
	var outstandingBytes ByteCount
	for _, pool := range orderedMessagePools() {
		for shardIndex := range messagePoolShardCount {
			shard := &pool.shards[shardIndex]
			shard.stateLock.Lock()
			taken := shard.taken
			returned := shard.returned
			shard.stateLock.Unlock()
			if returned < taken {
				owned := taken - returned
				outstandingCount += owned
				outstandingBytes += ByteCount(owned) * ByteCount(pool.size)
			}
		}
	}
	return outstandingCount, outstandingBytes
}

// MessagePoolOutstandingCount counts roots held over every size class.
func MessagePoolOutstandingCount() uint64 {
	outstandingCount, _ := messagePoolOutstandingSnapshot()
	return outstandingCount
}

// MessagePoolOutstandingByteCount charges each held root its full size class,
// over every size class. See messagePoolOutstandingSnapshot for what it can
// and cannot see.
func MessagePoolOutstandingByteCount() ByteCount {
	_, outstandingBytes := messagePoolOutstandingSnapshot()
	return outstandingBytes
}

func MessagePoolPacketOutstandingCount() uint64 {
	outstanding, _ := messagePoolPacketOutstandingSnapshot(
		messagePoolTrackPacketOutstanding,
	)
	return outstanding
}

// MessagePoolPacketOutstandingByteCount is the allocation-free packet-root
// ownership signal used by byte-bounded mobile admission. It intentionally
// charges the size class, not len(message): a live pooled ACK owns all 256
// bytes of its root and a live MTU packet owns all 2048 bytes.
func MessagePoolPacketOutstandingByteCount() ByteCount {
	_, outstandingBytes := messagePoolPacketOutstandingSnapshot(
		messagePoolTrackPacketOutstanding,
	)
	return outstandingBytes
}

// MessagePoolPacketRootByteCount reports how many bytes of packet-class root
// ownership are represented by message. Non-packet and unpooled buffers return
// zero; they are not included in MessagePoolPacketOutstandingByteCount either.
func MessagePoolPacketRootByteCount(message []byte) ByteCount {
	switch cap(message) {
	case smallPacketPoolSize + MessagePoolMetaByteCount:
		return smallPacketPoolSize
	case packetPoolSize + MessagePoolMetaByteCount:
		return packetPoolSize
	}
	return 0
}

// MessagePoolRootByteCount reports the retained backing-store charge for a
// complete owned message. Pooled slices are charged at their size class rather
// than len(message); an unpooled slice is charged at its visible length. The
// receive reorder budget uses this for complete frame/message owners, where
// callers hold the original slice rather than an arbitrary subslice.
func MessagePoolRootByteCount(message []byte) ByteCount {
	switch cap(message) {
	case smallPacketPoolSize + MessagePoolMetaByteCount:
		return smallPacketPoolSize
	case packetPoolSize + MessagePoolMetaByteCount:
		return packetPoolSize
	case 4096 + MessagePoolMetaByteCount:
		return 4096
	case 8192 + MessagePoolMetaByteCount:
		return 8192
	case 12288 + MessagePoolMetaByteCount:
		return 12288
	default:
		return ByteCount(len(message))
	}
}

// messageHeapByteCount is what MessagePoolRootByteCount charges as the heap
// sizes it: a pooled root with its metadata, an unpooled slice at its visible
// length.
func messageHeapByteCount(message []byte) ByteCount {
	rootByteCount := MessagePoolRootByteCount(message)
	if rootByteCount+MessagePoolMetaByteCount == ByteCount(cap(message)) {
		rootByteCount += MessagePoolMetaByteCount
	}
	return HeapObjectByteCount(int(rootByteCount))
}

// This local scheduling hint is set only by the send owner, after optional
// encryption and before route publication. It never enters the wire format.
// Small no-ack messages and explicit ACKs may overtake a bulk FIFO: neither
// enters the receiver's ordered Pack queue. Unknown, reliable Packs and larger
// messages retain ordinary ordering. The pool clears all flags on reuse.
func messagePoolMarkSmallUnordered(message []byte) {
	if len(message) > smallPacketPoolSize || cap(message) != smallPacketPoolSize+MessagePoolMetaByteCount {
		return
	}
	pool := orderedMessagePools()[0]
	root := message[:cap(message)]
	shard, _ := pool.shardFor(root)
	shard.stateLock.Lock()
	if binary.BigEndian.Uint16(root[pool.size+10:]) != 0 {
		root[pool.size+9] |= messagePoolFlagSmallUnordered
	}
	shard.stateLock.Unlock()
}

func messagePoolIsSmallUnordered(message []byte) bool {
	if len(message) > smallPacketPoolSize || cap(message) != smallPacketPoolSize+MessagePoolMetaByteCount {
		return false
	}
	pool := orderedMessagePools()[0]
	root := message[:cap(message)]
	shard, _ := pool.shardFor(root)
	shard.stateLock.Lock()
	marked := root[pool.size+9]&messagePoolFlagSmallUnordered != 0 &&
		binary.BigEndian.Uint16(root[pool.size+10:]) != 0
	shard.stateLock.Unlock()
	return marked
}

// Marks a packet root as originating at the device TUN. The classification is
// idempotent and follows read-only shares until the final return. Non-packet,
// unpooled, or already-returned buffers are unchanged. The SDK calls this
// before mobile pressure admission so remote download roots cannot consume the
// client ACK reserve.
func MessagePoolMarkDeviceTunEgress(message []byte) bool {
	var pool *messagePool
	switch cap(message) {
	case smallPacketPoolSize + MessagePoolMetaByteCount:
		pool = orderedMessagePools()[0]
	case packetPoolSize + MessagePoolMetaByteCount:
		pool = orderedMessagePools()[1]
	default:
		return false
	}
	poolMessage := message[:cap(message)]
	shard, _ := pool.shardFor(poolMessage)
	shard.stateLock.Lock()
	defer shard.stateLock.Unlock()
	if binary.BigEndian.Uint16(poolMessage[pool.size+10:]) == 0 {
		return false
	}
	if poolMessage[pool.size+9]&messagePoolFlagDeviceTunEgress == 0 {
		poolMessage[pool.size+9] |= messagePoolFlagDeviceTunEgress
		shard.deviceTunEgressOutstanding += 1
	}
	return true
}

// Reports exact small/full root bytes currently owned by device-originated
// TUN packets. The snapshot is allocation-free and takes the packet shard
// locks, matching the existing sampled aggregate ownership query.
func MessagePoolDeviceTunEgressOutstandingByteCount() ByteCount {
	var byteCount ByteCount
	for _, pool := range orderedMessagePools() {
		if !isPacketPoolSize(pool.size) {
			continue
		}
		for shardIndex := range messagePoolShardCount {
			shard := &pool.shards[shardIndex]
			shard.stateLock.Lock()
			outstanding := shard.deviceTunEgressOutstanding
			shard.stateLock.Unlock()
			byteCount += ByteCount(outstanding) * ByteCount(pool.size)
		}
	}
	return byteCount
}

// MessagePoolAggregateStats is an allocation-free process-wide snapshot used
// by frequent host memory telemetry. Retained describes free-list ownership,
// which is intentionally distinct from the in-flight Taken-Returned count.
type MessagePoolAggregateStats struct {
	Taken                               uint64
	Returned                            uint64
	Created                             uint64
	Dropped                             uint64
	RetainedCount                       int
	RetainedByteCount                   ByteCount
	CapacityByteCount                   ByteCount
	PacketRetainedCount                 int
	PacketRetainedByteCount             ByteCount
	LargeObjectRetainedCount            int
	LargeObjectRetainedByteCount        ByteCount
	DeviceTunEgressOutstandingCount     uint64
	DeviceTunEgressOutstandingByteCount ByteCount
	// what quic-go's process-wide free lists hold (quic.FreeListHeld), apart
	// from the message pools' retained counts: their counts are sized from the
	// memory target (SetMemoryBudget)
	QuicFreeListRetainedCount     int
	QuicFreeListRetainedByteCount ByteCount
}

func GetMessagePoolAggregateStats() MessagePoolAggregateStats {
	var stats MessagePoolAggregateStats
	quicCount, quicByteCount := quic.FreeListHeld()
	stats.QuicFreeListRetainedCount = quicCount
	stats.QuicFreeListRetainedByteCount = ByteCount(quicByteCount)
	for _, pool := range orderedMessagePools() {
		snapshot := pool.snapshot()
		stats.Taken += snapshot.taken
		stats.Returned += snapshot.returned
		stats.Created += snapshot.created
		stats.Dropped += snapshot.dropped
		retainedByteCount := ByteCount(snapshot.retained * pool.size)
		stats.RetainedCount += snapshot.retained
		stats.RetainedByteCount += retainedByteCount
		stats.CapacityByteCount += ByteCount(snapshot.capacity * pool.size)
		if isPacketPoolSize(pool.size) {
			stats.PacketRetainedCount += snapshot.retained
			stats.PacketRetainedByteCount += retainedByteCount
			stats.DeviceTunEgressOutstandingCount +=
				snapshot.deviceTunEgressOutstanding
			stats.DeviceTunEgressOutstandingByteCount +=
				ByteCount(snapshot.deviceTunEgressOutstanding) * ByteCount(pool.size)
		} else {
			stats.LargeObjectRetainedCount += snapshot.retained
			stats.LargeObjectRetainedByteCount += retainedByteCount
		}
	}
	return stats
}

// MessagePoolClassStats combines independently locked shard samples of one size class. Capacity
// and Retained count free-list buffers; Taken/Returned/Created/Dropped are
// cumulative since process start or ResetMessagePoolStats. Dropped counts the
// final returns the free list had no room for: the buffers the class left to
// the collector.
type MessagePoolClassStats struct {
	Size     int
	Capacity int
	Retained int
	Taken    uint64
	Returned uint64
	Created  uint64
	Dropped  uint64
}

// GetMessagePoolClassStats returns one snapshot per ordered size class.
func GetMessagePoolClassStats() []*MessagePoolClassStats {
	var stats []*MessagePoolClassStats
	for _, pool := range orderedMessagePools() {
		snapshot := pool.snapshot()
		classStats := &MessagePoolClassStats{
			Size:     pool.size,
			Capacity: snapshot.capacity,
			Retained: snapshot.retained,
			Taken:    snapshot.taken,
			Returned: snapshot.returned,
			Created:  snapshot.created,
			Dropped:  snapshot.dropped,
		}
		stats = append(stats, classStats)
	}
	return stats
}

// MessagePoolStats returns each size class's returned/taken ratio by tag, for
// the tags taken since tag stats were turned on (SetMessagePoolTagStats) or
// ResetMessagePoolStats. With tag stats off each class maps to no tags.
func MessagePoolStats() map[int]map[int]float32 {
	sizeTagRatios := map[int]map[int]float32{}
	for _, pool := range orderedMessagePools() {
		tagRatios := map[int]float32{}
		sizeTagRatios[pool.size] = tagRatios
		tagCounts, ok := pool.tagSnapshot()
		if !ok {
			continue
		}
		for tag := range 256 {
			taken := tagCounts.taken[tag]
			returned := tagCounts.returned[tag]

			if 0 < taken {
				ratio := float32(returned) / float32(taken)
				tagRatios[tag] = ratio
			}
		}
	}
	return sizeTagRatios
}

/*
func MessagePool(targetSize int) (*messagePool, int) {
	for _, pool := range orderedMessagePools {
		if targetSize <= pool.size {
			return pool, pool.size
		}
	}
	// return the largest
	pool := orderedMessagePools[len(orderedMessagePools)-1]
	return pool, pool.size
}
*/

func MessagePoolReadAll(r io.Reader) ([]byte, error) {
	return MessagePoolReadAllWithTag(r, 0)
}

var ErrMessageTooLarge = errors.New("message exceeds byte limit")

// MessagePoolReadAllLimit preserves MessagePoolReadAll's ownership contract
// while putting a hard ceiling on data read from an untrusted framed stream.
// On an error it returns no buffer, so callers never need to return a partial
// message to the pool.
func MessagePoolReadAllLimit(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid message byte limit %d", maxBytes)
	}

	// Keep the lookahead bounded when the largest signed limit has no successor.
	readLimit := maxBytes
	if readLimit < math.MaxInt64 {
		readLimit += 1
	}
	message, err := MessagePoolReadAll(io.LimitReader(r, readLimit))
	if err != nil {
		return nil, err
	}
	if maxBytes < int64(len(message)) {
		MessagePoolReturn(message)
		return nil, fmt.Errorf("%w: limit %d", ErrMessageTooLarge, maxBytes)
	}
	return message, nil
}

func MessagePoolReadAllWithTag(r io.Reader, tag uint8) ([]byte, error) {
	orderedMessagePools := orderedMessagePools()
	// Stream reads historically start with one full packet-sized buffer. Do
	// not add an extra 256-byte read/copy step merely because the small class
	// now precedes it for exact-size Get/Copy calls.
	startPoolIndex := 0
	for orderedMessagePools[startPoolIndex].size != packetPoolSize {
		startPoolIndex += 1
	}

	b := orderedMessagePools[startPoolIndex].take(packetPoolSize, tag)
	i := 0
	for j := startPoolIndex; j < len(orderedMessagePools); j += 1 {
		for i < len(b) {
			n, err := r.Read(b[i:])
			if n > 0 {
				i += n
			}
			if err != nil {
				if err == io.EOF {
					return b[:i], nil
				}
				MessagePoolReturn(b)
				return nil, err
			}
			if n == 0 {
				return b[:i], nil
			}
		}

		if len(orderedMessagePools) <= j+1 {
			break
		}

		b2, _ := MessagePoolGetDetailedWithTag(orderedMessagePools[j+1].size, tag)
		copy(b2, b)
		MessagePoolReturn(b)
		b = b2
	}

	// Preserve the next power-of-two overflow allocation even when the final
	// pool class is not a power of two. Both 8192 and 12288 grow to 16384.
	outCapacity := 1 << bits.Len(uint(i))
	out := make([]byte, i, outCapacity)
	copy(out, b)
	defer MessagePoolReturn(b)
	for {
		n, err := r.Read(b)
		if n > 0 {
			out = append(out, b[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				return out, nil
			}
			// Preserve the historical contract that (non-EOF) errors yield a nil buffer
			// (callers do not expect to MessagePoolReturn on the error path).
			// We still consumed the bytes (preventing reader desync on streams).
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
	}
}

func MessagePoolCopy(message []byte) []byte {
	b, _ := MessagePoolCopyDetailed(message)
	return b
}

func MessagePoolCopyDetailed(message []byte) ([]byte, bool) {
	var tag uint8
	if debugTags {
		tag = debugTag()
	}
	return MessagePoolCopyDetailedWithTag(message, tag)
}

func MessagePoolCopyDetailedWithTag(message []byte, tag uint8) ([]byte, bool) {
	poolMessage, pooled := MessagePoolGetDetailedWithTag(len(message), tag)
	copy(poolMessage, message)
	return poolMessage, pooled
}

func MessagePoolGet(n int) []byte {
	b, _ := MessagePoolGetDetailed(n)
	return b
}

func MessagePoolGetDetailed(n int) ([]byte, bool) {
	var tag uint8
	if debugTags {
		tag = debugTag()
	}
	return MessagePoolGetDetailedWithTag(n, tag)
}

func MessagePoolGetDetailedWithTag(n int, tag uint8) ([]byte, bool) {
	orderedMessagePools := orderedMessagePools()

	// Full-MTU packets are the dominant server/provider case. Keep their
	// historical one-comparison fast path even though the small ACK/control
	// class sorts before them. Tiny messages take one additional comparison,
	// and the uncommon larger classes retain the ordered walk.
	// One unsigned range comparison covers [small+1, full]. Values below the
	// range wrap above it, so full packets do not pay two ordered comparisons.
	if uint(n-smallPacketPoolSize-1) <
		uint(packetPoolSize-smallPacketPoolSize) {
		return orderedMessagePools[1].take(n, tag), true
	}
	if n <= smallPacketPoolSize {
		return orderedMessagePools[0].take(n, tag), true
	}
	for _, pool := range orderedMessagePools[2:] {
		if n <= pool.size {
			return pool.take(n, tag), true
		}
	}
	// allocate a new message
	unpooledTakenCount.Add(1)
	unpooledTakenByteCount.Add(uint64(n))
	poolMessage := make([]byte, n+MessagePoolMetaByteCount)
	return poolMessage[:n], false
}

// The size of the largest class: MessagePoolGet takes a request of at most
// this many bytes from a pool, and allocates a longer one outside the pools.
func messagePoolLargestClassByteCount() int {
	orderedMessagePools := orderedMessagePools()
	return orderedMessagePools[len(orderedMessagePools)-1].size
}

// allocations larger than every size class are never pooled. tracked so the
// stats show whether the classes are absorbing the message traffic.
var unpooledTakenCount atomic.Uint64
var unpooledTakenByteCount atomic.Uint64

// MessagePoolUnpooledCounts returns the cumulative count and total bytes of
// allocations that exceeded every pool size class
func MessagePoolUnpooledCounts() (taken uint64, byteCount uint64) {
	return unpooledTakenCount.Load(), unpooledTakenByteCount.Load()
}

func MessagePoolReturn(message []byte) bool {
	orderedMessagePools := orderedMessagePools()

	c := cap(message)
	// Mirror Get's full-packet fast path. Server proxy batches overwhelmingly
	// return 2-KiB roots; making them scan the preceding 256-byte class measured
	// as a small but repeatable batch-throughput regression.
	if c == packetPoolSize+MessagePoolMetaByteCount {
		return orderedMessagePools[1].release(message[:c])
	}
	if c == smallPacketPoolSize+MessagePoolMetaByteCount {
		return orderedMessagePools[0].release(message[:c])
	}
	for _, pool := range orderedMessagePools[2:] {
		if c == pool.size+MessagePoolMetaByteCount {
			return pool.release(message[:c])
		}
	}
	// else drop the message, let it gc
	return false
}

func MessagePoolShareReadOnly(message []byte) []byte {
	orderedMessagePools := orderedMessagePools()

	c := cap(message)
	candidatePools := orderedMessagePools[2:]
	if c == packetPoolSize+MessagePoolMetaByteCount {
		candidatePools = orderedMessagePools[1:2]
	} else if c == smallPacketPoolSize+MessagePoolMetaByteCount {
		candidatePools = orderedMessagePools[0:1]
	}
	for _, pool := range candidatePools {
		if c == pool.size+MessagePoolMetaByteCount {
			poolMessage := message[:c]
			shard, id := pool.shardFor(poolMessage)

			notTaken := func() bool {
				shard.stateLock.Lock()
				defer shard.stateLock.Unlock()

				count := binary.BigEndian.Uint16(poolMessage[pool.size+10:])
				if count == 0 {
					return true
				}
				binary.BigEndian.PutUint16(poolMessage[pool.size+10:], count+1)
				poolMessage[pool.size+9] |= MessagePoolFlagShared
				return false
			}()
			if notTaken {
				// the stack capture and the log write stay outside the shard
				// lock, as the return path's do
				err := fmt.Errorf("[mp]share message[%d] not taken", id)
				stack := debug.Stack()
				DefaultLogger().Warningf("[mp]%s", ErrorJson(err, stack))
				messagePoolViolation(err, stack)
			}

			return message
		}
	}
	// not a pool message
	return message
}

func MessagePoolCheck(message []byte) (pooled bool, shared bool) {
	orderedMessagePools := orderedMessagePools()

	c := cap(message)
	for _, pool := range orderedMessagePools {
		if c == pool.size+MessagePoolMetaByteCount {
			poolMessage := message[:c]
			shard, _ := pool.shardFor(poolMessage)

			func() {
				shard.stateLock.Lock()
				defer shard.stateLock.Unlock()

				count := binary.BigEndian.Uint16(poolMessage[pool.size+10:])
				if 0 < count {
					pooled = true
					shared = poolMessage[pool.size+9]&MessagePoolFlagShared != 0
				}
			}()

			return
		}
	}
	// not a pool message
	return
}

func ProtoMarshal(m proto.Message) ([]byte, error) {
	var tag uint8
	if debugTags {
		tag = debugTag()
	}
	return ProtoMarshalWithTag(m, tag)
}

func ProtoMarshalWithTag(m proto.Message, tag uint8) ([]byte, error) {
	if m == nil {
		return nil, nil
	}

	buf, _ := MessagePoolGetDetailedWithTag(proto.Size(m), tag)

	// Keep append inside the payload capacity: the final bytes belong to the
	// pool, even when proto.Size underestimates the encoding.
	out, err := proto.MarshalOptions{}.MarshalAppend(buf[:0:cap(buf)-MessagePoolMetaByteCount], m)
	sameBuffer := 0 < cap(out) && &out[:1][0] == &buf[:1][0]
	if err != nil {
		MessagePoolReturn(buf)
		if !sameBuffer {
			MessagePoolReturn(out)
		}
		return nil, err
	}
	if sameBuffer {
		// Restore the full pooled view so the eventual owner can return it.
		// This includes an empty encoding that kept the original backing array.
		return buf[:len(out)], nil
	}
	// A growing or custom encoder may replace the destination, even with
	// another buffer of the same capacity. It no longer owns our scratch root.
	MessagePoolReturn(buf)
	return out, nil
}

func ProtoUnmarshal(b []byte, m proto.Message) error {
	return proto.Unmarshal(b, m)
}

func EncodeBase64(enc *base64.Encoding, src []byte) string {
	buf := MessagePoolGet(enc.EncodedLen(len(src)))
	defer MessagePoolReturn(buf)
	enc.Encode(buf, src)
	return string(buf)
}

func DecodeBase64(enc *base64.Encoding, s string) ([]byte, error) {
	sbuf := MessagePoolGet(len(s))
	defer MessagePoolReturn(sbuf)
	copy(sbuf, s)
	buf := MessagePoolGet(enc.DecodedLen(len(s)))
	n, err := enc.Decode(buf, sbuf)
	if err != nil {
		MessagePoolReturn(buf)
		return nil, err
	}
	return buf[:n], nil
}

package connect

// What the process's pools hold free for reuse: counted in the memory of the
// device that runs in it, and let go of when a memory backstop trips (owner
// 2026-12-20, "Count, trim over line").
//
// The pools are bounded free lists: the message pools (message_pool.go), the
// send items with their overflow records (transfer.go), the decoded Pack
// owners and the transfer frames they are decoded in (frame_protobuf.go), and
// quic-go's packet buffers and frames (quic.FreeListHeld). A collection
// empties none of them, so what they hold is live heap. On the phones of
// 2026-12-20 the message pools alone held 1.0 to 1.9 MiB at the Go total's
// peaks, the others about 0.6 MiB more, and no ledger charged it.
//
// Only what is free is counted. An object in use is its user's: a message's
// root, a send item and a decoded owner are charged to the transfer budgets
// from their admission until just before they come back here, so no byte is in
// a ledger and in this count at once.
//
// The trim. A backstop's reading that crosses its line, from at or under it to
// over it, empties the pools once (MemoryBackstop.reading). While the process
// stays over the line the pools fill again as traffic returns its buffers, and
// nothing empties them until a reading at or under the line has armed the
// trim again. quic-go's lists have no call that empties them: they are counted
// and not trimmed.

import (
	"slices"
	"sync"
	"unsafe"

	quic "github.com/urnetwork/quic-go/v2026"
)

// PoolRetainedStats is the heap the process's pools hold free, by pool. The
// pools are the process's: every device in a process reads the same bytes.
// Each object is counted at the slot the heap gives it.
type PoolRetainedStats struct {
	// the message pools' free buffers with their metadata, and the lists'
	// arrays. MessagePoolAggregateStats.RetainedByteCount is the same buffers
	// by their payload sizes, about a tenth less.
	MessagePoolByteCount ByteCount
	// the send items, and the records of their acknowledgements and of
	// unacknowledged sends past the inline ones
	SendItemPoolByteCount ByteCount
	// the decoded Pack owners, and the transfer frames they are decoded in
	DecodedPackPoolByteCount ByteCount
	// quic-go's free lists, by its own count (quic.FreeListHeld)
	QuicFreeListByteCount ByteCount
}

// The bytes all the pools hold free.
func (self PoolRetainedStats) TotalByteCount() ByteCount {
	return self.MessagePoolByteCount + self.SendItemPoolByteCount +
		self.DecodedPackPoolByteCount + self.QuicFreeListByteCount
}

// GetPoolRetainedStats reads what the process's pools hold free now. Each pool
// is read on its own, shard by shard, so the sum is not one cut across them.
// It allocates nothing after the first call, and takes only the pools' own
// locks, one at a time.
func GetPoolRetainedStats() PoolRetainedStats {
	sizes := poolObjectSizes()
	stats := PoolRetainedStats{
		SendItemPoolByteCount: ByteCount(len(sendItemPool))*sizes.sendItem +
			ByteCount(len(sendAckSetOverflowPool))*sizes.sendAckSetOverflow +
			ByteCount(len(noAckSendSetOverflowPool))*sizes.noAckSendSetOverflow,
		DecodedPackPoolByteCount: ByteCount(inboundDecodedPackOwners.freeCount())*sizes.decodedPackOwner +
			ByteCount(inboundDecodedTransferFrames.freeCount())*sizes.decodedTransferFrame,
	}
	for i, pool := range orderedMessagePools() {
		stats.MessagePoolByteCount += pool.retainedByteCount(sizes.messages[i])
	}
	_, quicByteCount := quic.FreeListHeld()
	stats.QuicFreeListByteCount = ByteCount(quicByteCount)
	return stats
}

// The heap slot of one object of each pool. messages follows
// orderedMessagePools.
type poolObjectSizeTable struct {
	messages             []ByteCount
	sendItem             ByteCount
	sendAckSetOverflow   ByteCount
	noAckSendSetOverflow ByteCount
	decodedPackOwner     ByteCount
	decodedTransferFrame ByteCount
}

var poolObjectSizes = sync.OnceValue(func() *poolObjectSizeTable {
	sizes := &poolObjectSizeTable{
		sendItem:             heapPointerObjectByteCount(unsafe.Sizeof(sendItem{})),
		sendAckSetOverflow:   heapPointerObjectByteCount(unsafe.Sizeof(sendAckSetOverflow{})),
		noAckSendSetOverflow: heapPointerObjectByteCount(unsafe.Sizeof(noAckSendSetOverflow{})),
		decodedPackOwner:     heapPointerObjectByteCount(unsafe.Sizeof(decodedPackOwner{})),
		decodedTransferFrame: heapPointerObjectByteCount(unsafe.Sizeof(decodedTransferFrame{})),
	}
	for _, pool := range orderedMessagePools() {
		sizes.messages = append(sizes.messages, heapBytesByteCount(uintptr(pool.size+MessagePoolMetaByteCount)))
	}
	return sizes
})

// The heap slot of byteCount bytes that hold no pointer: a nil slice grown to
// them takes the allocator's size class.
func heapBytesByteCount(byteCount uintptr) ByteCount {
	return ByteCount(cap(slices.Grow([]byte(nil), int(byteCount))))
}

// The heap slot of an object of byteCount bytes that holds pointers: past 512
// bytes the runtime puts an 8-byte header before it (runtime mallocHeaderSize,
// minSizeForMallocHeader).
func heapPointerObjectByteCount(byteCount uintptr) ByteCount {
	if 512 < byteCount {
		byteCount += 8
	}
	return heapBytesByteCount(byteCount)
}

// The bytes the class's free buffers hold, at rootByteCount a buffer, with the
// lists' arrays.
func (self *messagePool) retainedByteCount(rootByteCount ByteCount) ByteCount {
	var byteCount ByteCount
	for shardIndex := range messagePoolShardCount {
		shard := &self.shards[shardIndex]
		shard.stateLock.Lock()
		byteCount += ByteCount(shard.count)*rootByteCount +
			ByteCount(cap(shard.pool))*ByteCount(unsafe.Sizeof([]byte(nil)))
		shard.stateLock.Unlock()
	}
	return byteCount
}

// The lines the process's readings are over now, for the trim: the pools are
// the process's, and so are the readings, so backstops with one line (the
// devices of a hosted process) cross it together and empty the pools once.
type poolTrimLines struct {
	stateLock sync.Mutex
	// a line from the reading that crossed it until one at or under it
	overLines map[ByteCount]struct{}
}

var processPoolTrimLines = &poolTrimLines{overLines: map[ByteCount]struct{}{}}

// Takes one new reading against a line. Returns whether it crossed the line:
// over it, where the last reading against it was not. Only a new reading may
// be passed: a standing one says nothing new.
func (self *poolTrimLines) cross(lineByteCount ByteCount, readingByteCount ByteCount) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if readingByteCount <= lineByteCount {
		delete(self.overLines, lineByteCount)
		return false
	}
	if _, over := self.overLines[lineByteCount]; over {
		return false
	}
	self.overLines[lineByteCount] = struct{}{}
	return true
}

// Empties the pools for a backstop that tripped, and returns the bytes they
// held (PoolRetainedStats), less quic-go's. Takes only the pools' own locks,
// one at a time, as a Get and a Return do, so a buffer is either still free,
// and dropped for the collector, or already handed out, and untouched. The
// caller holds no lock of a memory budget.
func trimRetainedPools() ByteCount {
	stats := GetPoolRetainedStats()
	ClearMessagePools()
	return stats.TotalByteCount() - stats.QuicFreeListByteCount
}

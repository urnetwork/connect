package connect

// A memory backstop that trips empties the process's pools of the buffers they
// hold free, once for each crossing of its line (memory_backstop.go,
// pool_retained.go; owner 2026-12-20, "Count, trim over line"). Root cause: the
// pools let go of their buffers only when the host asked (ClearMessagePools), so
// on the phones of 2026-12-20 the message pools alone held 1.0 to 1.9 MiB of
// live heap while the process sat at its limit and the collector ran 30 to 40
// times a second.
//
// Every reading is the test's own. Each test runs in a process of its own
// (allocationsInFreshProcess): the pools are the process's, and a goroutine an
// earlier test left behind returns buffers to them.

import (
	"bytes"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// The free buffers and objects of each pool the trim empties, by name.
func memoryBackstopTrimTestFreeCounts() map[string]int {
	counts := map[string]int{}
	for _, stats := range GetMessagePoolClassStats() {
		counts[fmt.Sprintf("messages of %d", stats.Size)] = stats.Retained
	}
	census := GetPoolOwnerCensus()
	counts["send items"] = int(census.SendItems)
	counts["ack overflows"] = int(census.AckOverflows)
	counts["no-ack overflows"] = int(census.NoAckOverflows)
	counts["decoded pack owners"] = len(decodedPackOwnerPoolFree(inboundDecodedPackOwners))
	decodedFrameCount := 0
	for i := range inboundDecodedTransferFrames.shards {
		shard := &inboundDecodedTransferFrames.shards[i]
		shard.mu.Lock()
		decodedFrameCount += len(shard.free)
		shard.mu.Unlock()
	}
	counts["decoded transfer frames"] = decodedFrameCount
	return counts
}

// What traffic leaves in the pools: count objects of every pool in use at
// once, then given back. Each class keeps count.
func memoryBackstopTrimTestFill(count int) {
	messages := [][]byte{}
	for _, stats := range GetMessagePoolClassStats() {
		for range count {
			messages = append(messages, MessagePoolGet(stats.Size))
		}
	}
	items := []*sendItem{}
	ackOverflows := []*sendAckSetOverflow{}
	noAckOverflows := []*noAckSendSetOverflow{}
	owners := []*decodedPackOwner{}
	frames := []*decodedTransferFrame{}
	for range count {
		items = append(items, takeSendItem())
		ackOverflows = append(ackOverflows, takeSendAckSetOverflow())
		noAckOverflows = append(noAckOverflows, takeNoAckSendSetOverflow())
		owners = append(owners, inboundDecodedPackOwners.take())
		frames = append(frames, inboundDecodedTransferFrames.take())
	}
	for _, message := range messages {
		MessagePoolReturn(message)
	}
	for i := range count {
		items[i].messagePoolReturn()
		returnSendAckSetOverflow(ackOverflows[i])
		returnNoAckSendSetOverflow(noAckOverflows[i])
		owners[i].release()
		inboundDecodedTransferFrames.put(frames[i])
	}
}

// Fills every pool the trim empties to its cap.
func memoryBackstopTrimTestFillToCaps() {
	for _, stats := range GetMessagePoolClassStats() {
		messages := [][]byte{}
		for range stats.Capacity {
			messages = append(messages, MessagePoolGet(stats.Size))
		}
		for _, message := range messages {
			MessagePoolReturn(message)
		}
	}
	for range sendItemPoolCapacity {
		(&sendItem{}).messagePoolReturn()
	}
	for range sendRecordOverflowPoolCapacity {
		returnSendAckSetOverflow(&sendAckSetOverflow{})
		returnNoAckSendSetOverflow(&noAckSendSetOverflow{})
	}
	for range decodedPackOwnerPoolCapacity {
		inboundDecodedPackOwners.put(&decodedPackOwner{})
	}
	for range decodedTransferFramePoolCapacity {
		inboundDecodedTransferFrames.put(&decodedTransferFrame{})
	}
}

// Fails unless every pool the trim empties holds want free objects.
func memoryBackstopTrimTestRequireFree(t *testing.T, when string, want int) {
	t.Helper()
	for name, count := range memoryBackstopTrimTestFreeCounts() {
		if count != want {
			t.Errorf("MEMORY_BACKSTOP_POOL_TRIM: %s, %d free %s, want %d", when, count, name, want)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// Under the line and at it the pools keep what traffic leaves in them. The
// reading that crosses it empties every one, once: while the readings stay over
// the line the pools fill again and stay full, however often the backstop is
// asked. A reading back at the line arms the next crossing, which empties them
// again.
func TestMemoryBackstopEmptiesThePoolsOnceACrossing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	// under each class's capacity (4 buffers a shard of the smallest)
	const count = 8
	line := ByteCount(25 * 1024 * 1024)
	backstop, reading := newMemoryBackstopTest(line, 0)
	ClearMessagePools()
	memoryBackstopTrimTestFill(count)
	for _, byteCount := range []ByteCount{0, line / 2, line} {
		reading.byteCount.Store(int64(byteCount))
		backstop.Over()
		memoryBackstopTrimTestRequireFree(t, fmt.Sprintf("with a reading of %d under a line of %d", byteCount, line), count)
	}
	for crossing := range 3 {
		reading.byteCount.Store(int64(line + 1))
		if !backstop.Over() {
			t.Fatal("a reading over the line was not over")
		}
		memoryBackstopTrimTestRequireFree(t, fmt.Sprintf("after crossing %d", crossing), 0)
		// over the line the pools serve traffic as ever
		memoryBackstopTrimTestFill(count)
		for i := range 100 {
			reading.byteCount.Store(int64(line) * int64(2+i%3))
			backstop.Refuse()
		}
		memoryBackstopTrimTestRequireFree(t, fmt.Sprintf("after 100 more readings over the line in crossing %d", crossing), count)
		reading.byteCount.Store(int64(line))
		backstop.Over()
		memoryBackstopTrimTestRequireFree(t, fmt.Sprintf("back at the line after crossing %d", crossing), count)
	}
}

// Only a new reading trips the backstop. The reading that crossed the line
// stands for MeasureInterval, and no look at it empties the pools again; nor
// does the next reading, still over the line.
func TestMemoryBackstopStandingReadingDoesNotEmptyThePoolsAgain(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		const count = 8
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 10*time.Millisecond)
		ClearMessagePools()
		memoryBackstopTrimTestFill(count)
		reading.byteCount.Store(int64(2 * line))
		backstop.Over()
		memoryBackstopTrimTestRequireFree(t, "after the crossing", 0)
		memoryBackstopTrimTestFill(count)
		for interval := range 5 {
			for range 1000 {
				if !backstop.Over() {
					t.Fatal("the reading over the line did not stand")
				}
			}
			memoryBackstopTrimTestRequireFree(t, fmt.Sprintf("after 1000 looks in interval %d over the line", interval), count)
			time.Sleep(10 * time.Millisecond)
		}
		if n := reading.readCount.Load(); n != 5 {
			t.Fatalf("%d readings over 5 intervals", n)
		}
	})
}

// The pools and the readings are the process's, so backstops with one line,
// the devices of a hosted process, cross it together: the first reading over
// it empties the pools, and the others' do not.
func TestMemoryBackstopsWithOneLineEmptyThePoolsOnce(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const count = 8
	line := ByteCount(25 * 1024 * 1024)
	backstops := []*MemoryBackstop{}
	readings := []*memoryBackstopTestReading{}
	for range 50 {
		backstop, reading := newMemoryBackstopTest(line, 0)
		backstops = append(backstops, backstop)
		readings = append(readings, reading)
	}
	ClearMessagePools()
	for crossing := range 2 {
		memoryBackstopTrimTestFill(count)
		for i, backstop := range backstops {
			readings[i].byteCount.Store(int64(line + 1))
			backstop.Over()
			if i == 0 {
				memoryBackstopTrimTestRequireFree(t, fmt.Sprintf("after the first device's reading of crossing %d", crossing), 0)
				memoryBackstopTrimTestFill(count)
			}
		}
		memoryBackstopTrimTestRequireFree(t, fmt.Sprintf("after the other devices' readings of crossing %d", crossing), count)
		for i, backstop := range backstops {
			readings[i].byteCount.Store(int64(line))
			backstop.Over()
		}
	}
}

// Buffers in use across a trim keep their bytes and come back to the emptied
// pools, which hand each out again, up to the same capacities, with no
// ownership violation.
func TestMemoryBackstopTrimmedPoolsServeAndRefill(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	violationCount := MessagePoolViolationCount()
	line := ByteCount(25 * 1024 * 1024)
	backstop, reading := newMemoryBackstopTest(line, 0)
	ClearMessagePools()
	memoryBackstopTrimTestFill(8)
	classes := GetMessagePoolClassStats()
	inUse := [][]byte{}
	for i, stats := range classes {
		message := MessagePoolGet(stats.Size)
		copy(message, bytes.Repeat([]byte{byte(i + 1)}, len(message)))
		inUse = append(inUse, message)
	}
	encoded, frames := decodedPackOwnerTrimTestFrame(t)
	pack := decodeTrimTestFrame(t, encoded, frames)

	reading.byteCount.Store(int64(line + 1))
	backstop.Over()
	memoryBackstopTrimTestRequireFree(t, "after the crossing", 0)

	for i, message := range inUse {
		if !bytes.Equal(message, bytes.Repeat([]byte{byte(i + 1)}, len(message))) {
			t.Fatalf("the trim changed a buffer of %d bytes in use", len(message))
		}
	}
	for i, frame := range pack.frame.Pack.Frames {
		if !bytes.Equal(frame.MessageBytes, frames[i].MessageBytes) {
			t.Fatalf("the trim changed frame %d of a Pack in use", i)
		}
	}
	pack.release()
	for _, message := range inUse {
		if !MessagePoolReturn(message) {
			t.Fatalf("a buffer of %d bytes in use across the trim did not come back", len(message))
		}
	}
	for i, stats := range GetMessagePoolClassStats() {
		if stats.Capacity != classes[i].Capacity {
			t.Errorf("the trim moved the capacity of %d from %d to %d", stats.Size, classes[i].Capacity, stats.Capacity)
		}
		// each shard refills up to its capacity and keeps no more
		messages := [][]byte{}
		for range stats.Capacity + 8 {
			messages = append(messages, MessagePoolGet(stats.Size))
		}
		for _, message := range messages {
			MessagePoolReturn(message)
		}
		createdBefore := stats.Created
		refilled := GetMessagePoolClassStats()[i]
		if refilled.Retained != refilled.Capacity {
			t.Errorf("after the trim the class of %d refilled to %d buffers, want its capacity %d", stats.Size, refilled.Retained, refilled.Capacity)
		}
		if refilled.Created < createdBefore+uint64(stats.Capacity) {
			t.Errorf("the emptied class of %d made %d buffers for %d gets", stats.Size, refilled.Created-createdBefore, stats.Capacity+8)
		}
		// and what it refilled with is reused
		message := MessagePoolGet(stats.Size)
		MessagePoolReturn(message)
		if again := GetMessagePoolClassStats()[i]; again.Created != refilled.Created {
			t.Errorf("a get from the refilled class of %d made a new buffer", stats.Size)
		}
	}
	if count := MessagePoolViolationCount() - violationCount; count != 0 {
		t.Errorf("%d ownership violations across the trim", count)
	}
}

// Trims race the traffic that takes and gives back buffers, and no buffer has
// two owners: each owner stamps its buffer, yields, and finds its own stamp.
// Under -race the stamps are also the race detector's: two owners of one
// buffer are two unordered writes.
func TestMemoryBackstopTrimsRaceTrafficWithoutSharingABuffer(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	violationCount := MessagePoolViolationCount()
	line := ByteCount(1024)
	backstop, reading := newMemoryBackstopTest(line, 0)
	byteCounts := [4]int{200, DefaultMtu, 4000, 12000}
	var stop atomic.Bool
	var workers sync.WaitGroup
	for worker := range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for round := byte(0); !stop.Load(); round += 1 {
				stamp := byte(worker)<<5 | round&0x1f
				messages := [len(byteCounts)][]byte{}
				for i, byteCount := range byteCounts {
					messages[i] = MessagePoolGet(byteCount)
					messages[i][0], messages[i][len(messages[i])-1] = stamp, stamp
				}
				item := takeSendItem()
				item.resendTime = time.Unix(int64(stamp), 0)
				owner := inboundDecodedPackOwners.take()
				owner.messageId[0] = stamp
				runtime.Gosched()
				for _, message := range messages {
					if message[0] != stamp || message[len(message)-1] != stamp {
						t.Errorf("a buffer of %d bytes has two owners", len(message))
					}
					if !MessagePoolReturn(message) {
						t.Errorf("a buffer of %d bytes was not its owner's to return", len(message))
					}
				}
				if item.resendTime.Unix() != int64(stamp) || owner.messageId[0] != stamp {
					t.Error("a send item or a decoded owner has two owners")
				}
				item.messagePoolReturn()
				owner.release()
			}
		}()
	}
	// The workers hold at most 8 buffers of a class at once, so a shard makes at
	// most 8 (128 in the 4 classes' 16 shards) but to replace what the crossings
	// let go of.
	createdCount := func() uint64 {
		count := uint64(0)
		for _, stats := range GetMessagePoolClassStats() {
			count += stats.Created
		}
		return count
	}
	const replacedCount = 1000
	createdBefore := createdCount()
	for range 1000000 {
		if createdBefore+replacedCount <= createdCount() || t.Failed() {
			break
		}
		reading.byteCount.Store(int64(line + 1))
		backstop.Over()
		reading.byteCount.Store(int64(line))
		backstop.Over()
		runtime.Gosched()
	}
	stop.Store(true)
	workers.Wait()
	if count := createdCount() - createdBefore; count < replacedCount {
		t.Errorf("MEMORY_BACKSTOP_POOL_TRIM: a million crossings let go of %d buffers the traffic had returned", count)
	}
	if count := MessagePoolViolationCount() - violationCount; count != 0 {
		t.Errorf("%d ownership violations", count)
	}
}

// A crossing really frees what the pools held: with every pool at its cap for a
// 32-MiB budget, about 3.4 MiB, the live heap after a collection falls by at
// least the payloads and the objects' own bytes.
func TestMemoryBackstopTrimFreesTheHeapThePoolsHeld(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	ResizeMessagePoolsForMemoryBudget(mib(32))
	line := ByteCount(25 * 1024 * 1024)
	backstop, reading := newMemoryBackstopTest(line, 0)
	backstop.Over()
	memoryBackstopTrimTestFillToCaps()
	counts := memoryBackstopTrimTestFreeCounts()
	heldByteCount := int64(GetMessagePoolAggregateStats().RetainedByteCount) + GetPoolOwnerCensus().KnownRetainedStructBytes +
		int64(counts["decoded pack owners"])*int64(unsafe.Sizeof(decodedPackOwner{})) +
		int64(counts["decoded transfer frames"])*int64(unsafe.Sizeof(decodedTransferFrame{}))
	if heldByteCount < int64(mib(3)) {
		t.Fatalf("the pools hold %d bytes at their caps: %v", heldByteCount, counts)
	}
	liveByteCount := func() int64 {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}
	before := liveByteCount()
	reading.byteCount.Store(int64(line + 1))
	backstop.Over()
	freedByteCount := before - liveByteCount()
	t.Logf("the pools held %d bytes of payloads and objects, and the crossing freed %d of live heap", heldByteCount, freedByteCount)
	if freedByteCount < heldByteCount {
		t.Errorf("MEMORY_BACKSTOP_POOL_TRIM: the crossing freed %d bytes of live heap, want the %d the pools held", freedByteCount, heldByteCount)
	}
}

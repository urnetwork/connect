package connect

// What a sequence holds beside its items is counted in its ledger: the maps and
// heaps that find a queued item (transferQueue.countIndexWithLock), and the
// acknowledgements a window keeps to send (sequenceAckWindow.countAcksWithLock).

import (
	"context"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
)

// The heap that filling what open made retains, against the bytes it counts.
// The heap is the median of five: the runtime may allocate a thread of its own,
// about 5.6 KB once, inside any one of them. The fifth stays open.
func measureCountedHeap(budget *TransferMemoryBudget, open func(), fill func(), close func()) (heapByteCount ByteCount, countedByteCount ByteCount) {
	liveByteCount := func() ByteCount {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return ByteCount(stats.HeapAlloc)
	}
	heapByteCounts := make([]ByteCount, 5)
	for i := range heapByteCounts {
		if 0 < i {
			close()
		}
		open()
		before := liveByteCount()
		fill()
		heapByteCounts[i] = liveByteCount() - before
		countedByteCount = budget.CountedByteCount()
	}
	slices.Sort(heapByteCounts)
	return heapByteCounts[len(heapByteCounts)/2], countedByteCount
}

// Root cause: a message held behind a gap was charged its roots and its owner,
// and its place in the receive queue nothing.
func TestTransferQueueCountsItsIndex(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, itemCount := range []int{8, 255, 700, 2000} {
		budget := NewTransferMemoryBudget(mib(64))
		items := make([]*receiveItem, itemCount)
		for i := range items {
			items[i] = &receiveItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: uint64(i), messageByteCount: 1400}}
		}
		var queue *receiveQueue
		heapByteCount, countedByteCount := measureCountedHeap(budget, func() {
			queue = newReceiveQueue(budget, 0)
		}, func() {
			for _, item := range items {
				queue.Add(item)
			}
		}, func() {
			queue.Clear()
			queue = nil
		})
		t.Logf("%d items: the index holds %d bytes and counts %d", itemCount, heapByteCount, countedByteCount)
		if tolerance := max(heapByteCount/4, 512); countedByteCount < heapByteCount-tolerance || heapByteCount+tolerance < countedByteCount {
			t.Fatalf("%d items: the index holds %d bytes and counts %d", itemCount, heapByteCount, countedByteCount)
		}
		if used, charged := budget.UsedByteCount(), ByteCount(itemCount)*1400; used != charged {
			t.Fatalf("%d items reserve %d bytes, want %d", itemCount, used, charged)
		}
		// the index keeps its memory as items come and go
		for range items {
			queue.RemoveFirst()
		}
		for _, item := range items {
			queue.Add(item)
		}
		if counted := budget.CountedByteCount(); counted != countedByteCount {
			t.Fatalf("%d items added again count %d bytes, want %d", itemCount, counted, countedByteCount)
		}
		queue.Clear()
		if held := budget.HeldByteCount(); held != 0 {
			t.Fatalf("a cleared queue holds %d bytes in its ledger", held)
		}
	}
}

// Root cause: the selective acknowledgement of each message held behind a gap
// was counted nowhere, and its map keeps its size once they are sent.
func TestAckWindowCountsItsAcks(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	for _, ackCount := range []int{8, 255, 700, 2000} {
		budget := NewTransferMemoryBudget(mib(64))
		var window *sequenceAckWindow
		ids := make([]Id, ackCount)
		for i := range ids {
			ids[i] = NewId()
		}
		heapByteCount, countedByteCount := measureCountedHeap(budget, func() {
			window = newSequenceAckWindow()
			window.memoryBudget = budget
			window.Update(sequenceAck{messageId: NewId(), sequenceNumber: 1})
			if counted := budget.CountedByteCount(); counted != 0 {
				t.Fatalf("a cumulative acknowledgement counts %d bytes", counted)
			}
		}, func() {
			for i, id := range ids {
				window.Update(sequenceAck{messageId: id, sequenceNumber: uint64(3 + i), selective: true})
			}
		}, func() {
			window.close()
			window = nil
		})
		t.Logf("%d selective acks: the window holds %d bytes and counts %d", ackCount, heapByteCount, countedByteCount)
		if tolerance := max(heapByteCount/4, 512); countedByteCount < heapByteCount-tolerance || heapByteCount+tolerance < countedByteCount {
			t.Fatalf("%d selective acks: the window holds %d bytes and counts %d", ackCount, heapByteCount, countedByteCount)
		}
		window.Snapshot(true)
		if counted := budget.CountedByteCount(); counted != countedByteCount {
			t.Fatalf("a drained window counts %d bytes, want %d", counted, countedByteCount)
		}
		window.close()
		window.Update(sequenceAck{messageId: NewId(), sequenceNumber: uint64(3 + ackCount), selective: true})
		if held := budget.HeldByteCount(); held != 0 {
			t.Fatalf("a closed window holds %d bytes in its ledger", held)
		}
	}
}

// Two clients hold Packs behind a gap, unacknowledged at one end and
// acknowledged selectively at the other. Each end counts its index and its
// window beside what it reserves, and a close gives all of it back.
func TestSequencesGiveBackWhatTheyCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resendBudget, receiveBudget := NewTransferMemoryBudget(mib(1)), NewTransferMemoryBudget(mib(1))
		fixture := newWindowRoundFixture(t, func(settings *SendBufferSettings) {
			settings.ResendQueueBudget = resendBudget
		}, func(settings *ReceiveBufferSettings) {
			settings.ReceiveQueueBudget = receiveBudget
		})
		fixture.drop(fixture.write(1000))
		for range 8 {
			fixture.forward(fixture.write(1000), fixture.receiverIn)
		}
		for len(fixture.receiverOut) != 0 {
			fixture.forward(fixture.take(fixture.receiverOut), fixture.senderIn)
		}
		for name, budget := range map[string]*TransferMemoryBudget{"sender": resendBudget, "receiver": receiveBudget} {
			if counted := budget.CountedByteCount(); counted <= 0 {
				t.Errorf("the %s counts %d bytes beside its Packs", name, counted)
			}
		}
		fixture.cancel()
		for _, client := range []*Client{fixture.sender, fixture.receiver} {
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		for name, budget := range map[string]*TransferMemoryBudget{"sender": resendBudget, "receiver": receiveBudget} {
			if held := budget.HeldByteCount(); held != 0 {
				t.Errorf("the closed %s holds %d bytes in its ledger, %d of them counted", name, held, budget.CountedByteCount())
			}
		}
	})
}

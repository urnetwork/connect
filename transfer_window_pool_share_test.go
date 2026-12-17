package connect

import (
	"testing"
	"time"
)

// The share a pool lends one of its queues, and the window ceiling that is
// that share (THROUGHPUTFIX §38.9): the pool less the floors guaranteed to the
// other queues attached to it, so that it never claims bytes another sequence
// is promised, and never less than the sequence's own floor. These rows fix
// both ends of that subtraction with explicit pools and floors rather than
// load: other floors that exactly fill the pool, and other floors that take
// more than all of it.

// At the queue: the whole pool alone, less each other floor as it attaches,
// exactly the queue's own floor once the other floors leave that much, and
// nothing once they take the whole pool. A queue with no pool also reads
// nothing. The two zeros are different facts, and the window rule tells them
// apart by whether a pool is attached.
func TestAQueuesShareIsItsPoolLessTheOtherFloors(t *testing.T) {
	poolByteCount := mib(2)
	floorByteCount := kib(256)
	for others := 0; others <= 12; others++ {
		budget := NewTransferMemoryBudget(poolByteCount)
		for range others {
			newResendQueue(budget, floorByteCount)
		}
		queue := newResendQueue(budget, floorByteCount)
		want := max(0, poolByteCount-ByteCount(others)*floorByteCount)
		if share := queue.LendableByteCount(); share != want {
			t.Errorf(
				"with %d other floors of %d on a %d byte pool the share is %d, want %d",
				others, floorByteCount, poolByteCount, share, want,
			)
		}
	}
	if share := newResendQueue(nil, floorByteCount).LendableByteCount(); share != 0 {
		t.Errorf("a queue with no pool reads a share of %d, want nothing", share)
	}
}

// At the window: the ceiling is the share and never less than the floor, so as
// queues attach to a pool it falls to the floor and stays there.
//
// It used to read a share of nothing as no pool at all and take the whole
// pool. The queue whose floor filled the pool therefore raised every window's
// ceiling from its floor back to the pool: one more queue attaching, idle or
// not, multiplied every other sequence's permission by the pool over the
// floor. The 8 MiB pool is the transfer share at the 64 MiB reference budget,
// where that happened at the thirty-third queue.
func TestAWindowCeilingNeverRisesAsQueuesAttachToItsPool(t *testing.T) {
	restore := MemoryBudget()
	t.Cleanup(func() { SetMemoryBudget(restore) })
	SetMemoryBudget(0)

	floorByteCount := kib(256)
	for _, poolByteCount := range []ByteCount{mib(2), mib(8)} {
		previous := poolByteCount
		for others := 0; others <= int(poolByteCount/floorByteCount)+4; others++ {
			budget := NewTransferMemoryBudget(poolByteCount)
			for range others {
				newResendQueue(budget, floorByteCount)
			}
			settings := DefaultSendBufferSettings()
			settings.WindowSizing = WindowSizingFromDelivery
			settings.ResendQueueBudget = budget
			settings.ResendQueueMinByteCount = floorByteCount
			settings.ApplyWindowSizing()
			estimate := windowEstimateForSettings(settings)
			want := max(poolByteCount-ByteCount(others)*floorByteCount, floorByteCount)
			if estimate.Ceiling != want {
				t.Errorf(
					"with %d other floors of %d on a %d byte pool the ceiling is %d, want %d; the share is the pool less the other floors and a share of nothing leaves the floor",
					others, floorByteCount, poolByteCount, estimate.Ceiling, want,
				)
			}
			if previous < estimate.Ceiling {
				t.Errorf(
					"attaching another queue to a %d byte pool raised the ceiling from %d to %d; a queue attaching can only promise the pool away",
					poolByteCount, previous, estimate.Ceiling,
				)
			}
			if want == floorByteCount && estimate.Window != floorByteCount {
				t.Errorf(
					"with %d other floors of %d on a %d byte pool the window is %d, want the floor",
					others, floorByteCount, poolByteCount, estimate.Window,
				)
			}
			previous = estimate.Ceiling
		}
	}
}

// Floors that exactly fill the pool leave nothing to lend, by design: each
// window's ceiling is its own floor, so a sequence admits up to its floor and
// stops, and the pool stays whole however much of it is free. That is the
// share doing what §38.9 says rather than a defect, and it is pinned so that
// the pool's free bytes are never read back in as permission.
func TestAPoolItsFloorsFillLendsNothing(t *testing.T) {
	restore := MemoryBudget()
	t.Cleanup(func() { SetMemoryBudget(restore) })
	SetMemoryBudget(0)

	poolByteCount := mib(2)
	floorByteCount := kib(256)
	messageByteCount := kib(4)
	budget := NewTransferMemoryBudget(poolByteCount)
	for range poolByteCount/floorByteCount - 1 {
		newResendQueue(budget, floorByteCount)
	}
	settings := DefaultSendBufferSettings()
	settings.WindowSizing = WindowSizingFromDelivery
	settings.ResendQueueBudget = budget
	settings.ResendQueueMinByteCount = floorByteCount
	settings.ApplyWindowSizing()
	sequence := windowSequenceForSettings(settings)
	estimate := sequence.sendWindowEstimate(time.Now())
	if estimate.Ceiling != floorByteCount || estimate.Window != floorByteCount {
		t.Fatalf(
			"with floors filling the %d byte pool the ceiling is %d and the window %d, want the %d byte floor for both",
			poolByteCount, estimate.Ceiling, estimate.Window, floorByteCount,
		)
	}
	// Admit as the sequence does, with a probe for room under its window. A
	// send item weighs its encoded frame, and the bound only stops a queue
	// that would otherwise grow through the whole pool.
	limit := uint64((poolByteCount + floorByteCount) / messageByteCount)
	for sequenceNumber := uint64(1); sequenceNumber <= limit &&
		sequence.resendQueue.CanAddWithQueueByteCount(0, 0, estimate.Window); sequenceNumber++ {
		sequence.resendQueue.Add(&sendItem{
			transferItem:       transferItem{messageId: NewId(), sequenceNumber: sequenceNumber},
			transferFrameBytes: make([]byte, messageByteCount),
		})
	}
	_, heldByteCount := sequence.resendQueue.QueueSize()
	if heldByteCount != floorByteCount || budget.UsedByteCount() != 0 || budget.Available() != poolByteCount {
		t.Errorf(
			"with its window at its floor a sequence held %d bytes and borrowed %d of the pool, %d left free; want it to stop at its %d byte floor and leave the pool whole",
			heldByteCount, budget.UsedByteCount(), budget.Available(), floorByteCount,
		)
	}
}

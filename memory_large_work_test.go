package connect

// An owner's large work waits for its memory in its ledger (memory_large_work.go):
// at most the ledger's total reserved and the rest counted, in turn so later
// work that waits does not pass it, one at a time over the backstop's line, and
// with nothing held once its context ends.

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

// What the ledger's line holds now.
func largeWorkTestWaiterCount(ledger *TransferMemoryBudget) int {
	root := ledger.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return len(root.reserveWaiters)
}

// The ledger holds a dial. Large work larger than the whole ledger waits for
// it, and a later dial that would fit in the room left waits behind the large
// work rather than taking that room. Once the first dial ends the large work
// reserves the whole ledger and counts the rest beside it, and once it ends
// the later dial goes on and the ledger holds nothing of the work.
func TestLargeWorkMemoryWaitsInTurnAndHoldsAllOfIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mib = 1024 * 1024
		const dialByteCount = 400 * 1024
		const workByteCount = mib + 64*1024
		ledger := NewTransferMemoryBudget(mib)
		ctx := context.Background()

		if !ledger.TryReserve(dialByteCount) {
			t.Fatal("the ledger refused the first dial")
		}
		type reserveResult struct {
			release func()
			err     error
		}
		workDone := make(chan reserveResult, 1)
		go func() {
			release, err := ReserveLargeWorkMemory(ctx, ledger, nil, workByteCount)
			workDone <- reserveResult{release: release, err: err}
		}()
		synctest.Wait()
		select {
		case <-workDone:
			t.Fatal("the large work went on while a dial held part of the ledger")
		default:
		}
		laterDialDone := make(chan bool, 1)
		go func() {
			laterDialDone <- reserveTransferMemoryInOrder(ctx, ledger, dialByteCount)
		}()
		synctest.Wait()
		select {
		case <-laterDialDone:
			t.Fatal("a later dial passed the waiting large work")
		default:
		}
		if count := largeWorkTestWaiterCount(ledger); count != 2 {
			t.Fatalf("the ledger's line holds %d, want the large work and the later dial", count)
		}

		ledger.Release(dialByteCount)
		synctest.Wait()
		var work reserveResult
		select {
		case work = <-workDone:
		default:
			t.Fatal("the large work still waits after the first dial ended")
		}
		if work.err != nil {
			t.Fatalf("the large work's reservation failed: %v", work.err)
		}
		if stats := ledger.Stats(); stats.UsedByteCount != mib || stats.CountedByteCount != workByteCount-mib {
			t.Fatalf("the ledger holds %d admitted and %d counted, want the whole %d admitted and %d counted",
				stats.UsedByteCount, stats.CountedByteCount, mib, workByteCount-mib)
		}
		select {
		case <-laterDialDone:
			t.Fatal("the later dial went on while the large work held the ledger")
		default:
		}

		work.release()
		// a second call gives back nothing more
		work.release()
		synctest.Wait()
		select {
		case reserved := <-laterDialDone:
			if !reserved {
				t.Fatal("the later dial did not reserve")
			}
		default:
			t.Fatal("the later dial still waits after the large work ended")
		}
		if stats := ledger.Stats(); stats.UsedByteCount != dialByteCount || stats.CountedByteCount != 0 {
			t.Fatalf("the ledger holds %d admitted and %d counted after the large work, want the later dial's %d alone",
				stats.UsedByteCount, stats.CountedByteCount, dialByteCount)
		}
		ledger.Release(dialByteCount)
	})
}

// Large work whose context ends while it waits holds nothing, and its place
// in the line goes to the work behind it.
func TestLargeWorkMemoryWhoseContextEndsHoldsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mib = 1024 * 1024
		const dialByteCount = 400 * 1024
		ledger := NewTransferMemoryBudget(mib)
		if !ledger.TryReserve(dialByteCount) {
			t.Fatal("the ledger refused the first dial")
		}
		ctx, cancel := context.WithCancel(context.Background())
		workDone := make(chan error, 1)
		go func() {
			release, err := ReserveLargeWorkMemory(ctx, ledger, nil, mib)
			// the release of a failed reservation does nothing
			release()
			workDone <- err
		}()
		synctest.Wait()
		laterDialDone := make(chan bool, 1)
		go func() {
			laterDialDone <- reserveTransferMemoryInOrder(context.Background(), ledger, dialByteCount)
		}()
		synctest.Wait()
		select {
		case <-laterDialDone:
			t.Fatal("a later dial passed the waiting large work")
		default:
		}

		cancel()
		synctest.Wait()
		select {
		case err := <-workDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the cancelled large work returned %v, want its context's error", err)
			}
		default:
			t.Fatal("the large work still waits after its context ended")
		}
		select {
		case reserved := <-laterDialDone:
			if !reserved {
				t.Fatal("the later dial did not reserve")
			}
		default:
			t.Fatal("the later dial still waits behind the large work that left")
		}
		if stats := ledger.Stats(); stats.UsedByteCount != 2*dialByteCount || stats.CountedByteCount != 0 {
			t.Fatalf("the ledger holds %d admitted and %d counted, want the two dials' %d alone",
				stats.UsedByteCount, stats.CountedByteCount, 2*dialByteCount)
		}
		ledger.Release(2 * dialByteCount)
	})
}

// Over the backstop's line large work goes alone: it waits while other work
// holds the ledger, though it would fit beside it, and goes on once that work
// ends. Under the line it reserves beside other work at once.
func TestLargeWorkMemoryOverTheBackstopLineGoesAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mib = 1024 * 1024
		const dialByteCount = 400 * 1024
		const workByteCount = 512 * 1024
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		ledger := NewTransferMemoryBudget(2 * mib)
		ctx := context.Background()
		if !ledger.TryReserve(dialByteCount) {
			t.Fatal("the ledger refused the dial")
		}

		reading.byteCount.Store(int64(line))
		release, err := ReserveLargeWorkMemory(ctx, ledger, backstop, workByteCount)
		if err != nil {
			t.Fatalf("under the line the large work's reservation failed: %v", err)
		}
		if used := ledger.UsedByteCount(); used != dialByteCount+workByteCount {
			t.Fatalf("under the line the ledger holds %d, want the dial and the large work beside it", used)
		}
		release()

		reading.byteCount.Store(int64(line + 1))
		workDone := make(chan error, 1)
		releaseChannel := make(chan func(), 1)
		go func() {
			release, err := ReserveLargeWorkMemory(ctx, ledger, backstop, workByteCount)
			releaseChannel <- release
			workDone <- err
		}()
		synctest.Wait()
		select {
		case <-workDone:
			t.Fatal("over the line the large work went on beside the dial")
		default:
		}
		ledger.Release(dialByteCount)
		synctest.Wait()
		select {
		case err := <-workDone:
			if err != nil {
				t.Fatalf("over the line the large work's reservation failed: %v", err)
			}
		default:
			t.Fatal("over the line the large work still waits after the dial ended")
		}
		if used := ledger.UsedByteCount(); used != workByteCount {
			t.Fatalf("over the line the ledger holds %d, want the large work alone", used)
		}
		(<-releaseChannel)()
		if stats := ledger.Stats(); stats.UsedByteCount != 0 || stats.CountedByteCount != 0 {
			t.Fatalf("the ledger holds %d admitted and %d counted after the large work", stats.UsedByteCount, stats.CountedByteCount)
		}
	})
}

// Without a ledger, or with nothing to hold, there is nothing to wait for.
func TestLargeWorkMemoryWithoutALedgerHoldsNothing(t *testing.T) {
	release, err := ReserveLargeWorkMemory(context.Background(), nil, nil, 1024*1024)
	if err != nil {
		t.Fatalf("without a ledger the reservation failed: %v", err)
	}
	release()
	ledger := NewTransferMemoryBudget(1024)
	release, err = ReserveLargeWorkMemory(context.Background(), ledger, nil, 0)
	if err != nil {
		t.Fatalf("with nothing to hold the reservation failed: %v", err)
	}
	release()
	if held := ledger.HeldByteCount(); held != 0 {
		t.Fatalf("nothing to hold held %d", held)
	}
}

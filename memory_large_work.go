package connect

// The memory of large work an owner outside this package runs against one of
// its ledgers (owner 2026-12-19: count all, limit the big), such as the sdk's
// log upload, whose deflate writer holds about 1 MiB while it zips.
//
// The work waits for its memory as a carrier dial does
// (transport_dial_memory.go), before it allocates any of it: it reserves at
// most the ledger's total, so work larger than the whole ledger still runs,
// alone, and counts the rest beside what it reserves
// (TransferMemoryBudget.Count), so the ledger holds all of it. Over the
// backstop's line (memory_backstop.go) it reserves only once no other work
// holds the ledger's turn. Otherwise it waits in turn
// (tryReserveOrQueueInTurn), holding nothing: such work needs more than the
// smaller work beside it leaves, and smaller work would take its room each
// time some freed, so no later work that waits passes it, and it waits only
// for the work that holds the ledger now to end. The wait ends with its
// context, with nothing reserved.
//
// The holder must wait on nothing in the ledger while it holds the memory,
// and the ledger's other holders never wait on it, so the ledger cannot
// deadlock.

import (
	"context"
	"sync"
)

// Reserves the memory of one large work of byteCount in ledger before the work
// allocates it, waiting as the file header says, with backstop's turns over
// its line (nil for none). Returns the release, which gives back what was
// reserved and counted and may be called more than once; or ctx's error, with
// nothing held and a release that does nothing. Without a ledger, or with
// nothing to hold, it returns at once and the release does nothing.
func ReserveLargeWorkMemory(
	ctx context.Context,
	ledger *TransferMemoryBudget,
	backstop *MemoryBackstop,
	byteCount ByteCount,
) (release func(), err error) {
	if ledger == nil || byteCount <= 0 {
		return func() {}, nil
	}
	// a ledger of nothing admits nothing, and the work is counted alone
	reservedByteCount := max(0, min(byteCount, ledger.TotalByteCount()))
	if 0 < reservedByteCount && !reserveLargeWorkInTurn(ctx, ledger, backstop, reservedByteCount) {
		return func() {}, ctx.Err()
	}
	countedByteCount := byteCount - reservedByteCount
	ledger.Count(countedByteCount)
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			ledger.Uncount(countedByteCount)
			if 0 < reservedByteCount {
				ledger.Release(reservedByteCount)
			}
		})
	}, nil
}

// Reserves byteCount, at most the ledger's total, over the backstop's line
// only once no other work holds the ledger's turn, and otherwise in turn.
// False when ctx ended first, with nothing reserved.
func reserveLargeWorkInTurn(ctx context.Context, ledger *TransferMemoryBudget, backstop *MemoryBackstop, byteCount ByteCount) bool {
	if backstop != nil {
		reserved, ok, _ := backstop.waitTurn(ctx, ledger, byteCount, nil)
		if reserved {
			return true
		}
		if !ok {
			return false
		}
	}
	reserved, waiter := ledger.tryReserveOrQueueInTurn(byteCount)
	if reserved {
		return true
	}
	if waiter == nil {
		return false
	}
	select {
	case <-waiter.ready:
		return true
	case <-ctx.Done():
		waiter.abandon()
		return false
	}
}

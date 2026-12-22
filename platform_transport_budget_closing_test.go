package connect

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// The claim of a closed carrier that is still delivering its last bytes
// (setClosing) stays charged, and gives way to any claim that needs it.

// newClosingClaimForTest acquires all of budget for a carrier, which releases
// its claim once it is told to finish. closeCarrier marks the claim closing.
func newClosingClaimForTest(t *testing.T, budget *PlatformTransportBudget) (finishCtx context.Context, closeCarrier func()) {
	t.Helper()
	claim := budget.register(platformTransportBudgetExtender, budget.Stats().TotalByteCount, true)
	if !claim.TryAcquire() {
		t.Fatal("the closing claim was not admitted")
	}
	finishCtx, finish := context.WithCancel(context.Background())
	t.Cleanup(finish)
	go func() {
		<-finishCtx.Done()
		claim.Release()
	}()
	return finishCtx, func() { claim.setClosing(finish) }
}

// A redial needs the memory of the carrier it replaces. It gets it at once
// rather than being refused, which would cost it a reconnect backoff.
func TestExtenderDialTakesTheMemoryOfAClosingCarrier(t *testing.T) {
	budget := NewPlatformTransportBudget(mib(4), 1)
	finishCtx, closeCarrier := newClosingClaimForTest(t, budget)
	closeCarrier()
	if finishCtx.Err() != nil {
		t.Fatal("a closing claim ended with nobody waiting for it")
	}
	if used := budget.Stats().UsedByteCount; used != mib(4) {
		t.Fatalf("a closing claim charges %d bytes, want %d", used, mib(4))
	}
	reservation, err := (extenderQuicMemoryPolicy{budget: budget, byteCount: mib(1), usesSlot: true}).acquire(context.Background())
	if err != nil {
		t.Fatalf("the dial after a close: %v", err)
	}
	defer reservation.Release()
	if finishCtx.Err() == nil {
		t.Fatal("the dial was admitted beside the closing claim")
	}
	if stats := budget.Stats(); stats.UsedByteCount != mib(1) || stats.UsedTransportCount != 1 {
		t.Fatalf("after the dial the budget holds %+v", stats)
	}
}

// Only closing claims are waited for: capacity a live carrier holds still
// refuses the dial at once, since that carrier could be the caller's own.
func TestExtenderDialDoesNotWaitForALiveCarrier(t *testing.T) {
	budget := NewPlatformTransportBudget(mib(4), 0)
	live := budget.register(platformTransportBudgetExtender, mib(4), false)
	if !live.TryAcquire() {
		t.Fatal("the live claim was not admitted")
	}
	defer live.Release()
	if _, err := (extenderQuicMemoryPolicy{budget: budget, byteCount: mib(1)}).acquire(context.Background()); !IsExtenderMemoryBudgetError(err) {
		t.Fatalf("the dial beside a live carrier = %v, want the budget's refusal", err)
	}
}

// A claim that was waiting before the carrier closed ends the wait of the close
// too, whichever way it waits.
func TestWaitingClaimsEndAClosingCarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, wait := range []func(claim *platformTransportBudgetReservation, admitted func()){
			func(claim *platformTransportBudgetReservation, admitted func()) {
				go func() {
					if claim.Acquire(t.Context()) {
						admitted()
					}
				}()
			},
			func(claim *platformTransportBudgetReservation, admitted func()) {
				claim.whenAdmitted(t.Context(), admitted)
			},
		} {
			budget := NewPlatformTransportBudget(mib(4), 1)
			_, closeCarrier := newClosingClaimForTest(t, budget)
			claim := budget.register(platformTransportBudgetH1, mib(1), true)
			var admitted atomic.Bool
			wait(claim, func() { admitted.Store(true) })
			synctest.Wait()
			if admitted.Load() {
				t.Fatal("a claim was admitted beside a live carrier that holds the whole budget")
			}
			closeCarrier()
			synctest.Wait()
			if !admitted.Load() {
				t.Error("a waiting claim still waits on a closing carrier")
			}
			claim.Release()
		}
	})
}

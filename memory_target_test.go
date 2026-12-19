package connect

import (
	"context"
	"math"
	"testing"
	"testing/synctest"
	"time"
)

func TestMemoryTargetAcquireReleaseAndResize(t *testing.T) {
	target := NewMemoryTarget(kib(8))
	if !target.TryReserve(kib(8)) {
		t.Fatal("initial reservation should fit")
	}
	AssertEqual(t, target.Used(), kib(8))
	AssertEqual(t, target.Available(), ByteCount(0))

	acquired := make(chan bool, 1)
	go func() {
		acquired <- target.Acquire(context.Background(), kib(4))
	}()
	select {
	case <-acquired:
		t.Fatal("acquisition should wait while the target is full")
	case <-time.After(10 * time.Millisecond):
	}

	// A live increase wakes waiters without rebuilding the target.
	target.SetCapacity(kib(12))
	select {
	case ok := <-acquired:
		if !ok {
			t.Fatal("acquisition should succeed after capacity grows")
		}
	case <-time.After(time.Second):
		t.Fatal("capacity increase did not wake acquisition")
	}
	AssertEqual(t, target.Used(), kib(12))

	// Shrinking is non-evicting and blocks new admission until usage drains.
	target.SetCapacity(kib(4))
	AssertEqual(t, target.Available(), ByteCount(0))
	if target.TryReserve(1) {
		t.Fatal("over-target usage should reject a new reservation")
	}
	target.Release(kib(8))
	AssertEqual(t, target.Used(), kib(4))
	target.Release(kib(4))
	AssertEqual(t, target.Used(), ByteCount(0))
	AssertEqual(t, target.Available(), kib(4))
}

func TestMemoryTargetAcquireCancellation(t *testing.T) {
	target := NewMemoryTarget(kib(1))
	if !target.TryReserve(kib(1)) {
		t.Fatal("initial reservation should fit")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if target.Acquire(ctx, kib(1)) {
		t.Fatal("canceled acquisition should fail")
	}
	AssertEqual(t, target.Used(), kib(1))
	target.Release(kib(1))
}

func TestMemoryTargetReleaseWithoutWaiterDoesNotAllocate(t *testing.T) {
	target := NewMemoryTarget(1)
	AssertEqual(t, true, target.TryReserve(1))

	allocs := testing.AllocsPerRun(1000, func() {
		target.Release(1)
		if !target.TryReserve(1) {
			panic("released capacity was not reusable")
		}
	})

	AssertEqual(t, 0.0, allocs)
	target.Release(1)
}

func TestMemoryTargetUnlimitedAndSingletonOverdraft(t *testing.T) {
	unlimited := NewMemoryTarget(0)
	if !unlimited.TryReserve(mib(4)) {
		t.Fatal("zero-capacity target should be unlimited")
	}
	AssertEqual(t, unlimited.Available(), ByteCount(^uint64(0)>>1))
	unlimited.Release(mib(4))

	// One item larger than capacity is admitted from empty to avoid an
	// impossible-to-satisfy waiter. Further admission is blocked until it
	// releases; callers requiring a strict ceiling must cap item size.
	target := NewMemoryTarget(kib(1))
	if !target.TryReserve(kib(2)) {
		t.Fatal("singleton reservation should make progress")
	}
	if target.TryReserve(1) {
		t.Fatal("singleton overdraft should block additional reservations")
	}
	target.Release(kib(2))
	AssertEqual(t, target.Used(), ByteCount(0))
}

func TestMemoryTargetSingletonMaxReservationCannotOverflowAdmission(t *testing.T) {
	target := NewMemoryTarget(1)
	if !target.TryReserve(ByteCount(math.MaxInt64)) {
		t.Fatal("empty target should admit one oversized item for progress")
	}
	if target.TryReserve(1) {
		t.Fatal("wrapped used plus request bypassed the capacity ceiling")
	}
	AssertEqual(t, target.Used(), ByteCount(math.MaxInt64))
	target.Release(ByteCount(math.MaxInt64))
	AssertEqual(t, target.Used(), ByteCount(0))
}

func TestMemoryTargetRejectsNegativeReservation(t *testing.T) {
	target := NewMemoryTarget(0)
	if target.TryReserve(-1) {
		t.Fatal("negative reservation should fail")
	}
	if target.Acquire(context.Background(), -1) {
		t.Fatal("negative acquisition should fail")
	}
	AssertEqual(t, target.Used(), ByteCount(0))

	var unlimited *MemoryTarget
	if unlimited.TryReserve(-1) {
		t.Fatal("nil unlimited target should still reject a negative reservation")
	}
}

func TestMemoryTargetUnlimitedAccountingCannotOverflow(t *testing.T) {
	target := NewMemoryTarget(0)
	if !target.TryReserve(ByteCount(math.MaxInt64)) {
		t.Fatal("unlimited target should admit representable usage")
	}
	if target.TryReserve(1) {
		t.Fatal("unlimited target allowed its signed usage counter to wrap")
	}
	AssertEqual(t, target.Used(), ByteCount(math.MaxInt64))
	target.Release(ByteCount(math.MaxInt64))
	AssertEqual(t, target.Used(), ByteCount(0))
}

// Retained state takes only what leaves the waiting acquirers their headroom:
// a reservation that would leave less than keepByteCount unacquired is
// refused, with no singleton overdraft from empty and none past a capacity
// shrink, while an acquirer's reservation still fits beside it. A nil or
// unlimited target admits as TryReserve does.
func TestMemoryTargetTryReserveLeavingKeepsHeadroom(t *testing.T) {
	target := NewMemoryTarget(kib(64))
	if !target.TryReserveLeaving(kib(40), kib(16)) {
		t.Fatal("a reservation that leaves the headroom should fit")
	}
	if target.TryReserveLeaving(kib(9), kib(16)) {
		t.Fatal("a reservation that takes the kept headroom should be refused")
	}
	if !target.TryReserveLeaving(kib(8), kib(16)) {
		t.Fatal("a reservation up to the kept headroom should fit")
	}
	AssertEqual(t, target.Used(), kib(48))
	if !target.TryReserve(kib(16)) {
		t.Fatal("the kept headroom should admit an acquirer's reservation")
	}
	target.Release(kib(16))

	// shrunk below what is used: nothing more is retained
	target.SetCapacity(kib(32))
	if target.TryReserveLeaving(1, 0) {
		t.Fatal("a target used past its capacity should refuse")
	}
	target.Release(kib(48))
	AssertEqual(t, target.Used(), ByteCount(0))

	// no singleton overdraft from empty, unlike TryReserve
	if target.TryReserveLeaving(kib(32), 1) || target.TryReserveLeaving(kib(33), 0) {
		t.Fatal("an empty target should refuse retained state past its kept headroom")
	}
	AssertEqual(t, target.Used(), ByteCount(0))
	if target.TryReserveLeaving(-1, 0) {
		t.Fatal("a negative reservation should fail")
	}
	if !target.TryReserveLeaving(kib(32), -1) {
		t.Fatal("a negative headroom should keep none")
	}
	target.Release(kib(32))

	unlimited := NewMemoryTarget(0)
	if !unlimited.TryReserveLeaving(mib(4), kib(16)) {
		t.Fatal("an unlimited target should admit")
	}
	unlimited.Release(mib(4))
	var none *MemoryTarget
	if !none.TryReserveLeaving(mib(4), kib(16)) || none.TryReserveLeaving(-1, 0) {
		t.Fatal("a nil target should admit as TryReserve does")
	}
}

// Retained state of byteCount bytes, given back in whole units.
type testMemoryTargetRetainer struct {
	target        *MemoryTarget
	byteCount     ByteCount
	unitByteCount ByteCount
}

func (self *testMemoryTargetRetainer) retainedByteCount() ByteCount { return self.byteCount }

func (self *testMemoryTargetRetainer) releaseRetained(byteCount ByteCount) {
	for 0 < byteCount && 0 < self.byteCount {
		released := min(self.unitByteCount, self.byteCount)
		self.byteCount -= released
		byteCount -= released
		self.target.Release(released)
	}
}

// An acquisition with no headroom takes it from the retained state, each
// retainer giving its share of what is missing, and does not wait. When the
// retained state cannot make the room, it keeps all it has and the acquirer
// waits for the work in progress. Reservations that name no work in progress
// (TryReserve, TryReserveLeaving) ask for none, and a removed retainer gives
// none.
func TestMemoryTargetReclaimsRetainedStateForWorkInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(kib(100))
		retain := func(byteCount ByteCount) *testMemoryTargetRetainer {
			if !target.TryReserveLeaving(byteCount, kib(10)) {
				t.Fatalf("%d bytes were not retained", byteCount)
			}
			retainer := &testMemoryTargetRetainer{target: target, byteCount: byteCount, unitByteCount: 100}
			target.addRetainer(retainer)
			return retainer
		}
		large, small := retain(kib(60)), retain(kib(30))
		if target.TryReserve(kib(20)) || target.TryReserveLeaving(kib(1), kib(10)) || large.byteCount != kib(60) || small.byteCount != kib(30) {
			t.Fatal("a reservation for no work in progress took the retained state's room")
		}

		// 30 of the 40 are missing: 20 from the large one, 10 from the small
		if !target.Acquire(t.Context(), kib(40)) {
			t.Fatal("the acquisition failed")
		}
		if used := target.Used(); used != kib(40)+large.byteCount+small.byteCount || kib(100) < used {
			t.Fatalf("%d bytes used beside %d and %d retained", used, large.byteCount, small.byteCount)
		}
		for _, share := range []struct{ kept, want ByteCount }{{kept: large.byteCount, want: kib(40)}, {kept: small.byteCount, want: kib(20)}} {
			if share.want < share.kept || share.kept <= share.want-100 {
				t.Errorf("a retainer kept %d bytes, want its share less at most a unit, %d", share.kept, share.want)
			}
		}

		// more than the retained state and the headroom hold: it waits for the
		// work in progress, and the retained state keeps what it has
		keptByteCount := large.byteCount + small.byteCount
		acquired := false
		go func() {
			acquired = target.Acquire(t.Context(), kib(70))
		}()
		synctest.Wait()
		if acquired || large.byteCount+small.byteCount != keptByteCount || target.reclaim(kib(70)) {
			t.Fatal("the retained state was given back for an acquisition it cannot fund")
		}
		target.Release(kib(40))
		synctest.Wait()
		if !acquired || kib(100) < target.Used() || target.Used() != kib(70)+large.byteCount+small.byteCount {
			t.Fatalf("acquired %t with %d bytes used once the work in progress ended", acquired, target.Used())
		}
		target.Release(kib(70))

		target.removeRetainer(large)
		target.removeRetainer(small)
		if target.reclaim(kib(100)) {
			t.Fatal("a removed retainer gave its room")
		}
	})
}

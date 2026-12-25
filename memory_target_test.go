package connect

import (
	"context"
	"math"
	"slices"
	"sync"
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

// Retained state gives way to work in flight, and only to it: an Acquire or
// a Charge that lacks room asks the holders for what it lacks, the last added
// first, before it waits or passes the capacity, while a reservation that
// leaves headroom (TryReserveLeaving), which retained state itself takes,
// asks none. A removed holder is asked no more.
func TestMemoryTargetReclaimersGiveWayToWorkInFlight(t *testing.T) {
	target := NewMemoryTarget(100)
	type call struct {
		holder    string
		byteCount ByteCount
	}
	calls := []call{}
	// a holder of heldByteCount bytes that releases what it is asked for
	hold := func(holder string, heldByteCount ByteCount) func() {
		if !target.TryReserve(heldByteCount) {
			t.Fatalf("%s: %d bytes did not fit", holder, heldByteCount)
		}
		return target.AddReclaimer(func(byteCount ByteCount) ByteCount {
			calls = append(calls, call{holder: holder, byteCount: byteCount})
			releaseByteCount := min(byteCount, heldByteCount)
			heldByteCount -= releaseByteCount
			target.Release(releaseByteCount)
			return releaseByteCount
		})
	}
	expect := func(label string, used ByteCount, expected ...call) {
		t.Helper()
		if !slices.Equal(calls, expected) {
			t.Fatalf("%s: holders asked %+v, want %+v", label, calls, expected)
		}
		if target.Used() != used {
			t.Fatalf("%s: %d bytes used, want %d", label, target.Used(), used)
		}
		calls = []call{}
	}
	removeFirst := hold("first", 60)
	removeSecond := hold("second", 30)

	if target.TryReserveLeaving(20, 0) {
		t.Fatal("a reservation past the headroom was admitted")
	}
	expect("retained reservation", 90)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !target.Acquire(ctx, 10) {
		t.Fatal("an acquisition that fits failed")
	}
	expect("fitting acquisition", 100)
	if !target.Acquire(ctx, 20) {
		t.Fatal("the holders did not give way to an acquisition")
	}
	expect("acquisition", 100, call{holder: "second", byteCount: 20})
	target.Charge(15)
	expect("charge", 100, call{holder: "second", byteCount: 15}, call{holder: "first", byteCount: 5})

	removeSecond()
	target.Charge(60)
	expect("charge past the holders", 105, call{holder: "first", byteCount: 60})
	removeFirst()
	target.Charge(1)
	expect("charge with no holder", 106)
}

// The room a holder gives up can go to another admission before the caller
// that asked for it tries again: the caller then asks again, for as long as
// the holders have room to give, rather than wait or fail beside retained
// state that could still give way. Forced by a holder whose first release is
// taken at once by a third party.
func TestMemoryTargetReclaimRepeatsWhenItsRoomIsTaken(t *testing.T) {
	newStolenTarget := func() *MemoryTarget {
		target := NewMemoryTarget(4 * mib(1))
		heldByteCount := target.Capacity()
		if !target.TryReserve(heldByteCount) {
			t.Fatal("the holder's state did not fit")
		}
		stolen := false
		target.AddReclaimer(func(byteCount ByteCount) ByteCount {
			releaseByteCount := min(byteCount, heldByteCount)
			heldByteCount -= releaseByteCount
			target.Release(releaseByteCount)
			if !stolen {
				stolen = true
				if !target.TryReserve(releaseByteCount) {
					t.Error("the third party did not get the room")
				}
			}
			return releaseByteCount
		})
		return target
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !newStolenTarget().Acquire(ctx, kib(16)) {
		t.Error("an acquisition waited beside retained state that could give way")
	}
}

// Root cause: requests of one burst each counted their charge and then asked
// the retained state for the room the target lacked, all of them measuring the
// same lack, so the cached answers gave it back once for each request and a
// page of many names emptied the cache. Pinned: a second request that asks
// while the first one's room is being made waits for it, finds the room there,
// and what gave way is the lack, once. The turn is given back for the next.
func TestMemoryTargetConcurrentReclaimsGiveWayOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const capacity = ByteCount(100)
		const lackedByteCount = ByteCount(10)
		target := NewMemoryTarget(capacity)
		// the retained state holds 60 of the target
		if !target.TryReserveLeaving(60, 0) {
			t.Fatal("the retained state found no room in an empty target")
		}
		var stateLock sync.Mutex
		retainedByteCount := ByteCount(60)
		gate := make(chan struct{})
		target.AddReclaimer(func(byteCount ByteCount) ByteCount {
			// both requests have measured the lack before either gets room
			<-gate
			stateLock.Lock()
			defer stateLock.Unlock()
			releasedByteCount := min(byteCount, retainedByteCount)
			retainedByteCount -= releasedByteCount
			target.Release(releasedByteCount)
			return releasedByteCount
		})
		// two requests of a burst, counted before either asks for room
		target.Count(25)
		target.Count(25)
		var requests sync.WaitGroup
		for range 2 {
			requests.Go(target.GiveWay)
		}
		synctest.Wait()
		close(gate)
		requests.Wait()
		if retainedByteCount != 60-lackedByteCount || target.Used() != capacity {
			t.Errorf("two requests that lacked %d bytes together took %d from the retained state and left %d of %d used", lackedByteCount, 60-retainedByteCount, target.Used(), capacity)
		}
		// the next lack is made again
		target.Charge(5)
		if retainedByteCount != 60-lackedByteCount-5 || target.Used() != capacity {
			t.Errorf("a later request left %d retained and %d used", retainedByteCount, target.Used())
		}
	})
}

// Bytes counted beside a target are in its count and in no one's room: a full
// target stays as full as it was, and nothing gives way to them.
func TestMemoryTargetCountsBesideItsRoom(t *testing.T) {
	target := NewMemoryTarget(kib(64))
	reclaimCount := 0
	defer target.AddReclaimer(func(byteCount ByteCount) ByteCount {
		reclaimCount += 1
		return 0
	})()
	target.Charge(kib(48))
	target.CountBeside(kib(32))
	target.GiveWay()
	if used := target.Used(); used != kib(80) {
		t.Fatalf("%d bytes are counted, expected %d", used, kib(80))
	}
	if available := target.Available(); available != kib(16) {
		t.Fatalf("%d bytes are available, expected %d", available, kib(16))
	}
	if !target.TryReserve(kib(16)) {
		t.Fatal("the room left was not given")
	}
	if reclaimCount != 0 {
		t.Fatalf("retained state was asked to give way %d times", reclaimCount)
	}
	target.ReleaseBeside(kib(32))
	target.Release(kib(64))
	if used := target.Used(); used != 0 {
		t.Fatalf("%d bytes are still counted", used)
	}
	var none *MemoryTarget
	none.CountBeside(1)
	none.ReleaseBeside(1)
}

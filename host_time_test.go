package connect

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A stamp allocates nothing, so a carrier that reads for hours leaves the
// collector nothing to do for it. Each store made a time.Time, 24 bytes every
// uplinkStampCoarseness of reads
// (TestMemoryBoundScratchTransportH3StreamFrameAllocation).
func TestAtomicHostTimeStoreAllocatesNothing(t *testing.T) {
	var stamp atomicHostTime
	now := time.Now()
	if count := testing.AllocsPerRun(1000, func() {
		now = now.Add(time.Second)
		stamp.Store(now)
		if stamp.Load().IsZero() {
			t.Fatal("the stamp is lost")
		}
		stamp.Clear()
	}); count != 0 {
		t.Errorf("a stamp allocates %.0f objects, want none", count)
	}
}

// A stamp is as old as the time.Time it was made of: by the monotonic clock, with
// the host's sleep counted, whatever the wall clock was set to.
func TestAtomicHostTimeKeepsBothClocks(t *testing.T) {
	hostClock := newTestHostClock(t)
	var stamp atomicHostTime
	if !stamp.Load().IsZero() || !stamp.Load().time().IsZero() {
		t.Error("a stamp never stored holds a time")
	}
	stamp.Clear()
	if !stamp.Load().IsZero() {
		t.Error("a stamp cleared before its first store holds a time")
	}
	for _, c := range []struct {
		name  string
		pass  func()
		order time.Duration
		age   time.Duration
	}{
		{"awake", func() { hostClock.awake(time.Minute) }, time.Minute, time.Minute},
		{"asleep", func() { hostClock.awake(time.Minute); hostClock.sleep(time.Hour) }, time.Minute, time.Hour + time.Minute},
		{"set back", func() { hostClock.setBack(time.Hour); hostClock.awake(time.Minute) }, time.Minute, time.Minute},
		{"set back in a sleep", func() { hostClock.sleep(time.Hour); hostClock.setBack(20 * time.Minute); hostClock.awake(time.Minute) }, time.Minute, 41 * time.Minute},
	} {
		stored := hostClock.Now()
		stamp.Store(stored)
		c.pass()
		now := hostClock.Now()
		if !stamp.Load().time().Equal(stored) || now.Sub(stamp.Load().time()) != c.order {
			t.Errorf("%s: the stamp lies %s back, want %s", c.name, now.Sub(stamp.Load().time()), c.order)
		}
		if age := stamp.Load().elapsed(now); age != c.age || age != hostElapsed(stored, now) {
			t.Errorf("%s: the stamp is %s old, want %s as its time.Time, %s", c.name, age, c.age, hostElapsed(stored, now))
		}
	}
	stamp.Clear()
	if !stamp.Load().IsZero() {
		t.Error("a cleared stamp holds a time")
	}
}

// A store whose goroutine is stopped halfway holds up no reader and gives it no
// half of its stamp: readers get the one before until it is done. Another store
// meanwhile does not wait, and comes before it.
func TestAtomicHostTimeReadsTheLastWholeStampWhileOneIsStored(t *testing.T) {
	hostClock := newTestHostClock(t)
	var stamp atomicHostTime
	first := hostTimeOf(hostClock.Now())
	hostClock.awake(time.Minute)
	hostClock.sleep(time.Hour)
	second := hostTimeOf(hostClock.Now())
	for round := range 4 {
		stamp.set(first)

		// what set does, stopped after its first number
		version := stamp.version.Load()
		stamp.version.Store(version + 1)
		slot := &stamp.slots[(version/2+1)&1]
		slot.monotonic.Store(int64(second.monotonic))
		if got := stamp.Load(); got != first {
			t.Fatalf("round %d: a reader gets %+v during a store, want the stamp before it, %+v", round, got, first)
		}
		stamp.Store(time.Now())
		if got := stamp.Load(); got != first {
			t.Fatalf("round %d: a store during another shows %+v, want the stamp before both, %+v", round, got, first)
		}
		slot.wallNanos.Store(second.wallNanos)
		stamp.version.Store(version + 2)
		if got := stamp.Load(); got != second {
			t.Fatalf("round %d: the stamp is %+v once it is stored, want %+v", round, got, second)
		}
	}
}

// Readers beside goroutines that store as fast as they can get whole stamps, in
// each of which the wall clock stands three times as far from the start as the
// monotonic one.
func TestAtomicHostTimeReadersGetWholeStamps(t *testing.T) {
	const storeCount = 100000
	var stamp atomicHostTime
	start := hostTime{monotonic: 1, wallNanos: 1}
	stamp.set(start)

	var storing atomic.Int32
	storing.Store(2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Go(func() {
			defer storing.Add(-1)
			for i := range int64(storeCount) {
				stamp.set(hostTime{monotonic: start.monotonic + monotonicTime(i), wallNanos: start.wallNanos + 3*i})
			}
		})
	}
	for range 2 {
		wait.Go(func() {
			for 0 < storing.Load() {
				if got := stamp.Load(); got.wallNanos-start.wallNanos != 3*int64(got.monotonic-start.monotonic) {
					t.Errorf("a reader got half of a stamp: %+v", got)
					return
				}
				runtime.Gosched()
			}
		})
	}
	wait.Wait()
}

// The latest time stands: an earlier one does not go over it, and a store that finds
// another under way says so.
func TestAtomicHostTimeKeepsTheLatest(t *testing.T) {
	hostClock := newTestHostClock(t)
	first := hostClock.Now()
	hostClock.awake(time.Minute)
	hostClock.sleep(time.Hour)
	second := hostClock.Now()

	var stamp atomicHostTime
	for i, step := range []struct {
		store time.Time
		want  time.Time
	}{
		{store: first, want: first},
		{store: second, want: second},
		{store: first, want: second},
		{store: second, want: second},
	} {
		if !stamp.storeLatest(step.store) || stamp.Load() != hostTimeOf(step.want) {
			t.Fatalf("step %d: the stamp is %+v, want %+v", i, stamp.Load(), hostTimeOf(step.want))
		}
	}

	stamp.version.Add(1)
	if stamp.storeLatest(second) || stamp.storeLatest(first) {
		t.Error("a store beside another one that is under way counts as done")
	}
	stamp.version.Add(1)
}

package connect

// The measured memory backstop (memory_backstop.go): it refuses new work while
// its reading is over its line and admits it under the line, reads the
// runtime at most once an interval, and over the line lets a ledger's
// waiting work through one at a time. Every reading is a test's own
// (MemoryBackstopSettings.Measure), so each decision is exact.

import (
	"context"
	"runtime"
	"runtime/metrics"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A backstop whose reading is the value the test stores, and the number of
// times it was read.
type memoryBackstopTestReading struct {
	byteCount atomic.Int64
	readCount atomic.Int64
}

func (self *memoryBackstopTestReading) measure() ByteCount {
	self.readCount.Add(1)
	return ByteCount(self.byteCount.Load())
}

func newMemoryBackstopTest(line ByteCount, measureInterval time.Duration) (*MemoryBackstop, *memoryBackstopTestReading) {
	reading := &memoryBackstopTestReading{}
	settings := DefaultMemoryBackstopSettings()
	settings.LineByteCount = line
	settings.MeasureInterval = measureInterval
	settings.Measure = reading.measure
	return NewMemoryBackstop(settings), reading
}

// Over the line it refuses and counts the refusal; at and under the line it
// admits. Readings at every admission (no interval).
func TestMemoryBackstopRefusesOverItsLineAndAdmitsUnderIt(t *testing.T) {
	line := ByteCount(25 * 1024 * 1024)
	backstop, reading := newMemoryBackstopTest(line, 0)
	cases := []struct {
		byteCount ByteCount
		over      bool
	}{
		{byteCount: 0, over: false},
		{byteCount: line - 1, over: false},
		{byteCount: line, over: false},
		{byteCount: line + 1, over: true},
		{byteCount: 2 * line, over: true},
		{byteCount: line / 2, over: false},
	}
	refused := int64(0)
	for _, c := range cases {
		reading.byteCount.Store(int64(c.byteCount))
		if over := backstop.Over(); over != c.over {
			t.Errorf("a reading of %d against a line of %d: over %t, want %t", c.byteCount, line, over, c.over)
		}
		if backstop.Refuse() != c.over {
			t.Errorf("a reading of %d against a line of %d: refused %t, want %t", c.byteCount, line, !c.over, c.over)
		}
		if c.over {
			refused += 1
		}
	}
	stats := backstop.Stats()
	if stats.RefusedCount != refused {
		t.Errorf("%d refusals counted, want %d", stats.RefusedCount, refused)
	}
	if stats.PeakByteCount != 2*line || stats.LineByteCount != line {
		t.Errorf("stats %+v: want the peak %d and the line %d", stats, 2*line, line)
	}
}

// No line, or no settings, is no backstop: nil, which admits everything.
func TestMemoryBackstopWithoutALineAdmitsEverything(t *testing.T) {
	if backstop := NewMemoryBackstop(nil); backstop != nil {
		t.Fatalf("a backstop without settings")
	}
	if backstop := NewMemoryBackstop(DefaultMemoryBackstopSettings()); backstop != nil {
		t.Fatalf("a backstop without a line")
	}
	var backstop *MemoryBackstop
	if backstop.Over() || backstop.Refuse() {
		t.Fatalf("a nil backstop refused")
	}
	ledger := NewTransferMemoryBudget(1024)
	ledger.TryReserve(1024)
	if reserved, ok, woken := backstop.waitTurn(context.Background(), ledger, 512, nil); reserved || !ok || woken {
		t.Fatalf("a nil backstop's turn: reserved %t ok %t woken %t", reserved, ok, woken)
	}
}

// One reading stands for MeasureInterval: a burst of admissions inside it
// reads the runtime once, and the first admission after it reads again and
// sees a change.
func TestMemoryBackstopReadsTheRuntimeOnceAnInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 10*time.Millisecond)
		for range 1000 {
			if backstop.Over() {
				t.Fatalf("over the line under it")
			}
		}
		if n := reading.readCount.Load(); n != 1 {
			t.Fatalf("a burst inside one interval read the runtime %d times", n)
		}
		// a reading over the line inside the interval is not seen yet
		reading.byteCount.Store(int64(2 * line))
		time.Sleep(9 * time.Millisecond)
		if backstop.Over() {
			t.Fatalf("a reading inside the interval was read again")
		}
		time.Sleep(time.Millisecond)
		if !backstop.Over() {
			t.Fatalf("the first admission after the interval did not read again")
		}
		if n := reading.readCount.Load(); n != 2 {
			t.Fatalf("%d readings over two intervals", n)
		}
	})
}

// A reading's age is read on the monotonic clock: a step of the wall clock
// back (a network time sync) leaves a reading over the line standing no
// longer than MeasureInterval, and the first look after it reads again and
// sees the process under the line. The clock here is the wall clock alone,
// stepped back five minutes once the over reading is taken. Before the fix
// the reading's age was its UnixNano difference, negative for the five
// minutes, so the over reading stood and new work was refused all that time
// with the process under the line.
func TestMemoryBackstopReadingOutlivesNoStepOfTheClockBack(t *testing.T) {
	line := ByteCount(1024)
	measureInterval := 10 * time.Millisecond
	backstop, reading := newMemoryBackstopTest(line, measureInterval)
	// the wall clock alone, with no monotonic reading
	start := time.Now().Round(0)
	var offset atomic.Int64
	backstop.now = func() time.Time {
		return start.Add(time.Duration(offset.Load()))
	}
	reading.byteCount.Store(int64(2 * line))
	if !backstop.Over() {
		t.Fatal("a reading over the line was not over")
	}
	reading.byteCount.Store(int64(line / 2))
	// the clock steps back, and time goes on past the interval
	offset.Store(int64(-5*time.Minute + 2*measureInterval))
	if backstop.Over() {
		t.Fatal("BACKSTOP_READING_STANDS_ACROSS_A_CLOCK_STEP: a step of the clock back kept a reading over the line standing past its interval")
	}
	if n := reading.readCount.Load(); n != 2 {
		t.Fatalf("%d readings, want the second after the step", n)
	}
	// readings go on an interval apart after the step
	reading.byteCount.Store(int64(2 * line))
	offset.Add(int64(measureInterval / 2))
	if backstop.Over() {
		t.Fatal("a reading inside the interval after the step was read again")
	}
	offset.Add(int64(measureInterval))
	if !backstop.Over() {
		t.Fatal("the first look an interval after the step did not read again")
	}
}

// Over the line, the work a ledger admits goes one at a time: the first unit
// reserves while the ledger holds nothing, and the next waits until the first
// gives its reservation back, holding nothing while it waits. Under the line
// the turn reserves nothing and the caller reserves as always, so both go on
// together.
func TestMemoryBackstopOverItsLineLetsALedgersWorkThroughOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		ledger := NewTransferMemoryBudget(1024 * 1024)
		ctx := context.Background()

		// under the line: the turns reserve nothing
		reading.byteCount.Store(int64(line))
		for range 2 {
			if reserved, ok, _ := backstop.waitTurn(ctx, ledger, 256*1024, nil); reserved || !ok {
				t.Fatalf("under the line a turn reserved %t ok %t", reserved, ok)
			}
		}
		if used := ledger.UsedByteCount(); used != 0 {
			t.Fatalf("turns under the line reserved %d", used)
		}

		// over the line: the first reserves alone, the second waits
		reading.byteCount.Store(int64(line + 1))
		if reserved, ok, _ := backstop.waitTurn(ctx, ledger, 256*1024, nil); !reserved || !ok {
			t.Fatalf("over the line the first turn reserved %t ok %t", reserved, ok)
		}
		secondDone := make(chan bool, 1)
		go func() {
			reserved, ok, _ := backstop.waitTurn(ctx, ledger, 256*1024, nil)
			secondDone <- reserved && ok
		}()
		synctest.Wait()
		select {
		case <-secondDone:
			t.Fatalf("the second turn went on while the first held the ledger")
		default:
		}
		if used := ledger.UsedByteCount(); used != 256*1024 {
			t.Fatalf("the ledger holds %d with one turn taken and one waiting", used)
		}
		// the first ends: the second reserves
		ledger.Release(256 * 1024)
		synctest.Wait()
		select {
		case ok := <-secondDone:
			if !ok {
				t.Fatalf("the second turn did not reserve")
			}
		default:
			t.Fatalf("the second turn still waits after the first ended")
		}
		if used := ledger.UsedByteCount(); used != 256*1024 {
			t.Fatalf("the ledger holds %d after the second turn", used)
		}
		ledger.Release(256 * 1024)
		if stats := backstop.Stats(); stats.WaitedCount != 1 {
			t.Fatalf("%d turns waited, want 1", stats.WaitedCount)
		}
	})
}

// A turn that waits over the line goes on as soon as a reading falls under
// it, with nothing reserved, at its next look (WaitInterval), though the
// ledger still holds the other work.
func TestMemoryBackstopWaitingTurnGoesOnWhenTheReadingFalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		ledger := NewTransferMemoryBudget(1024 * 1024)
		ledger.TryReserve(1024)
		reading.byteCount.Store(int64(line + 1))
		done := make(chan bool, 1)
		go func() {
			reserved, ok, _ := backstop.waitTurn(context.Background(), ledger, 256*1024, nil)
			done <- !reserved && ok
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatalf("the turn went on over the line with the ledger held")
		default:
		}
		reading.byteCount.Store(int64(line))
		time.Sleep(backstop.waitInterval())
		synctest.Wait()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("the turn reserved, or failed, under the line")
			}
		default:
			t.Fatalf("the turn still waits a look after the reading fell")
		}
	})
}

// A waiting turn ends with its context, and with its wake, holding nothing.
func TestMemoryBackstopWaitingTurnEndsWithItsContextAndItsWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		reading.byteCount.Store(int64(line + 1))
		ledger := NewTransferMemoryBudget(1024 * 1024)
		ledger.TryReserve(1024)

		ctx, cancel := context.WithCancel(context.Background())
		ctxDone := make(chan [3]bool, 1)
		go func() {
			reserved, ok, woken := backstop.waitTurn(ctx, ledger, 256*1024, nil)
			ctxDone <- [3]bool{reserved, ok, woken}
		}()
		wake := make(chan struct{})
		wakeDone := make(chan [3]bool, 1)
		go func() {
			reserved, ok, woken := backstop.waitTurn(context.Background(), ledger, 256*1024, wake)
			wakeDone <- [3]bool{reserved, ok, woken}
		}()
		synctest.Wait()
		cancel()
		close(wake)
		synctest.Wait()
		if result := <-ctxDone; result != [3]bool{false, false, false} {
			t.Fatalf("a turn whose context ended: reserved, ok, woken %v", result)
		}
		if result := <-wakeDone; result != [3]bool{false, false, true} {
			t.Fatalf("a turn whose wake closed: reserved, ok, woken %v", result)
		}
		if used := ledger.UsedByteCount(); used != 1024 {
			t.Fatalf("ended turns left %d in the ledger", used-1024)
		}
	})
}

// Over the line a carrier's dial waits for the device's other dial to end
// before it reserves (PlatformTransportSettings.MemoryBackstop); under it the
// dials reserve together, as the ledger admits them.
func TestMemoryBackstopOverItsLineCarrierDialsGoOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		newTransport := func() *PlatformTransport {
			settings := DefaultPlatformTransportSettings()
			settings.DialMemoryBudget = NewTransferMemoryBudget(2 * settings.H1DialMemoryByteCount)
			settings.MemoryBackstop = backstop
			return &PlatformTransport{settings: settings}
		}
		transport := newTransport()
		other := &PlatformTransport{settings: transport.settings}
		ctx := context.Background()
		dialByteCount := transport.settings.H1DialMemoryByteCount

		// under the line both dials reserve at once
		reading.byteCount.Store(int64(line))
		first, wait := transport.waitDialAttemptMemory(ctx, TransportModeH1)
		if wait != dialWaitElapsed {
			t.Fatalf("under the line the first dial waited: %v", wait)
		}
		second, wait := other.waitDialAttemptMemory(ctx, TransportModeH1)
		if wait != dialWaitElapsed {
			t.Fatalf("under the line the second dial waited: %v", wait)
		}
		if used := transport.settings.DialMemoryBudget.UsedByteCount(); used != 2*dialByteCount {
			t.Fatalf("two dials under the line hold %d, want %d", used, 2*dialByteCount)
		}
		first.endDial()
		second.endDial()

		// over the line the second waits for the first
		reading.byteCount.Store(int64(line + 1))
		first, wait = transport.waitDialAttemptMemory(ctx, TransportModeH1)
		if wait != dialWaitElapsed {
			t.Fatalf("over the line the first dial waited: %v", wait)
		}
		secondDone := make(chan *dialAttemptMemory, 1)
		go func() {
			memory, wait := other.waitDialAttemptMemory(ctx, TransportModeH1)
			if wait != dialWaitElapsed {
				t.Errorf("the second dial ended its wait with %v", wait)
			}
			secondDone <- memory
		}()
		synctest.Wait()
		select {
		case <-secondDone:
			t.Fatalf("over the line the second dial reserved beside the first")
		default:
		}
		if used := transport.settings.DialMemoryBudget.UsedByteCount(); used != dialByteCount {
			t.Fatalf("one dial over the line holds %d, want %d", used, dialByteCount)
		}
		first.endDial()
		synctest.Wait()
		select {
		case second := <-secondDone:
			second.endDial()
		default:
			t.Fatalf("the second dial still waits after the first ended")
		}
		if used := transport.settings.DialMemoryBudget.UsedByteCount(); used != 0 {
			t.Fatalf("the ledger holds %d after both dials ended", used)
		}
	})
}

// The reading is the runtime's: at least the goroutine stacks, which every
// running goroutine holds, and the heap objects a live allocation adds. Runs
// in a process of its own (allocationsInFreshProcess): in the suite's, other
// tests' goroutines made garbage after its collection, a collection between
// the readings freed it, and the reading moved by less than the allocation.
func TestMemoryBackstopReadingIsTheHeapObjectsAndStacks(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/stacks:bytes"},
	}
	runtime.GC()
	metrics.Read(samples)
	before := ReadProcessHeapAndStackByteCount()
	if before < ByteCount(samples[0].Value.Uint64()) {
		t.Fatalf("a reading of %d is under the stacks' %d", before, samples[0].Value.Uint64())
	}
	held := make([]byte, 8*1024*1024)
	after := ReadProcessHeapAndStackByteCount()
	runtime.KeepAlive(held)
	// a collection between the readings may free the garbage that was before
	// it, a few hundred KiB at most here
	if after < before+ByteCount(len(held))*7/8 {
		t.Fatalf("an 8-MiB allocation moved the reading from %d to %d", before, after)
	}
}

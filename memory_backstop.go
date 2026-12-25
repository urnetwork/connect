package connect

// The measured memory backstop (owner 2026-12-17: "the budget can't work if it
// doesn't count the real memory usage"; direction "both": charge each
// operation its real cost, and back the charges with a measured backstop).
//
// The ledgers charge each operation its measured cost while it runs: a flow
// generation, a DNS flight, a carrier dial, an API request. What no charge
// names is still memory: garbage that waits for a collection, the untracked
// base beside the ledgers (the network space, the api, the caches), and the
// error of every estimate. The backstop reads what the Go runtime really
// holds for the process, its heap objects, live and not yet collected, plus
// its goroutine stacks (runtime/metrics /memory/classes/heap/objects:bytes and
// /memory/classes/heap/stacks:bytes), and while that is over its line the
// owner refuses or queues new work:
//   - a new flow's first packet and a new DNS question are dropped, and their
//     senders retry, about a second later (CODESTYLE "Packet flow and durable
//     state": no per-packet retry queue);
//   - a carrier dial and an API request wait within their owner's context, one
//     at a time each: a dial goes on at once while its ledger holds no other
//     dial, a request while no other holds a slot (waitTurn), so recovery stays
//     runnable under pressure and the wait can never depend on work that needs
//     the same memory (CODESTYLE "Load and recovery"). The API answers read
//     into a share of the dials' ledger take the requests' turns, not the
//     dials' (newTransferMemoryBudgetTurnShareWithParent).
//
// The reading that crosses the line, from at or under it to over it, also
// empties the process's pools of the buffers they hold free, once a crossing
// (owner 2026-12-20, "Count, trim over line"; pool_retained.go).
//
// Work already admitted runs on. The line is the owner's, sized from its
// memory budget (sdk DeviceLocal: the soft limit less half its runtime
// reserve, 25 MiB at the iOS packet tunnel's 32/32). The reading is the
// process's: a process that holds several owners (a hosted proxy) gives each
// the same line from its own soft limit.
//
// One reading stands for MeasureInterval, so a burst of new work reads the
// runtime about once an interval, not once a packet. A reading is a
// runtime/metrics read: no stop of the world and no allocation.
//
// A nil backstop admits everything. Safe for concurrent use.

import (
	"context"
	"math"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"
)

// Tunes a memory backstop.
type MemoryBackstopSettings struct {
	// The line on the process's heap objects plus goroutine stacks. While a
	// reading is over it, new work is refused or queued. Non-positive turns
	// the backstop off. No default: the owner sizes it from its budget.
	LineByteCount ByteCount
	// How long one reading of the runtime stands for every admission. 10 ms:
	// the iOS packet tunnel's start burst rose about 2.7 MB in 50 ms, so a
	// reading is at most about half a MB behind, and a burst of a thousand
	// openers reads the runtime a few times, not a thousand. Non-positive
	// reads at every admission.
	MeasureInterval time.Duration
	// How often work that waits on the backstop (a carrier dial, an API
	// request) looks again, beside the wake of its ledger's releases. 50 ms,
	// the memory brake's startup sample: a collection that brings the reading
	// under the line frees no ledger, so only a new reading sees it.
	// Non-positive: MeasureInterval, at least a millisecond.
	WaitInterval time.Duration
	// The reading. Nil reads the process's heap objects plus goroutine stacks
	// (ReadProcessHeapAndStackByteCount); a host that measures its process
	// another way, or a test, passes its own. Called at most once an
	// interval, from the goroutine that asks (Over). Default nil.
	Measure func() ByteCount
}

func DefaultMemoryBackstopSettings() *MemoryBackstopSettings {
	return &MemoryBackstopSettings{
		LineByteCount:   0,
		MeasureInterval: 10 * time.Millisecond,
		WaitInterval:    50 * time.Millisecond,
		Measure:         nil,
	}
}

// A memory backstop: the process's heap objects plus goroutine stacks, read at
// most once a MeasureInterval, against a line.
type MemoryBackstop struct {
	settings MemoryBackstopSettings
	// the reading (MemoryBackstopSettings.Measure)
	measure func() ByteCount
	now     func() time.Time
	// The backstop's own epoch: a reading's time is its offset from it, on
	// the monotonic clock time.Now carries, so a step of the wall clock (a
	// network time sync) moves no reading's age.
	base time.Time

	// one goroutine reads at a time; the others take the standing reading
	measureLock sync.Mutex
	// the last reading, and when it was read (its offset from base in
	// nanoseconds plus one, 0 for never)
	measuredByteCount atomic.Int64
	measureTime       atomic.Int64

	peakByteCount atomic.Int64
	readCount     atomic.Int64
	overReadCount atomic.Int64
	refusedCount  atomic.Int64
	waitedCount   atomic.Int64

	// the crossings that emptied the process's pools, and the bytes they held
	poolTrimCount     atomic.Int64
	poolTrimByteCount atomic.Int64
}

// A backstop with settings, or nil, which admits everything, when the
// settings have no line.
func NewMemoryBackstop(settings *MemoryBackstopSettings) *MemoryBackstop {
	if settings == nil || settings.LineByteCount <= 0 {
		return nil
	}
	measure := settings.Measure
	if measure == nil {
		measure = ReadProcessHeapAndStackByteCount
	}
	return &MemoryBackstop{
		settings: *settings,
		measure:  measure,
		now:      time.Now,
		base:     time.Now(),
	}
}

// The line, 0 for a nil backstop.
func (self *MemoryBackstop) LineByteCount() ByteCount {
	if self == nil {
		return 0
	}
	return self.settings.LineByteCount
}

// Whether the process is over the line now: a reading at most
// MeasureInterval old. A new reading that crosses the line empties the
// process's pools before it returns (pool_retained.go), taking only their own
// locks, under which nothing else is locked. False for a nil backstop.
func (self *MemoryBackstop) Over() bool {
	if self == nil {
		return false
	}
	return self.settings.LineByteCount < self.reading()
}

// Over, counting a refusal when it is: for work its owner drops when the
// process is over the line.
func (self *MemoryBackstop) Refuse() bool {
	if !self.Over() {
		return false
	}
	self.refusedCount.Add(1)
	return true
}

// The standing reading, read again when it is older than MeasureInterval. A new
// reading that crosses the line empties the process's pools, once every lock of
// the backstop is released. A standing reading never does, however often it is
// asked.
func (self *MemoryBackstop) reading() ByteCount {
	byteCount, crossed := self.measureReading()
	if crossed {
		self.poolTrimByteCount.Add(int64(trimRetainedPools()))
		self.poolTrimCount.Add(1)
	}
	return byteCount
}

// The standing reading, read again when it is older than MeasureInterval, and
// whether this call read it again and it crossed the line. Its age is read on
// the monotonic clock (base), and a reading that seems to come from the
// future, which only a clock that stepped back could make, is read again: the
// wall clock's UnixNano left a reading over the line standing for as long as a
// network time sync stepped the clock back, refusing new work for minutes with
// the process under the line.
func (self *MemoryBackstop) measureReading() (byteCount ByteCount, crossed bool) {
	now := int64(self.now().Sub(self.base)) + 1
	fresh := func(measureTime int64) bool {
		return measureTime != 0 && measureTime <= now && now-measureTime < int64(self.settings.MeasureInterval)
	}
	measureTime := self.measureTime.Load()
	if fresh(measureTime) {
		return ByteCount(self.measuredByteCount.Load()), false
	}
	if !self.measureLock.TryLock() {
		// another goroutine reads now; its reading is at most one interval
		// newer than the standing one
		if measureTime != 0 {
			return ByteCount(self.measuredByteCount.Load()), false
		}
		self.measureLock.Lock()
	}
	defer self.measureLock.Unlock()
	if fresh(self.measureTime.Load()) {
		return ByteCount(self.measuredByteCount.Load()), false
	}
	byteCount = self.measure()
	self.measuredByteCount.Store(int64(byteCount))
	self.measureTime.Store(now)
	self.readCount.Add(1)
	if self.settings.LineByteCount < byteCount {
		self.overReadCount.Add(1)
	}
	for {
		peak := self.peakByteCount.Load()
		if int64(byteCount) <= peak || self.peakByteCount.CompareAndSwap(peak, int64(byteCount)) {
			break
		}
	}
	// under measureLock, so the backstop's readings reach the trim in order
	return byteCount, processPoolTrimLines.cross(self.settings.LineByteCount, byteCount)
}

// How often waiting work looks again.
func (self *MemoryBackstop) waitInterval() time.Duration {
	if 0 < self.settings.WaitInterval {
		return self.settings.WaitInterval
	}
	return max(time.Millisecond, self.settings.MeasureInterval)
}

// Takes one unit of work's turn under the backstop, for work charged to
// ledger that waits rather than being dropped (a carrier dial, an API
// request). Under the line it returns at once with nothing reserved, and the
// caller reserves byteCount as it always does. Over the line it reserves
// byteCount itself, but only once no one else holds the ledger's turn
// (TransferMemoryBudget.tryReserveTurnOrQueue), so over the line the ledger's
// work goes one at a time; it waits for that, or for a reading under the line,
// looking again at each of the ledger's releases, each WaitInterval and each
// close of wake, and once the turn is its own it waits in turn for the room
// the ledger's shares hold. Returns reserved when it reserved byteCount, which
// the caller then owns; ok false when ctx ended first, with nothing reserved,
// or when wake closed (woken), which the caller handles as its own wait would.
// A nil backstop or ledger returns at once.
func (self *MemoryBackstop) waitTurn(
	ctx context.Context,
	ledger *TransferMemoryBudget,
	byteCount ByteCount,
	wake <-chan struct{},
) (reserved bool, ok bool, woken bool) {
	return self.waitTurnBeside(ctx, ledger, byteCount, nil, wake)
}

// waitTurn for work that already holds besideByteCount of the ledger's turn,
// such as a dial's other attempts, which do not hold it back. Nil for nothing.
func (self *MemoryBackstop) waitTurnBeside(
	ctx context.Context,
	ledger *TransferMemoryBudget,
	byteCount ByteCount,
	besideByteCount func() ByteCount,
	wake <-chan struct{},
) (reserved bool, ok bool, woken bool) {
	if self == nil || ledger == nil {
		return false, true, false
	}
	waited := false
	defer func() {
		if waited {
			self.waitedCount.Add(1)
		}
	}()
	for {
		// subscribe before the read, so a release between them wakes the wait
		capacity := ledger.CapacityNotify()
		if !self.Over() {
			return false, true, false
		}
		beside := ByteCount(0)
		if besideByteCount != nil {
			beside = besideByteCount()
		}
		turn, waiter := ledger.tryReserveTurnOrQueue(byteCount, beside)
		if turn {
			return true, true, false
		}
		waited = true
		if waiter != nil {
			// its turn, and the ledger is full: it waits in line
			select {
			case <-waiter.ready:
				return true, true, false
			case <-ctx.Done():
				waiter.abandon()
				return false, false, false
			case <-wake:
				waiter.abandon()
				return false, false, true
			}
		}
		select {
		case <-ctx.Done():
			return false, false, false
		case <-wake:
			return false, false, true
		case <-capacity:
		case <-time.After(self.waitInterval()):
		}
	}
}

// Counts of a backstop's readings and decisions.
type MemoryBackstopStats struct {
	LineByteCount ByteCount
	// the standing reading, and the highest so far
	MeasuredByteCount ByteCount
	PeakByteCount     ByteCount
	// readings of the runtime, and those over the line
	ReadCount     int64
	OverReadCount int64
	// new work dropped over the line (Refuse)
	RefusedCount int64
	// work that waited for its turn over the line (waitTurn)
	WaitedCount int64
	// this backstop's readings that crossed the line and emptied the process's
	// pools, and the bytes the pools held then
	PoolTrimCount     int64
	PoolTrimByteCount ByteCount
}

func (self *MemoryBackstop) Stats() MemoryBackstopStats {
	if self == nil {
		return MemoryBackstopStats{}
	}
	return MemoryBackstopStats{
		LineByteCount:     self.settings.LineByteCount,
		MeasuredByteCount: ByteCount(self.measuredByteCount.Load()),
		PeakByteCount:     ByteCount(self.peakByteCount.Load()),
		ReadCount:         self.readCount.Load(),
		OverReadCount:     self.overReadCount.Load(),
		RefusedCount:      self.refusedCount.Load(),
		WaitedCount:       self.waitedCount.Load(),
		PoolTrimCount:     self.poolTrimCount.Load(),
		PoolTrimByteCount: ByteCount(self.poolTrimByteCount.Load()),
	}
}

// The process's heap objects, live and not yet collected, plus its goroutine
// stacks: what the Go runtime holds for the process's work. It leaves out the
// heap's free and unused spans and the runtime's metadata, which grow with the
// heap and which a runtime reserve holds beside the ledgers. A
// runtime/metrics read: no stop of the world.
func ReadProcessHeapAndStackByteCount() ByteCount {
	samples := [2]metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/stacks:bytes"},
	}
	metrics.Read(samples[:])
	var byteCount uint64
	for _, sample := range samples {
		if sample.Value.Kind() == metrics.KindUint64 {
			byteCount += sample.Value.Uint64()
		}
	}
	return ByteCount(min(byteCount, math.MaxInt64))
}

package connect

import (
	"context"
	"math"
	"slices"
	"sync"
)

// A MemoryTarget is a byte-denominated live admission budget for one memory
// area of one owner (e.g. the dns resolution of a single device): instances
// that consume tracked memory acquire bytes at creation and release them at
// teardown, so the target can be retuned at runtime and new instances
// immediately see the new headroom. Unlike the process-wide memory budget —
// advisory sizing state sampled when a Default*Settings constructor runs — a
// target is enforced at the admission choke points.
//
// Targets are per owner, not process-global: the sdk sizes one per
// DeviceLocal (split from DeviceLocalSettings.MemoryTargetByteCount), so a
// multi-device process (the cloud proxy) bounds each device independently.
// The message pools are the process-global complement (ResizeMessagePools).
//
// Each area chooses the admission semantic that degrades best when the
// target is exhausted:
//   - dns: questions and their work are small work, counted and never refused
//     or waited for (owner 2026-12-19: count all, limit the big): a
//     question's flight, its further responders and workers, a TCP/53
//     connection, a DoH request, the connection it dials and a plain lookup
//     each count their charge at once (Count, Charge), and their own count
//     caps bound them (see DnsUpgradeSettings.MaxInflightQueries, the DoH
//     http concurrency); cached answers, split ClientHellos and the reverse
//     index's names are retained state. The newest answers and names, a part
//     of each, are counted and stay (dohCacheKeptByteCount,
//     reverseKeptByteCount). The rest takes what headroom the questions'
//     share leaves without waiting (TryReserveLeaving), evicting or skipping
//     instead, and gives way once the counted work holds more than the target
//     (AddReclaimer; see DohSettings.MemoryTarget)
//   - client p2p: new webrtc peer connections decline creation and traffic
//     stays on the platform transport (see WebRtcSettings.MemoryBudget)
//   - provider: flow tables size their caps from the target and evict lru
//     flows to fit (see DefaultProviderLocalUserNatSettingsWithMemoryTarget)
//
// A nil *MemoryTarget admits everything (all methods are nil-receiver safe),
// as does a zero capacity — consistent with the process memory budget
// convention (see SetMemoryBudget). To guarantee progress, an empty target
// admits one acquisition even when it is larger than capacity; absent a live
// capacity shrink, Used can therefore exceed Capacity by at most that one
// acquisition. Callers that require a hard ceiling must cap acquisition size.
//
// All methods are safe for concurrent use.
type MemoryTarget struct {
	stateLock sync.Mutex
	capacity  ByteCount
	used      ByteCount
	// counted beside the target, in no one's room (CountBeside)
	besideByteCount ByteCount
	// allocated only while an acquirer is waiting; closed and cleared whenever
	// headroom may have grown
	notify chan struct{}
	// the holders of retained state that gives way to work in flight
	// (AddReclaimer), in the order added. Replaced whole, never changed in
	// place.
	reclaimers []*memoryTargetReclaimer
	// holds one value while the retained state gives way (Reclaim)
	reclaimTurn chan struct{}
}

// One holder of retained state (MemoryTarget.AddReclaimer), a pointer so it
// can be told from another with the same function.
type memoryTargetReclaimer struct {
	reclaim func(byteCount ByteCount) ByteCount
}

func NewMemoryTarget(capacity ByteCount) *MemoryTarget {
	return &MemoryTarget{
		capacity:    capacity,
		reclaimTurn: make(chan struct{}, 1),
	}
}

// admitWithLock reports whether `byteCount` fits the current headroom.
// A target with no used bytes always admits, so a single acquisition larger
// than the capacity cannot deadlock (the transfer queue admission idiom).
func (self *MemoryTarget) admitWithLock(byteCount ByteCount) bool {
	if byteCount < 0 {
		return false
	}
	if self.capacity <= 0 {
		// Unlimited means there is no configured capacity ceiling, but the
		// signed accounting counter must still remain representable.
		return self.used <= ByteCount(math.MaxInt64)-byteCount
	}
	if self.used == 0 {
		return true
	}
	// Compare against the remaining capacity instead of adding the request
	// to used. A deliberately oversized singleton acquisition may set used
	// to MaxInt64; used+1 would then wrap negative and incorrectly admit
	// another acquisition.
	return self.used <= self.capacity && byteCount <= self.capacity-self.used
}

// Adds a holder of retained state, such as cached answers, that gives way to
// work in flight: reclaim is called when that work lacks room (Reclaim), with
// the bytes it lacks, releases at least that many of the bytes it holds, or
// all of them, and returns how many it released. It is called with no lock of the target held, from any
// goroutine, until the returned function removes it; a call already under way
// may still run after that. It must not reserve from the target, and whoever
// calls Acquire, Charge or Reclaim must hold no lock reclaim takes. The last
// holder added gives way first.
func (self *MemoryTarget) AddReclaimer(reclaim func(byteCount ByteCount) ByteCount) func() {
	if self == nil {
		return func() {}
	}
	reclaimer := &memoryTargetReclaimer{reclaim: reclaim}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reclaimers = append(slices.Clone(self.reclaimers), reclaimer)
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.reclaimers = slices.DeleteFunc(slices.Clone(self.reclaimers), func(r *memoryTargetReclaimer) bool {
			return r == reclaimer
		})
	}
}

// Asks the holders of retained state (AddReclaimer) for the room byteCount
// lacks beside keepByteCount left free, one holder at a time until it is
// there, and reports whether it is or any holder gave way. It takes nothing,
// and another admission may take the room first, so a caller tries again
// until this returns false: the holders then have nothing left to give, and
// what they hold is finite, so the tries are too. An unlimited target has
// nothing to make.
//
// One call at a time has the holders give way, and the next measures what is
// lacked once that one is done. A burst counts its requests at once and each
// then asks for room: measured together, every one of them saw the whole
// lack, and the holders gave it back once for each.
func (self *MemoryTarget) Reclaim(byteCount ByteCount, keepByteCount ByteCount) bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	reclaimers := self.reclaimers
	capacity := self.capacity
	self.stateLock.Unlock()
	if capacity <= 0 {
		return false
	}
	lackedByteCount := func() ByteCount {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		// the headroom is negative when used passed the capacity
		return byteCount + keepByteCount - (self.capacity - self.used)
	}
	if lackedByteCount() <= 0 {
		return true
	}
	self.reclaimTurn <- struct{}{}
	defer func() {
		<-self.reclaimTurn
	}()
	gaveWay := false
	for _, reclaimer := range slices.Backward(reclaimers) {
		n := lackedByteCount()
		if n <= 0 {
			return true
		}
		if 0 < reclaimer.reclaim(n) {
			gaveWay = true
		}
	}
	return gaveWay || lackedByteCount() <= 0
}

// Acquire takes `byteCount` from the target, waiting for headroom once the
// retained state has given way (Reclaim).
// Returns false if `ctx` ends before the acquisition; the caller must
// Release exactly the acquired bytes iff Acquire returned true.
func (self *MemoryTarget) Acquire(ctx context.Context, byteCount ByteCount) bool {
	if byteCount < 0 {
		return false
	}
	if self == nil {
		return true
	}
	for {
		var notify chan struct{}
		self.stateLock.Lock()
		if self.admitWithLock(byteCount) {
			self.used += byteCount
			self.stateLock.Unlock()
			return true
		}
		if self.notify == nil {
			self.notify = make(chan struct{})
		}
		notify = self.notify
		self.stateLock.Unlock()

		// the wait was armed first, so no release after the check is missed;
		// one of the reclaim's own that was not enough only ends it early
		if self.Reclaim(byteCount, 0) {
			continue
		}

		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

// TryReserve takes `byteCount` from the target only if it fits the current
// headroom, without waiting
func (self *MemoryTarget) TryReserve(byteCount ByteCount) bool {
	if byteCount < 0 {
		return false
	}
	if self == nil {
		return true
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if !self.admitWithLock(byteCount) {
		return false
	}
	self.used += byteCount
	return true
}

// Takes `byteCount` at once, whatever the headroom, and has the retained
// state give way to it (GiveWay): for small work, counted and never refused
// or waited for (owner 2026-12-19: count all, limit the big), whose own count
// cap bounds it: a DNS question, a DoH request and the connection it dials, a
// lookup. Used passes Capacity when too little gives way, and every
// admission after it sees the headroom it leaves. The caller must hold no
// lock a reclaimer takes, and must Release exactly these bytes.
func (self *MemoryTarget) Charge(byteCount ByteCount) {
	if self == nil || byteCount <= 0 {
		return
	}
	self.Count(byteCount)
	self.GiveWay()
}

// As Charge, but with no retained state giving way: for a caller that holds a
// lock a reclaimer may take, which has the state give way once it has let go
// of it (GiveWay). The caller must Release exactly these bytes.
func (self *MemoryTarget) Count(byteCount ByteCount) {
	if self == nil || byteCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.used += byteCount
}

// Counts `byteCount` in Used alone: no admission finds less room for it and no
// retained state gives way to it. For memory the owner no longer uses and
// cannot free, which goes by itself: a closed connection's socket, until the
// stack lets go of it. The caller must ReleaseBeside exactly these bytes.
func (self *MemoryTarget) CountBeside(byteCount ByteCount) {
	if self == nil || byteCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.besideByteCount += byteCount
}

// Takes bytes counted by CountBeside out of the count again.
func (self *MemoryTarget) ReleaseBeside(byteCount ByteCount) {
	if self == nil || byteCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.besideByteCount -= byteCount
	if self.besideByteCount < 0 {
		// accounting bug: more released than counted.
		// log unconditionally so production sees it
		DefaultLogger().Errorf("[mt]release beside below zero (%d)", self.besideByteCount)
		self.besideByteCount = 0
	}
}

// Has the retained state give back what the target holds past its capacity,
// or all it holds when that is less (Reclaim). No admission can take the room
// a holder gives back while the target is past its capacity, so one pass is
// enough. The caller must hold no lock a reclaimer takes.
func (self *MemoryTarget) GiveWay() {
	self.Reclaim(0, 0)
}

// Takes `byteCount` without waiting, only if at least `keepByteCount` of the
// capacity stays unacquired after it: for retained state, such as cached
// answers, that must never take the headroom an acquirer waits on (Acquire).
// Unlike TryReserve, an empty target does not admit an oversized
// reservation. A nil or unlimited target admits as TryReserve does.
func (self *MemoryTarget) TryReserveLeaving(byteCount ByteCount, keepByteCount ByteCount) bool {
	if byteCount < 0 {
		return false
	}
	if self == nil {
		return true
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.capacity <= 0 {
		if !self.admitWithLock(byteCount) {
			return false
		}
		self.used += byteCount
		return true
	}
	// the headroom is negative after a capacity shrink below used
	headroomByteCount := self.capacity - self.used
	keepByteCount = max(0, keepByteCount)
	if headroomByteCount < keepByteCount || headroomByteCount-keepByteCount < byteCount {
		return false
	}
	self.used += byteCount
	return true
}

// Release returns bytes to the target
func (self *MemoryTarget) Release(byteCount ByteCount) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.used -= byteCount
	if self.used < 0 {
		// accounting bug: more released than acquired.
		// log unconditionally so production sees it
		DefaultLogger().Errorf("[mt]release below zero (%d)", self.used)
		self.used = 0
	}
	self.notifyWithLock()
}

// SetCapacity retunes the target. Shrinking does not evict existing
// acquisitions; the target admits nothing new until enough bytes release.
func (self *MemoryTarget) SetCapacity(capacity ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.capacity = capacity
	self.notifyWithLock()
}

func (self *MemoryTarget) notifyWithLock() {
	if self.notify != nil {
		close(self.notify)
		self.notify = nil
	}
}

// Capacity is the target's byte capacity. 0 for a nil or unlimited target.
func (self *MemoryTarget) Capacity() ByteCount {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return self.capacity
}

// Used is every byte the target counts: those that take its room, and those
// counted beside it (CountBeside).
func (self *MemoryTarget) Used() ByteCount {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return self.used + self.besideByteCount
}

// Available is the unacquired remainder. MaxInt64 when the target is nil or
// unlimited (zero capacity).
func (self *MemoryTarget) Available() ByteCount {
	if self == nil {
		return ByteCount(math.MaxInt64)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.capacity <= 0 {
		return ByteCount(math.MaxInt64)
	}
	return max(0, self.capacity-self.used)
}

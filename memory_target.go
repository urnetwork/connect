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
//   - dns: in-flight queries wait for headroom (Acquire), bounding parallel
//     resolution without failing queries, and cached answers take what
//     headroom the queries' share leaves without waiting
//     (TryReserveLeaving), evicting or skipping an answer instead (see
//     DohSettings.MemoryTarget). The answers are retained state, which gives
//     way: a query that does not fit beside them takes their room
//     (memoryTargetRetainer) before it waits or is dropped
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
	// allocated only while an acquirer is waiting; closed and cleared whenever
	// headroom may have grown
	notify chan struct{}
	// the retained state that gives way to work in progress (addRetainer)
	retainers []memoryTargetRetainer
}

// State kept against a target only because it may be useful again, such as a
// DohCache's answers. It gives way to work in progress: an acquisition the
// target has no headroom for takes its room from the retainers (reclaim)
// before it waits or is refused. Both methods are called with no lock of the
// target held.
type memoryTargetRetainer interface {
	// the bytes it holds of the target and could give back now
	retainedByteCount() ByteCount
	// gives back at least byteCount of them, its least useful state first, or
	// all it has
	releaseRetained(byteCount ByteCount)
}

func NewMemoryTarget(capacity ByteCount) *MemoryTarget {
	return &MemoryTarget{
		capacity: capacity,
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

// Acquire takes `byteCount` from the target, waiting for headroom only once
// the retained state cannot make it (reclaim). Returns false if `ctx` ends
// before the acquisition; the caller must Release exactly the acquired bytes
// iff Acquire returned true. The caller must hold no lock a retainer takes.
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

		if self.reclaim(byteCount) {
			if ctx.Err() != nil {
				return false
			}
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
// headroom, without waiting and without asking the retained state for room
// (see reclaim)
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

// Makes headroom for `byteCount` of work in progress from the retained state,
// and reports whether the target has it: the caller then reserves again, and
// asks again if another took the room first. Each retainer gives its share of
// what is missing, by what it holds. Nothing is given back when all of it
// would not be enough. The caller must hold no lock a retainer takes.
func (self *MemoryTarget) reclaim(byteCount ByteCount) bool {
	if byteCount < 0 {
		return false
	}
	if self == nil {
		return true
	}
	missing := func() (ByteCount, []memoryTargetRetainer) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.admitWithLock(byteCount) {
			return 0, nil
		}
		// an acquisition past the capacity is admitted by an empty target
		return min(self.used, byteCount-(self.capacity-self.used)), slices.Clone(self.retainers)
	}
	missingByteCount, retainers := missing()
	if missingByteCount <= 0 {
		return true
	}
	retainedByteCounts := make([]ByteCount, len(retainers))
	totalByteCount := ByteCount(0)
	for i, retainer := range retainers {
		retainedByteCounts[i] = retainer.retainedByteCount()
		totalByteCount += retainedByteCounts[i]
	}
	if totalByteCount < missingByteCount {
		return false
	}
	for i, retainer := range retainers {
		// rounded up, so that the shares make at least what is missing
		if share := (missingByteCount*retainedByteCounts[i] + totalByteCount - 1) / totalByteCount; 0 < share {
			retainer.releaseRetained(share)
		}
	}
	missingByteCount, _ = missing()
	return missingByteCount <= 0
}

// Registers state retained against the target, which gives way to work in
// progress (reclaim) until removeRetainer.
func (self *MemoryTarget) addRetainer(retainer memoryTargetRetainer) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.retainers = append(self.retainers, retainer)
}

// Unregisters retainer. No-op when it is not registered.
func (self *MemoryTarget) removeRetainer(retainer memoryTargetRetainer) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.retainers = slices.DeleteFunc(self.retainers, func(r memoryTargetRetainer) bool {
		return r == retainer
	})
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

func (self *MemoryTarget) Used() ByteCount {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return self.used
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

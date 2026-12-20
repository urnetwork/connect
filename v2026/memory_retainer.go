package connect

// State retained against a memory budget only because it may be useful again,
// and how it gives way to work in progress: a lookup takes the room it lacks
// from the cached dns answers (MemoryTarget), a connection from the window
// stats of old sends (TransferMemoryBudget), before it waits or is refused.

import (
	"slices"
	"sync"
)

// The owner of state retained against a budget. Its methods are called with no
// lock of the budget held, and may take the owner's own locks.
type memoryRetainer interface {
	// the bytes it holds of the budget and could give back now
	retainedByteCount() ByteCount
	// gives back at least byteCount of them, its least useful state first, or
	// all it could
	releaseRetained(byteCount ByteCount)
}

// The retainers of one budget. The zero value is ready. Safe for concurrent
// use.
type memoryRetainers struct {
	stateLock sync.Mutex
	retainers []memoryRetainer
}

func (self *memoryRetainers) add(retainer memoryRetainer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.retainers = append(self.retainers, retainer)
}

// No-op for a retainer that was not added.
func (self *memoryRetainers) remove(retainer memoryRetainer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.retainers = slices.DeleteFunc(self.retainers, func(r memoryRetainer) bool {
		return r == retainer
	})
}

// Makes the room missing reports (the bytes the budget lacks for the work; not
// positive when it has them) from the retained state, and reports whether the
// budget has it: the caller then reserves again, and asks again if another took
// the room first. Each retainer gives its share of what is missing, by what it
// holds. Nothing is given back when all of it would not be enough. The caller
// must hold no lock a retainer takes.
func (self *memoryRetainers) reclaim(missing func() ByteCount) bool {
	missingByteCount := missing()
	if missingByteCount <= 0 {
		return true
	}
	retainers := func() []memoryRetainer {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.retainers)
	}()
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
	return missing() <= 0
}

// Gives back what excess reports (the bytes the budget holds past its total;
// not positive when it holds no more), or all the retainers can spare when
// that is less: counted small work never waits or is refused, so the retained
// state gives way as far as it can (TransferMemoryBudget.countGivingWay). Each
// retainer gives its share by what it holds. The caller must hold no lock a
// retainer takes.
func (self *memoryRetainers) giveWay(excess func() ByteCount) {
	excessByteCount := excess()
	if excessByteCount <= 0 {
		return
	}
	retainers := func() []memoryRetainer {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.retainers)
	}()
	retainedByteCounts := make([]ByteCount, len(retainers))
	totalByteCount := ByteCount(0)
	for i, retainer := range retainers {
		retainedByteCounts[i] = retainer.retainedByteCount()
		totalByteCount += retainedByteCounts[i]
	}
	if totalByteCount <= 0 {
		return
	}
	excessByteCount = min(excessByteCount, totalByteCount)
	for i, retainer := range retainers {
		// rounded up, so that the shares make at least what is asked
		if share := (excessByteCount*retainedByteCounts[i] + totalByteCount - 1) / totalByteCount; 0 < share {
			retainer.releaseRetained(share)
		}
	}
}

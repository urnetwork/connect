package connect

import (
	"sync/atomic"
	"time"
)

// A time.Now reading in 16 bytes of plain numbers: what atomicHostTime keeps of
// one, and what it gives back. It keeps both of the host's clocks:
//
//   - two readings compare by the monotonic clock (time), so their order is the
//     order in which they were taken whatever happens to the wall clock;
//   - elapsed tells how old a reading is with the host's sleep counted, which
//     the monotonic clock misses.
//
// A stamp in unix nanos has only the wall clock. Set back by an hour, that puts
// every stamp an hour ahead: what stopped the moment before reads as fresh for
// an hour, and a stamp rewritten only once it is old is not rewritten.
//
// The zero value is no time.
type hostTime struct {
	monotonic monotonicTime
	// the wall clock, unix nanos
	wallNanos int64
}

func hostTimeOf(t time.Time) hostTime {
	if t.IsZero() {
		return hostTime{}
	}
	return hostTime{monotonic: monotonicTimeOf(t), wallNanos: t.UnixNano()}
}

func (self hostTime) IsZero() bool {
	return self.monotonic.IsZero()
}

// The reading for its order and its distance to other time.Now readings, zero for
// none. Its wall clock is not the reading's (monotonicTime), so hostElapsed does
// not tell its age: elapsed does.
func (self hostTime) time() time.Time {
	return self.monotonic.time()
}

// How long ago the reading was at now, with the host's sleep counted: hostElapsed
// of the time.Time it was made of.
func (self hostTime) elapsed(now time.Time) time.Duration {
	// the monotonic time between them, plus the wall clock's lead over it
	return max(now.Sub(self.time()), now.Round(0).Sub(time.Unix(0, self.wallNanos)))
}

// How long the host slept between the reading and now: hostSlept of the time.Time
// it was made of, and zero where that is negative.
func (self hostTime) slept(now time.Time) time.Duration {
	return self.elapsed(now) - now.Sub(self.time())
}

// A hostTime that some goroutines store and others read without a lock.
//
// The two numbers of a stamp are written one after the other, so there are two
// slots. A store fills the one that readers do not read, and then turns them to
// it (version), so a reader gets one whole stamp, also while a store is under way
// or its goroutine is stopped halfway. A reader looks again only when a whole
// store and the start of another went by while it read.
//
// No call allocates or waits: a carrier stamps what it reads for as long as it
// reads. A store that finds another under way does nothing. The other one's time is
// the last then, and until it is stored readers get the one before both.
//
// The zero value holds no time.
type atomicHostTime struct {
	slots [2]struct {
		monotonic atomic.Int64
		wallNanos atomic.Int64
	}
	// Twice the count of stores, and one more while a store is under way. The
	// count's lowest bit is the slot that readers read.
	version atomic.Uint32
}

func (self *atomicHostTime) Store(t time.Time) {
	self.set(hostTimeOf(t))
}

// Forgets the time.
func (self *atomicHostTime) Clear() {
	self.set(hostTime{})
}

func (self *atomicHostTime) set(value hostTime) {
	if version := self.version.Load(); version&1 == 0 {
		self.setAfter(version, value)
	}
}

// The store that follows the ones counted in version. Does nothing and returns false
// when another one came first.
func (self *atomicHostTime) setAfter(version uint32, value hostTime) bool {
	if !self.version.CompareAndSwap(version, version+1) {
		return false
	}
	slot := &self.slots[(version/2+1)&1]
	slot.monotonic.Store(int64(value.monotonic))
	slot.wallNanos.Store(value.wallNanos)
	self.version.Store(version + 2)
	return true
}

// Stores t unless a later time is there, and returns whether one of the two is. False
// when another store is under way or came between, whose time may be the earlier one:
// who needs the latest time to stand tries again. It does not wait itself.
func (self *atomicHostTime) storeLatest(t time.Time) bool {
	version := self.version.Load()
	if version&1 != 0 {
		return false
	}
	value := hostTimeOf(t)
	last := monotonicTime(self.slots[version/2&1].monotonic.Load())
	if !last.IsZero() && value.monotonic < last {
		return self.version.Load() == version
	}
	return self.setAfter(version, value)
}

// Whether a time is stored and the host has not slept since then.
func (self *atomicHostTime) awake(now time.Time) bool {
	value := self.Load()
	return !value.IsZero() && value.slept(now) < carrierMinSleep
}

// The last time stored, zero for none.
func (self *atomicHostTime) Load() hostTime {
	for {
		version := self.version.Load() &^ 1
		slot := &self.slots[version/2&1]
		value := hostTime{
			monotonic: monotonicTime(slot.monotonic.Load()),
			wallNanos: slot.wallNanos.Load(),
		}
		// the slot is written again by the store after the next one, whose start
		// is version+3
		if self.version.Load()-version < 3 {
			return value
		}
	}
}

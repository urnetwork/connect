package connect

import (
	"sync/atomic"
	"time"
)

// A time.Now reading that some goroutines stamp and others read without a
// lock. It keeps the whole time.Time, so both of the host's clocks:
//
//   - two stamps, or a stamp and any other time.Now reading, compare by the
//     monotonic clock, so their order is the order in which they were taken
//     whatever happens to the wall clock;
//   - hostElapsed tells how old a stamp is with the host's sleep counted,
//     which the monotonic clock misses.
//
// A stamp in unix nanos has only the wall clock. Set back by an hour, that puts
// every stamp an hour ahead: what stopped the moment before reads as fresh for
// an hour, and a stamp rewritten only once it is old is not rewritten.
//
// Store allocates, so a stamp on a hot path is rewritten only once it is older
// than a coarseness (uplinkStampCoarseness). The zero value holds no time.
type atomicHostTime struct {
	value atomic.Pointer[time.Time]
}

func (self *atomicHostTime) Store(t time.Time) {
	self.value.Store(&t)
}

// Forgets the time.
func (self *atomicHostTime) Clear() {
	self.value.Store(nil)
}

// The last time stored, zero for none.
func (self *atomicHostTime) Load() time.Time {
	if t := self.value.Load(); t != nil {
		return *t
	}
	return time.Time{}
}

package connect

import (
	"time"
)

// A time.Time in 8 bytes instead of 24, for a record that many live objects
// hold several of: the nanoseconds from the process's monotonic epoch
// (monotonicNanos). Times are stored with monotonicTimeOf and read back with
// time, so the code around a stored time works with a time.Time as before.
//
// The zero value is the zero time, not the epoch: an unset time reads back as
// time.Time{}, long before every other, and never as the process's start,
// which would make an unset clock look recent.
//
// A time that carries a monotonic reading, as every one from time.Now does,
// reads back with the same reading, so its order and its distance to any other
// such time are exact and a wall clock step changes neither. Its wall clock is
// the epoch's plus the monotonic distance. That is for these comparisons, not
// for showing or storing a date.
type monotonicTime int64

func monotonicTimeOf(t time.Time) monotonicTime {
	if t.IsZero() {
		return 0
	}
	if sinceEpoch := monotonicTime(t.Sub(monotonicEpoch)); sinceEpoch != 0 {
		return sinceEpoch
	}
	// the epoch itself, one nanosecond late: 0 is the zero time
	return 1
}

func (self monotonicTime) time() time.Time {
	if self == 0 {
		return time.Time{}
	}
	return monotonicEpoch.Add(time.Duration(self))
}

func (self monotonicTime) IsZero() bool {
	return self == 0
}

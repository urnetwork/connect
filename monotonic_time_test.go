package connect

import (
	"math"
	"strings"
	"testing"
	"time"
)

// An unset time must stay long before every other: read as the epoch, the
// process's start, it would look recent to a process just started, and a
// clock that was never started would look like one that is running.
func TestMonotonicTimeKeepsTheZeroTime(t *testing.T) {
	zero := monotonicTimeOf(time.Time{})
	if zero != 0 || !zero.IsZero() {
		t.Fatalf("the zero time is stored as %d", int64(zero))
	}
	if read := zero.time(); !read.IsZero() || read != (time.Time{}) {
		t.Fatalf("the zero time reads back as %v", read)
	}
	if since := time.Since(zero.time()); since != time.Duration(math.MaxInt64) {
		t.Fatalf("%v since an unset time, want the longest duration as of a time.Time", since)
	}
	// the epoch, and times before it, are set times
	for _, set := range []time.Time{monotonicEpoch, monotonicEpoch.Add(-time.Hour)} {
		stored := monotonicTimeOf(set)
		if stored.IsZero() || stored.time().IsZero() {
			t.Fatalf("%v is stored as unset", set)
		}
		if apart := stored.time().Sub(set); apart < 0 || time.Nanosecond < apart {
			t.Fatalf("%v reads back %v later", set, apart)
		}
		if !zero.time().Before(stored.time()) {
			t.Fatalf("an unset time is not before %v", set)
		}
	}
}

// Times are compared by their monotonic readings, which a wall clock step does
// not move, so the reading must survive the store: a time without one is
// compared by the wall clock.
func TestMonotonicTimeKeepsTheMonotonicReading(t *testing.T) {
	now := time.Now()
	offsets := []time.Duration{-2 * time.Hour, -time.Nanosecond, 0, time.Nanosecond, 15 * time.Second, 24 * time.Hour}
	for i, offset := range offsets {
		want := now.Add(offset)
		read := monotonicTimeOf(want).time()
		if !strings.Contains(read.String(), " m=") {
			t.Fatalf("%v reads back as %v, without its monotonic reading", want, read)
		}
		if !read.Equal(want) || read.Sub(now) != offset || now.Sub(read) != -offset {
			t.Fatalf("%v reads back %v away", want, read.Sub(want))
		}
		if i != 0 && !monotonicTimeOf(now.Add(offsets[i-1])).time().Before(read) {
			t.Fatalf("%v is not after %v", offset, offsets[i-1])
		}
	}
}

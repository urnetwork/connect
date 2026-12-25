package connect

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// A device clock the test sets ahead of (positive) or behind real time. Its
// readings keep time.Now's monotonic reading, as a real device clock's do: a
// change of the setting is a step of the wall clock only.
type platformClockTestDevice struct {
	ahead atomic.Int64
}

func (self *platformClockTestDevice) now() time.Time {
	return time.Now().Add(time.Duration(self.ahead.Load()))
}

func (self *platformClockTestDevice) set(ahead time.Duration) {
	self.ahead.Store(int64(ahead))
}

func newPlatformClockTest(ahead time.Duration) (*PlatformClock, *platformClockTestDevice) {
	device := &platformClockTestDevice{}
	device.set(ahead)
	return newPlatformClockWithDeviceNow(nil, device.now), device
}

// One answer of the platform, whose clock is real time, to a request the
// device sent `roundTrip` ago, stamped by the platform `stampAfter` into it.
func observePlatformAnswer(clock *PlatformClock, device *platformClockTestDevice, roundTrip time.Duration, stampAfter time.Duration) bool {
	receiveTime := device.now()
	sendTime := receiveTime.Add(-roundTrip)
	platformTime := time.Now().Add(-roundTrip).Add(stampAfter).Truncate(time.Millisecond)
	return clock.Observe(platformTime, time.Millisecond, sendTime, receiveTime)
}

func assertPlatformTimeNear(t *testing.T, clock *PlatformClock, within time.Duration) {
	t.Helper()
	if d := absDuration(clock.Now().Sub(time.Now())); within < d {
		t.Fatalf("platform time is off by %s, more than %s", d, within)
	}
}

// With nothing measured, the platform's time is the device's: the rule before
// any offset was known.
func TestPlatformClockUnmeasuredIsDeviceClock(t *testing.T) {
	clock, device := newPlatformClockTest(8 * time.Hour)
	if d := absDuration(clock.Now().Sub(device.now())); time.Second < d {
		t.Fatalf("an unmeasured clock moved the device time by %s", d)
	}
	if skew := clock.Skew(); skew.Known || skew.Wrong || skew.Applied {
		t.Fatalf("an unmeasured clock reports a skew: %+v", skew)
	}
	var nilClock *PlatformClock
	if d := absDuration(nilClock.Now().Sub(time.Now())); time.Second < d {
		t.Fatal("a nil clock is not the device clock")
	}
}

// A device 8 hours fast and one 8 hours slow both read the platform's time
// after one answer, and both are reported wrong by about 8 hours.
func TestPlatformClockFastAndSlowDevice(t *testing.T) {
	for _, ahead := range []time.Duration{8 * time.Hour, -8 * time.Hour} {
		clock, device := newPlatformClockTest(ahead)
		if !observePlatformAnswer(clock, device, 200*time.Millisecond, 100*time.Millisecond) {
			t.Fatalf("%s: the answer was not a sample", ahead)
		}
		assertPlatformTimeNear(t, clock, 250*time.Millisecond)
		skew := clock.Skew()
		if !skew.Known || !skew.Wrong || !skew.Applied || time.Second < absDuration(skew.DeviceAhead-ahead) {
			t.Fatalf("%s: skew %+v", ahead, skew)
		}
		// a deadline an hour after the platform's now is not passed, whichever
		// way the device clock is off
		deadline := time.Now().Add(time.Hour).UnixMilli()
		if clock.deadlinePassed(deadline) {
			t.Fatalf("%s: a deadline an hour ahead on platform time has passed", ahead)
		}
		if !clock.deadlinePassed(time.Now().Add(-time.Second).UnixMilli()) {
			t.Fatalf("%s: a deadline a second past on platform time has not passed", ahead)
		}
		// a platform time to wait for is on the device clock
		if d := absDuration(clock.DeviceTime(time.Now()).Sub(device.now())); 250*time.Millisecond < d {
			t.Fatalf("%s: the platform's now is %s off the device's now", ahead, d)
		}
	}
}

// A device whose clock is right, within a round trip, judges exactly on its
// own clock, and is not wrong.
func TestPlatformClockRightDeviceAppliesNothing(t *testing.T) {
	clock, device := newPlatformClockTest(300 * time.Millisecond)
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	skew := clock.Skew()
	if !skew.Known || skew.Wrong || skew.Applied {
		t.Fatalf("skew %+v", skew)
	}
	if d := absDuration(clock.Now().Sub(device.now())); 50*time.Millisecond < d {
		t.Fatalf("a right clock was moved by %s", d)
	}
}

// The bounds against a hostile network and a forged timestamp.
func TestPlatformClockBounds(t *testing.T) {
	settings := DefaultPlatformClockSettings()

	// an answer held past MaxRoundTrip is no sample
	clock, device := newPlatformClockTest(8 * time.Hour)
	if observePlatformAnswer(clock, device, settings.MaxRoundTrip+time.Second, 0) {
		t.Fatal("an answer held past the round trip bound was a sample")
	}
	if clock.Skew().Known {
		t.Fatal("a held answer was measured")
	}

	// an answer held for almost the whole bound, stamped at either end of
	// it, moves the estimate by at most half the bound
	for _, stampAfter := range []time.Duration{0, settings.MaxRoundTrip - time.Second} {
		clock, device := newPlatformClockTest(0)
		observePlatformAnswer(clock, device, settings.MaxRoundTrip-time.Second, stampAfter)
		if d := absDuration(clock.Now().Sub(time.Now())); settings.MaxRoundTrip/2 < d {
			t.Fatalf("a held answer moved the estimate by %s", d)
		}
	}

	// a forged timestamp three days off is measured, and reported, but never
	// applied: judgment stays on the device clock
	clock, device = newPlatformClockTest(0)
	forged := time.Now().Add(72 * time.Hour)
	if !clock.Observe(forged, time.Millisecond, device.now(), device.now()) {
		t.Fatal("a timestamp inside the measured bound was not a sample")
	}
	if skew := clock.Skew(); skew.Applied || !skew.Wrong {
		t.Fatalf("skew %+v", skew)
	}
	if d := absDuration(clock.Now().Sub(device.now())); time.Second < d {
		t.Fatalf("an offset beyond MaxOffset moved judgment by %s", d)
	}

	// a timestamp a decade off is no sample at all
	clock, device = newPlatformClockTest(0)
	if clock.Observe(time.Now().Add(10*365*24*time.Hour), time.Millisecond, device.now(), device.now()) {
		t.Fatal("a timestamp a decade off was a sample")
	}

	// once measured, one forged timestamp inside the bounds does not move
	// the estimate; a second that agrees with the forged one is a step of the
	// clock, and moves it
	clock, device = newPlatformClockTest(8 * time.Hour)
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	assertPlatformTimeNear(t, clock, 200*time.Millisecond)
	forged = time.Now().Add(6 * time.Hour)
	clock.Observe(forged, time.Millisecond, device.now(), device.now())
	assertPlatformTimeNear(t, clock, 200*time.Millisecond)
	if skew := clock.Skew(); time.Second < absDuration(skew.DeviceAhead-8*time.Hour) {
		t.Fatalf("one forged timestamp moved the reported skew: %+v", skew)
	}
	// an honest answer after the forged one keeps the estimate
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	assertPlatformTimeNear(t, clock, 200*time.Millisecond)
	// two answers that agree with each other and not with the estimate move it
	stepped := time.Now().Add(3 * time.Hour)
	clock.Observe(stepped, time.Millisecond, device.now(), device.now())
	assertPlatformTimeNear(t, clock, 200*time.Millisecond)
	clock.Observe(time.Now().Add(3*time.Hour), time.Millisecond, device.now(), device.now())
	if d := absDuration(clock.Now().Sub(time.Now().Add(3 * time.Hour))); time.Second < d {
		t.Fatalf("two agreeing answers did not move the estimate: off by %s", d)
	}
}

// A user sets a clock 8 hours fast right: the wall clock goes back 8 hours
// while the monotonic clock runs on, and the next read follows it without a
// new sample. A forward step (or a sleep) keeps the estimate, and the next
// answer that disagrees replaces it at once.
func TestPlatformClockDeviceClockSteps(t *testing.T) {
	clock, device := newPlatformClockTest(8 * time.Hour)
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	assertPlatformTimeNear(t, clock, 200*time.Millisecond)

	device.set(0)
	assertPlatformTimeNear(t, clock, 200*time.Millisecond)
	if skew := clock.Skew(); skew.Wrong || skew.Applied {
		t.Fatalf("the clock set right still reports %+v", skew)
	}

	// forward 5 hours: a sleep or a step, the device cannot tell
	device.set(5 * time.Hour)
	if d := absDuration(clock.Now().Sub(device.now())); 200*time.Millisecond < d {
		t.Fatalf("a forward jump was taken as a step: off the device by %s", d)
	}
	// it was a step: the next answer replaces the estimate at once
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	assertPlatformTimeNear(t, clock, 200*time.Millisecond)
}

// The Date of an HTTP answer is a sample to the second.
func TestPlatformClockHttpDate(t *testing.T) {
	clock, device := newPlatformClockTest(-8 * time.Hour)
	header := http.Header{}
	header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	sendTime := device.now()
	if !clock.observeHttpDate(header, sendTime, device.now()) {
		t.Fatal("the Date was not a sample")
	}
	assertPlatformTimeNear(t, clock, 1500*time.Millisecond)
	if clock.observeHttpDate(http.Header{}, sendTime, device.now()) {
		t.Fatal("an answer with no Date was a sample")
	}
}

// Listeners hear a change of the skew once.
func TestPlatformClockSkewListener(t *testing.T) {
	clock, device := newPlatformClockTest(8 * time.Hour)
	changes := make(chan PlatformClockSkew, 8)
	remove := clock.AddSkewListener(func(skew PlatformClockSkew) {
		changes <- skew
	})
	defer remove()
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	select {
	case skew := <-changes:
		if !skew.Wrong {
			t.Fatalf("skew %+v", skew)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no skew change")
	}
	observePlatformAnswer(clock, device, 100*time.Millisecond, 50*time.Millisecond)
	select {
	case skew := <-changes:
		t.Fatalf("an unchanged skew was heard: %+v", skew)
	case <-time.After(200 * time.Millisecond):
	}
}

// A contract id carries the millisecond it was minted at.
func TestIdTime(t *testing.T) {
	before := time.Now().Truncate(time.Millisecond)
	id := NewId()
	after := time.Now()
	if idTime := id.Time(); idTime.Before(before) || after.Before(idTime) {
		t.Fatalf("id time %s outside [%s, %s]", idTime, before, after)
	}
	at := time.Now().Add(-8 * time.Hour).Truncate(time.Millisecond)
	if !platformClockTestIdAt(at).Time().Equal(at) {
		t.Fatal("an id minted at a time does not carry it")
	}
}

// An id minted at `at`, as the platform's clock reads it.
func platformClockTestIdAt(at time.Time) Id {
	id := NewId()
	ms := uint64(at.UnixMilli())
	id[0] = byte(ms >> 40)
	id[1] = byte(ms >> 32)
	id[2] = byte(ms >> 24)
	id[3] = byte(ms >> 16)
	id[4] = byte(ms >> 8)
	id[5] = byte(ms)
	return id
}

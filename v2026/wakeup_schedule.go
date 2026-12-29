package connect

import (
	mathrand "math/rand/v2"
	"sync/atomic"
	"time"
)

// all regular protocol ping messages should align to this schedule
// this ensures the radio wakes up for as little as possible

// FIXME when the server ping matches the client ping, we can increase this to 10s
// const WakeupEpoch = 1 * time.Second

func WakeupAfter(d time.Duration, epoch time.Duration) <-chan time.Time {
	now := time.Now()
	t := WakeupTime(now.Add(d), epoch)
	return time.After(t.Sub(now))
}

// resetWakeupTimer resets a reusable timer onto the regular wakeup schedule.
// It is for hot selects where another arm often wins; constructing WakeupAfter
// there would abandon one newly allocated timer per message.
// offset shifts the schedule; zero is the wall-clock one.
func resetWakeupTimer(timer *time.Timer, d time.Duration, epoch time.Duration, offset time.Duration) {
	now := time.Now()
	timer.Reset(wakeupTimeWithOffset(now.Add(d), epoch, offset).Sub(now))
}

func WakeupTime(t time.Time, epoch time.Duration) time.Time {
	r := (time.Duration(t.UnixNano()) * time.Nanosecond) % epoch
	if r == 0 {
		return t
	}
	return t.Add(epoch - r)
}

// WakeupTime on the schedule shifted by offset: the first instant at or after t
// that lies offset past a multiple of epoch. A zero offset is the wall-clock
// schedule that every owner shares.
func wakeupTimeWithOffset(t time.Time, epoch time.Duration, offset time.Duration) time.Time {
	r := (time.Duration(t.UnixNano()) - offset) % epoch
	if r < 0 {
		r += epoch
	}
	if r == 0 {
		return t
	}
	return t.Add(epoch - r)
}

// Draws one owner's offset on the wakeup schedule, uniform in [0, jitter).
// Non-positive jitter is the wall-clock schedule, offset zero.
func wakeupOffset(jitter time.Duration) time.Duration {
	if jitter <= 0 {
		return 0
	}
	return time.Duration(mathrand.Int64N(int64(jitter)))
}

// pingPacer paces one writer's keepalive pings from its last write. A ping is
// due at the first wakeup instant at least timeout after the last write: the
// instant a timer reset after every write would choose. Writes only note their
// time. When the timer fires before the due instant that later writes moved,
// it is re-armed for that instant, so a busy writer arms its timer about once
// per ping interval instead of once per write, and each arm of a heaped timer
// is a timer heap modify (server CPUOPT2.md §9).
//
// Instants compare by their monotonic readings, which stop with the clock while
// a phone is suspended, never by wall-clock nanoseconds. So does the timer, and
// the peer's own limit does not: on a phone that naps, five to ten seconds awake
// can be a minute at the peer, which closes the connection. With
// watchHostSleep, a sleep the detector notices brings the ping forward to
// sleepTimeout after the last write, sleep counted. That costs at most one ping
// per sleep, at a moment the host is awake anyway, and none on a host that
// does not sleep.
//
// One goroutine owns a pacer; only noticeHostSleep is for others.
type pingPacer struct {
	timer   *time.Timer
	timeout time.Duration
	// the wakeup schedule: multiples of epoch, shifted by offset
	epoch         time.Duration
	offset        time.Duration
	lastWriteTime time.Time
	// the host's clock, time.Now outside package tests
	now func() time.Time
	// nil outside package tests
	armForTest func()

	// what tells of the host's sleeps, nil for none
	sleepDetector *SchedulerPauseDetector
	// the longest the last write may lie back, sleep counted, once the host
	// has slept since it
	sleepTimeout time.Duration
	// the host slept since the last write
	slept bool
	// a sleep the owner has not looked at yet
	sleepNoticed atomic.Bool
}

// Creates the pacer of a writer whose last write was just now, its timer armed
// for the first ping. A nil now is time.Now.
func newPingPacer(
	timeout time.Duration,
	epoch time.Duration,
	offset time.Duration,
	now func() time.Time,
	armForTest func(),
) *pingPacer {
	if now == nil {
		now = time.Now
	}
	pacer := &pingPacer{
		timeout:       timeout,
		epoch:         epoch,
		offset:        offset,
		lastWriteTime: now(),
		now:           now,
		armForTest:    armForTest,
	}
	pacer.timer = time.NewTimer(pacer.due().Sub(pacer.lastWriteTime))
	if armForTest != nil {
		armForTest()
	}
	return pacer
}

// Has the detector tell the pacer of the host's sleeps until stop. A nil
// detector or a non-positive timeout tells it of none.
func (self *pingPacer) watchHostSleep(detector *SchedulerPauseDetector, timeout time.Duration) {
	if detector == nil || timeout <= 0 {
		return
	}
	self.sleepDetector = detector
	self.sleepTimeout = timeout
	detector.subscribePacer(self)
}

// Tells the owner that the host slept, by firing its timer: the owner then
// looks at the clock. A timer of the owner's own, rather than one channel for
// every writer in its select, since a host that runs thousands of writers would
// have each of their selects lock that channel. Safe for concurrent use with
// the owner, and never blocks.
func (self *pingPacer) noticeHostSleep() {
	self.sleepNoticed.Store(true)
	self.timer.Reset(0)
}

// The instant the last write makes the next ping due.
func (self *pingPacer) due() time.Time {
	return wakeupTimeWithOffset(self.lastWriteTime.Add(self.timeout), self.epoch, self.offset)
}

// How long after now the ping is due, not positive when it is.
func (self *pingPacer) wait(now time.Time) time.Duration {
	wait := self.due().Sub(now)
	if self.slept {
		wait = min(wait, self.sleepTimeout-hostElapsed(self.lastWriteTime, now))
	}
	return wait
}

// Re-arms the timer for the due instant.
func (self *pingPacer) arm(wait time.Duration) {
	self.timer.Reset(wait)
	if self.armForTest != nil {
		self.armForTest()
	}
	if self.sleepNoticed.Load() {
		// a notice whose own reset this one may have undone
		self.timer.Reset(0)
	}
}

// Notes a write that ended just now. The timer is left as it is.
func (self *pingPacer) wrote() {
	self.lastWriteTime = self.now()
	self.slept = false
}

// Takes a fire of the timer. True when the ping is due; otherwise the timer is
// re-armed for the instant that the writes since, or a sleep, moved it to.
func (self *pingPacer) fired() bool {
	// before the clock is read, so that the reading counts the sleep noticed
	if self.sleepNoticed.Swap(false) {
		self.slept = true
	}
	if wait := self.wait(self.now()); 0 < wait {
		self.arm(wait)
		return false
	}
	return true
}

// Notes a ping that ended just now and arms the timer for the next.
func (self *pingPacer) pinged() {
	self.wrote()
	self.arm(self.wait(self.lastWriteTime))
}

// Stops the timer when the writer exits.
func (self *pingPacer) stop() {
	if self.sleepDetector != nil {
		// first, since a notice resets the timer
		self.sleepDetector.unsubscribePacer(self)
	}
	self.timer.Stop()
}

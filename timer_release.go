package connect

// Lets go of what a stopped timer's function reaches.
//
// Stopping a timer only marks it. It stays in the heap of the P it was armed on
// until it comes to the head, at the moment it was armed for, or until that P
// clears it out: when the P adds a timer and the stopped one is last in its
// heap, when more than a quarter of its timers are stopped, or when one that
// was moved comes due (runtime/time.go: timer.stop, timers.cleanHead,
// timers.adjust, timers.check). A P that is idle does none of this, so a process
// with little to do can keep the timer for all of its time, and with it all that
// its function reaches: for a method of a closed owner, the owner.

import (
	"sync/atomic"
	"time"
)

// releasableTimer is a time.AfterFunc timer for an owner that can be closed
// long before the timer is due.
type releasableTimer struct {
	timer *time.Timer
	run   *atomic.Pointer[func()]
}

// Runs run in its own goroutine once timeout has passed.
func newReleasableTimer(timeout time.Duration, run func()) *releasableTimer {
	// what the runtime holds, which is not the releasableTimer
	held := &atomic.Pointer[func()]{}
	held.Store(&run)
	return &releasableTimer{
		timer: time.AfterFunc(timeout, func() {
			if run := held.Load(); run != nil {
				(*run)()
			}
		}),
		run: held,
	}
}

// As time.Timer.Reset. A released timer runs nothing.
func (self *releasableTimer) Reset(timeout time.Duration) bool {
	return self.timer.Reset(timeout)
}

// As time.Timer.Stop. The timer can be armed again, so it keeps its function.
func (self *releasableTimer) Stop() bool {
	return self.timer.Stop()
}

// Stops the timer for good and lets go of its function. As with Stop, a run
// that has begun goes on.
func (self *releasableTimer) Release() bool {
	stopped := self.timer.Stop()
	self.run.Store(nil)
	return stopped
}

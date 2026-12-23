package connect

// A provider's share limiter paces the bytes the provider returns to the
// clients it serves to a byte rate the provider's owner chose: the provider's
// maximum sharing speed (sdk provide share limits). The provider waits on it
// in its return sender (RemoteUserNatProvider.sendReturnItem), where waiting
// is allowed: a dedicated TCP socket reader that waits stops reading its
// upstream socket, so the flow slows to the rate through TCP flow control,
// and a datagram shard worker that waits fills its bounded queue, so later
// datagrams are refused and counted as on any congestion. No shared receive
// callback ever waits on it.
//
// The rate is a token bucket kept as a theoretical arrival time (the generic
// cell rate algorithm). Only the oldest waiter runs a timer. It advances
// the arrival time by the bytes' time at the rate when it succeeds, so
// canceling it leaves all credit for the next waiter. A burst up to the
// bucket's size passes at once. The arithmetic is in whole nanoseconds. A rate
// change forgives the reservations and wakes every waiting one, which then
// proceeds: the new rate paces what follows.
//
// Safe for concurrent use. The owner keeps one limiter for the life of its
// provider role and passes it to each provider it builds, so a rate change
// reaches the provider in place.

import (
	"context"
	"sync"
	"time"
)

type ProviderShareLimiterSettings struct {
	// The bucket holds this long of the rate, so a burst up to it passes
	// without waiting. Non-positive holds only MinBurstByteCount.
	BurstDuration time.Duration
	// The bucket holds at least this many bytes at any rate, so a return of
	// common size never waits on its own reservation at a low rate.
	MinBurstByteCount ByteCount
}

// A fifth of a second of the rate, and at least 64 KiB: about one
// congestion window of a single fast flow, so pacing stays smooth without
// letting a burst run far past the rate.
func DefaultProviderShareLimiterSettings() *ProviderShareLimiterSettings {
	return &ProviderShareLimiterSettings{
		BurstDuration:     200 * time.Millisecond,
		MinBurstByteCount: 64 * 1024,
	}
}

// Pending reservations are linked in admission order. Only a queued
// successor needs a wakeup channel.
type providerShareWait struct {
	previous, next *providerShareWait
	turn           chan struct{}
}

// The bucket and wait queue are owned by the same rate generation.
type ProviderShareLimiter struct {
	settings *ProviderShareLimiterSettings

	stateLock sync.Mutex
	// bytes per second, 0 for no limit
	byteRate ByteCount
	// When every committed byte is covered. A time before now is a full bucket.
	arrivalTime time.Time
	first, last *providerShareWait
	// closed and replaced on every rate change, which wakes the waiting
	// reservations
	rateChange chan struct{}

	// test seams; time.Now and time.After outside tests
	now   func() time.Time
	after func(delay time.Duration) <-chan time.Time
}

// A limiter with no limit. SetByteRate sets one.
func NewProviderShareLimiter(settings *ProviderShareLimiterSettings) *ProviderShareLimiter {
	return newProviderShareLimiterWithClock(settings, time.Now, time.After)
}

func newProviderShareLimiterWithClock(
	settings *ProviderShareLimiterSettings,
	now func() time.Time,
	after func(delay time.Duration) <-chan time.Time,
) *ProviderShareLimiter {
	return &ProviderShareLimiter{
		settings:   settings,
		rateChange: make(chan struct{}),
		now:        now,
		after:      after,
	}
}

// The fastest rate a limiter keeps, 1 GB/s. A faster one is kept as this, which
// holds every nanosecond product of the arithmetic inside int64.
const providerShareLimiterMaxByteRate = ByteCount(1000 * 1000 * 1000)

// Sets the rate in bytes per second; non-positive removes the limit. A change
// fills the bucket, forgives every reservation and wakes the waiting ones.
func (self *ProviderShareLimiter) SetByteRate(byteRate ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	byteRate = min(max(byteRate, 0), providerShareLimiterMaxByteRate)
	if self.byteRate == byteRate {
		return
	}
	self.byteRate = byteRate
	self.arrivalTime = time.Time{}
	self.first, self.last = nil, nil
	close(self.rateChange)
	self.rateChange = make(chan struct{})
}

// The rate in bytes per second, 0 for no limit.
func (self *ProviderShareLimiter) ByteRate() ByteCount {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.byteRate
}

// Takes byteCount bytes of the rate and waits until the rate covers them.
// True when the bytes may be sent: at once with no limit or while the bucket
// holds them, else after the wait or a rate change. False when ctx ends
// first; the bytes are then given back, so a canceled send does not slow the
// sends that follow it. A nil limiter never waits.
func (self *ProviderShareLimiter) Wait(ctx context.Context, byteCount ByteCount) bool {
	if self == nil || byteCount <= 0 {
		return true
	}
	self.stateLock.Lock()
	if self.byteRate <= 0 {
		self.stateLock.Unlock()
		return true
	}
	if ctx.Err() != nil {
		self.stateLock.Unlock()
		return false
	}
	rateChange := self.rateChange
	start := self.now()
	duration := self.byteDurationWithLock(byteCount)
	burst := self.byteDurationWithLock(self.burstByteCountWithLock())
	// Credit accrues from admission, including time spent behind earlier
	// waiters. Only the head may commit that credit.
	covered := self.coveredWithLock(start, duration)
	if self.first == nil && !start.Add(burst).Before(covered) {
		self.arrivalTime = covered
		self.stateLock.Unlock()
		return true
	}
	wait := &providerShareWait{previous: self.last}
	if self.last == nil {
		self.first = wait
	} else {
		self.last.next = wait
		wait.turn = make(chan struct{})
	}
	self.last = wait
	self.stateLock.Unlock()

	if wait.turn != nil {
		select {
		case <-wait.turn:
		case <-rateChange:
			return ctx.Err() == nil
		case <-ctx.Done():
			self.finishWait(wait, rateChange, time.Time{})
			return false
		}
		self.stateLock.Lock()
		covered = self.coveredWithLock(start, duration)
		self.stateLock.Unlock()
	}
	if delay := covered.Sub(self.now().Add(burst)); 0 < delay {
		select {
		case <-self.after(delay):
		case <-rateChange:
			return ctx.Err() == nil
		case <-ctx.Done():
		}
	}
	if ctx.Err() != nil {
		self.finishWait(wait, rateChange, time.Time{})
		return false
	}
	self.finishWait(wait, rateChange, covered)
	return true
}

// Start a reservation at admission or after previously committed bytes.
func (self *ProviderShareLimiter) coveredWithLock(start time.Time, duration time.Duration) time.Time {
	if start.Before(self.arrivalTime) {
		start = self.arrivalTime
	}
	return start.Add(duration)
}

// Unlink a canceled wait anywhere in the queue or commit a successful head.
// A rate change already released the entire old queue.
func (self *ProviderShareLimiter) finishWait(wait *providerShareWait, rateChange chan struct{}, covered time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.rateChange != rateChange {
		return
	}
	if !covered.IsZero() {
		self.arrivalTime = covered
	}
	if wait.next != nil {
		wait.next.previous = wait.previous
	} else {
		self.last = wait.previous
	}
	if wait.previous != nil {
		wait.previous.next = wait.next
	} else {
		self.first = wait.next
		if self.first != nil {
			close(self.first.turn)
		}
	}
}

// How long the rate takes to cover byteCount, in whole nanoseconds. Requires
// a rate.
func (self *ProviderShareLimiter) byteDurationWithLock(byteCount ByteCount) time.Duration {
	// whole seconds first, so the product stays far inside int64 for any count
	seconds := byteCount / self.byteRate
	remainder := byteCount % self.byteRate
	return time.Duration(seconds)*time.Second +
		time.Duration(remainder)*time.Second/time.Duration(self.byteRate)
}

// The bucket's size at the current rate.
func (self *ProviderShareLimiter) burstByteCountWithLock() ByteCount {
	burst := self.settings.MinBurstByteCount
	if 0 < self.settings.BurstDuration {
		rateBurst := ByteCount(int64(self.byteRate) * int64(self.settings.BurstDuration) / int64(time.Second))
		burst = max(burst, rateBurst)
	}
	return burst
}

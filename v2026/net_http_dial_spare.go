package connect

// net_http_dial_spare.go -- one attempt of a platform transport's h1 dial at a
// time, and at most one spare beside it.
//
// The strategy raced a ParallelBlockSize (4) of its dialers at once for each
// dial (parallelEvalWithRouteHedge): the normal one and the resilient ones,
// which a platform dial has five of. So each logical h1 dial was four tcp
// connections, four tls handshakes and up to four upgrades, against the
// platform's admission limit of the device's address, which a carrier NAT
// shares with many, and four times the dial's bytes on a slow uplink.
//
// A dial whose context carries the platform transport's timing (h1DialTiming)
// paces its parallel attempts with h1DialSpare instead, happy-eyeballs style:
//   - one attempt dials first, in the strategy's weighted order;
//   - the spare, the next in that order, starts beside it once it stalls,
//     by the rules that start the transport's h3 carriers beside a slow h1
//     (transport_h1_dial_progress.go), per attempt: its tcp has not connected
//     within tcpRoundTrips of the round trip the dial knows, or its tls and
//     upgrade have not ended within spareRoundTrips of its tcp's round trip,
//     each at least spareMinTimeout. A name being resolved holds the spare:
//     the spare's resolution would wait on the same lookup;
//   - an attempt that ends without a connection is replaced at once;
//   - an attempt with a tcp connection, or on its way to one, holds a place,
//     and none starts while two do. An attempt whose tcp has not connected
//     within its budget gives its place to the next and dials on: a path that
//     drops the dial's packets reaches every dialer, and the extenders, as
//     soon as before. If it connects after all it holds a place again, so more
//     than two can have a connection then.
// So a dial on a fast link is one tcp connection, one tls handshake and one
// upgrade, as fast as the race's fastest was. Each attempt keeps its own
// address race (net_dial_race.go), and so its fallback across families.

import (
	"context"
	"sync"
	"time"
)

// The pacing of one logical dial's attempts. A nil *h1DialSpare paces nothing.
// Safe for concurrent use.
type h1DialSpare struct {
	timing *h1DialTiming

	stateLock sync.Mutex
	// the attempts started and not ended, in their order
	attempts []*h1DialSpareAttempt
	// tickets are taken in the order of the launches, and admitted in it
	nextTicket     uint64
	admittedTicket uint64
	// the dial has its result: no attempt starts any more
	final bool
	// the round trip the dial's tcp measured last, zero for none
	roundTrip time.Duration
	// closed and replaced at each change of the state
	notify chan struct{}
}

// One attempt of the dial. Guarded by its h1DialSpare's stateLock.
type h1DialSpareAttempt struct {
	startTime time.Time
	// its name is being resolved, and was last answered at answerTime
	resolving  bool
	answerTime time.Time
	// its first tcp attempt began, and its first tcp connection completed
	// roundTrip later; zero for not yet
	tcpStartTime   time.Time
	tcpConnectTime time.Time
	roundTrip      time.Duration
}

// When the attempt's tcp phase began, its first tcp attempt or the answer it
// begins on; zero for not yet.
func (self *h1DialSpareAttempt) tcpPhaseTime() time.Time {
	if !self.tcpStartTime.IsZero() {
		return self.tcpStartTime
	}
	if !self.resolving {
		return self.answerTime
	}
	return time.Time{}
}

// The pacing of a dial of the timing, nil for none: a dial with no timing, as
// every dial but the platform transport's h1, keeps the strategy's race.
func newH1DialSpare(timing *h1DialTiming) *h1DialSpare {
	if timing == nil || timing.spareMinTimeout <= 0 {
		return nil
	}
	return &h1DialSpare{
		timing: timing,
		notify: make(chan struct{}),
	}
}

// A place in the order of the attempts, taken when the strategy launches one.
func (self *h1DialSpare) ticket() uint64 {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ticket := self.nextTicket
	self.nextTicket += 1
	return ticket
}

// Waits until the attempt of the ticket may start, and returns the context it
// dials in, which reports its progress, and its end, which the caller calls
// with whether the dial has its result once the attempt ends. False when ctx
// ends first, or the dial already has its result.
func (self *h1DialSpare) acquire(ctx context.Context, ticket uint64) (context.Context, func(final bool), bool) {
	if self == nil {
		return ctx, func(bool) {}, true
	}
	for {
		var attempt *h1DialSpareAttempt
		var notify chan struct{}
		var wakeTime time.Time
		admitted := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.final {
				return false
			}
			notify = self.notify
			if ticket != self.admittedTicket {
				return false
			}
			now := time.Now()
			var admit bool
			admit, wakeTime = self.admitsWithLock(now)
			if !admit {
				return false
			}
			attempt = &h1DialSpareAttempt{startTime: now}
			self.attempts = append(self.attempts, attempt)
			self.admittedTicket += 1
			self.changedWithLock()
			return true
		}()
		if admitted {
			observer := tunDialObserver(ctx)
			attemptCtx := WithTunDialObserver(ctx, func(event TunDialEvent) {
				if observer != nil {
					observer(event)
				}
				self.observe(attempt, event)
			})
			return attemptCtx, func(final bool) {
				self.end(attempt, final)
			}, true
		}
		if func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.final
		}() {
			return ctx, func(bool) {}, false
		}
		var wake <-chan time.Time
		var timer *time.Timer
		if !wakeTime.IsZero() {
			timer = time.NewTimer(max(0, time.Until(wakeTime)))
			wake = timer.C
		}
		select {
		case <-ctx.Done():
		case <-notify:
		case <-wake:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return ctx, func(bool) {}, false
		}
	}
}

// Whether the next attempt may start now, and if not, the next time that may
// change with no event, zero for none: when no attempt holds a place, or one
// does and its spare is due.
func (self *h1DialSpare) admitsWithLock(now time.Time) (bool, time.Time) {
	holders := []*h1DialSpareAttempt{}
	var wakeTime time.Time
	for _, attempt := range self.attempts {
		holdTime, ok := self.holdTimeWithLock(attempt)
		if ok && !now.Before(holdTime) {
			// its tcp stalled: it dials on, in no place
			continue
		}
		holders = append(holders, attempt)
		if ok {
			wakeTime = earliestTime(wakeTime, holdTime)
		}
	}
	switch len(holders) {
	case 0:
		return true, time.Time{}
	case 1:
		spareTime := self.spareTimeWithLock(holders[0])
		if !spareTime.IsZero() && !now.Before(spareTime) {
			return true, time.Time{}
		}
		return false, earliestTime(wakeTime, spareTime)
	default:
		return false, wakeTime
	}
}

// The earlier of two times, either zero for none.
func earliestTime(a time.Time, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	default:
		return earlierTime(a, b)
	}
}

// The round trip the attempt's budgets scale with before its own tcp
// connected: the dial's last measure, or the transport's before the dial.
func (self *h1DialSpare) estimateWithLock() time.Duration {
	if 0 < self.roundTrip {
		return self.roundTrip
	}
	return self.timing.roundTrip
}

// When an attempt in its tcp phase gives up its place, and false for an
// attempt that keeps it until it ends: one that resolves its name, one with a
// connection, and one that reports no progress.
func (self *h1DialSpare) holdTimeWithLock(attempt *h1DialSpareAttempt) (time.Time, bool) {
	tcpPhaseTime := attempt.tcpPhaseTime()
	if !attempt.tcpConnectTime.IsZero() || tcpPhaseTime.IsZero() {
		return time.Time{}, false
	}
	return tcpPhaseTime.Add(self.budget(self.timing.tcpRoundTrips, self.estimateWithLock())), true
}

// When the spare starts beside the attempt, zero for not while it resolves
// its name: at its tls and upgrade's stall, or its tcp's, or for an attempt
// that reports no progress, at the tcp budget from its start.
func (self *h1DialSpare) spareTimeWithLock(attempt *h1DialSpareAttempt) time.Time {
	if !attempt.tcpConnectTime.IsZero() {
		return attempt.tcpConnectTime.Add(self.budget(self.timing.spareRoundTrips, attempt.roundTrip))
	}
	if tcpPhaseTime := attempt.tcpPhaseTime(); !tcpPhaseTime.IsZero() {
		return tcpPhaseTime.Add(self.budget(self.timing.tcpRoundTrips, self.estimateWithLock()))
	}
	if attempt.resolving {
		return time.Time{}
	}
	return attempt.startTime.Add(self.budget(self.timing.tcpRoundTrips, self.estimateWithLock()))
}

// roundTrips of roundTrip, at most spareMaxTimeout, and at least
// spareMinTimeout: a round trip a retransmitted syn measured is long.
func (self *h1DialSpare) budget(roundTrips int, roundTrip time.Duration) time.Duration {
	scaled := time.Duration(max(0, roundTrips)) * roundTrip
	if 0 < self.timing.spareMaxTimeout {
		scaled = min(scaled, self.timing.spareMaxTimeout)
	}
	return max(self.timing.spareMinTimeout, scaled)
}

// Notes the attempt's progress. Never blocks.
func (self *h1DialSpare) observe(attempt *h1DialSpareAttempt, event TunDialEvent) {
	now := time.Now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch event {
	case TunDialDnsStarted:
		if attempt.tcpStartTime.IsZero() {
			attempt.resolving = true
		}
	case TunDialDnsAnswered:
		if attempt.resolving {
			attempt.resolving = false
			attempt.answerTime = now
		}
	case TunDialTcpStarted:
		attempt.resolving = false
		if attempt.tcpStartTime.IsZero() {
			attempt.tcpStartTime = now
		}
	case TunDialTcpConnected:
		if !attempt.tcpConnectTime.IsZero() {
			return
		}
		attempt.tcpConnectTime = now
		if !attempt.tcpStartTime.IsZero() {
			attempt.roundTrip = now.Sub(attempt.tcpStartTime)
			self.roundTrip = attempt.roundTrip
		}
	default:
		return
	}
	self.changedWithLock()
}

// Ends the attempt. A final end, the dial's result, starts no more attempts.
func (self *h1DialSpare) end(attempt *h1DialSpareAttempt, final bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i, other := range self.attempts {
		if other == attempt {
			self.attempts = append(self.attempts[:i], self.attempts[i+1:]...)
			break
		}
	}
	self.final = self.final || final
	self.changedWithLock()
}

// Wakes every waiting attempt to read the state again.
func (self *h1DialSpare) changedWithLock() {
	close(self.notify)
	self.notify = make(chan struct{})
}

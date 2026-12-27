package connect

// http_upgrade_deadline.go -- the deadline of an h1 dial's handshakes, which a
// slow link's round trip extends.
//
// The strategy's HandshakeTimeout (5 s) bounded each attempt of an h1 dial
// whole: the resolution of its name, its tcp, its tls and the upgrade. Above
// a 1.67 s round trip the three round trips of tcp, tls and the upgrade do not
// fit in it, and on a very poor link a cold DoH lookup ahead of them takes
// about as long as they do, so every attempt ended at 5 s with its tls nearly
// done, and only QUIC could connect such a device.
//
// A platform transport's h1 dial carries its timing (h1DialTiming), and each
// handshake of an attempt, the h1+ upgrade's and a WebSocket's, runs under a
// deadline that its own progress moves (newH1HandshakeContext), the latest of:
//   - HandshakeTimeout from its start, as it always had, which every dial on a
//     fast link keeps;
//   - handshakeRoundTrips and tcpRoundTrips of the round trip the transport
//     last measured on the network, from its start;
//   - HandshakeTimeout from the resolution of its target's name: a cold DoH
//     lookup, which takes the round trips of its own connection, uses none of
//     the time of the tcp, the tls and the upgrade after it;
//   - once its tcp connected, or the QUIC connection of the extender it goes
//     through (dialExtenderQuic), handshakeRoundTrips of that connection's
//     round trip from the connect;
// and never past maxTimeout from its start. The h1+ upgrade's wait for the
// platform's answer, half the handshake timeout, takes half the round trips
// the same way.
//
// The transport's h3 carriers read the same deadline (h1StallTime), so an h1
// whose tls and upgrade cannot end before it still starts them at once. The
// timing paces the dial's attempts too (net_http_dial_spare.go).

import (
	"context"
	"sync"
	"time"
)

// How the round trip of its path times an h1 dial. The platform transport
// builds one for each dial from its settings and its last measured round
// trip (PlatformTransport.h1DialTiming), and the dial's context carries it
// (withH1DialTiming). Immutable once built.
type h1DialTiming struct {
	// the round trip of the transport's last tcp connection on the network,
	// zero for none yet
	roundTrip time.Duration
	// how many round trips of its tcp connection a handshake's tls and
	// upgrade may take once it connected; non-positive scales nothing
	handshakeRoundTrips int
	// how many round trips its tcp connect may take, ahead of those
	tcpRoundTrips int
	// the latest a handshake's round trips extend its deadline to, from its
	// start; non-positive bounds it by its context alone
	maxTimeout time.Duration

	// the pacing of the dial's attempts (net_http_dial_spare.go): how many
	// round trips of its tcp an attempt's tls and upgrade take before the
	// spare starts beside it, the least wait of each budget, and the most its
	// round trips make of one; a non-positive least wait races the
	// strategy's block, as a dial with no timing does
	spareRoundTrips int
	spareMinTimeout time.Duration
	spareMaxTimeout time.Duration
}

type h1DialTimingContextKey struct{}

type h1HandshakeContextKey struct{}

// The dials made with the returned context are timed by timing. Nil leaves
// ctx as it is.
func withH1DialTiming(ctx context.Context, timing *h1DialTiming) context.Context {
	if timing == nil {
		return ctx
	}
	return context.WithValue(ctx, h1DialTimingContextKey{}, timing)
}

// The timing ctx carries, nil for a dial with none, which keeps its fixed
// handshake timeout and the strategy's race.
func h1DialTimingFromContext(ctx context.Context) *h1DialTiming {
	timing, _ := ctx.Value(h1DialTimingContextKey{}).(*h1DialTiming)
	return timing
}

// The deadline of a handshake that began at startTime with the fixed timeout,
// whose target's name resolved at answerTime and whose tcp connected at
// connectTime after roundTrip, a zero time for not yet (see the file header).
// Never past maxTimeout from startTime, nor before timeout from it. A zero
// time for a handshake that nothing bounds.
func (self *h1DialTiming) handshakeDeadline(startTime time.Time, timeout time.Duration, answerTime time.Time, connectTime time.Time, roundTrip time.Duration) time.Time {
	if timeout <= 0 {
		return time.Time{}
	}
	deadline := startTime.Add(timeout)
	if self == nil || self.handshakeRoundTrips <= 0 {
		return deadline
	}
	scaled := deadline
	if 0 < self.roundTrip {
		scaled = laterTime(scaled, startTime.Add(time.Duration(self.handshakeRoundTrips+max(0, self.tcpRoundTrips))*self.roundTrip))
	}
	if !answerTime.IsZero() {
		scaled = laterTime(scaled, answerTime.Add(timeout))
	}
	if !connectTime.IsZero() && 0 < roundTrip {
		scaled = laterTime(scaled, connectTime.Add(time.Duration(self.handshakeRoundTrips)*roundTrip))
	}
	if 0 < self.maxTimeout {
		scaled = earlierTime(scaled, startTime.Add(self.maxTimeout))
	}
	return laterTime(deadline, scaled)
}

// The h1+ upgrade's wait for the platform's answer after its tcp and tls,
// given the wait it had: half the handshake's round trips of the connection's
// round trip, when that is longer.
func (self *h1DialTiming) answerTimeout(timeout time.Duration, roundTrip time.Duration) time.Duration {
	if self == nil || self.handshakeRoundTrips <= 0 || roundTrip <= 0 {
		return timeout
	}
	return max(timeout, time.Duration(self.handshakeRoundTrips)*roundTrip/2)
}

func laterTime(a time.Time, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

func earlierTime(a time.Time, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// The context of one handshake under its scaled deadline. Done closes, and Err
// reads context.DeadlineExceeded, once the deadline passes, which the
// resolution of the handshake's target and its first connection move later; or
// with the parent's error when the parent ends first; or context.Canceled at
// close. Deadline reads the deadline in force, the parent's when that is
// sooner, and is final once the connection is up. The handshake's dial reports
// to it through the observer its context carries, as well as to the parent's,
// and an extender's QUIC connection to it alone (noteH1CarrierConnect). Safe
// for concurrent use.
type h1HandshakeContext struct {
	parent     context.Context
	timing     *h1DialTiming
	timeout    time.Duration
	startTime  time.Time
	done       chan struct{}
	stopParent func() bool

	stateLock    sync.Mutex
	answerTime   time.Time
	tcpStartTime time.Time
	connectTime  time.Time
	roundTrip    time.Duration
	deadline     time.Time
	timer        *time.Timer
	err          error
}

// Starts a handshake of timing with the fixed timeout under parent. Returns
// the context the handshake runs in, which carries the handshake's tcp
// observer, and the handshake, which the caller closes when the handshake
// ends. A timeout of zero is the parent's bound alone.
func newH1HandshakeContext(parent context.Context, timing *h1DialTiming, timeout time.Duration) (context.Context, *h1HandshakeContext) {
	now := time.Now()
	self := &h1HandshakeContext{
		parent:    parent,
		timing:    timing,
		timeout:   timeout,
		startTime: now,
		done:      make(chan struct{}),
	}
	self.deadline = timing.handshakeDeadline(now, timeout, time.Time{}, time.Time{}, 0)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.deadline.IsZero() {
			self.timer = time.AfterFunc(self.deadline.Sub(now), self.expire)
		}
	}()
	self.stopParent = context.AfterFunc(parent, func() {
		self.end(parent.Err())
	})
	parentObserver := tunDialObserver(parent)
	ctx := context.WithValue(self, h1HandshakeContextKey{}, self)
	return WithTunDialObserver(ctx, func(event TunDialEvent) {
		if parentObserver != nil {
			parentObserver(event)
		}
		self.observe(event)
	}), self
}

// Notes that the handshake which dials in ctx has its connection now, one that is
// no tcp connection and whose own handshake took roundTrip: its deadline moves as
// with a tcp connection. The dial's observers do not hear of it. What they pace,
// the dial's spare attempt and the transport's h3 carriers, goes on as for an
// attempt that reports no progress. Nothing for a ctx of no such handshake.
func noteH1CarrierConnect(ctx context.Context, roundTrip time.Duration) {
	handshake, _ := ctx.Value(h1HandshakeContextKey{}).(*h1HandshakeContext)
	if handshake == nil {
		return
	}
	now := time.Now()
	handshake.stateLock.Lock()
	defer handshake.stateLock.Unlock()
	if handshake.connectTime.IsZero() {
		handshake.connectTime = now
		handshake.roundTrip = roundTrip
		handshake.moveDeadlineWithLock()
	}
}

// Notes the handshake's progress: the first answer for its target's name,
// its first tcp attempt's start, and its first connection, which measures the
// round trip. Each moves the deadline.
func (self *h1HandshakeContext) observe(event TunDialEvent) {
	now := time.Now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch event {
	case TunDialDnsAnswered:
		if !self.answerTime.IsZero() || !self.connectTime.IsZero() {
			return
		}
		self.answerTime = now
	case TunDialTcpStarted:
		if self.tcpStartTime.IsZero() {
			self.tcpStartTime = now
		}
		return
	case TunDialTcpConnected:
		if !self.connectTime.IsZero() {
			return
		}
		self.connectTime = now
		if !self.tcpStartTime.IsZero() {
			self.roundTrip = now.Sub(self.tcpStartTime)
		}
	default:
		return
	}
	self.moveDeadlineWithLock()
}

// Sets the deadline from the progress noted.
func (self *h1HandshakeContext) moveDeadlineWithLock() {
	if self.err == nil && !self.deadline.IsZero() {
		// the timer finds the later deadline when it fires
		self.deadline = self.timing.handshakeDeadline(self.startTime, self.timeout, self.answerTime, self.connectTime, self.roundTrip)
	}
}

// The round trip of the handshake's first connection, zero before it connected or
// for one whose start it did not see.
func (self *h1HandshakeContext) connectRoundTrip() time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.roundTrip
}

// The timer's end: the deadline, or a wait for the one a connection moved.
func (self *h1HandshakeContext) expire() {
	expired := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.err != nil {
			return false
		}
		if remaining := time.Until(self.deadline); 0 < remaining {
			self.timer.Reset(remaining)
			return false
		}
		return true
	}()
	if expired {
		self.end(context.DeadlineExceeded)
	}
}

// Ends the context with err, the first end only.
func (self *h1HandshakeContext) end(err error) {
	if err == nil {
		err = context.Canceled
	}
	ended := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.err != nil {
			return false
		}
		self.err = err
		if self.timer != nil {
			self.timer.Stop()
		}
		return true
	}()
	if ended {
		close(self.done)
	}
}

// Ends the handshake and releases what waits on its context.
func (self *h1HandshakeContext) close() {
	self.stopParent()
	self.end(context.Canceled)
}

func (self *h1HandshakeContext) Deadline() (time.Time, bool) {
	deadline := func() time.Time {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.deadline
	}()
	if parentDeadline, ok := self.parent.Deadline(); ok && (deadline.IsZero() || parentDeadline.Before(deadline)) {
		deadline = parentDeadline
	}
	return deadline, !deadline.IsZero()
}

func (self *h1HandshakeContext) Done() <-chan struct{} {
	return self.done
}

func (self *h1HandshakeContext) Err() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.err
}

func (self *h1HandshakeContext) Value(key any) any {
	return self.parent.Value(key)
}

// A view of ctx without its deadline, for a dial that would fix its socket's
// deadline from the deadline in force at its start (gorilla's): the
// handshake's own end closes the socket instead (dialH1WebSocket).
type h1HandshakeUndatedContext struct {
	context.Context
}

func (self h1HandshakeUndatedContext) Deadline() (time.Time, bool) {
	return time.Time{}, false
}

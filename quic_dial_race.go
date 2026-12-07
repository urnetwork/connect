package connect

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"
)

// quic_dial_race.go -- what the candidate races of a QUIC dial share
// (raceH3Dial, raceH3DialWithMemory, raceAltQuicDial, raceExtenderDnsPorts):
// how a race paces its candidates and, for a whodis race, when an attempt has
// stalled.
//
// A whodis race is a dns carrier's: the platform's h3dns and h3dnspump modes
// and the api's alt whodis dialer, 53 before 4053 on each family, and an
// extender's dns carrier, over its ports in its record's order (L2). A
// whodis handshake takes about 0.4 to 1 s: a ClientHello of about twenty dns
// queries, about sixteen paced dns responses, about ten more queries for the
// Finished, and a round trip and a half. The direct H3 rule, a 250 ms stagger
// at which a candidate the budget cannot admit ends every attempt out, ended
// nearly every whodis handshake of a phone whose budget held one claim, and
// the front waited out its idle timeout for each (lb_alt, 2026-11-21).
//
// So a whodis race never ends an attempt that is hearing from its peer. Its
// stagger is longer than a healthy handshake; at the stagger the next
// candidate launches beside the attempts out when the budget admits its
// claim, and otherwise waits for an attempt to fail or to stall. An attempt
// has stalled once it has heard nothing from its peer for the stall timeout:
// its socket delivered no packet since its launch or its last packet. That is
// the bound that keeps a blackholed 53 or v6 from holding the only claim to
// the request deadline, while a healthy handshake, which hears alt within a
// round trip of its ClientHello and then every few paced responses, keeps its
// whole budget. The platform's h3 gate holds a dial to the same rule against
// the other modes waiting for the gate (platform_h3_gate.go).
//
// A candidate that has stalled goes again behind the others, each time for
// twice as long, while the attempt's own handshake bound has not passed and no
// peer has refused an attempt: a path that was down, or lost the few datagrams
// that one attempt sent, says nothing of which candidate it passes. Once a peer
// has refused one the path is up, and a candidate that stalls is one it does not
// pass, so the race ends with the refusal rather than at that one's bound. Until
// 2026-12-03 the claim went one way, from each candidate to the next, so on a
// network that passes 53 alone a dial that heard nothing in its first two
// seconds was left with a blackholed 4053 for the rest of its bound, two
// minutes of a platform dial and the whole of an api request.
//
// The races run on one goroutine each; only the receive clock is read across
// goroutines.

// How a candidate race paces its candidates.
type quicDialRaceSchedule struct {
	// The delay after a launch before the next candidate launches beside the
	// attempts out. Non-positive launches the next at once.
	stagger time.Duration
	// A whodis race: a candidate the budget cannot admit never ends an attempt
	// that is hearing from its peer. Unset, it ends every attempt out and takes
	// the first claim freed, the direct H3 rule.
	whodis bool
	// For a whodis race, how long an attempt may hear nothing from its peer
	// before it gives up its claim to a candidate the budget refused.
	// Non-positive never ends an attempt for its silence: a refused candidate
	// waits for an attempt to end.
	stallTimeout time.Duration
	// For a whodis race, how long after its first launch a candidate that has
	// stalled goes again, behind the others: the handshake bound of one
	// attempt. Non-positive launches each candidate once.
	retryTimeout time.Duration
	// The QUIC hold the candidates' paths are checked against
	// (quic_unanswered_hold.go). A race that takes a claim per candidate fails a
	// candidate the hold refuses at once with errQuicHeld, so it takes no claim
	// and ends no attempt out for it; the dial still asks the hold itself. Nil,
	// as every default schedule is, refuses none.
	quicHold *quicRaceHold
}

// The QUIC hold a race checks its candidates against, whether their packets
// travel as dns, the dial's refusals, nil for none, and who asks, the zero
// asker for the api's alt dialers.
type quicRaceHold struct {
	hold     *quicUnansweredHold
	dns      bool
	refusals *quicDialRefusals
	asker    quicHoldAsker
}

// Whether the schedule's QUIC hold refuses the candidate now. It takes no
// probe.
func (self quicDialRaceSchedule) quicRefuses(udpAddr *net.UDPAddr) bool {
	return self.quicHold != nil &&
		self.quicHold.hold.refuses(newQuicPath(udpAddr, self.quicHold.dns), self.quicHold.asker, self.quicHold.refusals)
}

// The cause a race cancels a stalled attempt with, which its dial returns: a
// failure of the path, unlike the cancel of a race's loser.
var errQuicDialStalled = errors.New("quic dial attempt heard nothing from its peer")

// When one dial attempt's socket last delivered a packet from its peer, from
// the clock's start until the first. A race attempt's clock starts at its
// launch. A platform dial's, which its gate lease carries
// (platform_h3_gate.go), starts with the dial's first launch, so the name
// lookup before it is no silence, and again with each further candidate the
// dial launches, so the dial is silent only once its last candidate is. It is
// also the parent of the clocks of the attempts its race launches; a candidate
// that goes again does not start it again, so a dial that hears nothing is
// silent however often it tries. Safe for concurrent use: the socket's reader
// stores, the dial launches, and the race or the gate loads.
type quicDialReceiveClock struct {
	startTime time.Time
	// the last delivery or launch, as the time since startTime
	lastReceiveOffset atomic.Int64
	// a candidate was launched: the clock runs
	launched atomic.Bool
	// a packet was delivered
	heard atomic.Bool
	// moved by every delivery this clock records, and by its launch unless the
	// attempt is a retry; nil for none
	parent *quicDialReceiveClock
	retry  bool
	// tells the owner of a lease's clock that it runs; nil for none
	onLaunch func()
}

// The clock of a candidate's first attempt, running from now.
func newQuicDialReceiveClock(parent *quicDialReceiveClock) *quicDialReceiveClock {
	clock := &quicDialReceiveClock{startTime: time.Now(), parent: parent}
	clock.launched.Store(true)
	parent.launch()
	return clock
}

// The clock of a candidate that goes again, running from now.
func newQuicDialRetryClock(parent *quicDialReceiveClock) *quicDialReceiveClock {
	clock := &quicDialReceiveClock{startTime: time.Now(), parent: parent, retry: true}
	clock.launched.Store(true)
	return clock
}

// The clock of one gate lease, which runs from its dial's first launch.
// onLaunch runs on the launching goroutine and may take the owner's lock.
func newQuicDialLeaseClock(onLaunch func()) *quicDialReceiveClock {
	return &quicDialReceiveClock{startTime: time.Now(), onLaunch: onLaunch}
}

// The dial sent its first packets to one more candidate. Nil-safe, as a dial
// outside a race or a lease carries no clock.
func (self *quicDialReceiveClock) launch() {
	if self == nil {
		return
	}
	self.lastReceiveOffset.Store(int64(time.Since(self.startTime)))
	if !self.launched.Swap(true) && self.onLaunch != nil {
		self.onLaunch()
	}
	if !self.retry {
		self.parent.launch()
	}
}

// A packet arrived from the peer. Nil-safe, as launch.
func (self *quicDialReceiveClock) received() {
	if self == nil {
		return
	}
	self.lastReceiveOffset.Store(int64(time.Since(self.startTime)))
	self.heard.Store(true)
	self.parent.received()
}

// From when the attempt has heard nothing from its peer.
func (self *quicDialReceiveClock) silentSince() time.Time {
	return self.startTime.Add(time.Duration(self.lastReceiveOffset.Load()))
}

type quicDialReceiveClockContextKey struct{}

// The receive clock a dial context carries, nil for none.
func quicDialReceiveClockFromContext(ctx context.Context) *quicDialReceiveClock {
	clock, _ := ctx.Value(quicDialReceiveClockContextKey{}).(*quicDialReceiveClock)
	return clock
}

// The dial context carrying the clock, which the dial's packet conn reports
// to (quicDialReceiveClockPacketConn).
func withQuicDialReceiveClock(ctx context.Context, clock *quicDialReceiveClock) context.Context {
	return context.WithValue(ctx, quicDialReceiveClockContextKey{}, clock)
}

// The packet conn QUIC reads for one attempt, wrapped to report each packet
// it delivers to the receive clock its dial context carries (a whodis race's
// attempt, or a dns carrier's lease), or packetConn itself when the context
// carries none. Only the dns translations call it: QUIC reads a translation
// through ReadFrom either way, where wrapping a UDP socket would cost QUIC
// its batched and ECN reads.
func quicDialReceiveClockPacketConn(ctx context.Context, packetConn net.PacketConn) net.PacketConn {
	clock := quicDialReceiveClockFromContext(ctx)
	if clock == nil {
		return packetConn
	}
	return &quicDialReceiveClockConn{PacketConn: packetConn, clock: clock}
}

// Reports each packet QUIC reads from a dns translation to the receive
// clock. The buffer setters pass through, so QUIC sizes the socket under the
// translation as it does unwrapped.
type quicDialReceiveClockConn struct {
	net.PacketConn
	clock *quicDialReceiveClock
}

func (self *quicDialReceiveClockConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := self.PacketConn.ReadFrom(b)
	if err == nil {
		self.clock.received()
	}
	return n, addr, err
}

func (self *quicDialReceiveClockConn) SetReadBuffer(byteCount int) error {
	conn, ok := self.PacketConn.(interface{ SetReadBuffer(int) error })
	if !ok {
		return errors.New("the packet conn has no receive buffer to size")
	}
	return conn.SetReadBuffer(byteCount)
}

func (self *quicDialReceiveClockConn) SetWriteBuffer(byteCount int) error {
	conn, ok := self.PacketConn.(interface{ SetWriteBuffer(int) error })
	if !ok {
		return errors.New("the packet conn has no send buffer to size")
	}
	return conn.SetWriteBuffer(byteCount)
}

// The attempts one race has launched, in launch order. Owned by the race's
// goroutine.
type quicDialRaceAttempts struct {
	schedule  quicDialRaceSchedule
	startTime time.Time
	attempts  []*quicDialRaceAttempt
	// how often each candidate has stalled
	stallCounts map[string]int
	// a peer answered an attempt, which failed on its own
	refused bool
}

type quicDialRaceAttempt struct {
	candidate string
	cancel    context.CancelCauseFunc
	// a whodis race's; nil otherwise
	clock *quicDialReceiveClock
	// how long it may hear nothing
	stallTimeout time.Duration
	// the race has its result
	ended bool
	// canceled for its silence, its result still to come
	stalled bool
}

// The context of the candidate's next attempt, canceled with the race and
// carrying a whodis race's receive clock, under the dial's own when it has
// one, and the attempt's index.
func (self *quicDialRaceAttempts) launch(ctx context.Context, candidate string) (context.Context, int) {
	if len(self.attempts) == 0 {
		self.startTime = time.Now()
	}
	attemptCtx, cancel := context.WithCancelCause(ctx)
	attempt := &quicDialRaceAttempt{candidate: candidate, cancel: cancel, stallTimeout: self.schedule.stallTimeout}
	if self.schedule.whodis {
		dialClock := quicDialReceiveClockFromContext(ctx)
		if stallCount := self.stallCounts[candidate]; stallCount == 0 {
			attempt.clock = newQuicDialReceiveClock(dialClock)
		} else {
			attempt.clock = newQuicDialRetryClock(dialClock)
			for range stallCount {
				attempt.stallTimeout *= 2
			}
		}
		attemptCtx = withQuicDialReceiveClock(attemptCtx, attempt.clock)
	}
	self.attempts = append(self.attempts, attempt)
	return attemptCtx, len(self.attempts) - 1
}

// The race has the attempt's result, and err is how it failed.
func (self *quicDialRaceAttempts) ended(index int, err error) {
	attempt := self.attempts[index]
	attempt.ended = true
	if err != nil && !attempt.stalled && attempt.clock != nil && attempt.clock.heard.Load() {
		self.refused = true
	}
}

// Whether the ended attempt's candidate goes again, behind the others.
func (self *quicDialRaceAttempts) retries(index int) bool {
	attempt := self.attempts[index]
	return attempt.stalled && !self.dropped(attempt.candidate)
}

// Whether the candidate has stalled and goes no more: a peer has refused an
// attempt, or the race has gone on for an attempt's handshake bound.
func (self *quicDialRaceAttempts) dropped(candidate string) bool {
	return 0 < self.stallCounts[candidate] &&
		(self.refused || self.schedule.retryTimeout <= time.Since(self.startTime))
}

func (self *quicDialRaceAttempts) cancelAll() {
	for _, attempt := range self.attempts {
		attempt.cancel(nil)
	}
}

// Ends each attempt out that has heard nothing from its peer for its stall
// timeout, and returns when the next attempt out could stall, zero when none
// can.
func (self *quicDialRaceAttempts) cancelStalled(now time.Time) time.Time {
	var nextStallTime time.Time
	if !self.schedule.whodis || self.schedule.stallTimeout <= 0 {
		return nextStallTime
	}
	for _, attempt := range self.attempts {
		if attempt.ended || attempt.stalled {
			continue
		}
		stallTime := attempt.clock.silentSince().Add(attempt.stallTimeout)
		if !now.Before(stallTime) {
			attempt.stalled = true
			if self.stallCounts == nil {
				self.stallCounts = map[string]int{}
			}
			self.stallCounts[attempt.candidate] += 1
			attempt.cancel(errQuicDialStalled)
		} else if nextStallTime.IsZero() || stallTime.Before(nextStallTime) {
			nextStallTime = stallTime
		}
	}
	return nextStallTime
}

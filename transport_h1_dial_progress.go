package connect

// transport_h1_dial_progress.go -- what h1 does about connecting, which an
// Auto transport's h3 carriers wait on.
//
// Auto prefers h1. Its h3 carriers, direct H3 and a tier behind it each dns
// carrier, are for a network where h1 does not connect. They used to start
// ModeInitialDelay a tier into the transport and after a network change,
// whatever h1's dial was doing by then, and direct H3 started at once after a
// lost h1 connection while h1 waited out its re-dial spread. At a 1.5 s round
// trip h1's tcp had not even connected 2 s in, so every dial of a phone raced
// QUIC beside h1, and a carrier that won carried until h1 was back and then
// drained beside it for 30 to 60 s with half of the client's messages
// (cellular-1210 §2.5).
//
// The carriers wait on h1's own progress instead (waitH1DialProgress):
//   - while h1's name resolves: until it has, at most H1DialStallMaxTimeout
//     from the resolution's start. The carriers resolve their names through
//     the same resolver, so one that started meanwhile would only race h1
//     from the answer on;
//   - while h1's dial has no tcp connection: for H1TcpStallRoundTrips of the
//     round trip of h1's last tcp connection on this network, from the dial's
//     first tcp attempt;
//   - once its tcp connected, while tls and the upgrade run: for
//     H1HandshakeStallRoundTrips of that connection's own round trip, and not
//     at all when their two round trips cannot end before the dial's own
//     deadline: the strategy's HandshakeTimeout (5 s) from its start, or
//     H1DialRoundTrips of the round trip from the connect when later, at most
//     H1DialMaxTimeout from its start (http_upgrade_deadline.go), which only
//     a round trip of seconds misses: such a dial fails there;
//   - while h1 is between dials: for the tcp budget from when it is due to
//     dial, the transport's start, a network change, the end of a hold, the
//     end of a lost connection's longest re-dial spread (ReconnectJitter), or
//     the end of the wait after the platform refused its dial with a 429,
//     which is no failure (transport_retry_after.go);
//   - not at all once h1 has failed on this network, or after it lost a
//     connection whose path went silent, which an h1 that a filter froze
//     connects again as readily.
//
// Each budget is at least ModeInitialDelay, the head start a carrier had, and
// takes at most H1DialStallMaxTimeout from the round trip. A dns carrier still
// trails direct H3 by ModeInitialDelay a tier past the end of the wait, and the
// h3 gate orders the family's dials (platform_h3_gate.go). The wait ends at
// once when a better mode carries the transport.
//
// h1's resolution and tcp are what the strategy's dialer reports through the
// dial's request-local observer (tun_dial_observation.go): the resolution of
// the dial's target and each of its tcp attempts, so the connections of the
// resolver's own DoH report nothing. A dial that no instrumented dialer makes,
// such as one through a proxy, reports nothing, and the carriers wait the tcp
// budget from its start, as they waited ModeInitialDelay before. A
// replacement's prepared socket is connected when its dial starts.
//
// The progress is a MonitorValue: the h1 runner, the attempts of its dial and a
// network change write it, and each carrier reads it and waits on its change.

import (
	"context"
	"time"
)

// What h1 does about connecting at one instant. Comparable, for its
// MonitorValue.
type h1DialProgress struct {
	// counts h1's dials and the network changes, so that an attempt of an
	// earlier dial reports nothing
	generation uint64
	// h1 has a dial in flight, which began at dialTime
	dialing  bool
	dialTime time.Time
	// the round trip the dial was timed by (h1DialTiming), h1's last on this
	// network when it began
	dialRoundTrip time.Duration
	// the dial's first resolution of its target began at dnsStartTime, and
	// its first answer came at dnsAnswerTime; zero for none yet
	dnsStartTime  time.Time
	dnsAnswerTime time.Time
	// the dial's first tcp attempt began at tcpStartTime, and its first tcp
	// connection completed at tcpConnectTime, tcpRoundTrip after its attempt
	// began; zero for not yet, and a round trip of zero for one the dial did
	// not see begin
	tcpStartTime   time.Time
	tcpConnectTime time.Time
	tcpRoundTrip   time.Duration
	// while h1 does not dial: when it is due to
	dueTime time.Time
	// h1's last dial connected, and its connection has not ended
	connected bool
	// h1's last dial on this network failed, at failTime
	failed   bool
	failTime time.Time
	// the last connection h1 lost had gone silent, at silentLossTime
	silentLoss     bool
	silentLossTime time.Time
	// the round trip of h1's last tcp connection on this network, zero for
	// none yet
	roundTrip time.Duration
}

// Starts h1's progress at the transport's start, when h1 is due to dial.
func newH1DialProgress() *MonitorValue[h1DialProgress] {
	return NewMonitorValue(h1DialProgress{
		dueTime: time.Now(),
	})
}

// Updates h1's progress. A transport a fixture built without its constructor
// keeps none.
func (self *PlatformTransport) updateH1DialProgress(update func(progress h1DialProgress) h1DialProgress) {
	if self.h1Progress != nil {
		self.h1Progress.Update(update)
	}
}

// Notes that h1 begins a dial. Returns the dial's generation, which its
// attempts report with (h1DialObserver) and its end names (noteH1DialEnd),
// and the round trip of h1's last tcp connection on this network, which
// times the dial (h1DialTiming), zero for none.
func (self *PlatformTransport) noteH1DialStart() (uint64, time.Duration) {
	now := time.Now()
	var generation uint64
	var roundTrip time.Duration
	self.updateH1DialProgress(func(progress h1DialProgress) h1DialProgress {
		progress.generation += 1
		generation = progress.generation
		roundTrip = progress.roundTrip
		progress.dialing = true
		progress.dialTime = now
		progress.dialRoundTrip = progress.roundTrip
		progress.dnsStartTime = time.Time{}
		progress.dnsAnswerTime = time.Time{}
		progress.tcpStartTime = time.Time{}
		progress.tcpConnectTime = time.Time{}
		progress.tcpRoundTrip = 0
		progress.connected = false
		progress.silentLoss = false
		return progress
	})
	return generation, roundTrip
}

// The observer of the resolution and the tcp attempts of h1's dial of the
// generation, for the dial's context to carry (WithTunDialObserver). The first
// resolution and the first tcp attempt to begin and the first connection
// count, and an event of another dial says nothing. Never blocks, and is safe
// for the concurrent attempts of a race.
func (self *PlatformTransport) h1DialObserver(generation uint64) func(TunDialEvent) {
	return func(event TunDialEvent) {
		now := time.Now()
		self.updateH1DialProgress(func(progress h1DialProgress) h1DialProgress {
			if progress.generation != generation || !progress.dialing {
				return progress
			}
			switch event {
			case TunDialDnsStarted:
				if progress.dnsStartTime.IsZero() {
					progress.dnsStartTime = now
				}
			case TunDialDnsAnswered:
				if progress.dnsAnswerTime.IsZero() && progress.tcpConnectTime.IsZero() {
					progress.dnsAnswerTime = now
				}
			case TunDialTcpStarted:
				if progress.tcpStartTime.IsZero() {
					progress.tcpStartTime = now
				}
			case TunDialTcpConnected:
				if progress.tcpConnectTime.IsZero() {
					progress.tcpConnectTime = now
					if !progress.tcpStartTime.IsZero() {
						progress.tcpRoundTrip = now.Sub(progress.tcpStartTime)
					}
					if 0 < progress.tcpRoundTrip {
						progress.roundTrip = progress.tcpRoundTrip
					}
				}
			}
			return progress
		})
	}
}

// Notes the end of h1's dial of the generation, connected or not. A dial that
// failed on this network also sets the failure (setH1DialFailed).
func (self *PlatformTransport) noteH1DialEnd(generation uint64, connected bool) {
	now := time.Now()
	self.updateH1DialProgress(func(progress h1DialProgress) h1DialProgress {
		if progress.generation != generation || !progress.dialing {
			return progress
		}
		progress.dialing = false
		progress.connected = connected
		progress.dueTime = now
		return progress
	})
}

// Notes when h1, whose dial of the generation ended refused, is due to dial
// again: the end of its wait. The platform answered the dial, so the carriers
// wait on the next one. A network change since, which h1 dials at once after,
// or a later dial keeps its own.
func (self *PlatformTransport) noteH1DialDue(generation uint64, dueTime time.Time) {
	self.updateH1DialProgress(func(progress h1DialProgress) h1DialProgress {
		if progress.generation != generation || progress.dialing {
			return progress
		}
		progress.dueTime = dueTime
		return progress
	})
}

// Notes the end of an h1 connection whose peer had been silent for silence.
// lost is false for one a hold or a network change closed, after which h1 is
// due to dial again at once. One whose peer was heard until about its end died
// with the peer, on a path that works, as when a server restarts or drains: h1
// dials again at the latest at the end of its longest re-dial spread. One
// whose path went silent is no reason to wait for h1: an h1 that a filter
// froze connects again as readily. Call it before the election hears of the
// end, which wakes the lower modes.
func (self *PlatformTransport) noteH1ConnectionEnd(silence time.Duration, lost bool) {
	now := time.Now()
	self.updateH1DialProgress(func(progress h1DialProgress) h1DialProgress {
		progress.connected = false
		progress.dueTime = now
		switch {
		case !lost:
		// a write that a frozen path blocks fails after WriteTimeout, so a
		// peer heard within it was heard until about the end
		case silence < self.settings.WriteTimeout:
			progress.dueTime = now.Add(max(0, self.settings.ReconnectJitter))
		default:
			progress.silentLoss = true
			progress.silentLossTime = now
		}
		return progress
	})
}

// Starts h1's progress over for a network change: h1 is due to dial on the new
// path now, nothing it measured or met on the old one counts, and the attempts
// of a dial on the old path report nothing.
func (self *PlatformTransport) noteH1NetworkChange() {
	now := time.Now()
	self.updateH1DialProgress(func(progress h1DialProgress) h1DialProgress {
		progress.generation += 1
		progress.dialing = false
		progress.dueTime = now
		progress.failed = false
		progress.silentLoss = false
		progress.roundTrip = 0
		return progress
	})
}

// Notes whether h1's last dial on this network failed.
func (self *PlatformTransport) noteH1DialFailed(failed bool) {
	now := time.Now()
	self.updateH1DialProgress(func(progress h1DialProgress) h1DialProgress {
		if progress.failed == failed {
			return progress
		}
		progress.failed = failed
		if failed {
			progress.failTime = now
		}
		return progress
	})
}

// Whether the mode, a carrier of an Auto transport that ranks below h1, waits
// on h1's progress before it dials. A ModeInitialDelay of zero gives h1 no head
// start, and the carriers dial at once, as they did.
func (self *PlatformTransport) waitsForH1(mode TransportMode) bool {
	return self.targetMode == TransportModeAuto && isH3TransportMode(mode) &&
		self.isBetterMode(TransportModeH1, mode) && self.h1Progress != nil &&
		0 < self.settings.ModeInitialDelay
}

// How long the mode trails direct H3 once the wait for h1 ends: its tiers past
// the first below h1, ModeInitialDelay each.
func (self *PlatformTransport) h1WaitTierDelay(mode TransportMode) time.Duration {
	return max(0, self.modeInitialDelay(mode)-self.modeInitialDelay(TransportModeH1)-self.settings.ModeInitialDelay)
}

// One budget of h1's dial: roundTrips of roundTrip, at least ModeInitialDelay,
// and of the round trips at most H1DialStallMaxTimeout. ModeInitialDelay with
// no round trip.
func (self *PlatformTransport) h1DialStallTimeout(roundTrips int, roundTrip time.Duration) time.Duration {
	timeout := max(0, self.settings.ModeInitialDelay)
	if 0 < roundTrips && 0 < roundTrip {
		scaled := time.Duration(roundTrips) * roundTrip
		if 0 < self.settings.H1DialStallMaxTimeout {
			scaled = min(scaled, self.settings.H1DialStallMaxTimeout)
		}
		timeout = max(timeout, scaled)
	}
	return timeout
}

// The round trips of h1's tls and upgrade once its tcp connected: tls 1.3's
// one and the upgrade's.
const h1HandshakeRoundTrips = 2

// The fixed part of the deadline of one attempt of h1's dial, from its start:
// the strategy's handshake timeout, which a slow link's round trips extend
// (h1DialTiming). Zero for none.
func (self *PlatformTransport) h1DialTimeout() time.Duration {
	if self.clientStrategy == nil || self.clientStrategy.settings == nil {
		return 0
	}
	return max(0, self.clientStrategy.settings.HandshakeTimeout)
}

// The timing of an h1 dial whose path last measured roundTrip, zero for none
// (http_upgrade_deadline.go): its handshakes' round trips and their bound,
// and the pacing of its attempts (net_http_dial_spare.go), whose spare starts
// beside a stalled attempt by the budgets that start the carriers beside a
// stalled dial. Nil for a transport a fixture built without settings, whose
// dials keep the fixed handshake timeout and the strategy's race.
func (self *PlatformTransport) h1DialTiming(roundTrip time.Duration) *h1DialTiming {
	if self.settings == nil {
		return nil
	}
	return &h1DialTiming{
		roundTrip:           max(0, roundTrip),
		handshakeRoundTrips: self.settings.H1DialRoundTrips,
		tcpRoundTrips:       self.settings.H1TcpStallRoundTrips,
		maxTimeout:          self.settings.H1DialMaxTimeout,
		spareRoundTrips:     self.settings.H1HandshakeStallRoundTrips,
		spareMinTimeout:     self.settings.H1DialSpareMinTimeout,
		spareMaxTimeout:     self.settings.H1DialStallMaxTimeout,
	}
}

// The most h1's name resolution holds the carriers: H1DialStallMaxTimeout, and
// at least ModeInitialDelay.
func (self *PlatformTransport) h1ResolveStallTimeout() time.Duration {
	return max(0, self.settings.ModeInitialDelay, self.settings.H1DialStallMaxTimeout)
}

// When h1's progress stops holding a carrier back, for a wait that began at
// waitTime; false while h1 carries the transport or is about to.
func (self *PlatformTransport) h1StallTime(progress h1DialProgress, waitTime time.Time) (time.Time, bool) {
	switch {
	case progress.failed:
		return progress.failTime, true
	case progress.silentLoss:
		return progress.silentLossTime, true
	case progress.connected:
		return time.Time{}, false
	case progress.dialing && !progress.tcpConnectTime.IsZero():
		roundTrip := progress.tcpRoundTrip
		if roundTrip <= 0 {
			roundTrip = progress.roundTrip
		}
		// tls and the upgrade would end past the attempt's deadline, where
		// the dial fails (http_upgrade_deadline.go)
		if 0 < roundTrip {
			deadline := self.h1DialTiming(progress.dialRoundTrip).handshakeDeadline(progress.dialTime, self.h1DialTimeout(), progress.dnsAnswerTime, progress.tcpConnectTime, roundTrip)
			if !deadline.IsZero() && deadline.Before(progress.tcpConnectTime.Add(h1HandshakeRoundTrips*roundTrip)) {
				return progress.tcpConnectTime, true
			}
		}
		return progress.tcpConnectTime.Add(self.h1DialStallTimeout(self.settings.H1HandshakeStallRoundTrips, roundTrip)), true
	case progress.dialing && !progress.tcpStartTime.IsZero():
		return progress.tcpStartTime.Add(self.h1DialStallTimeout(self.settings.H1TcpStallRoundTrips, progress.roundTrip)), true
	case progress.dialing && !progress.dnsStartTime.IsZero():
		return progress.dnsStartTime.Add(self.h1ResolveStallTimeout()), true
	case progress.dialing:
		// a dial that reports no progress
		return progress.dialTime.Add(self.h1DialStallTimeout(self.settings.H1TcpStallRoundTrips, progress.roundTrip)), true
	default:
		dueTime := progress.dueTime
		if dueTime.Before(waitTime) {
			dueTime = waitTime
		}
		return dueTime.Add(self.h1DialStallTimeout(self.settings.H1TcpStallRoundTrips, progress.roundTrip)), true
	}
}

// Parks an Auto transport's h3 carrier while h1 makes progress, and a dns
// carrier for its tier past that (see the file header). The runners call it
// only when they were standing down: a carrier that was itself carrying
// traffic re-dials at once. Returns false when ctx ends, and true when the
// wait is over or a better mode carries the transport (the caller re-checks
// stand down).
func (self *PlatformTransport) waitH1DialProgress(ctx context.Context, mode TransportMode) bool {
	if !self.waitsForH1(mode) {
		return true
	}
	waitTime := time.Now()
	tierDelay := self.h1WaitTierDelay(mode)
	for {
		progress, progressNotify := self.h1Progress.Get()
		standDown, modeNotify := self.standDown(mode)
		if standDown {
			return true
		}
		var stall <-chan time.Time
		if stallTime, ok := self.h1StallTime(progress, waitTime); ok {
			remaining := time.Until(stallTime.Add(tierDelay))
			if remaining <= 0 {
				return true
			}
			stall = time.After(remaining)
		}
		select {
		case <-ctx.Done():
			return false
		case <-progressNotify:
		case <-modeNotify:
		case <-stall:
		}
	}
}

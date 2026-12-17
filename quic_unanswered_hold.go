package connect

// quic_unanswered_hold.go -- QUIC carriers held off a path whose handshakes go
// unanswered on the current network.
//
// A network may drop QUIC to the platform's ingress: every handshake sent
// there goes unanswered. The platform transports' h3, h3dns and h3dnspump
// carriers and the api's alt h3 and alt whodis dialers used to keep starting
// carriers on such a network, and each attempt held its socket, its QUIC state
// and its claim on the carrier budget for up to its handshake bound. That is
// the budget the tcp and extender carriers dial with: in a field log of
// 2026-11-28, 130 of 136 handshakes went unanswered while extender carriers
// were refused for a full budget.
//
// A path is an address family, a destination port and whether the packets
// travel plain or as dns, since a network can filter each on its own. A
// handshake is unanswered when it sent packets, waited out at least one probe
// timeout and heard nothing; it is answered when anything arrived. An attempt
// whose sends the routing refused (no route) or that ended before its first
// probe timeout says nothing: right after a network change a path is often not
// routable for a moment, and that is no verdict on QUIC.
//
// After `ClientStrategySettings.QuicUnansweredHandshakeCount` unanswered
// handshakes of a path in a row, with none answered between them, the path is
// held: while another carrier carries, no carrier starts on it, until one probe
// is let through after `QuicUnansweredProbeTimeout`. An unanswered probe
// doubles the wait, up to `QuicUnansweredProbeMaxTimeout`. An answer, from a
// probe or from any attempt that started before the hold, ends the hold, and a
// network change forgets every path.
//
// A held path is refused only while another carrier carries, by the rule of the
// h3 path hold (transport_h3_path_hold.go), from the carriers the strategy's
// transports report there: a connection that has been up for
// CarrierProvenTimeout, or that ended with its peer still heard within
// CarrierRecentTimeout, of another mode that the asking transport ranks at
// least as high as the held path's mode, on the transport's pinned family. A
// mode the transport ranks lower carries it only until the better one works,
// so it holds nothing: on a network that passes only dns, direct H3 goes on
// trying while the dns carrier carries, and takes over the day udp 443 opens.
// The api's alt dialers rank their h3 as H3 and their whodis as H3Dns, by the
// default ranking, on any family. While nothing else carries, carriers start
// on a held path as they did before the hold, so on a network where QUIC,
// plain or as dns, is all that gives any service, the hold takes none of it
// away. The hold itself is still counted, so it applies once another carrier
// carries, and the end of what carries wakes every wait on the hold at once.
// A transport set to one mode, which the network cannot hold
// (h3PathHoldApplies), is never refused.
//
// The hold is a client strategy's, shared by every carrier dialed with it: the
// window transports and the provider's standby share the device's strategy,
// and each pinned transport has its own egress strategy. A dial an extender
// relays, and an extender's own carriers, are not this network's path to the
// ingress, so they neither count nor are held.
//
// Safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// What a dial returns when every candidate's path is held: nothing was dialed.
// A mode runner waits for the hold to change instead of counting a failure.
var errQuicHeld = errors.New("quic handshakes go unanswered on this network; held until the next probe")

// The kind of path one QUIC dial to the platform's ingress takes.
type quicPath struct {
	ipFamily int
	port     int
	// the packets travel as dns (h3dns, h3dnspump, alt whodis)
	dns bool
}

// The path of a dial to udpAddr.
func newQuicPath(udpAddr *net.UDPAddr, dns bool) quicPath {
	return quicPath{
		ipFamily: udpAddrFamily(udpAddr),
		port:     udpAddr.Port,
		dns:      dns,
	}
}

// The path as the log names it, e.g. "ipv4 udp/443 quic".
func (self quicPath) String() string {
	kind := "quic"
	if self.dns {
		kind = "dns"
	}
	return fmt.Sprintf("ipv%d udp/%d %s", self.ipFamily, self.port, kind)
}

// What one handshake attempt says about its path.
type quicHandshakeOutcome int

const (
	// nothing: no packet left, the routing refused the sends, or the attempt
	// ended before its first probe timeout
	quicHandshakeInconclusive quicHandshakeOutcome = iota
	// a packet arrived from the peer
	quicHandshakeAnswered
	// packets left, at least one probe timeout passed, and nothing arrived
	quicHandshakeUnanswered
)

// The outcome the attempt's packet counts show. A nil attempt, one without
// packet stats, is inconclusive.
func (self *h3QuicHandshakeAttempt) outcome() quicHandshakeOutcome {
	if self == nil {
		return quicHandshakeInconclusive
	}
	if 0 < self.received.Load() {
		return quicHandshakeAnswered
	}
	if 0 < self.sent.Load() && 0 < self.pto.Load() {
		return quicHandshakeUnanswered
	}
	return quicHandshakeInconclusive
}

// One path's state on the current network.
type quicPathState struct {
	// unanswered handshakes in a row, while not held
	unansweredCount int
	held            bool
	// the hold in force, which an unanswered probe doubles
	hold time.Duration
	// when the next probe may start
	probeTime time.Time
	// a probe is out: no other attempt starts on the path until it reports
	probing bool
}

// Who asks the hold about a path, which decides the carriers that let the hold
// refuse it (h3PathHold.carrierState). The zero value counts none, so it is
// never refused: a transport set to one mode, which the network cannot hold
// (h3PathHoldApplies).
type quicHoldAsker struct {
	// whether the carrier of a key lets the hold refuse the asker's paths
	counts func(carrierKey h3PathHoldKey) bool
}

// The asker of a path of `mode`: a carrier counts while it is of another mode
// that `rank` places at least as high, on `ipFamily`, or on any family with
// `anyFamily`.
func newQuicHoldAsker(mode TransportMode, ipFamily int, anyFamily bool, rank func(mode TransportMode) int) quicHoldAsker {
	return quicHoldAsker{
		counts: func(carrierKey h3PathHoldKey) bool {
			return carrierKey.mode != mode &&
				(anyFamily || carrierKey.ipFamily == ipFamily) &&
				rank(carrierKey.mode) <= rank(mode)
		},
	}
}

// The asker of the api's alt dialers: alt h3 ranks as H3 and alt whodis as
// H3Dns, by the default ranking, on any family.
func quicAltHoldAsker(whodis bool) quicHoldAsker {
	mode := TransportModeH3
	if whodis {
		mode = TransportModeH3Dns
	}
	return newQuicHoldAsker(mode, 0, true, modePreference)
}

// The paths of one client strategy and what their handshakes showed on the
// current network (see the file header).
type quicUnansweredHold struct {
	// the strategy's: QuicUnansweredHandshakeCount, QuicUnansweredProbeTimeout
	// and QuicUnansweredProbeMaxTimeout
	settings *ClientStrategySettings
	log      Logger
	// time.Now outside tests
	now func() time.Time
	// the carriers the strategy's transports report (its h3 path hold): a held
	// path is refused only while another of them carries. Nil carries nothing,
	// so nothing is refused.
	carriers *h3PathHold

	stateLock sync.Mutex
	// advances on every network change, so an attempt that started on an
	// earlier network reports nothing
	networkGeneration uint64
	paths             map[quicPath]*quicPathState
	// notified inside the locked scope of every change of a held path
	// (notifyChangedWithLock), but a network change's, which kicks the waiters
	// instead (networkChanged)
	monitor *Monitor
	// counts those changes and the network changes, so a dial's refusals can
	// tell that one came after them (quicDialRefusals)
	changeGeneration uint64
}

// A hold with no path held, which reads its strategy's settings and refuses a
// held path only while another of `carriers` carries.
func newQuicUnansweredHold(settings *ClientStrategySettings, log Logger, carriers *h3PathHold) *quicUnansweredHold {
	return &quicUnansweredHold{
		settings: settings,
		log:      log,
		now:      time.Now,
		carriers: carriers,
		paths:    map[quicPath]*quicPathState{},
		monitor:  NewMonitor(),
	}
}

// Notifies the waiters of a change of a held path.
func (self *quicUnansweredHold) notifyChangedWithLock() {
	self.changeGeneration += 1
	self.monitor.NotifyAll()
}

// Whether another carrier carries for the asker at now, so that a held path
// may be refused to it; when that may change by time alone, zero for not by
// time; and a channel that closes when it changes otherwise, nil for never.
// Called without the hold's lock: the carriers are their own state.
func (self *quicUnansweredHold) carrying(asker quicHoldAsker, now time.Time) (carrying bool, changeTime time.Time, changed chan struct{}) {
	if asker.counts == nil || self.carriers == nil {
		return false, time.Time{}, nil
	}
	return self.carriers.carrierState(asker.counts, now)
}

// What a wait on the hold waits for, read with the hold's state.
type quicHoldWaitState struct {
	// until the soonest of the paths lets a probe through, zero when a probe
	// that is out has to report first
	untilProbe time.Duration
	// until whether another carrier carries may change by time alone, zero
	// for not by time
	untilCarriers time.Duration
	// close on the hold's next change, and on the carriers' next change; nil
	// for none
	changed         chan struct{}
	carriersChanged chan struct{}
}

// The wait for either of two waits, `self` read before `later`: the sooner of
// each timer, and the channels of the earlier read, which close on any change
// after it.
func (self quicHoldWaitState) join(later quicHoldWaitState) quicHoldWaitState {
	sooner := func(a time.Duration, b time.Duration) time.Duration {
		if a <= 0 {
			return b
		}
		if b <= 0 {
			return a
		}
		return min(a, b)
	}
	joined := quicHoldWaitState{
		untilProbe:      sooner(self.untilProbe, later.untilProbe),
		untilCarriers:   sooner(self.untilCarriers, later.untilCarriers),
		changed:         self.changed,
		carriersChanged: self.carriersChanged,
	}
	if joined.changed == nil {
		joined.changed = later.changed
	}
	if joined.carriersChanged == nil {
		joined.carriersChanged = later.carriersChanged
	}
	return joined
}

// One attempt the hold admitted, which reports its outcome once.
type quicHoldTicket struct {
	hold       *quicUnansweredHold
	path       quicPath
	generation uint64
	// the attempt is its held path's probe
	probe    bool
	reported atomic.Bool
}

// The refusals of one dial's candidates, for the dial's wait afterwards: the
// hold's change generation at the first refusal, and the soonest probe of a
// refused path that waits for one (zero when each has its probe out, whose
// report is a change). Safe for concurrent use: a race's attempts record from
// their own goroutines.
type quicDialRefusals struct {
	stateLock        sync.Mutex
	refused          bool
	changeGeneration uint64
	probeTime        time.Time
}

// Records a refusal of the path in `state`. Called with the hold's lock, the
// refusals' lock nested inside it.
func (self *quicDialRefusals) recordWithLock(hold *quicUnansweredHold, state *quicPathState) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.refused {
		self.refused = true
		self.changeGeneration = hold.changeGeneration
	}
	if !state.probing && (self.probeTime.IsZero() || state.probeTime.Before(self.probeTime)) {
		self.probeTime = state.probeTime
	}
}

type quicDialRefusalsContextKey struct{}

// The refusals a dial context records its candidates' refusals in, nil for
// none.
func quicDialRefusalsFromContext(ctx context.Context) *quicDialRefusals {
	refusals, _ := ctx.Value(quicDialRefusalsContextKey{}).(*quicDialRefusals)
	return refusals
}

// Whether an attempt of the asker on `path` may start now, and its ticket,
// which must report the attempt's outcome. A held path refuses the attempt
// only while another carrier carries for the asker, and then admits one probe
// once its wait is over; while nothing else carries, the attempt starts as one
// on a path that is not held. A refusal is recorded in `refusals`, which may be
// nil. A nil hold admits every attempt, with a nil ticket.
func (self *quicUnansweredHold) admit(path quicPath, asker quicHoldAsker, refusals *quicDialRefusals) (*quicHoldTicket, bool) {
	if self == nil {
		return nil, true
	}
	carrying, _, _ := self.carrying(asker, self.now())
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	probe := false
	if state := self.paths[path]; state != nil && state.held && carrying {
		if !self.probeDueWithLock(state) {
			refusals.recordWithLock(self, state)
			return nil, false
		}
		state.probing = true
		probe = true
	}
	return &quicHoldTicket{
		hold:       self,
		path:       path,
		generation: self.networkGeneration,
		probe:      probe,
	}, true
}

// Whether any path is held, so a dial on a network with none held need not
// name its paths.
func (self *quicUnansweredHold) holding() bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, state := range self.paths {
		if state.held {
			return true
		}
	}
	return false
}

// Whether an attempt of the asker on `path` would be refused now, recorded in
// `refusals`, which may be nil. It takes no probe.
func (self *quicUnansweredHold) refuses(path quicPath, asker quicHoldAsker, refusals *quicDialRefusals) bool {
	if self == nil {
		return false
	}
	if carrying, _, _ := self.carrying(asker, self.now()); !carrying {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	state := self.paths[path]
	if state == nil || !state.held || self.probeDueWithLock(state) {
		return false
	}
	refusals.recordWithLock(self, state)
	return true
}

// Whether a held path's probe may start now: its wait is over and no probe is
// out.
func (self *quicUnansweredHold) probeDueWithLock(state *quicPathState) bool {
	return !state.probing && !self.now().Before(state.probeTime)
}

// The wait on the carriers that goes with a read of them at now, whose change
// time, when it has one, is after now (carrierState).
func (self *quicUnansweredHold) carriersWait(changeTime time.Time, changed chan struct{}, now time.Time) quicHoldWaitState {
	wait := quicHoldWaitState{carriersChanged: changed}
	if !changeTime.IsZero() {
		wait.untilCarriers = changeTime.Sub(now)
	}
	return wait
}

// Whether an attempt of the asker on one of `paths` would be admitted now, and
// while none would, what to wait for: the soonest of them letting a probe
// through, a change of the hold, and the carriers changing so that nothing
// else carries any more. While nothing else carries, every path is admissible.
// No paths are always admissible, and have nothing to wait for.
func (self *quicUnansweredHold) waitState(paths []quicPath, asker quicHoldAsker) (admissible bool, wait quicHoldWaitState) {
	if self == nil || len(paths) == 0 {
		return true, quicHoldWaitState{}
	}
	now := self.now()
	carrying, carriersChangeTime, carriersChanged := self.carrying(asker, now)
	if !carrying {
		return true, quicHoldWaitState{}
	}
	wait = self.carriersWait(carriersChangeTime, carriersChanged, now)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	wait.changed = self.monitor.NotifyChannel()
	for _, path := range paths {
		state := self.paths[path]
		if state == nil || !state.held || self.probeDueWithLock(state) {
			return true, quicHoldWaitState{}
		}
		if !state.probing {
			if until := state.probeTime.Sub(now); wait.untilProbe <= 0 || until < wait.untilProbe {
				wait.untilProbe = until
			}
		}
	}
	return false, wait
}

// Whether no carrier of the asker can start on any of `paths` and none is out:
// another carrier carries for the asker, and each path is held, with no probe
// out and none due; with what to wait for before it may change: a change of
// the hold, and the carriers changing, by time or otherwise. No paths are
// never idle, and have nothing to wait for.
func (self *quicUnansweredHold) idleState(paths []quicPath, asker quicHoldAsker) (idle bool, wait quicHoldWaitState) {
	if self == nil || len(paths) == 0 {
		return false, quicHoldWaitState{}
	}
	now := self.now()
	carrying, carriersChangeTime, carriersChanged := self.carrying(asker, now)
	wait = self.carriersWait(carriersChangeTime, carriersChanged, now)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	wait.changed = self.monitor.NotifyChannel()
	if !carrying {
		return false, wait
	}
	for _, path := range paths {
		state := self.paths[path]
		if state == nil || !state.held || state.probing || self.probeDueWithLock(state) {
			return false, wait
		}
	}
	return true, wait
}

// For a dial of the asker whose every candidate the hold refused: whether to
// dial again at once, because the hold changed since the first refusal, a
// refused path's probe is due or nothing else carries any more, and otherwise
// what to wait for: a refused path's probe (none while the probes that are out
// have to report first), a change of the hold, and the carriers changing.
func (self *quicUnansweredHold) refusalWaitState(refusals *quicDialRefusals, asker quicHoldAsker) (now bool, wait quicHoldWaitState) {
	if self == nil || refusals == nil {
		return true, quicHoldWaitState{}
	}
	nowTime := self.now()
	carrying, carriersChangeTime, carriersChanged := self.carrying(asker, nowTime)
	if !carrying {
		return true, quicHoldWaitState{}
	}
	wait = self.carriersWait(carriersChangeTime, carriersChanged, nowTime)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	wait.changed = self.monitor.NotifyChannel()
	refusals.stateLock.Lock()
	defer refusals.stateLock.Unlock()
	if !refusals.refused || refusals.changeGeneration != self.changeGeneration {
		return true, quicHoldWaitState{}
	}
	if refusals.probeTime.IsZero() {
		return false, wait
	}
	wait.untilProbe = refusals.probeTime.Sub(nowTime)
	if wait.untilProbe <= 0 {
		return true, quicHoldWaitState{}
	}
	return false, wait
}

// Reports the attempt's outcome. Only the first report of a ticket counts.
func (self *quicHoldTicket) report(outcome quicHandshakeOutcome) {
	if self == nil || !self.reported.CompareAndSwap(false, true) {
		return
	}
	self.hold.report(self, outcome)
}

func (self *quicUnansweredHold) report(ticket *quicHoldTicket, outcome quicHandshakeOutcome) {
	// one line per transition, never per attempt
	logLine := ""
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if ticket.generation != self.networkGeneration {
			// the attempt started on a network that has changed since
			return
		}
		state := self.paths[ticket.path]
		switch outcome {
		case quicHandshakeAnswered:
			if state == nil {
				return
			}
			delete(self.paths, ticket.path)
			if state.held {
				self.notifyChangedWithLock()
				logLine = fmt.Sprintf("[quic]%s answered: carriers start on it again", ticket.path)
			}
		case quicHandshakeUnanswered:
			if state == nil {
				state = &quicPathState{}
				self.paths[ticket.path] = state
			}
			if state.held {
				if !ticket.probe {
					// an attempt that started before the hold adds nothing
					return
				}
				state.probing = false
				state.hold = doubleQuicHold(state.hold, self.settings.QuicUnansweredProbeMaxTimeout)
				state.probeTime = self.now().Add(state.hold)
				self.notifyChangedWithLock()
				logLine = fmt.Sprintf("[quic]%s probe unanswered: next probe in %s", ticket.path, state.hold)
				return
			}
			state.unansweredCount += 1
			unansweredMax := self.settings.QuicUnansweredHandshakeCount
			if unansweredMax <= 0 || state.unansweredCount < unansweredMax {
				return
			}
			state.held = true
			state.unansweredCount = 0
			state.hold = max(0, self.settings.QuicUnansweredProbeTimeout)
			state.probeTime = self.now().Add(state.hold)
			self.notifyChangedWithLock()
			logLine = fmt.Sprintf(
				"[quic]%s held after %d unanswered handshakes on this network: while another carrier carries, no carrier starts on it until a probe in %s, an answer or a network change",
				ticket.path, unansweredMax, state.hold,
			)
		default:
			if state != nil && state.held && ticket.probe && state.probing {
				// the probe said nothing: the next attempt probes
				state.probing = false
				self.notifyChangedWithLock()
			}
		}
	}()
	if logLine != "" {
		self.log.Infof("%s\n", logLine)
	}
}

// The hold after an unanswered probe: twice `hold`, up to `maxHold`. A cap at
// or below the hold keeps the hold.
func doubleQuicHold(hold time.Duration, maxHold time.Duration) time.Duration {
	if hold <= 0 || maxHold <= hold {
		return hold
	}
	// compare against half the cap, since doubling could overflow
	if maxHold/2 < hold {
		return maxHold
	}
	return 2 * hold
}

// A network change: every path is tried again from the start.
//
// The waiters are not notified. Each waits in a platform transport's mode
// runner, and the same network change kicks every transport after its
// strategy has run this (AddNetworkChangeListener calls in registration
// order), which wakes the runner on the kick's path, the reconnect fast path.
// Woken here, a runner could start a dial that the kick then cancels as one
// begun on the old path. The change generation still moves, so a dial refused
// before the change does not wait on its refusals.
func (self *quicUnansweredHold) networkChanged() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networkGeneration += 1
	self.changeGeneration += 1
	clear(self.paths)
}

// Whether err should take the place of `firstErr` as a race's error: the
// first error, except that a candidate the hold refused gives way to one that
// was dialed, so a race returns errQuicHeld only when nothing was dialed.
func quicRaceErrorReplaces(firstErr error, err error) bool {
	return firstErr == nil || (errors.Is(firstErr, errQuicHeld) && !errors.Is(err, errQuicHeld))
}

// --- a platform transport's h3 carriers --------------------------------------

// Whether the mode's carrier sends QUIC as dns (h3dns, h3dnspump).
func isH3DnsTransportMode(mode TransportMode) bool {
	return mode == TransportModeH3Dns || mode == TransportModeH3DnsPump
}

// Whether the transport's h3 carriers go through an extender, which resolves
// the destination and sends from its own egress (openH3PacketConn): not this
// network's path to the ingress.
func (self *PlatformTransport) h3Relayed() bool {
	return self.settings.H3PacketConnFactory == nil && self.clientStrategy != nil &&
		self.clientStrategy.H3ExtenderConfig() != nil
}

// How the transport asks the strategy's QUIC hold about a path of the mode: a
// carrier of another mode that the transport ranks at least as high, on the
// transport's pinned family, lets the hold refuse the path. A transport the
// network cannot hold, one set to a single mode, asks as the zero asker.
func (self *PlatformTransport) quicHoldAsker(mode TransportMode) quicHoldAsker {
	if !self.h3PathHoldApplies(mode) {
		return quicHoldAsker{}
	}
	return newQuicHoldAsker(mode, self.ipFamily, false, self.modePreference)
}

// Asks the strategy's QUIC hold whether an attempt of the mode to udpAddr may
// start, recording a refusal in the dial's refusals (quicDialRefusalsFromContext).
// A relayed dial is always admitted, with no ticket.
func (self *PlatformTransport) quicHoldAdmit(ctx context.Context, ptMode TransportMode, udpAddr *net.UDPAddr) (*quicHoldTicket, bool) {
	if self.h3Relayed() {
		return nil, true
	}
	return self.clientStrategy.quicHold().admit(
		newQuicPath(udpAddr, isH3DnsTransportMode(ptMode)),
		self.quicHoldAsker(ptMode),
		quicDialRefusalsFromContext(ctx),
	)
}

// The QUIC hold a race of the mode checks its candidates against before it
// takes their claims, recording refusals in `refusals`; nil when the hold does
// not apply.
func (self *PlatformTransport) quicRaceHold(ptMode TransportMode, refusals *quicDialRefusals) *quicRaceHold {
	hold := self.clientStrategy.quicHold()
	if hold == nil || self.h3Relayed() {
		return nil
	}
	return &quicRaceHold{
		hold:     hold,
		dns:      isH3DnsTransportMode(ptMode),
		refusals: refusals,
		asker:    self.quicHoldAsker(ptMode),
	}
}

// The paths one dial of the mode may start carriers on: the pinned family, or
// each family the control policy leaves a family-agnostic dial and this device
// has a path of, on each port the mode's carrier sends to
// (h3CarrierDestination). None for a relayed dial, or when the destination
// cannot be named; such a dial is left to the hold's answer per attempt.
func (self *PlatformTransport) quicDialPaths(ptMode TransportMode, serverName string) []quicPath {
	if self.h3Relayed() {
		return nil
	}
	host, ports, err := self.h3CarrierDestination(ptMode, serverName)
	if err != nil || len(ports) == 0 {
		return nil
	}
	ipFamilies := []int{}
	if self.pinned() {
		ipFamilies = append(ipFamilies, self.ipFamily)
	} else {
		network, err := controlDialNetwork("udp", net.JoinHostPort(host, strconv.Itoa(ports[0])))
		if err != nil {
			return nil
		}
		for _, ipFamily := range []int{4, 6} {
			if (network == "udp4" && ipFamily != 4) || (network == "udp6" && ipFamily != 6) {
				continue
			}
			if pinnedFamilySupported(ipFamily) {
				ipFamilies = append(ipFamilies, ipFamily)
			}
		}
	}
	dns := isH3DnsTransportMode(ptMode)
	paths := []quicPath{}
	for _, ipFamily := range ipFamilies {
		for _, port := range ports {
			paths = append(paths, quicPath{ipFamily: ipFamily, port: port, dns: dns})
		}
	}
	return paths
}

// The paths of one dial of a mode, and how the transport asks the hold about
// them.
type quicModePaths struct {
	asker quicHoldAsker
	paths []quicPath
}

// Waits while the strategy's QUIC hold would refuse every path of one dial of
// the mode: until one would be admitted, which an answer, a probe coming due,
// nothing else carrying any more or a network change brings. With `refusals`,
// the dial's every candidate was just refused, and it waits once, from the
// refusals' record, for a refused path's probe, any change of the hold since
// the first refusal or a change of the carriers, since its candidates may lie
// outside the mode's paths. The wait for a probe is a pre-dial wait
// (pacingAfter). Returns as waitQuicHoldState does.
func (self *PlatformTransport) waitQuicHold(
	ctx context.Context,
	ptMode TransportMode,
	serverName string,
	refusals *quicDialRefusals,
	kickGeneration uint64,
) dialWait {
	hold := self.clientStrategy.quicHold()
	refused := refusals != nil
	if hold == nil || (!refused && !hold.holding()) {
		// a hold that forms from here on refuses the dial's attempts itself
		return dialWaitElapsed
	}
	asker := self.quicHoldAsker(ptMode)
	if refused {
		return self.waitQuicHoldState(ctx, func() (bool, quicHoldWaitState) {
			return hold.refusalWaitState(refusals, asker)
		}, true, kickGeneration)
	}
	paths := self.quicDialPaths(ptMode, serverName)
	return self.waitQuicHoldState(ctx, func() (bool, quicHoldWaitState) {
		return hold.waitState(paths, asker)
	}, false, kickGeneration)
}

// The paths of one dial of each mode of an h3 mode group that has any.
func (self *PlatformTransport) quicGroupPaths(modes []TransportMode) []quicModePaths {
	serverName, _ := connectHost(self.platformUrl)
	modePaths := []quicModePaths{}
	for _, mode := range modes {
		if paths := self.quicDialPaths(mode, serverName); 0 < len(paths) {
			modePaths = append(modePaths, quicModePaths{asker: self.quicHoldAsker(mode), paths: paths})
		}
	}
	return modePaths
}

// For an Auto h3 mode group about to take its optional lease: waits while the
// strategy's QUIC hold refuses every path of every mode, as waitQuicHold waits
// for one mode, so the lease stays with the budget, which the tcp and extender
// carriers dial with, until one of the group's carriers may start.
func (self *PlatformTransport) waitQuicHoldModes(ctx context.Context, modes []TransportMode) dialWait {
	hold := self.clientStrategy.quicHold()
	if hold == nil || !hold.holding() {
		return dialWaitElapsed
	}
	modePaths := self.quicGroupPaths(modes)
	return self.waitQuicHoldState(ctx, func() (bool, quicHoldWaitState) {
		wait := quicHoldWaitState{}
		for _, mode := range modePaths {
			admissible, modeWait := hold.waitState(mode.paths, mode.asker)
			if admissible {
				return true, quicHoldWaitState{}
			}
			wait = wait.join(modeWait)
		}
		return len(modePaths) == 0, wait
	}, false, self.kickGeneration.Load())
}

// For an Auto h3 mode group that holds its optional lease: a channel that
// closes once the strategy's QUIC hold leaves the group idle, every path of
// every mode held with no probe out and none due while another carrier
// carries, when the group stops as for a hold and yields its lease. A probe
// out keeps the lease until it reports, which is a change. It is watched from
// a goroutine that ends with ctx. Nil when the hold does not apply.
func (self *PlatformTransport) quicHeldModes(ctx context.Context, modes []TransportMode) <-chan struct{} {
	hold := self.clientStrategy.quicHold()
	if hold == nil {
		return nil
	}
	modePaths := self.quicGroupPaths(modes)
	if len(modePaths) == 0 {
		return nil
	}
	held := make(chan struct{})
	go HandleError(func() {
		for {
			idle := true
			wait := quicHoldWaitState{}
			for _, mode := range modePaths {
				modeIdle, modeWait := hold.idleState(mode.paths, mode.asker)
				idle = idle && modeIdle
				wait = wait.join(modeWait)
			}
			if idle {
				close(held)
				return
			}
			var carriers <-chan time.Time
			if 0 < wait.untilCarriers {
				carriers = time.After(wait.untilCarriers)
			}
			select {
			case <-ctx.Done():
				return
			case <-wait.changed:
			case <-wait.carriersChanged:
			case <-carriers:
			}
		}
	})
	return held
}

// Waits until `state` says to dial, reading it again after each change of the
// hold or of the carriers, each probe coming due and each time the carriers
// may change by time alone; or, with `once`, dials after the first of them.
// The wait for a probe is a pre-dial wait (pacingAfter). Returns
// dialWaitElapsed to dial, dialWaitKicked after a network change kick past
// `kickGeneration`, dialWaitHeld when the transport is held and
// dialWaitClosed when ctx ends.
func (self *PlatformTransport) waitQuicHoldState(
	ctx context.Context,
	state func() (dial bool, wait quicHoldWaitState),
	once bool,
	kickGeneration uint64,
) dialWait {
	for {
		dial, wait := state()
		if dial {
			return dialWaitElapsed
		}
		var probe <-chan time.Time
		if 0 < wait.untilProbe {
			probe = self.pacingAfter(wait.untilProbe)
		}
		var carriers <-chan time.Time
		if 0 < wait.untilCarriers {
			carriers = time.After(wait.untilCarriers)
		}
		kick := self.kickedSince(kickGeneration)
		if self.kicked(kickGeneration) {
			return dialWaitKicked
		}
		if self.heldNow() {
			return dialWaitHeld
		}
		select {
		case <-ctx.Done():
			return dialWaitClosed
		case <-kick:
			if self.kicked(kickGeneration) {
				return dialWaitKicked
			}
			return dialWaitHeld
		case <-wait.changed:
		case <-wait.carriersChanged:
		case <-probe:
		case <-carriers:
		}
		if once {
			return dialWaitElapsed
		}
	}
}

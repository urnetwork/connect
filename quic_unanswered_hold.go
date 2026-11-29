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
// held: no carrier starts on it, until one probe is let through after
// `QuicUnansweredProbeTimeout`. An unanswered probe doubles the wait, up to
// `QuicUnansweredProbeMaxTimeout`. An answer, from a probe or from any attempt
// that started before the hold, ends the hold, and a network change forgets
// every path.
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
	"slices"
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

// The paths of one client strategy and what their handshakes showed on the
// current network (see the file header).
type quicUnansweredHold struct {
	// the strategy's: QuicUnansweredHandshakeCount, QuicUnansweredProbeTimeout
	// and QuicUnansweredProbeMaxTimeout
	settings *ClientStrategySettings
	log      Logger
	// time.Now outside tests
	now func() time.Time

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

// A hold with no path held, which reads its strategy's settings.
func newQuicUnansweredHold(settings *ClientStrategySettings, log Logger) *quicUnansweredHold {
	return &quicUnansweredHold{
		settings: settings,
		log:      log,
		now:      time.Now,
		paths:    map[quicPath]*quicPathState{},
		monitor:  NewMonitor(),
	}
}

// Notifies the waiters of a change of a held path.
func (self *quicUnansweredHold) notifyChangedWithLock() {
	self.changeGeneration += 1
	self.monitor.NotifyAll()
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

// Whether an attempt on `path` may start now, and its ticket, which must
// report the attempt's outcome. A held path admits one probe once its wait is
// over. A refusal is recorded in `refusals`, which may be nil. A nil hold
// admits every attempt, with a nil ticket.
func (self *quicUnansweredHold) admit(path quicPath, refusals *quicDialRefusals) (*quicHoldTicket, bool) {
	if self == nil {
		return nil, true
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	probe := false
	if state := self.paths[path]; state != nil && state.held {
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

// Whether an attempt on `path` would be refused now, recorded in `refusals`,
// which may be nil. It takes no probe.
func (self *quicUnansweredHold) refuses(path quicPath, refusals *quicDialRefusals) bool {
	if self == nil {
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

// Whether an attempt on one of `paths` would be admitted now, and while none
// would, how long until the soonest of them lets a probe through (zero when a
// probe that is out has to report first); with the channel that closes on the
// hold's next change, taken with the read. No paths are always admissible, and
// have no channel.
func (self *quicUnansweredHold) waitState(paths []quicPath) (admissible bool, untilProbe time.Duration, changed chan struct{}) {
	if self == nil || len(paths) == 0 {
		return true, 0, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	changed = self.monitor.NotifyChannel()
	now := self.now()
	for _, path := range paths {
		state := self.paths[path]
		if state == nil || !state.held || self.probeDueWithLock(state) {
			return true, 0, changed
		}
		if !state.probing {
			if until := state.probeTime.Sub(now); untilProbe <= 0 || until < untilProbe {
				untilProbe = until
			}
		}
	}
	return false, untilProbe, changed
}

// Whether no carrier can start on any of `paths` and none is out: each is held,
// with no probe out and none due; with the channel that closes on the hold's
// next change, taken with the read. No paths are never idle.
func (self *quicUnansweredHold) idleState(paths []quicPath) (idle bool, changed chan struct{}) {
	if self == nil || len(paths) == 0 {
		return false, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	changed = self.monitor.NotifyChannel()
	for _, path := range paths {
		state := self.paths[path]
		if state == nil || !state.held || state.probing || self.probeDueWithLock(state) {
			return false, changed
		}
	}
	return true, changed
}

// For a dial whose every candidate the hold refused: whether to dial again at
// once, because the hold changed since the first refusal or a refused path's
// probe is due, and otherwise how long until a refused path's probe (zero when
// the probes that are out have to report first) and the channel that closes
// on the hold's next change.
func (self *quicUnansweredHold) refusalWaitState(refusals *quicDialRefusals) (now bool, untilProbe time.Duration, changed chan struct{}) {
	if self == nil || refusals == nil {
		return true, 0, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	changed = self.monitor.NotifyChannel()
	refusals.stateLock.Lock()
	defer refusals.stateLock.Unlock()
	if !refusals.refused || refusals.changeGeneration != self.changeGeneration {
		return true, 0, nil
	}
	if refusals.probeTime.IsZero() {
		return false, 0, changed
	}
	untilProbe = refusals.probeTime.Sub(self.now())
	if untilProbe <= 0 {
		return true, 0, nil
	}
	return false, untilProbe, changed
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
				"[quic]%s held after %d unanswered handshakes on this network: no carrier starts on it until a probe in %s, an answer or a network change",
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

// Asks the strategy's QUIC hold whether an attempt of the mode to udpAddr may
// start, recording a refusal in the dial's refusals (quicDialRefusalsFromContext).
// A relayed dial is always admitted, with no ticket.
func (self *PlatformTransport) quicHoldAdmit(ctx context.Context, ptMode TransportMode, udpAddr *net.UDPAddr) (*quicHoldTicket, bool) {
	if self.h3Relayed() {
		return nil, true
	}
	return self.clientStrategy.quicHold().admit(
		newQuicPath(udpAddr, isH3DnsTransportMode(ptMode)),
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
	return &quicRaceHold{hold: hold, dns: isH3DnsTransportMode(ptMode), refusals: refusals}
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

// Waits while the strategy's QUIC hold would refuse every path of one dial of
// the mode: until one would be admitted, which an answer, a probe coming due or
// a network change brings. With `refusals`, the dial's every candidate was just
// refused, and it waits once, from the refusals' record, for a refused path's
// probe or any change of the hold since the first refusal, since its
// candidates may lie outside the mode's paths. The wait for a probe is a
// pre-dial wait (pacingAfter). Returns dialWaitElapsed to dial,
// dialWaitKicked after a network change kick past `kickGeneration`,
// dialWaitHeld when the transport is held and dialWaitClosed when ctx ends.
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
	var paths []quicPath
	if !refused {
		paths = self.quicDialPaths(ptMode, serverName)
	}
	return self.waitQuicHoldPaths(ctx, hold, paths, refusals, kickGeneration)
}

// The paths of one dial of each mode of an h3 mode group.
func (self *PlatformTransport) quicGroupPaths(modes []TransportMode) []quicPath {
	serverName, _ := connectHost(self.platformUrl)
	paths := []quicPath{}
	for _, mode := range modes {
		for _, path := range self.quicDialPaths(mode, serverName) {
			if !slices.Contains(paths, path) {
				paths = append(paths, path)
			}
		}
	}
	return paths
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
	return self.waitQuicHoldPaths(ctx, hold, self.quicGroupPaths(modes), nil, self.kickGeneration.Load())
}

// For an Auto h3 mode group that holds its optional lease: a channel that
// closes once the strategy's QUIC hold leaves the group idle, every path of
// every mode held with no probe out and none due, when the group stops as for
// a hold and yields its lease. A probe out keeps the lease until it reports,
// which is a change. It is watched from a goroutine that ends with ctx. Nil
// when the hold does not apply.
func (self *PlatformTransport) quicHeldModes(ctx context.Context, modes []TransportMode) <-chan struct{} {
	hold := self.clientStrategy.quicHold()
	if hold == nil {
		return nil
	}
	paths := self.quicGroupPaths(modes)
	if len(paths) == 0 {
		return nil
	}
	held := make(chan struct{})
	go HandleError(func() {
		for {
			idle, changed := hold.idleState(paths)
			if idle {
				close(held)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
		}
	})
	return held
}

// The wait of waitQuicHold over `paths`, or from `refusals` when set.
func (self *PlatformTransport) waitQuicHoldPaths(
	ctx context.Context,
	hold *quicUnansweredHold,
	paths []quicPath,
	refusals *quicDialRefusals,
	kickGeneration uint64,
) dialWait {
	refused := refusals != nil
	for {
		var untilProbe time.Duration
		var changed chan struct{}
		if refused {
			var now bool
			now, untilProbe, changed = hold.refusalWaitState(refusals)
			if now {
				return dialWaitElapsed
			}
		} else {
			var admissible bool
			admissible, untilProbe, changed = hold.waitState(paths)
			if admissible {
				return dialWaitElapsed
			}
		}
		var probe <-chan time.Time
		if 0 < untilProbe {
			probe = self.pacingAfter(untilProbe)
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
		case <-changed:
		case <-probe:
		}
		if refused {
			return dialWaitElapsed
		}
	}
}

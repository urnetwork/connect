package connect

// transport_family.go — family-pinned platform transports and the group that
// runs a provider's v4 transport, v6 transport and family-agnostic standby
// (IPV6.md decisions A2, A4, A5, A6, A7).
//
// A PINNED transport proves one address family to the platform. It dials its
// family url with the network narrowed to that family regardless of the
// control-plane policy or the demotion ledger, resolves only the matching
// record type, dials on its space's egress only -- no extender or VLESS
// server, and the space's proxy when it has one (NewEgressClientStrategy,
// EXTENDER.md J4) -- declares its intent in the auth header or frame, and never
// counts a dial failure against the process-wide backend-degraded gate. Through
// a proxy the proxy resolves the family name, so the pin proves the proxy's
// family, which is the address the platform sees. A pinned transport that cannot possibly connect is
// HELD rather than spun: it sleeps while the device has no path of its family
// and idles while a Force policy contradicts it, and it wakes on a network
// change or a policy change. An address of the family is not a path when the
// routing has no route for it -- a host whose only addresses of the family are
// ULA or link-local, or whose default route of the family is scoped to a vpn's
// tunnel -- so a dial in which every attempt was refused with no route also
// puts the transport to sleep, for a hold that doubles while the refusals
// continue and ends at once on a network change (pinnedRouteHold). A refusal
// in the first seconds after a network change starts no hold: the new path's
// route is expected back.
//
// The family reaches the dial layers by two routes, because the transport does
// not own them. A context value narrows the network inside
// dialControlTlsWithFamilyFallback, which every tls dial (normal and resilient)
// passes through, so name resolution requests only the pinned record type. A
// DialContextSettings wrapper installed by NewEgressClientStrategy is the final
// enforcement below resolution, and the only route for a plain ws:// dial,
// which gorilla hands to NetDialContext without any tls chain.
//
// The GROUP owns the three transports a provider runs (A4). The standby is the
// full-strategy, family-agnostic transport this product has always run; it
// dials only after StandbyDelay has elapsed with neither pinned transport
// connected since the group started, or StandbyDelay plus a draw over
// [0, StandbyJitter) since the pins were lost, and it stands down again when
// one connects. That covers
// unprovisioned family names, blocked DNS and censored networks, where the
// provider is then tagged legacy v4 by the platform. The delay is skipped
// when no pinned transport can connect soon: every configured pin is held
// (sleeping or idle by policy) or its last dial failed because its hostname
// does not resolve. Any other failure keeps the delay.
//
// Concurrency: transport state added here follows the transport's own rules
// (atomics and MonitorValues, nothing held across a dial). The group's mutable
// state is guarded by its stateLock.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	quic "github.com/urnetwork/quic-go"
)

// pinnedIpFamilyContextKey carries a pinned transport's family through the
// client strategy to the dial helpers it does not own.
type pinnedIpFamilyContextKey struct{}

// withPinnedIpFamily tags ctx with the family a dial must use. An unpinned
// family (0, or anything but 4 and 6) returns ctx unchanged.
func withPinnedIpFamily(ctx context.Context, ipFamily int) context.Context {
	if normalizeIpFamily(ipFamily) == 0 {
		return ctx
	}
	return context.WithValue(ctx, pinnedIpFamilyContextKey{}, ipFamily)
}

// pinnedIpFamilyFromContext is 4, 6, or 0 when the dial is not pinned.
func pinnedIpFamilyFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	if ipFamily, ok := ctx.Value(pinnedIpFamilyContextKey{}).(int); ok {
		return normalizeIpFamily(ipFamily)
	}
	return 0
}

// dialAttemptObserverContextKey carries a pinned transport's observer of each
// dialer attempt through the client strategy. The strategy keeps trying its
// dialers until the request timeout and reports a failed dial only as
// "Timeout.", so the reason a dial failed is only visible where the strategy
// sees each attempt's typed error.
type dialAttemptObserverContextKey struct{}

// withDialAttemptObserver tags ctx with the observer the strategy calls with
// the result of every dialer attempt, nil for a success.
func withDialAttemptObserver(ctx context.Context, observer func(error)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, dialAttemptObserverContextKey{}, observer)
}

// observeDialAttempt reports one dialer attempt's outcome to the observer in
// ctx, if any.
func observeDialAttempt(ctx context.Context, err error) {
	if ctx == nil {
		return
	}
	if observer, ok := ctx.Value(dialAttemptObserverContextKey{}).(func(error)); ok {
		observer(err)
	}
}

// normalizeIpFamily is 4 or 6, else 0.
func normalizeIpFamily(ipFamily int) int {
	switch ipFamily {
	case 4, 6:
		return ipFamily
	default:
		return 0
	}
}

// pinnedDialNetwork narrows a family-agnostic network string to the pinned
// family. A network already of that family passes unchanged; a network of the
// OTHER family is an error, because a pinned transport must never dial the
// family it does not prove. Networks that carry no family (unix sockets) pass
// unchanged.
func pinnedDialNetwork(network string, ipFamily int) (string, error) {
	ipFamily = normalizeIpFamily(ipFamily)
	if ipFamily == 0 {
		return network, nil
	}
	switch network {
	case "tcp", "udp":
		return fmt.Sprintf("%s%d", network, ipFamily), nil
	case "tcp4", "udp4":
		if ipFamily == 4 {
			return network, nil
		}
	case "tcp6", "udp6":
		if ipFamily == 6 {
			return network, nil
		}
	default:
		return network, nil
	}
	return "", fmt.Errorf("network %s contradicts the ipv%d pin", network, ipFamily)
}

// pinnedFamilyPolicyConflict reports whether the developer's control family
// policy forbids the pinned family outright. Unlike a demotion, a Force is an
// explicit override and a pinned transport obeys it by idling (A6).
func pinnedFamilyPolicyConflict(ipFamily int) bool {
	switch ControlIpFamilyPolicy() {
	case IpFamilyForce4:
		return ipFamily == 6
	case IpFamilyForce6:
		return ipFamily == 4
	default:
		return false
	}
}

// ipLiteralFamily is 4 or 6 for a dial address that names an ip literal (with
// or without a port), else 0.
func ipLiteralFamily(addr string) int {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return 0
	}
	if ip.Unmap().Is4() {
		return 4
	}
	return 6
}

// pinnedFamilySupported reports whether this device currently has a path of
// the family that a pinned transport could use: a global address of the
// family off this product's own tunnel, and, when the process is bound to an
// egress interface that carries exactly one family, that family.
func pinnedFamilySupported(ipFamily int) bool {
	if !controlFamilyProbe(ipFamily) {
		return false
	}
	index4, index6 := EgressInterfaceIndex()
	if (index4 == 0) == (index6 == 0) {
		// unbound, or bound to an interface that carries both families:
		// the bind constrains nothing about family
		return true
	}
	if ipFamily == 4 {
		return index4 != 0
	}
	return index6 != 0
}

// udpWildcardForFamily is the family-specific wildcard a QUIC socket binds to,
// so a v6 dial never leaves an AF_INET socket and a v4 dial never depends on
// the platform's dual-stack socket behavior.
func udpWildcardForFamily(ipFamily int) (string, *net.UDPAddr) {
	if ipFamily == 6 {
		return "udp6", &net.UDPAddr{IP: net.IPv6zero, Port: 0}
	}
	return "udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0}
}

// udpAddrFamily is 4 or 6 for a resolved udp address.
func udpAddrFamily(udpAddr *net.UDPAddr) int {
	if udpAddr != nil && udpAddr.IP.To4() != nil {
		return 4
	}
	return 6
}

// Builds the client strategy a provider's platform transports dial with
// (EXTENDER.md J4): the caller's settings without extenders or VLESS
// servers, so no dial crosses a third party the platform would observe
// instead, on the space's own egress -- its proxy when it has one, else this
// host's address -- and with a family pin enforced below name resolution.
// Each pinned transport owns one, which also gives it connect pacing
// independent of the process-wide strategy (IPV6.md A5).
//
// A space whose egress is a proxy reaches the platform through the proxy on
// every transport (connect#227, owner 2026-11-18), so the platform observes the
// proxy's address and places the provider there, as its exit leaves there too.
// A pinned dial asks the proxy for the family name, which the proxy resolves on
// its side: a family name carries records of its family alone (IPV6.md A2), so
// the pin proves the proxy's family. Such a strategy offers no udp carrier
// (net_proxy_packet_path.go), so its transports carry h1.
//
// The caller's settings are not mutated. An injected DialContextSettings
// (headless hosts) is kept as the inner dial so a source-identity seam still
// applies, ahead of a proxy, as ConnectSettings.DialContext takes it. The
// extenders and VLESS servers stay dropped: the strategy refuses those a later
// `SetCustomExtenders` or `SetVlessConfigs` names (`DisableManualExtenders`,
// `DisableVless`).
func NewEgressClientStrategy(ctx context.Context, settings *ClientStrategySettings, ipFamily int) *ClientStrategy {
	egress := *settings
	egress.ExtenderConfigs = nil
	egress.ExtenderDirectory = nil
	egress.ExpandExtenderProfileCount = 0
	egress.MaxExtenderCount = 0
	egress.DisableManualExtenders = true
	// a VLESS server would be observed in the provider's place, as an extender
	// would
	egress.VlessConfigs = nil
	egress.DisableVless = true

	ipFamily = normalizeIpFamily(ipFamily)
	// the alt carriers dial udp themselves, below any dial context, so the pin
	// reaches them through the settings (L4)
	egress.ipFamily = ipFamily
	if ipFamily != 0 {
		base := egress.ConnectSettings
		base.DialContextSettings = nil
		inner := func(ctx context.Context, network string, addr string) (net.Conn, error) {
			return base.NetDialer().DialContext(ctx, network, addr)
		}
		if base.ProxySettings != nil {
			// the proxy resolves the family name on its side
			inner = func(ctx context.Context, network string, addr string) (net.Conn, error) {
				return base.proxyDialContext(base.NetDialer())(ctx, network, addr)
			}
		}
		var packetConnFactory func(context.Context) (net.PacketConn, error)
		if injected := egress.ConnectSettings.DialContextSettings; injected != nil {
			if injected.DialContext != nil {
				inner = injected.DialContext
			}
			packetConnFactory = injected.PacketConnFactory
		}
		egress.ConnectSettings.DialContextSettings = &DialContextSettings{
			DialContext:       pinnedDialContext(ipFamily, inner),
			PacketConnFactory: packetConnFactory,
		}
	}
	return NewClientStrategy(ctx, &egress)
}

// Builds the strategy NewEgressClientStrategy does with any proxy dropped, so
// every dial leaves from this host's own address: for a dial whose point is
// this host, such as an extender's activation, which tells the operator the
// address the extender's carriers listen on (EXTENDER.md C2). A platform
// transport takes NewEgressClientStrategy, which keeps the space's proxy.
func NewDirectClientStrategy(ctx context.Context, settings *ClientStrategySettings, ipFamily int) *ClientStrategy {
	direct := *settings
	direct.ConnectSettings.ProxySettings = nil
	return NewEgressClientStrategy(ctx, &direct, ipFamily)
}

// pinnedDialContext is the enforcement below name resolution: the network is
// narrowed to the pin, a Force that contradicts the pin is an error (so a plain
// ws:// dial, which bypasses the tls chain, still cannot connect against the
// developer's override), and an ip literal of the other family is refused
// rather than dialed.
func pinnedDialContext(ipFamily int, inner DialContextFunction) DialContextFunction {
	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		network, err := pinnedDialNetwork(network, ipFamily)
		if err != nil {
			return nil, err
		}
		if pinnedFamilyPolicyConflict(ipFamily) {
			return nil, fmt.Errorf("ipv%d is disabled by the control family policy", ipFamily)
		}
		if literalFamily := ipLiteralFamily(addr); literalFamily != 0 && literalFamily != ipFamily {
			return nil, fmt.Errorf("dial %s %s: address is not ipv%d", network, addr, ipFamily)
		}
		return inner(ctx, network, addr)
	}
}

// PlatformTransportState is the coarse lifecycle a transport reports to its
// owner. The group's per-family status and the sdk read it.
type PlatformTransportState int

const (
	// dialing, waiting out a backoff, or waiting for budget
	PlatformTransportStateConnecting PlatformTransportState = iota
	// a connection has routes registered
	PlatformTransportStateConnected
	// held by the owner (SetEnabled(false)); never dials
	PlatformTransportStateDisabled
	// pinned: the device currently has no path of the pinned family
	PlatformTransportStateSleeping
	// pinned: the control family policy forbids the pinned family
	PlatformTransportStateIdlePolicy
	// the platform closed the client for the network's client limit, and the
	// transport holds its dials until the hold ends
	// (transport_client_limit.go)
	PlatformTransportStateClientLimit
	// the platform refused the transport's dials, and it waits out the
	// refusal: a 429 with Retry-After, a QUIC connection cap close, a refused
	// key exchange or a refused credential. It is not trying to connect
	// (transport_refusal_hold.go)
	PlatformTransportStateRefused
)

func (self PlatformTransportState) String() string {
	switch self {
	case PlatformTransportStateConnecting:
		return "connecting"
	case PlatformTransportStateConnected:
		return "connected"
	case PlatformTransportStateDisabled:
		return "disabled"
	case PlatformTransportStateSleeping:
		return "sleeping"
	case PlatformTransportStateIdlePolicy:
		return "idle-policy"
	case PlatformTransportStateClientLimit:
		return "client-limit"
	case PlatformTransportStateRefused:
		return "refused"
	default:
		return "unknown"
	}
}

// pinnedDialBackoff is a pinned transport's own reconnect pacing: jittered
// exponential from the reconnect timeout to a cap, reset by a successful
// connect or a network change. It neither reads nor advances a strategy's
// shared connect staircase, so a family that never connects cannot delay any
// other transport's dials (A5).
//
// A family-agnostic transport uses the same shape after repeated failures
// (newDialFailureBackoff): see dialRetryAfter.
type pinnedDialBackoff struct {
	stateLock sync.Mutex
	base      time.Duration
	max       time.Duration
	failures  int
	// grace is how many consecutive failures add no delay of their own.
	grace int
}

func newPinnedDialBackoff(base time.Duration, max time.Duration) *pinnedDialBackoff {
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}
	return &pinnedDialBackoff{base: base, max: max}
}

// newDialFailureBackoff is a family-agnostic transport's backoff after
// consecutive failed dials. The first failure is free: its retry keeps the
// transport's ordinary reconnect timing, so a one-off failure recovers exactly
// as before, and the backoff starts from the second consecutive failure.
func newDialFailureBackoff(base time.Duration, max time.Duration) *pinnedDialBackoff {
	backoff := newPinnedDialBackoff(base, max)
	backoff.grace = 1
	return backoff
}

// A dial failure backoff for each mode of the h3 family.
func newH3FailBackoffs(base time.Duration, max time.Duration) map[TransportMode]*pinnedDialBackoff {
	return map[TransportMode]*pinnedDialBackoff{
		TransportModeH3:        newDialFailureBackoff(base, max),
		TransportModeH3Dns:     newDialFailureBackoff(base, max),
		TransportModeH3DnsPump: newDialFailureBackoff(base, max),
	}
}

// delay is the wait before the next dial: zero after a success or a reset (or
// within the grace), otherwise uniform in [d/2, d) where d doubles per
// consecutive failure past the grace up to the cap.
func (self *pinnedDialBackoff) delay() time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	failures := self.failures - self.grace
	if failures <= 0 {
		return 0
	}
	d := self.base
	for i := 1; i < failures && d < self.max; i += 1 {
		d *= 2
	}
	d = min(d, self.max)
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + time.Duration(mathrand.Int64N(int64(half)))
}

func (self *pinnedDialBackoff) fail() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.failures < 62 {
		self.failures += 1
	}
}

func (self *pinnedDialBackoff) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.failures = 0
}

// A no-route hold as one comparable value.
type pinnedRouteHoldState struct {
	// the refused dials since the last connection or network change, at most
	// one per hold
	strikes int
	// the hold in force, zero when none is
	hold time.Duration
	// counts the holds started, so a timer ends only the hold it was armed for
	generation uint64
}

// A pinned transport's memory that the routing has no route for its family
// (IPV6.md A5). The probe counts an address of the family as a path, but a
// host whose only addresses of the family are ULA or link-local, or whose
// default route of the family is scoped to a vpn's tunnel, refuses every dial
// of it at once with no route, and the transport used to redial on its
// backoff forever, an auth error each time, with nothing leaving the host.
//
// A dial whose every attempt the routing refused (dialRouteRefused) starts a
// hold: the transport sleeps, as without an address of the family, until the
// hold runs out, the path changes or the policy moves it. Each refused dial
// after a hold ran out doubles the next hold, from PinnedNoRouteHoldTimeout up
// to PinnedNoRouteHoldMaxTimeout. A connection or a network change forgets the
// strikes. A dial refused within PinnedNoRouteHoldGraceTimeout of a network
// change starts no hold (noteDialFailure): a path that has just come up often
// has no route for a moment. A non-positive base, and a nil hold -- a
// family-agnostic transport's -- hold nothing.
//
// Safe for concurrent use. The state is a MonitorValue, so the hold watcher
// (runFamilyHoldWatcher) wakes on every change.
type pinnedRouteHold struct {
	base  time.Duration
	max   time.Duration
	state *MonitorValue[pinnedRouteHoldState]
}

func newPinnedRouteHold(base time.Duration, max time.Duration) *pinnedRouteHold {
	return &pinnedRouteHold{
		base:  base,
		max:   max,
		state: NewMonitorValue(pinnedRouteHoldState{}),
	}
}

// Records a dial the routing refused and starts a hold, unless one is in
// force: the mode runners of a transport dial together, and one round of
// their refusals is one strike. Returns the hold it started, zero when it
// started none.
func (self *pinnedRouteHold) refuse() time.Duration {
	if self == nil || self.base <= 0 {
		return 0
	}
	started := time.Duration(0)
	self.state.Update(func(state pinnedRouteHoldState) pinnedRouteHoldState {
		if 0 < state.hold {
			return state
		}
		if state.strikes < 62 {
			state.strikes += 1
		}
		hold := self.base
		for i := 1; i < state.strikes && hold < self.max; i += 1 {
			// compare against half the cap, since doubling could overflow
			if self.max/2 < hold {
				hold = self.max
				break
			}
			hold *= 2
		}
		state.hold = max(self.base, min(hold, self.max))
		state.generation += 1
		started = state.hold
		return state
	})
	return started
}

// The state, and a channel that closes on its next change.
func (self *pinnedRouteHold) get() (pinnedRouteHoldState, chan struct{}) {
	if self == nil {
		return pinnedRouteHoldState{}, nil
	}
	return self.state.Get()
}

func (self *pinnedRouteHold) value() pinnedRouteHoldState {
	if self == nil {
		return pinnedRouteHoldState{}
	}
	return self.state.Value()
}

// Ends the hold of `generation` if it is still the one in force. The strikes
// stay, so the next refused dial holds longer.
func (self *pinnedRouteHold) end(generation uint64) {
	if self == nil {
		return
	}
	self.state.Update(func(state pinnedRouteHoldState) pinnedRouteHoldState {
		if state.generation == generation {
			state.hold = 0
		}
		return state
	})
}

// Forgets the strikes and ends any hold in force.
func (self *pinnedRouteHold) reset() {
	if self == nil {
		return
	}
	self.state.Update(func(state pinnedRouteHoldState) pinnedRouteHoldState {
		state.strikes = 0
		state.hold = 0
		return state
	})
}

// Reports whether a failed dial met no route on every attempt it made: each
// cause is a no route from the routing (isNoRouteErrno), and none failed any
// other way. The deadline or cancellation that closes an exhausted strategy
// budget (HttpRequestExhaustedError) is no attempt's answer and counts neither
// way, but a dial that ended on those alone was refused nothing. The causes
// are the exhaustion's own bounded walk (flattenHttpRequestCauses), whose
// incomplete or overflowing tree leaves a cause of another kind.
func dialRouteRefused(err error) bool {
	if err == nil {
		return false
	}
	refused := false
	for _, cause := range flattenHttpRequestCauses(err) {
		switch cause.err {
		case context.Canceled, context.DeadlineExceeded:
			continue
		}
		errno, ok := cause.err.(syscall.Errno)
		if !ok || !isNoRouteErrno(errno) {
			return false
		}
		refused = true
	}
	return refused
}

// ClientLimitBackoff is the client limit hold of this transport, shared with
// the other transports of its client when its settings carried one
// (transport_client_limit.go).
func (self *PlatformTransport) ClientLimitBackoff() *ClientLimitBackoff {
	return self.clientLimitBackoff
}

// IpFamily is the pinned family, 4 or 6, or 0 for a family-agnostic transport.
func (self *PlatformTransport) IpFamily() int {
	return self.ipFamily
}

func (self *PlatformTransport) pinned() bool {
	return self.ipFamily != 0
}

// SetEnabled is the owner's switch. Disabling closes the live connection and
// parks every mode runner before its next dial; enabling lets them dial again.
// A transport constructed with StartDisabled begins parked.
func (self *PlatformTransport) SetEnabled(enabled bool) {
	if !enabled {
		self.preparedH1Invalidated.Store(true)
	}
	self.enabled.Store(enabled)
	self.updateHold()
}

func (self *PlatformTransport) Enabled() bool {
	return self.enabled.Load()
}

// State is the coarse lifecycle: the owner's hold and the pinned family's own
// holds take precedence over connected, which takes precedence over a client
// limit hold, then the wait out of a refusal, then connecting. A connection
// that outlives the close of a sibling connection still reads connected.
func (self *PlatformTransport) State() PlatformTransportState {
	if !self.enabled.Load() {
		return PlatformTransportStateDisabled
	}
	if hold := PlatformTransportState(self.familyHold.Load()); hold != PlatformTransportStateConnecting {
		return hold
	}
	if self.IsConnected() {
		return PlatformTransportStateConnected
	}
	if clientLimitStatus, _ := self.clientLimitHold(); clientLimitStatus.Exceeded {
		return PlatformTransportStateClientLimit
	}
	if self.runnerPhases.refusedNow() {
		return PlatformTransportStateRefused
	}
	return PlatformTransportStateConnecting
}

// updateHold derives the dial gate from the owner's switch and the pinned
// family's hold. A gate that just closed kicks the live connection so the
// runner re-enters admission and parks there.
func (self *PlatformTransport) updateHold() {
	held := !self.enabled.Load() || self.familyHold.Load() != int32(PlatformTransportStateConnecting)
	if self.held.Set(held) && held {
		self.notifyKick()
	}
}

// waitDialAdmission parks a mode runner while the transport is held, by its
// owner, by its pinned family, by a client limit hold
// (transport_client_limit.go), or by a hold on its refused credential
// (transport_credential_refusal.go). False means the transport is closing.
func (self *PlatformTransport) waitDialAdmission(ctx context.Context) bool {
	admitted, _ := self.waitDialAdmissionParked(ctx, nil, nil)
	return admitted
}

// waitDialAdmissionParked is waitDialAdmission that also reports whether the
// runner parked on a hold. A dial after a park is a fresh start, not a lost
// connection's re-dial: the hold, not the platform, ended the connection or
// held back the dial, and holds end per device (see nextDialTime). The runner,
// nil for none, reads refused while the hold on its credential parks it
// (transport_refusal_hold.go), and idle after.
func (self *PlatformTransport) waitDialAdmissionParked(ctx context.Context, runner *platformRunner, h1Claim *platformTransportBudgetReservation) (admitted bool, parked bool) {
	defer runner.set(platformRunnerIdle)
	for {
		held, notify := self.held.Get()
		if held {
			parked = true
			h1Claim.park()
			if self.settings.heldParkForTest != nil {
				self.settings.heldParkForTest()
			}
			select {
			case <-ctx.Done():
				return false, parked
			case <-notify:
			}
			continue
		}
		clientLimitStatus, clientLimitNotify := self.clientLimitHold()
		credentialRefused, credentialRefusalNotify := self.credentialRefused()
		if !clientLimitStatus.Exceeded && !credentialRefused {
			return true, parked
		}
		parked = true
		h1Claim.park()
		if clientLimitStatus.Exceeded && self.settings.clientLimitHoldForTest != nil {
			self.settings.clientLimitHoldForTest()
		}
		if credentialRefused {
			runner.set(platformRunnerRefused)
			if self.settings.credentialRefusalHoldForTest != nil {
				self.settings.credentialRefusalHoldForTest()
			}
		} else {
			runner.set(platformRunnerIdle)
		}
		// a change of any hold re-runs every check
		select {
		case <-ctx.Done():
			return false, parked
		case <-notify:
		case <-clientLimitNotify:
		case <-credentialRefusalNotify:
		}
	}
}

// heldNow reports whether the owner or the pinned family holds the transport.
func (self *PlatformTransport) heldNow() bool {
	return self.held != nil && self.held.Value()
}

// heldNotify returns the current hold and the channel that closes when it
// changes, for runners that must react to a hold while connected.
func (self *PlatformTransport) heldNotify() (bool, chan struct{}) {
	return self.held.Get()
}

// refreshFamilyHold re-evaluates a pinned transport's own reasons not to dial.
// Policy first: a Force is definitive and cheaper than an interface walk. An
// address of the family does not wake a transport whose no-route hold is in
// force (pinnedRouteHold). The mode runner that starts a no-route hold
// refreshes at once, beside the hold watcher, so familyHoldLock makes each
// evaluation and its swap one step: of two refreshes, the later one reads the
// later evidence and its swap stands.
func (self *PlatformTransport) refreshFamilyHold() {
	if !self.pinned() {
		return
	}
	hold := PlatformTransportStateConnecting
	var previous PlatformTransportState
	var routeHold time.Duration
	func() {
		self.familyHoldLock.Lock()
		defer self.familyHoldLock.Unlock()
		if pinnedFamilyPolicyConflict(self.ipFamily) {
			hold = PlatformTransportStateIdlePolicy
		} else if !pinnedFamilySupported(self.ipFamily) {
			hold = PlatformTransportStateSleeping
		} else if routeHold = self.routeHold.value().hold; 0 < routeHold {
			hold = PlatformTransportStateSleeping
		}
		previous = PlatformTransportState(self.familyHold.Swap(int32(hold)))
	}()
	if previous != hold {
		// one line per transition, never per attempt: the hold exists so a
		// family that cannot work is silent, not noisy
		if 0 < routeHold {
			self.log.Infof("[t]ipv%d transport %s -> %s: no route for ipv%d, next dial in %s\n", self.ipFamily, previous, hold, self.ipFamily, routeHold)
		} else {
			self.log.Infof("[t]ipv%d transport %s -> %s\n", self.ipFamily, previous, hold)
		}
	}
	self.updateHold()
	if previous != hold {
		// the group releases its standby early when every pin is held, so it
		// re-evaluates on a hold change as on a connect change (setUnresolvable)
		self.connectedMonitor.NotifyAll()
	}
}

// runFamilyHoldWatcher keeps a pinned transport's hold current. It wakes on a
// network change (the kick, which the transport already subscribes to), on a
// control family policy change, on a change of the no-route hold, and when a
// no-route hold runs out; the channels are captured before each evaluation so
// a change between the two cannot be missed. The timer of a no-route hold is
// armed once per hold, so a wake for anything else does not lengthen it.
//
// It is one of the transport's workers: it ends with the transport's context,
// and done waits for it (NewPlatformTransportWithTargetMode). A wake that
// lands once the transport is closing ends it before another evaluation, so
// the close waits for no further interface read. Nothing it calls (the
// policy, the probe, the logger, the hold's monitors) waits for the close. A
// callback of it may close the transport with the nonblocking Close but never
// with CloseAndWait, which would wait for this watcher.
func (self *PlatformTransport) runFamilyHoldWatcher() {
	var routeHoldEnd <-chan time.Time
	var routeHoldEndGeneration uint64
	for self.ctx.Err() == nil {
		kick := self.kickMonitor.NotifyChannel()
		policy := controlFamilyPolicyNotify()
		routeHold, routeHoldChanged := self.routeHold.get()
		self.refreshFamilyHold()
		if routeHold.hold <= 0 {
			routeHoldEnd = nil
		} else if routeHoldEnd == nil || routeHoldEndGeneration != routeHold.generation {
			routeHoldEnd = self.routeHoldAfter(routeHold.hold)
			routeHoldEndGeneration = routeHold.generation
		}
		if self.settings.familyHoldWatcherWaitForTest != nil {
			self.settings.familyHoldWatcherWaitForTest()
		}
		select {
		case <-self.ctx.Done():
		case <-kick:
		case <-policy:
		case <-routeHoldChanged:
		case <-routeHoldEnd:
			// the next dial tries the family again; the strikes stay, so a
			// refusal holds it twice as long
			self.routeHold.end(routeHoldEndGeneration)
			routeHoldEnd = nil
		}
	}
	if self.settings.familyHoldWatcherExitForTest != nil {
		self.settings.familyHoldWatcherExitForTest()
	}
}

// The timer of a no-route hold, given the hold.
func (self *PlatformTransport) routeHoldAfter(hold time.Duration) <-chan time.Time {
	if self.settings != nil && self.settings.routeHoldAfterForTest != nil {
		return self.settings.routeHoldAfterForTest(hold)
	}
	return time.After(hold)
}

// Tags a dial with the transport's settings, its h1+ upgrade settings
// (H1UpgradeSettings) and its sockets' buffers (TcpSocketBufferSettings), with
// the pinned family so the strategy's tls dial helper narrows the network
// before resolution, and with the attempt observer that classifies each dialer
// attempt's typed error (see noteDialError).
func (self *PlatformTransport) dialContext(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, extenderTransportSettingsContextKey{}, self.settings)
	if self.settings != nil {
		ctx = withH1UpgradeSettings(ctx, self.settings.H1Upgrade)
		ctx = withTcpSocketBuffer(ctx, self.settings.TcpSocketBuffer)
	}
	if !self.pinned() {
		return ctx
	}
	return withDialAttemptObserver(withPinnedIpFamily(ctx, self.ipFamily), self.noteDialError)
}

// applyIntentHeader declares the pinned family on the h1 v2 auth headers. A
// family-agnostic transport sends nothing, which the platform reads as legacy.
func (self *PlatformTransport) applyIntentHeader(header http.Header) {
	if self.pinned() {
		header.Set(HeaderIpFamily, fmt.Sprintf("%d", self.ipFamily))
	}
}

// authIntent is the protocol.Auth ip_family value: the pinned family, or zero.
func (self *PlatformTransport) authIntent() int32 {
	return int32(self.ipFamily)
}

// nextDialTime is the pacing before a dial. A family-agnostic transport uses
// the strategy's shared staircase and reconnect fast path exactly as before. A
// pinned transport uses only its own backoff and never touches the strategy's
// pacing state, even though it owns its strategy: the intent is that a family
// that never connects paces nobody but itself.
//
// afterKick is a re-dial a network change asked for. A kick re-dials every
// transport on the strategy at once -- one per window exit, plus the
// provider's -- so the fast path's cap would push the exits past the fourth
// onto the staircase behind each other for seconds. That burst is bounded by
// the transports themselves, so it takes the fast path's jitter on its own,
// larger cap (KickReconnectLimit).
//
// The release frees a fast-path slot once the dial attempt completes. The
// cancel gives a staircase step back when the wait ends before the dial, and
// must not be called once the dial proceeds. A lost connection's spread is
// not part of this pacing: waitDialPacing waits it out first.
func (self *PlatformTransport) nextDialTime(hadConnection bool, afterKick bool) (connectTime time.Time, releaseReconnect func(), cancelConnect func()) {
	if self.pinned() {
		return time.Now().Add(self.pinnedBackoff.delay()), func() {}, func() {}
	}
	if afterKick {
		return self.clientStrategy.nextKickReconnectTime()
	}
	if hadConnection {
		return self.clientStrategy.nextReconnectTime()
	}
	connectTime, cancelConnect = self.clientStrategy.NextConnectTime()
	return connectTime, func() {}, cancelConnect
}

// reconnectJitter is one draw of a lost connection's re-dial spread, uniform
// in [0, ReconnectJitter). A transport a fixture built without settings
// draws none.
func (self *PlatformTransport) reconnectJitter() time.Duration {
	if self.settings == nil {
		return 0
	}
	return uniformJitter(self.settings.ReconnectJitter, self.settings.reconnectJitterForTest)
}

// dialWait is how one of a mode runner's waits ended.
type dialWait int

const (
	// the wait ran out
	dialWaitElapsed dialWait = iota
	// a network change kick landed after the runner's kick generation
	dialWaitKicked
	// the owner or the pinned family holds the transport: the runner goes
	// back to admission, and its next dial is a fresh start
	dialWaitHeld
	// the runner's context ended
	dialWaitClosed
	// an app sent something (waitDialUntil alone)
	dialWaitAppSent
)

// waitDial waits for `after` unless the runner's context ends, a kick lands
// after `kickGeneration`, or the transport is or becomes held. The kick
// monitor fires both for a kick and when the transport becomes held
// (updateHold), so a wake without a kick is a hold. The subscription comes
// before the reads, so a kick or a hold that lands as the wait begins is seen.
func (self *PlatformTransport) waitDial(ctx context.Context, after <-chan time.Time, kickGeneration uint64) dialWait {
	return self.waitDialUntil(ctx, after, nil, kickGeneration)
}

// waitDial, which appSend ends too, with dialWaitAppSent. Nil for none.
func (self *PlatformTransport) waitDialUntil(ctx context.Context, after <-chan time.Time, appSend <-chan struct{}, kickGeneration uint64) dialWait {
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
	case <-after:
		return dialWaitElapsed
	case <-appSend:
		return dialWaitAppSent
	}
}

// pacingAfter is the timer of a pre-dial wait.
func (self *PlatformTransport) pacingAfter(delay time.Duration) <-chan time.Time {
	if self.settings != nil && self.settings.pacingAfterForTest != nil {
		return self.settings.pacingAfterForTest(delay)
	}
	return time.After(delay)
}

// Whether the lost connection ended because the host slept: the host slept past
// the read timeout, which is the platform's too, since the connection last read,
// or just before what it read last. The platform ended that connection alone and
// no other client's with it, so its re-dial needs no spread once an app waits for it.
// True once for each sleep: a connection that comes up after it and is lost again
// spreads its re-dial.
func (self *PlatformTransport) takeSleepEnd() bool {
	return self.takeSleepEndAt(time.Now())
}

func (self *PlatformTransport) takeSleepEndAt(now time.Time) bool {
	if self.settings == nil || self.settings.ReadTimeout <= 0 {
		return false
	}
	if self.routeManager.carrierSlept(now, self.settings.ReadTimeout) < self.settings.ReadTimeout {
		return false
	}
	if takenAt := self.sleepEndTakenTime.Load(); !takenAt.IsZero() && takenAt.slept(now) < self.settings.ReadTimeout {
		return false
	}
	self.sleepEndTakenTime.Store(now)
	return true
}

// waitDial after a failed dial, before the next one. The first thing that an app
// sends after a sleep of the host past the read timeout ends it: the network may have
// changed in the sleep, and the wait may last for a minute. A shorter sleep does not,
// or a host that dozes for seconds at a time beside a busy app would dial at every
// one. The failures still count, so another failed dial is followed by the wait that
// is its due. A wait that the platform asked for (refused) lasts as long as it asked.
func (self *PlatformTransport) waitDialRetry(ctx context.Context, after <-chan time.Time, refused bool, kickGeneration uint64) dialWait {
	if refused {
		return self.waitDial(ctx, after, kickGeneration)
	}
	for {
		appSend := self.routeManager.awaitAppSend()
		wait := self.waitDialUntil(ctx, after, appSend.notify, kickGeneration)
		if wait != dialWaitAppSent {
			return wait
		}
		if self.settings.ReadTimeout <= appSend.sleep {
			return dialWaitElapsed
		}
	}
}

// Waits out the spread of a re-dial, a draw over [0, ReconnectJitter). After a sleep
// that ended the connection an app that sends something ends the wait, and one that
// has done so since the sleep leaves none.
func (self *PlatformTransport) waitSpread(ctx context.Context, kickGeneration uint64) dialWait {
	var appSend <-chan struct{}
	if self.takeSleepEnd() {
		// before the look back, so that no packet is missed between the two
		appSend = self.routeManager.awaitAppSend().notify
		if self.routeManager.appSentAwake(time.Now()) {
			return dialWaitElapsed
		}
	}
	reconnectJitter := self.reconnectJitter()
	if reconnectJitter <= 0 {
		return dialWaitElapsed
	}
	wait := self.waitDialUntil(ctx, self.pacingAfter(reconnectJitter), appSend, kickGeneration)
	if wait == dialWaitAppSent {
		return dialWaitElapsed
	}
	return wait
}

// waitDialPacing waits out the pacing before a dial. A connection that ran
// and died without a kick may have died with every other client's in a
// platform restart, so its re-dial first waits a draw over
// [0, ReconnectJitter), pinned or not. Before the spread, the fast path's
// 250 ms jitter, or a pinned transport's zero backoff after a success,
// re-dialed the whole fleet in the same instant. A connection that ended because
// this host slept waits so only until an app sends something (waitSpread). With no
// app the spread stays, so a host that wakes for a moment at a time dials no more
// often for it. The spread comes before the strategy's pacing (nextDialTime), so no
// fast-path slot or staircase step is held through it, and a staircase lead is never
// stacked on it.
//
// A kick during the spread re-dials at once on the kick's path. A kick during
// the strategy's pacing dials at once, without the pacing the old path
// earned, as before. A hold during either gives the pacing back and returns
// dialWaitHeld, so the runner runs admission again instead of dialing while
// held.
//
// On dialWaitElapsed or dialWaitKicked the runner dials, calls release once
// the dial attempt completes, and calls cancel instead if it gives up before
// dialing. On dialWaitHeld or dialWaitClosed both were already called.
// `kickGeneration` advances past a kick the wait consumed.
func (self *PlatformTransport) waitDialPacing(
	ctx context.Context,
	hadConnection bool,
	afterKick bool,
	kickGeneration *uint64,
) (wait dialWait, releaseReconnect func(), cancelConnect func()) {
	noop := func() {}
	if hadConnection && !afterKick {
		switch spreadWait := self.waitSpread(ctx, *kickGeneration); spreadWait {
		case dialWaitHeld, dialWaitClosed:
			return spreadWait, noop, noop
		case dialWaitKicked:
			// the network changed: re-dial over the new path now
			self.noteKick()
			*kickGeneration = self.kickGeneration.Load()
			afterKick = true
		}
	}
	connectTime, releaseReconnect, cancelConnect := self.nextDialTime(hadConnection, afterKick)
	if connectDelay := time.Until(connectTime); 0 < connectDelay {
		switch pacingWait := self.waitDial(ctx, self.pacingAfter(connectDelay), *kickGeneration); pacingWait {
		case dialWaitHeld, dialWaitClosed:
			releaseReconnect()
			cancelConnect()
			return pacingWait, noop, noop
		case dialWaitKicked:
			// network changed while waiting to dial: any pacing computed for
			// the old path is meaningless. Dial now over the new one, without
			// the backoff the old path earned.
			self.noteKick()
			*kickGeneration = self.kickGeneration.Load()
			return dialWaitKicked, releaseReconnect, cancelConnect
		}
	}
	return dialWaitElapsed, releaseReconnect, cancelConnect
}

// The backoff of the mode's failed dials. Each mode has its own: on a network that
// carries nothing for a while, the dials of all modes fail in turn, and together they
// made h1 wait for up to ReconnectMaxTimeout after its second failure, also once the
// network carried it again.
func (self *PlatformTransport) dialFailBackoff(mode TransportMode) *pinnedDialBackoff {
	if backoff := self.h3FailBackoffs[mode]; backoff != nil {
		return backoff
	}
	return self.failBackoff
}

// Every mode's next failed dial is its first.
func (self *PlatformTransport) resetFailBackoffs() {
	self.failBackoff.reset()
	for _, backoff := range self.h3FailBackoffs {
		backoff.reset()
	}
}

// noteDialFailure records a failed connect of the mode. A pinned transport's failure is
// evidence about one family on this device, not about the backend, so it only
// feeds the transport's own backoff, and its no-route hold when the routing
// refused every attempt of the dial; the process-wide degraded gate is left to
// family-agnostic transports (A5). So is a failure beside a live connection of
// the same strategy, which shows that the backend is reachable: it says that
// one mode or one route fails on this path, as h1 and direct H3 do at every
// retry on a network that passes only dns. Counted, those retries held the
// gate for as long as the dns carrier carried the client, and with it every
// contract request and the window's growth. Nor is a 429: the platform
// answered it, so the backend is reachable (transport_retry_after.go).
func (self *PlatformTransport) noteDialFailure(mode TransportMode, err error) {
	if self.pinned() {
		self.pinnedBackoff.fail()
		// a live connection of another mode is a route of the family,
		// whatever this dial met; right after a network change the route is
		// expected back, and the backoff alone paces the next dial
		if dialRouteRefused(err) && !self.IsConnected() && !self.withinNoRouteHoldGrace() {
			if 0 < self.routeHold.refuse() {
				// in force before this runner can dial again
				self.refreshFamilyHold()
			}
		}
		return
	}
	self.dialFailBackoff(mode).fail()
	if !self.clientStrategy.platformConnected() && !platformRateLimited(err) {
		noteBackendFailure()
	}
}

// Whether a platform transport on this strategy holds a live connection.
// Nil-safe.
func (self *ClientStrategy) platformConnected() bool {
	return self != nil && 0 < self.platformConnectionCount.Load()
}

// Counts a platform connection of a transport on this strategy, or its end.
// Nil-safe.
func (self *ClientStrategy) addPlatformConnection(delta int64) {
	if self != nil {
		self.platformConnectionCount.Add(delta)
	}
}

// Whether the last network change kick was less than
// PinnedNoRouteHoldGraceTimeout ago, a window in which a dial that meets no
// route starts no no-route hold. Never before the first kick: a transport's
// start is not a network change.
func (self *PlatformTransport) withinNoRouteHoldGrace() bool {
	if self.settings == nil || self.settings.PinnedNoRouteHoldGraceTimeout <= 0 {
		return false
	}
	kickNanos := self.lastKickNanos.Load()
	if kickNanos == 0 {
		return false
	}
	return time.Since(time.Unix(0, kickNanos)) < self.settings.PinnedNoRouteHoldGraceTimeout
}

// dialRetryAfter is the wait after a failed dial before the loop tries again.
//
// A pinned transport paces itself before each dial (nextDialTime), so it keeps
// the reconnect timer. A family-agnostic transport used to have only the
// reconnect timer, which is measured from the START of the attempt: once a
// dial has taken longer than ReconnectTimeout to fail (an auth timeout, a
// parallel eval across every dialer) it fires at once, and the only pacing
// left is the strategy's shared 100ms-1s staircase. During a platform outage
// every transport then retried a full dial roughly every second for as long
// as the outage lasted -- the reconnect storm in
// https://github.com/urnetwork/connect/issues/175. After the first failure
// (which keeps the old timing) consecutive failures of the mode now back off
// exponentially from ReconnectTimeout to ReconnectMaxTimeout. A successful
// dial of any mode or a network change resets it.
//
// err is the failed dial's: a refusal that asked the client to wait, a 429
// with Retry-After or the platform's QUIC connection cap close, holds the
// retry at least that long, on top of either timing
// (transport_retry_after.go).
func (self *PlatformTransport) dialRetryAfter(mode TransportMode, reconnect *Reconnect, err error) <-chan time.Time {
	return afterDelay(self.dialRetryDelay(mode, reconnect, err))
}

// The wait dialRetryAfter waits out.
func (self *PlatformTransport) dialRetryDelay(mode TransportMode, reconnect *Reconnect, err error) time.Duration {
	delay := time.Duration(0)
	if !self.pinned() {
		delay = self.dialFailBackoff(mode).delay()
	}
	if delay <= 0 {
		delay = reconnect.delay()
	}
	return max(delay, platformDialRefusalWait(err, nil))
}

// noteDialSuccess clears the transport's own backoff and, for a
// family-agnostic transport, the process-wide degraded state. A pinned
// transport's connection is a route of its family, so it also forgets the
// no-route strikes.
func (self *PlatformTransport) noteDialSuccess() {
	if self.pinned() {
		self.pinnedBackoff.reset()
		self.setUnresolvable(false)
		self.routeHold.reset()
		return
	}
	self.resetFailBackoffs()
	noteBackendSuccess()
}

// noteDialError classifies one dial attempt of a pinned transport. A hostname
// the resolver reports as not found (NXDOMAIN, or an answer with no record of
// the pinned family) marks the transport unresolvable, which lets the group
// release its standby at once; a success or any other failure clears the
// mark, because a name that resolves may connect on the next attempt.
func (self *PlatformTransport) noteDialError(err error) {
	if !self.pinned() {
		return
	}
	self.setUnresolvable(err != nil && authoritativeDnsMiss(err))
}

// setUnresolvable stores the mark and wakes the group through the connected
// monitor when it changed, so the standby decision is re-evaluated promptly.
func (self *PlatformTransport) setUnresolvable(unresolvable bool) {
	if self.unresolvable.Swap(unresolvable) == unresolvable {
		return
	}
	// one line per transition, never per attempt
	if unresolvable {
		self.log.Infof("[t]ipv%d transport hostname does not resolve\n", self.ipFamily)
	} else {
		self.log.Infof("[t]ipv%d transport hostname resolves\n", self.ipFamily)
	}
	self.connectedMonitor.NotifyAll()
}

// unresolvableHost reports whether the most recent dial attempt failed
// because the hostname does not resolve.
func (self *PlatformTransport) unresolvableHost() bool {
	return self.unresolvable.Load()
}

// noteKick resets the transport's backoff: a network change is a fresh start
// (for the family, when pinned), not another failure.
func (self *PlatformTransport) noteKick() {
	if self.pinned() {
		self.pinnedBackoff.reset()
	} else {
		self.resetFailBackoffs()
	}
}

// resolveControlUDPAddrs is the multi-address form of resolveControlUDPAddr.
// It applies the same protected-domain, custom-resolver and egress-bound
// policy, then returns every usable address for the requested family, or for
// both families interleaved v6 first when ipFamily is 0. The addresses of a
// family come in an order drawn for this answer, as a resolved stream dial's
// do (orderResolvedDialAddrs). The process-wide Force and demotion narrow a
// family-agnostic request exactly as controlDialNetwork does for a stream
// dial; a pinned request bypasses a demotion and errors on a contradicting
// Force.
func (self *ClientStrategy) resolveControlUDPAddrs(ctx context.Context, address string, ipFamily int) ([]*net.UDPAddr, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host == "" {
		return nil, fmt.Errorf("resolve %s: empty host", address)
	}
	port, err := parseControlUDPPort(address, portStr)
	if err != nil {
		return nil, err
	}
	ipFamily = normalizeIpFamily(ipFamily)
	network, err := pinnedDialNetwork("udp", ipFamily)
	if err != nil {
		return nil, err
	}
	network, err = controlDialNetwork(network, address)
	if err != nil {
		return nil, err
	}
	if ipFamily != 0 && pinnedFamilyPolicyConflict(ipFamily) {
		return nil, fmt.Errorf("ipv%d is disabled by the control family policy", ipFamily)
	}

	// an ip literal needs no resolution; it must only agree with the pin
	if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
		if literalFamily := ipLiteralFamily(host); ipFamily != 0 && literalFamily != ipFamily {
			return nil, fmt.Errorf("resolve %s: address is not ipv%d", address, ipFamily)
		}
		return []*net.UDPAddr{{IP: net.IP(ip.AsSlice()), Port: port, Zone: ip.Zone()}}, nil
	}

	var addrs []net.IPAddr
	if self != nil && self.internalDohResolver != nil && self.internalDohResolver.matches(host) {
		resolved, err := self.internalDohResolver.resolve(ctx, network, host)
		if err != nil {
			return nil, err
		}
		for _, addr := range resolved {
			addrs = append(addrs, net.IPAddr{IP: net.IP(addr.AsSlice()), Zone: addr.Zone()})
		}
	} else {
		// the same resolver selection as resolveEgressUDPAddr (egress_dial.go):
		// the platform's egress-bound resolver while bound, else the OS
		// resolver. A nil *net.Resolver IS the default resolver (net docs:
		// "A nil *Resolver is equivalent to the zero Resolver"), which keeps
		// this the multi-address twin of that audited no-egress path.
		var resolver *net.Resolver
		boundFamilyOnly := 0
		if self != nil && self.settings != nil && self.settings.ConnectSettings.Resolver != nil {
			resolver = self.settings.ConnectSettings.Resolver
		} else if platformResolver := egressResolver(); platformResolver != nil && egressBound() {
			resolver = platformResolver
			// the same single-family hard constraint egressBoundIPAddr
			// applies to a one-address pick
			index4, index6 := EgressInterfaceIndex()
			if (index4 == 0) != (index6 == 0) {
				boundFamilyOnly = 4
				if index6 != 0 {
					boundFamilyOnly = 6
				}
			}
		}
		resolved, err := resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, addr := range resolved {
			if boundFamilyOnly != 0 && ipAddrFamily(addr) != boundFamilyOnly {
				continue
			}
			addrs = append(addrs, addr)
		}
		// the resolver's order is the answer's or a sort of it, so it is
		// drawn for this answer, as the internal DoH answer above already is
		// (orderResolvedDialAddrs); orderControlIPAddrs keeps it within each
		// family
		dialAddrRandomFromContext(ctx).Shuffle(len(addrs), func(i int, j int) {
			addrs[i], addrs[j] = addrs[j], addrs[i]
		})
	}

	// the network may have been narrowed by the pin, a Force or a demotion
	wantFamily := 0
	switch network {
	case "udp4":
		wantFamily = 4
	case "udp6":
		wantFamily = 6
	}
	udpAddrs := []*net.UDPAddr{}
	for _, addr := range orderControlIPAddrs(addrs) {
		if wantFamily != 0 && ipAddrFamily(addr) != wantFamily {
			continue
		}
		udpAddrs = append(udpAddrs, &net.UDPAddr{IP: addr.IP, Port: port, Zone: addr.Zone})
	}
	if len(udpAddrs) == 0 {
		if wantFamily != 0 {
			return nil, fmt.Errorf("resolve %s: no ipv%d address", address, wantFamily)
		}
		return nil, fmt.Errorf("resolve %s: no addresses", address)
	}
	return udpAddrs, nil
}

func ipAddrFamily(addr net.IPAddr) int {
	if addr.IP.To4() != nil {
		return 4
	}
	return 6
}

// orderControlIPAddrs dedupes and interleaves the families v6 first, so a
// dead family costs one stagger and never the whole attempt. Each family keeps
// the order it came in.
func orderControlIPAddrs(addrs []net.IPAddr) []net.IPAddr {
	ipv4 := []net.IPAddr{}
	ipv6 := []net.IPAddr{}
	seen := map[string]bool{}
	for _, addr := range addrs {
		key := addr.String()
		if addr.IP == nil || seen[key] {
			continue
		}
		seen[key] = true
		if addr.IP.To4() != nil {
			ipv4 = append(ipv4, addr)
		} else {
			ipv6 = append(ipv6, addr)
		}
	}
	ordered := make([]net.IPAddr, 0, len(ipv4)+len(ipv6))
	for i := 0; i < max(len(ipv4), len(ipv6)); i += 1 {
		if i < len(ipv6) {
			ordered = append(ordered, ipv6[i])
		}
		if i < len(ipv4) {
			ordered = append(ordered, ipv4[i])
		}
	}
	return ordered
}

// h3DialAttempt is one QUIC connection in the making: its socket, transport
// and connection. Ownership is single: close releases all three, and returns
// once the attempt's handshake watch, if it has one, has returned.
type h3DialAttempt struct {
	udpAddr       *net.UDPAddr
	packetConn    net.PacketConn
	quicTransport *quic.Transport
	conn          *quic.Conn
	// closes when the goroutine that records the connection's handshake
	// outcome has returned (dialH3); nil when it has none. It ends with the
	// connection, which close closes first.
	handshakeWatchDone chan struct{}
	// Nil outside package tests: the transport's
	// h3HandshakeWatchJoinForTest, which close calls right before it waits
	// for the handshake watch.
	handshakeWatchJoinForTest func()
	egressPinned              bool
	// an extender relays the attempt's datagrams and resolves its destination
	// name itself
	relayed bool
	// the first close sets the write deadline (closeConn)
	closeWriteOnce sync.Once
	// API alt dials own a separate carrier claim. Ordinary platform attempts
	// use their long-lived transport's claim instead.
	budgetReservation      *platformTransportBudgetReservation
	translationReservation *platformTransportBudgetReservation
}

// h3CloseWriteTimeout bounds how long the close of a connection behind an
// extender waits for the write it finds in progress.
const h3CloseWriteTimeout = 250 * time.Millisecond

// closeConn closes the attempt's QUIC connection, and returns once it is
// closed. QUIC finishes the packet write in progress before it closes. A host
// socket never holds one up, but an extender's carrier does while its flow
// control has no room, and on a path that went silent under an upload it gets
// none until the carrier's idle timeout, with the reconnect waiting behind it.
// So the write gets a deadline first.
func (self *h3DialAttempt) closeConn(reason string) {
	if self.relayed && self.packetConn != nil {
		self.closeWriteOnce.Do(func() {
			self.packetConn.SetWriteDeadline(time.Now().Add(h3CloseWriteTimeout))
		})
	}
	self.conn.CloseWithError(0, reason)
}

func (self *h3DialAttempt) close() {
	if self == nil {
		return
	}
	// The handshake watch ends when the connection's context does, which
	// CloseWithError has ended by the time it returns. The join is deferred,
	// so a close that panics still makes it, and it comes after the releases,
	// as the watch holds none of them. Nothing the watch runs waits for the
	// attempt, so the join is never its own.
	defer func() {
		if self.handshakeWatchDone == nil {
			return
		}
		if self.handshakeWatchJoinForTest != nil {
			self.handshakeWatchJoinForTest()
		}
		<-self.handshakeWatchDone
	}()
	if self.conn != nil {
		self.closeConn("")
	}
	if self.quicTransport != nil {
		self.quicTransport.Close()
	}
	if self.packetConn != nil {
		self.packetConn.Close()
	}
	self.budgetReservation.Release()
	self.translationReservation.Release()
}

// openH3PacketConn is the socket for one H3 dial: the injected endpoint for
// any H3 mode when a factory is set, else a host UDP socket bound to the
// wildcard of the destination's family and pinned to the physical egress
// interface. The returned endpoint is owned by the caller on every non-nil
// return, including one returned alongside an error.
func (self *PlatformTransport) openH3PacketConn(
	ctx context.Context,
	ptMode TransportMode,
	serverName string,
	udpAddr *net.UDPAddr,
) (net.PacketConn, net.Addr, bool, error) {
	if self.settings.H3PacketConnFactory != nil {
		packetConn, err := self.settings.H3PacketConnFactory(ctx)
		return packetConn, nil, false, err
	}
	// An extender-only strategy has no direct path, so reach the destination
	// through the extender instead of binding a local socket. The extender
	// carrier is a reliable stream and quic needs datagrams, so the datagrams
	// are framed on it and become real udp at the far end
	// (net_extender_datagram.go). Without this an h3-pinned client had no
	// extender path at all.
	//
	// The destination is a NAME, not the address the direct path would have
	// resolved. The extender resolves it from its own egress, which is the
	// point: a client that cannot resolve the alt host is exactly the client
	// that needs an extender, and an extender's destination whitelist is a
	// list of operator name patterns that no ip literal matches.
	//
	// Nothing is egress pinned: the socket that leaves this host belongs to
	// the extender dial, and pinning is that dial's business rather than ours.
	extenderConfig, extenderDestination, err := self.h3ExtenderDestination(ptMode, serverName)
	if err != nil {
		return nil, nil, false, err
	}
	if extenderConfig != nil {
		udpNetwork, _ := udpWildcardForFamily(udpAddrFamily(udpAddr))
		// Naming is delegated to the extender, but memory ownership stays
		// with this transport's device child, not the standalone API root.
		packetConn, err := NewExtenderPacketDialContext(
			self.clientStrategy.ConnectSettings(), extenderConfig,
		)(self.dialContext(ctx), udpNetwork, extenderDestination)
		if err != nil {
			if packetConn != nil {
				packetConn.Close()
			}
			return nil, nil, false, err
		}
		// Quic must dial the same peer the connection reports on read, or it
		// discards every arriving packet as coming from somewhere else. The
		// relayed connection is point to point, so that peer is whatever it
		// says it is.
		return packetConn, ExtenderPacketConnRemoteAddr(packetConn), false, nil
	}
	// a strategy whose egress is a socks proxy offers no h3 mode; should one
	// still dial, no host socket leaves outside the proxy
	// (net_proxy_packet_path.go)
	if self.clientStrategy != nil && self.clientStrategy.ConnectSettings().ProxySettings != nil {
		return nil, nil, false, ErrExtenderPacketCarrierUnavailable
	}
	udpNetwork, wildcard := udpWildcardForFamily(udpAddrFamily(udpAddr))
	udpConn, err := net.ListenUDP(udpNetwork, wildcard)
	if err != nil {
		return nil, nil, false, err
	}
	// bind to the physical egress interface so the platform QUIC connection
	// never loops into the tunnel this process provides (R1); a no-op off
	// Windows and when no egress index is set. a bind failure is not fatal --
	// the connection is still worth attempting -- but it must not be silent:
	// an unpinned socket here follows the route table into our own tun and
	// blackholes, which is indistinguishable from a dead network unless
	// someone says so.
	egressPinned := egressBound()
	if bindErr := applyEgress(udpConn); bindErr != nil {
		egressPinned = false
		self.log.Infof("[tr]egress bind failed, the platform connection may loop into the tunnel: %s\n", bindErr)
	}
	return udpConn, nil, egressPinned, nil
}

// raceH3Dial is Happy Eyeballs for QUIC: candidates launch in order, each
// after the schedule's stagger or immediately after the previous one fails
// definitively, and the first confirmed handshake wins. Losers are cancelled
// and closed, including any that complete after the winner. The returned
// error when nothing wins is the first candidate's error, which names the
// preferred family's failure, unless the QUIC hold refused that candidate and
// a later one was dialed (quicRaceErrorReplaces). Nothing here refuses a
// launch, so a whodis schedule differs only by its longer stagger
// (quic_dial_race.go); the dial asks the QUIC hold itself (dialH3).
func raceH3Dial(
	ctx context.Context,
	candidates []*net.UDPAddr,
	schedule quicDialRaceSchedule,
	dial func(ctx context.Context, udpAddr *net.UDPAddr) (*h3DialAttempt, error),
) (*h3DialAttempt, error) {
	return raceH3DialProgressive(ctx, candidates, nil, schedule, dial)
}

// The first family starts the existing confirmed-handshake race. DNS workers
// are joined on return; late candidates retain the ordinary fallback stagger.
//
// Every dial goroutine the race starts has returned by the time it does, on
// every path: a deferred finish cancels the attempts still running and takes
// each one's result, closing every attempt but the winner, so a panic here
// joins them too. As in raceH3DialWithMemoryProgressive and
// raceAltQuicDialProgressive, the winner waits for its losers' cleanup, which
// their cancellation bounds. The race runs nothing a dial waits for, so the
// join is never a dial's own.
func raceH3DialProgressive(
	ctx context.Context,
	candidates []*net.UDPAddr,
	source *udpDialCandidateSource,
	schedule quicDialRaceSchedule,
	dial func(ctx context.Context, udpAddr *net.UDPAddr) (*h3DialAttempt, error),
) (*h3DialAttempt, error) {
	defer source.close()
	resolution := source.resultChannel()
	if len(candidates) == 0 {
		return nil, errors.New("h3 race: no candidates")
	}
	type raceResult struct {
		attempt *h3DialAttempt
		err     error
	}
	results := make(chan raceResult, len(candidates))
	cancels := make([]context.CancelFunc, 0, len(candidates))
	launched := 0
	// the launched attempts whose result the race has not taken
	pending := 0
	launch := func() {
		attemptCtx, cancel := context.WithCancel(ctx)
		cancels = append(cancels, cancel)
		udpAddr := candidates[launched]
		launched += 1
		pending += 1
		// sending its result is the goroutine's last act, so taking the
		// result joins it
		go func() {
			attempt, err := dial(attemptCtx, udpAddr)
			results <- raceResult{attempt: attempt, err: err}
		}()
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
		// every launched attempt reports exactly once; a loser that completes
		// after the winner is closed here rather than leaked
		for 0 < pending {
			result := <-results
			pending -= 1
			result.attempt.close()
		}
	}()

	launch()
	var firstErr error
	staggerReady := false
	stagger := time.NewTimer(schedule.stagger)
	defer stagger.Stop()
	for {
		select {
		case result := <-results:
			pending -= 1
			if result.err == nil {
				// the deferred finish cancels and closes the losers
				return result.attempt, nil
			}
			if quicRaceErrorReplaces(firstErr, result.err) {
				firstErr = result.err
			}
			if launched < len(candidates) {
				launch()
				staggerReady = false
				stagger.Reset(schedule.stagger)
			} else if pending == 0 && resolution == nil {
				return nil, firstErr
			}
		case <-stagger.C:
			staggerReady = true
			if launched < len(candidates) {
				launch()
				staggerReady = false
				stagger.Reset(schedule.stagger)
			}
		case resolved := <-resolution:
			candidates = source.appendReady(candidates, resolved)
			resolution = source.resultChannel()
			if launched < len(candidates) && (pending == 0 || staggerReady) {
				launch()
				staggerReady = false
				stagger.Reset(schedule.stagger)
			} else if pending == 0 && resolution == nil {
				return nil, firstErr
			}
		case <-ctx.Done():
			if firstErr != nil {
				return nil, firstErr
			}
			return nil, ctx.Err()
		}
	}
}

// FamilyPlatformTransportGroupSettings tunes the provider transport group.
type FamilyPlatformTransportGroupSettings struct {
	// StandbyDelay is how long neither pinned transport may be connected
	// (since the group started, or since the last pinned disconnect) before
	// the family-agnostic standby dials. The delay is skipped while no pinned
	// transport can connect soon: every configured pinned transport is held
	// (sleeping or idle by policy) or its last dial failed because its
	// hostname does not resolve. Any other failure waits out the delay.
	StandbyDelay time.Duration
	// StandbyJitter spreads the release after a pinned loss: the delay from
	// the last pinned disconnect waits a further draw uniform in
	// [0, StandbyJitter). A platform restart or outage disconnects every
	// provider's pinned transports in the same instant, and a fixed delay then
	// released every standby in the fleet together. A group start keeps
	// StandbyDelay exactly: starts are one device's own events (an app start,
	// a provide toggle, a policy migration). Non-positive releases at
	// StandbyDelay exactly after a loss too.
	StandbyJitter time.Duration

	// Nil outside package tests. Replaces the uniform draw of the release's
	// spread, given StandbyJitter. Its result is held to [0, StandbyJitter).
	standbyJitterForTest func(maxJitter time.Duration) time.Duration
	// Nil outside package tests. Called each time the group's run loop has
	// evaluated the standby and is about to wait for a change.
	runWaitForTest func()
}

func DefaultFamilyPlatformTransportGroupSettings() *FamilyPlatformTransportGroupSettings {
	return &FamilyPlatformTransportGroupSettings{
		StandbyDelay: 15 * time.Second,
		// after a pinned loss the standby releases in [15 s, 20 s): the fleet's
		// releases spread over 5 s, and a provider whose pins cannot connect
		// falls back 2.5 s later on average. A pin that cannot resolve still
		// releases it at once.
		StandbyJitter: 5 * time.Second,
	}
}

// FamilyPlatformTransportGroupStatus is the per-transport readout for the sdk
// and a developer screen.
type FamilyPlatformTransportGroupStatus struct {
	HasIpv4 bool
	Ipv4    PlatformTransportState
	HasIpv6 bool
	Ipv6    PlatformTransportState
	Standby PlatformTransportState
	// StandbyActive is true while the standby is released to dial, whether
	// or not it has connected yet.
	StandbyActive bool
}

// FamilyPlatformTransportGroup runs a provider's v4-pinned, v6-pinned and
// standby platform transports as one unit (A4). All three register on the
// same route manager, so the platform may route over whichever is live.
type FamilyPlatformTransportGroup struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    Logger
	// closes once the run loop has returned and every transport and owned
	// strategy has finished
	done chan struct{}

	settings *FamilyPlatformTransportGroupSettings

	ipv4Transport    *PlatformTransport
	ipv6Transport    *PlatformTransport
	standbyTransport *PlatformTransport
	// owned egress strategies, one per pinned transport
	// (NewEgressClientStrategy)
	ipv4Strategy *ClientStrategy
	ipv6Strategy *ClientStrategy

	connectedMonitor *Monitor

	stateLock      sync.Mutex
	standbyActive  bool
	standbyDueTime time.Time
	// the group's current view, for the fan-in notify below
	lastConnected bool
}

// NewFamilyPlatformTransportGroup starts the group. platformUrlV4 and
// platformUrlV6 are the family urls (empty disables that pinned transport);
// platformUrl is the family-agnostic url the standby dials with the caller's
// full clientStrategy. clientStrategySettings seeds the egress strategies the
// pinned transports own (NewEgressClientStrategy): no extender or VLESS server,
// and the settings' proxy when they name one, so a provider whose space
// egresses through a proxy proves the proxy's families (EXTENDER.md J4).
// settings is cloned per transport: the pinned clones carry their family and
// background budget priority.
func NewFamilyPlatformTransportGroup(
	ctx context.Context,
	clientStrategySettings *ClientStrategySettings,
	clientStrategy *ClientStrategy,
	routeManager *RouteManager,
	platformUrl string,
	platformUrlV4 string,
	platformUrlV6 string,
	auth *ClientAuth,
	targetMode TransportMode,
	settings *PlatformTransportSettings,
	groupSettings *FamilyPlatformTransportGroupSettings,
) *FamilyPlatformTransportGroup {
	if groupSettings == nil {
		groupSettings = DefaultFamilyPlatformTransportGroupSettings()
	}
	if settings.ClientLimitBackoff == nil {
		// the three transports are one client to the platform, so a client
		// limit close of any of them holds all of them. The caller's settings
		// are never mutated.
		copied := *settings
		copied.ClientLimitBackoff = NewClientLimitBackoff()
		settings = &copied
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	group := &FamilyPlatformTransportGroup{
		ctx:              cancelCtx,
		cancel:           cancel,
		log:              loggerOrDefault(settings.Log),
		done:             make(chan struct{}),
		settings:         groupSettings,
		connectedMonitor: NewMonitor(),
	}

	// each pinned transport dials the family alt name that pairs with its own
	// family platform url, so alt-v4 goes with connect-v4 (L3). An alt url
	// that is not the one the label rule derives from the family-agnostic
	// platform url was set explicitly, and an override is passed through to
	// every transport unchanged.
	familyAltUrl := func(platformUrlFamily string) string {
		if settings.AltUrl == "" {
			return ""
		}
		if AltUrlFromPlatformUrl(platformUrl) != settings.AltUrl {
			return settings.AltUrl
		}
		if altUrlFamily := AltUrlFromPlatformUrl(platformUrlFamily); altUrlFamily != "" {
			return altUrlFamily
		}
		return settings.AltUrl
	}
	pinnedSettings := func(ipFamily int, platformUrlFamily string) *PlatformTransportSettings {
		copied := *settings
		copied.IpFamily = ipFamily
		copied.StartDisabled = false
		copied.PlatformTransportBudgetPriority = PlatformTransportBudgetPriorityBackground
		copied.AltUrl = familyAltUrl(platformUrlFamily)
		return &copied
	}
	if platformUrlV4 != "" {
		group.ipv4Strategy = NewEgressClientStrategy(cancelCtx, clientStrategySettings, 4)
		group.ipv4Transport = NewPlatformTransportWithTargetMode(
			cancelCtx,
			group.ipv4Strategy,
			routeManager,
			platformUrlV4,
			auth,
			targetMode,
			pinnedSettings(4, platformUrlV4),
		)
	}
	if platformUrlV6 != "" {
		group.ipv6Strategy = NewEgressClientStrategy(cancelCtx, clientStrategySettings, 6)
		group.ipv6Transport = NewPlatformTransportWithTargetMode(
			cancelCtx,
			group.ipv6Strategy,
			routeManager,
			platformUrlV6,
			auth,
			targetMode,
			pinnedSettings(6, platformUrlV6),
		)
	}
	hasPinned := group.ipv4Transport != nil || group.ipv6Transport != nil
	standbySettings := *settings
	standbySettings.IpFamily = 0
	// with no pinned transport at all the group is the legacy single
	// transport and the standby dials at once
	standbySettings.StartDisabled = hasPinned
	group.standbyTransport = NewPlatformTransportWithTargetMode(
		cancelCtx,
		clientStrategy,
		routeManager,
		platformUrl,
		auth,
		targetMode,
		&standbySettings,
	)
	group.standbyActive = !hasPinned
	// a group start is this device's own event: StandbyDelay exactly
	group.standbyDueTime = time.Now().Add(groupSettings.StandbyDelay)

	go HandleError(func() {
		defer close(group.done)
		// The transports and the owned strategies end with the group's
		// context, and the group is done only once they have, so Done is one
		// channel and waits for no goroutine of its own. The join is deferred,
		// so a panic in run still makes it, and it cancels first, as the
		// recovery's cancel comes only after it. Nothing a transport or a
		// strategy runs waits for the group, so this join is never its own.
		defer func() {
			cancel()
			for _, transport := range group.Transports() {
				<-transport.Done()
			}
			for _, strategy := range []*ClientStrategy{group.ipv4Strategy, group.ipv6Strategy} {
				if strategy != nil && strategy.contextCloseDone != nil {
					<-strategy.contextCloseDone
				}
			}
		}()
		group.run()
	}, cancel)
	return group
}

// standbyDelayAfterLoss is how long the standby waits from the last pinned
// disconnect: StandbyDelay, plus a draw uniform in [0, StandbyJitter) so that
// providers whose pins lost the platform together do not release their
// standbys together.
func (self *FamilyPlatformTransportGroup) standbyDelayAfterLoss() time.Duration {
	return self.settings.StandbyDelay + uniformJitter(self.settings.StandbyJitter, self.settings.standbyJitterForTest)
}

// run drives the standby from the pinned transports' connected state and fans
// the three connected notifications into one. The group's transports are set
// at construction, so it waits on their notifications in one select and
// starts no goroutine: a transport the group lacks leaves its channel nil,
// which never fires.
func (self *FamilyPlatformTransportGroup) run() {
	for {
		// captured before the state they notify for is read
		var ipv4Notify <-chan struct{}
		if self.ipv4Transport != nil {
			ipv4Notify = self.ipv4Transport.connectedMonitor.NotifyChannel()
		}
		var ipv6Notify <-chan struct{}
		if self.ipv6Transport != nil {
			ipv6Notify = self.ipv6Transport.connectedMonitor.NotifyChannel()
		}
		standbyNotify := self.standbyTransport.connectedMonitor.NotifyChannel()

		var timer <-chan time.Time
		var stopTimer func()
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()

			now := time.Now()
			pinnedConnected := self.pinnedConnectedWithLock()
			if pinnedConnected {
				if self.standbyActive {
					self.log.Infof("[t]standby transport stands down: a pinned transport connected\n")
					self.standbyTransport.SetEnabled(false)
					self.standbyActive = false
				}
				// the delay restarts from the moment the last pinned
				// transport disconnects
				self.standbyDueTime = time.Time{}
			} else {
				if self.standbyDueTime.IsZero() {
					// the pins were connected and are lost: the loss may be
					// every provider's at once, so the release spreads
					self.standbyDueTime = now.Add(self.standbyDelayAfterLoss())
				}
				if !self.standbyActive {
					if !now.Before(self.standbyDueTime) {
						self.log.Infof("[t]standby transport dials: no pinned transport connected for at least %s\n", self.settings.StandbyDelay)
						self.standbyTransport.SetEnabled(true)
						self.standbyActive = true
					} else if self.pinnedCannotConnectWithLock() {
						self.log.Infof("[t]standby transport dials: no pinned transport can connect (hostname does not resolve, or held)\n")
						self.standbyTransport.SetEnabled(true)
						self.standbyActive = true
					} else {
						t := time.NewTimer(self.standbyDueTime.Sub(now))
						timer = t.C
						stopTimer = func() { t.Stop() }
					}
				}
			}

			connected := self.connectedWithLock()
			if connected != self.lastConnected {
				self.lastConnected = connected
				self.connectedMonitor.NotifyAll()
			}
		}()

		if self.settings.runWaitForTest != nil {
			self.settings.runWaitForTest()
		}
		select {
		case <-self.ctx.Done():
			if stopTimer != nil {
				stopTimer()
			}
			return
		case <-ipv4Notify:
		case <-ipv6Notify:
		case <-standbyNotify:
		case <-timer:
		}
		if stopTimer != nil {
			stopTimer()
		}
	}
}

func (self *FamilyPlatformTransportGroup) pinnedConnectedWithLock() bool {
	return (self.ipv4Transport != nil && self.ipv4Transport.IsConnected()) ||
		(self.ipv6Transport != nil && self.ipv6Transport.IsConnected())
}

// pinnedCannotConnectWithLock reports whether no pinned transport can connect
// soon, which releases the standby before StandbyDelay: every configured
// pinned transport is held (sleeping without a path of its family, or idle
// under a contradicting Force) or its last dial failed because its hostname
// does not resolve. A pinned transport that is plain connecting, whatever
// its last error, keeps the delay.
func (self *FamilyPlatformTransportGroup) pinnedCannotConnectWithLock() bool {
	cannotConnect := func(transport *PlatformTransport) bool {
		if transport == nil {
			return true
		}
		switch transport.State() {
		case PlatformTransportStateSleeping, PlatformTransportStateIdlePolicy:
			return true
		case PlatformTransportStateConnecting:
			return transport.unresolvableHost()
		default:
			return false
		}
	}
	return cannotConnect(self.ipv4Transport) && cannotConnect(self.ipv6Transport)
}

func (self *FamilyPlatformTransportGroup) connectedWithLock() bool {
	return self.pinnedConnectedWithLock() || self.standbyTransport.IsConnected()
}

// Transports lists the live transports: v4, v6 (when configured) and standby.
func (self *FamilyPlatformTransportGroup) Transports() []*PlatformTransport {
	transports := []*PlatformTransport{}
	if self.ipv4Transport != nil {
		transports = append(transports, self.ipv4Transport)
	}
	if self.ipv6Transport != nil {
		transports = append(transports, self.ipv6Transport)
	}
	transports = append(transports, self.standbyTransport)
	return transports
}

func (self *FamilyPlatformTransportGroup) Ipv4Transport() *PlatformTransport {
	return self.ipv4Transport
}

func (self *FamilyPlatformTransportGroup) Ipv6Transport() *PlatformTransport {
	return self.ipv6Transport
}

func (self *FamilyPlatformTransportGroup) StandbyTransport() *PlatformTransport {
	return self.standbyTransport
}

// IsConnected reports whether any transport in the group has routes.
func (self *FamilyPlatformTransportGroup) IsConnected() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.connectedWithLock()
}

// ConnectedNotify closes on the next change of IsConnected. Capture it before
// reading IsConnected.
func (self *FamilyPlatformTransportGroup) ConnectedNotify() <-chan struct{} {
	return self.connectedMonitor.NotifyChannel()
}

// Status is the per-transport readout.
func (self *FamilyPlatformTransportGroup) Status() FamilyPlatformTransportGroupStatus {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	status := FamilyPlatformTransportGroupStatus{
		Standby:       self.standbyTransport.State(),
		StandbyActive: self.standbyActive,
	}
	if self.ipv4Transport != nil {
		status.HasIpv4 = true
		status.Ipv4 = self.ipv4Transport.State()
	}
	if self.ipv6Transport != nil {
		status.HasIpv6 = true
		status.Ipv6 = self.ipv6Transport.State()
	}
	return status
}

// SetAuth installs a new auth generation on every transport.
func (self *FamilyPlatformTransportGroup) SetAuth(auth *ClientAuth) {
	for _, transport := range self.Transports() {
		transport.SetAuth(auth)
	}
}

// Kick re-dials every transport now, as on a host network change.
func (self *FamilyPlatformTransportGroup) Kick() {
	for _, transport := range self.Transports() {
		transport.Kick()
	}
}

// IsWaitingForBudget reports whether the standby, the transport a policy
// replacement is bounded by, is blocked on the aggregate budget.
func (self *FamilyPlatformTransportGroup) IsWaitingForBudget() bool {
	return self.standbyTransport.IsWaitingForBudget()
}

// CanMakeBeforeBreakFrom pairs each transport with its counterpart in the
// group it replaces, so a policy migration keeps the old group alive until
// the new one connects without a second full working set escaping the budget.
// A group of one carrier that replaces a family group, as when its provider
// stops providing, may pair its carrier with a pinned transport it retires
// instead: the standby it replaces may never have claimed the budget
// (PlatformTransportSettings.AcquireH1ClaimWhileDisabled).
func (self *FamilyPlatformTransportGroup) CanMakeBeforeBreakFrom(previous *FamilyPlatformTransportGroup) bool {
	if self == nil || previous == nil {
		return true
	}
	if !self.standbyTransport.CanMakeBeforeBreakFrom(previous.standbyTransport) {
		hasPinned := self.ipv4Transport != nil || self.ipv6Transport != nil
		pairsPinned := func(pinned *PlatformTransport) bool {
			return pinned != nil && self.standbyTransport.CanMakeBeforeBreakFrom(pinned)
		}
		if hasPinned || !(pairsPinned(previous.ipv4Transport) || pairsPinned(previous.ipv6Transport)) {
			return false
		}
	}
	if self.ipv4Transport != nil && previous.ipv4Transport != nil &&
		!self.ipv4Transport.CanMakeBeforeBreakFrom(previous.ipv4Transport) {
		return false
	}
	if self.ipv6Transport != nil && previous.ipv6Transport != nil &&
		!self.ipv6Transport.CanMakeBeforeBreakFrom(previous.ipv6Transport) {
		return false
	}
	return true
}

// ClientLimitBackoff is the client limit hold every transport of the group
// shares (transport_client_limit.go).
func (self *FamilyPlatformTransportGroup) ClientLimitBackoff() *ClientLimitBackoff {
	return self.standbyTransport.clientLimitBackoff
}

// Close stops every transport and the owned strategies. It waits for no
// transport's workers, so a callback a transport runs may call it; a strategy's
// close waits only for its own context goroutine, which waits for nothing the
// group runs.
func (self *FamilyPlatformTransportGroup) Close() {
	self.cancel()
	for _, transport := range self.Transports() {
		transport.Close()
	}
	if self.ipv4Strategy != nil {
		self.ipv4Strategy.Close()
	}
	if self.ipv6Strategy != nil {
		self.ipv6Strategy.Close()
	}
}

// Done closes after the controller, every transport and the owned strategies
// have finished.
func (self *FamilyPlatformTransportGroup) Done() <-chan struct{} {
	return self.done
}

// CloseAndWait closes and joins, bounded by ctx. A callback a transport runs
// must not call it: the join would wait for that callback.
func (self *FamilyPlatformTransportGroup) CloseAndWait(ctx context.Context) error {
	self.Close()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-self.Done():
		return nil
	}
}

// resolveSingleControlUDPAddr is the one-address name path for the modes that
// wrap a single socket in packet translation. A pinned transport takes the
// first address of its family; a family-agnostic one keeps the strategy's
// existing single pick.
func (self *PlatformTransport) resolveSingleControlUDPAddr(ctx context.Context, address string) (*net.UDPAddr, error) {
	if self.pinned() {
		udpAddrs, err := self.clientStrategy.resolveControlUDPAddrs(ctx, address, self.ipFamily)
		if err != nil {
			return nil, err
		}
		return udpAddrs[0], nil
	}
	return self.clientStrategy.resolveControlUDPAddr(ctx, address)
}

// h3PacketConnWrapper adapts the socket of one dial for a translated mode. The
// plain mode uses the socket as is.
type h3PacketConnWrapper func(ctx context.Context, packetConn net.PacketConn) (net.PacketConn, error)

// False only in this package's tests (transport_public_dns_pump_test.go).
// The production pump hosts (publicDnsPumpHost: LegacyDnsPumpHost and
// WhodisDnsPumpHost, one of which is DefaultDnsPumpHost) are the operator's
// live public hosts, and no connect test may resolve or dial them. Production
// binaries never change this.
var dialPublicDnsPumpHost = true

// h3CarrierDestination is the unresolved host and ports one H3 carrier sends
// to, before any name resolution.
//
// It is the naming half of h3DialCandidates, split out because the extender
// path needs the NAME and the direct path needs the addresses. Sharing it is
// the point: the alt substitution (L4) and the dns port order (L2) are decided
// once, so a client that reaches the operator through an extender targets
// exactly the service a direct client would.
func (self *PlatformTransport) h3CarrierDestination(
	ptMode TransportMode,
	serverName string,
) (string, []int, error) {
	altHost, altPort := altUrlHostPort(self.settings.AltUrl)
	switch ptMode {
	case TransportModeH3Dns:
		dnsHost := serverName
		dnsPorts := []int{self.settings.DnsPort}
		if altHost != "" {
			// the dns carrier is alt's whodis listener, on 53 through the
			// router and on 4053 directly (L2)
			dnsHost = altHost
			dnsPorts = altDnsPorts(altPort, self.settings.DnsPort)
		}
		return dnsHost, dnsPorts, nil
	case TransportModeH3DnsPump:
		pumpServerName := strings.TrimSpace(self.settings.DnsPumpHost)
		dnsPorts := []int{self.settings.DnsPort}
		if pumpServerName == "" {
			// the pump host is only where this client's own pump packets go,
			// so it derives from the alt url rather than from a published
			// name of its own (L3)
			pumpServerName = altHost
			dnsPorts = altDnsPorts(altPort, self.settings.DnsPort)
		}
		if pumpServerName == "" {
			return "", nil, fmt.Errorf("H3 DNS pump host is empty")
		}
		if publicDnsPumpHost(pumpServerName) && !dialPublicDnsPumpHost {
			return "", nil, fmt.Errorf("package tests never dial the public H3 DNS pump host")
		}
		return pumpServerName, dnsPorts, nil
	default:
		h3Host := serverName
		h3Port := self.settings.H3Port
		if altHost != "" {
			h3Host = altHost
			if 0 < altPort {
				h3Port = altPort
			}
		}
		return h3Host, []int{h3Port}, nil
	}
}

// h3ExtenderDestination is where an extender should be asked to relay an H3
// carrier's datagrams, as a host and port the extender resolves itself.
//
// Unresolved on purpose. Resolving here would need working dns for the alt
// host on a client that may have none, which is half of what an extender is
// for, and it would hand the extender an ip literal -- which its destination
// whitelist, a list of operator name patterns, refuses outright.
//
// Empty when this strategy has a direct path, which leaves every ordinary
// client dialing exactly as before.
func (self *PlatformTransport) h3ExtenderDestination(
	ptMode TransportMode,
	serverName string,
) (*ExtenderConfig, string, error) {
	extenderConfig := self.clientStrategy.H3ExtenderConfig()
	if extenderConfig == nil {
		return nil, "", nil
	}
	// The pump goes where h3dns goes, the platform or alt host: the extender
	// resolves the name from its own egress, so the pump host's one role, the
	// client's own udp/53 destination, does not apply here, and a pump host
	// outside the space's names (WhodisDnsPumpHost) is one every extender's
	// destination allowlist (the space's host and its subdomains) refuses.
	// Both reach the same listener, and the datagrams are still the pump's
	// (h3DialCandidatesWithResolver).
	destinationMode := ptMode
	if ptMode == TransportModeH3DnsPump {
		destinationMode = TransportModeH3Dns
	}
	host, ports, err := self.h3CarrierDestination(destinationMode, serverName)
	if err != nil {
		return nil, "", err
	}
	if len(ports) == 0 {
		return nil, "", fmt.Errorf("H3 carrier has no destination port")
	}
	// One port, not the race: the extender reaches the destination from its
	// own egress, so the port the client would have had to try second is not
	// a censorship question any more. Ascending order puts 53 first, which is
	// what alt serves through the router.
	return extenderConfig, net.JoinHostPort(host, strconv.Itoa(ports[0])), nil
}

type h3TranslationReservationContextKey struct{}

func (self *PlatformTransport) acquireH3TranslationMemory(ctx context.Context) (*platformTransportBudgetReservation, error) {
	_, byteCount := boundedQuicPacketTranslationSettings()
	budget := self.settings.PlatformTransportBudget
	if budget == nil {
		budget = DefaultPlatformTransportBudget()
	}
	if nested, _ := ctx.Value(platformTransportNestedBudgetContextKey{}).(*PlatformTransportBudget); nested != nil {
		budget = nested
	}
	return (extenderQuicMemoryPolicy{budget: budget, byteCount: byteCount}).acquire(ctx)
}

// h3DialCandidates resolves the addresses one H3 connect attempt may dial, in
// dial order, and how their sockets are wrapped. A mode dials one address when
// a packet-connection factory owns the endpoint, and otherwise every resolved
// address: the pinned family only for a pinned transport, both families
// interleaved v6 first for a family-agnostic one (C6). The dns modes dial each
// of them on each of their ports, translating each socket.
func (self *PlatformTransport) h3DialCandidates(ctx context.Context, ptMode TransportMode, serverName string) ([]*net.UDPAddr, h3PacketConnWrapper, error) {
	return self.h3DialCandidatesWithResolver(ctx, ptMode, serverName, self.clientStrategy.resolveControlUDPAddrs)
}

// The runtime dialer consumes this progressive plan. The static list form
// remains for callers which explicitly need the complete inventory.
func (self *PlatformTransport) h3DialCandidatesProgressive(ctx context.Context, ptMode TransportMode, serverName string) ([]*net.UDPAddr, h3PacketConnWrapper, *udpDialCandidateSource, error) {
	var source *udpDialCandidateSource
	candidates, wrap, err := self.h3DialCandidatesWithResolver(ctx, ptMode, serverName,
		func(ctx context.Context, address string, ipFamily int) ([]*net.UDPAddr, error) {
			addrs, pending, err := self.clientStrategy.startControlUdpCandidates(ctx, address, ipFamily)
			source = pending
			return addrs, err
		})
	if err != nil {
		source.close()
		return nil, nil, nil, err
	}
	source.setPorts(candidates)
	return candidates, wrap, source, nil
}

// Both forms share carrier, pin, injected endpoint and wrapper policy.
func (self *PlatformTransport) h3DialCandidatesWithResolver(
	ctx context.Context,
	ptMode TransportMode,
	serverName string,
	resolve func(context.Context, string, int) ([]*net.UDPAddr, error),
) ([]*net.UDPAddr, h3PacketConnWrapper, error) {
	plain := func(_ context.Context, packetConn net.PacketConn) (net.PacketConn, error) {
		return packetConn, nil
	}
	translated := func(mode PacketTranslationMode, tldDial *dnsTldDial) h3PacketConnWrapper {
		return tldDial.wrap(func(attemptCtx context.Context, packetConn net.PacketConn) (net.PacketConn, error) {
			if err := attemptCtx.Err(); err != nil {
				return nil, err
			}
			ptSettings, _ := boundedQuicPacketTranslationSettings()
			ptSettings.DnsTlds = [][]byte{tldDial.tld}
			claim, preadmitted := attemptCtx.Value(h3TranslationReservationContextKey{}).(*platformTransportBudgetReservation)
			if !preadmitted {
				var err error
				claim, err = self.acquireH3TranslationMemory(attemptCtx)
				if err != nil {
					return nil, err
				}
			}
			// The connection cleanup owns the translated PacketConn. Keep its
			// encoder alive while cancellation closes QUIC gracefully; otherwise
			// the parent cancellation can discard the CONNECTION_CLOSE before
			// CloseWithError reaches the wire and leave a stale server route.
			translation, err := NewPacketTranslation(
				context.WithoutCancel(attemptCtx),
				mode,
				packetConn,
				ptSettings,
			)
			if err != nil {
				if !preadmitted {
					claim.Release()
				}
				return nil, err
			}
			// what QUIC reads reports to the dial's receive clock, the
			// lease's or its race attempt's (quic_dial_race.go)
			if preadmitted {
				return quicDialReceiveClockPacketConn(attemptCtx, translation), nil
			}
			return quicDialReceiveClockPacketConn(attemptCtx,
				&extenderBudgetPacketConn{PacketConn: translation, reservation: claim}), nil
		})
	}
	host, ports, err := self.h3CarrierDestination(ptMode, serverName)
	if err != nil {
		return nil, nil, err
	}
	// Through an extender the client does not resolve at all: it names the
	// destination and the extender resolves it from its own egress. One
	// candidate, because there is nothing to race -- the extender reaches
	// whichever address the name has.
	//
	// The wrapper still applies. A dns carrier's packets are dns-encoded by
	// this client and decoded by alt's whodis listener; the extender only
	// moves them, so the translation belongs on this side exactly as it does
	// on a direct dial.
	if _, extenderDestination, err := self.h3ExtenderDestination(ptMode, serverName); err != nil {
		return nil, nil, err
	} else if extenderDestination != "" {
		var wrap h3PacketConnWrapper = plain
		switch ptMode {
		case TransportModeH3Dns:
			wrap = translated(PacketTranslationModeDns, self.nextDnsTld(dnsTldPathRelayedListener))
		case TransportModeH3DnsPump:
			wrap = translated(PacketTranslationModeDnsPump, self.nextDnsTld(dnsTldPathRelayedListener))
		}
		return []*net.UDPAddr{extenderPlaceholderUDPAddr(ports[0])}, wrap, nil
	}
	switch ptMode {
	case TransportModeH3Dns:
		udpAddrs, err := self.resolveDnsCarrierAddrs(ctx, host, ports, resolve)
		if err != nil {
			return nil, nil, err
		}
		return udpAddrs, translated(PacketTranslationModeDns, self.nextDnsTld(dnsTldPathListener)), nil
	case TransportModeH3DnsPump:
		tldDial := self.nextDnsTld(dnsTldPathListener)
		lookupTime := time.Now()
		udpAddrs, err := self.resolveDnsCarrierAddrs(ctx, dnsPumpHostForTld(host, tldDial.tld), ports, resolve)
		if err != nil {
			if ctx.Err() == nil {
				// the pump host that goes with the tld has no address here:
				// the next dial takes the other one
				tldDial.unanswered(lookupTime)
			}
			return nil, nil, err
		}
		return udpAddrs, translated(PacketTranslationModeDnsPump, tldDial), nil
	default:
		// a move's targets, and a target a move left preferred, stand in for
		// the resolved addresses on the platform's own port, but only while
		// this carrier dials the platform host. A move redirects the platform
		// host's edges, never alt's: an alt url keeps the carrier dialing alt
		// exactly as it would, and the attempt dials no target
		// (resident_move.go)
		if override := moveDialOverrideFromContext(ctx); override.matches(serverName) && !self.h3AltRedirected() {
			udpAddrs := override.udpAddrs(self.ipFamily, self.settings.H3Port)
			if len(udpAddrs) == 0 {
				return nil, nil, errResidentMoveNoFamilyTarget
			}
			noteMoveDialOverrideUsed(ctx)
			if self.settings.H3PacketConnFactory != nil {
				// an injected endpoint is one socket with its own routing
				return udpAddrs[:1], plain, nil
			}
			return udpAddrs, plain, nil
		}
		address := net.JoinHostPort(host, strconv.Itoa(ports[0]))
		if self.settings.resolveH3AddrsForTest != nil {
			udpAddrs, err := self.settings.resolveH3AddrsForTest(ctx, address, self.ipFamily)
			return udpAddrs, plain, err
		}
		if self.settings.H3PacketConnFactory != nil {
			// an injected endpoint is one socket with its own routing, so it
			// is dialed to one address
			udpAddr, err := self.resolveSingleControlUDPAddr(ctx, address)
			if err != nil {
				return nil, nil, err
			}
			return []*net.UDPAddr{udpAddr}, plain, nil
		}
		udpAddrs, err := resolve(ctx, address, self.ipFamily)
		if err != nil {
			return nil, nil, err
		}
		return udpAddrs, plain, nil
	}
}

// resolveDnsCarrierAddrs is the candidate list of one dns carrier dial, in
// dial order (L2): every address of the host that the family pin and policy
// permit, on each port, 53 before 4053 where alt offers both, as the api's
// whodis dialer lists them (altDialCandidates). Each is a socket and a
// translation of its own, and they go through the same race the family dial
// uses, so a port or a family the network blackholes costs one stagger, or a
// stall where the budget admits one attempt, rather than a whole dial. Until
// 2026-12-03 the list was one address's ports, so a host whose v6 answered
// first on a network that blackholes v6 dialed v6 alone for the whole
// handshake bound. An injected endpoint is one socket with its own routing,
// so it is dialed to one address.
//
// The strategy resolver applies the network-space DoH policy before preserving
// the existing egress-aware fallback. The socket can be pinned while an OS name
// query still loops into this process's own tunnel. See egress_dial.go.
func (self *PlatformTransport) resolveDnsCarrierAddrs(
	ctx context.Context,
	host string,
	dnsPorts []int,
	resolve func(context.Context, string, int) ([]*net.UDPAddr, error),
) ([]*net.UDPAddr, error) {
	if len(dnsPorts) == 0 {
		return nil, fmt.Errorf("the H3 dns carrier has no port")
	}
	address := net.JoinHostPort(host, strconv.Itoa(dnsPorts[0]))
	var hostAddrs []*net.UDPAddr
	if self.settings.H3PacketConnFactory != nil {
		hostAddr, err := self.resolveSingleControlUDPAddr(ctx, address)
		if err != nil {
			return nil, err
		}
		hostAddrs = []*net.UDPAddr{hostAddr}
	} else {
		var err error
		hostAddrs, err = resolve(ctx, address, self.ipFamily)
		if err != nil {
			return nil, err
		}
	}
	return udpAddrsOnPorts(hostAddrs, dnsPorts), nil
}

// How one H3 dial of the mode races its candidates, each of which is bounded
// by the handshake timeout: a dns carrier's is a whodis race
// (quic_dial_race.go).
func (self *PlatformTransport) h3DialRaceSchedule(ptMode TransportMode, handshakeTimeout time.Duration) quicDialRaceSchedule {
	if isDnsTransportMode(ptMode) {
		return quicDialRaceSchedule{
			stagger:      self.settings.H3DnsRaceStagger,
			whodis:       true,
			stallTimeout: self.settings.H3DnsRaceStallTimeout,
			retryTimeout: handshakeTimeout,
		}
	}
	return quicDialRaceSchedule{stagger: self.settings.H3RaceStagger}
}

// dialH3 opens the socket for one address and completes the QUIC dial on it.
// confirm waits for the handshake to complete before reporting success, which
// a race needs: DialEarly may return as soon as cached 0-RTT parameters exist,
// before the peer has answered, and a blackholed family must not win on that.
// The returned attempt owns its socket, transport and connection.
//
// An address whose path the strategy's QUIC hold refuses is not dialed: the
// dial returns errQuicHeld before it takes a claim or opens a socket. Every
// attempt the hold admits reports what its handshake showed
// (quic_unanswered_hold.go).
func (self *PlatformTransport) dialH3(
	ctx context.Context,
	ptMode TransportMode,
	serverName string,
	udpAddr *net.UDPAddr,
	wrap h3PacketConnWrapper,
	tlsConfig *tls.Config,
	quicConfig *quic.Config,
	slowMultiple int,
	confirm bool,
) (*h3DialAttempt, error) {
	quicTicket, admitted := self.quicHoldAdmit(ctx, ptMode, udpAddr)
	if !admitted {
		return nil, errQuicHeld
	}
	// a return before the handshake's outcome is known says nothing; once the
	// dial has a connection, the handshake's watcher reports instead
	quicReportHandedOver := false
	defer func() {
		if !quicReportHandedOver {
			quicTicket.report(quicHandshakeInconclusive)
		}
	}()
	var translationClaim *platformTransportBudgetReservation
	if ptMode == TransportModeH3Dns || ptMode == TransportModeH3DnsPump {
		var err error
		translationClaim, err = self.acquireH3TranslationMemory(ctx)
		if err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, h3TranslationReservationContextKey{}, translationClaim)
	}
	claimTransferred := false
	defer func() {
		if !claimTransferred {
			translationClaim.Release()
		}
	}()
	packetConn, peerAddr, egressPinned, err := self.openH3PacketConn(ctx, ptMode, serverName, udpAddr)
	if err != nil {
		// A factory can return a usable endpoint together with an error.
		// Ownership transfers on every non-nil return, including this
		// rejected result.
		if packetConn != nil {
			packetConn.Close()
		}
		return nil, err
	}
	if packetConn == nil {
		return nil, fmt.Errorf("H3 packet connection factory returned nil")
	}
	// An extender dial has no local address for the peer: the name is resolved
	// at the extender. Its connection reports the peer it actually relays to,
	// and quic has to agree with that.
	relayed := peerAddr != nil
	if peerAddr == nil {
		peerAddr = udpAddr
	}
	attempt := &h3DialAttempt{
		udpAddr:                udpAddr,
		relayed:                relayed,
		translationReservation: translationClaim,
		packetConn: capPlatformPacketConn(
			packetConn,
			self.h3SocketReadBufferByteCount(),
			self.h3SocketWriteBufferByteCount(),
		),
		egressPinned: egressPinned,
	}
	claimTransferred = true
	success := false
	defer func() {
		if !success {
			attempt.close()
		}
	}()
	wrapped, err := wrap(ctx, attempt.packetConn)
	if err != nil {
		return nil, err
	}
	attempt.packetConn = wrapped

	// packetConn, not the host socket: an injected endpoint has no host
	// socket, and a packet translation reports the address of the one it wraps.
	self.log.Infof("[c]h3 connect to %v (%s) local=%v bound=%t\n", peerAddr, tlsConfig.ServerName, attempt.packetConn.LocalAddr(), egressPinned)

	// what this dial hears: its race and the h3 gate time its silence from here
	clock := quicDialReceiveClockFromContext(ctx)
	clock.launch()

	attempt.quicTransport = &quic.Transport{
		Conn: attempt.packetConn,
	}
	// per attempt: a race runs several dials against one config
	attemptTlsConfig := tlsConfig.Clone()
	attemptQuicConfig := quicConfig.Clone()
	handshakeAttempt := self.settings.H3QuicPacketStats.beginHandshakeAttempt()
	if handshakeAttempt != nil {
		handshakeAttempt.clock = clock
		attemptQuicConfig.Tracer = self.settings.H3QuicPacketStats.tracerForAttempt(handshakeAttempt)
	}
	attemptQuicConfig.SendNoRoomHook = carrierSendRoomHook(ctx)
	if self.settings.h3RetainedByteAccounting {
		installQuicSendFlightWithLimits(attemptQuicConfig, self.settings.h3SendFlightLimits())
	}
	var conn *quic.Conn
	if self.settings.h3RetainedByteAccounting {
		// Allow0RTT is a server acceptance option, not a client-send switch.
		// The retained-flight controller intentionally tracks only confirmed
		// 1-RTT ownership; Dial (not DialEarly) also avoids Retry requeueing
		// application roots outside that tracker on resumed connections.
		conn, err = attempt.quicTransport.Dial(ctx, peerAddr, attemptTlsConfig, attemptQuicConfig)
	} else {
		conn, err = attempt.quicTransport.DialEarly(ctx, peerAddr, attemptTlsConfig, attemptQuicConfig)
	}
	if err != nil {
		handshakeAttempt.finish(false)
		quicTicket.report(handshakeAttempt.outcome())
		if handshakeAttempt.sentWithoutResponse() {
			self.log.Infof(
				"[c]h3 handshake no response mode=%s sent_packets=%d pto=%d err=%s\n",
				ptMode,
				handshakeAttempt.sent.Load(),
				handshakeAttempt.pto.Load(),
				err,
			)
		}
		self.log.Infof("[c]h3 connect err = %s\n", err)
		return nil, err
	}
	attempt.conn = conn
	// DialEarly may return as soon as cached 0-RTT transport parameters
	// are available, before the peer has answered this connection. Keep
	// the attempt open until QUIC confirms the handshake or the connection
	// dies; otherwise an Initial blackhole after a 0-RTT dial is falsely
	// counted as a success and never reaches the no-response signal.
	//
	// The watch is the attempt's: it outlives the dial when the handshake
	// is still open, ends when the connection does, and the attempt's close,
	// which closes the connection, waits for it. It also makes the QUIC
	// hold's one report of the attempt (quicTicket).
	if handshakeAttempt != nil || quicTicket != nil {
		quicReportHandedOver = true
		watch := func() {
			handshakeComplete := conn.HandshakeComplete()
			select {
			case <-handshakeComplete:
				handshakeAttempt.finish(true)
				quicTicket.report(quicHandshakeAnswered)
			case <-conn.Context().Done():
				select {
				case <-handshakeComplete:
					// If both channels closed together, handshake completion wins.
					handshakeAttempt.finish(true)
					quicTicket.report(quicHandshakeAnswered)
				default:
					handshakeAttempt.finish(false)
					quicTicket.report(handshakeAttempt.outcome())
					if handshakeAttempt.sentWithoutResponse() {
						self.log.Infof(
							"[c]h3 handshake no response mode=%s sent_packets=%d pto=%d err=%s\n",
							ptMode,
							handshakeAttempt.sent.Load(),
							handshakeAttempt.pto.Load(),
							context.Cause(conn.Context()),
						)
					}
				}
			}
			if self.settings.h3HandshakeWatchExitForTest != nil {
				self.settings.h3HandshakeWatchExitForTest()
			}
		}
		handshakeWatchDone := make(chan struct{})
		attempt.handshakeWatchDone = handshakeWatchDone
		attempt.handshakeWatchJoinForTest = self.settings.h3HandshakeWatchJoinForTest
		go func() {
			defer close(handshakeWatchDone)
			watch()
		}()
	}
	if confirm {
		select {
		case <-conn.HandshakeComplete():
		case <-conn.Context().Done():
			return nil, fmt.Errorf("h3 handshake failed: %w", context.Cause(conn.Context()))
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	success = true
	return attempt, nil
}

// nextDnsTld takes the tld one dns carrier dial encodes with, from the
// settings' tlds in the strategy's order (transport_dns_tld.go), as the alt
// whodis dialer does.
func (self *PlatformTransport) nextDnsTld(path dnsTldPath) *dnsTldDial {
	return self.clientStrategy.dnsTlds().next(path, self.settings.DnsTlds)
}

// extenderPlaceholderUDPAddr stands in for the address an extender dial does
// not have, because the name is resolved at the extender rather than here.
//
// It is never dialed. dialH3 replaces it with the address the extender packet
// connection reports, so quic's notion of the peer matches what arrives.
func extenderPlaceholderUDPAddr(port int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4zero, Port: port}
}

package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/proxy"
	"syscall"
)

type DialContextFunction = func(ctx context.Context, network string, addr string) (net.Conn, error)
type DialTlsContextFunction = func(ctx context.Context, network string, addr string) (net.Conn, error)

// DialPacketContextFunction opens a packet connection to addr. The extender
// packet dial returns one of these so quic can run over a carrier that is
// itself a reliable stream (net_extender_datagram.go).
type DialPacketContextFunction = func(ctx context.Context, network string, addr string) (net.PacketConn, error)

// withConnWritePhaseDeadline bounds a synchronous connection write phase by
// the earlier of the caller deadline and its phase budget, and by the end of
// the caller's context (withConnPhaseDeadline).
func withConnWritePhaseDeadline(
	ctx context.Context,
	conn net.Conn,
	phaseTimeout time.Duration,
	write func() error,
) error {
	return withConnPhaseDeadline(ctx, conn.SetWriteDeadline, phaseTimeout, write)
}

// Runs phase, one synchronous exchange on a connection whose deadline
// setDeadline sets, until the earlier of the caller deadline and phaseTimeout
// (non-positive for none), or until ctx ends. A net.Conn's read or write in
// progress sees no context, so the end of ctx moves the deadline into the
// past: a dial whose owner closed would otherwise hold its connection and its
// memory for the rest of the phase's budget on a peer that went silent. The
// phase's own deadline is cleared before it returns. Without one the caller's
// stays, and once ctx ended the past one, which an error then says.
func withConnPhaseDeadline(
	ctx context.Context,
	setDeadline func(deadline time.Time) error,
	phaseTimeout time.Duration,
	phase func() error,
) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, hasDeadline := ctx.Deadline()
	if 0 < phaseTimeout {
		phaseDeadline := time.Now().Add(phaseTimeout)
		if !hasDeadline || phaseDeadline.Before(deadline) {
			deadline = phaseDeadline
			hasDeadline = true
		}
	}
	if hasDeadline {
		if err := setDeadline(deadline); err != nil {
			return err
		}
	}
	interrupted := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		setDeadline(time.Unix(1, 0))
	})
	defer func() {
		if !stopInterrupt() {
			<-interrupted
			resultErr = joinCancelError(ctx, resultErr)
			if resultErr == nil && !hasDeadline {
				resultErr = context.Cause(ctx)
			}
		}
		if !hasDeadline {
			return
		}
		clearErr := setDeadline(time.Time{})
		if resultErr == nil {
			resultErr = clearErr
		}
	}()
	return phase()
}

// The error of an exchange that failed with ctx canceled: the cancel is the
// caller's and not the peer's silence, so the error says it too.
func joinCancelError(ctx context.Context, err error) error {
	if err == nil || !errors.Is(ctx.Err(), context.Canceled) {
		return err
	}
	return errors.Join(err, ctx.Err(), context.Cause(ctx))
}

// writeConnPhaseWithDeadline writes the entire buffer within one bounded phase,
// handling legal short writes without dropping bytes.
func writeConnPhaseWithDeadline(
	ctx context.Context,
	conn net.Conn,
	buffer []byte,
	phaseTimeout time.Duration,
) error {
	return withConnWritePhaseDeadline(ctx, conn, phaseTimeout, func() error {
		for 0 < len(buffer) {
			n, err := conn.Write(buffer)
			if 0 < n {
				buffer = buffer[n:]
			}
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrShortWrite
			}
		}
		return nil
	})
}

func DefaultConnectSettings() *ConnectSettings {
	tlsConfig, err := DefaultTlsConfig()
	if err != nil {
		panic(err)
	}
	return &ConnectSettings{
		RequestTimeout:   15 * time.Second,
		ConnectTimeout:   15 * time.Second,
		TlsTimeout:       15 * time.Second,
		HandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:  90 * time.Second,
		KeepAliveTimeout: 5 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     5 * time.Second,
			Interval: 5 * time.Second,
			Count:    1,
		},

		ControlFamilyFirstHandshakeTimeout: 8 * time.Second,
		ControlFamilyRetryReserve:          5 * time.Second,

		AbortedDialRedialCount:   1,
		AbortedDialRedialTimeout: 2 * time.Second,

		QuicVersionPolicy: QuicVersionPolicyPreferV2,

		ExtenderFormatSettings:      DefaultExtenderFormatSettings(),
		ExtenderLimitedSettings:     DefaultExtenderLimitedSettings(),
		ExtenderDnsRaceStagger:      1 * time.Second,
		ExtenderDnsRaceStallTimeout: 2 * time.Second,

		DialPreferenceTimeout: 1 * time.Second,

		TlsConfig:                 tlsConfig,
		TlsClientHelloFingerprint: TlsClientHelloFingerprintChrome,
	}
}

type ConnectSettings struct {
	// Log, when set, is used for dial logging. nil resolves to
	// `DefaultLogger()`. `NewClientStrategy` propagates the strategy log
	// here when nil.
	Log Logger
	// The order a strategy's dns carriers take their tlds in
	// (transport_dns_tld.go), which NewClientStrategy sets on its own copy. Nil
	// outside a strategy: each dial then takes its first tld.
	dnsTldOrder *dnsTldOrder
	// DialControl, when set, runs on every socket the default dialer creates,
	// before it connects; the egress binding control runs after it. Not
	// applied to a host-supplied DialContextSettings dial.
	DialControl func(network string, address string, c syscall.RawConn) error

	RequestTimeout time.Duration
	// Bounds a connect: the tcp connect of the default dialer, and the whole of
	// a dial through ProxySettings -- the connect to the proxy, its negotiation
	// and its connect to the target -- so a proxy that stalls fails the dial as
	// an unanswered connect does. <= 0 does not bound it.
	ConnectTimeout   time.Duration
	TlsTimeout       time.Duration
	HandshakeTimeout time.Duration
	IdleConnTimeout  time.Duration
	KeepAliveTimeout time.Duration
	KeepAliveConfig  net.KeepAliveConfig

	// ControlFamilyFirstHandshakeTimeout bounds the FIRST tls handshake of a
	// control dial (dialControlTlsWithFamilyFallback) so that the retry over
	// the other address family has somewhere to run inside the caller's own
	// budget. It is what a stalled handshake hits instead of the caller's
	// deadline, and hitting it is what records a demotion.
	//
	// A FLOOR, not a fraction of the caller's budget. A fraction scales down
	// with the caller and turns a merely slow handshake into "this family is
	// blackholed" -- halving the platform control websocket's 5s gave the
	// first handshake 2.5s, which a congested mobile link reaches with a
	// pinned P-384 chain and nothing wrong. A fixed floor cannot do that: 8s
	// is more than the whole of `HandshakeTimeout`, and `HandshakeTimeout` is
	// the budget in which every shipping platform websocket dial already
	// completes a tcp connect, this same tls handshake AND an http upgrade.
	// A handshake past 8s is one this product already treats as failed
	// everywhere else.
	//
	// It is deliberately NOT `TlsTimeout`: at 15s it is at or above every
	// production caller's own budget, so nothing ever reaches it and the
	// retry never runs (see dialControlTlsWithFamilyFallback).
	//
	// <= 0 disables the bound; the first handshake then gets the caller's
	// whole remaining budget.
	ControlFamilyFirstHandshakeTimeout time.Duration

	// ControlFamilyRetryReserve is how much of the caller's budget must
	// remain AFTER a bounded first handshake before the bound is applied at
	// all. Below `ControlFamilyFirstHandshakeTimeout + ControlFamilyRetryReserve`
	// the first handshake is left unbounded, because a bound that produces a
	// timeout with no room to retry is strictly worse than no bound: it turns
	// a request that would have kept waiting into one that fails early.
	//
	// `HandshakeTimeout`'s 5s again, for the same reason: it is this
	// codebase's own statement of what a COMPLETE control dial needs, so a
	// retry given that much is given as much as a whole production websocket
	// dial gets.
	//
	// This is also what keeps the bound off the platform control websocket.
	// gorilla caps that dial context at `HandshakeTimeout`, and 5s is less
	// than 8s + 5s, so it is never bounded and its handshake tolerance is
	// untouched. It does not need its own retry: the demotion ledger is
	// process-global, so what the api path learns is already in force here.
	//
	// <= 0 disables the bound.
	ControlFamilyRetryReserve time.Duration

	// How many times a control dial, the tls dial of an api request or of a
	// platform transport, that this host aborted ("software caused connection
	// abort", ECONNABORTED) is dialed again (control_dial_abort.go). A phone
	// aborts the app's sockets as its vpn is established or torn down; the
	// abort says nothing about the destination, and the dial used to fail its
	// request outright. One: a second abort in a row is the dial's answer.
	// Non-positive dials nothing again.
	AbortedDialRedialCount int
	// How long a control dial this host aborted waits before it is dialed
	// again, so the redial goes out once the vpn is up, over the routing it
	// left. Two seconds: in the field each abort came within two seconds of
	// the vpn's establish. Non-positive dials again at once.
	AbortedDialRedialTimeout time.Duration

	// The QUIC versions the extender udp and dns carriers and the alt api
	// dialers offer (A13, net_quic_version.go). The zero value and an unknown
	// value offer version 2 first with version 1 behind it.
	QuicVersionPolicy QuicVersionPolicy

	// The extender protocol's limits (A3, net_extender.go), which the
	// extenders this client dials share. Nil takes
	// DefaultExtenderFormatSettings().
	ExtenderFormatSettings *ExtenderFormatSettings
	// How an extender dial takes a 429 (A12, net_extender.go): the most a
	// Retry-After is believed for. Nil takes DefaultExtenderLimitedSettings().
	ExtenderLimitedSettings *ExtenderLimitedSettings
	// ExtenderDnsRaceStagger is the delay between the ports one dial of an
	// extender's dns carrier races, 53 and 4053 in the order the extender's
	// record gives (EXTENDER.md L2, net_extender_dns_ports.go): the next port
	// launches one stagger after the last launch, beside the attempts out,
	// when the memory budget admits its claim. One second, as alt's whodis
	// races take (quic_dial_race.go): a dns carried handshake and the
	// extender's answer take about 0.2 to 1 s, so a healthy dial on the first
	// port is done before the next port is tried. A port the budget refuses
	// at the stagger never ends an attempt that is hearing from the extender.
	// Non-positive launches every port the budget admits at once.
	ExtenderDnsRaceStagger time.Duration
	// ExtenderDnsRaceStallTimeout is how long an attempt of that race may hear
	// nothing from the extender before it gives up its claim to a port the
	// budget refused. Two seconds: a healthy attempt hears the extender within
	// a round trip of its ClientHello and then every few paced responses, so
	// only a blackholed port stays silent that long. Non-positive never ends
	// an attempt for its silence: a refused port waits for an attempt to fail.
	ExtenderDnsRaceStallTimeout time.Duration

	// WebRtcExtenderCarrier, when set, is the dial side of the peer-to-peer
	// webrtc extender carrier (EXTENDER.md S, net_extender_webrtc.go): it
	// resolves an extender's exchange signaling by the identity key a
	// profile in ExtenderConnectModeWebRtc carries. Nil, the default, leaves
	// such a profile undialable; the owner that has signaling -- a device
	// with a client on the exchange, the operator's probe -- installs one.
	WebRtcExtenderCarrier *WebRtcExtenderCarrier

	TlsConfig *tls.Config

	// The tls client hello of the normal and resilient dialers
	// (net_tls_hello.go). Empty or `TlsClientHelloFingerprintChrome`, the
	// default, is a current Chrome hello through uTLS.
	// `TlsClientHelloFingerprintGo`, or any other value, restores Go's own
	// crypto/tls hello: the kill switch, should the Chrome hello be refused
	// somewhere. Either way a dial keeps its server name, certificate
	// verification, application protocols and timeouts. The extender, VLESS
	// and alt dialers, DoH and the streaming post keep their own hellos.
	TlsClientHelloFingerprint string

	// Holds the dials to its hosts, the platform's own servers, to a hybrid key
	// exchange (net_key_exchange.go). Nil, the default, holds none: the owner of
	// a network space sets it for the names of a platform that has the hybrid.
	KeyExchangePolicy *KeyExchangePolicy

	// Checks that the dials to its hosts, the platform's own servers, end at a
	// server key the pinned post-quantum roots certified (platform_auth.go).
	// Nil, the default, checks none: the owner of a network space sets it for
	// the platform's names, and only a PQ-on client asks.
	PlatformAuthPolicy *PlatformAuthPolicy

	ProxySettings *ProxySettings
	Resolver      *net.Resolver

	DialContextSettings *DialContextSettings

	// When set, names addresses that a stream dial of a host tries before it
	// resolves the name (net_dial_preference.go): a process that runs beside
	// a platform service prefers its own host's address of it. Nil, which
	// every app is, resolves every name.
	DialPreference DialPreference
	// How long a preferred address may take to connect before the dial
	// resolves the name. One second by default: a preferred address is on the
	// dialing host, where a connect takes well under a millisecond, so only
	// one that drops the dial reaches it. Non-positive leaves the dial's own
	// bounds.
	DialPreferenceTimeout time.Duration

	// DialNetworkHook, when set, is called at the top of DialContext with the
	// network string this dial will actually use -- AFTER controlDialNetwork
	// has resolved it -- and the address.
	//
	// Test seam only, and deliberately here rather than on the net.Dialer's
	// Control callback: Control only ever sees an already-family-specific
	// network string, so a hook there cannot distinguish a "tcp4" this seam
	// resolved from a "tcp4" the caller asked for, and cannot observe that
	// this seam was skipped entirely.
	DialNetworkHook func(network string, addr string)
}

// DialContextSettings carries the paired stream and packet egress seams used
// by headless hosts which must keep one logical client on one source identity.
// ConnectSettings consumes DialContext; higher-level carrier constructors copy
// PacketConnFactory into transports which own an unconnected UDP endpoint.
type DialContextSettings struct {
	DialContext DialContextFunction
	// Only Tun sets this diagnostic marker; other supplied dialers stay caller.
	dohTun bool
	// PacketConnFactory creates one unconnected UDP endpoint per carrier dial.
	// The caller owns and closes every non-nil endpoint, including one returned
	// alongside an error. Nil retains the platform's ordinary wildcard socket.
	PacketConnFactory func(context.Context) (net.PacketConn, error)
}

func (self *ConnectSettings) DialContext(ctx context.Context, network string, addr string) (net.Conn, error) {
	network, networkErr := controlDialNetwork(network, addr)
	if networkErr != nil {
		return nil, networkErr
	}
	if hook := self.DialNetworkHook; hook != nil {
		hook(network, addr)
	}
	// a move stands its target addresses in for the platform hostname
	// (resident_move.go). The hostname stays the TLS server name and the HTTP
	// host, which the layers above this one decided from it.
	moveOverride := moveDialOverrideFromContext(ctx)
	if !moveOverride.matches(addr) {
		moveOverride = nil
	}

	if self.ProxySettings != nil && isDatagramDialNetwork(network) {
		// a socks proxy carries streams only, and a socket of this host's would
		// send from this host, outside the proxy: a space whose egress is a
		// proxy dials udp only through the owner's packet endpoint, or not at
		// all (net_proxy_packet_path.go). This covers the exit nat's udp too.
		return self.dialProxiedPacket(ctx, network, addr)
	}

	var dialContext DialContextFunction

	hostDial := self.DialContextSettings != nil && self.DialContextSettings.DialContext != nil
	if hostDial {
		dialContext = self.DialContextSettings.DialContext
	} else {
		// a DialContextSettings with only a packet endpoint leaves the stream
		// dial to the proxy or this host
		netDialer := self.NetDialer()
		if self.ProxySettings != nil {
			// the proxy resolves names on its side; there is nothing to race
			dialContext = self.proxyDialContext(netDialer)
		} else {
			dialContext = self.raceDialContext(netDialer)
		}
	}

	var conn net.Conn
	var err error
	if moveOverride != nil {
		noteMoveDialOverrideUsed(ctx)
		conn, err = moveOverride.dialTargets(ctx, network, addr, dialContext)
	} else if conn = self.dialPreferred(ctx, network, addr, dialContext); conn == nil {
		conn, err = dialContext(ctx, network, addr)
	}
	if hostDial && err == nil {
		// NetDialer sets the sockets of every other dial as it opens them
		tcpSocketBufferFromContext(ctx).Apply(conn)
	}
	if log := loggerOrDefault(self.Log).V(2); log.Enabled() {
		if err == nil {
			log.Infof("[net]dial %s %s success\n", network, addr)
		} else {
			log.Infof("[net]dial %s %s err=%s\n", network, addr, err)
		}
	}
	return conn, err
}

// raceDialContext is the direct dial path: a hostname is resolved through the
// egress-aware resolver for the families the (already narrowed) network
// permits and its addresses are raced with DefaultDialFallbackDelay, v6
// first (see net_dial_race.go). An ip literal, or a datagram network, goes
// straight to the dialer: the former has no family choice left, the latter
// cannot be raced meaningfully.
//
// The dial reports its progress to the request-local observer
// (tun_dial_observation.go), as a DoH-resolved one does: a hostname's
// resolution, though not the connections the resolver itself makes, and the
// TCP of the target, a literal's as well as a raced one's.
func (self *ConnectSettings) raceDialContext(netDialer *net.Dialer) DialContextFunction {
	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || !isRaceableDialNetwork(network) || isIPLiteralDialAddr(host) || isZonedIPLiteralDialHost(host) {
			ctx, dial := observeTunStreamDial(ctx, network, netDialer.DialContext)
			return dial(ctx, network, addr)
		}
		observer := tunDialObserver(ctx)
		if observer != nil {
			observer(TunDialDnsStarted)
		}
		addrs, err := resolveDialAddrs(WithTunDialObserver(ctx, nil), dialResolver(self.Resolver), network, host)
		if err != nil {
			return nil, err
		}
		if observer != nil && ctx.Err() == nil {
			observer(TunDialDnsAnswered)
		}
		return dialHostPortRace(ctx, network, port, addrs, DefaultDialFallbackDelay, netDialer.DialContext)
	}
}

// isZonedIPLiteralDialHost catches the one literal shape isIPLiteralDialAddr
// does not: a scoped v6 literal ("fe80::1%en0"), which net.ParseIP rejects
// but a dialer accepts.
func isZonedIPLiteralDialHost(host string) bool {
	_, err := netip.ParseAddr(host)
	return err == nil
}

func (self *ConnectSettings) NetDialer() *net.Dialer {
	// egressDialer forces the physical egress interface on Windows so the
	// service's own connections never loop into the tunnel it provides (R1);
	// a no-op on other platforms and when no egress index is set.
	// egressAwareResolver is the other half of the same exclusion: a bound
	// socket is useless if the NAME the dial needs resolves through the OS
	// resolver, whose wire query (issued by svchost's DNS Client, not this
	// process) follows the tun default route to the tunnel's own resolver and
	// deadlocks behind the tunnel being built. See egress_dial.go.
	// FallbackDelay is explicit so any hostname dial that still reaches
	// the stdlib race (a caller-injected use of this dialer) paces its
	// families the same way raceDialContext does
	return tcpSocketBufferDialer(providerEgressDialer(egressDialer(&net.Dialer{
		Timeout:         self.ConnectTimeout,
		KeepAlive:       self.KeepAliveTimeout,
		KeepAliveConfig: self.KeepAliveConfig,
		FallbackDelay:   DefaultDialFallbackDelay,
		Resolver:        egressAwareResolver(self.Resolver),
		Control:         self.DialControl,
	})))
}

// The stream dial through ProxySettings over `forward`, bounded end to end by
// ConnectTimeout: the socks negotiation and the proxy's connect to the target
// otherwise wait as long as the caller's context does, and a caller such as
// the exit nat dials with a context that has no deadline, so a proxy that
// accepts and never answers would hold the dial for the life of the flow. The
// bound ends with the dial: the connection it returns has no deadline.
func (self *ConnectSettings) proxyDialContext(forward *net.Dialer) DialContextFunction {
	connectTimeout := self.ConnectTimeout
	proxySettings := self.ProxySettings
	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		if 0 < connectTimeout {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, connectTimeout)
			defer cancel()
		}
		var forwardConn net.Conn
		conn, err := proxySettings.NewDialContext(ctx, proxyForwardDialer(func(ctx context.Context, network string, addr string) (net.Conn, error) {
			conn, err := forward.DialContext(ctx, network, addr)
			forwardConn = conn
			return conn, err
		}))(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if conn == forwardConn {
			// an HTTP CONNECT tunnel is the connection to the proxy itself, which
			// closes one direction alone where a wrapped one can't
			return conn, nil
		}
		return &proxiedConn{Conn: conn, forwardConn: forwardConn}, nil
	}
}

// The dial of the connection to a proxy, as the proxy package takes it.
type proxyForwardDialer DialContextFunction

func (self proxyForwardDialer) DialContext(ctx context.Context, network string, addr string) (net.Conn, error) {
	return self(ctx, network, addr)
}

func (self proxyForwardDialer) Dial(network string, addr string) (net.Conn, error) {
	return self(context.Background(), network, addr)
}

// A connection through a proxy. The proxy package's own hides the connection to
// the proxy.
type proxiedConn struct {
	net.Conn
	// the connection to the proxy
	forwardConn net.Conn
}

// A proxy every stream dial of a ConnectSettings goes through. The zero
// Protocol is SOCKS5, as before Protocol existed; ProxyProtocolHttpConnect
// selects HTTP CONNECT (net_proxy_http.go). A dial through a proxy never
// falls back to a direct one.
type ProxySettings struct {
	Network string
	Address string
	Auth    *proxy.Auth
	// How the proxy is spoken to. Empty is ProxyProtocolSocks5.
	Protocol ProxyProtocol
}

// A dial through the proxy, bounded only by each dial's ctx.
func (self *ProxySettings) NewDialContext(ctx context.Context, forward proxy.Dialer) DialContextFunction {
	return self.newDialContext(forward, 0)
}

// The SOCKS5 dial, unchanged since before Protocol: bounded only by each
// dial's ctx.
func (self *ProxySettings) newSocks5DialContext(forward proxy.Dialer) DialContextFunction {
	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		proxyDialer, err := proxy.SOCKS5(
			self.Network,
			self.Address,
			self.Auth,
			forward,
		)
		if err != nil {
			return nil, err
		}

		var conn net.Conn
		if v, ok := proxyDialer.(proxy.ContextDialer); ok {
			conn, err = v.DialContext(ctx, network, addr)
		} else {
			conn, err = proxyDialer.Dial(network, addr)
		}
		if err != nil {
			return nil, err
		}
		return conn, nil
	}
}

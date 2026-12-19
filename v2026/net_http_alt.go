package connect

import (
	"context"
	"crypto/tls"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// net_http_alt.go -- the api's two alt dialers (EXTENDER.md L4).
//
// Alt serves the api over H3 on udp 443 and over the dns translation (whodis)
// on udp 4053, and on 53 through the router. Both dialers here reach it the
// same way: the alt host decides which addresses the packets go to, the
// request's own host name stays the sni, and the platform's verified tls
// config verifies the certificate exactly as a direct api dial does. Nothing
// about the request changes; only the path it takes.
//
// Both are api only. The platform transport reaches alt through its own H3
// modes (transport_family.go), so these dialers carry no websocket dialer at
// all and every websocket dial skips them.
//
// The addresses come from the strategy's own resolver -- the network space DoH
// cache when the host is protected, the egress-aware resolver otherwise -- for
// both families, and are raced happy eyeballs style when concurrent complete
// carrier claims fit. Otherwise alt h3's fallback waits for the teardown of
// the preceding attempt, which its stagger ends, and whodis's for the
// preceding attempt to fail or to stall: a whodis handshake hearing from alt
// is never ended for the next candidate (quic_dial_race.go). The whodis
// dialer races 53 before 4053, a second apart, so a network that passes
// public dns still reaches alt on the port the router forwards.

// The dialer priorities of L4: alt h3 runs after the tcp dialers (0 to 50) and
// before the extender carriers (100, 110, 120); alt whodis runs last, since it
// is the slowest path and the one that looks least like ordinary traffic. A
// race starts whodis late, once none of its other dialers has connected
// within AltWhodisLateStart, and a faster dialer's win never ends its
// handshake (a last-resort dialer, parallelEvalWithRouteHedge).
const (
	altH3DialerPriority     = 60
	altWhodisDialerPriority = 130
)

// The alt dialers' minimum weight, the same floor the resilient dialers carry:
// a path that is never chosen while direct tcp works must still be tried often
// enough to learn that it works when tcp stops.
const altDialerMinimumWeight = 0.25

// newAltDialers builds the two api-only alt dialers of one strategy (L4). None
// when no alt url is configured, which is every space that has not deployed
// alt yet. None either for a strategy whose egress is a proxy: both dialers are
// udp, and resolve the alt host on this host before they dial, so even through
// an endpoint the owner supplied they would look a name up outside the proxy
// (net_proxy_packet_path.go).
func newAltDialers(clientStrategy *ClientStrategy, settings *ClientStrategySettings) []*clientDialer {
	altHost, _ := altUrlHostPort(settings.AltUrl)
	if altHost == "" {
		return nil
	}
	if settings.ConnectSettings.ProxySettings != nil {
		return nil
	}
	dialers := []*clientDialer{}
	for _, altDialer := range []struct {
		description string
		priority    int
		whodis      bool
	}{
		{description: "alt h3", priority: altH3DialerPriority, whodis: false},
		{description: "alt whodis", priority: altWhodisDialerPriority, whodis: true},
	} {
		whodis := altDialer.whodis
		dialers = append(dialers, &clientDialer{
			description:   altDialer.description,
			createTime:    time.Now(),
			minimumWeight: altDialerMinimumWeight,
			priority:      altDialer.priority,
			// whodis starts late in a race, and is never ended for
			// another dialer's win (parallelEvalWithRouteHedge)
			lastResort: whodis,
			// no dialTlsContext: there is no websocket over alt from here
			httpClientFactory: func() *http.Client {
				return newAltHttpClient(clientStrategy, settings, whodis)
			},
			settings: settings,
		})
	}
	return dialers
}

// One alt dialer's api client: an http3 round tripper whose quic dial goes to
// the alt addresses while everything above it -- the request, the host header,
// the sni and the certificate verification -- stays the api's.
func newAltHttpClient(
	clientStrategy *ClientStrategy,
	settings *ClientStrategySettings,
	whodis bool,
) *http.Client {
	transport := &http3.Transport{
		MaxResponseHeaderBytes: altMaxHeaderBytes,
		// ServerName is left empty so http3 fills it from the request host,
		// which is the api name alt holds the certificate for (L1, L3)
		TLSClientConfig: newClientTlsConfig(settings.TlsConfig, nil),
		QUICConfig: &quic.Config{
			HandshakeIdleTimeout: settings.ConnectTimeout + settings.TlsTimeout,
			MaxIdleTimeout:       settings.IdleConnTimeout,
			// the size every QUIC path carries, as the platform carrier's:
			// quic-go's own 1280 doesn't fit a path with IPv6's least MTU,
			// and its Initials are all this size
			InitialPacketSize: H3InitialPacketByteCount,
		},
	}
	// streams stopped mid body while their answers wait for the body share
	// leave the turn's holder its window (net_http_body_ledger.go)
	clientStrategy.boundResponseBodyQuicStreamWindows(transport.QUICConfig)
	bounded := newAltQuicBoundedTransport(transport)
	transport.Dial = func(
		ctx context.Context,
		_ string,
		tlsConfig *tls.Config,
		quicConfig *quic.Config,
	) (*quic.Conn, error) {
		return clientStrategy.dialAltQuic(ctx, whodis, tlsConfig, quicConfig)
	}
	return &http.Client{
		Transport: bounded,
		Timeout:   settings.RequestTimeout,
	}
}

// dialAltQuic opens one quic connection to the alt host for an api request
// (L4). The alt host pairs with the server name the request presents, which
// http3 fills from the request host, so a request to a family api name goes
// to that family's alt name (altHostPortForServerName). The returned
// connection is owned by the http3 transport; the socket, the translation and
// the quic transport under it are released when it dies or when the strategy
// closes.
func (self *ClientStrategy) dialAltQuic(
	ctx context.Context,
	whodis bool,
	tlsConfig *tls.Config,
	quicConfig *quic.Config,
) (*quic.Conn, error) {
	policy := newExtenderQuicMemoryPolicy(ctx, &self.settings.ConnectSettings)
	serverName := ""
	if tlsConfig != nil {
		serverName = tlsConfig.ServerName
	}
	// the api name travels encrypted while the ECH store plans it
	// (net_ech.go); the dial's outcome keeps the edge's retry configs
	tlsConfig, observeEch := self.settings.EchConfigStore.quicTlsConfig(tlsConfig)
	candidates, source, err := self.altDialCandidatesProgressive(ctx, whodis, serverName)
	if err != nil {
		return nil, err
	}
	wrap := func(_ context.Context, packetConn net.PacketConn) (net.PacketConn, error) {
		return packetConn, nil
	}
	if whodis {
		tld := altDnsTld(self.settings)
		ptSettings := policy.packetTranslationSettings()
		ptSettings.Log = self.settings.ConnectSettings.Log
		ptSettings.DnsTlds = [][]byte{tld}
		wrap = altWhodisPacketConnWrapper(ptSettings)
	}
	dial := func(attemptCtx context.Context, udpAddr *net.UDPAddr) (*h3DialAttempt, error) {
		return self.dialAltQuicUnderHold(whodis, udpAddr, quicConfig, func(attemptQuicConfig *quic.Config) (*h3DialAttempt, error) {
			return dialAltQuicAttempt(
				attemptCtx,
				&self.settings.ConnectSettings,
				udpAddr,
				wrap,
				tlsConfig,
				attemptQuicConfig,
				policy,
			)
		})
	}
	// whodis races its ports and families as a dns carrier does: no attempt
	// hearing from alt is ended for the next (quic_dial_race.go)
	schedule := quicDialRaceSchedule{stagger: self.settings.AltH3RaceStagger}
	if whodis {
		schedule = quicDialRaceSchedule{
			stagger:      self.settings.AltWhodisRaceStagger,
			whodis:       true,
			stallTimeout: self.settings.AltWhodisRaceStallTimeout,
			retryTimeout: quicConfig.HandshakeIdleTimeout,
		}
	}
	// a candidate whose path the QUIC hold refuses takes no claim
	if hold := self.quicHold(); hold != nil {
		schedule.quicHold = &quicRaceHold{hold: hold, dns: whodis, asker: quicAltHoldAsker(whodis)}
	}
	var attempt *h3DialAttempt
	if len(candidates) == 1 && source == nil && !whodis {
		attempt, err = dial(ctx, candidates[0])
	} else {
		attempt, err = raceAltQuicDialProgressive(ctx, candidates, source, policy, schedule, func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
			return self.dialAltQuicUnderHold(whodis, address, quicConfig, func(attemptQuicConfig *quic.Config) (*h3DialAttempt, error) {
				return dialAltQuicAttemptWithReservation(ctx, &self.settings.ConnectSettings, address, wrap, tlsConfig, attemptQuicConfig, policy, claim)
			})
		})
	}
	observeEch(err)
	if err != nil {
		return nil, err
	}
	conn := attempt.conn
	if err := self.settings.KeyExchangePolicy.Check(serverName, conn.ConnectionState().TLS.CurveID); err != nil {
		attempt.close()
		return nil, err
	}
	go HandleError(func() {
		select {
		case <-conn.Context().Done():
		case <-self.ctx.Done():
		}
		attempt.close()
	})
	return conn, nil
}

// One alt attempt to udpAddr under the strategy's QUIC hold
// (quic_unanswered_hold.go): errQuicHeld, with no socket, while the hold
// refuses its path, which it does only while a carrier of the strategy's
// transports that ranks at least as high carries (quicAltHoldAsker), and
// otherwise `dial` with a quic config that counts the attempt's packets, whose
// outcome it reports. Dial, not DialEarly, so a returned connection has
// completed its handshake.
func (self *ClientStrategy) dialAltQuicUnderHold(
	whodis bool,
	udpAddr *net.UDPAddr,
	quicConfig *quic.Config,
	dial func(attemptQuicConfig *quic.Config) (*h3DialAttempt, error),
) (*h3DialAttempt, error) {
	ticket, admitted := self.quicHold().admit(newQuicPath(udpAddr, whodis), quicAltHoldAsker(whodis), nil)
	if !admitted {
		return nil, errQuicHeld
	}
	if ticket == nil {
		return dial(quicConfig)
	}
	// the handshake's counts alone are read (its outcome); the dial's send
	// flight hears the established connection from its send flight hook, not
	// from this trace (installQuicSendFlight)
	packetStats := &H3QuicPacketStats{HandshakeOnly: true}
	handshakeAttempt := packetStats.beginHandshakeAttempt()
	attemptQuicConfig := quicConfig.Clone()
	attemptQuicConfig.Tracer = packetStats.tracerForAttempt(handshakeAttempt)
	attempt, err := dial(attemptQuicConfig)
	if err != nil {
		ticket.report(handshakeAttempt.outcome())
		return nil, err
	}
	ticket.report(quicHandshakeAnswered)
	return attempt, nil
}

// The addresses one alt dial may use, in dial order (L2, L4): every address of
// the alt host that the family pin and the family policy permit, v6 first
// interleaved, on each carrier port -- 53 before 4053 for whodis. One
// resolution serves every port. This is the alt url's own host, which a
// request presenting no family name of its space is sent to.
func (self *ClientStrategy) altDialCandidates(
	ctx context.Context,
	whodis bool,
) ([]*net.UDPAddr, error) {
	return self.altDialCandidatesWithResolver(ctx, whodis, "", self.resolveControlUDPAddrs)
}

// A runtime dial retains late-family candidates without holding its first
// socket. Each family expands over the same configured carrier-port order.
// `serverName` is the name the request presents, which picks the alt host.
func (self *ClientStrategy) altDialCandidatesProgressive(
	ctx context.Context,
	whodis bool,
	serverName string,
) ([]*net.UDPAddr, *udpDialCandidateSource, error) {
	var source *udpDialCandidateSource
	candidates, err := self.altDialCandidatesWithResolver(ctx, whodis, serverName,
		func(ctx context.Context, address string, ipFamily int) ([]*net.UDPAddr, error) {
			addrs, pending, err := self.startControlUdpCandidates(ctx, address, ipFamily)
			source = pending
			return addrs, err
		})
	if err != nil {
		source.close()
		return nil, nil, err
	}
	source.setPorts(candidates)
	return candidates, source, nil
}

// Shared destination/pin/port policy for complete-list and progressive callers.
// The destination is the alt host that pairs with `serverName` (L3), which
// for a family name is that family's alt name: its addresses are of the one
// family, so the request cannot cross to the other even from a strategy with
// no family pin, as the extender activation's is.
func (self *ClientStrategy) altDialCandidatesWithResolver(
	ctx context.Context,
	whodis bool,
	serverName string,
	resolve func(context.Context, string, int) ([]*net.UDPAddr, error),
) ([]*net.UDPAddr, error) {
	altHost, altPort := altHostPortForServerName(self.settings.AltUrl, serverName)
	if altHost == "" {
		return nil, fmt.Errorf("the alt url names no host")
	}
	ports := []int{altPort}
	if whodis {
		ports = altDnsPorts(altPort, DefaultDnsPort)
	} else if altPort <= 0 {
		ports = []int{DefaultAltH3Port}
	}
	// a family-pinned strategy dials alt on its family only: an api call that
	// crossed the other family would prove the wrong address to the operator
	udpAddrs, err := resolve(
		ctx,
		net.JoinHostPort(altHost, strconv.Itoa(ports[0])),
		self.settings.ipFamily,
	)
	if err != nil {
		return nil, err
	}
	candidates := udpAddrsOnPorts(udpAddrs, ports)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("the alt host resolved no address")
	}
	return candidates, nil
}

// The whodis dialer's packet conn: the dns translation over the attempt's
// socket, reporting what QUIC reads to the receive clock of the race that
// launched the attempt (quic_dial_race.go).
func altWhodisPacketConnWrapper(ptSettings *PacketTranslationSettings) h3PacketConnWrapper {
	return func(attemptCtx context.Context, packetConn net.PacketConn) (net.PacketConn, error) {
		// the cleanup owns the translation; keep its encoder alive while
		// cancellation closes quic gracefully, exactly as the platform dns
		// carrier does
		translation, err := NewPacketTranslation(
			context.WithoutCancel(attemptCtx),
			PacketTranslationModeDns,
			packetConn,
			ptSettings,
		)
		if err != nil {
			return nil, err
		}
		return quicDialReceiveClockPacketConn(attemptCtx, translation), nil
	}
}

// The encoding tld of the whodis dialer, one at random per dial as the
// platform dns carrier picks one. The connect default when the settings name
// none.
func altDnsTld(settings *ClientStrategySettings) []byte {
	if 0 < len(settings.DnsTlds) {
		return settings.DnsTlds[mathrand.IntN(len(settings.DnsTlds))]
	}
	return []byte(DefaultDnsTld)
}

// dialAltQuicAttempt opens the endpoint for one candidate address, wraps it for
// the carrier and completes the quic dial on it. The returned attempt owns its
// socket, translation, transport and connection, so one close releases all of
// them. Dial rather than DialEarly: a race must not be won by cached 0-RTT
// parameters before the peer has answered.
func dialAltQuicAttempt(
	ctx context.Context,
	connectSettings *ConnectSettings,
	udpAddr *net.UDPAddr,
	wrap h3PacketConnWrapper,
	tlsConfig *tls.Config,
	quicConfig *quic.Config,
	policy extenderQuicMemoryPolicy,
) (*h3DialAttempt, error) {
	reservation, err := policy.acquire(ctx)
	if err != nil {
		return nil, err
	}
	return dialAltQuicAttemptWithReservation(ctx, connectSettings, udpAddr, wrap, tlsConfig, quicConfig, policy, reservation)
}

func dialAltQuicAttemptWithReservation(
	ctx context.Context,
	connectSettings *ConnectSettings,
	udpAddr *net.UDPAddr,
	wrap h3PacketConnWrapper,
	tlsConfig *tls.Config,
	quicConfig *quic.Config,
	policy extenderQuicMemoryPolicy,
	reservation *platformTransportBudgetReservation,
) (*h3DialAttempt, error) {
	// the same endpoint policy the extender carriers use: an injected factory
	// wins, so a headless host keeps one source identity, and otherwise the
	// wildcard of the destination's family
	packetConn, err := openExtenderPacketConn(ctx, connectSettings, udpAddr)
	if err != nil {
		// ownership transfers for every non-nil result, including a rejected
		// one
		if packetConn != nil {
			packetConn.Close()
		}
		reservation.Release()
		return nil, err
	}
	if packetConn == nil {
		reservation.Release()
		return nil, fmt.Errorf("alt packet connection factory returned nil")
	}
	attempt := &h3DialAttempt{
		udpAddr:           udpAddr,
		packetConn:        packetConn,
		budgetReservation: reservation,
	}
	success := false
	defer func() {
		if !success {
			attempt.close()
		}
	}()
	// bind to the physical egress interface so an api dial never loops into
	// the tunnel this process provides (R1); a no-op off windows and when no
	// egress index is set. a bind failure is not fatal, and the log line is
	// where an unpinned socket becomes visible. an injected endpoint is the
	// embedder's, with its own binding, so it is left alone
	injectedPacketConn := connectSettings.DialContextSettings != nil &&
		connectSettings.DialContextSettings.PacketConnFactory != nil
	if udpConn, ok := packetConn.(*net.UDPConn); ok && !injectedPacketConn {
		if bindErr := applyEgress(udpConn); bindErr != nil {
			loggerOrDefault(connectSettings.Log).Infof(
				"[net]alt egress bind failed, the api connection may loop into the tunnel: %s\n",
				bindErr,
			)
		}
	}
	attempt.packetConn = capPlatformPacketConn(packetConn, policy.readBufferByteCount, policy.writeBufferByteCount)
	wrapped, err := wrap(ctx, attempt.packetConn)
	if err != nil {
		return nil, err
	}
	attempt.packetConn = wrapped

	attempt.quicTransport = &quic.Transport{
		Conn: attempt.packetConn,
	}
	// per attempt: a race runs several dials against one config
	boundedQuicConfig := quicConfig.Clone()
	policy.boundReceiveConfig(boundedQuicConfig)
	// the version offer is the dial's whatever template http3 handed down,
	// so no alt attempt stays on the decryptable version 1 Initial (A13)
	boundedQuicConfig.Versions = connectSettings.QuicVersionPolicy.Versions()
	installQuicSendFlight(boundedQuicConfig)
	conn, err := attempt.quicTransport.Dial(ctx, udpAddr, tlsConfig.Clone(), boundedQuicConfig)
	if err != nil {
		return nil, err
	}
	attempt.conn = conn
	quicSendFlightForConn(conn).bind(conn)
	success = true
	return attempt, nil
}

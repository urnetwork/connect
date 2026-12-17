package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A placement that offers fixed targets with fixed fallbacks and records what
// it was told. It implements the fallback methods without naming their
// interface.
type testFallbackPlacement struct {
	testPlatformPlacement
	fallbackLock sync.Mutex
	fallbackIps  []netip.Addr
	fellBackIps  []netip.Addr
	fellBackErrs []error
}

func newTestFallbackPlacement(targetIp netip.Addr, fallbackIps ...netip.Addr) *testFallbackPlacement {
	return &testFallbackPlacement{
		testPlatformPlacement: testPlatformPlacement{
			targetIps: []netip.Addr{targetIp},
		},
		fallbackIps: fallbackIps,
	}
}

func (self *testFallbackPlacement) PlatformPlacementFallbacks(host string, targetIps []netip.Addr) []netip.Addr {
	self.fallbackLock.Lock()
	defer self.fallbackLock.Unlock()
	return slices.Clone(self.fallbackIps)
}

func (self *testFallbackPlacement) PlatformPlacementFellBack(host string, targetIps []netip.Addr, err error) {
	self.fallbackLock.Lock()
	defer self.fallbackLock.Unlock()
	self.fellBackIps = append(self.fellBackIps, targetIps...)
	self.fellBackErrs = append(self.fellBackErrs, err)
}

func (self *testFallbackPlacement) fellBack() ([]netip.Addr, []error) {
	self.fallbackLock.Lock()
	defer self.fallbackLock.Unlock()
	return slices.Clone(self.fellBackIps), slices.Clone(self.fellBackErrs)
}

// A dial seam over several test servers: each address goes to its route's
// server, fails with its route's error, or hangs until its dial ends.
type testFallbackDialSeam struct {
	stateLock sync.Mutex
	// dial address to the server that answers it
	servers map[string]string
	// dial address to the error its dial returns
	errs map[string]error
	// dial addresses that never answer
	hangs map[string]bool
	// dial addresses that answer late
	delays    map[string]time.Duration
	addresses []string
}

func newTestFallbackDialSeam() *testFallbackDialSeam {
	return &testFallbackDialSeam{
		servers: map[string]string{},
		errs:    map[string]error{},
		hangs:   map[string]bool{},
		delays:  map[string]time.Duration{},
	}
}

func (self *testFallbackDialSeam) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	server, err, hang, delay := func() (string, error, bool, time.Duration) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.addresses = append(self.addresses, address)
		return self.servers[address], self.errs[address], self.hangs[address], self.delays[address]
	}()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if 0 < delay {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}
	if server == "" {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("test: no route to this address")}
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", server)
}

func (self *testFallbackDialSeam) dialed() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.addresses)
}

func (self *testFallbackDialSeam) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.addresses = nil
}

// A TLS server that answers every request with one status.
func newTestRefusingServer(t *testing.T, certPem []byte, keyPem []byte, statusCode int, header http.Header) string {
	t.Helper()
	certificate, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		for name, values := range header {
			w.Header()[name] = values
		}
		w.WriteHeader(statusCode)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// A TLS server that takes framed (h1+) upgrades, as the platform's do, and
// reports each connection.
func newTestFramedServer(t *testing.T, certPem []byte, keyPem []byte) (string, chan net.Conn) {
	t.Helper()
	certificate, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	framed := make(chan net.Conn, 16)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := AcceptFramedUpgrade(w, request, H1FramerProtocol, time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		framed <- conn
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), framed
}

// A listener that accepts and never speaks: a stalled handshake.
func newTestSilentServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var connLock sync.Mutex
	conns := []net.Conn{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				connLock.Lock()
				defer connLock.Unlock()
				conns = append(conns, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		<-done
		connLock.Lock()
		defer connLock.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
	})
	return listener.Addr().String()
}

// A listener that accepts at once and carries each connection to `address`
// after `delay`: a slow handshake.
func newTestSlowServer(t *testing.T, address string, delay time.Duration) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	relay := func(conn net.Conn) {
		defer conn.Close()
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		serverConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err != nil {
			return
		}
		defer serverConn.Close()
		stop := context.AfterFunc(ctx, func() {
			conn.Close()
			serverConn.Close()
		})
		defer stop()
		workers.Add(1)
		go func() {
			defer workers.Done()
			io.Copy(serverConn, conn)
			serverConn.Close()
		}()
		io.Copy(conn, serverConn)
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				relay(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		cancel()
		workers.Wait()
	})
	return listener.Addr().String()
}

// The edge certificate of the fallback tests, and the pool that trusts it.
func newTestFallbackCertificate(t *testing.T, host string) (certPem []byte, keyPem []byte, roots *x509.CertPool) {
	t.Helper()
	certPem, keyPem, err := selfSign([]string{host}, "placement-test", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPem) {
		t.Fatal("could not add the test certificate root")
	}
	return certPem, keyPem, roots
}

// An H1 transport placed by `placement`, whose dials go through `seam`. The
// strategy dials with one dialer, so each dial attempt is one address list.
func newTestFallbackTransport(
	t *testing.T,
	ctx context.Context,
	roots *x509.CertPool,
	seam *testFallbackDialSeam,
	placement PlatformPlacement,
	apply func(settings *PlatformTransportSettings),
) (*PlatformTransport, *ResidentMoveTracker) {
	t.Helper()
	strategySettings := testMoveStrategySettings(roots, seam.dial)
	// longer than any test: an attempt that only ends with the strategy's
	// budget would not answer in time
	strategySettings.RequestTimeout = 30 * time.Second
	strategySettings.ConnectTimeout = 30 * time.Second
	strategy := NewClientStrategy(ctx, strategySettings)
	t.Cleanup(strategy.Close)

	tracker := NewResidentMoveTracker()
	settings := testingPlatformTransportSettings()
	settings.Placement = placement
	settings.ResidentMoveTracker = tracker
	if apply != nil {
		apply(settings)
	}
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		NewRouteManager(ctx, "placement-fallback"),
		"wss://"+testMoveHost,
		testingFamilyAuth(),
		TransportModeH1,
		settings,
	)
	t.Cleanup(func() {
		transport.Close()
	})
	return transport, tracker
}

func waitTestFellBack(t *testing.T, placement *testFallbackPlacement) ([]netip.Addr, error) {
	t.Helper()
	if !waitForCondition(10*time.Second, func() bool {
		_, errs := placement.fellBack()
		return 0 < len(errs)
	}) {
		t.Fatal("the placement was not told that the dial fell back")
	}
	targetIps, errs := placement.fellBack()
	if len(errs) != 1 {
		t.Fatalf("the placement was told %d times, want once", len(errs))
	}
	return targetIps, errs[0]
}

// A placed edge that refuses the connect costs the dial nothing: the same
// attempt reaches the fallback, without the strategy's request timeout, a
// backoff or the name. The client keeps the fallback and returns to it without
// asking, and the placement learns which target failed and how. Without the
// fallback the strategy dials the refusing edge again and again until its
// request timeout, thirty seconds here, and then resolves the name.
func TestPlatformTransportPlacementRefusalReachesTheFallbackInOneDial(t *testing.T) {
	server := newTestMoveH1Server(t, testMoveHost)
	seam := newTestFallbackDialSeam()
	targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
	fallbackAddress := testMoveTargetAddress(testMoveTargetIpv4Other)
	seam.errs[targetAddress] = syscall.ECONNREFUSED
	seam.servers[fallbackAddress] = server.address
	seam.servers[testMoveHostAddress()] = server.address
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
	_, tracker := newTestFallbackTransport(t, ctx, server.roots, seam, placement, nil)

	first := receiveTestMoveValue(t, server.requests, "the fallback was not reached")
	if first.host != testMoveHost {
		t.Fatalf("HTTP host = %q, want %q", first.host, testMoveHost)
	}
	if serverName := receiveTestMoveValue(t, server.serverNames, "no client hello"); serverName != testMoveHost {
		t.Fatalf("TLS server name = %q, want %q", serverName, testMoveHost)
	}
	if got, want := seam.dialed(), []string{targetAddress, fallbackAddress}; !slices.Equal(got, want) {
		t.Fatalf("dials = %v, want the target and then the fallback, once each", got)
	}
	targetIps, err := waitTestFellBack(t, placement)
	if !slices.Equal(targetIps, []netip.Addr{testMoveTargetIpv4}) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("fell back from %v with %v, want the target's refusal", targetIps, err)
	}
	if got := placement.failed(); 0 < len(got) {
		t.Fatalf("a dial that connected reported failed addresses %v", got)
	}
	if got := tracker.placedTargetIps(testMoveHost, 0, time.Now()); !slices.Equal(got, []netip.Addr{testMoveTargetIpv4Other}) {
		t.Fatalf("kept placement = %v, want the fallback", got)
	}
	if !tracker.TargetFailedWithin(testMoveTargetIpv4, time.Minute, time.Now()) {
		t.Fatal("the refusing target is not held")
	}

	seam.reset()
	first.conn.Close()
	receiveTestMoveValue(t, server.requests, "the reconnect did not reach the kept fallback")
	if got := seam.dialed(); slices.ContainsFunc(got, func(address string) bool { return address != fallbackAddress }) {
		t.Fatalf("reconnect dials = %v, want the kept fallback only", got)
	}
	if got := placement.asked(); len(got) != 1 {
		t.Fatalf("placement asked %d times, want once", len(got))
	}
}

// A preference a move left for an edge the placement names fallbacks for, as a
// drain leaves for the edge the client was on, reaches the fallback the same
// way. It is dropped, and the client keeps the fallback.
func TestPlatformTransportMovePreferenceReachesThePlacementsFallback(t *testing.T) {
	server := newTestMoveH1Server(t, testMoveHost)
	seam := newTestFallbackDialSeam()
	targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
	fallbackAddress := testMoveTargetAddress(testMoveTargetIpv4Other)
	seam.errs[targetAddress] = syscall.ECONNREFUSED
	seam.servers[fallbackAddress] = server.address
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// the placement would answer another edge; the preference outranks it
	placement := newTestFallbackPlacement(netip.MustParseAddr("203.0.113.30"), testMoveTargetIpv4Other)
	tracker := NewResidentMoveTracker()
	tracker.preferTargets(testMoveHost, []netip.Addr{testMoveTargetIpv4}, time.Now().Add(time.Hour))
	newTestFallbackTransport(t, ctx, server.roots, seam, placement, func(settings *PlatformTransportSettings) {
		settings.ResidentMoveTracker = tracker
	})

	receiveTestMoveValue(t, server.requests, "the fallback was not reached")
	if got, want := seam.dialed(), []string{targetAddress, fallbackAddress}; !slices.Equal(got, want) {
		t.Fatalf("dials = %v, want the preferred edge and then the fallback, once each", got)
	}
	if targetIps, err := waitTestFellBack(t, placement); !slices.Equal(targetIps, []netip.Addr{testMoveTargetIpv4}) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("fell back from %v with %v, want the preferred edge's refusal", targetIps, err)
	}
	if got := tracker.preferredTargetIps(testMoveHost, 0, time.Now()); 0 < len(got) {
		t.Fatalf("the failed preference is kept: %v", got)
	}
	if got := tracker.placedTargetIps(testMoveHost, 0, time.Now()); !slices.Equal(got, []netip.Addr{testMoveTargetIpv4Other}) {
		t.Fatalf("kept placement = %v, want the fallback", got)
	}
	if got := placement.asked(); 0 < len(got) {
		t.Fatalf("the placement was asked for %v under a move preference", got)
	}
}

// A target that connects is the only address dialed, and nothing is reported.
func TestPlatformTransportPlacementNeverDialsAFallbackItDoesNotNeed(t *testing.T) {
	server := newTestMoveH1Server(t, testMoveHost)
	seam := newTestFallbackDialSeam()
	targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
	seam.servers[targetAddress] = server.address
	seam.servers[testMoveTargetAddress(testMoveTargetIpv4Other)] = server.address
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
	transport, tracker := newTestFallbackTransport(t, ctx, server.roots, seam, placement, nil)

	receiveTestMoveValue(t, server.requests, "the target was not reached")
	if !waitForCondition(10*time.Second, transport.IsConnected) {
		t.Fatal("the transport did not connect")
	}
	if got := seam.dialed(); !slices.Equal(got, []string{targetAddress}) {
		t.Fatalf("dials = %v, want the target only", got)
	}
	if targetIps, _ := placement.fellBack(); 0 < len(targetIps) {
		t.Fatalf("a dial that reached its target fell back from %v", targetIps)
	}
	if got := tracker.placedTargetIps(testMoveHost, 0, time.Now()); !slices.Equal(got, []netip.Addr{testMoveTargetIpv4}) {
		t.Fatalf("kept placement = %v, want the target", got)
	}
}

// A target whose connect goes unanswered loses to its fallback after the
// fallback delay, and is reported as a timeout.
func TestPlatformTransportPlacementUnansweredTargetLosesToTheFallback(t *testing.T) {
	server := newTestMoveH1Server(t, testMoveHost)
	seam := newTestFallbackDialSeam()
	seam.hangs[testMoveTargetAddress(testMoveTargetIpv4)] = true
	seam.servers[testMoveTargetAddress(testMoveTargetIpv4Other)] = server.address
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
	newTestFallbackTransport(t, ctx, server.roots, seam, placement, func(settings *PlatformTransportSettings) {
		settings.PlacementFallbackDelay = 50 * time.Millisecond
	})

	receiveTestMoveValue(t, server.requests, "the fallback was not reached")
	if targetIps, err := waitTestFellBack(t, placement); !slices.Equal(targetIps, []netip.Addr{testMoveTargetIpv4}) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fell back from %v with %v, want the unanswered target", targetIps, err)
	}
}

// Each answer of an edge that connects but will not carry the client goes on
// to the fallback within the same dial: an upgrade refused while the edge
// drains, an address over the rate limit (with and without the wait the edge
// asks for, which is about that edge), and a handshake that never answers.
func TestPlatformTransportPlacementRefusedUpgradeReachesTheFallback(t *testing.T) {
	certPem, keyPem, roots := newTestFallbackCertificate(t, testMoveHost)
	for _, c := range []struct {
		name   string
		target func() string
		// how long the target has to handshake
		timeout time.Duration
		cause   func(err error) bool
	}{
		{
			name:   "draining",
			target: func() string { return newTestRefusingServer(t, certPem, keyPem, http.StatusServiceUnavailable, nil) },
			cause:  func(err error) bool { return err != nil },
		},
		{
			name:   "rate limited",
			target: func() string { return newTestRefusingServer(t, certPem, keyPem, http.StatusTooManyRequests, nil) },
			cause:  func(err error) bool { return errors.As(err, new(*HTTPUpgradeError)) },
		},
		{
			name: "rate limited with a wait",
			target: func() string {
				return newTestRefusingServer(t, certPem, keyPem, http.StatusTooManyRequests, http.Header{"Retry-After": {"30"}})
			},
			cause: func(err error) bool { return errors.As(err, new(*HTTPUpgradeError)) },
		},
		{
			name:    "stalled handshake",
			target:  func() string { return newTestSilentServer(t) },
			timeout: 100 * time.Millisecond,
			cause:   func(err error) bool { return errors.Is(err, context.DeadlineExceeded) },
		},
	} {
		server := newTestMoveH1ServerWithCertificate(t, certPem, keyPem)
		seam := newTestFallbackDialSeam()
		targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
		fallbackAddress := testMoveTargetAddress(testMoveTargetIpv4Other)
		seam.servers[targetAddress] = c.target()
		seam.servers[fallbackAddress] = server.address
		ctx, cancel := context.WithCancel(context.Background())

		placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
		newTestFallbackTransport(t, ctx, roots, seam, placement, func(settings *PlatformTransportSettings) {
			settings.PlacementFallbackTimeout = c.timeout
		})

		receiveTestMoveValue(t, server.requests, c.name+": the fallback was not reached")
		if got, want := seam.dialed(), []string{targetAddress, fallbackAddress}; !slices.Equal(got, want) {
			t.Errorf("%s: dials = %v, want the target and then the fallback, once each", c.name, got)
		}
		if targetIps, err := waitTestFellBack(t, placement); !slices.Equal(targetIps, []netip.Addr{testMoveTargetIpv4}) || !c.cause(err) {
			t.Errorf("%s: fell back from %v with %v", c.name, targetIps, err)
		}
		cancel()
	}
}

// The bounds that take a dial off its target are the target's alone: the clients
// of an edge that went down reach the others together, so a fallback slower than
// both bounds, to connect or to handshake, keeps the dial it was given.
func TestPlatformTransportPlacementHurriesOnlyItsTarget(t *testing.T) {
	const bound = 50 * time.Millisecond
	const slow = 10 * bound
	certPem, keyPem, roots := newTestFallbackCertificate(t, testMoveHost)
	for _, c := range []struct {
		name string
		// the target answers no connect, and otherwise refuses it
		unanswered bool
		// the fallback connects late, and otherwise handshakes late
		slowConnect bool
	}{
		{name: "refused target, slow connect", slowConnect: true},
		{name: "refused target, slow handshake"},
		{name: "unanswered target, slow connect", unanswered: true, slowConnect: true},
		{name: "unanswered target, slow handshake", unanswered: true},
	} {
		server := newTestMoveH1ServerWithCertificate(t, certPem, keyPem)
		seam := newTestFallbackDialSeam()
		targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
		fallbackAddress := testMoveTargetAddress(testMoveTargetIpv4Other)
		if c.unanswered {
			seam.hangs[targetAddress] = true
		} else {
			seam.errs[targetAddress] = syscall.ECONNREFUSED
		}
		if c.slowConnect {
			seam.delays[fallbackAddress] = slow
			seam.servers[fallbackAddress] = server.address
		} else {
			seam.servers[fallbackAddress] = newTestSlowServer(t, server.address, slow)
		}
		ctx, cancel := context.WithCancel(context.Background())

		placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
		newTestFallbackTransport(t, ctx, roots, seam, placement, func(settings *PlatformTransportSettings) {
			settings.PlacementFallbackDelay = bound
			settings.PlacementFallbackTimeout = bound
		})

		receiveTestMoveValue(t, server.requests, c.name+": the fallback was not reached")
		if got, want := seam.dialed(), []string{targetAddress, fallbackAddress}; !slices.Equal(got, want) {
			t.Errorf("%s: dials = %v, want the target and then the fallback, once each", c.name, got)
		}
		waitTestFellBack(t, placement)
		cancel()
	}
}

// The same over the h1+ carrier, the production default: a target that refuses
// the framed upgrade, while it drains or the credential alone, reaches the
// fallback in the same dial, which carries the framed connection.
func TestPlatformTransportPlacementFramedUpgradeReachesTheFallback(t *testing.T) {
	for _, c := range []struct {
		host       string
		statusCode int
	}{
		{host: "connect.draining.example", statusCode: http.StatusServiceUnavailable},
		{host: "connect.refusing.example", statusCode: http.StatusUnauthorized},
	} {
		certPem, keyPem, roots := newTestFallbackCertificate(t, c.host)
		framedAddress, framed := newTestFramedServer(t, certPem, keyPem)
		seam := newTestFallbackDialSeam()
		targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
		fallbackAddress := testMoveTargetAddress(testMoveTargetIpv4Other)
		seam.servers[targetAddress] = newTestRefusingServer(t, certPem, keyPem, c.statusCode, nil)
		seam.servers[fallbackAddress] = framedAddress
		ctx, cancel := context.WithCancel(context.Background())
		strategySettings := testMoveStrategySettings(roots, seam.dial)
		strategySettings.RequestTimeout = 30 * time.Second
		strategySettings.ConnectTimeout = 30 * time.Second
		strategy := NewClientStrategy(ctx, strategySettings)
		placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
		settings := testingPlatformTransportSettings()
		settings.EnableH1Plus = true
		settings.H1Upgrade = testingH1UpgradeWithoutProbe()
		settings.H1MaxMessageByteCount = 60 * 1024
		settings.Placement = placement
		settings.ResidentMoveTracker = NewResidentMoveTracker()
		transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "placement-framed"), "wss://"+c.host, testingFamilyAuth(), TransportModeH1, settings)

		conn := receiveTestMoveValue(t, framed, "the fallback was not reached over the framed upgrade")
		targetIps, err := waitTestFellBack(t, placement)
		var upgradeErr *HTTPUpgradeError
		if !slices.Equal(targetIps, []netip.Addr{testMoveTargetIpv4}) || !errors.As(err, &upgradeErr) || upgradeErr.StatusCode != c.statusCode {
			t.Errorf("%s: fell back from %v with %v, want the target's refused upgrade", c.host, targetIps, err)
		}
		if dialed := seam.dialed(); dialed[len(dialed)-1] != fallbackAddress || slices.Contains(dialed[:len(dialed)-1], fallbackAddress) {
			t.Errorf("%s: dials = %v, want the fallback once, after the target", c.host, dialed)
		}
		conn.Close()
		transport.Close()
		strategy.Close()
		cancel()
	}
}

// The certificate is verified for the platform name on the target and on the
// fallback alike: a target that presents another name's certificate carries no
// connection and the dial goes on, and a fallback that does fails the dial.
func TestPlatformTransportPlacementVerifiesTheNameOnEveryAddress(t *testing.T) {
	certPem, keyPem, roots := newTestFallbackCertificate(t, testMoveHost)
	otherCertPem, otherKeyPem, _ := newTestFallbackCertificate(t, "other.space.example")
	if !roots.AppendCertsFromPEM(otherCertPem) {
		t.Fatal("could not add the other certificate root")
	}
	platform := newTestMoveH1ServerWithCertificate(t, certPem, keyPem)
	impostor := newTestMoveH1ServerWithCertificate(t, otherCertPem, otherKeyPem)
	targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
	fallbackAddress := testMoveTargetAddress(testMoveTargetIpv4Other)

	seam := newTestFallbackDialSeam()
	seam.servers[targetAddress] = impostor.address
	seam.servers[fallbackAddress] = platform.address
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
	newTestFallbackTransport(t, ctx, roots, seam, placement, nil)
	receiveTestMoveValue(t, platform.requests, "the fallback was not reached")
	waitTestFellBack(t, placement)
	if 0 < len(impostor.requests) {
		t.Fatal("a target without the platform's certificate carried an upgrade")
	}

	// with the impostor on both, only the name is left
	bothSeam := newTestFallbackDialSeam()
	bothSeam.servers[targetAddress] = impostor.address
	bothSeam.servers[fallbackAddress] = impostor.address
	bothSeam.servers[testMoveHostAddress()] = platform.address
	bothPlacement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
	strategySettings := testMoveStrategySettings(roots, bothSeam.dial)
	strategy := NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()
	settings := testingPlatformTransportSettings()
	settings.Placement = bothPlacement
	settings.ResidentMoveTracker = NewResidentMoveTracker()
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "placement-impostor"), "wss://"+testMoveHost, testingFamilyAuth(), TransportModeH1, settings)
	defer transport.Close()
	receiveTestMoveValue(t, platform.requests, "the name was not dialed once every placed address failed")
	if 0 < len(impostor.requests) {
		t.Fatal("an address without the platform's certificate carried an upgrade")
	}
	failed := bothPlacement.failed()
	slices.SortFunc(failed, netip.Addr.Compare)
	if want := []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv4Other}; !slices.Equal(failed, want) {
		t.Fatalf("failed addresses = %v, want the target and the fallback %v", failed, want)
	}
}

// A refused credential is asked of the fallback, once. One the fallback takes
// was the target's fault, as with an edge that does not know a new signing key
// yet, and the dial connects there; one it refuses too ends the dial.
func TestPlatformTransportPlacementRefusedCredentialAsksTheFallback(t *testing.T) {
	targetAddress := testMoveTargetAddress(testMoveTargetIpv4)
	fallbackAddress := testMoveTargetAddress(testMoveTargetIpv4Other)
	for _, c := range []struct {
		name string
		// a host no test serves without framed upgrades, which a process
		// remembers: the platform's refusal of a credential is recognized in
		// the answer to one
		host string
		// the fallback takes the credential
		taken bool
	}{
		{name: "taken by the fallback", host: "connect.taken.example", taken: true},
		{name: "refused by both", host: "connect.refused.example"},
	} {
		certPem, keyPem, roots := newTestFallbackCertificate(t, c.host)
		seam := newTestFallbackDialSeam()
		seam.servers[targetAddress] = newTestRefusingServer(t, certPem, keyPem, http.StatusUnauthorized, nil)
		if c.taken {
			seam.servers[fallbackAddress], _ = newTestFramedServer(t, certPem, keyPem)
		} else {
			seam.servers[fallbackAddress] = newTestRefusingServer(t, certPem, keyPem, http.StatusUnauthorized, nil)
		}
		ctx, cancel := context.WithCancel(context.Background())
		strategy := NewClientStrategy(ctx, testMoveStrategySettings(roots, seam.dial))
		override := &moveDialOverride{
			host:        c.host,
			targetIps:   []netip.Addr{testMoveTargetIpv4},
			fallbackIps: []netip.Addr{testMoveTargetIpv4Other},
		}
		conn, info, err := strategy.H1DialContextWithDialer(testingWithoutH1UpgradeProbe(withMoveDialOverride(ctx, override)), "wss://"+c.host, http.Header{}, 60*1024, true, nil)
		if conn != nil {
			conn.Close()
		}
		if c.taken {
			if err != nil || info == nil || info.overrideIp != testMoveTargetIpv4Other {
				t.Errorf("%s: the dial ended with %v, want a connection on the fallback", c.name, err)
			}
		} else if credentialRefusalCause(err) == 0 {
			t.Errorf("%s: the dial ended with %v, want the credential's refusal", c.name, err)
		}
		if credentialRefusalCause(override.targetErr()) == 0 {
			t.Errorf("%s: the target's failure = %v, want the credential's refusal", c.name, override.targetErr())
		}
		if got := seam.dialed(); !slices.Equal(got, []string{targetAddress, fallbackAddress}) {
			t.Errorf("%s: dials = %v, want the target and then the fallback, once each", c.name, got)
		}
		strategy.Close()
		cancel()
	}
}

// A credential the target and its fallback both refused reports no address: a
// placement would hold the edges from every client of its process. A refusal
// the target gave alone, with no fallback to ask or one that did not answer, is
// reported as any other failure is.
func TestPlatformTransportPlacementRefusedCredentialHoldsNoAddress(t *testing.T) {
	placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
	settings := testingDefaultPlatformTransportSettings()
	settings.Placement = placement
	settings.AltUrl = ""
	transport := newTestAltTransport(t, settings)
	tracker := NewResidentMoveTracker()
	transport.residentMoveTracker = tracker
	refusals := []error{
		&HTTPUpgradeError{StatusCode: http.StatusUnauthorized, Reason: "rejected", Terminal: true},
		&HTTPUpgradeError{StatusCode: http.StatusForbidden, Reason: "rejected", Terminal: true},
	}
	newAttempt := func(fallbackIps ...netip.Addr) *platformMoveDialAttempt {
		attempt := &platformMoveDialAttempt{
			override: &moveDialOverride{
				host:        testMoveHost,
				targetIps:   []netip.Addr{testMoveTargetIpv4},
				fallbackIps: fallbackIps,
			},
			placement: true,
		}
		attempt.used.Store(true)
		return attempt
	}

	tracker.placeTargets(testMoveHost, []netip.Addr{testMoveTargetIpv4}, time.Now().Add(time.Hour))
	for _, refusal := range refusals {
		attempt := newAttempt(testMoveTargetIpv4Other)
		if !attempt.override.noteHandshakeFailed(context.Background(), testMoveTargetIpv4, refusal) {
			t.Fatal("a refused credential is not asked of the fallback")
		}
		attempt.override.noteHandshakeFailed(context.Background(), testMoveTargetIpv4Other, refusal)
		transport.noteMoveDialFailed(attempt, TransportModeH1, refusal)
	}
	if got := placement.failed(); 0 < len(got) {
		t.Fatalf("a credential both edges refused reported %v", got)
	}
	if got := tracker.placedTargetIps(testMoveHost, 0, time.Now()); !slices.Equal(got, []netip.Addr{testMoveTargetIpv4}) {
		t.Fatalf("kept placement after a credential both edges refused = %v, want it kept", got)
	}
	if tracker.TargetFailedWithin(testMoveTargetIpv4, time.Hour, time.Now()) {
		t.Fatal("a credential both edges refused holds the address")
	}

	for _, refusal := range refusals {
		transport.noteMoveDialFailed(newAttempt(), TransportModeH1, refusal)
	}
	unanswered := newAttempt(testMoveTargetIpv4Other)
	unanswered.override.noteHandshakeFailed(context.Background(), testMoveTargetIpv4, refusals[0])
	transport.noteMoveDialFailed(unanswered, TransportModeH1, errors.New("test: the fallback did not answer"))
	if got, want := placement.failed(), []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv4, testMoveTargetIpv4}; !slices.Equal(got, want) {
		t.Fatalf("refusals the target gave alone reported %v, want %v", got, want)
	}
	if got := tracker.placedTargetIps(testMoveHost, 0, time.Now()); 0 < len(got) {
		t.Fatalf("kept placement after a refusal the target gave alone = %v", got)
	}
}

// The dial order of an override with fallbacks: the targets, the fallbacks,
// then whatever already failed, within the network's family; and an override
// without fallbacks records nothing and keeps its targets.
func TestMoveDialOverrideOrdersItsFallbacks(t *testing.T) {
	override := &moveDialOverride{
		host:        testMoveHost,
		targetIps:   []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv6},
		fallbackIps: []netip.Addr{testMoveTargetIpv4Other},
	}
	if got, want := override.dialIpsForNetwork("tcp4"), []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv4Other}; !slices.Equal(got, want) {
		t.Fatalf("tcp4 order = %v, want %v", got, want)
	}
	if got, want := override.dialIpsForNetwork("tcp6"), []netip.Addr{testMoveTargetIpv6}; !slices.Equal(got, want) {
		t.Fatalf("tcp6 order = %v, want %v", got, want)
	}
	if override.targetErr() != nil {
		t.Fatal("an override that failed nothing has a target failure")
	}
	firstErr := errors.New("test: first")
	override.noteDialIpFailed(testMoveTargetIpv4, firstErr)
	override.noteDialIpFailed(testMoveTargetIpv4, errors.New("test: second"))
	if got, want := override.dialIpsForNetwork("tcp4"), []netip.Addr{testMoveTargetIpv4Other, testMoveTargetIpv4}; !slices.Equal(got, want) {
		t.Fatalf("tcp4 order after the target failed = %v, want %v", got, want)
	}
	if got := override.targetErr(); got != firstErr {
		t.Fatalf("target failure = %v, want the first", got)
	}
	if got, want := override.failedIps(), []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv6}; !slices.Equal(got, want) {
		t.Fatalf("failed addresses = %v, want the targets: no fallback failed", got)
	}
	override.noteDialIpFailed(testMoveTargetIpv4Other, errors.New("test: fallback"))
	if got, want := override.dialIpsForNetwork("tcp4"), []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv4Other}; !slices.Equal(got, want) {
		t.Fatalf("tcp4 order with every address failed = %v, want %v", got, want)
	}
	if got, want := override.failedIps(), []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv6, testMoveTargetIpv4Other}; !slices.Equal(got, want) {
		t.Fatalf("failed addresses = %v, want the fallback too", got)
	}
	if !override.fallback(testMoveTargetIpv4Other) || override.fallback(testMoveTargetIpv4) || override.fallback(netip.Addr{}) {
		t.Fatal("the override does not know its fallbacks from its targets")
	}

	alone := &moveDialOverride{host: testMoveHost, targetIps: []netip.Addr{testMoveTargetIpv4}, fallbackTimeout: time.Second}
	alone.noteDialIpFailed(testMoveTargetIpv4, firstErr)
	if got, want := alone.dialIpsForNetwork("tcp4"), []netip.Addr{testMoveTargetIpv4}; !slices.Equal(got, want) || alone.targetErr() != nil {
		t.Fatalf("an override without fallbacks: order = %v, target failure = %v", got, alone.targetErr())
	}
	if alone.noteHandshakeFailed(context.Background(), testMoveTargetIpv4, firstErr) {
		t.Fatal("an override without fallbacks has something to go on to")
	}
	var none *moveDialOverride
	if none.noteHandshakeFailed(context.Background(), testMoveTargetIpv4, firstErr) {
		t.Fatal("no override has something to go on to")
	}
}

// What one dialer's dial of an override does about a target that connects and
// does not finish its handshake: it ends that dial and dials once more, when
// there is another address to go on to, and leaves every other dial alone.
func TestMoveDialOverrideEndsOnlyAStalledTarget(t *testing.T) {
	const timeout = 20 * time.Millisecond
	const slow = 10 * timeout
	newOverride := func(fallbackTimeout time.Duration) *moveDialOverride {
		return &moveDialOverride{
			host:            testMoveHost,
			targetIps:       []netip.Addr{testMoveTargetIpv4},
			fallbackIps:     []netip.Addr{testMoveTargetIpv4Other},
			fallbackTimeout: fallbackTimeout,
		}
	}
	// connects to each address in turn, and handshakes for `slow` on the last
	dialTo := func(dials *int, dialIps ...netip.Addr) func(ctx context.Context) (H1MessageConn, error) {
		return func(ctx context.Context) (H1MessageConn, error) {
			*dials++
			for _, dialIp := range dialIps {
				moveDialAttemptFromContext(ctx).noteConnected(dialIp)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(slow):
				return nil, nil
			}
		}
	}

	// a target that never finishes, and then the fallback it goes on to
	dials := 0
	override := newOverride(timeout)
	_, dialIp, err := override.dialH1(context.Background(), func(ctx context.Context) (H1MessageConn, error) {
		if dials == 0 {
			dials++
			moveDialAttemptFromContext(ctx).noteConnected(testMoveTargetIpv4)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return dialTo(&dials, testMoveTargetIpv4Other)(ctx)
	})
	if err != nil || dials != 2 || dialIp != testMoveTargetIpv4Other {
		t.Fatalf("a stalled target: %d dials reached %s with %v, want the fallback by the second", dials, dialIp, err)
	}
	if err := override.targetErr(); !errors.Is(err, errMoveDialTargetStalled) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stalled target's failure = %v", err)
	}

	for _, c := range []struct {
		name    string
		timeout time.Duration
		// fails before the dial
		failedIp netip.Addr
		dialIps  []netip.Addr
	}{
		{name: "a slow fallback", timeout: timeout, dialIps: []netip.Addr{testMoveTargetIpv4Other}},
		{name: "a fallback after a target", timeout: timeout, dialIps: []netip.Addr{testMoveTargetIpv4, testMoveTargetIpv4Other}},
		{name: "a target with nothing to go on to", timeout: timeout, failedIp: testMoveTargetIpv4Other, dialIps: []netip.Addr{testMoveTargetIpv4}},
		{name: "a target without a bound", dialIps: []netip.Addr{testMoveTargetIpv4}},
	} {
		dials := 0
		override := newOverride(c.timeout)
		override.noteDialIpFailed(c.failedIp, errors.New("test: failed"))
		_, dialIp, err := override.dialH1(context.Background(), dialTo(&dials, c.dialIps...))
		if err != nil || dials != 1 || dialIp != c.dialIps[len(c.dialIps)-1] {
			t.Errorf("%s: %d dials reached %s with %v, want the one dial", c.name, dials, dialIp, err)
		}
	}

	// no dial of an owner that ended is run again
	dials = 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _, err = newOverride(slow).dialH1(ctx, func(dialCtx context.Context) (H1MessageConn, error) {
		dials++
		moveDialAttemptFromContext(dialCtx).noteConnected(testMoveTargetIpv4)
		cancel()
		<-dialCtx.Done()
		return nil, dialCtx.Err()
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, errMoveDialTargetStalled) || dials != 1 {
		t.Fatalf("a canceled dial ran %d times and ended with %v", dials, err)
	}

	// without fallbacks the dial is run as it is
	for _, override := range []*moveDialOverride{
		nil,
		{host: testMoveHost, targetIps: []netip.Addr{testMoveTargetIpv4}, fallbackTimeout: timeout},
	} {
		dials := 0
		_, dialIp, err := override.dialH1(context.Background(), func(ctx context.Context) (H1MessageConn, error) {
			dials++
			if moveDialAttemptFromContext(ctx) != nil {
				t.Error("a dial with nothing to go on to carries an attempt")
			}
			return nil, errors.New("test: handshake")
		})
		if err == nil || dials != 1 || dialIp.IsValid() {
			t.Errorf("an override without fallbacks ran %d dials and reached %s with %v", dials, dialIp, err)
		}
	}
}

// What a failed handshake says about the address it reached: nothing when the
// strategy ended the dial or no override address connected, and the attempt
// goes on only while it has time and an address it has not failed on.
func TestMoveDialOverrideGoesOnOnlyWhileItCan(t *testing.T) {
	newOverride := func() *moveDialOverride {
		return &moveDialOverride{
			host:        testMoveHost,
			targetIps:   []netip.Addr{testMoveTargetIpv4},
			fallbackIps: []netip.Addr{testMoveTargetIpv4Other},
		}
	}
	handshakeErr := errors.New("test: handshake")
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()

	override := newOverride()
	if override.noteHandshakeFailed(canceledCtx, testMoveTargetIpv4, handshakeErr) || override.targetErr() != nil {
		t.Fatal("a canceled dial counts against its target")
	}
	if override.noteHandshakeFailed(context.Background(), netip.Addr{}, handshakeErr) || override.targetErr() != nil {
		t.Fatal("a dial that reached no override address counts against the target")
	}
	if override.noteHandshakeFailed(expiredCtx, testMoveTargetIpv4, handshakeErr) {
		t.Fatal("a dial with no time left goes on")
	}
	if override.targetErr() == nil {
		t.Fatal("a target that spent the whole attempt was not recorded")
	}

	override = newOverride()
	if !override.noteHandshakeFailed(context.Background(), testMoveTargetIpv4, handshakeErr) {
		t.Fatal("the dial does not go on to the fallback")
	}
	if override.noteHandshakeFailed(context.Background(), testMoveTargetIpv4Other, handshakeErr) {
		t.Fatal("the dial goes on past its last address")
	}
}

// A transport pinned to a family is offered that family's fallbacks only, and
// never a target, an unspecified address or an address it holds.
func TestPlatformTransportPlacementFiltersItsFallbacks(t *testing.T) {
	restoreProbe := swapControlFamilyProbe(func(int) bool { return true })
	defer restoreProbe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	heldIp := netip.MustParseAddr("203.0.113.30")
	placement := newTestFallbackPlacement(
		testMoveTargetIpv4,
		testMoveTargetIpv4,
		netip.IPv4Unspecified(),
		netip.Addr{},
		heldIp,
		testMoveTargetIpv6,
		testMoveTargetIpv4Other,
		testMoveTargetIpv4Other,
	)
	seam := newTestFallbackDialSeam()
	seam.hangs[testMoveTargetAddress(testMoveTargetIpv4)] = true
	transport, tracker := newTestFallbackTransport(t, ctx, x509.NewCertPool(), seam, placement, func(settings *PlatformTransportSettings) {
		settings.StartDisabled = true
	})
	now := time.Now()
	tracker.NoteTargetFailed(heldIp, now)
	if got, want := transport.placementFallbackIps(testMoveHost, []netip.Addr{testMoveTargetIpv4}, now), []netip.Addr{testMoveTargetIpv6, testMoveTargetIpv4Other}; !slices.Equal(got, want) {
		t.Fatalf("fallbacks = %v, want %v in the placement's order", got, want)
	}
	transport.ipFamily = 4
	if got, want := transport.placementFallbackIps(testMoveHost, []netip.Addr{testMoveTargetIpv4}, now), []netip.Addr{testMoveTargetIpv4Other}; !slices.Equal(got, want) {
		t.Fatalf("pinned fallbacks = %v, want %v", got, want)
	}

	// a placement that names none
	transport.settings.Placement = newTestPlatformPlacement(testMoveTargetIpv4)
	if got := transport.placementFallbackIps(testMoveHost, []netip.Addr{testMoveTargetIpv4}, now); 0 < len(got) {
		t.Fatalf("a placement without fallbacks offers %v", got)
	}
}

// Plain H3 dials a placement's targets only: its carrier has no fallback, and a
// failed H3 dial does not count against an address it never dialed.
func TestPlatformTransportPlacementH3DialsNoFallback(t *testing.T) {
	settings := testingDefaultPlatformTransportSettings()
	placement := newTestFallbackPlacement(testMoveTargetIpv4, testMoveTargetIpv4Other)
	settings.Placement = placement
	settings.AltUrl = ""
	transport := newTestAltTransport(t, settings)
	transport.residentMoveTracker = NewResidentMoveTracker()
	attempt := &platformMoveDialAttempt{
		override: &moveDialOverride{
			host:        testMoveHost,
			targetIps:   []netip.Addr{testMoveTargetIpv4},
			fallbackIps: []netip.Addr{testMoveTargetIpv4Other},
		},
		placement: true,
	}
	udpAddrs, _, err := transport.h3DialCandidates(attempt.withContext(context.Background()), TransportModeH3, testMoveHost)
	if err != nil {
		t.Fatal(err)
	}
	if got := testAltCandidateHostPorts(udpAddrs); !slices.Equal(got, []string{testMoveTargetAddress(testMoveTargetIpv4)}) {
		t.Fatalf("H3 candidates = %v, want the target only", got)
	}
	transport.noteMoveDialFailed(attempt, TransportModeH3, errors.New("test: h3 dial failed"))
	if got := placement.failed(); !slices.Equal(got, []netip.Addr{testMoveTargetIpv4}) {
		t.Fatalf("failed addresses = %v, want the target only", got)
	}
}

package connect

// C4's carrier (transport_carrier_ws_auth.go) on native legs: a gorilla client stands in for the browser's WebSocket,
// setting no header as a browser cannot, against an in-process platform that speaks the in-band auth as server's
// connect handler does (echo, or its close control for a refused credential). The transport authenticates in band with
// its own token, runs H1 alone, and dials no move target; the auth deadline is the transport's AuthTimeout, and its
// expiry is no refusal; and a strategy with no carrier dials as it always has (X9's default-off test). The browser's own
// carrier runs in Node in transport_carrier_ws_js_test.go.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect/protocol"
)

// The platform url a carrier test's transport names, which no carrier test dials: the carrier maps it to its platform.
const testCarrierPlatformUrl = "wss://platform.carrier.example"

// How a test platform answers a connection's first message.
type testCarrierAnswer int

const (
	// echoes the Auth frame, as the platform admits an in-band auth
	testCarrierAnswerEcho testCarrierAnswer = iota + 1
	// answers the close control for a rejected credential
	testCarrierAnswerRefuse
	// reads nothing first: the header auth of a strategy with no carrier
	testCarrierAnswerHeader
)

// What a test platform saw of one connection before it answered.
type testCarrierUpgrade struct {
	// the upgrade's auth headers, empty where absent
	authorization string
	instanceId    string
	// the first message's Auth, nil under header auth
	auth *protocol.Auth
}

// An in-process platform for carrier tests (see the file header).
type testCarrierPlatform struct {
	server *httptest.Server
	url    string
	answer testCarrierAnswer

	upgrades chan *testCarrierUpgrade
	// each non-empty message after the auth, copied
	received chan []byte

	stateLock sync.Mutex
	conns     []*websocket.Conn
}

func newTestCarrierPlatform(t *testing.T, answer testCarrierAnswer) *testCarrierPlatform {
	t.Helper()
	platform := &testCarrierPlatform{
		answer:   answer,
		upgrades: make(chan *testCarrierUpgrade, 16),
		received: make(chan []byte, 16),
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	platform.server = newTestingLoopbackHttpServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrade := &testCarrierUpgrade{
			authorization: r.Header.Get("Authorization"),
			instanceId:    r.Header.Get("X-UR-InstanceId"),
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		func() {
			platform.stateLock.Lock()
			defer platform.stateLock.Unlock()
			platform.conns = append(platform.conns, ws)
		}()
		defer ws.Close()
		if platform.answer != testCarrierAnswerHeader {
			_, message, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if decoded, err := DecodeFrame(message); err == nil {
				if auth, ok := decoded.(*protocol.Auth); ok {
					upgrade.auth = auth
				}
			}
			switch platform.answer {
			case testCarrierAnswerEcho:
				if err := ws.WriteMessage(websocket.BinaryMessage, message); err != nil {
					return
				}
			case testCarrierAnswerRefuse:
				refusal := make([]byte, 5)
				refusal[0] = byte(TransportControlClose)
				binary.BigEndian.PutUint32(refusal[1:], uint32(AuthorizationCloseRejected-4000))
				ws.WriteMessage(websocket.BinaryMessage, refusal)
				platform.upgrades <- upgrade
				return
			}
		}
		platform.upgrades <- upgrade
		for {
			_, message, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if 0 < len(message) {
				select {
				case platform.received <- append([]byte(nil), message...):
				default:
				}
			}
		}
	}), false)
	platform.url = "ws" + strings.TrimPrefix(platform.server.URL, "http")
	t.Cleanup(func() {
		platform.stateLock.Lock()
		conns := slices.Clone(platform.conns)
		platform.stateLock.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
		platform.server.Close()
	})
	return platform
}

// The next connection the platform saw, within a bound that only a failure reaches.
func (self *testCarrierPlatform) nextUpgrade(t *testing.T) *testCarrierUpgrade {
	t.Helper()
	select {
	case upgrade := <-self.upgrades:
		return upgrade
	case <-time.After(10 * time.Second):
		t.Fatal("the platform saw no connection")
		return nil
	}
}

// A carrier over gorilla's client, which sets no header, dialing target whatever url it is asked for and recording the
// url.
type testGorillaCarrier struct {
	target string
	asked  chan string
}

func newTestGorillaCarrier(target string) *testGorillaCarrier {
	return &testGorillaCarrier{target: target, asked: make(chan string, 16)}
}

func (self *testGorillaCarrier) DialWebSocket(ctx context.Context, url string) (H1MessageConn, error) {
	select {
	case self.asked <- url:
	default:
	}
	dialer := websocket.Dialer{}
	conn, _, err := dialer.DialContext(ctx, self.target, nil)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// Waits until transport is connected, on its monitor, or fails past a bound only a failure reaches.
func waitTestCarrierConnected(t *testing.T, transport *PlatformTransport) {
	t.Helper()
	bound := time.After(10 * time.Second)
	for {
		notify := transport.ConnectedNotify()
		if transport.IsConnected() {
			return
		}
		select {
		case <-notify:
		case <-bound:
			t.Fatal("the transport did not connect")
		}
	}
}

// Waits until the transport's election names mode, on its monitor, or fails past a bound only a failure reaches: the
// election follows the connection, so a connected transport may not have named its mode yet.
func waitTestCarrierActiveMode(t *testing.T, transport *PlatformTransport, mode TransportMode) {
	t.Helper()
	bound := time.After(10 * time.Second)
	for {
		active, notify := transport.activeMode()
		if active == mode {
			return
		}
		select {
		case <-notify:
		case <-bound:
			t.Fatalf("the active mode is %q, not %s", active, mode)
		}
	}
}

// A strategy whose platform transports ride carrier.
func newTestCarrierStrategy(t *testing.T, ctx context.Context, carrier WebSocketCarrier) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.WebSocketCarrier = carrier
	strategy := NewClientStrategy(ctx, settings)
	t.Cleanup(strategy.Close)
	return strategy
}

// On a carrier the transport sends no header and authenticates in band with its own token, declaring no move version;
// it runs H1 alone, opening no H3 socket, and its messages cross the carrier both ways once the platform echoes the
// auth.
func TestWebSocketCarrierAuthInBand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	platform := newTestCarrierPlatform(t, testCarrierAnswerEcho)
	carrier := newTestGorillaCarrier(platform.url)
	strategy := newTestCarrierStrategy(t, ctx, carrier)
	settings := testingPlatformTransportSettings()
	var h3Opens atomic.Int64
	settings.H3PacketConnFactory = func(ctx context.Context) (net.PacketConn, error) {
		h3Opens.Add(1)
		return nil, errors.New("a carrier's transport opens no h3 socket")
	}
	if !settings.V2H1Auth || !settings.EnableMove {
		t.Fatal("the default settings no longer take header auth and moves, so this shows nothing of the carrier")
	}
	auth := &ClientAuth{ByJwt: "jwt-carrier", InstanceId: NewId(), AppVersion: "app-carrier", ClientInfo: UnknownClientInfo()}
	routeManager := NewRouteManager(ctx, "carrier-in-band")
	transport := NewPlatformTransport(ctx, strategy, routeManager, testCarrierPlatformUrl, auth, settings)
	defer transport.Close()

	select {
	case asked := <-carrier.asked:
		if asked != testCarrierPlatformUrl {
			t.Fatalf("the carrier was asked for %q", asked)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the transport asked its carrier for nothing")
	}
	upgrade := platform.nextUpgrade(t)
	if upgrade.authorization != "" || upgrade.instanceId != "" {
		t.Errorf("the carrier's upgrade carried auth headers: %+v", upgrade)
	}
	if upgrade.auth == nil {
		t.Fatal("the first message was no Auth frame")
	}
	if upgrade.auth.ByJwt != auth.ByJwt || upgrade.auth.AppVersion != auth.AppVersion ||
		!slices.Equal(upgrade.auth.InstanceId, auth.InstanceId.Bytes()) || upgrade.auth.StreamLeaseVersion != 1 {
		t.Errorf("the Auth frame is %+v", upgrade.auth)
	}
	if upgrade.auth.ResidentMoveVersion != 0 {
		t.Errorf("a carrier's Auth declared move version %d", upgrade.auth.ResidentMoveVersion)
	}
	waitTestCarrierConnected(t, transport)
	waitTestCarrierActiveMode(t, transport, TransportModeH1)
	if modes := transport.orderedModes(); !slices.Equal(modes, []TransportMode{TransportModeH1}) {
		t.Errorf("a carrier's transport offers %v", modes)
	}

	message := h1PlusOwnedTestMessage(0x43, 64)
	want := append([]byte(nil), message...)
	writer := routeManager.OpenMultiRouteWriter(DestinationId(NewId()))
	defer routeManager.CloseMultiRouteWriter(writer)
	if accepted, err := writer.WriteDetailed(ctx, message, time.Second); !accepted || err != nil {
		MessagePoolReturn(message)
		t.Fatalf("the transport took no message: %t %v", accepted, err)
	}
	select {
	case received := <-platform.received:
		if !slices.Equal(received, want) {
			t.Errorf("the platform read %x", received)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the message did not cross the carrier")
	}

	closeCtx, closeCancel := context.WithTimeout(ctx, 10*time.Second)
	defer closeCancel()
	if err := transport.CloseAndWait(closeCtx); err != nil {
		t.Fatal(err)
	}
	if opens := h3Opens.Load(); opens != 0 {
		t.Errorf("a carrier's transport opened %d h3 sockets", opens)
	}
}

// A connection whose reads time out at once, as one past its deadline does, recording what it was written and the
// deadlines set on it.
type testCarrierDeadlineConn struct {
	written       chan []byte
	readDeadlines chan time.Time
	closed        chan struct{}
	closeOnce     sync.Once
}

func newTestCarrierDeadlineConn() *testCarrierDeadlineConn {
	return &testCarrierDeadlineConn{
		written:       make(chan []byte, 8),
		readDeadlines: make(chan time.Time, 8),
		closed:        make(chan struct{}),
	}
}

func (self *testCarrierDeadlineConn) Close() error {
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return nil
}

func (self *testCarrierDeadlineConn) WriteMessage(messageType int, data []byte) error {
	select {
	case self.written <- append([]byte(nil), data...):
	default:
	}
	return nil
}

func (self *testCarrierDeadlineConn) ReadMessage() (int, []byte, error) {
	return 0, nil, fmt.Errorf("planted: the auth deadline passed: %w", os.ErrDeadlineExceeded)
}

func (self *testCarrierDeadlineConn) NextReader() (int, io.Reader, error) {
	return 0, nil, fmt.Errorf("planted: the auth deadline passed: %w", os.ErrDeadlineExceeded)
}

func (self *testCarrierDeadlineConn) SetReadLimit(limit int64) {}

func (self *testCarrierDeadlineConn) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		select {
		case self.readDeadlines <- deadline:
		default:
		}
	}
	return nil
}

func (self *testCarrierDeadlineConn) SetWriteDeadline(deadline time.Time) error {
	return nil
}

func (self *testCarrierDeadlineConn) UnderlyingConn() net.Conn {
	return nil
}

// Hands each dial a new deadline connection, which the test reads from conns.
type testCarrierDeadlineCarrier struct {
	conns chan *testCarrierDeadlineConn
}

func (self *testCarrierDeadlineCarrier) DialWebSocket(ctx context.Context, url string) (H1MessageConn, error) {
	conn := newTestCarrierDeadlineConn()
	select {
	case self.conns <- conn:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return conn, nil
}

// The in-band auth waits for its echo until the transport's AuthTimeout after its Auth frame, and a read past that ends
// the dial: the connection is closed, the transport is not connected, nothing is refused, and the transport dials again.
func TestWebSocketCarrierAuthDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	carrier := &testCarrierDeadlineCarrier{conns: make(chan *testCarrierDeadlineConn, 4)}
	strategy := newTestCarrierStrategy(t, ctx, carrier)
	settings := testingPlatformTransportSettings()
	// far past the test's own length, so a deadline the transport set reads plainly as AuthTimeout from its write
	settings.AuthTimeout = time.Hour
	refusals := make(chan AuthorizationCloseCause, 4)
	settings.AuthorizationClosed = func(cause AuthorizationCloseCause) {
		select {
		case refusals <- cause:
		default:
		}
	}
	auth := &ClientAuth{ByJwt: "jwt-deadline", InstanceId: NewId(), AppVersion: "app-deadline"}
	before := time.Now()
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "carrier-deadline"), testCarrierPlatformUrl, auth, TransportModeH1, settings)
	defer transport.Close()

	nextConn := func() *testCarrierDeadlineConn {
		select {
		case conn := <-carrier.conns:
			return conn
		case <-time.After(10 * time.Second):
			t.Fatal("the transport did not dial its carrier")
			return nil
		}
	}
	first := nextConn()
	var written []byte
	select {
	case written = <-first.written:
	case <-time.After(10 * time.Second):
		t.Fatal("no Auth frame was written")
	}
	decoded, err := DecodeFrame(written)
	if authFrame, ok := decoded.(*protocol.Auth); err != nil || !ok || authFrame.ByJwt != auth.ByJwt {
		t.Fatalf("the first write is %T %v", decoded, err)
	}
	var deadline time.Time
	select {
	case deadline = <-first.readDeadlines:
	case <-time.After(10 * time.Second):
		t.Fatal("the echo's read took no deadline")
	}
	if deadline.Before(before.Add(settings.AuthTimeout)) || time.Now().Add(settings.AuthTimeout).Before(deadline) {
		t.Errorf("the echo's deadline is %s after the dial began, not the transport's AuthTimeout of %s", deadline.Sub(before), settings.AuthTimeout)
	}
	select {
	case <-first.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the timed-out connection was not closed")
	}
	if transport.IsConnected() {
		t.Error("a transport whose auth timed out counts as connected")
	}
	// a timeout is no refusal: the transport dials again, holding nothing on its credential
	nextConn()
	if refused, _ := transport.credentialRefused(); refused {
		t.Error("the auth timeout held the credential")
	}
	select {
	case cause := <-refusals:
		t.Errorf("the auth timeout reported authorization close %d", cause)
	default:
	}
}

// The platform's close control in place of the echo is a refusal of the credential, as on the in-band path it always
// was: the transport reports it and holds its credential.
func TestWebSocketCarrierRefusalHoldsTheCredential(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	platform := newTestCarrierPlatform(t, testCarrierAnswerRefuse)
	strategy := newTestCarrierStrategy(t, ctx, newTestGorillaCarrier(platform.url))
	settings := testingPlatformTransportSettings()
	refusals := make(chan AuthorizationCloseCause, 4)
	settings.AuthorizationClosed = func(cause AuthorizationCloseCause) {
		select {
		case refusals <- cause:
		default:
		}
	}
	auth := &ClientAuth{ByJwt: "jwt-refused", InstanceId: NewId(), AppVersion: "app-refused"}
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "carrier-refused"), testCarrierPlatformUrl, auth, TransportModeH1, settings)
	defer transport.Close()

	upgrade := platform.nextUpgrade(t)
	if upgrade.auth == nil || upgrade.auth.ByJwt != auth.ByJwt {
		t.Fatalf("the refused connection's Auth is %+v", upgrade.auth)
	}
	select {
	case cause := <-refusals:
		if cause != AuthorizationCloseRejected {
			t.Errorf("the refusal reported %d", cause)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the refusal was not reported")
	}
	bound := time.After(10 * time.Second)
	for {
		refused, notify := transport.credentialRefused()
		if refused {
			break
		}
		select {
		case <-notify:
		case <-bound:
			t.Fatal("the refused credential is not held")
		}
	}
	if transport.IsConnected() {
		t.Error("a refused transport counts as connected")
	}
}

// X9's default-off test for C4: a strategy's carrier is nil unless its owner sets one, and a transport on a strategy
// without one dials through the strategy with header auth, offers its H3 modes and declares its move version, as it
// always has.
func TestWebSocketCarrierIsOffByDefault(t *testing.T) {
	if DefaultClientStrategySettings().WebSocketCarrier != nil {
		t.Fatal("the default strategy settings carry a websocket carrier")
	}
	var unset *ClientStrategy
	if unset.WebSocketCarrier() != nil {
		t.Fatal("a nil strategy answers a carrier")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategySettings := DefaultClientStrategySettings()
	strategySettings.EnableNormal = true
	strategySettings.EnableResilient = false
	strategy := NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()
	if strategy.WebSocketCarrier() != nil {
		t.Fatal("a default strategy answers a carrier")
	}
	if runtime.GOOS == "js" {
		// a strategy with no carrier dials through its own dialers, which a browser has none of: the dial is the
		// native legs'
		return
	}

	platform := newTestCarrierPlatform(t, testCarrierAnswerHeader)
	settings := testingPlatformTransportSettings()
	auth := &ClientAuth{ByJwt: "jwt-default", InstanceId: NewId(), AppVersion: "app-default"}
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "carrier-off"), platform.url, auth, TransportModeH1, settings)
	defer transport.Close()
	upgrade := platform.nextUpgrade(t)
	if upgrade.authorization != "Bearer "+auth.ByJwt || upgrade.instanceId != auth.InstanceId.String() {
		t.Errorf("a default transport's upgrade carried %+v, not header auth", upgrade)
	}
	waitTestCarrierConnected(t, transport)
	if transport.authInBand(strategy.WebSocketCarrier()) {
		t.Error("a default transport authenticates in band")
	}
	if version := transport.authResidentMoveVersion(strategy.WebSocketCarrier()); version != ResidentMoveVersion {
		t.Errorf("a default transport's Auth would declare move version %d", version)
	}

	autoSettings := testingPlatformTransportSettings()
	autoSettings.H3PacketConnFactory = func(ctx context.Context) (net.PacketConn, error) {
		return nil, errors.New("this test reads the modes alone")
	}
	auto := NewPlatformTransport(ctx, strategy, NewRouteManager(ctx, "carrier-off-auto"), platform.url, auth, autoSettings)
	modes := auto.orderedModes()
	auto.Close()
	if !slices.Contains(modes, TransportModeH3) || !slices.Contains(modes, TransportModeH1) {
		t.Errorf("a default transport offers %v", modes)
	}
}

// A carrier opens only a ws or wss url with a host and no user.
func TestWebSocketCarrierOpensOnlyWebSocketUrls(t *testing.T) {
	for _, c := range []struct {
		url string
		ok  bool
	}{
		{url: "wss://platform.example", ok: true},
		{url: "ws://platform.example:8080/path", ok: true},
		{url: "https://platform.example", ok: false},
		{url: "wss://", ok: false},
		{url: "wss://user@platform.example", ok: false},
		{url: "platform.example", ok: false},
	} {
		err := checkWebSocketCarrierUrl(c.url)
		if (err == nil) != c.ok {
			t.Errorf("%q: %v", c.url, err)
		}
		if err != nil && !errors.Is(err, errWebSocketCarrierUrl) {
			t.Errorf("%q answers %v", c.url, err)
		}
	}
}

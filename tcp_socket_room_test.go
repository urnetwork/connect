//go:build linux || darwin

package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A loopback connection whose peer has read nothing.
func newTestingTcpPair(t *testing.T) (conn *net.TCPConn, peer *net.TCPConn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dialed, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dialed.Close() })
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { accepted.Close() })
	return dialed.(*net.TCPConn), accepted.(*net.TCPConn)
}

func newTestingTcpSocketRoom(t *testing.T, conn net.Conn) *TcpSocketRoom {
	t.Helper()
	room := TcpSocketBufferSettings{UnsentByteCount: 16 * 1024}.Room(conn)
	if room == nil {
		t.Fatal("no room to ask for")
	}
	return room
}

// Writes until the socket has no room and gets none: the peer reads nothing, so
// what the system still moves ends once the peer's buffer is full. Its last part
// goes only when the system's timer for a closed window has run, 200ms on Linux,
// so room has to stay away for longer than that.
func fillTestingTcpSocket(t *testing.T, conn net.Conn, room *TcpSocketRoom) (byteCount int64) {
	t.Helper()
	message := make([]byte, 4096)
	for room.Wait(t.Context(), 500*time.Millisecond) {
		n, err := conn.Write(message)
		byteCount += int64(n)
		if err != nil {
			t.Fatal(err)
		}
		if 64*1024*1024 < byteCount {
			t.Fatal("the socket always had room")
		}
	}
	return byteCount
}

// Starts a wait and returns its result once it is over. asked is closed when the
// wait has asked a second time, which it does once it waits.
func startTestingRoomWait(ctx context.Context, room *TcpSocketRoom, maxWait time.Duration) (asked chan struct{}, result chan bool) {
	asked = make(chan struct{})
	result = make(chan bool, 1)
	ask := room.ask
	questions := 0
	room.ask = func(fd uintptr) bool {
		found := ask(fd)
		if questions += 1; questions == 2 {
			close(asked)
		}
		return found
	}
	go func() {
		result <- room.Wait(ctx, maxWait)
	}()
	return asked, result
}

// A wait ends when the peer reads, and not by the deadline of a write long ago.
func TestTcpSocketRoomComesBackWhenThePeerReads(t *testing.T) {
	conn, peer := newTestingTcpPair(t)
	room := newTestingTcpSocketRoom(t, conn)
	byteCount := fillTestingTcpSocket(t, conn, room)
	if err := conn.SetWriteDeadline(time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	asked, result := startTestingRoomWait(t.Context(), room, time.Hour)
	<-asked
	select {
	case <-result:
		t.Fatal("the wait ended without room")
	default:
	}
	if n, err := io.CopyN(io.Discard, peer, byteCount); err != nil {
		t.Fatalf("%d of %d bytes arrived: %v", n, byteCount, err)
	}
	if !<-result {
		t.Fatal("no room although the peer read everything")
	}
}

// Its context, and the longest wait it is given, end a wait without room.
func TestTcpSocketRoomWaitEnds(t *testing.T) {
	for _, end := range []string{"context", "longest wait"} {
		conn, _ := newTestingTcpPair(t)
		room := newTestingTcpSocketRoom(t, conn)
		fillTestingTcpSocket(t, conn, room)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		maxWait := time.Hour
		if end == "longest wait" {
			maxWait = time.Millisecond
		}
		asked, result := startTestingRoomWait(ctx, room, maxWait)
		if end == "context" {
			<-asked
			cancel()
		}
		if <-result {
			t.Fatalf("%s: the wait ended with room", end)
		}
	}
}

// Holds the deadline that interrupts a wait.
type testingHeldInterruptConn struct {
	net.Conn
	begun   chan struct{}
	release chan struct{}
	set     atomic.Bool
}

func (self *testingHeldInterruptConn) SetWriteDeadline(deadline time.Time) error {
	if time.Now().Before(deadline) {
		return self.Conn.SetWriteDeadline(deadline)
	}
	close(self.begun)
	<-self.release
	defer self.set.Store(true)
	return self.Conn.SetWriteDeadline(deadline)
}

// When the context ends just as room comes, the wait's interruption does not
// outlast it: the next write, which may tell the peer why the connection ends,
// keeps the deadline its caller sets.
func TestTcpSocketRoomWaitLeavesNoLateInterruption(t *testing.T) {
	conn, _ := newTestingTcpPair(t)
	room := newTestingTcpSocketRoom(t, conn)
	held := &testingHeldInterruptConn{Conn: conn, begun: make(chan struct{}), release: make(chan struct{})}
	room.conn = held
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	questions := 0
	room.ask = func(uintptr) bool {
		// no room at first, and then together with the end of the context
		if questions += 1; questions == 2 {
			cancel()
			<-held.begun
			// long enough for a wait that does not look back to return first
			time.AfterFunc(50*time.Millisecond, func() { close(held.release) })
			room.found = true
		}
		return room.found
	}
	if !room.Wait(ctx, time.Hour) {
		t.Fatal("the wait ended without room")
	}
	if !held.set.Load() {
		t.Error("the wait returned before its interruption had")
	}
	if err := conn.SetWriteDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	<-held.release
	if _, err := conn.Write(make([]byte, 1)); err != nil {
		t.Fatalf("the write after the wait: %v", err)
	}
}

// A tls connection that closes while its writer waits for room does not wait for
// the line: its owner ends the context first, as a transport does.
func TestATlsConnectionClosesDuringATcpSocketRoomWait(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	server.StartTLS()
	t.Cleanup(server.Close)
	conn, peer := newTestingTcpPair(t)
	serverConn := tls.Server(peer, server.TLS)
	handshake := make(chan error, 1)
	go func() { handshake <- serverConn.Handshake() }()
	tlsConn := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-handshake; err != nil {
		t.Fatal(err)
	}
	room := newTestingTcpSocketRoom(t, tlsConn)
	fillTestingTcpSocket(t, tlsConn, room)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	asked, result := startTestingRoomWait(ctx, room, time.Hour)
	<-asked
	startTime := time.Now()
	cancel()
	// whether the notice still goes out is open, as it is during a write
	tlsConn.Close()
	// the notice has a deadline of 5s of its own
	if elapsed := time.Since(startTime); 4*time.Second < elapsed {
		t.Fatalf("the close took %s", elapsed)
	}
	if <-result {
		t.Fatal("the wait ended with room")
	}
}

// A reset connection has room, and the write reports the reset.
func TestTcpSocketRoomLeavesAResetToTheWrite(t *testing.T) {
	conn, peer := newTestingTcpPair(t)
	room := newTestingTcpSocketRoom(t, conn)
	fillTestingTcpSocket(t, conn, room)
	asked, result := startTestingRoomWait(t.Context(), room, time.Hour)
	<-asked
	peer.SetLinger(0)
	peer.Close()
	if !<-result {
		t.Fatal("the wait ended without room")
	}
	if _, err := conn.Write(make([]byte, 1)); err == nil {
		t.Fatal("a write to the reset connection succeeded")
	}
}

// Asking allocates nothing while there is room, and there is nothing to ask
// without an unsent byte count or without a socket of the system.
func TestTcpSocketRoomCostsNothingWithoutAWait(t *testing.T) {
	conn, _ := newTestingTcpPair(t)
	room := newTestingTcpSocketRoom(t, conn)
	ctx := t.Context()
	if allocations := testing.AllocsPerRun(100, func() {
		if !room.Wait(ctx, time.Hour) {
			t.Fatal("no room in a fresh connection")
		}
	}); allocations != 0 {
		t.Errorf("a question allocates %v times", allocations)
	}

	if room := (TcpSocketBufferSettings{SendByteCount: 64 * 1024}).Room(conn); room != nil {
		t.Error("room to ask for without an unsent byte count")
	}
	pipe, other := net.Pipe()
	defer pipe.Close()
	defer other.Close()
	room = TcpSocketBufferSettings{UnsentByteCount: 16 * 1024}.Room(pipe)
	if room != nil {
		t.Error("room to ask for without a socket")
	}
	if !room.Wait(ctx, 0) {
		t.Error("a connection without a socket has no room")
	}
}

// Everything a writer writes arrives when it waits for room before each write.
func TestAWriterThatWaitsForTcpSocketRoomLosesNothing(t *testing.T) {
	conn, peer := newTestingTcpPair(t)
	room := newTestingTcpSocketRoom(t, conn)
	const messageCount = 1024
	go func() {
		defer conn.CloseWrite()
		for i := range messageCount {
			if !room.Wait(t.Context(), time.Minute) {
				return
			}
			if _, err := conn.Write(bytes.Repeat([]byte{byte(i)}, 4096)); err != nil {
				return
			}
		}
	}()
	message := make([]byte, 4096)
	for i := range messageCount {
		if _, err := io.ReadFull(peer, message); err != nil {
			t.Fatalf("message %d of %d: %v", i, messageCount, err)
		}
		if bytes.Count(message, []byte{byte(i)}) != len(message) {
			t.Fatalf("message %d arrived changed", i)
		}
	}
}

// An H1 writer asks the socket below its connection, whatever its dial put in
// between, over both carriers. A layer it cannot look through would leave the
// connection without the wait, and nothing else would tell.
func TestAnH1WriterFindsTheSocketBelowEveryDial(t *testing.T) {
	resetH1UpgradeTestState(t)
	platform := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var conn H1MessageConn
		if r.Header.Get("Upgrade") == H1FramerProtocol {
			raw, err := AcceptFramedUpgrade(w, r, H1FramerProtocol, time.Second)
			if err != nil {
				return
			}
			framed, err := NewFramedMessageConn(raw, H1FramerProtocol, 65535, nil)
			if err != nil {
				return
			}
			conn = framed
		} else {
			upgrader := websocket.Upgrader{}
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			conn = ws
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(platform.Close)
	rootCas := x509.NewCertPool()
	rootCas.AddCert(platform.Certificate())

	socksRelay := newTestSocksRelay(t)
	vless := func(security string, network string, flow string) func(*ClientStrategySettings) {
		config := newTestVlessServer(t, security, network).config(flow)
		return func(settings *ClientStrategySettings) {
			settings.EnableNormal = false
			settings.VlessConfigs = []*VlessConfig{config}
		}
	}
	dials := []struct {
		name      string
		configure func(*ClientStrategySettings)
	}{
		{"normal", func(settings *ClientStrategySettings) {}},
		{"resilient", func(settings *ClientStrategySettings) {
			settings.EnableNormal = false
			settings.EnableResilient = true
		}},
		{"proxy", func(settings *ClientStrategySettings) {
			settings.ConnectSettings.ProxySettings = &ProxySettings{Network: "tcp", Address: socksRelay.listener.Addr().String()}
		}},
		{"host", func(settings *ClientStrategySettings) {
			settings.ConnectSettings.DialContextSettings = &DialContextSettings{DialContext: (&net.Dialer{}).DialContext}
		}},
		{"vless", vless(VlessSecurityNone, VlessNetworkTcp, VlessFlowNone)},
		{"vless vision", vless(VlessSecurityTls, VlessNetworkTcp, VlessFlowVision)},
		{"vless websocket", vless(VlessSecurityTls, VlessNetworkWs, VlessFlowNone)},
		{"vless http upgrade", vless(VlessSecurityNone, VlessNetworkHttpUpgrade, VlessFlowNone)},
	}
	for _, dial := range dials {
		for _, h1Plus := range []bool{true, false} {
			ctx, cancel := context.WithCancel(t.Context())
			clientSettings := DefaultClientStrategySettings()
			clientSettings.EnableNormal = true
			clientSettings.EnableResilient = false
			clientSettings.ExtenderDirectory = nil
			clientSettings.ConnectSettings.TlsConfig = &tls.Config{RootCAs: rootCas}
			dial.configure(clientSettings)
			strategy := NewClientStrategy(ctx, clientSettings)
			stats := &H1ConnectionStats{}
			settings := testingPlatformTransportSettings()
			settings.EnableH1Plus = h1Plus
			settings.H1Upgrade = testingH1UpgradeWithoutProbe()
			settings.H1ConnectionStats = stats
			settings.TcpSocketBuffer.UnsentByteCount = 16 * 1024
			rooms := make(chan *TcpSocketRoom, 1)
			settings.h1SocketRoomForTest = func(room *TcpSocketRoom) func(context.Context, time.Duration) bool {
				select {
				case rooms <- room:
				default:
				}
				return room.Wait
			}
			transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "h1 socket"),
				"wss://"+strings.TrimPrefix(platform.URL, "https://"), &ClientAuth{ByJwt: "testing", InstanceId: NewId()}, TransportModeH1, settings)
			select {
			case room := <-rooms:
				if room == nil {
					t.Errorf("%s over %s: the writer found no socket", h1CarrierName(h1Plus), dial.name)
				}
				if h1Plus != (0 < stats.Snapshot().H1PlusConnectionCount) {
					t.Errorf("%s over %s: the connection is not of the carrier this is about", h1CarrierName(h1Plus), dial.name)
				}
			case <-time.After(15 * time.Second):
				t.Errorf("%s over %s: the transport never connected", h1CarrierName(h1Plus), dial.name)
			}
			transport.Close()
			strategy.Close()
			cancel()
		}
	}
	if socksRelay.relayed.Load() == 0 {
		t.Error("no connection went through the proxy")
	}
}

// The layers of a move's dial and of an accepted h1+ connection, in one stack.
func TestTcpConnBelowAMovedAndAnAcceptedConnection(t *testing.T) {
	conn, _ := newTestingTcpPair(t)
	framed, err := NewFramedMessageConn(&httpUpgradeConn{Conn: NewWebSocketWriteBatchConn(&moveDialConn{Conn: conn})}, H1FramerProtocol, 65535, nil)
	if err != nil {
		t.Fatal(err)
	}
	if found := tcpConnBelow(framed); found != conn {
		t.Fatalf("found %v", found)
	}
}

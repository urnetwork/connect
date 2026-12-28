//go:build linux && !android

package extender

import (
	"context"
	"net"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/v2026"
)

// What the system answers for one TCP socket.
type testTcpSocketSizes struct {
	unsent  int
	send    int
	receive int
}

// Linux stores a send or receive request doubled.
func testTcpSocketSizesOf(settings connect.TcpSocketBufferSettings) testTcpSocketSizes {
	return testTcpSocketSizes{
		unsent:  int(settings.UnsentByteCount),
		send:    2 * int(settings.SendByteCount),
		receive: 2 * int(settings.ReceiveByteCount),
	}
}

func readTestTcpSocketSizes(t *testing.T, raw syscall.RawConn) testTcpSocketSizes {
	t.Helper()
	var sizes testTcpSocketSizes
	read := func(fd uintptr, level int, option int) int {
		value, err := unix.GetsockoptInt(int(fd), level, option)
		if err != nil {
			t.Fatalf("read socket option %d/%d: %v", level, option, err)
		}
		return value
	}
	if err := raw.Control(func(fd uintptr) {
		sizes = testTcpSocketSizes{
			unsent:  read(fd, unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT),
			send:    read(fd, unix.SOL_SOCKET, unix.SO_SNDBUF),
			receive: read(fd, unix.SOL_SOCKET, unix.SO_RCVBUF),
		}
	}); err != nil {
		t.Fatal(err)
	}
	return sizes
}

// The open TCP sockets of one stage of a connection.
type testTcpSockets struct {
	stateLock sync.Mutex
	raws      []syscall.RawConn
}

func (self *testTcpSockets) add(raw syscall.RawConn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.raws = append(self.raws, raw)
}

func (self *testTcpSockets) addConn(conn net.Conn) {
	if raw, err := conn.(*net.TCPConn).SyscallConn(); err == nil {
		self.add(raw)
	}
}

// Requires at least one socket, and the unsent and send sizes on each.
func (self *testTcpSockets) requireSendSizes(t *testing.T, what string, want testTcpSocketSizes) {
	t.Helper()
	raws := func() []syscall.RawConn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.raws)
	}()
	if len(raws) == 0 {
		t.Fatalf("no %s socket", what)
	}
	for i, raw := range raws {
		if sizes := readTestTcpSocketSizes(t, raw); sizes.unsent != want.unsent || sizes.send != want.send {
			t.Errorf("%s socket %d has %+v, want the unsent and send sizes of %+v", what, i, sizes, want)
		}
	}
}

type testTcpSocketListener struct {
	net.Listener
	sockets *testTcpSockets
}

func (self *testTcpSocketListener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err == nil {
		self.sockets.addConn(conn)
	}
	return conn, err
}

// An h1 transport through an extender crosses three sockets that send: the
// client's to the extender, which takes the transport's sizes, and the
// extender's accepted and forward ones, which take the extender's. The
// extender's listener and dial are the host's own here, as a provider's are.
func TestAnExtendedH1TransportSetsTheTcpSocketBuffersOfEachHop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clientBuffer := connect.TcpSocketBufferSettings{UnsentByteCount: 24 * 1024, SendByteCount: 80 * 1024, ReceiveByteCount: 72 * 1024}
	extenderBuffer := connect.TcpSocketBufferSettings{UnsentByteCount: 28 * 1024, SendByteCount: 88 * 1024}

	client, accepted, forward := &testTcpSockets{}, &testTcpSockets{}, &testTcpSockets{}
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.TcpSocketBuffer = extenderBuffer
		listen, dial := settings.Listen, settings.DialContext
		settings.Listen = func(network string, address string) (net.Listener, error) {
			listener, err := listen(network, address)
			if err != nil {
				return nil, err
			}
			return &testTcpSocketListener{Listener: listener, sockets: accepted}, nil
		}
		settings.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err == nil {
				forward.addConn(conn)
			}
			return conn, err
		}
	})
	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.ConnectSettings = *fixture.connectSettings()
	strategySettings.ConnectSettings.DialControl = func(network string, address string, raw syscall.RawConn) error {
		client.add(raw)
		return nil
	}
	strategySettings.EnableNormal = false
	strategySettings.EnableResilient = false
	strategySettings.ExtenderConfigs = []*connect.ExtenderConfig{fixture.extenderConfig(connect.ExtenderCarrierTcp)}
	clientStrategy := connect.NewClientStrategy(ctx, strategySettings)
	t.Cleanup(clientStrategy.Close)

	transportSettings := connect.DefaultPlatformTransportSettings()
	transportSettings.ReconnectJitter = 0
	// one socket for each hop: the fixture's destination speaks only WebSocket
	transportSettings.EnableH1Plus = false
	transportSettings.TcpSocketBuffer = clientBuffer
	transport := connect.NewPlatformTransportWithTargetMode(
		ctx,
		clientStrategy,
		connect.NewRouteManager(ctx, "extender-socket-buffers"),
		testPlatformWsUrl,
		&connect.ClientAuth{ByJwt: "testing", InstanceId: connect.NewId(), AppVersion: "testing"},
		connect.TransportModeH1,
		transportSettings,
	)
	t.Cleanup(transport.Close)
	waitForTransport(t, transport, "the transport never connected through the extender", transport.IsConnected)

	client.requireSendSizes(t, "client", testTcpSocketSizesOf(clientBuffer))
	accepted.requireSendSizes(t, "extender's accepted", testTcpSocketSizesOf(extenderBuffer))
	forward.requireSendSizes(t, "extender's forward", testTcpSocketSizesOf(extenderBuffer))
}

// An extender that opens its own listener and dials the next hop itself sets
// both, the receive size on the accepted connection among them.
func TestAnExtendersOwnListenerAndHopDialSetTheTcpSocketBuffers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	settings := DefaultExtenderSettings()
	settings.TcpSocketBuffer = connect.TcpSocketBufferSettings{UnsentByteCount: 24 * 1024, SendByteCount: 80 * 1024, ReceiveByteCount: 72 * 1024}
	server := NewExtenderServer(ctx, nil, nil, nil, &net.Dialer{}, settings)
	defer server.Close()
	want := testTcpSocketSizesOf(settings.TcpSocketBuffer)

	listener, err := server.listenTcp("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	hopConn, err := server.newNLayerConnectSettings().DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer hopConn.Close()
	acceptedConn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer acceptedConn.Close()

	hop := &testTcpSockets{}
	hop.addConn(hopConn)
	hop.requireSendSizes(t, "hop", want)
	raw, err := acceptedConn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if sizes := readTestTcpSocketSizes(t, raw); sizes != want {
		t.Errorf("the accepted socket has %+v, want %+v", sizes, want)
	}
}

// A transport asks its own socket for room below a connection through an
// extender, a camouflaged one alike.
func TestAnExtendedConnectionIsAskedForTcpSocketRoom(t *testing.T) {
	seed, identityPublicKey, realityPublicKey := newCamouflageKeys(t)
	defer connect.Testing_SetBorrowDomains([]string{testBorrowName})()
	defer connect.Testing_HoldExtenderTcpCamouflageStagger()()
	for _, camouflaged := range []bool{false, true} {
		fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
			if camouflaged {
				settings.CamouflageEnabled = true
				settings.IdentityKeySeed = seed
			}
		})
		extenderConfig := fixture.extenderConfig(connect.ExtenderCarrierTcp)
		if camouflaged {
			extenderConfig = camouflageClientConfig(fixture, identityPublicKey, realityPublicKey)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		conn, err := connect.NewExtenderDialTlsContext(fixture.connectSettings(), extenderConfig)(ctx, "tcp", "dest.example:443")
		cancel()
		if err != nil {
			t.Fatalf("camouflaged %t: %v", camouflaged, err)
		}
		if (connect.TcpSocketBufferSettings{UnsentByteCount: 16 * 1024}).Room(conn) == nil {
			t.Errorf("camouflaged %t: no socket was found below the connection", camouflaged)
		}
		conn.Close()
		if count := fixture.server.CamouflageStats().AuthenticatedCount; (0 < count) != camouflaged {
			t.Errorf("camouflaged %t: %d camouflaged connections", camouflaged, count)
		}
	}
}

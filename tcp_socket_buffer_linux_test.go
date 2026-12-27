//go:build linux && !android

package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Sizes no system default has, below the most any Linux host grants.
func testingTcpSocketBufferSettings() TcpSocketBufferSettings {
	return TcpSocketBufferSettings{
		UnsentByteCount:  kib(24),
		SendByteCount:    kib(80),
		ReceiveByteCount: kib(72),
	}
}

// What the system answers for one TCP socket. Linux stores a send or receive
// request doubled.
type testingTcpSocketSizes struct {
	unsent  int
	send    int
	receive int
}

func testingTcpSocketSizesOf(settings TcpSocketBufferSettings) testingTcpSocketSizes {
	return testingTcpSocketSizes{
		unsent:  int(settings.UnsentByteCount),
		send:    2 * int(settings.SendByteCount),
		receive: 2 * int(settings.ReceiveByteCount),
	}
}

func readTestingTcpSocketSizes(t *testing.T, fd int) testingTcpSocketSizes {
	t.Helper()
	read := func(level int, option int) int {
		value, err := unix.GetsockoptInt(fd, level, option)
		if err != nil {
			t.Fatalf("read socket option %d/%d: %v", level, option, err)
		}
		return value
	}
	return testingTcpSocketSizes{
		unsent:  read(unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT),
		send:    read(unix.SOL_SOCKET, unix.SO_SNDBUF),
		receive: read(unix.SOL_SOCKET, unix.SO_RCVBUF),
	}
}

func readTestingTcpConnSizes(t *testing.T, conn *net.TCPConn) testingTcpSocketSizes {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var sizes testingTcpSocketSizes
	if err := raw.Control(func(fd uintptr) {
		sizes = readTestingTcpSocketSizes(t, int(fd))
	}); err != nil {
		t.Fatal(err)
	}
	return sizes
}

// Every TCP socket the dialers of a ConnectSettings open, by the address each
// dials. It holds a descriptor of its own for each, so a connected socket can be
// read whether its dial won, lost a race or ended.
type testingDialedSockets struct {
	stateLock sync.Mutex
	fds       map[string][]int
}

func observeTestingDialedSockets(t *testing.T, settings *ConnectSettings) *testingDialedSockets {
	t.Helper()
	sockets := &testingDialedSockets{fds: map[string][]int{}}
	settings.DialControl = func(network string, address string, raw syscall.RawConn) error {
		if !strings.HasPrefix(network, "tcp") {
			return nil
		}
		var fd int
		var dupErr error
		if err := raw.Control(func(socket uintptr) {
			fd, dupErr = unix.FcntlInt(socket, unix.F_DUPFD_CLOEXEC, 0)
		}); err != nil {
			return err
		}
		if dupErr != nil {
			return dupErr
		}
		sockets.stateLock.Lock()
		defer sockets.stateLock.Unlock()
		sockets.fds[address] = append(sockets.fds[address], fd)
		return nil
	}
	t.Cleanup(sockets.forget)
	return sockets
}

func (self *testingDialedSockets) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, fds := range self.fds {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}
	clear(self.fds)
}

func (self *testingDialedSockets) count(address string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.fds[address])
}

// The sockets dialed to the address whose connection stands. A dial that lost its
// race may end before it connects, and until then a socket has the size that Linux
// gives every new one, not the one for its connection.
func (self *testingDialedSockets) connected(t *testing.T, address string) []int {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	fds := []int{}
	for _, fd := range self.fds[address] {
		if _, err := unix.Getpeername(fd); err == nil {
			fds = append(fds, fd)
		} else if err != unix.ENOTCONN {
			t.Fatalf("read the peer of a socket to %s: %v", address, err)
		}
	}
	return fds
}

// Requires at least one connected socket to the address, and the sizes on each.
func (self *testingDialedSockets) requireSizes(t *testing.T, what string, address string, want testingTcpSocketSizes) {
	t.Helper()
	fds := self.connected(t, address)
	if len(fds) == 0 {
		t.Fatalf("%s: no socket is connected to %s", what, address)
	}
	for i, fd := range fds {
		if sizes := readTestingTcpSocketSizes(t, fd); sizes != want {
			t.Errorf("%s: socket %d to %s has %+v, want %+v", what, i, address, sizes, want)
		}
	}
}

// The sizes of a socket nobody set, dialed as a transport's socket is.
func testingSystemTcpSocketSizes(t *testing.T, address string) testingTcpSocketSizes {
	t.Helper()
	connectSettings := DefaultConnectSettings()
	sockets := observeTestingDialedSockets(t, connectSettings)
	conn, err := connectSettings.DialContext(t.Context(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return readTestingTcpSocketSizes(t, sockets.connected(t, address)[0])
}

// An h1 transport's first connection and its reconnect, over a strategy of its
// own family and over the shared one, each open their sockets with the
// transport's sizes.
func TestH1TransportSetsItsTcpSocketBuffers(t *testing.T) {
	restore := swapControlFamilyProbe(func(int) bool { return true })
	defer restore()
	for _, ipFamily := range []int{0, 4} {
		ctx, cancel := context.WithCancel(t.Context())
		platform := newTestingPlatformServer(t)
		address := strings.TrimPrefix(platform.url, "ws://")
		clientSettings := DefaultClientStrategySettings()
		sockets := observeTestingDialedSockets(t, &clientSettings.ConnectSettings)
		settings := testingFamilyTransportSettings()
		settings.TcpSocketBuffer = testingTcpSocketBufferSettings()
		connections := observeTestingTransportConnections(settings)
		var transport *PlatformTransport
		if ipFamily == 0 {
			strategy := NewClientStrategy(ctx, clientSettings)
			t.Cleanup(strategy.Close)
			transport = NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "socket buffers"),
				platform.url, testingFamilyAuth(), TransportModeH1, settings)
			t.Cleanup(transport.Close)
		} else {
			transport = newTestingPinnedTransport(t, ctx, clientSettings, platform.url, ipFamily, settings)
		}
		if counts, ok := waitTestingTransportConnections(connections, 15*time.Second, func(counts testingTransportConnectionCounts) bool {
			return 1 <= counts.connected
		}); !ok {
			t.Fatalf("ipv%d: the transport never connected: %+v", ipFamily, counts)
		}
		want := testingTcpSocketSizesOf(settings.TcpSocketBuffer)
		sockets.requireSizes(t, "first connection", address, want)

		// the next sockets are the reconnect's alone
		sockets.forget()
		platform.closeConns()
		if counts, ok := waitTestingTransportConnections(connections, 15*time.Second, func(counts testingTransportConnectionCounts) bool {
			return 2 <= counts.connected
		}); !ok {
			t.Fatalf("ipv%d: the transport never reconnected: %+v", ipFamily, counts)
		}
		sockets.requireSizes(t, "reconnect", address, want)
		transport.Close()
		cancel()
	}
}

// Every kind of dialer a strategy holds sets the sockets it opens: the normal
// one, each resilient one and a VLESS server's, over tls and without it.
func TestEveryStrategyDialerSetsTheTcpSocketBuffers(t *testing.T) {
	destination := newTestVlessDestination(t)
	vlessServer := newTestVlessServer(t, VlessSecurityNone, VlessNetworkTcp)
	clientSettings := DefaultClientStrategySettings()
	clientSettings.EnableNormal = true
	clientSettings.EnableResilient = true
	clientSettings.ExtenderDirectory = nil
	clientSettings.ConnectSettings.TlsConfig = destination.tlsConfig
	clientSettings.VlessConfigs = []*VlessConfig{vlessServer.config(VlessFlowNone)}
	sockets := observeTestingDialedSockets(t, &clientSettings.ConnectSettings)
	strategy := NewClientStrategy(t.Context(), clientSettings)
	t.Cleanup(strategy.Close)

	tcpSocketBuffer := testingTcpSocketBufferSettings()
	want := testingTcpSocketSizesOf(tcpSocketBuffer)
	address := strings.TrimPrefix(destination.server.URL, "https://")
	kinds := []string{}
	for dialer := range strategy.dialers {
		kinds = append(kinds, dialer.description)
		wsDialer := dialer.WsDialer(strategy.settings)
		dials := []struct {
			name string
			dial DialContextFunction
		}{
			{"tls", wsDialer.NetDialTLSContext},
			{"plain", wsDialer.NetDialContext},
		}
		for _, dial := range dials {
			if dial.dial == nil {
				t.Fatalf("%s: no %s dial", dialer.description, dial.name)
			}
			sockets.forget()
			ctx, cancel := context.WithTimeout(withTcpSocketBuffer(t.Context(), tcpSocketBuffer), 15*time.Second)
			conn, err := dial.dial(ctx, "tcp", address)
			cancel()
			if err != nil {
				t.Fatalf("%s: %s dial: %v", dialer.description, dial.name, err)
			}
			conn.Close()
			dialedAddresses := func() []string {
				sockets.stateLock.Lock()
				defer sockets.stateLock.Unlock()
				addresses := []string{}
				for dialedAddress := range sockets.fds {
					addresses = append(addresses, dialedAddress)
				}
				return addresses
			}()
			if len(dialedAddresses) == 0 {
				t.Fatalf("%s: the %s dial opened no socket of the strategy's dialer", dialer.description, dial.name)
			}
			for _, dialedAddress := range dialedAddresses {
				sockets.requireSizes(t, dialer.description+" "+dial.name, dialedAddress, want)
			}
		}
	}
	// the fixture holds the kinds this test is about
	if len(kinds) < 3 || !slices.Contains(kinds, "normal") {
		t.Fatalf("the strategy holds only %v", kinds)
	}
}

// The socket to a space's proxy carries the transport, so it takes the sizes.
func TestAProxiedDialSetsTheTcpSocketBuffers(t *testing.T) {
	socks := newTestSocksRecorder(t)
	proxyAddress := socks.listener.Addr().String()
	connectSettings := DefaultConnectSettings()
	connectSettings.ProxySettings = &ProxySettings{Network: "tcp", Address: proxyAddress}
	sockets := observeTestingDialedSockets(t, connectSettings)
	tcpSocketBuffer := testingTcpSocketBufferSettings()
	ctx, cancel := context.WithTimeout(withTcpSocketBuffer(t.Context(), tcpSocketBuffer), 15*time.Second)
	defer cancel()
	// the recorder refuses the target, once the socket to it is open
	if conn, err := connectSettings.DialContext(ctx, "tcp", "192.0.2.1:443"); err == nil {
		conn.Close()
	}
	sockets.requireSizes(t, "proxy", proxyAddress, testingTcpSocketSizesOf(tcpSocketBuffer))
}

// A host that supplies the dial opens the sockets itself: they take the unsent
// and send sizes once they are connected, and never the receive size.
func TestAHostSuppliedDialTakesTheTcpSocketBuffersOnceConnected(t *testing.T) {
	platform := newTestingPlatformServer(t)
	address := strings.TrimPrefix(platform.url, "ws://")
	var hostConn *net.TCPConn
	connectSettings := DefaultConnectSettings()
	connectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err == nil {
				hostConn = conn.(*net.TCPConn)
			}
			return conn, err
		},
	}
	tcpSocketBuffer := testingTcpSocketBufferSettings()
	conn, err := connectSettings.DialContext(withTcpSocketBuffer(t.Context(), tcpSocketBuffer), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	want := testingTcpSocketSizesOf(tcpSocketBuffer)
	sizes := readTestingTcpConnSizes(t, hostConn)
	if sizes.unsent != want.unsent || sizes.send != want.send {
		t.Fatalf("the host's socket has %+v, want the unsent and send sizes of %+v", sizes, want)
	}
	if sizes.receive == want.receive {
		t.Fatalf("the host's connected socket took the receive size: %+v", sizes)
	}
}

// The socket prepared for a transport's replacement is that transport's, and is
// dialed before the transport exists.
func TestAPreparedReplacementSetsItsTcpSocketBuffers(t *testing.T) {
	platform := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the preparation sent an http request")
	}))
	t.Cleanup(platform.Close)
	strategy, dialer := newDeliveryTestStrategy(t, platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone())
	sockets := observeTestingDialedSockets(t, &strategy.settings.ConnectSettings)
	address := strings.TrimPrefix(platform.URL, "https://")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	settings := DefaultPlatformTransportSettings()
	settings.PlatformTransportBudget = NewPlatformTransportBudget(2*settings.H1MemoryReservationByteCount(), 2)
	settings.TcpSocketBuffer = testingTcpSocketBufferSettings()
	preparation := strategy.prepareReplacementH1(ctx, "wss://"+address, settings)
	if preparation == nil {
		t.Fatal("the replacement was not prepared")
	}
	conn, reservation := preparation.take(ctx, dialer, address)
	if conn == nil {
		t.Fatal("the preparation has no connection")
	}
	defer reservation.Release()
	defer conn.Close()
	if tcpConnBelow(conn) == nil {
		t.Error("no socket was found below the prepared connection")
	}
	sockets.requireSizes(t, "prepared replacement", address, testingTcpSocketSizesOf(settings.TcpSocketBuffer))
}

// Each connection a listener accepts takes the sizes: over the listener the
// settings open, with Go's defaults, which on Linux is a multipath TCP socket
// that does not pass the unsent size on, over one that was open already, which
// takes no receive size, and below tls.
func TestAnAcceptedConnectionTakesTheTcpSocketBuffers(t *testing.T) {
	tcpSocketBuffer := testingTcpSocketBufferSettings()
	want := testingTcpSocketSizesOf(tcpSocketBuffer)
	accept := func(listener net.Listener) *net.TCPConn {
		t.Helper()
		t.Cleanup(func() { listener.Close() })
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		acceptedConn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { acceptedConn.Close() })
		return acceptedConn.(*net.TCPConn)
	}

	controls := 0
	listener, err := tcpSocketBuffer.Listen(t.Context(), net.ListenConfig{
		Control: func(string, string, syscall.RawConn) error {
			controls += 1
			return nil
		},
	}, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if sizes := readTestingTcpConnSizes(t, accept(listener)); sizes != want {
		t.Errorf("over the settings' listener: %+v, want %+v", sizes, want)
	}
	if controls != 1 {
		t.Errorf("the listener's own control ran %d times, want once", controls)
	}

	openListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sizes := readTestingTcpConnSizes(t, accept(tcpSocketBuffer.Listener(openListener)))
	if sizes.unsent != want.unsent || sizes.send != want.send || sizes.receive == want.receive {
		t.Errorf("over an open listener: %+v, want the unsent and send sizes of %+v", sizes, want)
	}

	systemListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conn := accept(systemListener)
	system := readTestingTcpConnSizes(t, conn)
	if system.unsent == want.unsent || system.send == want.send {
		t.Fatalf("the system's own sizes are the test's: %+v", system)
	}
	tcpSocketBuffer.Apply(tls.Server(conn, &tls.Config{}))
	if sizes := readTestingTcpConnSizes(t, conn); sizes.unsent != want.unsent || sizes.send != want.send {
		t.Errorf("below tls: %+v, want the unsent and send sizes of %+v", sizes, want)
	}
}

// Without any size set, a listener is the system's own.
func TestAListenerWithoutTcpSocketBuffersIsTheSystems(t *testing.T) {
	listener, err := TcpSocketBufferSettings{}.Listen(t.Context(), net.ListenConfig{}, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if _, ok := listener.(*net.TCPListener); !ok {
		t.Fatalf("the listener is a %T", listener)
	}
	if (TcpSocketBufferSettings{}).Listener(listener) != listener {
		t.Fatal("an open listener was wrapped")
	}
	if missing := testingTcpSocketBufferSettings().Listener(nil); missing != nil {
		t.Fatalf("a missing listener became a %T", missing)
	}
}

// Only a transport's dial carries its sizes: the sockets its strategy opens for
// an api request keep the system's. A transport's own have a size for what they
// hold unsent by default, on every memory target, and keep the system's else.
func TestOtherSocketsKeepTheSystemTcpSocketBuffers(t *testing.T) {
	platform := newTestingPlatformServer(t)
	address := strings.TrimPrefix(platform.url, "ws://")
	system := testingSystemTcpSocketSizes(t, address)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	t.Cleanup(apiServer.Close)
	clientSettings := DefaultClientStrategySettings()
	sockets := observeTestingDialedSockets(t, &clientSettings.ConnectSettings)
	strategy := NewClientStrategy(t.Context(), clientSettings)
	t.Cleanup(strategy.Close)
	requestCtx, requestCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer requestCancel()
	if _, err := HttpGetWithStrategyRaw(requestCtx, strategy, apiServer.URL, ""); err != nil {
		t.Fatal(err)
	}
	sockets.requireSizes(t, "api request", strings.TrimPrefix(apiServer.URL, "http://"), system)

	mobile := DefaultPlatformTransportSettingsWithMemoryTarget(mib(32))
	ApplyMobilePlatformTransportMemoryPolicy(mobile, mib(32))
	for _, settings := range []*PlatformTransportSettings{
		DefaultPlatformTransportSettings(),
		DefaultPlatformTransportSettingsWithMemoryTarget(mib(32)),
		mobile,
	} {
		if want := (TcpSocketBufferSettings{UnsentByteCount: kib(16)}); settings.TcpSocketBuffer != want {
			t.Fatalf("the default settings set %+v, want %+v", settings.TcpSocketBuffer, want)
		}
	}
	settings := testingPlatformTransportSettings()
	connections := observeTestingTransportConnections(settings)
	transport := NewPlatformTransportWithTargetMode(t.Context(), strategy, NewRouteManager(t.Context(), "default socket buffers"),
		platform.url, testingFamilyAuth(), TransportModeH1, settings)
	t.Cleanup(transport.Close)
	if counts, ok := waitTestingTransportConnections(connections, 15*time.Second, func(counts testingTransportConnectionCounts) bool {
		return 1 <= counts.connected
	}); !ok {
		t.Fatalf("the transport never connected: %+v", counts)
	}
	system.unsent = int(settings.TcpSocketBuffer.UnsentByteCount)
	sockets.requireSizes(t, "default transport", address, system)
}

// Asking a socket for room gives it the unsent size, whoever opened it, and
// leaves its other sizes alone.
func TestTcpSocketRoomSetsTheUnsentByteCount(t *testing.T) {
	conn, _ := newTestingTcpPair(t)
	system := readTestingTcpConnSizes(t, conn)
	settings := testingTcpSocketBufferSettings()
	if settings.Room(conn) == nil {
		t.Fatal("no room to ask for")
	}
	want := testingTcpSocketSizes{unsent: testingTcpSocketSizesOf(settings).unsent, send: system.send, receive: system.receive}
	if sizes := readTestingTcpConnSizes(t, conn); sizes != want {
		t.Fatalf("the socket has %+v, want %+v", sizes, want)
	}
}

// A write waits once the socket holds as much unsent as the settings allow,
// far below the send buffer, which the system goes on sizing.
func TestAWriteWaitsForTheUnsentByteCount(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	connectSettings := DefaultConnectSettings()
	tcpSocketBuffer := TcpSocketBufferSettings{UnsentByteCount: kib(16)}
	conn, err := connectSettings.DialContext(withTcpSocketBuffer(t.Context(), tcpSocketBuffer), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// accepted and never read
	peerConn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close()

	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	message := make([]byte, 4096)
	unsentByteCount := 0
	sendByteCount := 0
	written := 0
	if err := raw.Control(func(fd uintptr) {
		sendByteCount = readTestingTcpSocketSizes(t, int(fd)).send
		for written < 2*sendByteCount+int(mib(16)) {
			n, writeErr := unix.Write(int(fd), message)
			if errors.Is(writeErr, unix.EAGAIN) {
				unsentByteCount, err = unix.IoctlGetInt(int(fd), unix.SIOCOUTQNSD)
				return
			}
			if writeErr != nil {
				err = writeErr
				return
			}
			written += n
		}
		err = errors.New("the socket never made a write wait")
	}); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	// the write in which the socket reaches it goes in whole
	if limit := int(tcpSocketBuffer.UnsentByteCount) + int(kib(64)); limit < unsentByteCount {
		t.Fatalf("the socket held %d unsent when a write waited, want at most %d", unsentByteCount, limit)
	}
	if sendByteCount < int(mib(1)) {
		t.Logf("this host's send buffer is %d, so it could have made the write wait", sendByteCount)
	}
}

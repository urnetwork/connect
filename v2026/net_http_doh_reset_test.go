package connect

// A DoH connection that is given up before it answered leaves nothing behind:
// the tun's stack lets go of its socket at once (dohPathConn.opened,
// TunTcpConn.CloseWithReset). A connection that answered closes as before, and
// a canceled request does not end the connection other requests share.

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip"
)

// The longest a test waits for an event that always comes.
const testDohResetGuard = 60 * time.Second

// A tun whose tunnel stalls: a SYN is answered, and nothing after it.
type testDohSilentPeer struct {
	tun *Tun
	// one element for each connection's first payload
	asked chan struct{}
	// each connection's first FIN or RST
	ends chan *parsedTcp
	// a FIN is answered with a reset, as by a peer that is there
	answersFin atomic.Bool
}

func newTestDohSilentPeer(t *testing.T, tlsTimeout time.Duration) *testDohSilentPeer {
	t.Helper()
	return newTestDohSilentPeerWithClock(t, tlsTimeout, nil)
}

// The peer of a tun whose stack runs on clock, nil for the host's.
func newTestDohSilentPeerWithClock(t *testing.T, tlsTimeout time.Duration, clock tcpip.Clock) *testDohSilentPeer {
	t.Helper()
	settings := DefaultTunSettings()
	settings.testingClock = clock
	settings.Log = NewNoopLogger()
	settings.DisableIpv6 = true
	settings.DohTlsTimeout = tlsTimeout
	tun, err := CreateTunWithResolver(t.Context(), settings, &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{"https://192.0.2.53/dns-query"},
	})
	if err != nil {
		t.Fatal(err)
	}
	peer := &testDohSilentPeer{
		tun:   tun,
		asked: make(chan struct{}, 1024),
		ends:  make(chan *parsedTcp, 1024),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		peer.run()
	}()
	t.Cleanup(func() {
		tun.Close()
		<-done
	})
	return peer
}

func (self *testDohSilentPeer) run() {
	askedPorts := map[uint16]bool{}
	endedPorts := map[uint16]bool{}
	for {
		packet, err := self.tun.Read()
		if err != nil {
			return
		}
		_, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
		segment := &parsedTcp{}
		if !ok || !parseTcpPacket(sourceIp, destinationIp, append([]byte(nil), transport...), segment) {
			MessagePoolReturn(packet)
			continue
		}
		segment.sourceIp = append(net.IP(nil), sourceIp...)
		segment.destinationIp = append(net.IP(nil), destinationIp...)
		MessagePoolReturn(packet)
		switch {
		case segment.syn:
			// a port can come again
			delete(askedPorts, segment.sourcePort)
			delete(endedPorts, segment.sourcePort)
			self.tun.Write(orphanRstSynAck(segment, 9000))
		case segment.fin || segment.rst:
			if !segment.rst && self.answersFin.Load() {
				self.tun.Write(testDohFinReset(segment))
			}
			if !endedPorts[segment.sourcePort] {
				endedPorts[segment.sourcePort] = true
				self.ends <- segment
			}
		case 0 < len(segment.payload):
			if !askedPorts[segment.sourcePort] {
				askedPorts[segment.sourcePort] = true
				self.asked <- struct{}{}
			}
		}
	}
}

// The reset a peer answers fin with.
func testDohFinReset(fin *parsedTcp) []byte {
	path := &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        fin.destinationIp,
		SourcePort:      int(fin.destinationPort),
		DestinationIp:   fin.sourceIp,
		DestinationPort: int(fin.sourcePort),
	}
	packet, tcpHeader := ipTransportPacket(path, ipProtocolNumberTcp, TcpHeaderSizeWithoutExtensions)
	binary.BigEndian.PutUint16(tcpHeader[0:2], uint16(path.SourcePort))
	binary.BigEndian.PutUint16(tcpHeader[2:4], uint16(path.DestinationPort))
	binary.BigEndian.PutUint32(tcpHeader[4:8], fin.ackNumber)
	binary.BigEndian.PutUint32(tcpHeader[8:12], fin.seq+uint32(len(fin.payload))+1)
	tcpHeader[12] = byte(TcpHeaderSizeWithoutExtensions/4) << 4
	tcpHeader[13] = tcpFlagRst | tcpFlagAck
	binary.BigEndian.PutUint16(tcpHeader[16:18], ipPathTransportChecksum(path, ipProtocolNumberTcp, tcpHeader))
	return packet
}

// Asks for one name until the returned function is called.
func (self *testDohSilentPeer) ask() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		self.tun.DohCache().QueryResult(ctx, "A", "page.example")
	}()
	return func() {
		cancel()
		<-done
	}
}

// How the first connection that ends was closed.
func (self *testDohSilentPeer) firstEnd(t *testing.T) *parsedTcp {
	t.Helper()
	select {
	case end := <-self.ends:
		return end
	case <-time.After(testDohResetGuard):
		t.Fatal("no connection was closed")
		return nil
	}
}

// Waits until the tun's stack holds no tcp socket.
func (self *testDohSilentPeer) waitNoSocket(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(testDohResetGuard); ; {
		count := len(self.tun.stack.RegisteredEndpoints())
		if count == 0 {
			return
		}
		if deadline.Before(time.Now()) {
			t.Fatalf("the stack still holds %d sockets of connections that were given up", count)
		}
		time.Sleep(time.Millisecond)
	}
}

// Root cause: a handshake that runs out of time closed its connection with a
// FIN. While the tunnel carries nothing no one acknowledges it, so the stack
// kept the socket, about 11 KiB that no budget counts, and sent the FIN and
// the handshake's bytes again until its retries ran out. A page of 128 names
// over a tunnel that stalled left more than 500 of these in 85 s. Pinned: the
// connection is reset, and the stack holds no socket of it.
func TestDohConnectionGivenUpInItsHandshakeLeavesNoSocket(t *testing.T) {
	peer := newTestDohSilentPeer(t, 50*time.Millisecond)
	stop := peer.ask()
	end := peer.firstEnd(t)
	stop()
	if !end.rst || end.fin {
		t.Fatalf("a connection given up in its handshake ended with fin %t rst %t, expected a reset", end.fin, end.rst)
	}
	peer.waitNoSocket(t)
}

// The same for the connection a network change retires in its handshake.
func TestDohConnectionRetiredInItsHandshakeLeavesNoSocket(t *testing.T) {
	peer := newTestDohSilentPeer(t, time.Hour)
	stop := peer.ask()
	select {
	case <-peer.asked:
	case <-time.After(testDohResetGuard):
		t.Fatal("the handshake did not begin")
	}
	// the lookup must not ask again on the new path
	stop()
	peer.tun.DohCache().NetworkChanged()
	end := peer.firstEnd(t)
	if !end.rst || end.fin {
		t.Fatalf("a connection retired in its handshake ended with fin %t rst %t, expected a reset", end.fin, end.rst)
	}
	peer.waitNoSocket(t)
}

// A connection that records whether it was closed or reset first.
type testResetConn struct {
	net.Conn
	endOnce sync.Once
	ended   chan struct{}
	reset   bool
}

func newTestResetConn(conn net.Conn) *testResetConn {
	return &testResetConn{Conn: conn, ended: make(chan struct{})}
}

func (self *testResetConn) end(reset bool) {
	self.endOnce.Do(func() {
		self.reset = reset
		close(self.ended)
	})
}

func (self *testResetConn) Close() error {
	self.end(false)
	return self.Conn.Close()
}

func (self *testResetConn) CloseWithReset() error {
	self.end(true)
	return self.Conn.Close()
}

// Whether the connection was reset, once it ended.
func (self *testResetConn) waitReset(t *testing.T) bool {
	t.Helper()
	select {
	case <-self.ended:
		return self.reset
	case <-time.After(testDohResetGuard):
		t.Fatal("the connection was not closed")
		return false
	}
}

func (self *testResetConn) open() bool {
	select {
	case <-self.ended:
		return false
	default:
		return true
	}
}

// A dial that connects after its race was over is reset: nothing was sent on
// it, and on a stalled tunnel its socket would stay as above.
func TestDialRaceResetsTheConnectionItDoesNotUse(t *testing.T) {
	addrs := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
	races := map[string]func(dial DialContextFunction) (net.Conn, error){
		"attempts": func(dial DialContextFunction) (net.Conn, error) {
			return raceTunDialContext(context.Background(), context.Background(), "tcp4", "192.0.2.1:443", 2, 0, testDohResetGuard, dial)
		},
		"addresses": func(dial DialContextFunction) (net.Conn, error) {
			return dialAddrsRace(context.Background(), addrs, time.Millisecond, func(ctx context.Context, addr netip.Addr) (net.Conn, error) {
				return dial(ctx, "tcp4", netip.AddrPortFrom(addr, 443).String())
			})
		},
	}
	for name, race := range races {
		started := make(chan *testResetConn, 2)
		release := make(chan struct{})
		type result struct {
			conn net.Conn
			err  error
		}
		results := make(chan result, 1)
		go func() {
			conn, err := race(func(context.Context, string, string) (net.Conn, error) {
				near, _ := net.Pipe()
				conn := newTestResetConn(near)
				started <- conn
				<-release
				return conn, nil
			})
			results <- result{conn: conn, err: err}
		}()
		conns := []*testResetConn{<-started, <-started}
		close(release)
		winner := <-results
		if winner.err != nil {
			t.Fatalf("%s: %v", name, winner.err)
		}
		for _, conn := range conns {
			if net.Conn(conn) == winner.conn {
				continue
			}
			if !conn.waitReset(t) {
				t.Errorf("%s: the connection the race did not use was closed with a FIN, expected a reset", name)
			}
		}
		if !winner.conn.(*testResetConn).open() {
			t.Errorf("%s: the race ended the connection it returned", name)
		}
		winner.conn.Close()
	}
}

// A DoH server on loopback, and the connections a cache dialed to it.
type testDohResetServer struct {
	settings *DohSettings
	conns    chan *testResetConn
}

func newTestDohResetServer(t *testing.T, trusted bool, handle func(name string, w http.ResponseWriter, r *http.Request)) *testDohResetServer {
	t.Helper()
	const ipVersion = 4
	server := newFamilyHttptestUnstartedServer(t, ipVersion, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var p dnsmessage.Parser
		if _, err := p.Start(wire); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		question, err := p.Question()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handle(question.Name.String(), w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	self := &testDohResetServer{settings: DefaultDohSettings(), conns: make(chan *testResetConn, 1024)}
	self.settings.Log = NewNoopLogger()
	self.settings.RequestTimeout = testDohResetGuard
	self.settings.DnsResolverSettings = remoteDohResolverSettings(ipVersion, server.URL+"/dns-query")
	if trusted {
		self.settings.DnsResolverSettings.TlsConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	}
	serverAddress := server.Listener.Addr().String()
	self.settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if address != serverAddress {
				return nil, &net.AddrError{Err: "unexpected DoH address", Addr: address}
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			resetConn := newTestResetConn(conn)
			self.conns <- resetConn
			return resetConn, nil
		},
	}
	return self
}

// A canceled request leaves the HTTP/2 connection to the requests that share
// it: their answers arrive on it. A connection that answered is closed as
// before when its cache closes, not reset.
func TestDohCanceledRequestLeavesTheSharedConnection(t *testing.T) {
	answerAddr := netip.MustParseAddr("192.0.2.80")
	entered := make(chan string, 16)
	canceledDone := make(chan struct{})
	release := make(chan struct{})
	server := newTestDohResetServer(t, true, func(name string, w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(name, "canceled."):
			entered <- name
			<-r.Context().Done()
			close(canceledDone)
			return
		case strings.HasPrefix(name, "shared."):
			entered <- name
			<-release
		}
		writeDohWire(w, r, []netip.Addr{answerAddr}, 60, false)
	})
	cache := NewDohCache(server.settings)
	defer cache.Close()
	if addrs, _ := cache.QueryResult(t.Context(), "A", "first.example"); len(addrs) != 1 {
		t.Fatalf("the first lookup answered %v", addrs)
	}
	conn := <-server.conns

	canceledCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceledLookup := make(chan struct{})
	go func() {
		defer close(canceledLookup)
		cache.QueryResult(canceledCtx, "A", "canceled.example")
	}()
	shared := make(chan []netip.Addr, 1)
	go func() {
		addrs, _ := cache.QueryResult(t.Context(), "A", "shared.example")
		shared <- addrs
	}()
	<-entered
	<-entered
	cancel()
	<-canceledLookup
	<-canceledDone
	close(release)
	if addrs := <-shared; len(addrs) != 1 || addrs[0] != answerAddr {
		t.Fatalf("the lookup that shared the connection answered %v, expected %s", addrs, answerAddr)
	}
	if !conn.open() {
		t.Fatal("the canceled request ended the connection another request used")
	}
	if count := len(server.conns); count != 0 {
		t.Fatalf("%d more connections, expected every request on the first", count)
	}

	cache.Close()
	if conn.waitReset(t) {
		t.Fatal("a connection that answered was reset, expected the usual close")
	}
}

// A server whose certificate does not verify answered: it is told why, and the
// connection closes as before.
func TestDohConnectionOfARefusedCertificateIsNotReset(t *testing.T) {
	server := newTestDohResetServer(t, false, func(_ string, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	cache := NewDohCache(server.settings)
	defer cache.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cache.QueryResult(ctx, "A", "refused.example")
	}()
	defer func() {
		cancel()
		<-done
	}()
	if (<-server.conns).waitReset(t) {
		t.Fatal("a connection whose server answered was reset, expected the usual close")
	}
}

// A connection that answered and is retired by a network change closes as
// before: only one that was not ready yet is reset.
func TestDohOpenedConnectionRetiredByANetworkChangeIsNotReset(t *testing.T) {
	answerAddr := netip.MustParseAddr("192.0.2.80")
	server := newTestDohResetServer(t, true, func(_ string, w http.ResponseWriter, r *http.Request) {
		writeDohWire(w, r, []netip.Addr{answerAddr}, 60, false)
	})
	cache := NewDohCache(server.settings)
	defer cache.Close()
	if addrs, _ := cache.QueryResult(t.Context(), "A", "opened.example"); len(addrs) != 1 || addrs[0] != answerAddr {
		t.Fatalf("the lookup answered %v, expected %s", addrs, answerAddr)
	}
	conn := <-server.conns
	if !conn.open() {
		t.Fatal("the connection ended before the network change")
	}
	cache.NetworkChanged()
	if conn.waitReset(t) {
		t.Fatal("a network change reset a connection that had answered, expected the usual close")
	}
}

// Close and CloseWithReset at the same time, in either order: both return, and
// the stack holds no socket once the peer has seen the end.
func TestTunTcpConnResetBesideClose(t *testing.T) {
	peer := newTestDohSilentPeer(t, time.Hour)
	peer.answersFin.Store(true)
	for round := range 200 {
		conn, err := peer.tun.DialContext(t.Context(), "tcp4", "192.0.2.54:443")
		if err != nil {
			t.Fatal(err)
		}
		tunConn, ok := conn.(*TunTcpConn)
		if !ok {
			t.Fatalf("the tun dialed a %T", conn)
		}
		start := make(chan struct{})
		var ends sync.WaitGroup
		for _, end := range []func() error{tunConn.Close, tunConn.CloseWithReset, tunConn.Close, tunConn.CloseWithReset} {
			ends.Go(func() {
				<-start
				end()
			})
		}
		close(start)
		ends.Wait()
		if end := peer.firstEnd(t); !end.fin && !end.rst {
			t.Fatalf("round %d: the connection did not end", round)
		}
	}
	peer.waitNoSocket(t)
}

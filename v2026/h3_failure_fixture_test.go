// The fixture of the H3 failure tests (transport_h3_failure_*_test.go and
// net_http_alt_failure_test.go): an in-memory datagram network, a quic peer on
// it, and a platform transport that dials it, all inside one synctest bubble.
// Nothing here opens a listening socket or resolves a name, and every wait
// runs on the bubble's virtual clock, so a test can drop, delay, cap, re-home
// or refuse any datagram of any flight and read the outcome to the
// nanosecond.
//
// A test is one bubble (h3FailureTest): a network and an authority, newH3FakePeer
// for each platform address, then newH3FailureFixture or a dial of its own.
package connect

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The name the fixture's platform certificate holds.
const h3FailureServerName = "platform.example"

// How often a session's platform writes its heartbeat.
const h3FakePeerHeartbeat = 5 * time.Second

// The one way latency of a healthy fixture path.
const h3FailureLatency = 20 * time.Millisecond

var (
	// the fixture platform's addresses, from the documentation ranges
	h3FailurePlatformV4 = netip.MustParseAddrPort("192.0.2.1:443")
	h3FailurePlatformV6 = netip.MustParseAddrPort("[2001:db8::1]:443")
)

// One datagram the network is asked to carry.
type h3FakePacket struct {
	// the platform sent it
	fromPlatform bool
	// the address of the platform it is to or from
	platform netip.AddrPort
	// its place among the datagrams its direction was asked to carry, from 1
	index int
	// the udp payload's size
	byteCount int
}

// An in-memory datagram network between the client sockets a test makes and
// the sockets of its peers. Safe for concurrent use.
type h3FakeNetwork struct {
	t *testing.T

	stateLock sync.Mutex
	// one way delay of every datagram
	latency time.Duration
	// whether a datagram is delivered; nil delivers every one
	rule func(packet h3FakePacket) bool
	// the error a client socket's write returns, for the platform address
	writeErr func(platform netip.AddrPort) error
	// sockets by the address their peers see
	addrSockets map[netip.AddrPort]*h3FakeSocket
	nextPort    uint16
	// every client socket made, in order, and when
	clientSockets    []*h3FakeSocket
	clientSocketTime []time.Time
	// datagrams the network was asked to carry, each way
	fromPlatformCount int
	toPlatformCount   int
	// the largest udp payload each way
	fromPlatformMaxByteCount int
	toPlatformMaxByteCount   int
}

// A network that delivers everything after the healthy latency.
func newH3FakeNetwork(t *testing.T) *h3FakeNetwork {
	t.Helper()
	return &h3FakeNetwork{
		t:           t,
		latency:     h3FailureLatency,
		addrSockets: map[netip.AddrPort]*h3FakeSocket{},
		nextPort:    40000,
	}
}

// Sets what the network delivers from now on; nil delivers everything.
func (self *h3FakeNetwork) setRule(rule func(packet h3FakePacket) bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.rule = rule
}

// Sets the error of a client socket's sends from now on; nil sends.
func (self *h3FakeNetwork) setWriteErr(writeErr func(platform netip.AddrPort) error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.writeErr = writeErr
}

// The client sockets made so far and when each was.
func (self *h3FakeNetwork) clientSocketsMade() ([]*h3FakeSocket, []time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*h3FakeSocket{}, self.clientSockets...), append([]time.Time{}, self.clientSocketTime...)
}

// The largest datagram each way, delivered or not.
func (self *h3FakeNetwork) maxByteCounts() (fromPlatform int, toPlatform int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.fromPlatformMaxByteCount, self.toPlatformMaxByteCount
}

// A client socket, seen by its peers at a fresh port of one address of each
// family, as a NAT would map it.
func (self *h3FakeNetwork) newClientSocket() *h3FakeSocket {
	socket := newH3FakeSocket(self, false)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.mapClientSocketWithLock(socket, false)
	self.clientSockets = append(self.clientSockets, socket)
	self.clientSocketTime = append(self.clientSocketTime, time.Now())
	return socket
}

// Gives a client socket its next outside port, and its next outside address
// too when it moves. The previous ones no longer lead to it.
func (self *h3FakeNetwork) mapClientSocketWithLock(socket *h3FakeSocket, move bool) {
	for _, addr := range socket.outside {
		delete(self.addrSockets, addr)
	}
	self.nextPort += 1
	if move {
		socket.moveCount += 1
	}
	socket.outside = [2]netip.AddrPort{
		netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 1 + socket.moveCount}), self.nextPort),
		netip.AddrPortFrom(netip.MustParseAddr("2001:db8:1::1"), self.nextPort),
	}
	for _, addr := range socket.outside {
		self.addrSockets[addr] = socket
	}
}

// A NAT gives the client socket a new outside port; its peers don't hear of
// it, and what they send to the old one from then on is lost.
func (self *h3FakeNetwork) rebind(socket *h3FakeSocket) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.mapClientSocketWithLock(socket, false)
}

// rebind, to another outside address as well, as a roaming host's.
func (self *h3FakeNetwork) move(socket *h3FakeSocket) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.mapClientSocketWithLock(socket, true)
}

// The peer's socket at addr.
func (self *h3FakeNetwork) newPlatformSocket(addr netip.AddrPort) *h3FakeSocket {
	socket := newH3FakeSocket(self, true)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	socket.outside = [2]netip.AddrPort{addr, addr}
	self.addrSockets[addr] = socket
	return socket
}

// Carries one datagram. A write error is the sender's own; a lost datagram is
// nobody's.
func (self *h3FakeNetwork) send(from *h3FakeSocket, to netip.AddrPort, payload []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !from.platform && self.writeErr != nil {
		if err := self.writeErr(to); err != nil {
			return err
		}
	}
	packet := h3FakePacket{fromPlatform: from.platform, byteCount: len(payload)}
	source := from.outside[0]
	if from.platform {
		self.fromPlatformCount += 1
		self.fromPlatformMaxByteCount = max(self.fromPlatformMaxByteCount, len(payload))
		packet.index = self.fromPlatformCount
		packet.platform = source
	} else {
		if to.Addr().Is6() {
			source = from.outside[1]
		}
		self.toPlatformCount += 1
		self.toPlatformMaxByteCount = max(self.toPlatformMaxByteCount, len(payload))
		packet.index = self.toPlatformCount
		packet.platform = to
	}
	if self.rule != nil && !self.rule(packet) {
		return nil
	}
	destination := self.addrSockets[to]
	if destination == nil {
		return nil
	}
	destination.deliver(h3FakeDatagram{
		at:      time.Now().Add(self.latency),
		from:    source,
		payload: append([]byte(nil), payload...),
	})
	return nil
}

type h3FakeDatagram struct {
	at      time.Time
	from    netip.AddrPort
	payload []byte
}

// One end's packet conn. It reports DF support, as a host socket does, so path
// MTU discovery runs: quic-go asks the descriptor for it, and the descriptor
// is an idle loopback socket that never carries a datagram. Datagrams are
// delivered in order, each once its time has come.
type h3FakeSocket struct {
	network  *h3FakeNetwork
	platform bool
	idle     *net.UDPConn
	// what its peers see, by family, and how often it moved; guarded by the
	// network's lock
	outside   [2]netip.AddrPort
	moveCount byte

	stateLock    sync.Mutex
	datagrams    []h3FakeDatagram
	readDeadline time.Time
	closed       bool
	// closed and replaced on every change of the above
	changed chan struct{}
}

// A socket of the network, with an idle loopback socket for its descriptor.
func newH3FakeSocket(network *h3FakeNetwork, platform bool) *h3FakeSocket {
	network.t.Helper()
	idle, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		network.t.Fatal(err)
	}
	network.t.Cleanup(func() { idle.Close() })
	return &h3FakeSocket{
		network:  network,
		platform: platform,
		idle:     idle,
		changed:  make(chan struct{}),
	}
}

// Wakes a blocked read to look again.
func (self *h3FakeSocket) notifyWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

// Queues a datagram, unless the socket is closed.
func (self *h3FakeSocket) deliver(datagram h3FakeDatagram) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return
	}
	self.datagrams = append(self.datagrams, datagram)
	self.notifyWithLock()
}

// Whether its owner closed it.
func (self *h3FakeSocket) isClosed() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.closed
}

// Waits for the next datagram's time, the read deadline or the close.
func (self *h3FakeSocket) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		self.stateLock.Lock()
		changed := self.changed
		now := time.Now()
		if self.closed {
			self.stateLock.Unlock()
			return 0, nil, net.ErrClosed
		}
		wake := []time.Time{}
		if !self.readDeadline.IsZero() {
			if !now.Before(self.readDeadline) {
				self.stateLock.Unlock()
				return 0, nil, os.ErrDeadlineExceeded
			}
			wake = append(wake, self.readDeadline)
		}
		if 0 < len(self.datagrams) {
			datagram := self.datagrams[0]
			if !now.Before(datagram.at) {
				self.datagrams = self.datagrams[1:]
				self.stateLock.Unlock()
				return copy(b, datagram.payload), net.UDPAddrFromAddrPort(datagram.from), nil
			}
			wake = append(wake, datagram.at)
		}
		self.stateLock.Unlock()

		var timer <-chan time.Time
		for i, at := range wake {
			if i == 0 || at.Before(wake[0]) {
				wake[0] = at
			}
		}
		if 0 < len(wake) {
			timer = time.After(time.Until(wake[0]))
		}
		select {
		case <-changed:
		case <-timer:
		}
	}
}

// Hands the datagram to the network at once.
func (self *h3FakeSocket) WriteTo(b []byte, addr net.Addr) (int, error) {
	if self.isClosed() {
		return 0, net.ErrClosed
	}
	if err := self.network.send(self, addr.(*net.UDPAddr).AddrPort(), b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// Closes the socket once; its queued datagrams are lost.
func (self *h3FakeSocket) Close() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.closed {
		self.closed = true
		self.notifyWithLock()
	}
	return nil
}

// Any udp address: a NAT decides what its peers see.
func (self *h3FakeSocket) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4zero, Port: 1}
}

// Sets the read deadline: a write never waits.
func (self *h3FakeSocket) SetDeadline(deadline time.Time) error {
	return self.SetReadDeadline(deadline)
}

// Sets the read deadline and wakes a blocked read.
func (self *h3FakeSocket) SetReadDeadline(deadline time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.readDeadline = deadline
	self.notifyWithLock()
	return nil
}

// A write never waits.
func (self *h3FakeSocket) SetWriteDeadline(time.Time) error { return nil }

// No host buffer stands behind it.
func (self *h3FakeSocket) SetReadBuffer(int) error { return nil }

// No host buffer stands behind it.
func (self *h3FakeSocket) SetWriteBuffer(int) error { return nil }

// The idle socket's descriptor, which quic-go asks for DF support.
func (self *h3FakeSocket) SyscallConn() (syscall.RawConn, error) {
	return self.idle.SyscallConn()
}

// A certificate authority and the platform certificates it signs.
type h3FailureAuthority struct {
	t       *testing.T
	key     *ecdsa.PrivateKey
	cert    *x509.Certificate
	rootCas *x509.CertPool
}

// An authority valid around the bubble's now.
func newH3FailureAuthority(t *testing.T) *h3FailureAuthority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "h3 failure test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	rootCas := x509.NewCertPool()
	rootCas.AddCert(cert)
	return &h3FailureAuthority{t: t, key: key, cert: cert, rootCas: rootCas}
}

// A leaf for the name, valid from and until these offsets of the bubble's now.
func (self *h3FailureAuthority) leaf(name string, from time.Duration, until time.Duration) tls.Certificate {
	self.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		self.t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(from),
		NotAfter:     time.Now().Add(until),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, self.cert, key.Public(), self.key)
	if err != nil {
		self.t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// A platform peer's configuration. The zero value is a healthy one.
type h3FakePeerConfig struct {
	addr netip.AddrPort
	// the platform's tls; nil serves h3FailureServerName's healthy leaf
	tlsConfig *tls.Config
	// the platform's quic config; nil is a healthy one
	quicConfig *quic.Config
	// adjusts the transport before it listens
	transport func(transport *quic.Transport)
	// serves one accepted connection in place of the healthy session
	serve func(peer *h3FakePeer, conn *quic.Conn)
	// answers the auth as a platform without H3 datagrams, whose carrier is
	// one stream
	streamOnly bool
	// answers the auth and reads nothing after it
	notReading bool
}

// A quic peer on the fake network that answers an H3 auth as the platform does,
// with H3 datagrams unless the test asks for the legacy stream alone. A
// session then reads frames and datagrams, and writes the platform's
// heartbeat.
type h3FakePeer struct {
	t         *testing.T
	network   *h3FakeNetwork
	config    h3FakePeerConfig
	authority *h3FailureAuthority
	socket    *h3FakeSocket
	transport *quic.Transport
	listener  *quic.EarlyListener
	ctx       context.Context
	cancel    context.CancelFunc
	framer    *Framer

	// accepted connections, auth frames read, sessions answered, and the
	// frames and payload bytes read after the auth, across connections
	acceptCount   atomic.Int64
	authCount     atomic.Int64
	sessionCount  atomic.Int64
	messageCount  atomic.Int64
	byteCount     atomic.Int64
	datagramCount atomic.Int64

	// one writer of the stream at a time; a channel, so a bubble's clock still
	// runs while one waits for another's blocked write
	writing chan struct{}

	stateLock sync.Mutex
	conns     []*quic.Conn
	streams   []*quic.Stream
}

// The platform's quic config.
func h3FakePeerQuicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:    time.Minute,
		KeepAlivePeriod:   15 * time.Second,
		InitialPacketSize: H3InitialPacketByteCount,
		EnableDatagrams:   true,
	}
}

// A peer that serves until the test ends.
func newH3FakePeer(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority, config h3FakePeerConfig) *h3FakePeer {
	t.Helper()
	if !config.addr.IsValid() {
		config.addr = h3FailurePlatformV4
	}
	if config.tlsConfig == nil {
		config.tlsConfig = &tls.Config{
			Certificates: []tls.Certificate{authority.leaf(h3FailureServerName, -time.Hour, 24*time.Hour)},
		}
	}
	if config.quicConfig == nil {
		config.quicConfig = h3FakePeerQuicConfig()
	}
	ctx, cancel := context.WithCancel(context.Background())
	peer := &h3FakePeer{
		t:         t,
		network:   network,
		config:    config,
		authority: authority,
		ctx:       ctx,
		cancel:    cancel,
		framer:    NewFramer(DefaultFramerSettings(int(DefaultClientSettings().MinimumMessageLenLimit()))),
		writing:   make(chan struct{}, 1),
	}
	peer.listen()
	t.Cleanup(peer.close)
	return peer
}

// Opens the peer's socket and serves on it.
func (self *h3FakePeer) listen() {
	self.t.Helper()
	self.socket = self.network.newPlatformSocket(self.config.addr)
	self.transport = &quic.Transport{Conn: self.socket}
	if self.config.transport != nil {
		self.config.transport(self.transport)
	}
	listener, err := self.transport.ListenEarly(self.config.tlsConfig, self.config.quicConfig)
	if err != nil {
		self.t.Fatal(err)
	}
	self.listener = listener
	go func() {
		for {
			conn, err := listener.Accept(self.ctx)
			if err != nil {
				return
			}
			self.acceptCount.Add(1)
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.conns = append(self.conns, conn)
			}()
			serve := self.serveSession
			if self.config.serve != nil {
				serve = func(conn *quic.Conn) { self.config.serve(self, conn) }
			}
			go serve(conn)
		}
	}()
}

// Stops the peer as a crash would: nothing is sent, and what arrives is lost.
func (self *h3FakePeer) crash() {
	self.network.stateLock.Lock()
	delete(self.network.addrSockets, self.config.addr)
	self.network.stateLock.Unlock()
	self.socket.Close()
	self.listener.Close()
	self.transport.Close()
}

// Ends the peer, its connections closed by their transport.
func (self *h3FakePeer) close() {
	self.cancel()
	self.listener.Close()
	self.transport.Close()
	self.socket.Close()
}

// Reads the auth frame of the connection's first stream, or nil.
func (self *h3FakePeer) readAuth(conn *quic.Conn) (*quic.Stream, []byte) {
	stream, err := conn.AcceptStream(self.ctx)
	if err != nil {
		return nil, nil
	}
	authBytes, err := self.framer.Read(stream)
	if err != nil {
		return nil, nil
	}
	self.authCount.Add(1)
	return stream, authBytes
}

// Answers the auth, then reads until the stream ends.
func (self *h3FakePeer) serveSession(conn *quic.Conn) {
	stream, authBytes := self.readAuth(conn)
	if stream == nil {
		return
	}
	if !self.answerAuth(conn, stream, authBytes) {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.streams = append(self.streams, stream)
	}()
	self.sessionCount.Add(1)
	go func() {
		for {
			if _, err := conn.ReceiveDatagram(conn.Context()); err != nil {
				return
			}
			self.datagramCount.Add(1)
		}
	}()
	go func() {
		for {
			select {
			case <-conn.Context().Done():
				return
			case <-time.After(h3FakePeerHeartbeat):
			}
			if self.write(stream, nil) != nil {
				return
			}
		}
	}()
	if self.config.notReading {
		<-conn.Context().Done()
		return
	}
	self.readFrames(stream)
}

// Answers the auth frame, which it takes.
func (self *h3FakePeer) answerAuth(conn *quic.Conn, stream *quic.Stream, authBytes []byte) bool {
	defer MessagePoolReturn(authBytes)
	response := authBytes
	if !self.config.streamOnly {
		auth := h3FailureDecodeAuth(self.t, authBytes)
		state := conn.ConnectionState()
		answer, accepted := AcceptH3DatagramAuthOffer(auth, true, state.SupportsDatagrams.Local, state.SupportsDatagrams.Remote)
		if accepted {
			frameBytes, err := EncodeFrame(answer, DefaultProtocolVersion)
			if err != nil {
				self.t.Error(err)
				return false
			}
			defer MessagePoolReturn(frameBytes)
			response = frameBytes
		}
	}
	return self.write(stream, response) == nil
}

// Writes one frame; a nil message is the heartbeat.
func (self *h3FakePeer) write(stream *quic.Stream, message []byte) error {
	self.writing <- struct{}{}
	defer func() { <-self.writing }()
	return self.framer.Write(stream, message)
}

// Reads and counts frames until the stream ends; an empty one is the ping.
func (self *h3FakePeer) readFrames(stream *quic.Stream) {
	for {
		message, err := self.framer.Read(stream)
		if err != nil {
			return
		}
		if 0 < len(message) {
			self.messageCount.Add(1)
			self.byteCount.Add(int64(len(message)))
		}
		MessagePoolReturn(message)
	}
}

// Messages read of every session, over both lanes.
func (self *h3FakePeer) readCount() int64 {
	return self.messageCount.Load() + self.datagramCount.Load()
}

// The newest accepted connection and the newest answered session's stream.
func (self *h3FakePeer) last() (*quic.Conn, *quic.Stream) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var conn *quic.Conn
	var stream *quic.Stream
	if 0 < len(self.conns) {
		conn = self.conns[len(self.conns)-1]
	}
	if 0 < len(self.streams) {
		stream = self.streams[len(self.streams)-1]
	}
	return conn, stream
}

// A platform transport in H3 mode on the fake network.
type h3FailureFixture struct {
	t         *testing.T
	network   *h3FakeNetwork
	settings  *PlatformTransportSettings
	transport *PlatformTransport
	routes    *RouteManager
	cancel    context.CancelFunc
	// how often a carrier was published and withdrawn, and when last
	publishCount  atomic.Int64
	withdrawCount atomic.Int64
	// messages the carriers delivered to their routes
	received atomic.Int64
	// the client's route reader, and what holds it still (standStill)
	reader        MultiRouteReader
	still         atomic.Pointer[chan struct{}]
	stateLock     sync.Mutex
	publishTimes  []time.Time
	withdrawTimes []time.Time
	send          Route
}

// Call inside a synctest bubble. Dials the peers' addresses in order.
func newH3FailureFixture(
	t *testing.T,
	network *h3FakeNetwork,
	authority *h3FailureAuthority,
	platforms []netip.AddrPort,
	configure ...func(settings *PlatformTransportSettings),
) *h3FailureFixture {
	t.Helper()
	return newH3FailureFixtureWithMode(t, network, authority, platforms, TransportModeH3, nil, configure...)
}

// The fixture with another target mode, and H1 dialed as given.
func newH3FailureFixtureWithMode(
	t *testing.T,
	network *h3FakeNetwork,
	authority *h3FailureAuthority,
	platforms []netip.AddrPort,
	targetMode TransportMode,
	dialH1 DialContextFunction,
	configure ...func(settings *PlatformTransportSettings),
) *h3FailureFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	fixture := &h3FailureFixture{t: t, network: network, cancel: cancel}
	settings := testingDefaultPlatformTransportSettings()
	settings.Log = NewNoopLogger()
	settings.PlatformTransportBudget = NewPlatformTransportBudget(gib(1), 64)
	settings.QuicTlsConfig = &tls.Config{RootCAs: authority.rootCas}
	settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
		return network.newClientSocket(), nil
	}
	settings.resolveH3AddrsForTest = func(context.Context, string, int) ([]*net.UDPAddr, error) {
		addrs := []*net.UDPAddr{}
		for _, platform := range platforms {
			addrs = append(addrs, net.UDPAddrFromAddrPort(platform))
		}
		return addrs, nil
	}
	settings.SendRouteObserver = func(_ Transport, route Route, active bool) {
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		if active {
			fixture.send = route
			fixture.publishTimes = append(fixture.publishTimes, time.Now())
			fixture.publishCount.Add(1)
		} else {
			fixture.withdrawTimes = append(fixture.withdrawTimes, time.Now())
			fixture.withdrawCount.Add(1)
		}
	}
	for _, apply := range configure {
		apply(settings)
	}
	fixture.settings = settings
	fixture.routes = NewRouteManagerWithLogger(ctx, "h3-failure", NewNoopLogger())
	// the client above the carriers, which reads what they deliver
	fixture.reader = fixture.routes.OpenMultiRouteReader(DestinationId(NewId()))
	go func() {
		for {
			message, err := fixture.reader.Read(ctx, time.Hour)
			if err != nil {
				return
			}
			if still := fixture.still.Load(); still != nil {
				select {
				case <-ctx.Done():
				case <-*still:
				}
			}
			fixture.received.Add(1)
			MessagePoolReturn(message)
		}
	}()
	strategySettings := DefaultClientStrategySettings()
	strategySettings.Log = NewNoopLogger()
	strategySettings.EnableNormal = dialH1 != nil
	strategySettings.EnableResilient = false
	strategySettings.ExtenderConfigs = nil
	strategySettings.DnsTlds = nil
	strategySettings.InternalDohDomains = nil
	strategySettings.MinNextConnectDelay = 0
	strategySettings.MaxNextConnectDelay = 0
	if dialH1 != nil {
		strategySettings.DialContextSettings = &DialContextSettings{DialContext: dialH1}
	}
	strategy := NewClientStrategy(ctx, strategySettings)
	platformUrl := "wss://" + h3FailureServerName
	if dialH1 != nil {
		// H1's pipes carry no tls
		platformUrl = "ws://" + h3FailureServerName
	}
	fixture.transport = NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		fixture.routes,
		platformUrl,
		&ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId(), AppVersion: "h3-failure"},
		targetMode,
		settings,
	)
	t.Cleanup(func() {
		cancel()
		if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		strategy.Close()
		// quic-go keeps a closed connection's timers for a few round trips
		time.Sleep(time.Minute)
		synctest.Wait()
	})
	return fixture
}

// h3FailureWaitFor, on the fixture.
func (self *h3FailureFixture) waitFor(timeout time.Duration, condition func() bool) time.Duration {
	return h3FailureWaitFor(timeout, condition)
}

// Waits on the virtual clock, at most timeout, for the condition, and returns
// how long it took; negative when it never held.
func h3FailureWaitFor(timeout time.Duration, condition func() bool) time.Duration {
	start := time.Now()
	for {
		synctest.Wait()
		if condition() {
			return time.Since(start)
		}
		if timeout <= time.Since(start) {
			return -1
		}
		time.Sleep(time.Millisecond)
	}
}

// How often a carrier was published, and when.
func (self *h3FailureFixture) published() (count int, times []time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.publishTimes), append([]time.Time{}, self.publishTimes...)
}

// How often a carrier was withdrawn, and when.
func (self *h3FailureFixture) withdrawn() (count int, times []time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.withdrawTimes), append([]time.Time{}, self.withdrawTimes...)
}

// Holds the client above the carriers still: it keeps the next message it
// reads and reads no other until release, once.
func (self *h3FailureFixture) standStill() (release func()) {
	still := make(chan struct{})
	self.still.Store(&still)
	return func() {
		self.still.Store(nil)
		close(still)
	}
}

// Offers one message of the size to the live carrier, as Transfer would.
// Reports whether the route took it.
func (self *h3FailureFixture) offer(byteCount int) bool {
	self.stateLock.Lock()
	send := self.send
	self.stateLock.Unlock()
	if send == nil {
		return false
	}
	message := MessagePoolGet(byteCount)
	select {
	case send <- message:
		return true
	default:
		MessagePoolReturn(message)
		return false
	}
}

// The auth frame's decoded message, for peers that look into it.
func h3FailureDecodeAuth(t *testing.T, authBytes []byte) *protocol.Auth {
	t.Helper()
	message, err := DecodeFrame(authBytes)
	if err != nil {
		t.Fatal(err)
	}
	auth, ok := message.(*protocol.Auth)
	if !ok {
		t.Fatalf("auth frame is %T", message)
	}
	return auth
}

package connect

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go"
	"github.com/urnetwork/quic-go/http3"
	"github.com/urnetwork/quic-go/testutils/simnet"

	"github.com/urnetwork/connect/protocol"
)

// The fixtures of the dns carrier's end to end tests: an in-memory network on
// a synctest clock, the whodis front at one end of it, and at the other the
// production dialers of a client, whose tcp the network blackholes. Nothing
// here opens a socket or resolves a name, and every delay is the clock's.

const (
	carrierTestApiHost     = "api.space.example"
	carrierTestConnectHost = "connect.space.example"
	carrierTestAltHost     = "alt.space.example"
)

// The front's addresses, and a client's.
var (
	carrierTestFrontIp  = net.ParseIP("192.0.2.10").To4()
	carrierTestFrontIp6 = net.ParseIP("2001:db8::10")
	carrierTestClientIp = net.ParseIP("198.51.100.20").To4()
)

// The address as one of the front's, of either family.
func carrierTestFrontAddr(addr net.Addr) (*net.UDPAddr, bool) {
	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok || !udpAddr.IP.Equal(carrierTestFrontIp) && !udpAddr.IP.Equal(carrierTestFrontIp6) {
		return nil, false
	}
	return udpAddr, true
}

// What the network does with one datagram: each entry delivers a copy of it
// after the delay, and none drops it. It may replace the datagram's data and
// addresses.
type carrierTestShape func(packet *simnet.Packet) []time.Duration

// A simulated network whose every datagram goes through a shape, by default
// one that delivers it after the latency. Safe for concurrent use.
type carrierTestNetwork struct {
	latency time.Duration

	stateLock sync.Mutex
	nodes     map[string]simnet.PacketReceiver
	shape     carrierTestShape
	nextPort  int
	// the datagrams sent to each port of the front, of either family,
	// delivered or not
	portSentCounts map[int]int
	// what serves the tcp connections, nil for a network that blackholes them
	tcpFront *carrierTestH1Front
	// the clients' sockets, ever and still open
	openedCount int
	liveCount   int
}

func newCarrierTestNetwork(latency time.Duration) *carrierTestNetwork {
	return &carrierTestNetwork{
		latency:        latency,
		nodes:          map[string]simnet.PacketReceiver{},
		nextPort:       40000,
		portSentCounts: map[int]int{},
	}
}

// simnet.Router
func (self *carrierTestNetwork) AddNode(addr net.Addr, receiver simnet.PacketReceiver) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.nodes[addr.String()] = receiver
}

// simnet.Router
func (self *carrierTestNetwork) SendPacket(packet simnet.Packet) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if frontAddr, ok := carrierTestFrontAddr(packet.To); ok {
		self.portSentCounts[frontAddr.Port] += 1
	}
	delays := []time.Duration{self.latency}
	if self.shape != nil {
		delays = self.shape(&packet)
	}
	for _, delay := range delays {
		self.deliverLocked(packet, delay)
	}
	return nil
}

// Delivers the datagram after the delay, as a shape may for one of its own.
func (self *carrierTestNetwork) deliverLocked(packet simnet.Packet, delay time.Duration) {
	if receiver := self.nodes[packet.To.String()]; receiver != nil {
		time.AfterFunc(delay, func() { receiver.RecvPacket(packet) })
	}
}

func (self *carrierTestNetwork) setShape(shape carrierTestShape) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.shape = shape
}

// The datagrams sent to a port of the front so far.
func (self *carrierTestNetwork) sentCount(port int) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.portSentCounts[port]
}

func (self *carrierTestNetwork) listen(addr *net.UDPAddr) *simnet.SimConn {
	return simnet.NewBlockingSimConn(addr, self)
}

// A client's socket, on a port of its own.
func (self *carrierTestNetwork) dial() net.PacketConn {
	port := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.nextPort += 1
		self.openedCount += 1
		self.liveCount += 1
		return self.nextPort
	}()
	return &carrierTestSocket{
		SimConn: self.listen(&net.UDPAddr{IP: carrierTestClientIp, Port: port}),
		onClose: func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.liveCount -= 1
		},
	}
}

// The sockets the clients have opened, and those still open.
func (self *carrierTestNetwork) socketCounts() (openedCount int, liveCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.openedCount, self.liveCount
}

// A client's socket, which counts its close.
type carrierTestSocket struct {
	*simnet.SimConn
	closeOnce sync.Once
	onClose   func()
}

func (self *carrierTestSocket) Close() error {
	self.closeOnce.Do(self.onClose)
	return self.SimConn.Close()
}

// The front that serves the network's tcp connections from here on, or nil to
// blackhole them.
func (self *carrierTestNetwork) setTcpFront(front *carrierTestH1Front) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.tcpFront = front
}

// A client's tcp dial.
func (self *carrierTestNetwork) dialTcp(ctx context.Context, _ string, _ string) (net.Conn, error) {
	front := func() *carrierTestH1Front {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.tcpFront
	}()
	if front == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return front.dial(), nil
}

// A shape that passes the datagrams to and from the front's open ports, as a
// network that filters by port does, and drops every other.
func carrierTestOnlyPorts(latency time.Duration, ports ...int) carrierTestShape {
	open := map[int]bool{}
	for _, port := range ports {
		open[port] = true
	}
	return func(packet *simnet.Packet) []time.Duration {
		frontAddr, ok := carrierTestFrontAddr(packet.To)
		if !ok {
			frontAddr, ok = carrierTestFrontAddr(packet.From)
		}
		if !ok || !open[frontAddr.Port] {
			return nil
		}
		return []time.Duration{latency}
	}
}

// A shape that drops every datagram.
func carrierTestBlackhole(*simnet.Packet) []time.Duration {
	return nil
}

// A test front: the api over http3 and connect's auth exchange, as alt
// dispatches them, on one port, under the dns translation for whodis.
type carrierTestFront struct {
	ctx         context.Context
	cancel      context.CancelFunc
	translation net.PacketConn
	socket      net.PacketConn
	transport   *quic.Transport
	listener    *quic.Listener
	workers     sync.WaitGroup

	stateLock sync.Mutex
	// every connection accepted, in order
	conns []*quic.Conn
	// the connect connections whose auth exchange completed, in order
	connectConns []*quic.Conn
	// api requests answered
	apiCount int
}

// What a front serves with.
type carrierTestFrontOptions struct {
	whodis bool
	// the front's v6 address, rather than its v4
	ipv6 bool
	// the translation's settings, changed from a front's
	translation func(settings *PacketTranslationSettings)
	// wraps what the front's QUIC reads and writes
	wrap func(packetConn net.PacketConn) net.PacketConn
	// asked of each connection before its handshake; a failure refuses it, as a
	// front at its cap does
	admit func() error
}

// One certificate of the fixture, made once: the bubbles of a test binary all
// start at the same instant, and it holds for a century around it.
type carrierTestCertificate struct {
	certificate tls.Certificate
	roots       *x509.CertPool
}

var carrierTestCertificatesLock sync.Mutex
var carrierTestCertificates = map[string]*carrierTestCertificate{}

// The certificate of the names, which verifies under its roots alone.
func newCarrierTestCertificate(t *testing.T, hosts ...string) *carrierTestCertificate {
	t.Helper()
	key := strings.Join(hosts, ",")
	carrierTestCertificatesLock.Lock()
	defer carrierTestCertificatesLock.Unlock()
	if certificate, ok := carrierTestCertificates[key]; ok {
		return certificate
	}
	const validity = 50 * 365 * 24 * time.Hour
	certPem, keyPem, err := selfSign(hosts, "dns carrier test", validity, 2*validity)
	if err != nil {
		t.Fatal(err)
	}
	certificate := &carrierTestCertificate{roots: x509.NewCertPool()}
	certificate.certificate, err = tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	if !certificate.roots.AppendCertsFromPEM(certPem) {
		t.Fatal("the fixture certificate is not a usable root")
	}
	carrierTestCertificates[key] = certificate
	return certificate
}

// The server config of a front with the certificate: h3 for the api, and no
// protocol for a connect client, which offers none.
func (self *carrierTestCertificate) serverTlsConfig() *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{self.certificate},
		GetConfigForClient: func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
			config := &tls.Config{Certificates: []tls.Certificate{self.certificate}}
			if 0 < len(clientHello.SupportedProtos) {
				config.NextProtos = []string{http3.NextProtoH3}
			}
			return config, nil
		},
	}
}

// The certificate of the space's names.
func newCarrierTestSpaceCertificate(t *testing.T) *carrierTestCertificate {
	t.Helper()
	return newCarrierTestCertificate(t, carrierTestApiHost, carrierTestConnectHost)
}

func newCarrierTestFront(
	t *testing.T,
	network *carrierTestNetwork,
	port int,
	certificate *carrierTestCertificate,
	options carrierTestFrontOptions,
) *carrierTestFront {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	front := &carrierTestFront{ctx: ctx, cancel: cancel}
	frontIp := carrierTestFrontIp
	if options.ipv6 {
		frontIp = carrierTestFrontIp6
	}
	front.socket = network.listen(&net.UDPAddr{IP: frontIp, Port: port})
	served := front.socket
	if options.whodis {
		ptSettings := DefaultPacketTranslationSettings()
		ptSettings.Log = NewNoopLogger()
		// the front decodes what alt's whodis does (front.whodis_tlds)
		ptSettings.DnsTlds = DefaultDnsListenerTlds()
		// a front writes unpaced
		ptSettings.WritePacketsPerSecond = 0
		if options.translation != nil {
			options.translation(ptSettings)
		}
		translation, err := NewPacketTranslation(ctx, PacketTranslationModeDecode53, front.socket, ptSettings)
		if err != nil {
			t.Fatal(err)
		}
		front.translation = translation
		served = translation
	}
	if options.wrap != nil {
		served = options.wrap(served)
	}
	front.transport = &quic.Transport{Conn: served}
	quicConfig := &quic.Config{
		EnableDatagrams: true,
		// the size the platform's fronts start at (the server's
		// connect/transport.go newConnectQuicConfig, and the extender's
		// carrier listener): quic-go's own 1280 is 1308 bytes on the air,
		// past the least MTU of a cell path, and a certificate flight of it
		// never crosses one (TestCellularAutoConnectsOverH3WhenH1Fails). The
		// in-memory socket sets no DF bit, so quic-go grows no packet past it
		// here.
		InitialPacketSize: H3InitialPacketByteCount,
	}
	if options.admit != nil {
		admittedQuicConfig := quicConfig.Clone()
		quicConfig.GetConfigForClient = func(*quic.ClientInfo) (*quic.Config, error) {
			return admittedQuicConfig, options.admit()
		}
	}
	listener, err := front.transport.Listen(certificate.serverTlsConfig(), quicConfig)
	if err != nil {
		t.Fatal(err)
	}
	front.listener = listener
	front.workers.Add(1)
	go func() {
		defer front.workers.Done()
		for {
			conn, err := listener.Accept(ctx)
			if err != nil {
				return
			}
			func() {
				front.stateLock.Lock()
				defer front.stateLock.Unlock()
				front.conns = append(front.conns, conn)
			}()
			front.workers.Add(1)
			go func() {
				defer front.workers.Done()
				front.serve(conn)
			}()
		}
	}()
	return front
}

func (self *carrierTestFront) serve(conn *quic.Conn) {
	defer conn.CloseWithError(0, "")
	if conn.ConnectionState().TLS.NegotiatedProtocol == http3.NextProtoH3 {
		server := &http3.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.apiCount += 1
			}()
			io.WriteString(w, testAltBodyText)
		})}
		server.ServeQUICConn(conn)
		return
	}
	stream, err := conn.AcceptStream(self.ctx)
	if err != nil {
		return
	}
	framer := NewFramer(DefaultFramerSettings(int(DefaultClientSettings().MinimumMessageLenLimit())))
	authBytes, err := framer.Read(stream)
	if err != nil {
		return
	}
	message, err := DecodeFrame(authBytes)
	MessagePoolReturn(authBytes)
	if err != nil {
		return
	}
	auth, ok := message.(*protocol.Auth)
	if !ok {
		return
	}
	response, _ := AcceptH3DatagramAuthOffer(auth, false, false, false)
	responseBytes, err := EncodeFrame(response, DefaultProtocolVersion)
	if err != nil {
		return
	}
	err = framer.Write(stream, responseBytes)
	MessagePoolReturn(responseBytes)
	if err != nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.connectConns = append(self.connectConns, conn)
	}()
	// the server's pings, which keep the client's reads within their deadline
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		for {
			select {
			case <-conn.Context().Done():
				return
			case <-time.After(testingDefaultPlatformTransportSettings().PingTimeout):
			}
			if err := framer.Write(stream, []byte{}); err != nil {
				return
			}
		}
	}()
	for {
		message, err := framer.Read(stream)
		if err != nil {
			return
		}
		MessagePoolReturn(message)
	}
}

// The connections accepted so far.
func (self *carrierTestFront) connCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.conns)
}

// The connect connections authenticated so far.
func (self *carrierTestFront) connectCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.connectConns)
}

// The last connect connection.
func (self *carrierTestFront) lastConnectConn() *quic.Conn {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.connectConns) == 0 {
		return nil
	}
	return self.connectConns[len(self.connectConns)-1]
}

func (self *carrierTestFront) apiRequestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.apiCount
}

// Ends every connection, and takes the next.
func (self *carrierTestFront) disconnect() {
	conns := func() []*quic.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.conns)
	}()
	for _, conn := range conns {
		conn.CloseWithError(0, "")
	}
}

// Drains the front, closing every connection before it goes away.
func (self *carrierTestFront) close() {
	conns := func() []*quic.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.conns)
	}()
	for _, conn := range conns {
		conn.CloseWithError(0, "")
	}
	self.release()
}

// Ends the front without a word, as a host that goes down does.
func (self *carrierTestFront) kill() {
	self.socket.Close()
	self.release()
}

func (self *carrierTestFront) release() {
	self.cancel()
	self.listener.Close()
	self.transport.Close()
	self.workers.Wait()
	if self.translation != nil {
		self.translation.Close()
	}
	self.socket.Close()
}

// A test front's h1: connect's websocket, which authenticates by its headers,
// on in-memory pipes.
type carrierTestH1Front struct {
	// answers new connections with 429 Too Many Requests, and with a Retry-After
	// unless that is zero
	rateLimited       atomic.Bool
	retryAfterSeconds atomic.Int64
	// its connections write nothing, as ones a filter froze
	silent bool
	// it reads requests and answers none
	unanswered atomic.Bool

	workers sync.WaitGroup

	stateLock sync.Mutex
	conns     []*websocket.Conn
	// how many of them neither side has ended
	openCount int
}

// One connection to it.
func (self *carrierTestH1Front) dial() net.Conn {
	client, peer := net.Pipe()
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		self.serve(peer)
	}()
	return client
}

func (self *carrierTestH1Front) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if self.unanswered.Load() {
		io.Copy(io.Discard, conn)
		return
	}
	if self.rateLimited.Load() {
		response := "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\n"
		if seconds := self.retryAfterSeconds.Load(); 0 < seconds {
			response += "Retry-After: " + strconv.FormatInt(seconds, 10) + "\r\n"
		}
		io.WriteString(conn, response+"\r\n")
		// the client closes: on a pipe two that close at once wait for each other
		io.Copy(io.Discard, conn)
		return
	}
	upgrader := websocket.Upgrader{}
	ws, err := upgrader.Upgrade(&h1LivenessHijackWriter{header: http.Header{}, conn: conn, reader: reader}, request, nil)
	if err != nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.conns = append(self.conns, ws)
		self.openCount += 1
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.openCount -= 1
	}()
	readDone := make(chan struct{})
	defer close(readDone)
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		for {
			select {
			case <-readDone:
				return
			case <-time.After(testingDefaultPlatformTransportSettings().PingTimeout):
			}
			if self.silent {
				continue
			}
			if err := ws.WriteMessage(websocket.BinaryMessage, []byte{}); err != nil {
				return
			}
		}
	}()
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
	}
}

// The connections upgraded so far.
func (self *carrierTestH1Front) connectCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.conns)
}

// The connections upgraded and still open.
func (self *carrierTestH1Front) openConnectCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.openCount
}

// Ends every connection, as a front that drains does, and takes the next.
func (self *carrierTestH1Front) drop() {
	conns := func() []*websocket.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.conns)
	}()
	for _, conn := range conns {
		conn.Close()
	}
}

// Ends every connection and joins them, once nothing dials it.
func (self *carrierTestH1Front) close() {
	self.drop()
	self.workers.Wait()
}

// A DoH server in place of the client's http transport: it answers the
// records of the space's names, or blackholes every request, and reports each
// request's progress to the trace it runs under, as net/http's transports do.
type carrierTestDoh struct {
	addrs     []netip.Addr
	blackhole bool

	stateLock    sync.Mutex
	requestCount int
}

func (self *carrierTestDoh) RoundTrip(request *http.Request) (*http.Response, error) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requestCount += 1
	}()
	if self.blackhole {
		<-request.Context().Done()
		return nil, request.Context().Err()
	}
	if trace := httptrace.ContextClientTrace(request.Context()); trace != nil {
		if trace.GotConn != nil {
			trace.GotConn(httptrace.GotConnInfo{})
		}
		if trace.WroteHeaders != nil {
			trace.WroteHeaders()
		}
		if trace.WroteRequest != nil {
			trace.WroteRequest(httptrace.WroteRequestInfo{})
		}
	}
	recorder := httptest.NewRecorder()
	writeDohWire(recorder, request, self.addrs, 60, false)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

// How a test client reaches the network.
type carrierTestClientOptions struct {
	doh *carrierTestDoh
	// answers the DoH requests in place of doh when set
	dohRoundTripper http.RoundTripper
	// the plain dns answers of the bootstrap fallback
	plainAddrs []net.IP
	configure  func(settings *ClientStrategySettings)
}

// The strategy of a client on the network: its tcp dials and its udp sockets
// are the network's, its names are the space's, its DoH servers are doh, and
// it has the production dialers of such a space.
func newCarrierTestStrategy(
	ctx context.Context,
	network *carrierTestNetwork,
	roots *x509.CertPool,
	options carrierTestClientOptions,
) *ClientStrategy {
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ConnectSettings.Log = NewNoopLogger()
	settings.AltUrl = "https://" + carrierTestAltHost
	settings.InternalDohDomains = []string{"space.example"}
	settings.ConnectSettings.TlsConfig = &tls.Config{RootCAs: roots}
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext:       network.dialTcp,
		PacketConnFactory: func(context.Context) (net.PacketConn, error) { return network.dial(), nil },
	}
	settings.DohSettings = DefaultDohSettings()
	settings.DohSettings.Log = NewNoopLogger()
	settings.DohSettings.DialContextSettings = &DialContextSettings{DialContext: network.dialTcp}
	if options.configure != nil {
		options.configure(settings)
	}
	strategy := NewClientStrategy(ctx, settings)
	cache := strategy.internalDohResolver.getCache()
	doh := options.doh
	if doh == nil {
		doh = &carrierTestDoh{addrs: []netip.Addr{netip.MustParseAddr(carrierTestFrontIp.String())}}
	}
	var dohRoundTripper http.RoundTripper = doh
	if options.dohRoundTripper != nil {
		dohRoundTripper = options.dohRoundTripper
	}
	cache.remoteClient.httpClient = &http.Client{Transport: dohRoundTripper}
	cache.bootstrapLookupIP = func(ctx context.Context, network string, host string) ([]net.IP, error) {
		if len(options.plainAddrs) == 0 || network == "ip6" {
			return nil, errors.New("synthetic plain dns refusal")
		}
		return options.plainAddrs, nil
	}
	return strategy
}

// Ends what runs under a test's context and lets it finish on the clock. A
// strategy is ended by its context alone: its own watcher closes it then, and
// a second close beside the watcher's would wait for it on a mutex, which
// holds the clock the close itself needs.
func carrierTestCancelAndWait(cancel context.CancelFunc) {
	cancel()
	time.Sleep(time.Minute)
	synctest.Wait()
}

// The settings of a platform transport on the network, as a device's are with
// its space's alt url, and production's but for the endpoint.
func newCarrierTestTransportSettings(network *carrierTestNetwork, roots *x509.CertPool) *PlatformTransportSettings {
	settings := testingDefaultPlatformTransportSettings()
	settings.Log = NewNoopLogger()
	settings.AltUrl = "https://" + carrierTestAltHost
	settings.DnsPumpHost = ""
	settings.EnableH1Plus = false
	settings.QuicTlsConfig = &tls.Config{RootCAs: roots}
	settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) { return network.dial(), nil }
	return settings
}

// One platform transport of the strategy, and how it has been connected.
type carrierTestTransport struct {
	transport *PlatformTransport
	startTime time.Time

	// the instants its connection came and went, in order
	connectedTimes    []time.Duration
	disconnectedTimes []time.Duration
	connectedFor      time.Duration
}

func newCarrierTestTransport(
	ctx context.Context,
	strategy *ClientStrategy,
	settings *PlatformTransportSettings,
	targetMode TransportMode,
) *carrierTestTransport {
	return &carrierTestTransport{
		startTime: time.Now(),
		transport: NewPlatformTransportWithTargetMode(
			ctx,
			strategy,
			NewRouteManagerWithLogger(ctx, "dns carrier test", NewNoopLogger()),
			// a websocket without tls, as only h1 reads the scheme
			"ws://"+carrierTestConnectHost,
			&ClientAuth{ByJwt: "synthetic", InstanceId: NewId(), AppVersion: "test"},
			targetMode,
			settings,
		),
	}
}

// Watches the transport for the duration, on the clock's 10 ms, and adds to
// its record.
func (self *carrierTestTransport) watch(duration time.Duration) {
	const step = 10 * time.Millisecond
	for end := time.Now().Add(duration); time.Now().Before(end); {
		connected := len(self.disconnectedTimes) < len(self.connectedTimes)
		if now := self.transport.IsConnected(); now != connected {
			if now {
				self.connectedTimes = append(self.connectedTimes, time.Since(self.startTime))
			} else {
				self.disconnectedTimes = append(self.disconnectedTimes, time.Since(self.startTime))
			}
			connected = now
		}
		time.Sleep(step)
		if connected {
			self.connectedFor += step
		}
	}
}

// How long it has been without a connection since its first one, now included.
func (self *carrierTestTransport) gap() time.Duration {
	gap := time.Duration(0)
	for i, disconnectedTime := range self.disconnectedTimes {
		connectedTime := time.Since(self.startTime)
		if i+1 < len(self.connectedTimes) {
			connectedTime = self.connectedTimes[i+1]
		}
		gap += connectedTime - disconnectedTime
	}
	return gap
}

// Closes the transport and joins what it owns.
func (self *carrierTestTransport) close(t *testing.T) {
	t.Helper()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Minute)
	defer closeCancel()
	if err := self.transport.CloseAndWait(closeCtx); err != nil {
		t.Error(err)
	}
}

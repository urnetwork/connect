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
	"sync"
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

// The front's address, and a client's.
var (
	carrierTestFrontIp  = net.ParseIP("192.0.2.10").To4()
	carrierTestClientIp = net.ParseIP("198.51.100.20").To4()
)

// What the network does with one datagram: each entry delivers a copy of it
// after the delay, and none drops it. It may replace the datagram's data.
type carrierTestShape func(packet *simnet.Packet) []time.Duration

// A simulated network whose every datagram goes through a shape, by default
// one that delivers it after the latency. Safe for concurrent use.
type carrierTestNetwork struct {
	latency time.Duration

	stateLock sync.Mutex
	nodes     map[string]simnet.PacketReceiver
	shape     carrierTestShape
	nextPort  int
	// the datagrams sent to each port of the front, delivered or not
	portSentCounts map[int]int
	// what serves the tcp connections, nil for a network that blackholes them
	tcpFront *carrierTestH1Front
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
	var receiver simnet.PacketReceiver
	var delays []time.Duration
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if udpAddr, ok := packet.To.(*net.UDPAddr); ok && udpAddr.IP.Equal(carrierTestFrontIp) {
			self.portSentCounts[udpAddr.Port] += 1
		}
		receiver = self.nodes[packet.To.String()]
		delays = []time.Duration{self.latency}
		if self.shape != nil {
			delays = self.shape(&packet)
		}
	}()
	if receiver == nil {
		return nil
	}
	for _, delay := range delays {
		time.AfterFunc(delay, func() { receiver.RecvPacket(packet) })
	}
	return nil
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
func (self *carrierTestNetwork) dial() *simnet.SimConn {
	port := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.nextPort += 1
		return self.nextPort
	}()
	return self.listen(&net.UDPAddr{IP: carrierTestClientIp, Port: port})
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
		frontAddr, ok := packet.To.(*net.UDPAddr)
		if !ok || !frontAddr.IP.Equal(carrierTestFrontIp) {
			frontAddr, _ = packet.From.(*net.UDPAddr)
		}
		if frontAddr == nil || !open[frontAddr.Port] {
			return nil
		}
		return []time.Duration{latency}
	}
}

// A test front: the api over http3 and connect's auth exchange, as alt
// dispatches them, on one port, under the dns translation for whodis.
type carrierTestFront struct {
	t           *testing.T
	ctx         context.Context
	cancel      context.CancelFunc
	translation net.PacketConn
	socket      net.PacketConn
	transport   *quic.Transport
	listener    *quic.Listener
	workers     sync.WaitGroup

	stateLock sync.Mutex
	// the connect connections whose auth exchange completed, in order
	connectConns []*quic.Conn
	// api requests answered
	apiCount int
}

// What a front serves with.
type carrierTestFrontOptions struct {
	whodis     bool
	quicConfig *quic.Config
	// refuses every connect connection after its handshake, with the code
	refuseCode quic.ApplicationErrorCode
	refuse     bool
	// the translation's settings, changed from a front's
	translation func(settings *PacketTranslationSettings)
}

// The certificate of the space's names, its roots, and a server config of it.
func carrierTestTls(t *testing.T, hosts ...string) (serverTlsConfig *tls.Config, roots *x509.CertPool) {
	t.Helper()
	if len(hosts) == 0 {
		hosts = []string{carrierTestApiHost, carrierTestConnectHost}
	}
	certPem, keyPem, err := selfSign(hosts, "dns carrier test", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPem) {
		t.Fatal("the fixture certificate is not a usable root")
	}
	// h3 for the api; a connect client offers no protocol
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		GetConfigForClient: func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
			config := &tls.Config{Certificates: []tls.Certificate{cert}}
			if 0 < len(clientHello.SupportedProtos) {
				config.NextProtos = []string{http3.NextProtoH3}
			}
			return config, nil
		},
	}, roots
}

func newCarrierTestFront(
	t *testing.T,
	network *carrierTestNetwork,
	port int,
	serverTlsConfig *tls.Config,
	options carrierTestFrontOptions,
) *carrierTestFront {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	front := &carrierTestFront{t: t, ctx: ctx, cancel: cancel}
	front.socket = network.listen(&net.UDPAddr{IP: carrierTestFrontIp, Port: port})
	served := front.socket
	if options.whodis {
		ptSettings := DefaultPacketTranslationSettings()
		ptSettings.Log = NewNoopLogger()
		ptSettings.DnsTlds = [][]byte{[]byte(DefaultExtenderDnsTld)}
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
	quicConfig := options.quicConfig
	if quicConfig == nil {
		quicConfig = &quic.Config{}
	}
	quicConfig = quicConfig.Clone()
	quicConfig.EnableDatagrams = true
	front.transport = &quic.Transport{Conn: served}
	listener, err := front.transport.Listen(serverTlsConfig, quicConfig)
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
			front.workers.Add(1)
			go func() {
				defer front.workers.Done()
				if options.refuse && conn.ConnectionState().TLS.NegotiatedProtocol == "" {
					conn.CloseWithError(options.refuseCode, "refused")
					return
				}
				front.serve(conn)
			}()
		}
	}()
	return front
}

func (self *carrierTestFront) serve(conn *quic.Conn) {
	defer conn.CloseWithError(0, "")
	stop := context.AfterFunc(self.ctx, func() { conn.CloseWithError(0, "") })
	defer stop()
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

// Ends the front as a process exit does not: every connection is closed first.
func (self *carrierTestFront) close() {
	self.cancel()
	self.listener.Close()
	self.workers.Wait()
	self.transport.Close()
	if self.translation != nil {
		self.translation.Close()
	}
	self.socket.Close()
}

// A test front's h1: connect's websocket, which authenticates by its headers,
// on in-memory pipes.
type carrierTestH1Front struct {
	workers sync.WaitGroup

	stateLock sync.Mutex
	conns     []*websocket.Conn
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
	upgrader := websocket.Upgrader{}
	ws, err := upgrader.Upgrade(&h1LivenessHijackWriter{header: http.Header{}, conn: conn, reader: reader}, request, nil)
	if err != nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.conns = append(self.conns, ws)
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
	settings.DohSettings.IpVersion = 4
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
	cache.remoteClient.httpClient = &http.Client{Transport: doh}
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

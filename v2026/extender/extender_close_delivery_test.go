package extender

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026"
)

// What a client writes just before it closes a udp carrier reaches the other
// end. The last thing an h3 carrier writes is its QUIC close, and a platform
// that never hears it holds the connection, and routes to it, until its idle
// timeout.

const testCloseCode = quic.ApplicationErrorCode(7)

// The platform's idle timeout, and how soon it must hear a close instead.
const testClosePlatformIdleTimeout = 20 * time.Second
const testCloseDeliveryTimeout = 10 * time.Second

// A loopback udp endpoint of a carrier that loses what it sends on request.
type testLossyEndpoint struct {
	net.PacketConn
	losing    atomic.Bool
	closeOnce sync.Once
	closed    chan struct{}
}

func (self *testLossyEndpoint) WriteTo(b []byte, addr net.Addr) (int, error) {
	if self.losing.Load() {
		return len(b), nil
	}
	return self.PacketConn.WriteTo(b, addr)
}

func (self *testLossyEndpoint) Close() error {
	err := self.PacketConn.Close()
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return err
}

// The endpoints of the carriers one test dials.
type testLossyEndpoints struct {
	stateLock sync.Mutex
	endpoints []*testLossyEndpoint
}

func (self *testLossyEndpoints) open(context.Context) (net.PacketConn, error) {
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	endpoint := &testLossyEndpoint{PacketConn: packetConn, closed: make(chan struct{})}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.endpoints = append(self.endpoints, endpoint)
	return endpoint, nil
}

func (self *testLossyEndpoints) all() []*testLossyEndpoint {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*testLossyEndpoint{}, self.endpoints...)
}

func (self *testLossyEndpoints) setLosing(losing bool) {
	for _, endpoint := range self.all() {
		endpoint.losing.Store(losing)
	}
}

func (self *testLossyEndpoints) connectSettings(fixture *extenderFixture) *connect.ConnectSettings {
	connectSettings := fixture.connectSettings()
	connectSettings.DialContextSettings = &connect.DialContextSettings{
		DialContext:       (&net.Dialer{}).DialContext,
		PacketConnFactory: self.open,
	}
	return connectSettings
}

// A QUIC platform that echoes the first stream of each connection.
func newTestClosePlatform(t *testing.T, certificate *tls.Certificate) (string, <-chan *quic.Conn) {
	t.Helper()
	listener, err := quic.ListenAddr(
		"127.0.0.1:0",
		&tls.Config{
			Certificates: []tls.Certificate{*certificate},
			NextProtos:   []string{"close-test"},
		},
		&quic.Config{MaxIdleTimeout: testClosePlatformIdleTimeout},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	accepted := make(chan *quic.Conn, 1)
	go func() {
		conn, err := listener.Accept(context.Background())
		if err != nil {
			return
		}
		accepted <- conn
		stream, err := conn.AcceptStream(context.Background())
		if err != nil {
			return
		}
		io.Copy(stream, stream)
	}()
	return listener.Addr().String(), accepted
}

// Everything the carrier sends while the client closes is lost, so only a
// carrier that outlives its close to repeat it can deliver the inner close.
func testExtenderCloseReachesPlatform(t *testing.T, carrier string) {
	var accepted <-chan *quic.Conn
	fixture := newExtenderFixtureWithSetup(t, "127.0.0.1", []string{testSecret}, nil, func(fixture *extenderFixture, settings *ExtenderSettings) {
		var platformAddress string
		platformAddress, accepted = newTestClosePlatform(t, fixture.destination.certificate)
		settings.DialPacketContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp4", platformAddress)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	endpoints := &testLossyEndpoints{}
	packetConn, err := connect.NewExtenderPacketDialContext(
		endpoints.connectSettings(fixture),
		fixture.extenderConfig(carrier),
	)(ctx, "udp4", "dest.example:443")
	if err != nil {
		t.Fatal(err)
	}
	defer packetConn.Close()
	quicTransport := &quic.Transport{Conn: packetConn}
	defer quicTransport.Close()
	conn, err := quicTransport.Dial(
		ctx,
		connect.ExtenderPacketConnRemoteAddr(packetConn),
		&tls.Config{
			RootCAs:    fixture.destination.rootCas,
			ServerName: "dest.example",
			NextProtos: []string{"close-test"},
		},
		&quic.Config{},
	)
	if err != nil {
		t.Fatal(err)
	}
	// the connection carries both ways before it is closed
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(stream, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	platformConn := <-accepted

	// the order a platform transport closes an h3 carrier in
	endpoints.setLosing(true)
	conn.CloseWithError(testCloseCode, "")
	quicTransport.Close()
	packetConn.Close()
	endpoints.setLosing(false)

	select {
	case <-platformConn.Context().Done():
	case <-time.After(testCloseDeliveryTimeout):
		t.Fatalf("%s: the platform still holds the connection %s after the client closed it", carrier, testCloseDeliveryTimeout)
	}
	cause := context.Cause(platformConn.Context())
	var closeErr *quic.ApplicationError
	if !errors.As(cause, &closeErr) || !closeErr.Remote || closeErr.ErrorCode != testCloseCode {
		t.Fatalf("%s: the platform's connection ended with %v, want the client's close", carrier, cause)
	}
}

func TestExtenderCloseReachesPlatformOverQuicCarrier(t *testing.T) {
	testExtenderCloseReachesPlatform(t, connect.ExtenderCarrierQuic)
}

func TestExtenderCloseReachesPlatformOverDnsCarrier(t *testing.T) {
	testExtenderCloseReachesPlatform(t, connect.ExtenderCarrierDns)
}

// A close on a path that has gone silent returns while the carrier is still
// trying to deliver, so a reconnect never waits for it. A read it interrupts
// ends as closed, not as a path that timed out, and the carrier is released.
func testExtenderCloseDoesNotWait(t *testing.T, carrier string) {
	fixture := newExtenderFixture(t, "127.0.0.1", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	endpoints := &testLossyEndpoints{}
	conn, _, err := connect.DialExtender(
		ctx,
		endpoints.connectSettings(fixture),
		fixture.extenderConfig(carrier),
		&connect.ExtenderDial{DestinationHost: "dest.example", DestinationPort: 443},
	)
	if err != nil {
		t.Fatal(err)
	}
	readErr := make(chan error, 1)
	go func() {
		// the destination says nothing before a ClientHello
		_, err := conn.Read(make([]byte, 1))
		readErr <- err
	}()

	endpoints.setLosing(true)
	conn.Close()
	open := 0
	for _, endpoint := range endpoints.all() {
		select {
		case <-endpoint.closed:
		default:
			open += 1
		}
	}
	if open == 0 {
		t.Fatalf("%s: the close waited for the carrier to be released", carrier)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("%s: the interrupted read = %v, want %v", carrier, err, net.ErrClosed)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: the close did not end the read", carrier)
	}
	if _, err := conn.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("%s: a write after the close = %v, want %v", carrier, err, net.ErrClosed)
	}
	for _, endpoint := range endpoints.all() {
		select {
		case <-endpoint.closed:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the closed carrier was never released", carrier)
		}
	}
}

func TestExtenderCloseDoesNotWaitOnQuicCarrier(t *testing.T) {
	testExtenderCloseDoesNotWait(t, connect.ExtenderCarrierQuic)
}

func TestExtenderCloseDoesNotWaitOnDnsCarrier(t *testing.T) {
	testExtenderCloseDoesNotWait(t, connect.ExtenderCarrierDns)
}

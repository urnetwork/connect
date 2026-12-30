package extender

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"

	"github.com/urnetwork/connect/v2026"
)

// The close of a taken-over http3 stream beside a write in progress. quic-go's
// Close must not run beside a Write, so the extender's ends the write first.

// Longer than any close here takes, and short enough to report one that waits.
const testCloseWaitTimeout = 15 * time.Second

// What the close lets a write in progress take (extenderStreamCloseWriteTimeout).
const testCloseWriteTimeout = 1 * time.Second

// The client's stream window in these tests, and a write that is larger.
const testCloseWaitWindowByteCount = 16 * 1024
const testCloseWaitWriteByteCount = 4 * testCloseWaitWindowByteCount

// A stream the extender took over, and the client's end of it.
type testTakenOverStream struct {
	conn       net.Conn
	stream     *http3.RequestStream
	clientConn *quic.Conn
}

// Takes over one request of an http3 connection on loopback, as the extender's
// handler does, with a client whose window is testCloseWaitWindowByteCount.
func newTestTakenOverStream(t *testing.T) *testTakenOverStream {
	t.Helper()
	certificate := newDestination(t).certificate
	listener, err := quic.ListenAddrEarly(
		"127.0.0.1:0",
		&tls.Config{Certificates: []tls.Certificate{*certificate}, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	takenOver := make(chan net.Conn, 1)
	server := &http3.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		conn, err := takeOverConn(w, req)
		if err != nil {
			t.Errorf("take over: %v", err)
			return
		}
		takenOver <- conn
		<-ctx.Done()
	})}
	served := make(chan struct{})
	go func() {
		defer close(served)
		server.ServeListener(listener)
	}()
	t.Cleanup(func() {
		cancel()
		server.Close()
		listener.Close()
		<-served
	})

	dialCtx, dialCancel := context.WithTimeout(ctx, testCloseWaitTimeout)
	defer dialCancel()
	clientConn, err := quic.DialAddr(
		dialCtx,
		listener.Addr().String(),
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{
			InitialStreamReceiveWindow: testCloseWaitWindowByteCount,
			MaxStreamReceiveWindow:     testCloseWaitWindowByteCount,
			KeepAlivePeriod:            time.Second,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clientConn.CloseWithError(0, "") })
	stream, err := (&http3.Transport{}).NewClientConn(clientConn).OpenRequestStream(dialCtx)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://dest.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.SendRequestHeader(req); err != nil {
		t.Fatal(err)
	}
	// the response is flushed with the first write
	return &testTakenOverStream{conn: <-takenOver, stream: stream, clientConn: clientConn}
}

type testWriteResult struct {
	n   int
	err error
}

// Starts a write larger than the client's window, and returns once the client has
// its first byte.
func (self *testTakenOverStream) startWaitingWrite(t *testing.T, b []byte) <-chan testWriteResult {
	t.Helper()
	results := make(chan testWriteResult, 1)
	go func() {
		n, err := self.conn.Write(b)
		results <- testWriteResult{n: n, err: err}
	}()
	self.stream.SetReadDeadline(time.Now().Add(testCloseWaitTimeout))
	if _, err := self.stream.ReadResponse(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(self.stream, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-results:
		t.Fatalf("a write of %d bytes into a window of %d returned: %d, %v", len(b), testCloseWaitWindowByteCount, result.n, result.err)
	default:
	}
	return results
}

// The client reads what is left and then the extender's reset, not an end.
func (self *testTakenOverStream) requireReset(t *testing.T) {
	t.Helper()
	self.stream.SetReadDeadline(time.Now().Add(testCloseWaitTimeout))
	n, err := io.Copy(io.Discard, self.stream)
	var http3Err *http3.Error
	if !errors.As(err, &http3Err) || !http3Err.Remote || http3Err.ErrorCode != http3.ErrCodeRequestCanceled {
		t.Fatalf("the client read %d more bytes and then %v, want the stream's reset", n, err)
	}
}

// The forward socket of a udp relay with something to send at all times. Its
// write fails, which ends the relay.
type testEndlessDatagramConn struct {
	net.Conn
	reads     atomic.Int64
	closeOnce sync.Once
	closed    chan struct{}
}

func newTestEndlessDatagramConn() *testEndlessDatagramConn {
	return &testEndlessDatagramConn{closed: make(chan struct{})}
}

func (self *testEndlessDatagramConn) Read(b []byte) (int, error) {
	select {
	case <-self.closed:
		return 0, net.ErrClosed
	default:
		self.reads.Add(1)
		return min(len(b), 1200), nil
	}
}

func (self *testEndlessDatagramConn) Write(b []byte) (int, error) {
	return 0, errors.New("the destination is gone")
}

func (self *testEndlessDatagramConn) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return nil
}

// The same socket, which keeps what it is sent and fails at testLastDatagram.
type testLastDatagramConn struct {
	*testEndlessDatagramConn
	stateLock sync.Mutex
	datagrams []string
}

const testLastDatagram = "last"

func (self *testLastDatagramConn) Write(b []byte) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.datagrams = append(self.datagrams, string(b))
	if string(b) == testLastDatagram {
		return len(b), errors.New("the destination is gone")
	}
	return len(b), nil
}

// Waits until each relay is in a write to its client.
func awaitWaitingWrites(t *testing.T, forwardConns ...*testEndlessDatagramConn) {
	t.Helper()
	deadline := time.Now().Add(testCloseWaitTimeout)
	for previous := int64(0); ; {
		time.Sleep(300 * time.Millisecond)
		reads := int64(0)
		started := true
		for _, forwardConn := range forwardConns {
			n := forwardConn.reads.Load()
			started = started && 0 < n
			reads += n
		}
		if started && reads == previous {
			return
		}
		previous = reads
		if deadline.Before(time.Now()) {
			t.Fatalf("the relays are not in a write after %d datagrams", reads)
		}
	}
}

// A relay that ends beside its write to the client closes both its ends, and its
// connection and the extender end after it.
func testExtenderRelayCloseEndsItsWrite(t *testing.T, carrier string) {
	forwardConn := newTestEndlessDatagramConn()
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.QuicIdleTimeout = 2 * time.Second
		settings.DialPacketContext = func(context.Context, string, string) (net.Conn, error) {
			return forwardConn, nil
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	endpoints := &testLossyEndpoints{}
	conn, _, err := connect.DialExtender(
		ctx,
		endpoints.connectSettings(fixture),
		fixture.extenderConfig(carrier),
		&connect.ExtenderDial{DestinationHost: "dest.example", DestinationPort: 443, Datagram: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if count := fixture.server.ConnectionCount(); count != 1 {
		t.Fatalf("%s: %d connections are open, want 1", carrier, count)
	}
	awaitWaitingWrites(t, forwardConn)

	// the other direction ends the relay, which closes both its ends
	if err := connect.WriteExtenderDatagram(conn, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-forwardConn.closed:
	case <-time.After(testCloseWaitTimeout):
		t.Fatalf("%s: the relay still holds its destination", carrier)
	}

	// the connection ends at its idle timeout
	endpoints.setLosing(true)
	conn.Close()
	deadline := time.Now().Add(testCloseWaitTimeout)
	for fixture.server.ConnectionCount() != 0 {
		if deadline.Before(time.Now()) {
			t.Fatalf("%s: %d connections are open past their idle timeout, want 0", carrier, fixture.server.ConnectionCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		fixture.server.CloseAndWait()
	}()
	select {
	case <-closed:
	case <-time.After(testCloseWaitTimeout):
		t.Fatalf("%s: the extender's close did not return", carrier)
	}
}

func TestExtenderRelayCloseEndsItsWriteOverQuicCarrier(t *testing.T) {
	testExtenderRelayCloseEndsItsWrite(t, connect.ExtenderCarrierQuic)
}

func TestExtenderRelayCloseEndsItsWriteOverDnsCarrier(t *testing.T) {
	testExtenderRelayCloseEndsItsWrite(t, connect.ExtenderCarrierDns)
}

// A client whose stream the extender reset closes its connection on the wire, and
// what it sent before is at its destination.
func TestExtenderCarrierClosesAfterAReset(t *testing.T) {
	forwardConn := &testLastDatagramConn{testEndlessDatagramConn: newTestEndlessDatagramConn()}
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.DialPacketContext = func(context.Context, string, string) (net.Conn, error) {
			return forwardConn, nil
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, _, err := connect.DialExtender(
		ctx,
		fixture.connectSettings(),
		fixture.extenderConfig(connect.ExtenderCarrierQuic),
		&connect.ExtenderDial{DestinationHost: "dest.example", DestinationPort: 443, Datagram: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	awaitWaitingWrites(t, forwardConn.testEndlessDatagramConn)
	datagrams := []string{"first", "second", testLastDatagram}
	for _, datagram := range datagrams {
		if err := connect.WriteExtenderDatagram(conn, []byte(datagram)); err != nil {
			t.Fatal(err)
		}
	}
	// the relay lets its destination go once it has reset the client's stream
	select {
	case <-forwardConn.closed:
	case <-time.After(testCloseWaitTimeout):
		t.Fatal("the relay still holds its destination")
	}
	startTime := time.Now()
	conn.Close()
	limit := fixture.settings.QuicIdleTimeout / 3
	for fixture.server.ConnectionCount() != 0 {
		if limit < time.Since(startTime) {
			t.Fatalf("the extender did not hear the client's close within %s", limit)
		}
		time.Sleep(time.Millisecond)
	}
	t.Logf("the connection ended %s after the client's close", time.Since(startTime))
	forwardConn.stateLock.Lock()
	defer forwardConn.stateLock.Unlock()
	if !slices.Equal(forwardConn.datagrams, datagrams) {
		t.Fatalf("the destination has %q, want %q", forwardConn.datagrams, datagrams)
	}
}

// The extender's close ends its relays beside their writes, and takes no longer
// for many than for one.
func TestExtenderCloseAndWaitEndsItsRelays(t *testing.T) {
	for _, clientCount := range []int{1, 50} {
		forwardConns := make(chan *testEndlessDatagramConn, clientCount)
		fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
			settings.DialPacketContext = func(context.Context, string, string) (net.Conn, error) {
				forwardConn := newTestEndlessDatagramConn()
				forwardConns <- forwardConn
				return forwardConn, nil
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		for range clientCount {
			conn, _, err := connect.DialExtender(
				ctx,
				fixture.connectSettings(),
				fixture.extenderConfig(connect.ExtenderCarrierQuic),
				&connect.ExtenderDial{DestinationHost: "dest.example", DestinationPort: 443, Datagram: true},
			)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
		}
		relayConns := make([]*testEndlessDatagramConn, clientCount)
		for i := range relayConns {
			relayConns[i] = <-forwardConns
		}
		awaitWaitingWrites(t, relayConns...)
		if count := fixture.server.ConnectionCount(); count != clientCount {
			t.Fatalf("%d connections are open, want %d", count, clientCount)
		}
		startTime := time.Now()
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			fixture.server.CloseAndWait()
		}()
		select {
		case <-closed:
		case <-time.After(testCloseWaitTimeout):
			t.Fatalf("the close with %d clients did not return", clientCount)
		}
		elapsed := time.Since(startTime)
		t.Logf("the close with %d clients took %s", clientCount, elapsed)
		if 5*testCloseWriteTimeout < elapsed {
			t.Fatalf("the close with %d clients took %s", clientCount, elapsed)
		}
		if count := fixture.server.ConnectionCount(); count != 0 {
			t.Fatalf("%d connections are open after the close", count)
		}
	}
}

// The close ends a write that does not finish in time, and the client sees a
// reset: a clean end would pass a frame cut in its middle for the last one.
func TestStreamConnCloseEndsAWaitingWrite(t *testing.T) {
	pair := newTestTakenOverStream(t)
	results := pair.startWaitingWrite(t, make([]byte, testCloseWaitWriteByteCount))
	closed := make(chan error, 1)
	go func() { closed <- pair.conn.Close() }()
	select {
	case result := <-results:
		if !errors.Is(result.err, net.ErrClosed) {
			t.Fatalf("the interrupted write = %d, %v, want %v", result.n, result.err, net.ErrClosed)
		}
	case <-time.After(testCloseWaitTimeout):
		pair.conn.SetWriteDeadline(time.Now())
		t.Fatal("the write still waits after the close")
	}
	select {
	case <-closed:
	case <-time.After(testCloseWaitTimeout):
		t.Fatal("the close still waits")
	}
	pair.requireReset(t)
	if _, err := pair.conn.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("a write after the close = %v, want %v", err, net.ErrClosed)
	}
	if err := pair.conn.SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("a deadline after the close = %v, want %v", err, net.ErrClosed)
	}
}

// However many writes and closes there are at once, all of them end with the
// first close's bound.
func TestStreamConnCloseIsBoundedAsAWhole(t *testing.T) {
	pair := newTestTakenOverStream(t)
	results := pair.startWaitingWrite(t, make([]byte, testCloseWaitWriteByteCount))
	const callCount = 4
	writeErrs := make(chan error, callCount)
	for range callCount {
		go func() {
			_, err := pair.conn.Write(make([]byte, testCloseWaitWriteByteCount))
			writeErrs <- err
		}()
	}
	startTime := time.Now()
	closed := make(chan error, callCount)
	for range callCount {
		go func() { closed <- pair.conn.Close() }()
	}
	for range callCount {
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("close = %v", err)
			}
		case <-time.After(testCloseWaitTimeout):
			pair.conn.SetWriteDeadline(time.Now())
			t.Fatal("a close still waits")
		}
	}
	elapsed := time.Since(startTime)
	t.Logf("%d closes beside %d writes took %s", callCount, callCount+1, elapsed)
	if elapsed < testCloseWriteTimeout || 3*testCloseWriteTimeout < elapsed {
		t.Fatalf("the closes took %s, want the bound of one, %s", elapsed, testCloseWriteTimeout)
	}
	if result := <-results; !errors.Is(result.err, net.ErrClosed) {
		t.Fatalf("the interrupted write = %d, %v, want %v", result.n, result.err, net.ErrClosed)
	}
	for range callCount {
		if err := <-writeErrs; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("a write that waited its turn = %v, want %v", err, net.ErrClosed)
		}
	}
}

// The same for a write that ran into its own deadline before the close.
func TestStreamConnCloseResetsAfterACutWrite(t *testing.T) {
	pair := newTestTakenOverStream(t)
	results := pair.startWaitingWrite(t, make([]byte, testCloseWaitWriteByteCount))
	if err := pair.conn.SetWriteDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	if result := <-results; result.err == nil {
		t.Fatalf("the write past its deadline = %d, nil", result.n)
	}
	pair.conn.Close()
	pair.requireReset(t)
}

// What was written before the close arrives, and then the end of the stream:
// all of a write that had returned, and all of one that still waited, as long
// as the client goes on reading.
func TestStreamConnCloseDeliversWhatWasWritten(t *testing.T) {
	payload := make([]byte, testCloseWaitWriteByteCount)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	t.Run("returned", func(t *testing.T) {
		pair := newTestTakenOverStream(t)
		written := payload[:testCloseWaitWindowByteCount/2]
		if _, err := pair.conn.Write(written); err != nil {
			t.Fatal(err)
		}
		if err := pair.conn.Close(); err != nil {
			t.Fatal(err)
		}
		pair.stream.SetReadDeadline(time.Now().Add(testCloseWaitTimeout))
		if _, err := pair.stream.ReadResponse(); err != nil {
			t.Fatal(err)
		}
		if read, err := io.ReadAll(pair.stream); err != nil || !bytes.Equal(read, written) {
			t.Fatalf("the client read %d of %d bytes and then %v", len(read), len(written), err)
		}
	})
	t.Run("waiting", func(t *testing.T) {
		pair := newTestTakenOverStream(t)
		results := pair.startWaitingWrite(t, payload)
		closed := make(chan error, 1)
		go func() { closed <- pair.conn.Close() }()
		pair.stream.SetReadDeadline(time.Now().Add(testCloseWaitTimeout))
		if read, err := io.ReadAll(pair.stream); err != nil || !bytes.Equal(read, payload[1:]) {
			t.Fatalf("the client read %d of %d bytes and then %v", len(read), len(payload)-1, err)
		}
		if result := <-results; result.err != nil || result.n != len(payload) {
			t.Fatalf("the write beside the close = %d, %v, want all %d", result.n, result.err, len(payload))
		}
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	})
}

// The close ends a read that waits for the client too, as a socket's does.
func TestStreamConnCloseEndsAWaitingRead(t *testing.T) {
	pair := newTestTakenOverStream(t)
	readErr := make(chan error, 1)
	go func() {
		_, err := pair.conn.Read(make([]byte, 1))
		readErr <- err
	}()
	pair.conn.Close()
	select {
	case err := <-readErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("the interrupted read = %v, want %v", err, net.ErrClosed)
		}
	case <-time.After(testCloseWaitTimeout):
		pair.conn.SetReadDeadline(time.Now())
		t.Fatal("the read still waits after the close")
	}
}

// A udp relay that ends beside its write to the client returns, with the client's
// connection still up.
func TestDatagramRelayEndsBesideAWrite(t *testing.T) {
	pair := newTestTakenOverStream(t)
	forwardConn := newTestEndlessDatagramConn()
	settings := DefaultExtenderSettings()
	settings.DialPacketContext = func(context.Context, string, string) (net.Conn, error) {
		return forwardConn, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := NewExtenderServer(ctx, nil, []string{"127.0.0.1"}, nil, &net.Dialer{}, settings)
	defer server.Close()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		server.relayDatagram(ctx, cancel, pair.conn, extenderDatagramHeader(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}))
	}()
	awaitWaitingWrites(t, forwardConn)
	if err := connect.WriteExtenderDatagram(pair.stream, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(testCloseWaitTimeout):
		pair.conn.SetWriteDeadline(time.Now())
		t.Fatal("the relay did not return")
	}
	if err := pair.clientConn.Context().Err(); err != nil {
		t.Fatalf("the client's connection ended first: %v", context.Cause(pair.clientConn.Context()))
	}
}

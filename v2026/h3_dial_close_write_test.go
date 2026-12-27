package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/quic-go/v2026"
)

// The packet connection of an extender's carrier, whose write waits for flow
// control: while held, a write gets no room, and only its deadline ends it.
type heldWritePacketConn struct {
	net.PacketConn
	// the held writes get their room when a deadline is set, instead of
	// failing when it passes
	roomAtDeadlineSet bool

	held atomic.Bool
	// the held writes that got room
	heldWriteCount atomic.Int64

	writing  chan struct{}
	room     chan struct{}
	expired  chan struct{}
	holdOnce sync.Once
	endOnce  sync.Once

	stateLock sync.Mutex
	// a deadline was set, and how far ahead the first one was
	deadlineSet     bool
	deadlineTimeout time.Duration
}

func newHeldWritePacketConn(packetConn net.PacketConn) *heldWritePacketConn {
	return &heldWritePacketConn{
		PacketConn: packetConn,
		writing:    make(chan struct{}),
		room:       make(chan struct{}),
		expired:    make(chan struct{}),
	}
}

func (self *heldWritePacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if !self.held.Load() {
		return self.PacketConn.WriteTo(b, addr)
	}
	self.holdOnce.Do(func() { close(self.writing) })
	select {
	case <-self.room:
		n, err := self.PacketConn.WriteTo(b, addr)
		if err == nil {
			self.heldWriteCount.Add(1)
		}
		return n, err
	case <-self.expired:
		return 0, os.ErrDeadlineExceeded
	}
}

func (self *heldWritePacketConn) SetWriteDeadline(t time.Time) error {
	timeout := time.Until(t)
	first := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		first := !self.deadlineSet
		if first {
			self.deadlineSet = true
			self.deadlineTimeout = timeout
		}
		return first
	}()
	if self.roomAtDeadlineSet {
		if first {
			close(self.room)
		}
	} else {
		time.AfterFunc(timeout, self.expire)
	}
	return nil
}

func (self *heldWritePacketConn) firstDeadline() (timeout time.Duration, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.deadlineTimeout, self.deadlineSet
}

func (self *heldWritePacketConn) expire() {
	self.endOnce.Do(func() { close(self.expired) })
}

// Dials a loopback QUIC server through a held packet connection, writes an
// upload whose packet is held, and closes the attempt. Returns the server's side.
func closeH3AttemptWithHeldWrite(t *testing.T, roomAtDeadlineSet bool) (*heldWritePacketConn, *quic.Conn) {
	t.Helper()
	certPem, keyPem, err := selfSign([]string{"127.0.0.1"}, "close-write-test", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"close-write-test"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	packetConn := newHeldWritePacketConn(socket)
	packetConn.roomAtDeadlineSet = roomAtDeadlineSet
	attempt := &h3DialAttempt{
		relayed:       true,
		packetConn:    packetConn,
		quicTransport: &quic.Transport{Conn: packetConn},
	}
	attempt.conn, err = attempt.quicTransport.Dial(ctx, listener.Addr(), &tls.Config{
		InsecureSkipVerify: true, // the fixture's self-signed certificate
		NextProtos:         []string{"close-write-test"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := attempt.conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	packetConn.held.Store(true)
	if _, err := stream.Write([]byte("upload")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-packetConn.writing:
	case <-ctx.Done():
		t.Fatal("the upload wrote no packet")
	}

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		attempt.close()
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		packetConn.expire()
		<-closed
		t.Fatal("the close waited for a write that gets no room")
	}
	if timeout, ok := packetConn.firstDeadline(); !ok || h3CloseWriteTimeout < timeout {
		t.Fatalf("the close gave the write %s (set = %t), want at most %s", timeout, ok, h3CloseWriteTimeout)
	}
	return packetConn, serverConn
}

// A network change during an upload over H3 behind an extender: the write in
// progress never gets room on the dead path. The close of the connection, which
// the reconnect waits for, must not wait for it.
func TestH3CloseBehindExtenderDoesNotWaitForAHeldWrite(t *testing.T) {
	closeH3AttemptWithHeldWrite(t, false)
}

// The same close on a path that is alive: the write gets its room, and both the
// upload's packet and the close go out.
func TestH3CloseBehindExtenderDeliversAWriteThatGetsRoom(t *testing.T) {
	packetConn, serverConn := closeH3AttemptWithHeldWrite(t, true)
	if writeCount := packetConn.heldWriteCount.Load(); writeCount < 2 {
		t.Fatalf("%d packets were written once there was room, want the upload's and the close's", writeCount)
	}
	select {
	case <-serverConn.Context().Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the platform did not hear the close")
	}
	var closeErr *quic.ApplicationError
	if cause := context.Cause(serverConn.Context()); !errors.As(cause, &closeErr) || !closeErr.Remote {
		t.Fatalf("the platform's connection ended with %v, want the client's close", cause)
	}
}

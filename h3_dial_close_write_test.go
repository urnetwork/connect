package connect

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/quic-go"
)

// The packet connection of an extender's carrier, whose write waits for flow
// control: while held, a write gets no room, and only its deadline ends it.
type heldWritePacketConn struct {
	net.PacketConn
	held     atomic.Bool
	writing  chan struct{}
	expired  chan struct{}
	holdOnce sync.Once
	endOnce  sync.Once
}

func newHeldWritePacketConn(packetConn net.PacketConn) *heldWritePacketConn {
	return &heldWritePacketConn{
		PacketConn: packetConn,
		writing:    make(chan struct{}),
		expired:    make(chan struct{}),
	}
}

func (self *heldWritePacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if !self.held.Load() {
		return self.PacketConn.WriteTo(b, addr)
	}
	self.holdOnce.Do(func() { close(self.writing) })
	<-self.expired
	return 0, os.ErrDeadlineExceeded
}

func (self *heldWritePacketConn) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		time.AfterFunc(time.Until(t), self.expire)
	}
	return nil
}

func (self *heldWritePacketConn) expire() {
	self.endOnce.Do(func() { close(self.expired) })
}

// A network change during an upload over H3 behind an extender: the write in
// progress never gets room on the dead path. The close of the connection, which
// the reconnect waits for, must not wait for it.
func TestH3CloseBehindExtenderDoesNotWaitForAHeldWrite(t *testing.T) {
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
	defer listener.Close()

	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	packetConn := newHeldWritePacketConn(socket)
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
}

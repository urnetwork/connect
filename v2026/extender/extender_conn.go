package extender

import (
	"net"
	"sync"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// Connection adapters shared by the three carriers.

// connWithInitialBytes puts already-read bytes back in front of a connection.
// The tcp carrier reads four bytes to tell a v1 length-prefixed header from an
// http request (A3); when it is an http request those bytes belong to the
// request line or the h2 preface and must be seen by the server that follows.
// The same puts back what a hijack had already buffered past the request, and
// what the loop check of an NLayer extender read of the inner stream (A11).
//
// It also carries the server name of the terminated connection, which is the
// only place the requested name survives once the connection is no longer a
// *tls.Conn (A5).
//
// Close is idempotent and closes the channel the carrier joins on, so the
// carrier can wait for the http server to finish with the connection without
// racing the handler.
type connWithInitialBytes struct {
	net.Conn
	initialBytes []byte
	serverName   string
	closeOnce    sync.Once
	closed       chan struct{}
}

func newConnWithInitialBytes(
	conn net.Conn,
	initialBytes []byte,
	serverName string,
) *connWithInitialBytes {
	return &connWithInitialBytes{
		Conn:         conn,
		initialBytes: initialBytes,
		serverName:   serverName,
		closed:       make(chan struct{}),
	}
}

func (self *connWithInitialBytes) Read(b []byte) (int, error) {
	m := min(len(self.initialBytes), len(b))
	if 0 < m {
		copy(b[0:m], self.initialBytes[0:m])
		self.initialBytes = self.initialBytes[m:]
		// return only the prefix; mixing in a socket read would block on
		// bytes the peer may not have sent yet
		return m, nil
	}
	return self.Conn.Read(b)
}

func (self *connWithInitialBytes) Close() error {
	var err error
	self.closeOnce.Do(func() {
		err = self.Conn.Close()
		close(self.closed)
	})
	return err
}

// Closed reports connection release, which is how a carrier joins an http
// server it handed the connection to.
func (self *connWithInitialBytes) Closed() <-chan struct{} {
	return self.closed
}

// singleConnListener hands one already-accepted connection to an http server
// and then blocks until the listener is closed. The extender terminates its
// own tls and decides per connection whether the bytes are v1 or http, so it
// cannot give the http server a listener of its own.
type singleConnListener struct {
	conn       net.Conn
	addr       net.Addr
	acceptOnce sync.Once
	closeOnce  sync.Once
	closed     chan struct{}
}

func newSingleConnListener(conn net.Conn, addr net.Addr) *singleConnListener {
	return &singleConnListener{
		conn:   conn,
		addr:   addr,
		closed: make(chan struct{}),
	}
}

func (self *singleConnListener) Accept() (net.Conn, error) {
	var conn net.Conn
	self.acceptOnce.Do(func() {
		conn = self.conn
	})
	if conn != nil {
		return conn, nil
	}
	<-self.closed
	return nil, net.ErrClosed
}

func (self *singleConnListener) Close() error {
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return nil
}

func (self *singleConnListener) Addr() net.Addr {
	return self.addr
}

// extenderStreamCloseWriteTimeout bounds how long the close of a taken-over
// stream lets a write that is in progress finish. A client that closes while the
// extender sends to it reads on, to the end of the stream, so the write needs
// about a round trip.
const extenderStreamCloseWriteTimeout = 1 * time.Second

// streamConn adapts one taken-over http3 stream to a connection, so the udp
// carriers reach the same relay as the tcp carrier. The quic connection stays
// owned by the carrier, so closing this closes only the stream.
//
// quic's Close must not run beside a Write, and does not end a Read. So this
// Close ends both first, as a socket's does, and then finishes the stream: with
// its end, or with a reset where a write was cut, since the client would take the
// end after a part of a frame for the end of what was sent.
type streamConn struct {
	stream     *http3.Stream
	localAddr  net.Addr
	remoteAddr net.Addr

	// held for the length of a write, so that the close finishes the stream only
	// after the write it interrupted has returned
	writeLock sync.Mutex
	// a write failed, and may have sent a part of its frame (writeLock)
	writeCut bool
	// the stream was ended or reset (writeLock)
	finished bool

	stateLock     sync.Mutex
	closed        bool
	writeDeadline time.Time
}

func newStreamConn(stream *http3.Stream, localAddr net.Addr, remoteAddr net.Addr) *streamConn {
	return &streamConn{
		stream:     stream,
		localAddr:  localAddr,
		remoteAddr: remoteAddr,
	}
}

func (self *streamConn) isClosed() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.closed
}

func (self *streamConn) Read(b []byte) (int, error) {
	if self.isClosed() {
		return 0, net.ErrClosed
	}
	n, err := self.stream.Read(b)
	if err != nil && self.isClosed() {
		// the close cancels a read, which must not be taken for the client's
		// doing
		err = net.ErrClosed
	}
	return n, err
}

func (self *streamConn) Write(b []byte) (int, error) {
	self.writeLock.Lock()
	defer self.writeLock.Unlock()
	if self.isClosed() {
		return 0, net.ErrClosed
	}
	n, err := self.stream.Write(b)
	if err != nil {
		self.writeCut = true
		if self.isClosed() {
			err = net.ErrClosed
		}
	}
	return n, err
}

// Close ends the read in progress, and the write in progress after
// extenderStreamCloseWriteTimeout at most, and returns once the stream is
// finished.
func (self *streamConn) Close() error {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return
		}
		// under the lock, so no deadline set later undoes the interruption
		self.closed = true
		// nothing reads what the client still sends, as after any request
		self.stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
		writeDeadline := time.Now().Add(extenderStreamCloseWriteTimeout)
		if self.writeDeadline.IsZero() || writeDeadline.Before(self.writeDeadline) {
			self.stream.SetWriteDeadline(writeDeadline)
		}
	}()

	self.writeLock.Lock()
	defer self.writeLock.Unlock()
	if self.finished {
		return nil
	}
	self.finished = true
	if self.writeCut {
		self.stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		return nil
	}
	return self.stream.Close()
}

func (self *streamConn) LocalAddr() net.Addr {
	return self.localAddr
}

func (self *streamConn) RemoteAddr() net.Addr {
	return self.remoteAddr
}

func (self *streamConn) SetDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	self.writeDeadline = t
	return self.stream.SetDeadline(t)
}

func (self *streamConn) SetReadDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	return self.stream.SetReadDeadline(t)
}

func (self *streamConn) SetWriteDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	self.writeDeadline = t
	return self.stream.SetWriteDeadline(t)
}

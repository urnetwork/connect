// A site's connection may end or fail during an upload. The app learns whether
// the response it has is whole: a part of a response ends with a reset, and a
// whole one arrives to its end. Every event runs in virtual time over an
// in-memory upstream.
package connect

import (
	"io"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func tcpWriteError(err syscall.Errno) error {
	return &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", err)}
}

// The flow's end of an upstream whose connection fails during a write. The
// write takes the connection's error, after the socket has taken takenByteCount
// of it, and is back with it only once the reader has had its EOF and has
// nothing more to do. So is every later write, which fails too. Only the flow's
// one writer writes, and its one reader reads.
type writeTakesErrorConn struct {
	*halfClosePipeConn
	takenByteCount int
	writeErr       syscall.Errno
	fails          atomic.Bool
	failed         bool
	eofRead        chan struct{}
}

func (self *writeTakesErrorConn) Read(b []byte) (int, error) {
	n, err := self.halfClosePipeConn.Read(b)
	if err == io.EOF {
		close(self.eofRead)
	}
	return n, err
}

func (self *writeTakesErrorConn) Write(b []byte) (int, error) {
	if !self.fails.Load() {
		return self.halfClosePipeConn.Write(b)
	}
	<-self.eofRead
	// passes only when every other goroutine waits
	time.Sleep(time.Millisecond)
	if self.failed {
		return 0, tcpWriteError(syscall.EPIPE)
	}
	self.failed = true
	return self.takenByteCount, tcpWriteError(self.writeErr)
}

// The flow's end of an upstream that closes once it has sent its response. The
// write that is under way fails first. The rest of the response and its end
// come to the reader only once the writer has nothing more to do, and are gone
// if the flow has closed the socket. Only the flow's one reader reads.
type writeFailsAfterEndConn struct {
	*halfClosePipeConn
	rest  string
	fails atomic.Bool
	ended chan struct{}
}

func (self *writeFailsAfterEndConn) Read(b []byte) (int, error) {
	if n, err := self.halfClosePipeConn.Read(b); err != io.EOF {
		return n, err
	}
	select {
	case <-self.ended:
	default:
		close(self.ended)
	}
	// passes only when every other goroutine waits
	time.Sleep(time.Millisecond)
	select {
	case <-self.closed:
		return 0, net.ErrClosed
	default:
	}
	if self.rest == "" {
		return 0, io.EOF
	}
	n := copy(b, self.rest)
	self.rest = self.rest[n:]
	return n, nil
}

func (self *writeFailsAfterEndConn) Write(b []byte) (int, error) {
	if !self.fails.Load() {
		return self.halfClosePipeConn.Write(b)
	}
	<-self.ended
	return 0, tcpWriteError(syscall.EPIPE)
}

// Opens a flow over the socket that wrap returns. The upstream has read a
// request and has sent response, which the source has acknowledged. Returns the
// source's next sequence number and the upstream's.
func newTcpResponseFixture(t *testing.T, response string, wrap func(*halfClosePipeConn) net.Conn) (*tcpHalfCloseFixture, uint32, uint32) {
	t.Helper()
	f := newTcpHalfCloseFixtureWithOptions(t, tcpProviderRetirementOptions{
		socketPair:  newHalfClosePipe,
		socketCount: 1,
		wrapSocket:  func(socket net.Conn) net.Conn { return wrap(socket.(*halfClosePipeConn)) },
	})
	const request = "request"
	f.request(request)
	if n, err := f.upstream.Write([]byte(response)); n != len(response) || err != nil {
		t.Fatalf("upstream response write = (%d, %v)", n, err)
	}
	synctest.Wait()
	if controls := f.base.takeControls(); len(controls) != 1 || controls[0].payloadByteCount != len(response) {
		t.Fatalf("the response reached the source as %+v", controls)
	}
	sourceSeq := tcpHalfCloseSyn + 1 + uint32(len(request))
	f.send(tcpFlagAck, sourceSeq, nil)
	synctest.Wait()
	return f, sourceSeq, tcpHalfCloseSyn + 1 + uint32(len(response))
}

// The source has every byte before finSeq, the upstream's FIN there and no
// reset, now, and acknowledges it.
func (self *tcpHalfCloseFixture) requireFin(when string, sourceSeq uint32, finSeq uint32) {
	self.base.t.Helper()
	synctest.Wait()
	controls := self.base.takeControls()
	tcpHalfCloseRequireNoReset(self.base.t, controls)
	finCount := 0
	for _, packet := range controls {
		if packet.fin {
			finCount += 1
			if packet.sequenceNumber != finSeq {
				self.base.t.Fatalf("%s: the source got %+v, want a FIN at %d", when, controls, finSeq)
			}
		}
	}
	if finCount != 1 {
		self.base.t.Fatalf("%s: the source got %+v, want one FIN", when, controls)
	}
	self.send(tcpFlagAck, sourceSeq, nil)
	synctest.Wait()
}

// The app sends while a site answers, and the connection fails. The write that
// is under way takes the connection's error, and the reader finds only the end
// of the stream. The source has a part of the response: it gets a reset, never
// a FIN, and the flow is gone.
func TestProviderTcpSourceLearnsOfAnUpstreamLostDuringAWrite(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, c := range []struct {
		name           string
		takenByteCount int
		writeErr       syscall.Errno
	}{
		{name: "the site resets", writeErr: syscall.ECONNRESET},
		{name: "the system gives up", writeErr: syscall.ETIMEDOUT},
		{name: "the system gives up in the middle of a write", takenByteCount: 1, writeErr: syscall.ETIMEDOUT},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var conn *writeTakesErrorConn
				f, sourceSeq, upstreamSeq := newTcpResponseFixture(t, "part of the response", func(socket *halfClosePipeConn) net.Conn {
					conn = &writeTakesErrorConn{
						halfClosePipeConn: socket,
						takenByteCount:    c.takenByteCount,
						writeErr:          c.writeErr,
						eofRead:           make(chan struct{}),
					}
					return conn
				})
				conn.fails.Store(true)
				f.send(tcpFlagAck, sourceSeq, []byte("more"))
				synctest.Wait()
				f.upstream.(*halfClosePipeConn).CloseWrite()
				time.Sleep(time.Second)
				synctest.Wait()
				f.requireReset(c.name, f.base.takeControls(), upstreamSeq)
				f.requireRetired(c.name)
			})
		})
	}
}

// The app sends while a site answers, and the site closes right after its
// response. The source gets the rest of the response and its FIN, never a
// reset, and the flow is gone.
func TestProviderTcpSourceGetsTheWholeResponseOfASiteThatClosesDuringAWrite(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, c := range []struct {
		name string
		rest string
	}{
		{name: "the end is unread"},
		{name: "a part and the end are unread", rest: ", and the rest of it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var conn *writeFailsAfterEndConn
				f, sourceSeq, upstreamSeq := newTcpResponseFixture(t, "part of the response", func(socket *halfClosePipeConn) net.Conn {
					conn = &writeFailsAfterEndConn{halfClosePipeConn: socket, rest: c.rest, ended: make(chan struct{})}
					return conn
				})
				conn.fails.Store(true)
				const upload = "more"
				f.send(tcpFlagAck, sourceSeq, []byte(upload))
				synctest.Wait()
				f.upstream.(*halfClosePipeConn).CloseWrite()
				time.Sleep(time.Second)
				f.requireFin(c.name, sourceSeq+uint32(len(upload)), upstreamSeq+uint32(len(c.rest)))
				f.requireRetired(c.name)
				tcpHalfCloseRequireNoReset(t, f.base.takeControls())
			})
		})
	}
}

// A site ends its response, by closing only its own direction, while it still
// takes the upload slowly. The end reaches the source a moment later, although
// a write waits, and the site gets the whole upload.
func TestProviderTcpUpstreamFinDuringAWriteReachesTheSource(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, takenByteCount := range []int{0, 4} {
		synctest.Test(t, func(t *testing.T) {
			f, sourceSeq, upstreamSeq := newTcpResponseFixture(t, "response", func(socket *halfClosePipeConn) net.Conn { return socket })
			const upload = "rest of the upload"
			f.send(tcpFlagAck, sourceSeq, []byte(upload))
			sourceSeq += uint32(len(upload))
			got := make([]byte, len(upload))
			if _, err := io.ReadFull(f.upstream, got[:takenByteCount]); err != nil {
				t.Fatalf("upstream upload read = %v", err)
			}
			f.upstream.(*halfClosePipeConn).CloseWrite()
			time.Sleep(tcpWriteErrorTimeout)
			f.requireFin("while a write waits", sourceSeq, upstreamSeq)

			time.Sleep(time.Second)
			if _, err := io.ReadFull(f.upstream, got[takenByteCount:]); err != nil || string(got) != upload {
				t.Fatalf("the upstream got %q of the upload, %v, want %q", got, err, upload)
			}
			f.send(tcpFlagFin|tcpFlagAck, sourceSeq, nil)
			f.requireUpstreamEof()
			f.requireRetired("after both directions closed")
			tcpHalfCloseRequireNoReset(t, f.base.takeControls())
		})
	}
}

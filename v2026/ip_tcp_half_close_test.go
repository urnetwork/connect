// A source's FIN closes its direction of a flow and nothing more (RFC 9293
// 3.6). These run the provider egress path through the real NAT and provider
// constructors, over in-memory upstreams that half-close as a TCP socket does,
// under synctest, so no result depends on timing or a network. One runs a
// host's own socket to a site on loopback.
package connect

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One end of an in-memory duplex made of two net.Pipe pairs, each used in one
// direction, so an end can close its writing direction alone, as CloseWrite
// does on a TCP socket: the other end reads EOF and can still write. Deadlines
// are accepted and never fire; these tests do not wait on a socket timeout.
type halfClosePipeConn struct {
	read        net.Conn
	write       net.Conn
	writeClosed chan struct{}
	closed      chan struct{}
	writeOnce   sync.Once
	closeOnce   sync.Once
}

// Returns the two ends of one duplex, the flow's end first.
func newHalfClosePipe() (net.Conn, net.Conn) {
	firstWrite, secondRead := net.Pipe()
	secondWrite, firstRead := net.Pipe()
	first := &halfClosePipeConn{read: firstRead, write: firstWrite, writeClosed: make(chan struct{}), closed: make(chan struct{})}
	second := &halfClosePipeConn{read: secondRead, write: secondWrite, writeClosed: make(chan struct{}), closed: make(chan struct{})}
	return first, second
}

func (self *halfClosePipeConn) Read(b []byte) (int, error)  { return self.read.Read(b) }
func (self *halfClosePipeConn) Write(b []byte) (int, error) { return self.write.Write(b) }

func (self *halfClosePipeConn) CloseWrite() error {
	self.writeOnce.Do(func() { close(self.writeClosed) })
	return self.write.Close()
}

func (self *halfClosePipeConn) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	self.write.Close()
	return self.read.Close()
}

func (self *halfClosePipeConn) LocalAddr() net.Addr                { return self.read.LocalAddr() }
func (self *halfClosePipeConn) RemoteAddr() net.Addr               { return self.read.RemoteAddr() }
func (self *halfClosePipeConn) SetDeadline(_ time.Time) error      { return nil }
func (self *halfClosePipeConn) SetReadDeadline(_ time.Time) error  { return nil }
func (self *halfClosePipeConn) SetWriteDeadline(_ time.Time) error { return nil }

// The flow's end of an upstream that has reset its connection, which the reader
// has yet to find: the socket refuses the half-close, or a write, and reads
// nothing until the flow closes it, as a flow that is still handing on earlier
// bytes reads nothing. What a read then returns is the socket's own choice:
// an error, as a host's socket does, or EOF, as a gVisor endpoint does.
type resetPipeConn struct {
	*halfClosePipeConn
	refuseWrite bool
	closedErr   error
}

func (self *resetPipeConn) Read(_ []byte) (int, error) {
	<-self.closed
	return 0, self.closedErr
}

func (self *resetPipeConn) Write(b []byte) (int, error) {
	if self.refuseWrite {
		return 0, &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.ECONNRESET)}
	}
	return self.halfClosePipeConn.Write(b)
}

func (self *resetPipeConn) CloseWrite() error {
	return &net.OpError{Op: "close", Net: "tcp", Err: os.NewSyscallError("shutdown", syscall.ENOTCONN)}
}

// The half-closable in-memory socket with a read deadline that fires. As a
// host's socket does, and net.Pipe does not, it takes a deadline after its peer
// has closed, until it is closed itself.
type readDeadlinePipeConn struct {
	*halfClosePipeConn
}

func (self *readDeadlinePipeConn) SetReadDeadline(t time.Time) error {
	select {
	case <-self.closed:
		return net.ErrClosed
	default:
	}
	if err := self.read.SetReadDeadline(t); err != io.ErrClosedPipe {
		return err
	}
	return nil
}

// The flow's end of an upstream that vanishes when the test closes it. The
// system gives up on such a connection: the read that waits fails with its
// timeout, and every later one returns EOF, as a host's socket does. Only the
// flow's one reader reads.
type lostPipeConn struct {
	readDeadlinePipeConn
	lost bool
}

func newLostPipe() (net.Conn, net.Conn) {
	socket, upstream := newHalfClosePipe()
	return &lostPipeConn{readDeadlinePipeConn: readDeadlinePipeConn{halfClosePipeConn: socket.(*halfClosePipeConn)}}, upstream
}

func (self *lostPipeConn) Read(b []byte) (int, error) {
	n, err := self.read.Read(b)
	if err == io.EOF && !self.lost {
		self.lost = true
		return n, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}
	}
	return n, err
}

// The flow's first SYN. Not the retirement fixture's 1000, whose generation
// carries that fixture's own acknowledgement hooks.
const tcpHalfCloseSyn = uint32(5000)

type tcpHalfCloseFixture struct {
	base     *tcpProviderRetirementFixture
	flow     *TcpSequence
	upstream net.Conn
	// the flow's end of the upstream socket, when it can half-close
	socket *halfClosePipeConn
}

// Opens one flow through the provider egress path. A half-closable upstream is
// the in-memory duplex above; otherwise it is a net.Pipe, which has no
// CloseWrite. The acknowledgement worker coalesces for ackCompressTimeout.
func newTcpHalfCloseFixture(t *testing.T, halfClosable bool, ackCompressTimeout time.Duration) *tcpHalfCloseFixture {
	t.Helper()
	socketPair := net.Pipe
	if halfClosable {
		socketPair = newHalfClosePipe
	}
	return newTcpHalfCloseFixtureWithSocketPair(t, socketPair, ackCompressTimeout)
}

// As newTcpHalfCloseFixture, over the socket pairs of the test's own upstream,
// the flow's end first.
func newTcpHalfCloseFixtureWithSocketPair(t *testing.T, socketPair func() (net.Conn, net.Conn), ackCompressTimeout time.Duration) *tcpHalfCloseFixture {
	t.Helper()
	return newTcpHalfCloseFixtureWithOptions(t, tcpProviderRetirementOptions{
		socketPair: socketPair,
		configureNat: func(settings *LocalUserNatSettings) {
			settings.TcpBufferSettings.AckCompressTimeout = ackCompressTimeout
		},
	})
}

// As newTcpHalfCloseFixture, over the test's own options.
func newTcpHalfCloseFixtureWithOptions(t *testing.T, options tcpProviderRetirementOptions) *tcpHalfCloseFixture {
	t.Helper()
	fixture := &tcpHalfCloseFixture{base: newTcpProviderRetirementFixtureWithOptions(t, options)}
	fixture.base.send(tcpFlagSyn, tcpHalfCloseSyn, 0, nil)
	fixture.flow = fixture.base.nextSequence(tcpHalfCloseSyn)
	fixture.upstream = fixture.base.upstreams[0]
	switch socket := fixture.base.sequenceSockets[0].(type) {
	case *halfClosePipeConn:
		fixture.socket = socket
	case *resetPipeConn:
		fixture.socket = socket.halfClosePipeConn
	case *readDeadlinePipeConn:
		fixture.socket = socket.halfClosePipeConn
	case *lostPipeConn:
		fixture.socket = socket.halfClosePipeConn
	}
	controls := fixture.base.takeControls()
	if len(controls) != 1 || !controls[0].syn || !controls[0].ack || controls[0].ackNumber != tcpHalfCloseSyn+1 {
		t.Fatalf("handshake=%+v", controls)
	}
	return fixture
}

// Sends one segment acknowledging everything the flow has returned so far.
func (self *tcpHalfCloseFixture) send(flags byte, sequenceNumber uint32, payload []byte) {
	self.base.t.Helper()
	self.flow.mutex.Lock()
	ackNumber := self.flow.receiveSeq
	self.flow.mutex.Unlock()
	self.base.send(flags, sequenceNumber, ackNumber, payload)
}

// The upstream reads the request the source uploaded.
func (self *tcpHalfCloseFixture) request(payload string) {
	self.base.t.Helper()
	self.base.upload(self.flow, self.upstream, tcpHalfCloseSyn+1, payload)
	controls := self.base.takeControls()
	if len(controls) != 1 || !tcpHalfClosePureAck(controls[0], tcpHalfCloseSyn+1+uint32(len(payload))) {
		self.base.t.Fatalf("request acknowledgement=%+v", controls)
	}
}

// Reads the upstream until the flow half-closes it, which must happen now.
func (self *tcpHalfCloseFixture) requireUpstreamEof() {
	self.base.t.Helper()
	read := make(chan error, 1)
	go func() {
		n, err := self.upstream.Read(make([]byte, 1))
		if n != 0 {
			err = io.ErrUnexpectedEOF
		}
		read <- err
	}()
	synctest.Wait()
	select {
	case err := <-read:
		if err != io.EOF {
			self.base.t.Fatalf("upstream read after the source's FIN = %v, want EOF", err)
		}
	default:
		self.base.t.Fatal("the upstream has no EOF after the source's FIN")
	}
}

// The flow is live, and its end of the upstream socket is half-closed, not
// closed.
func (self *tcpHalfCloseFixture) requireHalfClosed(when string) {
	self.base.t.Helper()
	if self.flow.ctx.Err() != nil {
		self.base.t.Fatalf("%s: the flow ended", when)
	}
	select {
	case <-self.socket.closed:
		self.base.t.Fatalf("%s: the flow closed the upstream socket", when)
	default:
	}
}

// The flow has retired and closed its end of the upstream socket.
func (self *tcpHalfCloseFixture) requireRetired(when string) {
	self.base.t.Helper()
	synctest.Wait()
	select {
	case <-self.flow.retirementDone:
	default:
		self.base.t.Fatalf("%s: the flow has not retired", when)
	}
	if self.socket != nil {
		select {
		case <-self.socket.closed:
		default:
			self.base.t.Fatalf("%s: the flow retired with its upstream socket open", when)
		}
	}
}

func tcpHalfClosePureAck(packet tcpProviderRetirementPacket, ackNumber uint32) bool {
	return !packet.syn && packet.ack && !packet.fin && !packet.rst && packet.payloadByteCount == 0 &&
		packet.ackNumber == ackNumber
}

func tcpHalfCloseRequireNoReset(t *testing.T, controls []tcpProviderRetirementPacket) {
	t.Helper()
	for _, packet := range controls {
		if packet.rst {
			t.Fatalf("the flow sent a reset: %+v", controls)
		}
	}
}

// A source that half-closes after its request gets its FIN acknowledged, the
// upstream reads EOF while its socket stays open, and the response that
// follows reaches the source, then the upstream's FIN. The flow retires once
// the source acknowledges that FIN, with no reset.
func TestProviderTcpSourceHalfCloseDeliversTheResponse(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixture(t, true, 0)
		const request = "request"
		const response = "response"
		f.request(request)
		finSeq := tcpHalfCloseSyn + 1 + uint32(len(request))

		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		synctest.Wait()
		controls := f.base.takeControls()
		if len(controls) != 1 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("the source's FIN got %+v, want one acknowledgement of it", controls)
		}
		f.requireHalfClosed("after the source's FIN")
		select {
		case <-f.socket.writeClosed:
		default:
			t.Fatal("the flow did not half-close the upstream after the source's FIN")
		}
		f.requireUpstreamEof()

		// the upstream answers after the source's EOF, as a server that reads
		// its request to the end does
		if n, err := f.upstream.Write([]byte(response)); n != len(response) || err != nil {
			t.Fatalf("upstream response write = (%d, %v)", n, err)
		}
		synctest.Wait()
		controls = f.base.takeControls()
		if len(controls) != 1 || controls[0].fin || controls[0].rst || controls[0].payloadByteCount != len(response) ||
			controls[0].ackNumber != finSeq+1 {
			t.Fatalf("the response reached the source as %+v", controls)
		}
		f.requireHalfClosed("after the response")

		f.upstream.(*halfClosePipeConn).CloseWrite()
		synctest.Wait()
		controls = f.base.takeControls()
		if len(controls) != 1 || !controls[0].fin || !controls[0].ack || controls[0].rst || controls[0].payloadByteCount != 0 {
			t.Fatalf("the upstream's EOF reached the source as %+v, want its FIN", controls)
		}
		f.requireHalfClosed("before the source acknowledges the upstream's FIN")

		f.send(tcpFlagAck, finSeq+1, nil)
		f.requireRetired("after the source acknowledged the upstream's FIN")
		controls = f.base.takeControls()
		tcpHalfCloseRequireNoReset(t, controls)
		if len(controls) != 0 {
			t.Fatalf("the close sent more: %+v", controls)
		}
	})
}

// An upstream that closes first sends its response and FIN; the flow then
// waits for the source's FIN, which it acknowledges before it retires, so the
// source closes without a reset.
func TestProviderTcpUpstreamCloseWaitsForTheSourceFin(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixture(t, true, 0)
		const request = "request"
		const response = "response"
		f.request(request)
		finSeq := tcpHalfCloseSyn + 1 + uint32(len(request))

		if n, err := f.upstream.Write([]byte(response)); n != len(response) || err != nil {
			t.Fatalf("upstream response write = (%d, %v)", n, err)
		}
		f.upstream.(*halfClosePipeConn).CloseWrite()
		synctest.Wait()
		controls := f.base.takeControls()
		if len(controls) != 2 || controls[0].payloadByteCount != len(response) || controls[0].fin ||
			!controls[1].fin || controls[1].payloadByteCount != 0 {
			t.Fatalf("the response and the upstream's FIN reached the source as %+v", controls)
		}
		tcpHalfCloseRequireNoReset(t, controls)

		// the source has all of it; its own direction is still open
		f.send(tcpFlagAck, finSeq, nil)
		synctest.Wait()
		f.requireHalfClosed("after the source acknowledged the upstream's FIN")
		if controls := f.base.takeControls(); len(controls) != 0 {
			t.Fatalf("an acknowledgement drew %+v", controls)
		}

		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		f.requireRetired("after the source's FIN")
		controls = f.base.takeControls()
		if len(controls) != 1 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("the source's last FIN got %+v, want one acknowledgement of it", controls)
		}
		f.requireUpstreamEof()
	})
}

// Once the source's FIN is in, a later segment's text is ignored and answered
// with an acknowledgement of what was accepted, and a retransmitted FIN is
// acknowledged again. Neither reaches the upstream nor ends the flow.
func TestProviderTcpSegmentsAfterTheSourceFinAreIgnored(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixture(t, true, 0)
		finSeq := tcpHalfCloseSyn + 1

		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		synctest.Wait()
		if controls := f.base.takeControls(); len(controls) != 1 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("the source's FIN got %+v", controls)
		}
		f.requireUpstreamEof()

		f.send(tcpFlagAck|tcpFlagPsh, finSeq+1, []byte("past the FIN"))
		synctest.Wait()
		if controls := f.base.takeControls(); len(controls) != 1 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("text past the FIN got %+v, want an acknowledgement of the FIN", controls)
		}
		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		synctest.Wait()
		if controls := f.base.takeControls(); len(controls) != 1 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("a retransmitted FIN got %+v, want an acknowledgement of it", controls)
		}
		f.requireHalfClosed("after segments past the source's FIN")

		f.upstream.(*halfClosePipeConn).CloseWrite()
		synctest.Wait()
		if controls := f.base.takeControls(); len(controls) != 1 || !controls[0].fin || controls[0].payloadByteCount != 0 {
			t.Fatalf("the upstream's EOF reached the source as %+v", controls)
		}
		f.send(tcpFlagAck, finSeq+1, nil)
		f.requireRetired("after the close")
		tcpHalfCloseRequireNoReset(t, f.base.takeControls())
	})
}

// A reset from the source still ends a half-closed flow at once.
func TestProviderTcpResetEndsAHalfClosedFlow(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixture(t, true, 0)
		finSeq := tcpHalfCloseSyn + 1
		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		synctest.Wait()
		f.base.takeControls()
		f.requireHalfClosed("after the source's FIN")

		f.send(tcpFlagRst|tcpFlagAck, finSeq+1, nil)
		f.requireRetired("after the source's reset")
		tcpHalfCloseRequireNoReset(t, f.base.takeControls())
	})
}

// An upstream that cannot half-close sends its response and closes, and both
// reach the source's side.
func (self *tcpHalfCloseFixture) respondAndClose(response string) {
	self.base.t.Helper()
	if n, err := self.upstream.Write([]byte(response)); n != len(response) || err != nil {
		self.base.t.Fatalf("upstream response write = (%d, %v)", n, err)
	}
	self.upstream.Close()
	synctest.Wait()
	controls := self.base.takeControls()
	if len(controls) != 2 || controls[0].payloadByteCount != len(response) || controls[0].fin ||
		!controls[1].fin || controls[1].payloadByteCount != 0 {
		self.base.t.Fatalf("the response and the upstream's FIN reached the source as %+v", controls)
	}
	tcpHalfCloseRequireNoReset(self.base.t, controls)
}

// The flow told the source that it ended: one reset that carries the next
// sequence number the source expects, so its stack takes it at once, and no
// FIN. An acknowledgement of the source's own bytes may come before or after.
func (self *tcpHalfCloseFixture) requireReset(when string, controls []tcpProviderRetirementPacket, sequenceNumber uint32) {
	self.base.t.Helper()
	resetCount := 0
	for _, packet := range controls {
		if packet.rst {
			resetCount += 1
		}
		if packet.fin || packet.payloadByteCount != 0 || packet.sequenceNumber != sequenceNumber {
			self.base.t.Fatalf("%s: the source got %+v, want acknowledgements and a reset at %d", when, controls, sequenceNumber)
		}
	}
	if resetCount != 1 {
		self.base.t.Fatalf("%s: the flow ended and the source got %+v, want one reset", when, controls)
	}
}

// An upstream that cannot half-close is closed after the source's FIN. The FIN
// is acknowledged first, and the source then gets a reset, for what the
// upstream might still have sent is lost: without it a source that waits for
// the rest of the response waits until its own timeout. The acknowledgement
// worker is coalescing when the FIN arrives, so only the send loop's own
// acknowledgement can reach the source before the flow ends.
func TestProviderTcpSourceFinIsAcknowledgedBeforeAFullClose(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixture(t, false, time.Minute)
		const request = "request"
		f.request(request)
		finSeq := tcpHalfCloseSyn + 1 + uint32(len(request))

		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		f.requireRetired("after the source's FIN on an upstream that cannot half-close")
		controls := f.base.takeControls()
		if len(controls) != 2 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("the source's FIN got %+v, want one acknowledgement of it, then a reset", controls)
		}
		f.requireReset("after the source's FIN", controls, tcpHalfCloseSyn+1)
		f.requireUpstreamEof()
	})
}

// The reset does not wait for the source's window: a source that has read
// nothing of the response, its window full, and then closes gets it at once,
// behind the bytes that filled the window.
func TestProviderTcpSourceWithAFullWindowLearnsOfAFullClose(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixture(t, false, 0)
		// the window that each of the fixture's segments advertises
		const windowByteCount = 4096
		finSeq := tcpHalfCloseSyn + 1
		takeAll := func() (controls []tcpProviderRetirementPacket, payloadByteCount int) {
			for {
				synctest.Wait()
				taken := f.base.takeControls()
				if len(taken) == 0 {
					return
				}
				controls = append(controls, taken...)
				for _, packet := range taken {
					payloadByteCount += packet.payloadByteCount
				}
			}
		}

		// the handshake's last segment
		f.send(tcpFlagAck, finSeq, nil)
		if n, err := f.upstream.Write(make([]byte, windowByteCount+1)); n != windowByteCount+1 || err != nil {
			t.Fatalf("upstream response write = (%d, %v)", n, err)
		}
		if controls, payloadByteCount := takeAll(); payloadByteCount != windowByteCount {
			t.Fatalf("the source got %d bytes, want its window's %d: %+v", payloadByteCount, windowByteCount, controls)
		}

		f.base.send(tcpFlagFin|tcpFlagAck, finSeq, tcpHalfCloseSyn+1, nil)
		controls, _ := takeAll()
		f.requireRetired("after the FIN of a source with a full window")
		if len(controls) != 2 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("the source's FIN got %+v, want one acknowledgement of it, then a reset", controls)
		}
		f.requireReset("after the source's FIN", controls, tcpHalfCloseSyn+1+windowByteCount)
	})
}

// An upstream that cannot half-close and has closed first, the source having all
// of its response and its FIN, ends the flow in order after the source's FIN:
// no reset.
func TestProviderTcpFullCloseAfterTheUpstreamFinSendsNoReset(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixture(t, false, 0)
		const request = "request"
		f.request(request)
		finSeq := tcpHalfCloseSyn + 1 + uint32(len(request))
		f.respondAndClose("response")

		f.send(tcpFlagAck, finSeq, nil)
		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		f.requireRetired("after both FINs")
		controls := f.base.takeControls()
		if len(controls) != 1 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("the source's FIN got %+v, want one acknowledgement of it", controls)
		}
	})
}

// An upstream that cannot half-close and has closed first has sent its whole
// response. A source that has yet to receive it, and closes or uploads more,
// which no upstream takes, still gets the response and the FIN again, as it
// does on an upstream that half-closes, and no reset. The flow ends once the
// source has acknowledged them.
func TestProviderTcpResponseOutlivesTheUpstreamThatSentIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, c := range []struct {
		flags   byte
		payload string
	}{
		{flags: tcpFlagFin | tcpFlagAck},
		{flags: tcpFlagAck, payload: "more"},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newTcpHalfCloseFixture(t, false, 0)
			const request = "request"
			const response = "response"
			f.request(request)
			sourceSeq := tcpHalfCloseSyn + 1 + uint32(len(request))
			returnSeq := tcpHalfCloseSyn + 1
			returnFinSeq := returnSeq + uint32(len(response))
			f.respondAndClose(response)

			// the response and the FIN were lost on their way to the source
			f.base.send(c.flags, sourceSeq, returnSeq, []byte(c.payload))
			synctest.Wait()
			if f.flow.ctx.Err() != nil {
				t.Fatalf("%+v: the flow ended before the source had the response", c)
			}
			sourceSeq += uint32(len(c.payload))
			if c.flags&tcpFlagFin != 0 {
				sourceSeq += 1
			}
			controls := f.base.takeControls()
			if len(controls) != 1 || !tcpHalfClosePureAck(controls[0], sourceSeq) {
				t.Fatalf("%+v got %+v, want one acknowledgement of it", c, controls)
			}

			time.Sleep(f.flow.tcpBufferSettings.ReturnResendTimeout)
			synctest.Wait()
			controls = f.base.takeControls()
			if len(controls) != 1 || controls[0].rst || controls[0].fin ||
				controls[0].sequenceNumber != returnSeq || controls[0].payloadByteCount != len(response) {
				t.Fatalf("%+v: the resend is %+v, want the response", c, controls)
			}
			f.base.send(tcpFlagAck, sourceSeq, returnFinSeq, nil)
			synctest.Wait()
			controls = f.base.takeControls()
			if len(controls) != 1 || !controls[0].fin || controls[0].rst || controls[0].sequenceNumber != returnFinSeq {
				t.Fatalf("%+v: after the response the source got %+v, want the FIN again", c, controls)
			}
			f.base.send(tcpFlagAck, sourceSeq, returnFinSeq+1, nil)
			f.requireRetired("after the source acknowledged the upstream's FIN")
			if controls := f.base.takeControls(); len(controls) != 0 {
				t.Fatalf("%+v: the close sent more: %+v", c, controls)
			}
		})
	}
}

// A site that resets its connection as the source closes leaves an upstream
// that refuses the half-close. The source gets its FIN acknowledged and then
// the reset, also when the closed socket reads EOF: that EOF is not the site's
// FIN.
func TestProviderTcpSourceLearnsOfAResetAtItsFin(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, closedErr := range []error{net.ErrClosed, io.EOF} {
		synctest.Test(t, func(t *testing.T) {
			f := newTcpHalfCloseFixtureWithSocketPair(t, func() (net.Conn, net.Conn) {
				socket, upstream := newHalfClosePipe()
				return &resetPipeConn{halfClosePipeConn: socket.(*halfClosePipeConn), closedErr: closedErr}, upstream
			}, 0)
			const request = "request"
			f.request(request)
			finSeq := tcpHalfCloseSyn + 1 + uint32(len(request))

			f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
			f.requireRetired("after the source's FIN on a reset upstream")
			controls := f.base.takeControls()
			if len(controls) != 2 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
				t.Fatalf("the source's FIN got %+v, want one acknowledgement of it, then a reset", controls)
			}
			f.requireReset("after the source's FIN", controls, tcpHalfCloseSyn+1)
		})
	}
}

// A site that takes no more of an upload ends the flow, and the source gets a
// reset for it although it has nothing more to send, its bytes being
// acknowledged already.
func TestProviderTcpSourceLearnsOfAFailedUpload(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, closedErr := range []error{net.ErrClosed, io.EOF} {
		synctest.Test(t, func(t *testing.T) {
			f := newTcpHalfCloseFixtureWithSocketPair(t, func() (net.Conn, net.Conn) {
				socket, upstream := newHalfClosePipe()
				return &resetPipeConn{halfClosePipeConn: socket.(*halfClosePipeConn), refuseWrite: true, closedErr: closedErr}, upstream
			}, 0)
			const upload = "upload"

			f.send(tcpFlagAck, tcpHalfCloseSyn+1, []byte(upload))
			f.requireRetired("after the upstream refused the upload")
			f.requireReset("after the upstream refused the upload", f.base.takeControls(), tcpHalfCloseSyn+1)
		})
	}
}

// A direct connection half-closes: a site on loopback that reads its request to
// the end before it answers is heard in full, its FIN included, and the source
// gets no reset. The upstream is the socket that the nat itself dials.
func TestTcpDirectUpstreamAnswersAfterTheSourceFin(t *testing.T) {
	const request = "request"
	const response = "response"
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// ends the waits of a failing run only
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	site := make(chan error, 1)
	go func() {
		site <- func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			defer conn.Close()
			got, err := io.ReadAll(conn)
			if err != nil || string(got) != request {
				return fmt.Errorf("the site read %q, %v", got, err)
			}
			_, err = conn.Write([]byte(response))
			return err
		}()
	}()

	type returnPacket struct {
		path    IpPath
		payload string
	}
	packets := make(chan returnPacket, 256)
	created := make(chan *TcpSequence, 1)
	settings := DefaultLocalUserNatSettings()
	settings.Log = NewNoopLogger()
	settings.TcpBufferSettings.Log = NewNoopLogger()
	settings.TcpBufferSettings.beforeSequenceRunWithStateForTest = func(sequence *TcpSequence) { created <- sequence }
	nat := NewLocalUserNat(ctx, "direct upstream", settings)
	defer func() {
		cancel()
		if err := nat.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	nat.AddReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		var path IpPath
		payload, err := parseIpPathWithPayloadBorrowed(packet, &path)
		if err != nil {
			t.Errorf("a packet to the source: %v", err)
			return
		}
		packets <- returnPacket{path: IpPath{Syn: path.Syn, Ack: path.Ack, Fin: path.Fin, Rst: path.Rst,
			SequenceNumber: path.SequenceNumber, AckSequenceNumber: path.AckSequenceNumber}, payload: string(payload)}
	})

	source := SourceId(NewId())
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(192, 0, 2, 3).To4(), SourcePort: 40001,
		DestinationIp: net.IPv4(127, 0, 0, 1).To4(), DestinationPort: listener.Addr().(*net.TCPAddr).Port}
	send := func(flags byte, sequenceNumber uint32, ackNumber uint32, payload string) {
		t.Helper()
		packet := MessagePoolCopy(ipOosTcpPacketSequence(path, flags, sequenceNumber, []byte(payload)))
		tcp := packet[Ipv4HeaderSizeWithoutExtensions:]
		binary.BigEndian.PutUint32(tcp[8:12], ackNumber)
		binary.BigEndian.PutUint16(tcp[16:18], 0)
		binary.BigEndian.PutUint16(tcp[16:18], ipPathTransportChecksum(path, ipProtocolNumberTcp, tcp))
		if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, -1) {
			MessagePoolReturn(packet)
			t.Fatal("the nat refused a packet of the source")
		}
	}
	next := func() returnPacket {
		t.Helper()
		select {
		case packet := <-packets:
			if packet.path.Rst {
				t.Fatal("the source got a reset")
			}
			return packet
		case <-ctx.Done():
			t.Fatal("the source heard nothing more")
			return returnPacket{}
		}
	}

	send(tcpFlagSyn, tcpHalfCloseSyn, 0, "")
	synAck := next()
	if !synAck.path.Syn || !synAck.path.Ack {
		t.Fatalf("handshake=%+v", synAck)
	}
	returnNext := synAck.path.SequenceNumber + 1
	finSeq := tcpHalfCloseSyn + 1 + uint32(len(request))
	send(tcpFlagAck, tcpHalfCloseSyn+1, returnNext, request)
	send(tcpFlagFin|tcpFlagAck, finSeq, returnNext, "")

	// the source acknowledges all it gets; a repeated packet is not new
	got := ""
	for fin := false; !fin; {
		packet := next()
		if packet.path.SequenceNumber != returnNext || packet.payload == "" && !packet.path.Fin {
			continue
		}
		got += packet.payload
		returnNext += uint32(len(packet.payload))
		if fin = packet.path.Fin; fin {
			returnNext += 1
		}
		send(tcpFlagAck, finSeq+1, returnNext, "")
	}
	if got != response {
		t.Fatalf("the source got %q before the FIN, want %q", got, response)
	}
	if err := <-site; err != nil {
		t.Fatal(err)
	}
	select {
	case <-(<-created).retirementDone:
	case <-ctx.Done():
		t.Fatal("the flow did not end after both FINs")
	}
	for 0 < len(packets) {
		next()
	}
}

// A site that vanishes in the middle of its response has not finished it. The
// source gets a reset, never a FIN, which would pass the part that arrived for
// the whole.
func TestProviderTcpSourceLearnsOfALostUpstream(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f := newTcpHalfCloseFixtureWithSocketPair(t, newLostPipe, 0)
		const request = "request"
		const part = "part of the response"
		// the part arrives under the deadline of an earlier read
		time.Sleep(f.flow.tcpBufferSettings.ReadTimeout / 4)
		f.request(request)
		if n, err := f.upstream.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatalf("upstream response write = (%d, %v)", n, err)
		}
		synctest.Wait()
		controls := f.base.takeControls()
		if len(controls) != 1 || controls[0].payloadByteCount != len(part) {
			t.Fatalf("the part of the response reached the source as %+v", controls)
		}
		f.send(tcpFlagAck, tcpHalfCloseSyn+1+uint32(len(request)), nil)
		synctest.Wait()

		f.upstream.Close()
		synctest.Wait()
		f.requireReset("after the upstream was lost", f.base.takeControls(), tcpHalfCloseSyn+1+uint32(len(part)))
		f.requireRetired("after the upstream was lost")
	})
}

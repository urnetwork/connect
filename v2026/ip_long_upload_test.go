// An app that uploads for a long time to a server that says nothing until it
// has everything is not cut off, over TCP or UDP. A flow that is quiet both
// ways, a server that takes no more and a flow whose place is needed still end
// it. Every event runs in virtual time over an in-memory upstream.
package connect

import (
	"bytes"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Counts what the upstream reads until it ends.
func countUpstreamReads(upstream net.Conn) *atomic.Int64 {
	byteCount := &atomic.Int64{}
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := upstream.Read(buffer)
			byteCount.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	return byteCount
}

// Sends a segment every quarter of ReadTimeout until the upload has lasted
// three of them. The upstream says nothing. Returns when the last was sent.
func (self *tcpReapTestFlow) longUpload() time.Time {
	self.t.Helper()
	readTimeout := self.settings.ReadTimeout
	startTime := time.Now()
	for time.Since(startTime) < 3*readTimeout {
		time.Sleep(readTimeout / 4)
		synctest.Wait()
		if reset := self.reset(); !reset.IsZero() || self.done() {
			self.t.Fatalf("the upload was cut off %s after it began, while the source was sending", time.Since(startTime))
		}
		self.send(self.newSendItem([]byte("part")))
		synctest.Wait()
	}
	return time.Now()
}

// An empty segment that repeats the last sequence number the source had
// acknowledged, as a keepalive does.
func (self *tcpReapTestFlow) keepAlive() {
	self.t.Helper()
	packet := MessagePoolGet(Ipv4HeaderSizeWithoutExtensions + TcpHeaderSizeWithoutExtensions)
	self.stateLock.Lock()
	ackNumber := self.providerSeq
	self.stateLock.Unlock()
	if !self.sequence.applyEstablishedPureAck(self.source, TransferKey{}, &parsedTcp{
		ack:        true,
		seq:        self.sourceSeq - 1,
		ackNumber:  ackNumber,
		windowSize: math.MaxUint16,
	}, packet) {
		MessagePoolReturn(packet)
		self.t.Fatal("the established flow refused a keepalive")
	}
}

// A server that answers once it has the whole upload gets all of it and
// answers, however long the upload takes.
func TestTcpFlowLongUploadIsNotCutOffBeforeTheAnswer(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newTcpReapTestFlow(t, DefaultTcpBufferSettingsWithBufferSize(16))
		uploadedByteCount := countUpstreamReads(f.upstream)
		firstSeq := f.sourceSeq
		f.longUpload()
		if want := int64(f.sourceSeq - firstSeq); uploadedByteCount.Load() != want {
			t.Fatalf("the upstream has %d bytes of the upload, want %d", uploadedByteCount.Load(), want)
		}

		// the server works on it for a while, then answers
		time.Sleep(f.settings.ReadTimeout / 2)
		if n, err := f.upstream.Write([]byte("answer")); n != len("answer") || err != nil {
			t.Fatalf("the flow took %d bytes of the answer, %v", n, err)
		}
		synctest.Wait()
		if !f.reset().IsZero() || f.done() {
			t.Fatal("the flow ended at the answer")
		}
	})
}

// A flow that is quiet both ways ends as before: ReadTimeout after its read
// began, with a reset to the source. A source that only acknowledges, or only
// keeps its connection alive, is quiet.
func TestTcpFlowQuietBothWaysIsResetAtReadTimeout(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, c := range []struct {
		name    string
		segment func(*tcpReapTestFlow)
	}{
		{name: "one acknowledgement"},
		{name: "acknowledgements", segment: (*tcpReapTestFlow).pureAck},
		{name: "keepalives", segment: (*tcpReapTestFlow).keepAlive},
	} {
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultTcpBufferSettingsWithBufferSize(16)
			readTimeout := settings.ReadTimeout
			connectedAt := time.Now()
			f := newTcpReapTestFlow(t, settings)
			countUpstreamReads(f.upstream)

			// the handshake's last acknowledgement comes a round trip later
			time.Sleep(50 * time.Millisecond)
			f.pureAck()
			if c.segment != nil {
				for range 3 {
					time.Sleep(readTimeout / 4)
					c.segment(f)
				}
			}
			time.Sleep(connectedAt.Add(readTimeout).Sub(time.Now()) - time.Nanosecond)
			synctest.Wait()
			if !f.reset().IsZero() || f.done() {
				t.Fatalf("%s: the flow ended before ReadTimeout", c.name)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if got := f.reset(); !got.Equal(connectedAt.Add(readTimeout)) {
				t.Fatalf("%s: the quiet flow was reset at %s after connect, want %s", c.name, got.Sub(connectedAt), readTimeout)
			}
		})
	}
}

// A long upload that stops ends the flow once both sides have been quiet, and
// the source, which may still wait for an answer, gets a reset. Keepalives
// after it do not hold the flow.
func TestTcpFlowQuietAfterALongUploadIsReset(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, keepAlives := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newTcpReapTestFlow(t, DefaultTcpBufferSettingsWithBufferSize(16))
			readTimeout := f.settings.ReadTimeout
			countUpstreamReads(f.upstream)
			lastUploadAt := f.longUpload()

			if keepAlives {
				for range 3 {
					time.Sleep(readTimeout / 4)
					f.keepAlive()
				}
			}
			time.Sleep(lastUploadAt.Add(readTimeout).Sub(time.Now()) - time.Nanosecond)
			synctest.Wait()
			if !f.reset().IsZero() || f.done() {
				t.Fatalf("keepalives=%t: the flow ended before ReadTimeout after the upload", keepAlives)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if got := f.reset(); !got.Equal(lastUploadAt.Add(readTimeout)) || !f.done() {
				t.Fatalf("keepalives=%t: the quiet flow was reset %s after the upload, want %s", keepAlives, got.Sub(lastUploadAt), readTimeout)
			}
		})
	}
}

// The source learns of the end also when its last bytes reach the server late,
// so that the source has been quiet for longer than the socket.
func TestTcpFlowQuietAfterALateWriteIsReset(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultTcpBufferSettingsWithBufferSize(16)
		f := newTcpReapTestFlow(t, settings)
		time.Sleep(settings.ReadTimeout / 2)
		f.send(f.newSendItem([]byte("request")))
		lastSourceAt := time.Now()
		time.Sleep(time.Second)
		request := make([]byte, len("request"))
		if _, err := io.ReadFull(f.upstream, request); err != nil || string(request) != "request" {
			t.Fatalf("the upstream read %q, %v", request, err)
		}

		time.Sleep(lastSourceAt.Add(settings.IdleTimeout).Sub(time.Now()) - time.Nanosecond)
		synctest.Wait()
		if !f.reset().IsZero() || f.done() {
			t.Fatal("the flow ended before IdleTimeout after the source's last segment")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if got := f.reset(); !got.Equal(lastSourceAt.Add(settings.IdleTimeout)) || !f.done() {
			t.Fatalf("the quiet flow ended=%t and was reset at %v, want a reset %s after the source's last segment",
				f.done(), got, settings.IdleTimeout)
		}
	})
}

// A server that takes no more of a long upload still ends the flow at
// WriteTimeout, and the source gets a reset.
func TestTcpFlowLongUploadToAStalledUpstreamIsReset(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newTcpReapTestFlow(t, DefaultTcpBufferSettingsWithBufferSize(16))
		var takesMore atomic.Bool
		takesMore.Store(true)
		go func() {
			buffer := make([]byte, 4096)
			for takesMore.Load() {
				if _, err := f.upstream.Read(buffer); err != nil {
					return
				}
			}
		}()
		f.longUpload()
		takesMore.Store(false)
		// the read that was already waiting takes one more
		f.send(f.newSendItem([]byte("last")))
		synctest.Wait()

		f.send(f.newSendItem([]byte("stalled")))
		stalledAt := time.Now()
		writeTimeout := f.settings.WriteTimeout
		time.Sleep(writeTimeout - time.Nanosecond)
		synctest.Wait()
		if !f.reset().IsZero() || f.done() {
			t.Fatal("the stalled upload ended before WriteTimeout")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if got := f.reset(); !got.Equal(stalledAt.Add(writeTimeout)) || !f.done() {
			t.Fatalf("the stalled upload was reset after %s, want %s", got.Sub(stalledAt), writeTimeout)
		}
	})
}

// A server that takes an upload slowly, a part of one write at a time, gets all
// of it and answers. The source probes the closed window meanwhile.
func TestTcpFlowSlowlyTakenUploadIsNotCutOff(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newTcpReapTestFlow(t, DefaultTcpBufferSettingsWithBufferSize(16))
		upload := make([]byte, 100)
		for i := range upload {
			upload[i] = byte(i)
		}
		f.send(f.newSendItem(upload))
		taken := []byte{}
		part := make([]byte, 1)
		for startTime := time.Now(); time.Since(startTime) < 3*f.settings.ReadTimeout; {
			time.Sleep(f.settings.WriteTimeout / 2)
			synctest.Wait()
			if !f.reset().IsZero() || f.done() {
				t.Fatalf("the upload was cut off %s after it began, while the server was taking it", time.Since(startTime))
			}
			if _, err := io.ReadFull(f.upstream, part); err != nil {
				t.Fatalf("the upstream read after %d bytes: %v", len(taken), err)
			}
			taken = append(taken, part...)
			f.keepAlive()
		}
		rest := make([]byte, len(upload)-len(taken))
		if _, err := io.ReadFull(f.upstream, rest); err != nil {
			t.Fatalf("the upstream read the rest of the upload: %v", err)
		}
		if taken = append(taken, rest...); !bytes.Equal(taken, upload) {
			t.Fatalf("the upstream took %v, want %v", taken, upload)
		}
		if n, err := f.upstream.Write([]byte("answer")); n != len("answer") || err != nil {
			t.Fatalf("the flow took %d bytes of the answer, %v", n, err)
		}
		synctest.Wait()
		if !f.reset().IsZero() || f.done() {
			t.Fatal("the flow ended at the answer")
		}
	})
}

// A quiet flow whose reset cannot reach the source ends without it, WriteTimeout
// after it tried.
func TestTcpFlowQuietAfterALongUploadEndsWhenItsResetIsStuck(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		var stuck atomic.Bool
		f := newTcpReapTestFlowWithSetup(t, DefaultTcpBufferSettingsWithBufferSize(16), func(sequence *TcpSequence) {
			receive := sequence.receiveCallback
			sequence.receiveCallback = func(source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode, mode receiveRecoveryMode, ipPath *IpPath, packet []byte) {
				if stuck.Load() {
					<-sequence.ctx.Done()
					return
				}
				receive(source, transferKey, provideMode, mode, ipPath, packet)
			}
		})
		countUpstreamReads(f.upstream)
		lastSourceAt := f.longUpload()
		stuck.Store(true)
		time.Sleep(time.Until(lastSourceAt.Add(f.settings.IdleTimeout + f.settings.WriteTimeout - time.Nanosecond)))
		synctest.Wait()
		if f.done() {
			t.Fatal("the flow ended before its reset had WriteTimeout to reach the source")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !f.done() {
			t.Fatalf("the flow goes on %s after the source's last bytes, its reset stuck", time.Since(lastSourceAt))
		}
	})
}

// A source that was last heard before the server spoke or closed waits for
// nothing: its flow ends at IdleTimeout, on time and without a reset, whether
// the upload before it was short or long.
func TestTcpFlowOfAVanishedSourceEndsWithoutAReset(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, c := range []struct {
		name   string
		long   bool
		server func(net.Conn) error
	}{
		{name: "answer to a short upload", server: writeUpstreamAnswer},
		{name: "answer to a long upload", long: true, server: writeUpstreamAnswer},
		{name: "close after a long upload", long: true, server: net.Conn.Close},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newTcpReapTestFlow(t, DefaultTcpBufferSettingsWithBufferSize(16))
			countUpstreamReads(f.upstream)
			var lastSourceAt time.Time
			if c.long {
				lastSourceAt = f.longUpload()
			} else {
				// the answer is read under the deadline of the first read
				time.Sleep(time.Second)
				f.send(f.newSendItem([]byte("part")))
				synctest.Wait()
				lastSourceAt = time.Now()
			}
			time.Sleep(time.Second)
			if err := c.server(f.upstream); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			time.Sleep(time.Until(lastSourceAt.Add(f.settings.IdleTimeout - time.Nanosecond)))
			synctest.Wait()
			if f.done() || !f.reset().IsZero() {
				t.Fatalf("%s: the flow ended before IdleTimeout", c.name)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if reset := f.reset(); !f.done() || !reset.IsZero() {
				t.Fatalf("%s: at IdleTimeout the flow ended=%t, reset=%t, want an end without a reset", c.name, f.done(), !reset.IsZero())
			}
		})
	}
}

func writeUpstreamAnswer(upstream net.Conn) error {
	_, err := upstream.Write([]byte("answer"))
	return err
}

// Opens one flow through the provider egress path, over upstreams with a read
// deadline that fires, and uploads for three ReadTimeouts to an upstream that
// says nothing. Returns the source's next sequence number.
func newProviderLongUploadFixture(t *testing.T, options tcpProviderRetirementOptions) (*tcpHalfCloseFixture, uint32) {
	t.Helper()
	if options.socketPair == nil {
		options.socketPair = func() (net.Conn, net.Conn) {
			socket, upstream := newHalfClosePipe()
			return &readDeadlinePipeConn{halfClosePipeConn: socket.(*halfClosePipeConn)}, upstream
		}
	}
	f := newTcpHalfCloseFixtureWithOptions(t, options)
	readTimeout := f.flow.tcpBufferSettings.ReadTimeout
	sourceSeq := tcpHalfCloseSyn + 1
	for startTime := time.Now(); time.Since(startTime) < 3*readTimeout; {
		time.Sleep(readTimeout / 4)
		synctest.Wait()
		if f.flow.ctx.Err() != nil {
			t.Fatalf("the upload was cut off %s after it began, while the source was sending", time.Since(startTime))
		}
		f.base.upload(f.flow, f.upstream, sourceSeq, "part")
		sourceSeq += uint32(len("part"))
		tcpHalfCloseRequireNoReset(t, f.base.takeControls())
	}
	return f, sourceSeq
}

// The source closes its side after a long upload and waits. The server's
// answer and its FIN reach the source, and the flow ends in order.
func TestProviderTcpAnswerAfterALongUploadReachesTheSource(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f, finSeq := newProviderLongUploadFixture(t, tcpProviderRetirementOptions{})
		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		synctest.Wait()
		if controls := f.base.takeControls(); len(controls) != 1 || !tcpHalfClosePureAck(controls[0], finSeq+1) {
			t.Fatalf("the source's FIN got %+v, want one acknowledgement of it", controls)
		}
		f.requireUpstreamEof()

		// the server works on it for a while, then answers and closes
		time.Sleep(f.flow.tcpBufferSettings.ReadTimeout - time.Second)
		synctest.Wait()
		f.requireHalfClosed("while the source waits for the answer")
		const answer = "answer"
		if n, err := f.upstream.Write([]byte(answer)); n != len(answer) || err != nil {
			t.Fatalf("upstream answer write = (%d, %v)", n, err)
		}
		f.upstream.(*halfClosePipeConn).CloseWrite()
		synctest.Wait()
		controls := f.base.takeControls()
		if len(controls) != 2 || controls[0].payloadByteCount != len(answer) || controls[0].fin || !controls[1].fin {
			t.Fatalf("the answer and the server's FIN reached the source as %+v", controls)
		}
		f.send(tcpFlagAck, finSeq+1, nil)
		f.requireRetired("after the source acknowledged the server's FIN")
		tcpHalfCloseRequireNoReset(t, f.base.takeControls())
	})
}

// A source that has closed its side and never gets an answer learns that the
// flow ended: one reset, once both sides have been quiet for ReadTimeout.
func TestProviderTcpNoAnswerAfterALongUploadResetsTheSource(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		f, finSeq := newProviderLongUploadFixture(t, tcpProviderRetirementOptions{})
		f.send(tcpFlagFin|tcpFlagAck, finSeq, nil)
		synctest.Wait()
		f.base.takeControls()
		f.requireUpstreamEof()

		time.Sleep(f.flow.tcpBufferSettings.ReadTimeout - time.Nanosecond)
		synctest.Wait()
		f.requireHalfClosed("before ReadTimeout after the upload")
		time.Sleep(time.Nanosecond)
		f.requireRetired("at ReadTimeout after the upload")
		f.requireReset("without an answer", f.base.takeControls(), tcpHalfCloseSyn+1)
	})
}

// An upstream that vanishes during a long upload, which the system finds out
// when nobody acknowledges the upload, ends the flow at once. The source gets a
// reset, and the exit has the flow's place, memory and socket back.
func TestProviderTcpUpstreamLostDuringALongUploadResetsTheSource(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		flowMemoryBudget := NewTransferMemoryBudget(mib(16))
		f, _ := newProviderLongUploadFixture(t, tcpProviderRetirementOptions{
			socketPair: newLostPipe,
			configureNat: func(settings *LocalUserNatSettings) {
				settings.MemoryBudget = NewTransferMemoryBudget(mib(16))
				settings.FlowMemoryBudget = flowMemoryBudget
			},
		})
		if stats := f.base.nat.FlowStats(); stats.TcpFlowCount != 1 || flowMemoryBudget.usedByteCount.Load() == 0 {
			t.Fatalf("the upload holds %d places and %d bytes of flow memory", stats.TcpFlowCount, flowMemoryBudget.usedByteCount.Load())
		}

		f.upstream.Close()
		synctest.Wait()
		f.requireReset("after the upstream was lost", f.base.takeControls(), tcpHalfCloseSyn+1)
		f.requireRetired("after the upstream was lost")
		if stats := f.base.nat.FlowStats(); stats.TcpFlowCount != 0 || flowMemoryBudget.usedByteCount.Load() != 0 {
			t.Fatalf("the ended upload holds %d places and %d bytes of flow memory", stats.TcpFlowCount, flowMemoryBudget.usedByteCount.Load())
		}
	})
}

// A long upload to a silent server gives up its place as any other flow does,
// under the limit of a source and under that of the exit: before a flow that
// was active after it.
func TestProviderTcpLongUploadGivesUpItsPlaceBeforeAFlowActiveSince(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, c := range []struct {
		name      string
		configure func(*TcpBufferSettings)
	}{
		{name: "source limit", configure: func(settings *TcpBufferSettings) { settings.UserLimit = 2 }},
		{name: "exit limit", configure: func(settings *TcpBufferSettings) { settings.GlobalLimit = 2 }},
	} {
		synctest.Test(t, func(t *testing.T) {
			f, _ := newProviderLongUploadFixture(t, tcpProviderRetirementOptions{
				socketCount: 3,
				configureNat: func(settings *LocalUserNatSettings) {
					c.configure(settings.TcpBufferSettings)
				},
			})
			open := func(syn uint32) *TcpSequence {
				time.Sleep(time.Second)
				f.base.path.SourcePort += 1
				f.base.send(tcpFlagSyn, syn, 0, nil)
				flow := f.base.nextSequence(syn)
				f.base.takeControls()
				return flow
			}

			// a flow with traffic both ways
			const activeSyn = tcpHalfCloseSyn + 5000
			active := open(activeSyn)
			f.base.upload(active, f.base.upstreams[1], activeSyn+1, "request")
			if n, err := f.base.upstreams[1].Write([]byte("response")); n != len("response") || err != nil {
				t.Fatalf("upstream response write = (%d, %v)", n, err)
			}
			synctest.Wait()
			f.base.takeControls()
			if f.flow.ctx.Err() != nil {
				t.Fatalf("%s: the upload ended while there was a place", c.name)
			}

			next := open(tcpHalfCloseSyn + 10000)
			f.requireRetired(c.name + ": after the SYN of a flow without a place")
			if active.ctx.Err() != nil || next.ctx.Err() != nil {
				t.Fatalf("%s: the active flow ended=%t, the new flow ended=%t", c.name, active.ctx.Err() != nil, next.ctx.Err() != nil)
			}
			if stats := f.base.nat.FlowStats(); stats.TcpFlowCount != 2 {
				t.Fatalf("%s: the exit holds %d flows, want 2", c.name, stats.TcpFlowCount)
			}
		})
	}
}

// Sends a datagram every quarter of ReadTimeout for three of them. The
// upstream reads each and says nothing. Returns when the last was sent.
func (self *udpDeadlineTestFlow) longUpload() time.Time {
	self.t.Helper()
	settings := self.sequence.udpBufferSettings
	startTime := time.Now()
	for time.Since(startTime) < 3*settings.ReadTimeout {
		// within IdleTimeout, so that only the reader could end the flow
		time.Sleep(min(settings.ReadTimeout, settings.IdleTimeout) / 4)
		synctest.Wait()
		if self.done() {
			self.t.Fatalf("the flow ended %s after its first datagram, while the source was sending", time.Since(startTime))
		}
		self.send([]byte("part"))
		synctest.Wait()
	}
	return time.Now()
}

// The settings of a device's own flows, and of an exit without a memory
// target.
func longUploadUdpSettings() []*UdpBufferSettings {
	return []*UdpBufferSettings{
		DefaultUdpBufferSettingsWithBufferSize(4),
		DefaultProviderLocalUserNatSettings().UdpBufferSettings,
	}
}

// A UDP flow on which only the source sends goes on, on the same socket and so
// from the same port, and a late reply reaches it.
func TestUdpFlowOnWhichOnlyTheSourceSendsGoesOn(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, settings := range longUploadUdpSettings() {
		synctest.Test(t, func(t *testing.T) {
			f := newUdpDeadlineTestFlow(t, settings)
			uploadedByteCount := countUpstreamReads(f.upstream)
			f.longUpload()
			if uploadedByteCount.Load() == 0 {
				t.Fatal("no datagram reached the upstream")
			}
			if n, err := f.upstream.Write([]byte("answer")); n != len("answer") || err != nil {
				t.Fatalf("the flow took %d bytes of the reply, %v", n, err)
			}
			synctest.Wait()
			if f.done() {
				t.Fatal("the flow ended at the reply")
			}
		})
	}
}

// A socket whose reader waits on the descriptor for a datagram that never
// comes. The wait ends at the read deadline, as the runtime's does.
type silentDescriptorConn struct {
	net.Conn
	closed    chan struct{}
	closeOnce sync.Once
	stateLock sync.Mutex
	deadline  time.Time
}

func (self *silentDescriptorConn) SetReadDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.deadline = t
	return nil
}

func (self *silentDescriptorConn) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return self.Conn.Close()
}

func (self *silentDescriptorConn) SyscallConn() (syscall.RawConn, error) {
	return silentDescriptorRawConn{conn: self}, nil
}

type silentDescriptorRawConn struct {
	conn *silentDescriptorConn
}

func (self silentDescriptorRawConn) Control(func(uintptr)) error    { return syscall.EINVAL }
func (self silentDescriptorRawConn) Write(func(uintptr) bool) error { return syscall.EINVAL }

func (self silentDescriptorRawConn) Read(func(uintptr) bool) error {
	self.conn.stateLock.Lock()
	deadline := self.conn.deadline
	self.conn.stateLock.Unlock()
	select {
	case <-self.conn.closed:
		return net.ErrClosed
	case <-time.After(time.Until(deadline)):
		return os.ErrDeadlineExceeded
	}
}

// The same on an exit's own socket, whose reader first waits on the descriptor
// for a datagram to arrive.
func TestUdpFlowOnWhichOnlyTheSourceSendsGoesOnAtAnExit(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, settings := range longUploadUdpSettings() {
		synctest.Test(t, func(t *testing.T) {
			f := newUdpDeadlineTestFlowWithSetup(t, settings, func(socket net.Conn) net.Conn {
				return &silentDescriptorConn{Conn: socket, closed: make(chan struct{})}
			}, func(sequence *UdpSequence) {
				sequence.prepareReturnReadCallback = func(*UdpSequence, int, func()) (udpReturnReadConsumer, bool) {
					t.Error("a datagram was prepared for although none arrived")
					return nil, false
				}
			})
			countUpstreamReads(f.upstream)
			f.longUpload()
		})
	}
}

// A UDP flow that is quiet both ways ends IdleTimeout after its last datagram,
// before and after a long upload.
func TestUdpFlowQuietBothWaysEndsAtIdleTimeout(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, longUpload := range []bool{false, true} {
		for _, settings := range longUploadUdpSettings() {
			synctest.Test(t, func(t *testing.T) {
				f := newUdpDeadlineTestFlow(t, settings)
				countUpstreamReads(f.upstream)
				if longUpload {
					f.longUpload()
				} else {
					f.send([]byte("request"))
				}
				time.Sleep(settings.IdleTimeout - time.Nanosecond)
				synctest.Wait()
				if f.done() {
					t.Fatalf("long upload=%t: the flow ended before IdleTimeout %s", longUpload, settings.IdleTimeout)
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if !f.done() {
					t.Fatalf("long upload=%t: the quiet flow is alive after IdleTimeout %s", longUpload, settings.IdleTimeout)
				}
			})
		}
	}
}

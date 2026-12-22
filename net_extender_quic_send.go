package connect

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	quic "github.com/urnetwork/quic-go"
)

// This is part of the carrier's lease, not another independently spendable
// budget. The 96 STREAM roots have a 2-KiB charge each (quic-go v0.61 uses
// 1452-byte pooled buffers, even for a one-byte STREAM). The remaining 64 KiB
// covers the fixed ownership tables, one buffered frame, write scratch, and
// packet/frame metadata. Receive windows and QUIC/TLS control state are charged
// separately by the carrier policy.
const extenderQuicSendMemoryByteCount ByteCount = 256 * 1024

const (
	// The default limits of a flight (quicSendFlightLimits). A platform H3
	// connection on a phone sets smaller ones.
	quicSendFlightFrameLimit = 96
	quicSendFlightDatagrams  = 32
	// the default limits' writeLimit
	quicSendFlightWriteLimit = (quicSendFlightFrameLimit - 1) / 2
	// the least frame limit with a writeLimit of one: a smaller one would
	// block every writer
	quicSendFlightMinFrameLimit = 3
	quicSendFlightPackets       = 256
	quicSendFlightChunk         = 4096
	quicSendFlightStreams       = 8
)

// quicSendFlightLimits bounds one connection's flight: the STREAM roots it
// retains until acknowledged, and the DATAGRAM roots it retains queued or
// sent until acknowledged or lost, which matches quic-go's DATAGRAM send queue
// length so a full queue never blocks the send (URnetwork's quic-go,
// ../quic-go/URNETWORK.md).
type quicSendFlightLimits struct {
	frames    int
	datagrams int
}

func defaultQuicSendFlightLimits() quicSendFlightLimits {
	return quicSendFlightLimits{frames: quicSendFlightFrameLimit, datagrams: quicSendFlightDatagrams}
}

// normalized is the limits a flight keeps: a limit below one takes its
// default, and a frame limit below quicSendFlightMinFrameLimit is raised to
// it. The H3 ledger charges the same (h3SendFlightLimits).
func (self quicSendFlightLimits) normalized() quicSendFlightLimits {
	if self.frames < 1 {
		self.frames = quicSendFlightFrameLimit
	}
	self.frames = max(self.frames, quicSendFlightMinFrameLimit)
	if self.datagrams < 1 {
		self.datagrams = quicSendFlightDatagrams
	}
	return self
}

// writeLimit is the roots writers may hold before they wait. Writers block
// with a root free for every admitted root. Retransmission splits a lost root
// once whenever its packet carries more ACK or control bytes than the
// original did (sentFrameLocked), and the table fails closed when the roots
// reach the frame limit. Even a whole lost window retransmitted entirely as
// splits stays below that.
func (self quicSendFlightLimits) writeLimit() int {
	return (self.frames - 1) / 2
}

var errQuicSendFlight = errors.New("QUIC retained send-flight limit reached")
var errQuicDatagramFlightFull = errors.New("QUIC retained datagram flight is full")

type quicSendFlightStream interface {
	io.Writer
	StreamID() quic.StreamID
	Context() context.Context
	CancelWrite(quic.StreamErrorCode)
	SetWriteDeadline(time.Time) error
}

type quicSendFlightFrame struct {
	stream quic.StreamID
	start  int64
	end    int64
	packet int64  // -1: retained in the stream's retransmission queue
	order  uint64 // admission order of a DATAGRAM still in quic-go's FIFO
	fin    bool
	// A zero-reliability reset discards this root on loss instead of
	// retransmitting it. While packet-owned it still occupies its buffer.
	abandoned bool
	used      bool
}

type quicSendFlightPacket struct {
	packet int64
	used   bool
}

type quicSendFlightSnapshot struct {
	Frames, PeakFrames, PendingFrames int
	Bytes, PeakBytes                  int64
	DatagramFrames                    int
	DatagramBytes                     int64
	Closed, Failed                    bool
}

// quicSendFlight follows ownership, not congestion's bytes-in-flight: a lost
// frame is still retained, and an ACK of its former packet does not release it.
// All storage is fixed. The callbacks never wait for credit or close a QUIC
// connection. Only application writers wait, outside QUIC's event loop.
type quicSendFlight struct {
	mutex         sync.Mutex
	datagramMu    sync.Mutex
	limits        quicSendFlightLimits
	frames        []quicSendFlightFrame
	packets       [quicSendFlightPackets]quicSendFlightPacket
	writers       [quicSendFlightStreams]*quicSendFlightWriter
	frameCount    int
	peakFrames    int
	byteCount     int64
	peakBytes     int64
	pending       int
	datagrams     int
	datagramBytes int64
	datagramOrder uint64
	mtu           int
	ptoProbes     int
	ptoPending    bool
	ptoBefore     int
	ptoPacket     int64
	latestStream  quic.StreamID
	ackedFin      quic.StreamID
	closed        bool
	err           error
	notify        chan struct{}
	failed        chan struct{}
}

func newQuicSendFlight() *quicSendFlight {
	return newQuicSendFlightWithLimits(defaultQuicSendFlightLimits())
}

// newQuicSendFlightWithLimits allocates the frame table for its normalized
// limits once.
func newQuicSendFlightWithLimits(limits quicSendFlightLimits) *quicSendFlight {
	limits = limits.normalized()
	return &quicSendFlight{
		limits:       limits,
		frames:       make([]quicSendFlightFrame, limits.frames+limits.datagrams),
		notify:       make(chan struct{}, 1),
		failed:       make(chan struct{}),
		latestStream: -1,
		ackedFin:     -1,
	}
}

// installQuicSendFlight creates a distinct owner for each connection,
// including each candidate of a happy-eyeballs race. The flight hears the
// connection's sent, acknowledged and lost frames from its send flight hook
// (quic.SendFlightHook, URnetwork's quic-go), which builds no qlog event, so
// the config's tracer, a diagnostic, is left as it is: one that records the
// handshake only (H3QuicPacketStats.HandshakeOnly) stops at the handshake's
// end while the flight hears the connection's whole life.
func installQuicSendFlight(config *quic.Config) {
	installQuicSendFlightWithLimits(config, defaultQuicSendFlightLimits())
}

// installQuicSendFlightWithLimits is installQuicSendFlight for a connection
// whose flight has its own limits. It replaces a send flight hook the config
// had.
func installQuicSendFlightWithLimits(config *quic.Config, limits quicSendFlightLimits) {
	config.SendFlightHook = func(ctx context.Context, isClient bool, id quic.ConnectionID) quic.SendFlightHook {
		flight := newQuicSendFlightWithLimits(limits)
		flight.mtu = max(1200, int(config.InitialPacketSize))
		return &quicSendFlightHook{flight: flight}
	}
}

func quicSendFlightForConn(conn *quic.Conn) *quicSendFlight {
	if hook, ok := conn.SendFlightHook().(*quicSendFlightHook); ok {
		return hook.flight
	}
	return nil
}

// bind is called after Dial. A guard failure only signals this goroutine from
// the hook: CloseWithError waits for QUIC's event loop and cannot run inside
// a packet callback. Registered writers are canceled synchronously first.
func (self *quicSendFlight) bind(conn *quic.Conn) {
	go func() {
		select {
		case <-self.failed:
			conn.CloseWithError(0, errQuicSendFlight.Error())
		case <-conn.Context().Done():
		}
		self.close()
	}()
}

func (self *quicSendFlight) signalLocked() {
	select {
	case self.notify <- struct{}{}:
	default:
	}
}

func (self *quicSendFlight) failLocked() {
	if self.err == nil && !self.closed {
		self.err = errQuicSendFlight
		close(self.failed)
	}
	self.signalLocked()
}

func (self *quicSendFlight) cancelFailedWriters() {
	self.mutex.Lock()
	failed := self.err != nil
	writers := self.writers
	self.mutex.Unlock()
	if failed {
		// The hook hears SentPacket after packetization released both the
		// stream and framer locks. CancelWrite is non-waiting and stops further
		// frame allocation synchronously. Do not replace this with
		// CloseWithError.
		for _, writer := range writers {
			if writer != nil {
				writer.stream.CancelWrite(0)
			}
		}
	}
}

func (self *quicSendFlight) close() {
	self.mutex.Lock()
	self.closed = true
	clear(self.frames)
	clear(self.packets[:])
	clear(self.writers[:])
	self.frameCount = 0
	self.byteCount = 0
	self.pending = 0
	self.datagrams = 0
	self.datagramBytes = 0
	self.signalLocked()
	self.mutex.Unlock()
}

func (self *quicSendFlight) snapshot() quicSendFlightSnapshot {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return quicSendFlightSnapshot{
		Frames: self.frameCount, PeakFrames: self.peakFrames, PendingFrames: self.pending,
		Bytes: self.byteCount, PeakBytes: self.peakBytes, Closed: self.closed, Failed: self.err != nil,
		DatagramFrames: self.datagrams, DatagramBytes: self.datagramBytes,
	}
}

func (self *quicSendFlight) newWriter(stream quicSendFlightStream) *quicSendFlightWriter {
	writer := &quicSendFlightWriter{flight: self, stream: stream, resetPacket: -1}
	writer.admitFunc = writer.admit
	self.mutex.Lock()
	registered := false
	for i := range self.writers {
		if self.writers[i] == nil {
			self.writers[i] = writer
			registered = true
			break
		}
	}
	if !registered {
		self.failLocked()
	}
	self.mutex.Unlock()
	self.cancelFailedWriters()
	return writer
}

// A pooled API connection registers each request before writing its headers.
// Reuse the fixed writer slot only after its FIN or RESET and every retained
// root have retired (or after connection teardown), never merely on Body.Close.
func (self *quicSendFlight) retireWriter(writer *quicSendFlightWriter) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for i, registered := range self.writers {
		if registered == writer {
			self.writers[i] = nil
			return
		}
	}
}

// Waits for credit, or for an empty flight when idle. While the flight stays
// full every freed root wakes another pass, so one timer serves the whole
// wait and is reset only when the writer's deadline moves.
func (self *quicSendFlight) wait(ctx context.Context, idle bool, deadline func() time.Time) error {
	var timer *time.Timer
	var timerUntil time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		self.mutex.Lock()
		err := self.err
		if self.closed && err == nil {
			err = net.ErrClosed
		}
		ready := self.frameCount+self.pending < self.limits.writeLimit()
		if idle {
			ready = self.frameCount+self.pending+self.datagrams == 0
		}
		self.mutex.Unlock()
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var until time.Time
		if deadline != nil {
			until = deadline()
			if !until.IsZero() && !time.Now().Before(until) {
				return os.ErrDeadlineExceeded
			}
		}
		if ready {
			return nil
		}
		var timeout <-chan time.Time
		if !until.IsZero() {
			if timer != nil && until.Equal(timerUntil) {
				// still armed for this deadline, even if it was cleared and
				// set back since
				timeout = timer.C
			} else {
				timeout = resetOrCreateTimer(&timer, time.Until(until))
				timerUntil = until
			}
		}
		select {
		case <-ctx.Done():
		case <-self.notify:
		case <-self.failed:
		case <-timeout:
		}
	}
}

func (self *quicSendFlight) waitIdle(ctx context.Context) error {
	return self.wait(ctx, true, nil)
}

// waitSent waits until every root that writers have buffered has been sent, once
// at least, whether or not it was acknowledged.
func (self *quicSendFlight) waitSent(ctx context.Context) error {
	for {
		self.mutex.Lock()
		done := self.pending == 0
		err := self.err
		if self.closed && err == nil {
			err = net.ErrClosed
		}
		self.mutex.Unlock()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-self.notify:
		case <-self.failed:
		}
	}
}

func (self *quicSendFlight) requestStreamID() quic.StreamID {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.latestStream
}

func (self *quicSendFlight) waitFinished(ctx context.Context, stream quic.StreamID) error {
	for {
		self.mutex.Lock()
		terminal := stream >= 0 && self.ackedFin >= stream
		if writer := self.writerLocked(stream); writer != nil {
			terminal = writer.finAcked
			if writer.reset {
				terminal = writer.resetAcked
			}
		}
		done := terminal && self.frameCount+self.pending == 0
		err := self.err
		if self.closed && err == nil {
			err = net.ErrClosed
		}
		self.mutex.Unlock()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-self.notify:
		case <-self.failed:
		}
	}
}

func (self *quicSendFlight) writerLocked(stream quic.StreamID) *quicSendFlightWriter {
	for _, writer := range self.writers {
		if writer != nil && writer.stream.StreamID() == stream {
			return writer
		}
	}
	return nil
}

// In pinned quic-go v0.61, processing STOP_SENDING / a zero-reliability reset
// returns nextFrame and the retransmission queue to their pools. Packet-owned
// roots are different: their ACK/loss callbacks still own and release them.
// The hook hears ReceivedPacket after the frames are handled, so this
// transition is observed only after QUIC has relinquished the queued roots.
func (self *quicSendFlight) stoppedLocked(stream quic.StreamID) {
	retained := false
	for i := range self.frames {
		frame := &self.frames[i]
		if !frame.used || frame.stream != stream {
			continue
		}
		retained = true
		if frame.packet < 0 {
			self.releaseFrameLocked(i)
		} else {
			frame.abandoned = true
		}
	}
	if writer := self.writerLocked(stream); writer != nil {
		retained = retained || writer.pending > 0
		self.pending -= writer.pending
		writer.pending = 0
		// QUIC ignores a late STOP for a send stream already deleted after
		// its FIN and data were ACKed; no RESET will be generated for it.
		if retained || !writer.finAcked {
			writer.reset = true
		}
	}
}

func (self *quicSendFlight) sentResetLocked(packet int64, stream quic.StreamID, reliableSize int64) {
	if reliableSize != 0 {
		// RESET_STREAM_AT can still own a reliable prefix. The API path does
		// not use that extension; retain its charges rather than guess.
		return
	}
	self.stoppedLocked(stream)
	if writer := self.writerLocked(stream); writer != nil {
		if writer.resetPacket >= 0 && writer.resetPacket != packet {
			// PTO transfers the entire packet, including any sibling roots,
			// even when the hook hears no LostPacket for that transfer.
			self.lostLocked(writer.resetPacket)
		}
		writer.reset = true
		writer.resetAcked = false
		writer.resetPacket = packet
	}
}

// A lost packet no longer owns its frames. Its frames move to retransmission
// storage unless that stream was reset, in which case QUIC returns the roots.
func (self *quicSendFlight) lostLocked(packet int64) {
	for i := range self.packets {
		if self.packets[i].used && self.packets[i].packet == packet {
			self.packets[i].used = false
		}
	}
	for i := range self.frames {
		if self.frames[i].used && self.frames[i].packet == packet {
			if self.frames[i].stream == -1 || self.frames[i].abandoned {
				self.releaseFrameLocked(i)
			} else {
				self.frames[i].packet = -1
			}
		}
	}
	for _, writer := range self.writers {
		if writer != nil && writer.resetPacket == packet {
			writer.resetPacket = -1
		}
	}
	self.signalLocked()
}

func (self *quicSendFlight) releaseFrameLocked(i int) {
	f := &self.frames[i]
	if f.stream == -1 {
		self.datagrams--
		self.datagramBytes -= f.end
	} else {
		self.byteCount -= f.end - f.start
		self.frameCount--
	}
	*f = quicSendFlightFrame{}
}

// Admission precedes Conn.SendDatagram's payload copy. There are at most 32
// queued + already-sent DATAGRAM roots in total, charged by the direct H3
// datagram envelope. A full flight is deliberately zero-wait so the hybrid
// writer can select its existing reliable stream lane immediately.
func (self *quicSendFlight) trySendDatagram(send func([]byte) error, b []byte) error {
	if !self.datagramMu.TryLock() {
		return errQuicDatagramFlightFull
	}
	defer self.datagramMu.Unlock()
	self.mutex.Lock()
	if self.err != nil || self.closed {
		err := self.err
		if err == nil {
			err = net.ErrClosed
		}
		self.mutex.Unlock()
		return err
	}
	if self.datagrams == self.limits.datagrams {
		self.mutex.Unlock()
		return errQuicDatagramFlightFull
	}
	// Direct H3's datagram policy only admits <= 1452-byte packets. Never
	// admit a bigger allocation merely because the caller bypassed that policy.
	if len(b) > 1452 {
		self.mutex.Unlock()
		return &quic.DatagramTooLargeError{MaxDatagramPayloadSize: 1452}
	}
	index := -1
	for i := range self.frames {
		if !self.frames[i].used {
			index = i
			break
		}
	}
	if index < 0 {
		self.failLocked()
		self.mutex.Unlock()
		self.cancelFailedWriters()
		return errQuicSendFlight
	}
	self.datagramOrder++
	self.frames[index] = quicSendFlightFrame{stream: -1, end: int64(len(b)), packet: -2, order: self.datagramOrder, used: true}
	self.datagrams++
	self.datagramBytes += int64(len(b))
	self.mutex.Unlock()
	err := send(b)
	if err != nil {
		self.mutex.Lock()
		if self.frames[index].used && self.frames[index].packet == -2 {
			self.releaseFrameLocked(index)
		}
		self.signalLocked()
		self.mutex.Unlock()
	}
	return err
}

func (self *quicSendFlight) sentDatagramLocked(packet int64, length int64) {
	first := -1
	for i, f := range self.frames {
		if f.used && f.stream == -1 && f.packet == -2 && (first < 0 || f.order < self.frames[first].order) {
			first = i
		}
	}
	if first < 0 || self.frames[first].end != length {
		self.failLocked()
		return
	}
	self.frames[first].packet = packet
}

func (self *quicSendFlight) addFrameLocked(frame quicSendFlightFrame) {
	for i := range self.frames {
		if !self.frames[i].used {
			frame.used = true
			self.frames[i] = frame
			self.frameCount++
			self.byteCount += frame.end - frame.start
			self.peakFrames = max(self.peakFrames, self.frameCount)
			self.peakBytes = max(self.peakBytes, self.byteCount)
			if self.frameCount == self.limits.frames {
				self.failLocked()
			}
			return
		}
	}
	self.failLocked()
}

func (self *quicSendFlight) sentFrameLocked(packet int64, frame *quic.SendFlightFrame) {
	// Client request/reliable streams only. The bounded SETTINGS/control
	// streams belong to the separately reserved QUIC control-state envelope.
	if frame.StreamID%4 != 0 || frame.Length == 0 && !frame.Fin {
		return
	}
	self.latestStream = max(self.latestStream, frame.StreamID)
	start, end := frame.Offset, frame.Offset+frame.Length
	for i := range self.frames {
		old := &self.frames[i]
		finMatch := frame.Fin && frame.Length == 0 && old.fin && old.start == start && old.end == end
		if !old.used || old.stream != frame.StreamID || !finMatch && (end <= old.start || old.end <= start) {
			continue
		}
		// Retransmissions are an entire frame or its prefix. A prefix split
		// allocates a second pooled root, which admission left free. PTO
		// moves an entire old packet, even though the hook hears no
		// LostPacket for that move.
		if old.abandoned || start != old.start || old.end < end {
			self.failLocked()
			return
		}
		if old.packet >= 0 && old.packet != packet {
			self.lostLocked(old.packet)
		}
		if old.end == end {
			old.packet = packet
			old.fin = frame.Fin
		} else {
			old.start = end
			self.byteCount -= frame.Length
			self.addFrameLocked(quicSendFlightFrame{stream: frame.StreamID, start: start, end: end, packet: packet})
		}
		return
	}
	abandoned := false
	if writer := self.writerLocked(frame.StreamID); writer != nil {
		abandoned = writer.reset
		if writer.pending > 0 {
			writer.pending--
			self.pending--
		}
	}
	self.addFrameLocked(quicSendFlightFrame{stream: frame.StreamID, start: start, end: end, packet: packet, fin: frame.Fin, abandoned: abandoned})
}

// A 1-RTT packet sent (the hook hears only 1-RTT packets).
func (self *quicSendFlight) sent(packet *quic.SendFlightPacket) {
	self.mutex.Lock()
	if self.closed {
		self.mutex.Unlock()
		return
	}
	if self.ptoProbes > 0 {
		self.ptoPending = true
		self.ptoBefore = self.packetCountLocked()
		self.ptoPacket = packet.PacketNumber
	}
	ackEliciting := false
	for i := range packet.Frames {
		frame := &packet.Frames[i]
		switch frame.Type {
		case quic.SendFlightAckFrame, quic.SendFlightConnectionCloseFrame:
		case quic.SendFlightStreamFrame:
			ackEliciting = true
			self.sentFrameLocked(packet.PacketNumber, frame)
		case quic.SendFlightDatagramFrame:
			ackEliciting = true
			self.sentDatagramLocked(packet.PacketNumber, frame.Length)
		case quic.SendFlightResetStreamFrame:
			ackEliciting = true
			self.sentResetLocked(packet.PacketNumber, frame.StreamID, frame.ReliableSize)
		default:
			ackEliciting = true
		}
	}
	// PMTU probes contain only PING and exceed the currently validated MTU.
	// They are explicitly not outstanding in quic-go's PTO ordering.
	if len(packet.Frames) == 1 && self.mtu > 0 && packet.Length > self.mtu &&
		packet.Frames[0].Type == quic.SendFlightPingFrame {
		ackEliciting = false
	}
	if ackEliciting {
		if self.ptoProbes > 0 {
			self.ptoProbes--
		}
		added := false
		for i := range self.packets {
			if !self.packets[i].used {
				self.packets[i] = quicSendFlightPacket{packet: packet.PacketNumber, used: true}
				added = true
				break
			}
		}
		if !added {
			self.failLocked()
		}
	} else if self.ptoPending {
		// An ACK-only probe has no metrics update of its sending. Its
		// silently discarded roots cannot be correlated from the hook's calls.
		// Retain their charges and end this generation instead of guessing.
		self.ptoPending = false
		self.failLocked()
	}
	self.signalLocked()
	self.mutex.Unlock()
	self.cancelFailedWriters()
}

// A 1-RTT packet received: its ACK and STOP_SENDING frames, in order.
func (self *quicSendFlight) received(packet *quic.SendFlightPacket) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for i := range packet.Frames {
		frame := &packet.Frames[i]
		if frame.Type == quic.SendFlightStopSendingFrame {
			self.stoppedLocked(frame.StreamID)
			continue
		}
		if frame.Type != quic.SendFlightAckFrame {
			continue
		}
		for _, r := range frame.AckRanges {
			for _, writer := range self.writers {
				if writer != nil && writer.resetPacket >= 0 && int64(r.Smallest) <= writer.resetPacket && writer.resetPacket <= int64(r.Largest) {
					writer.resetAcked = true
					writer.resetPacket = -1
				}
			}
			for i := range self.frames {
				f := &self.frames[i]
				if f.used && f.packet >= 0 && int64(r.Smallest) <= f.packet && f.packet <= int64(r.Largest) {
					if f.fin {
						self.ackedFin = max(self.ackedFin, f.stream)
						if writer := self.writerLocked(f.stream); writer != nil {
							writer.finAcked = true
						}
					}
					self.releaseFrameLocked(i)
				}
			}
			for i := range self.packets {
				p := &self.packets[i]
				if p.used && int64(r.Smallest) <= p.packet && p.packet <= int64(r.Largest) {
					p.used = false
				}
			}
		}
	}
	self.signalLocked()
}

// A 1-RTT packet lost.
func (self *quicSendFlight) lost(packetNumber int64) {
	self.mutex.Lock()
	self.lostLocked(packetNumber)
	self.mutex.Unlock()
}

// The 1-RTT probe timeout expired: quic-go sends two probes.
func (self *quicSendFlight) pto() {
	self.mutex.Lock()
	self.ptoProbes = 2
	self.mutex.Unlock()
}

func (self *quicSendFlight) packetCountLocked() int {
	count := 0
	for _, p := range self.packets {
		if p.used {
			count++
		}
	}
	return count
}

// QueueProbePacket does not report its ownership moves. After each probe,
// quic-go's SentPacket updates its metrics, and the hook hears the
// outstanding-packet count when it changed (MetricsUpdated). That count
// identifies exactly how many oldest packets were moved, including
// DATAGRAM-only packets discarded while searching for a retransmittable frame.
// An omitted / zero count is unchanged here: the just-sent probe means the
// actual outstanding count cannot be zero. Any subsequent call finalizes
// this unchanged case; on receive, PTOCountUpdated(0) precedes ACK metrics.
func (self *quicSendFlight) finishPto(packetsInFlight int) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if !self.ptoPending {
		return
	}
	self.ptoPending = false
	count := self.ptoBefore
	if packetsInFlight > 0 {
		count = packetsInFlight
	}
	if self.packetCountLocked() < count {
		self.failLocked()
		return
	}
	for self.packetCountLocked() > count {
		first := int64(-1)
		for _, p := range self.packets {
			if p.used && p.packet != self.ptoPacket && (first < 0 || p.packet < first) {
				first = p.packet
			}
		}
		if first < 0 {
			self.failLocked()
			return
		}
		self.lostLocked(first)
	}
}

type quicSendFlightWriter struct {
	flight   *quicSendFlight
	stream   quicSendFlightStream
	writeMu  sync.Mutex
	mutex    sync.Mutex
	deadline time.Time
	// Guarded by flight.mutex. Fixed per-writer state, not a growing stream
	// history; retirement waits for the terminal ACK and every retained root.
	pending     int
	finAcked    bool
	reset       bool
	resetAcked  bool
	resetPacket int64
	// admit as a func value, made once with the writer: a method value passed
	// on for each write is a closure the runtime allocates
	admitFunc func(int) int
}

func (self *quicSendFlightWriter) writeDeadline() time.Time {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.deadline
}

func (self *quicSendFlightWriter) SetWriteDeadline(deadline time.Time) error {
	self.mutex.Lock()
	self.deadline = deadline
	self.mutex.Unlock()
	self.flight.mutex.Lock()
	self.flight.signalLocked()
	self.flight.mutex.Unlock()
	return self.stream.SetWriteDeadline(deadline)
}

func (self *quicSendFlightWriter) Write(b []byte) (int, error) {
	self.writeMu.Lock()
	defer self.writeMu.Unlock()
	var written int
	for len(b) > 0 {
		if err := self.flight.wait(self.stream.Context(), false, self.writeDeadline); err != nil {
			return written, err
		}
		chunk := b[:min(len(b), quicSendFlightChunk)]
		var n int
		var err error
		if stream, ok := self.stream.(interface {
			WriteWithLimit([]byte, func(int) int) (int, error)
		}); ok {
			n, err = stream.WriteWithLimit(chunk, self.admitFunc)
		} else {
			n, err = self.stream.Write(chunk)
		}
		written += n
		b = b[n:]
		if errors.Is(err, quic.ErrWriteLimitReached) {
			continue
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// The limit of a write: admits one root, of up to maxBytes, while the flight
// has credit; quic-go calls it as it buffers the write.
func (self *quicSendFlightWriter) admit(maxBytes int) int {
	self.flight.mutex.Lock()
	defer self.flight.mutex.Unlock()
	if self.flight.closed || self.flight.err != nil ||
		self.flight.frameCount+self.flight.pending >= self.flight.limits.writeLimit() {
		return 0
	}
	self.flight.pending++
	self.pending++
	return maxBytes
}

// The flight's quic.SendFlightHook. Each call first finalizes a pending probe
// timeout (finishPto), as any later call does, then applies its own, then
// cancels the writers of a failed flight.
type quicSendFlightHook struct {
	flight *quicSendFlight
}

var _ quic.SendFlightHook = (*quicSendFlightHook)(nil)

// quic.SendFlightHook
func (self *quicSendFlightHook) SentPacket(packet *quic.SendFlightPacket) {
	self.flight.finishPto(0)
	self.flight.sent(packet)
	self.flight.cancelFailedWriters()
}

// quic.SendFlightHook
func (self *quicSendFlightHook) ReceivedPacket(packet *quic.SendFlightPacket) {
	self.flight.finishPto(0)
	self.flight.received(packet)
	self.flight.cancelFailedWriters()
}

// quic.SendFlightHook
func (self *quicSendFlightHook) LostPacket(packetNumber int64) {
	self.flight.finishPto(0)
	self.flight.lost(packetNumber)
	self.flight.cancelFailedWriters()
}

// quic.SendFlightHook
func (self *quicSendFlightHook) LossTimerUpdated(ptoExpired bool) {
	self.flight.finishPto(0)
	if ptoExpired {
		self.flight.pto()
	}
	self.flight.cancelFailedWriters()
}

// quic.SendFlightHook
func (self *quicSendFlightHook) PTOCountUpdated(ptoCount uint32) {
	self.flight.finishPto(0)
	if ptoCount == 0 {
		self.flight.mutex.Lock()
		self.flight.ptoProbes = 0
		self.flight.mutex.Unlock()
	}
	self.flight.cancelFailedWriters()
}

// quic.SendFlightHook
func (self *quicSendFlightHook) MetricsUpdated(packetsInFlight int) {
	self.flight.finishPto(packetsInFlight)
	self.flight.cancelFailedWriters()
}

// quic.SendFlightHook
func (self *quicSendFlightHook) MTUUpdated(mtu int) {
	self.flight.finishPto(0)
	self.flight.mutex.Lock()
	self.flight.mtu = mtu
	self.flight.mutex.Unlock()
	self.flight.cancelFailedWriters()
}

// quic.SendFlightHook
func (self *quicSendFlightHook) Closed() {
	self.flight.finishPto(0)
	self.flight.close()
	self.flight.cancelFailedWriters()
}

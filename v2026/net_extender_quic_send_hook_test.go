package connect

// The send flight hears its connection from quic-go's send flight hook
// (quic.SendFlightHook) instead of the connection's qlog events, which it read
// before 2026-12-18 (owner 2026-12-18: "Build it"). These tests hold the hook
// to the qlog path: one flight is fed by each, on one connection, and they
// must release the same retained bytes at the same points.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/qlog"
	"github.com/urnetwork/quic-go/v2026/qlogwriter"
	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
)

// The qlog path: a flight fed by a qlog trace of its connection, as
// installQuicSendFlightWithLimits fed it before the hook. Every event then
// canceled the writers of a failed flight. qlog doesn't record the packets a
// probe timeout moved, so the hook tells this flight of them too.
type quicSendFlightQlogTrace struct {
	flight *quicSendFlight
	// told of each event the hook mirrors, before the flight applies it
	before func()
}

// qlogwriter.Trace
func (self *quicSendFlightQlogTrace) SupportsSchemas(schema string) bool {
	return schema == qlog.EventSchema
}

// qlogwriter.Trace
func (self *quicSendFlightQlogTrace) AddProducer() qlogwriter.Recorder {
	return self
}

// qlogwriter.Recorder
func (self *quicSendFlightQlogTrace) Close() error {
	return nil
}

// The flight's form of a qlog packet's frames.
func quicSendFlightQlogFrames(frames []qlog.Frame) []quic.SendFlightFrame {
	var flightFrames []quic.SendFlightFrame
	for _, frame := range frames {
		switch f := frame.Frame.(type) {
		case *qlog.AckFrame:
			ack := quic.SendFlightFrame{Type: quic.SendFlightAckFrame}
			for _, r := range f.AckRanges {
				ack.AckRanges = append(ack.AckRanges, quic.SendFlightAckRange{Smallest: int64(r.Smallest), Largest: int64(r.Largest)})
			}
			flightFrames = append(flightFrames, ack)
		case *qlog.ConnectionCloseFrame:
			flightFrames = append(flightFrames, quic.SendFlightFrame{Type: quic.SendFlightConnectionCloseFrame})
		case *qlog.PingFrame:
			flightFrames = append(flightFrames, quic.SendFlightFrame{Type: quic.SendFlightPingFrame})
		case *qlog.StreamFrame:
			flightFrames = append(flightFrames, flightStream(f.StreamID, f.Offset, f.Length, f.Fin))
		case *qlog.DatagramFrame:
			flightFrames = append(flightFrames, flightDatagram(f.Length))
		case *qlog.ResetStreamFrame:
			flightFrames = append(flightFrames, quic.SendFlightFrame{Type: quic.SendFlightResetStreamFrame, StreamID: f.StreamID, ReliableSize: int64(f.ReliableSize)})
		case *qlog.StopSendingFrame:
			flightFrames = append(flightFrames, quic.SendFlightFrame{Type: quic.SendFlightStopSendingFrame, StreamID: f.StreamID})
		default:
			flightFrames = append(flightFrames, quic.SendFlightFrame{Type: quic.SendFlightOtherFrame})
		}
	}
	return flightFrames
}

// qlogwriter.Recorder
func (self *quicSendFlightQlogTrace) RecordEvent(event qlogwriter.Event) {
	switch e := event.(type) {
	case qlog.PacketSent:
		if e.Header.PacketType == qlog.PacketType1RTT {
			self.before()
		}
	case qlog.PacketReceived:
		if e.Header.PacketType == qlog.PacketType1RTT {
			self.before()
		}
	case qlog.PacketLost:
		if e.Header.PacketType == qlog.PacketType1RTT {
			self.before()
		}
	case qlog.MTUUpdated, qlog.ConnectionClosed:
		self.before()
	}
	switch e := event.(type) {
	case qlog.PacketSent:
		if e.Header.PacketType == qlog.PacketType1RTT {
			self.flight.sent(&quic.SendFlightPacket{PacketNumber: int64(e.Header.PacketNumber), Length: e.Raw.Length, Frames: quicSendFlightQlogFrames(e.Frames)})
		}
	case qlog.PacketReceived:
		if e.Header.PacketType == qlog.PacketType1RTT {
			self.flight.received(&quic.SendFlightPacket{PacketNumber: int64(e.Header.PacketNumber), Length: e.Raw.Length, Frames: quicSendFlightQlogFrames(e.Frames)})
		}
	case qlog.PacketLost:
		if e.Header.PacketType == qlog.PacketType1RTT {
			self.flight.lost(int64(e.Header.PacketNumber))
		}
	case qlog.MTUUpdated:
		self.flight.mutex.Lock()
		self.flight.mtu = e.Value
		self.flight.mutex.Unlock()
	case qlog.ConnectionClosed:
		self.flight.close()
	}
	self.flight.cancelFailedWriters()
}

// Everything of a flight that decides what it retains and releases, its
// tables slot by slot.
func (self *quicSendFlight) equivalenceState() string {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "frames=%d/%d bytes=%d/%d pending=%d datagrams=%d/%d order=%d mtu=%d latest=%d fin=%d closed=%t failed=%t",
		self.frameCount, self.peakFrames, self.byteCount, self.peakBytes, self.pending,
		self.datagrams, self.datagramBytes, self.datagramOrder, self.mtu,
		self.latestStream, self.ackedFin, self.closed, self.err != nil)
	for i, frame := range self.frames {
		if frame.used {
			fmt.Fprintf(&b, " f%d=%+v", i, frame)
		}
	}
	for i, packet := range self.packets {
		if packet.used {
			fmt.Fprintf(&b, " p%d=%d", i, packet.packet)
		}
	}
	for i, writer := range self.writers {
		if writer != nil {
			fmt.Fprintf(&b, " w%d=%d/%d/%t/%t/%t/%d", i, writer.stream.StreamID(), writer.pending,
				writer.finAcked, writer.reset, writer.resetAcked, writer.resetPacket)
		}
	}
	return b.String()
}

// What a flight retains.
func (self *quicSendFlight) retainedByteCount() int64 {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.byteCount + self.datagramBytes
}

// One connection's flights, the hook's and the qlog path's, compared each
// time the hook is called. Each event the hook mirrors reaches the qlog path
// first, at the same point of quic-go, and its hook call right after (quic-go
// TestUrnetworkSendFlightHookHearsWhatQlogRecords), so at each hook call both
// flights have heard the same. stateLock is held from such an event to its
// hook call, and by the application's operations on both flights, so neither
// lands between the two.
type quicSendFlightEquivalence struct {
	stateLock  sync.Mutex
	held       bool
	hookFlight *quicSendFlight
	qlogFlight *quicSendFlight

	comparisons int
	mismatches  []string
	// the hook's calls, and the bytes each kind of call released
	calls    map[string]int
	released map[string]int64
}

// Before an event the hook mirrors reaches the qlog path; on the run loop.
func (self *quicSendFlightEquivalence) beforeQlog() {
	if self.held {
		self.mismatches = append(self.mismatches, "a qlog event had no hook call")
		return
	}
	self.stateLock.Lock()
	self.held = true
}

// Applies a hook call to the hook's flight and compares the flights; on the
// run loop.
func (self *quicSendFlightEquivalence) hookCall(kind string, apply func()) {
	if !self.held {
		self.stateLock.Lock()
		self.mismatches = append(self.mismatches, "a hook call ("+kind+") had no qlog event")
	}
	defer func() {
		self.held = false
		self.stateLock.Unlock()
	}()
	before := self.hookFlight.retainedByteCount()
	apply()
	after := self.hookFlight.retainedByteCount()
	self.calls[kind]++
	if after < before {
		self.released[kind] += before - after
	}
	self.comparisons++
	hookState := self.hookFlight.equivalenceState()
	qlogState := self.qlogFlight.equivalenceState()
	if hookState != qlogState && len(self.mismatches) < 8 {
		self.mismatches = append(self.mismatches, fmt.Sprintf("after %s call %d:\n hook %s\n qlog %s", kind, self.comparisons, hookState, qlogState))
	}
}

// The hook of the connection, the flight's own (quicSendFlightHook) with the
// comparison after each call.
type quicSendFlightEquivalenceHook struct {
	hook        *quicSendFlightHook
	equivalence *quicSendFlightEquivalence
}

func (self *quicSendFlightEquivalenceHook) SentPacket(packet *quic.SendFlightPacket) {
	self.equivalence.hookCall("sent", func() { self.hook.SentPacket(packet) })
}

func (self *quicSendFlightEquivalenceHook) ReceivedPacket(packet *quic.SendFlightPacket) {
	self.equivalence.hookCall("received", func() { self.hook.ReceivedPacket(packet) })
}

func (self *quicSendFlightEquivalenceHook) LostPacket(packetNumber int64) {
	self.equivalence.hookCall("lost", func() { self.hook.LostPacket(packetNumber) })
}

func (self *quicSendFlightEquivalenceHook) MovedPacket(packetNumber int64) {
	self.equivalence.beforeQlog()
	self.equivalence.qlogFlight.lost(packetNumber)
	self.equivalence.hookCall("moved", func() { self.hook.MovedPacket(packetNumber) })
}

func (self *quicSendFlightEquivalenceHook) MTUUpdated(mtu int) {
	self.equivalence.hookCall("mtu", func() { self.hook.MTUUpdated(mtu) })
}

func (self *quicSendFlightEquivalenceHook) Closed() {
	self.equivalence.hookCall("closed", func() { self.hook.Closed() })
}

// Drops the client's packets as the test's phase says.
type quicSendFlightEquivalenceRouter struct {
	simnet.PerfectRouter
	client  net.Addr
	phase   atomic.Int32
	dropped atomic.Int32
}

const (
	quicSendFlightEquivalenceDeliver = iota
	// the first packet of a DATAGRAM or more
	quicSendFlightEquivalenceDropDatagram
	// the first two packets of a full STREAM frame
	quicSendFlightEquivalenceDropStream
	// every packet
	quicSendFlightEquivalenceBlackhole
)

func (self *quicSendFlightEquivalenceRouter) SendPacket(p simnet.Packet) error {
	if p.From.String() == self.client.String() {
		switch self.phase.Load() {
		case quicSendFlightEquivalenceDropDatagram:
			if 400 < len(p.Data) && self.dropped.Add(1) <= 1 {
				return nil
			}
		case quicSendFlightEquivalenceDropStream:
			if 1000 < len(p.Data) && self.dropped.Add(1) <= 2 {
				return nil
			}
		case quicSendFlightEquivalenceBlackhole:
			return nil
		}
	}
	return self.PerfectRouter.SendPacket(p)
}

func (self *quicSendFlightEquivalenceRouter) setPhase(phase int32) {
	self.dropped.Store(0)
	self.phase.Store(phase)
}

// On one connection over a simulated network, with the iOS 32/32 window
// carrier's flight limits, a flight fed by the send flight hook and a flight
// fed by the connection's qlog events, as the send flight was fed before,
// are the same after every hook call: they retain and release the same
// STREAM and DATAGRAM roots at the same points. The network drops, in turn,
// a DATAGRAM packet (lost by the later ones' ACKs), two STREAM packets (lost,
// retransmitted, acknowledged), and every packet of the client for two
// seconds (probe timeouts whose probes discard DATAGRAM-only packets); a
// stream is reset and another stopped by the peer.
func TestQuicSendFlightHookReleasesWhatTheQlogPathReleases(t *testing.T) {
	limits := memoryBoundScratchTransportIosSettings(t).h3SendFlightLimits()
	synctest.Test(t, func(t *testing.T) {
		equivalence := &quicSendFlightEquivalence{calls: map[string]int{}, released: map[string]int64{}}
		config := &quic.Config{EnableDatagrams: true, MaxIdleTimeout: time.Minute}
		installQuicSendFlightWithLimits(config, limits)
		installHook := config.SendFlightHook
		config.SendFlightHook = func(ctx context.Context, isClient bool, id quic.ConnectionID) quic.SendFlightHook {
			hook := installHook(ctx, isClient, id).(*quicSendFlightHook)
			equivalence.hookFlight = hook.flight
			return &quicSendFlightEquivalenceHook{hook: hook, equivalence: equivalence}
		}
		config.Tracer = func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace {
			flight := newQuicSendFlightWithLimits(limits)
			flight.mtu = max(1200, int(config.InitialPacketSize))
			equivalence.qlogFlight = flight
			return &quicSendFlightQlogTrace{flight: flight, before: equivalence.beforeQlog}
		}

		clientAddr := &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9001}
		router := &quicSendFlightEquivalenceRouter{client: clientAddr}
		network := &simnet.Simnet{Router: router}
		linkSettings := simnet.NodeBiDiLinkSettings{Latency: 10 * time.Millisecond}
		clientPacketConn := network.NewEndpoint(clientAddr, linkSettings)
		serverPacketConn := network.NewEndpoint(&net.UDPAddr{IP: net.ParseIP("192.0.2.2"), Port: 9002}, linkSettings)
		if err := network.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			clientPacketConn.Close()
			serverPacketConn.Close()
			network.Close()
		}()

		// the certificate is made in the bubble, valid at its clock
		certPem, keyPem, err := selfSign([]string{"192.0.2.2"}, "send-flight-hook", time.Hour, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := tls.X509KeyPair(certPem, keyPem)
		if err != nil {
			t.Fatal(err)
		}
		const alpn = "send-flight-hook"
		listener, err := quic.Listen(serverPacketConn, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{alpn}}, &quic.Config{EnableDatagrams: true, MaxIdleTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		conn, err := quic.Dial(ctx, clientPacketConn, serverPacketConn.LocalAddr(), &tls.Config{
			InsecureSkipVerify: true, // only this simulated network's fixture
			NextProtos:         []string{alpn},
		}, config)
		if err != nil {
			t.Fatal(err)
		}
		serverConn, err := listener.Accept(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// the server reads each stream whole, and stops one marked 's'
		streamRead := make(chan int64, 8)
		go func() {
			for {
				stream, err := serverConn.AcceptStream(ctx)
				if err != nil {
					return
				}
				go func() {
					marker := make([]byte, 1)
					if _, err := io.ReadFull(stream, marker); err != nil {
						return
					}
					if marker[0] == 's' {
						stream.CancelRead(2)
						return
					}
					if n, err := io.Copy(io.Discard, stream); err == nil {
						streamRead <- n + 1
					}
				}()
			}
		}()
		go func() {
			for {
				if _, err := serverConn.ReceiveDatagram(ctx); err != nil {
					return
				}
			}
		}()

		// a DATAGRAM admitted on both flights, as trySendDatagram admits it
		// before quic-go copies it
		sendDatagram := func() {
			equivalence.stateLock.Lock()
			locked := true
			err := equivalence.hookFlight.trySendDatagram(func(b []byte) error {
				if err := equivalence.qlogFlight.trySendDatagram(func([]byte) error { return nil }, b); err != nil {
					equivalence.mismatches = append(equivalence.mismatches, "the qlog path's flight refused a DATAGRAM: "+err.Error())
				}
				locked = false
				equivalence.stateLock.Unlock()
				return conn.SendDatagram(b)
			}, make([]byte, 500))
			if locked {
				equivalence.stateLock.Unlock()
			}
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		// a stream whose writes both flights admit, as quicSendFlightWriter
		// admits them, as quic-go packetizes them
		openStream := func(marker byte) (*quic.Stream, func(int)) {
			stream, err := conn.OpenStreamSync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// registered on both flights as one step: a packet sent between the
			// two would compare a flight that has the writer with one that has not
			equivalence.stateLock.Lock()
			hookWriter := equivalence.hookFlight.newWriter(stream)
			qlogWriter := equivalence.qlogFlight.newWriter(stream)
			equivalence.stateLock.Unlock()
			limit := func(maxBytes int) int {
				equivalence.stateLock.Lock()
				defer equivalence.stateLock.Unlock()
				admitted := hookWriter.admit(maxBytes)
				if 0 < admitted && qlogWriter.admit(maxBytes) != admitted {
					equivalence.mismatches = append(equivalence.mismatches, "the qlog path's flight refused a root")
				}
				return admitted
			}
			write := func(byteCount int) {
				data := make([]byte, byteCount)
				data[0] = marker
				for 0 < len(data) {
					n, err := stream.WriteWithLimit(data[:min(len(data), quicSendFlightChunk)], limit)
					data = data[n:]
					if errors.Is(err, quic.ErrWriteLimitReached) {
						if err := equivalence.hookFlight.wait(ctx, false, nil); err != nil {
							t.Fatal(err)
						}
						continue
					}
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			return stream, write
		}
		readWhole := func(byteCount int) {
			select {
			case n := <-streamRead:
				if n != int64(byteCount) {
					t.Fatalf("the server read %d bytes, want %d", n, byteCount)
				}
			case <-ctx.Done():
				t.Fatal("the server did not read the stream")
			}
		}

		// a DATAGRAM packet lost: the later ones' ACKs find it lost
		router.setPhase(quicSendFlightEquivalenceDropDatagram)
		for range 5 {
			sendDatagram()
		}
		time.Sleep(time.Second)
		// two STREAM packets lost, retransmitted and acknowledged
		router.setPhase(quicSendFlightEquivalenceDropStream)
		stream, write := openStream('d')
		write(20 * 1024)
		stream.Close()
		readWhole(20 * 1024)
		router.setPhase(quicSendFlightEquivalenceDeliver)
		// a stream reset, and one the server stops
		stream, write = openStream('r')
		write(3 * 1024)
		stream.CancelWrite(1)
		stream, write = openStream('s')
		write(2 * 1024)
		select {
		case <-stream.Context().Done():
		case <-ctx.Done():
			t.Fatal("the server's STOP_SENDING did not arrive")
		}
		time.Sleep(time.Second)
		// the client blackholed: DATAGRAM-only packets, then STREAM data,
		// probed for until the path comes back
		router.setPhase(quicSendFlightEquivalenceBlackhole)
		for range 2 {
			sendDatagram()
		}
		stream, write = openStream('b')
		write(4 * 1024)
		stream.Close()
		time.Sleep(2 * time.Second)
		router.setPhase(quicSendFlightEquivalenceDeliver)
		readWhole(4 * 1024)
		time.Sleep(time.Second)

		conn.CloseWithError(0, "")
		select {
		case <-serverConn.Context().Done():
		case <-ctx.Done():
			t.Fatal("the server did not see the close")
		}
		synctest.Wait()

		equivalence.stateLock.Lock()
		defer equivalence.stateLock.Unlock()
		t.Logf("%d comparisons; calls %v; bytes released by kind %v",
			equivalence.comparisons, equivalence.calls, equivalence.released)
		for _, mismatch := range equivalence.mismatches {
			t.Error(mismatch)
		}
		for _, kind := range []string{"sent", "received", "lost", "moved", "closed"} {
			if equivalence.calls[kind] == 0 {
				t.Errorf("the connection made no %s call", kind)
			}
		}
		if equivalence.released["received"] == 0 || equivalence.released["lost"] == 0 || equivalence.released["moved"] == 0 {
			t.Errorf("the run did not release retained bytes on an ACK, a loss and a probe timeout: %v", equivalence.released)
		}
	})
}

// A connection's hook that stalls the run loop once, as a process that gets
// no CPU does, at the next packet the connection receives.
type quicSendFlightStallHook struct {
	quic.SendFlightHook
	stall atomic.Int64
}

func (self *quicSendFlightStallHook) ReceivedPacket(packet *quic.SendFlightPacket) {
	self.SendFlightHook.ReceivedPacket(packet)
	time.Sleep(time.Duration(self.stall.Swap(0)))
}

// A phone's carrier sends a DATAGRAM, which the path loses, receives one, and
// stalls until both its probe timeout and the ACK it owes are due. The probe
// timeout drops the lost DATAGRAM, all that was outstanding, so its first probe
// holds only the ACK. The connection lives on, the flight retains nothing of
// the DATAGRAM, and the next one goes each way. The flight could not tell what
// such a probe had moved, and closed the connection, with what the carrier was
// sending.
func TestQuicSendFlightOutlivesAProbeThatHoldsOnlyAnAck(t *testing.T) {
	limits := memoryBoundScratchTransportIosSettings(t).h3SendFlightLimits()
	synctest.Test(t, func(t *testing.T) {
		config := &quic.Config{EnableDatagrams: true, MaxIdleTimeout: time.Minute, DisablePathMTUDiscovery: true}
		installQuicSendFlightWithLimits(config, limits)
		installHook := config.SendFlightHook
		var flight *quicSendFlight
		var stallHook *quicSendFlightStallHook
		config.SendFlightHook = func(ctx context.Context, isClient bool, id quic.ConnectionID) quic.SendFlightHook {
			hook := installHook(ctx, isClient, id).(*quicSendFlightHook)
			flight = hook.flight
			stallHook = &quicSendFlightStallHook{SendFlightHook: hook}
			return stallHook
		}

		clientAddr := &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9001}
		router := &quicSendFlightEquivalenceRouter{client: clientAddr}
		network := &simnet.Simnet{Router: router}
		linkSettings := simnet.NodeBiDiLinkSettings{Latency: 10 * time.Millisecond}
		clientPacketConn := network.NewEndpoint(clientAddr, linkSettings)
		serverPacketConn := network.NewEndpoint(&net.UDPAddr{IP: net.ParseIP("192.0.2.2"), Port: 9002}, linkSettings)
		if err := network.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			clientPacketConn.Close()
			serverPacketConn.Close()
			network.Close()
		}()

		// the certificate is made in the bubble, valid at its clock
		certPem, keyPem, err := selfSign([]string{"192.0.2.2"}, "send-flight-probe", time.Hour, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := tls.X509KeyPair(certPem, keyPem)
		if err != nil {
			t.Fatal(err)
		}
		const alpn = "send-flight-probe"
		listener, err := quic.Listen(serverPacketConn, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{alpn}}, &quic.Config{EnableDatagrams: true, MaxIdleTimeout: time.Minute, DisablePathMTUDiscovery: true})
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		conn, err := quic.Dial(ctx, clientPacketConn, serverPacketConn.LocalAddr(), &tls.Config{
			InsecureSkipVerify: true, // only this simulated network's fixture
			NextProtos:         []string{alpn},
		}, config)
		if err != nil {
			t.Fatal(err)
		}
		flight.bind(conn)
		serverConn, err := listener.Accept(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			conn.CloseWithError(0, "")
			<-serverConn.Context().Done()
		}()
		// the handshake's packets are acknowledged
		time.Sleep(time.Second)

		sendDatagram := func() {
			t.Helper()
			if err := flight.trySendDatagram(conn.SendDatagram, make([]byte, 500)); err != nil {
				t.Fatalf("send: %v", err)
			}
			synctest.Wait()
		}
		receiveDatagram := func() {
			t.Helper()
			if err := serverConn.SendDatagram(make([]byte, 500)); err != nil {
				t.Fatalf("the server's send: %v", err)
			}
			if _, err := conn.ReceiveDatagram(ctx); err != nil {
				t.Fatalf("receive: %v", err)
			}
		}
		requireRetainsNothing := func() {
			t.Helper()
			time.Sleep(time.Second)
			synctest.Wait()
			if err := context.Cause(conn.Context()); err != nil {
				t.Fatalf("the connection closed: %v", err)
			}
			if got := flight.snapshot(); got.Failed || got.Closed || got.DatagramFrames != 0 || got.DatagramBytes != 0 {
				t.Fatalf("the flight is %+v, want it to retain nothing", got)
			}
		}

		router.setPhase(quicSendFlightEquivalenceDropDatagram)
		sendDatagram()
		stallHook.stall.Store(int64(500 * time.Millisecond))
		receiveDatagram()
		requireRetainsNothing()

		sendDatagram()
		if _, err := serverConn.ReceiveDatagram(ctx); err != nil {
			t.Fatalf("the server's receive: %v", err)
		}
		receiveDatagram()
		requireRetainsNothing()
	})
}

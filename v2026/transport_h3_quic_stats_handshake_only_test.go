package connect

// The default QUIC packet stats of the platform's h3 carriers record each
// connection's handshake only (H3QuicPacketStats.HandshakeOnly). quic-go
// builds every event of a traced connection before a recorder sees it, so a
// collector that recorded the connection's whole life cost a live carrier
// about 3.3 KiB of qlog events a message round trip on its stream lane, for
// counters that nothing but tests and benchmarks reads. What the client does
// read, the handshake's packet counts and the dial's receive clock, is
// recorded as before.
//
// A carrier with retained byte accounting (targets through 32 MiB, the
// phones') runs a send flight for its connection's whole life
// (installQuicSendFlightWithLimits), which releases the STREAM and DATAGRAM
// roots it retains by the acknowledgements, losses and probe timeouts it
// hears from quic-go's send flight hook, which builds no event; the tests
// here measure the defaults' carriers, without it, and
// transport_h3_send_flight_hook_test.go the iOS carrier, with it.

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
)

// What a live h3 carrier allocates a message round trip, and how much of it
// is qlog's: the events, frames and records quic-go builds for a traced
// connection, and what the stats' recorder does with them.
type h3QlogMessageAllocation struct {
	byteCount       float64
	objectCount     float64
	qlogByteCount   float64
	qlogObjectCount float64
	// what the collector counted over the measured round trips
	sentPacketCount     uint64
	receivedPacketCount uint64
	// what it counted before them: the connection's handshake
	handshake H3QuicPacketStatsSnapshot
}

// The round trips a measure averages over.
const h3QlogMessageCount = 256

// The lines of the source files a stack passes through, read once each.
type h3QlogSourceLines struct {
	files map[string][]string
}

func (self *h3QlogSourceLines) line(t *testing.T, file string, line int) string {
	t.Helper()
	lines, ok := self.files[file]
	if !ok {
		f, err := os.Open(file)
		if err != nil {
			t.Fatalf("read the source of an allocation's stack: %v", err)
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			lines = append(lines, scanner.Text())
		}
		f.Close()
		if err := scanner.Err(); err != nil {
			t.Fatalf("read the source of an allocation's stack: %v", err)
		}
		self.files[file] = lines
	}
	if line < 1 || len(lines) < line {
		return ""
	}
	return lines[line-1]
}

// Whether an allocation is qlog's: a frame of its stack in quic-go is on a
// line that names qlog (it builds a qlog event, frame or record, or calls
// what builds one, as `c.qlogger.RecordEvent(qlog.PacketSent{...})`,
// `make([]qlog.Frame, 0, n)`, `toQlogFrame(f)` or `h.qlogMetricsUpdated()`
// do), or the stats' own recorder or trace made it. A line only reads qlog's
// names where quic-go traces, and quic-go traces only a connection with a
// recorder, so with none the count is zero.
func (self *h3QlogSourceLines) qlog(t *testing.T, stack []uintptr) bool {
	t.Helper()
	frames := runtime.CallersFrames(stack)
	for {
		frame, more := frames.Next()
		switch {
		case strings.Contains(frame.Function, "connect.(*h3QuicPacketStats"):
			return true
		case strings.HasPrefix(frame.Function, "github.com/urnetwork/quic-go/v2026"):
			if strings.Contains(strings.ToLower(self.line(t, frame.File, frame.Line)), "qlog") {
				return true
			}
		}
		if !more {
			return false
		}
	}
}

// The qlog bytes and objects the process has allocated, by the memory profile
// as of its last collection.
func (self *h3QlogSourceLines) allocated(t *testing.T) (byteCount int64, objectCount int64) {
	t.Helper()
	runtime.GC()
	runtime.GC()
	n, _ := runtime.MemProfile(nil, true)
	records := make([]runtime.MemProfileRecord, n+1024)
	n, ok := runtime.MemProfile(records, true)
	if !ok {
		t.Fatalf("the memory profile outgrew %d records", len(records))
	}
	for _, record := range records[:n] {
		if self.qlog(t, record.Stack()) {
			byteCount += record.AllocBytes
			objectCount += record.AllocObjects
		}
	}
	return
}

// The settings of an h3 carrier with connect's defaults, which have no
// retained byte accounting, for the scratch transport's peer.
func h3QlogDefaultSettings(t *testing.T) *PlatformTransportSettings {
	t.Helper()
	settings := testingDefaultPlatformTransportSettings()
	settings.Log = NewNoopLogger()
	if settings.h3RetainedByteAccounting {
		t.Fatal("the default settings have retained byte accounting")
	}
	return settings
}

// Measures the message round trips of a live h3 carrier of the settings to
// the scratch transport's peer (testMemoryBoundScratchTransportFrameAllocation's
// carrier and peer), on the lane of the reliability: all it allocates, every
// allocation in the memory profile, and the part that is qlog's. Call in a
// fresh process.
func measureH3QlogMessageAllocation(t *testing.T, settings *PlatformTransportSettings, payloadByteCount int, reliability CarrierReliability) h3QlogMessageAllocation {
	t.Helper()
	return measureH3QlogMessageAllocationWithWindow(t, settings, payloadByteCount, reliability, nil, nil)
}

// measureH3QlogMessageAllocation, calling beforeWindow and afterWindow, when
// set, at the measured round trips' start and end, for a measure of its own.
func measureH3QlogMessageAllocationWithWindow(t *testing.T, settings *PlatformTransportSettings, payloadByteCount int, reliability CarrierReliability, beforeWindow func(), afterWindow func()) h3QlogMessageAllocation {
	t.Helper()
	// every allocation profiled from here; the sampling interval drawn at the
	// previous rate is spent by the dial and the warm-up long before the
	// measured round trips
	previousRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	t.Cleanup(func() {
		runtime.MemProfileRate = previousRate
	})
	var wg sync.WaitGroup
	for range 4 * runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			garbage := [][]byte{}
			for range 2 * 1024 {
				garbage = append(garbage, make([]byte, 1024))
			}
			runtime.KeepAlive(garbage)
		}()
	}
	wg.Wait()

	peer := startMemoryBoundScratchTransportPeer(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	collector := settings.H3QuicPacketStats
	if collector == nil {
		t.Fatal("the settings have no QUIC packet stats")
	}
	sendRoutes := memoryBoundScratchTransportObserveRoutes(settings, 1)
	strategy, checks := memoryBoundScratchTransportStrategy(t, ctx, peer)
	defer strategy.Close()
	routes := NewRouteManagerWithLogger(ctx, "h3-qlog", NewNoopLogger())
	destination := DestinationId(NewId())
	writer := routes.OpenMultiRouteWriter(destination)
	defer routes.CloseMultiRouteWriter(writer)
	reader := routes.OpenMultiRouteReader(destination)
	defer routes.CloseMultiRouteReader(reader)
	carrierReader := reader.(transferCarrierMultiRouteReader)
	transport := newMemoryBoundScratchTransport(ctx, peer, strategy, routes, TransportModeH3, settings)
	defer transport.CloseAndWait(context.Background())
	select {
	case <-sendRoutes:
	case <-time.After(60 * time.Second):
		t.Fatal("the carrier did not connect")
	}
	memoryBoundScratchTransportWaitChecks(t, "connect", checks, 1)
	encoded := memoryBoundScratchTransportEncodedFrame(t, payloadByteCount)
	exchange := func() {
		if err := writer.Write(ctx, memoryBoundScratchTransportMessage(encoded), 30*time.Second); err != nil {
			t.Fatal(err)
		}
		received, disposition, err := carrierReader.readWithCarrier(ctx, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if len(received) != len(encoded) || disposition.reliability != reliability {
			t.Fatalf("received %d bytes on %+v, want %d on %v", len(received), disposition, len(encoded), reliability)
		}
		MessagePoolReturn(received)
		disposition.h1Credit.release()
	}
	// the first messages grow the pools and the connection's buffers
	for range 17 {
		exchange()
	}

	sources := &h3QlogSourceLines{files: map[string][]string{}}
	// the source files of the round trip's stacks read before the window
	sources.allocated(t)
	before := collector.Snapshot()
	qlogBeforeBytes, qlogBeforeObjects := sources.allocated(t)
	if beforeWindow != nil {
		beforeWindow()
	}
	runtime.GC()
	beforeBytes, beforeObjects := memoryBoundScratchTransportAllocated()
	for range h3QlogMessageCount {
		exchange()
	}
	afterBytes, afterObjects := memoryBoundScratchTransportAllocated()
	qlogAfterBytes, qlogAfterObjects := sources.allocated(t)
	if afterWindow != nil {
		afterWindow()
	}
	after := collector.Snapshot()
	return h3QlogMessageAllocation{
		byteCount:           float64(afterBytes-beforeBytes) / h3QlogMessageCount,
		objectCount:         float64(afterObjects-beforeObjects) / h3QlogMessageCount,
		qlogByteCount:       float64(qlogAfterBytes-qlogBeforeBytes) / h3QlogMessageCount,
		qlogObjectCount:     float64(qlogAfterObjects-qlogBeforeObjects) / h3QlogMessageCount,
		sentPacketCount:     after.SentPacketCount - before.SentPacketCount,
		receivedPacketCount: after.ReceivedPacketCount - before.ReceivedPacketCount,
		handshake:           before,
	}
}

// The default collector heard the carrier's handshake: its attempt, the
// packets each way, and its success.
func assertH3QlogHandshakeRecorded(t *testing.T, measure h3QlogMessageAllocation) {
	t.Helper()
	handshake := measure.handshake
	if handshake.HandshakeAttemptCount == 0 || handshake.HandshakeSuccessCount == 0 ||
		handshake.SentPacketCount == 0 || handshake.ReceivedPacketCount == 0 {
		t.Errorf("the collector did not hear the carrier's handshake: %+v", handshake)
	}
}

// A message each way on a live h3 carrier's stream lane, with the default
// settings: quic-go builds no qlog event for it, and the default collector
// counts none of its packets, as it records the connection's handshake only.
func TestH3StreamMessageRoundTripAllocatesNoQlogEventsByDefault(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	measure := measureH3QlogMessageAllocation(t, h3QlogDefaultSettings(t), 4096, CarrierReliabilityReliable)
	t.Logf("h3 stream message round trip: %.0f B and %.1f objects, %.0f B and %.1f objects of them qlog's; %d packets sent and %d received counted",
		measure.byteCount, measure.objectCount, measure.qlogByteCount, measure.qlogObjectCount, measure.sentPacketCount, measure.receivedPacketCount)
	assertH3QlogHandshakeRecorded(t, measure)
	if measure.qlogByteCount != 0 || measure.qlogObjectCount != 0 {
		t.Errorf("a stream message round trip allocates %.0f B (%.1f objects) of qlog events with the default settings, want none", measure.qlogByteCount, measure.qlogObjectCount)
	}
	if measure.sentPacketCount != 0 || measure.receivedPacketCount != 0 {
		t.Errorf("the default collector counted %d sent and %d received packets of an established connection, want none", measure.sentPacketCount, measure.receivedPacketCount)
	}
}

// A message each way on a live h3 carrier's DATAGRAM lane, with the default
// settings: no qlog event, as on the stream lane.
func TestH3DatagramMessageRoundTripAllocatesNoQlogEventsByDefault(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	measure := measureH3QlogMessageAllocation(t, h3QlogDefaultSettings(t), 500, CarrierReliabilityUnreliable)
	t.Logf("h3 DATAGRAM message round trip: %.0f B and %.1f objects, %.0f B and %.1f objects of them qlog's; %d packets sent and %d received counted",
		measure.byteCount, measure.objectCount, measure.qlogByteCount, measure.qlogObjectCount, measure.sentPacketCount, measure.receivedPacketCount)
	assertH3QlogHandshakeRecorded(t, measure)
	if measure.qlogByteCount != 0 || measure.qlogObjectCount != 0 {
		t.Errorf("a DATAGRAM message round trip allocates %.0f B (%.1f objects) of qlog events with the default settings, want none", measure.qlogByteCount, measure.qlogObjectCount)
	}
	if measure.sentPacketCount != 0 || measure.receivedPacketCount != 0 {
		t.Errorf("the default collector counted %d sent and %d received packets of an established connection, want none", measure.sentPacketCount, measure.receivedPacketCount)
	}
}

// The control: a collector that records the connection's whole life, as a
// diagnostic or benchmark supplies, counts the established connection's
// packets, and the qlog events quic-go builds for them are what the
// measure sees, at least a KiB a stream message round trip.
func TestH3MessageRoundTripQlogMeasureSeesALifetimeCollector(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	settings := h3QlogDefaultSettings(t)
	settings.H3QuicPacketStats = &H3QuicPacketStats{}
	measure := measureH3QlogMessageAllocation(t, settings, 4096, CarrierReliabilityReliable)
	t.Logf("h3 stream message round trip, lifetime collector: %.0f B and %.1f objects, %.0f B and %.1f objects of them qlog's; %d packets sent and %d received counted",
		measure.byteCount, measure.objectCount, measure.qlogByteCount, measure.qlogObjectCount, measure.sentPacketCount, measure.receivedPacketCount)
	if measure.qlogByteCount < 1024 {
		t.Errorf("a lifetime collector's stream message round trip allocates %.0f B of qlog events, want at least 1024", measure.qlogByteCount)
	}
	if measure.sentPacketCount < h3QlogMessageCount || measure.receivedPacketCount < h3QlogMessageCount {
		t.Errorf("a lifetime collector counted %d sent and %d received packets over %d round trips", measure.sentPacketCount, measure.receivedPacketCount, h3QlogMessageCount)
	}
}

// One QUIC connection to a loopback echo server, traced as the platform's h3
// dial traces it (tracerForAttempt, the attempt carrying the dial's receive
// clock): what the attempt, the clock and the collector have when the
// handshake completes, and what the collector counts once a message has gone
// each way on the established connection.
type h3QuicHandshakeTraced struct {
	attemptSent     uint64
	attemptReceived uint64
	outcome         quicHandshakeOutcome
	heard           bool
	handshake       H3QuicPacketStatsSnapshot
	established     H3QuicPacketStatsSnapshot
}

func traceH3QuicHandshake(t *testing.T, stats *H3QuicPacketStats) h3QuicHandshakeTraced {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	certPem, keyPem, err := selfSign([]string{"127.0.0.1"}, "h3-handshake-only", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	const alpn = "h3-handshake-only"
	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{alpn},
	}, &quic.Config{MaxIdleTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := listener.Accept(ctx)
		if err != nil {
			return
		}
		defer conn.CloseWithError(0, "")
		stream, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		io.Copy(stream, stream)
		stream.Close()
		select {
		case <-conn.Context().Done():
		case <-ctx.Done():
		}
	}()

	clock := newQuicDialReceiveClock(nil)
	attempt := stats.beginHandshakeAttempt()
	attempt.clock = clock
	conn, err := dialLoopbackQuic(ctx, listener.Addr().String(), &tls.Config{
		InsecureSkipVerify: true, // only this loopback fixture
		NextProtos:         []string{alpn},
	}, &quic.Config{
		MaxIdleTimeout: time.Minute,
		Tracer:         stats.tracerForAttempt(attempt),
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.HandshakeComplete():
	case <-ctx.Done():
		t.Fatal("the handshake did not complete")
	}
	attempt.finish(true)
	traced := h3QuicHandshakeTraced{
		attemptSent:     attempt.sent.Load(),
		attemptReceived: attempt.received.Load(),
		outcome:         attempt.outcome(),
		heard:           clock.heard.Load(),
		handshake:       stats.Snapshot(),
	}

	// a message each way on the established connection
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	message := make([]byte, 4096)
	if _, err := stream.Write(message); err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(stream, message); err != nil {
		t.Fatal(err)
	}
	traced.established = stats.Snapshot()
	conn.CloseWithError(0, "")
	cancel()
	<-serverDone
	return traced
}

// What the client reads of a QUIC trace, it reads during the handshake: the
// attempt's packet counts, which make its outcome for the unanswered-path
// hold, and the dial's receive clock, which times a direct h3 dial's
// silence. The default collector records them as before, and then nothing:
// the connection drops its recorder as its handshake completes, closing it
// then, so a message each way on the established connection moves none of
// its counts.
func TestH3QuicPacketStatsDefaultRecordsTheHandshakeOnly(t *testing.T) {
	stats := DefaultPlatformTransportSettings().H3QuicPacketStats
	traced := traceH3QuicHandshake(t, stats)
	t.Logf("handshake %+v; established %+v", traced.handshake, traced.established)
	if traced.attemptSent == 0 || traced.attemptReceived == 0 || traced.outcome != quicHandshakeAnswered || !traced.heard {
		t.Errorf("the handshake was not heard: attempt sent %d received %d outcome %d, clock heard %t",
			traced.attemptSent, traced.attemptReceived, traced.outcome, traced.heard)
	}
	if traced.handshake.HandshakeSuccessCount != 1 || traced.handshake.SentPacketCount == 0 || traced.handshake.ReceivedPacketCount == 0 {
		t.Errorf("the collector did not count the handshake: %+v", traced.handshake)
	}
	if traced.handshake.ConnectionCount != 1 || traced.handshake.ClosedConnectionCount != 1 {
		t.Errorf("connections %d, recorders closed by the handshake's end %d, want 1 and 1",
			traced.handshake.ConnectionCount, traced.handshake.ClosedConnectionCount)
	}
	if traced.established != traced.handshake {
		t.Errorf("the default collector counted the established connection: %+v after the handshake's %+v", traced.established, traced.handshake)
	}
}

// The control: a collector that records the connection's whole life hears the
// handshake as the default does, and counts the established connection's
// packets too.
func TestH3QuicPacketStatsLifetimeCollectorRecordsTheEstablishedConnection(t *testing.T) {
	stats := &H3QuicPacketStats{}
	traced := traceH3QuicHandshake(t, stats)
	t.Logf("handshake %+v; established %+v", traced.handshake, traced.established)
	if traced.attemptSent == 0 || traced.attemptReceived == 0 || traced.outcome != quicHandshakeAnswered || !traced.heard {
		t.Errorf("the handshake was not heard: attempt sent %d received %d outcome %d, clock heard %t",
			traced.attemptSent, traced.attemptReceived, traced.outcome, traced.heard)
	}
	if traced.handshake.ClosedConnectionCount != 0 {
		t.Errorf("a lifetime collector's recorder closed with the handshake")
	}
	if traced.established.SentPacketCount <= traced.handshake.SentPacketCount || traced.established.ReceivedPacketCount <= traced.handshake.ReceivedPacketCount {
		t.Errorf("a lifetime collector did not count the established connection: %+v after the handshake's %+v", traced.established, traced.handshake)
	}
}

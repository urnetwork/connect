//go:build !js

package connect

// transport_delay_link_test.go -- the delay samples read the user's link alone
// (DELAY.md §4.2). A message our reader had not yet asked for when it arrived
// waited for our reader, and one the sender wrote right after a write that
// blocked waited behind the sender's own backlog: neither gives a sample. A
// standing queue in the network still reads in full.
//
// The h1 tests read through the real h1+ and WebSocket delay readers from a
// stream whose messages arrive on the test's transport clock: a read of what
// has arrived returns at once, as from a socket's buffer, and a read past it
// waits, moving the clock to the next arrival. The h3 and P2P tests run their
// readers on a clock that never moves, on which every message arrives the
// moment its reader asked for it.

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// One message of a receive stream and the transport time its bytes arrive.
type testTransportDelayArrival struct {
	micros int64
	bytes  []byte
}

// testTransportDelayArrivingConn is an h1+ stream whose bytes arrive on the
// test's transport clock. A read returns what has arrived at once, and a read
// past it waits for the next arrival, moving the clock to it.
type testTransportDelayArrivingConn struct {
	net.Conn
	micros   *int64
	arrivals []testTransportDelayArrival
}

func (self *testTransportDelayArrivingConn) Read(b []byte) (int, error) {
	if len(self.arrivals) == 0 {
		return 0, io.EOF
	}
	arrival := &self.arrivals[0]
	*self.micros = max(*self.micros, arrival.micros)
	n := copy(b, arrival.bytes)
	arrival.bytes = arrival.bytes[n:]
	if len(arrival.bytes) == 0 {
		self.arrivals = self.arrivals[1:]
	}
	return n, nil
}

func (self *testTransportDelayArrivingConn) Close() error {
	return nil
}

// testTransportDelayArrivingWebSocket is a WebSocket whose binary messages
// arrive on the test's transport clock, as testTransportDelayArrivingConn's
// bytes do.
type testTransportDelayArrivingWebSocket struct {
	H1MessageConn
	micros   *int64
	arrivals []testTransportDelayArrival
}

func (self *testTransportDelayArrivingWebSocket) NextReader() (int, io.Reader, error) {
	if len(self.arrivals) == 0 {
		return 0, nil, io.EOF
	}
	arrival := self.arrivals[0]
	self.arrivals = self.arrivals[1:]
	*self.micros = max(*self.micros, arrival.micros)
	return websocket.BinaryMessage, bytes.NewReader(arrival.bytes), nil
}

// One message the peer writes: its header, its payload, and when it arrives
// on our transport clock.
type testTransportDelayLinkMessage struct {
	arrivalMicros int64
	header        transportDelayHeader
	payload       []byte
}

// The h1 carriers' delay readers, each over messages that arrive on the test's
// transport clock.
var testTransportDelayLinkCarriers = []struct {
	name   string
	reader func(t *testing.T, delay *transportDelay, micros *int64, messages []testTransportDelayLinkMessage) H1MessageConn
}{
	{
		name: "h1plus",
		reader: func(t *testing.T, delay *transportDelay, micros *int64, messages []testTransportDelayLinkMessage) H1MessageConn {
			conn := &testTransportDelayArrivingConn{micros: micros}
			for _, message := range messages {
				frame := binary.BigEndian.AppendUint16(nil, uint16(transportDelayHeaderByteCount+len(message.payload)))
				frame = append(frame, 0, 0)
				frame = append(frame, message.header[:]...)
				frame = append(frame, message.payload...)
				conn.arrivals = append(conn.arrivals, testTransportDelayArrival{micros: message.arrivalMicros, bytes: frame})
			}
			framed, err := NewFramedMessageConn(conn, H1FramerProtocol, 1024, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := framed.enableTransportDelay(delay); !ok {
				t.Fatal("the h1+ stream did not switch to the delay header")
			}
			return framed
		},
	},
	{
		name: "websocket",
		reader: func(t *testing.T, delay *transportDelay, micros *int64, messages []testTransportDelayLinkMessage) H1MessageConn {
			webSocket := &testTransportDelayArrivingWebSocket{micros: micros}
			for _, message := range messages {
				webSocket.arrivals = append(webSocket.arrivals, testTransportDelayArrival{
					micros: message.arrivalMicros,
					bytes:  append(slices.Clone(message.header[:]), message.payload...),
				})
			}
			return &transportDelayWebSocketConn{
				H1MessageConn: webSocket,
				writeLane:     delay.newWriteLane(),
				readLane:      delay.newReadLane(transportDelayLaneOrdered),
			}
		},
	},
}

// Measuring delay state whose interval clock follows the transport clock.
func testTransportDelayLink(settings *TransportDelaySettings) (*transportDelay, *int64, *[]*TransportDelayStats) {
	delay, now, micros, published := testTransportDelay(settings)
	start := *now
	delay.nowForTest = func() time.Time {
		return start.Add(time.Duration(*micros) * time.Microsecond)
	}
	return delay, micros, published
}

// Reads one message as the h1 reader does (ReadH1PooledMessage), then hands it
// onward for handoff on the test's transport clock.
func testTransportDelayLinkRead(t *testing.T, conn H1MessageConn, micros *int64, handoff time.Duration) {
	t.Helper()
	_, message, err := ReadH1PooledMessage(conn, 1024)
	if err != nil {
		t.Fatal(err)
	}
	MessagePoolReturn(message)
	*micros += handoff.Microseconds()
	NoteTransportDelayHandoff(conn, handoff)
}

// The owner's case (2026-12-10, from the cellular review's §2.7): the network
// adds a fixed 50 ms and never queues, and our reader is slower than the
// sender. The sender writes a message every 2 ms and the reader hands each
// onward in 3 ms, under the 5 ms receiver-limited threshold, so it falls 1 ms
// further behind with every message while the socket's buffer grows. That
// wait is ours: the down standing queue reads at most the network's 50 ms. It
// reads nothing at all, since every message after the first was already
// buffered when the reader asked for it, and the reader echoes no sample for
// the last one either.
func TestTransportDelaySlowReaderIsNoNetworkQueue(t *testing.T) {
	for _, carrier := range testTransportDelayLinkCarriers {
		delay, micros, published := testTransportDelayLink(DefaultTransportDelaySettings())
		messages := []testTransportDelayLinkMessage{}
		// 3 s of sends, which take the reader 4.5 s to read
		for i := range 1500 {
			sendStart := int64(1_000_000 + 2000*i)
			messages = append(messages, testTransportDelayLinkMessage{
				// the peer's clock runs 7 s behind ours; the base cancels it
				arrivalMicros: sendStart + 50_000 + 7_000_000,
				header:        newTransportDelayHeader(uint32(sendStart), 1, 0),
				payload:       testTransportDelayH1Payload(100, byte(i)),
			})
		}
		conn := carrier.reader(t, delay, micros, messages)
		for range messages {
			testTransportDelayLinkRead(t, conn, micros, 3*time.Millisecond)
		}
		delay.flush()
		if len(*published) < 4 {
			t.Fatalf("%s: published %d intervals over 4.5 s, expected at least 4", carrier.name, len(*published))
		}
		for _, stats := range *published {
			if stats.ReceiveQueueDelayValid && 50*time.Millisecond < stats.ReceiveQueueDelay {
				t.Fatalf("%s: our slow reader read as a %s standing queue on the network", carrier.name, stats.ReceiveQueueDelay)
			}
		}
		if echo := delay.echo.Load(); echo != 0 {
			t.Fatalf("%s: a message already buffered echoed a %d us sample", carrier.name, echo)
		}
	}
}

// A standing queue on the network still reads in full (the owner's case of a
// real 800 ms queue): the reader waits for every message, the sender's writes
// never block, and after 2 s at a 50 ms one-way delay every message spends
// 800 ms more on the way.
func TestTransportDelayNetworkQueueStillReads(t *testing.T) {
	for _, carrier := range testTransportDelayLinkCarriers {
		delay, micros, published := testTransportDelayLink(DefaultTransportDelaySettings())
		messages := []testTransportDelayLinkMessage{}
		// a message every 100 ms for 6 s, each a write that took 100 us
		for i := range 60 {
			sendStart := int64(1_000_000 + 100_000*i)
			oneWay := int64(50_000)
			if 20 <= i {
				oneWay += 800_000
			}
			messages = append(messages, testTransportDelayLinkMessage{
				arrivalMicros: sendStart + oneWay + 7_000_000,
				header:        newTransportDelayHeader(uint32(sendStart), 100, 0),
				payload:       testTransportDelayH1Payload(100, byte(i)),
			})
		}
		conn := carrier.reader(t, delay, micros, messages)
		for range messages {
			testTransportDelayLinkRead(t, conn, micros, 100*time.Microsecond)
		}
		delay.flush()
		queued := 0
		for _, stats := range *published {
			if !stats.ReceiveQueueDelayValid {
				continue
			}
			switch stats.ReceiveQueueDelay {
			case 800 * time.Millisecond:
				queued += 1
			case 0:
			default:
				t.Fatalf("%s: an interval read a %s queue, expected 0 or 800ms", carrier.name, stats.ReceiveQueueDelay)
			}
		}
		if queued < 3 {
			t.Fatalf("%s: %d intervals read the 800 ms queue, expected at least 3: %+v", carrier.name, queued, *published)
		}
	}
}

// A write the sender made right after one of its writes blocked queued behind
// the sender's own unsent bytes, in its socket, the load balancer or the
// congestion window: on h1 the edge's writes block only once the load
// balancer's buffers and both sockets' buffers are full. However long such a
// write took to arrive, it gives no sample and echoes none, while the reader
// waits for every message. Once the backlog drains and the sender's writes are
// prompt again, they are samples again.
func TestTransportDelaySenderBacklogIsNoNetworkQueue(t *testing.T) {
	for _, carrier := range testTransportDelayLinkCarriers {
		delay, micros, published := testTransportDelayLink(DefaultTransportDelaySettings())
		messages := []testTransportDelayLinkMessage{}
		backlogged := map[int]bool{}
		// a message every 100 ms: 1 s of prompt writes, 2 s of writes that each
		// follow a write blocked 8 ms and meet 600 ms of the sender's backlog,
		// and once that drains, 1 s of prompt writes
		for i := range 40 {
			sendStart := int64(1_000_000 + 100_000*i)
			oneWay := int64(50_000)
			previousWrite := uint32(100)
			switch {
			case 10 <= i && i < 30:
				oneWay = 650_000
				previousWrite = 8000
				backlogged[i] = true
			case 30 <= i:
				sendStart += 600_000
			}
			messages = append(messages, testTransportDelayLinkMessage{
				arrivalMicros: sendStart + oneWay + 7_000_000,
				header:        newTransportDelayHeader(uint32(sendStart), previousWrite, 0),
				payload:       testTransportDelayH1Payload(100, byte(i)),
			})
		}
		conn := carrier.reader(t, delay, micros, messages)
		for i := range messages {
			testTransportDelayLinkRead(t, conn, micros, 100*time.Microsecond)
			echo := delay.echo.Load()
			if backlogged[i] && echo != 0 {
				t.Fatalf("%s: message %d behind the sender's backlog echoed a %d us sample", carrier.name, i, echo)
			}
			if !backlogged[i] && echo == 0 {
				t.Fatalf("%s: prompt message %d echoed no sample", carrier.name, i)
			}
		}
		delay.flush()
		sampled := 0
		for _, stats := range *published {
			if !stats.ReceiveQueueDelayValid {
				continue
			}
			sampled += 1
			if stats.ReceiveQueueDelay != 0 {
				t.Fatalf("%s: the sender's backlog read as a %s standing queue on the network", carrier.name, stats.ReceiveQueueDelay)
			}
		}
		if sampled < 2 {
			t.Fatalf("%s: %d intervals read a queue, expected the prompt writes' seconds", carrier.name, sampled)
		}
	}
}

// The h3 readers mark their reads: a stream frame or a DATAGRAM message that
// was already queued when its reader asked for it gives no sample. A DATAGRAM
// pump that does not mark its reads, as the server's does not, keeps every
// sample.
func TestTransportDelayH3ReadersMarkTheirReads(t *testing.T) {
	assertMessagePoolOwnership(t)
	framerSettings := DefaultFramerSettings(4096)
	clientId := NewId()
	client := newTransportDelayH3(
		newTransportDelay(testTransportDelaySettings(), clientId, TransportTypeH3, func(*TransportDelayStats) {}),
		framerSettings,
	)
	peer := NewTransportDelayH3Peer(clientId, framerSettings)
	client.delay.clockForTest = func() int64 { return 5_000_000 }
	peer.delay.clockForTest = func() int64 { return 9_000_000 }

	down := &bytes.Buffer{}
	if err := peer.WriteBatchWithStorage(down, [][]byte{[]byte("stream-message")}, make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	client.delay.echo.Store(1)
	message, err := client.Read(down)
	if err != nil {
		t.Fatal(err)
	}
	MessagePoolReturn(message)
	if echo := client.delay.echo.Load(); echo != 0 {
		t.Fatalf("a stream frame already queued echoed a %d us sample", echo)
	}

	datagramSettings := DefaultH3DatagramSettings()
	budget := NewH3DatagramReassemblyBudget(datagramSettings.ProcessReassemblyByteCount)
	newLane := func() (*H3DatagramFragmenter, *H3DatagramReassembler) {
		fragmenter, err := NewH3DatagramFragmenter(datagramSettings, &H3DatagramStats{})
		if err != nil {
			t.Fatal(err)
		}
		reassembler, err := NewH3DatagramReassembler(datagramSettings, budget, &H3DatagramStats{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(reassembler.Close)
		return fragmenter, reassembler
	}
	exchange := func(sender *TransportDelayH3, receiver *TransportDelayH3, mark bool) uint32 {
		t.Helper()
		fragmenter, _ := newLane()
		_, reassembler := newLane()
		var datagram []byte
		useStream, _, err := sender.SendHybrid(fragmenter, []byte("datagram-message"), datagramSettings.TargetDatagramByteCount, func(d []byte) error {
			datagram = bytes.Clone(d)
			return nil
		})
		if useStream || err != nil {
			t.Fatalf("DATAGRAM send = (stream %t, %v)", useStream, err)
		}
		receiver.delay.echo.Store(1)
		if mark {
			receiver.beginDatagramRead()
		}
		message := receiver.Accept(reassembler, datagram, time.Now())
		if message == nil {
			t.Fatal("the DATAGRAM message was not accepted")
		}
		MessagePoolReturn(message)
		return receiver.delay.echo.Load()
	}
	if echo := exchange(peer, client, true); echo != 0 {
		t.Fatalf("a DATAGRAM already queued echoed a %d us sample", echo)
	}
	if echo := exchange(client, peer, false); echo != 9_000_000-5_000_000 {
		t.Fatalf("a DATAGRAM pump that does not mark its reads echoed %d us, expected 4000000", echo)
	}
}

// A P2P transport that is both a legacy SCTP stream and a fast path whose
// messages the test delivers.
type testTransportDelayP2pFastConn struct {
	net.Conn
	messages chan p2pFastPathReceivedMessage
}

func (self *testTransportDelayP2pFastConn) FastPathReady() bool {
	return true
}

func (self *testTransportDelayP2pFastConn) WaitFastPathReady(context.Context, time.Duration) bool {
	return true
}

func (self *testTransportDelayP2pFastConn) WriteFastPathMessage([]byte) (int, error) {
	return 1, nil
}

func (self *testTransportDelayP2pFastConn) FastPathMessages() <-chan p2pFastPathReceivedMessage {
	return self.messages
}

// The P2P receive transport's readers mark their reads: a message on either
// lane that was already queued when its reader asked for it gives no sample.
// On a transport clock that never moves, every message arrives the moment its
// reader asked.
func TestTransportDelayP2pReadersMarkTheirReads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sendConn, receiveConn := net.Pipe()
	conn := &testTransportDelayP2pFastConn{
		Conn:     receiveConn,
		messages: make(chan p2pFastPathReceivedMessage, 1),
	}
	settings := DefaultP2pTransportSettings()
	settings.DataPlaneMode = P2pDataPlaneModeAuto
	delaySettings := DefaultTransportDelaySettings()
	// only the read marks censor; route handoff in this test never does
	delaySettings.ReceiverLimitedThreshold = time.Minute
	receiveDelay := newP2pTransportDelay(newTransportDelay(delaySettings, NewId(), TransportTypeP2p, nil))
	receiveDelay.delay.clockForTest = func() int64 { return 5_000_000 }
	receiveTransport, receiveLanes := newP2pReceiveTransportWithLanes(
		ctx, cancel, conn, NewId(), settings, nil, nil, receiveDelay,
	)

	stamped := func(sendStart uint32, payload []byte) []byte {
		header := newTransportDelayHeader(sendStart, 0, 0)
		return append(slices.Clone(header[:]), payload...)
	}
	receive := func(lane p2pReceiveRouteLane, payload []byte) {
		t.Helper()
		select {
		case <-ctx.Done():
			t.Fatal("the message was not delivered")
		case received := <-lane.route:
			if !bytes.Equal(received, payload) {
				t.Fatalf("delivered %d bytes, expected the %d-byte payload", len(received), len(payload))
			}
			MessagePoolReturn(received)
		}
	}

	receiveDelay.delay.echo.Store(1)
	legacyPayload := transportDelayP2pTestMessage(500, 1)
	writeErr := make(chan error, 1)
	go func() {
		_, err := sendConn.Write(stamped(1000, legacyPayload))
		writeErr <- err
	}()
	receive(receiveLanes[0], legacyPayload)
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	if echo := receiveDelay.delay.echo.Load(); echo != 0 {
		t.Fatalf("an SCTP message already queued echoed a %d us sample", echo)
	}

	receiveDelay.delay.echo.Store(1)
	fastPayload := transportDelayP2pTestMessage(500, 2)
	conn.messages <- p2pFastPathReceivedMessage{
		message:       MessagePoolCopy(stamped(2000, fastPayload)),
		fragmentCount: 1,
	}
	receive(receiveLanes[1], fastPayload)
	if echo := receiveDelay.delay.echo.Load(); echo != 0 {
		t.Fatalf("a fast-path message already queued echoed a %d us sample", echo)
	}
	closeTransportDelayP2pRoutes(t, []net.Conn{sendConn, receiveConn}, receiveTransport)
}

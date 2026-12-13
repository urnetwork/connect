//go:build !js

package connect

// cellular_delay_test.go -- the apps' "Poor signal" over a cellular link, a
// part of the cellular suite (cellular_test.go). The apps show it once the
// down standing queue reads past 500 ms (sdk transport_delay.go,
// defaultTransportDelayGoodDownQueueDelay), and the standing queue is what
// connect's delay readers sample (DELAY.md §4.2). A slow link that carries a
// download at its rate, with the edge's buffers full behind it, has no queue
// of its own and must read none (D13). A deep radio queue that the device's
// other traffic keeps full is the user's link, and must read in full.
//
// The streams cross the link as tcp carries them (cellularDownStream): the
// edge writes each message into its buffers, which block its writes once
// full; its bytes are cut into segments of the MSS wherever they fall, paced
// onto the radio at the link's rate (cellularLink.transmit), those paced back
// to back a train (cellularTrain), each sent again after the retransmission
// timeout when lost, and delivered in order. The h1+ and WebSocket delay
// readers of transport_delay_link_test.go read them.

import (
	"container/heap"
	"encoding/binary"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The standing queue past which the apps show "Poor signal" (sdk
// transport_delay.go, defaultTransportDelayGoodDownQueueDelay).
const cellularPoorSignalQueueDelay = 500 * time.Millisecond

// One message the edge writes: when it wants to write it, from the stream's
// start, and its payload.
type cellularEdgeMessage struct {
	wantAt  time.Duration
	payload []byte
}

// What crossing the link did to one message: when the edge's write of it
// began and how long it took, and when its first and last bytes reached the
// device.
type cellularCrossing struct {
	writeStart    time.Duration
	writeDuration time.Duration
	headAt        time.Duration
	tailAt        time.Duration
	// its bytes on the stream, its frame's prefix included, and the end of
	// the segment that carried its first bytes
	offset  int
	end     int
	headEnd int
}

// One segment of the stream: its bytes, and when it was last sent, how often,
// and when it reached the device.
type cellularSegment struct {
	start   int
	end     int
	attempt int
	arrival time.Duration
	lost    bool
}

// One thing that happens at an instant of the stream.
type cellularStreamEvent struct {
	at time.Duration
	// orders the events of one instant as they were scheduled
	sequence int
	kind     int
	index    int
}

const (
	cellularEventWrite = iota
	cellularEventWritten
	cellularEventSend
	cellularEventResend
	cellularEventCross
)

// The events in time order. Implements heap.Interface.
type cellularStreamEvents []cellularStreamEvent

func (self cellularStreamEvents) Len() int { return len(self) }
func (self cellularStreamEvents) Less(i, j int) bool {
	if self[i].at != self[j].at {
		return self[i].at < self[j].at
	}
	return self[i].sequence < self[j].sequence
}
func (self cellularStreamEvents) Swap(i, j int) { self[i], self[j] = self[j], self[i] }
func (self *cellularStreamEvents) Push(x any)   { *self = append(*self, x.(cellularStreamEvent)) }
func (self *cellularStreamEvents) Pop() any {
	old := *self
	event := old[len(old)-1]
	*self = old[:len(old)-1]
	return event
}

// A down stream of framed messages over the link: the edge's buffers hold
// bufferByteCount bytes not yet on the air, and a write that does not fit
// blocks until the link takes enough of them. The other traffic of the device
// crosses the same radio as packets of crossByteCount bytes at the instants
// cross. Returns each message's crossing, and the stream's bytes with the
// instant each segment of them reached the device, in order.
type cellularDownStream struct {
	link            *cellularLink
	bufferByteCount int
	crossByteCount  int
	cross           []time.Duration
}

// The time a write takes that does not block.
const cellularEdgeWriteDuration = 100 * time.Microsecond

func (self *cellularDownStream) run(messages []cellularEdgeMessage) ([]cellularCrossing, []byte, []cellularSegment) {
	profile := &self.link.profile
	mss := profile.mtu - cellularTcpHeaderByteCount
	streamKey := cellularLabelKey("pill/down")
	crossKey := cellularLabelKey("pill/cross")
	airTime := func(byteCount int) time.Duration {
		return time.Duration(int64(byteCount) * 8 * int64(time.Second) / profile.downBitsPerSecond)
	}

	stream := []byte{}
	offsets := []int{}
	for _, message := range messages {
		offsets = append(offsets, len(stream))
		stream = binary.BigEndian.AppendUint16(stream, uint16(transportDelayHeaderByteCount+len(message.payload)))
		stream = append(stream, 0, 0)
		// the header is set once the write's start is known
		stream = append(stream, make([]byte, transportDelayHeaderByteCount)...)
		stream = append(stream, message.payload...)
	}
	offsets = append(offsets, len(stream))

	crossings := make([]cellularCrossing, len(messages))
	segments := []cellularSegment{}
	events := &cellularStreamEvents{}
	sequence := 0
	schedule := func(at time.Duration, kind int, index int) {
		heap.Push(events, cellularStreamEvent{at: at, sequence: sequence, kind: kind, index: index})
		sequence += 1
	}
	if 0 < len(messages) {
		schedule(messages[0].wantAt, cellularEventWrite, 0)
	}
	for i, at := range self.cross {
		schedule(at, cellularEventCross, i)
	}
	// written: bytes the edge's writes put in its buffers; sent: bytes on the air
	written := 0
	sent := 0
	blocked := -1
	pacerFreeAt := time.Duration(0)
	pacerScheduled := false
	// the edge and the device's other traffic, each a sender with trains of
	// its own (cellularTrain); a segment's attempt is named by its offset on
	// the stream and its count
	streamTrain := &cellularTrain{}
	crossTrain := &cellularTrain{}
	transmit := func(segment *cellularSegment, at time.Duration) {
		byteCount := segment.end - segment.start + cellularTcpHeaderByteCount
		now := self.link.origin.Add(at)
		packet := streamTrain.packet(self.link, cellularDown, cellularSegmentKey(streamKey, uint64(segment.start), 0, segment.attempt), byteCount, now)
		arrival, lost := self.link.transmit(cellularDown, byteCount, packet, now)
		segment.arrival = arrival.Sub(self.link.origin)
		segment.lost = lost
	}
	for 0 < events.Len() {
		event := heap.Pop(events).(cellularStreamEvent)
		now := event.at
		switch event.kind {
		case cellularEventWrite:
			i := event.index
			crossings[i].writeStart = now
			if offsets[i+1]-sent <= self.bufferByteCount {
				schedule(now+cellularEdgeWriteDuration, cellularEventWritten, i)
			} else {
				blocked = i
			}
		case cellularEventWritten:
			i := event.index
			crossings[i].writeDuration = now - crossings[i].writeStart
			written = offsets[i+1]
			if i+1 < len(messages) {
				schedule(max(now, messages[i+1].wantAt), cellularEventWrite, i+1)
			}
			if !pacerScheduled {
				schedule(max(now, pacerFreeAt), cellularEventSend, 0)
				pacerScheduled = true
			}
		case cellularEventSend:
			pacerScheduled = false
			if written <= sent {
				break
			}
			segment := cellularSegment{start: sent, end: min(sent+mss, written)}
			transmit(&segment, now)
			segments = append(segments, segment)
			if segment.lost {
				schedule(now+profile.retransmitTimeout(), cellularEventResend, len(segments)-1)
			}
			sent = segment.end
			pacerFreeAt = now + airTime(segment.end-segment.start+cellularTcpHeaderByteCount)
			if sent < written {
				schedule(pacerFreeAt, cellularEventSend, 0)
				pacerScheduled = true
			}
			if 0 <= blocked && offsets[blocked+1]-sent <= self.bufferByteCount {
				schedule(now+cellularEdgeWriteDuration, cellularEventWritten, blocked)
				blocked = -1
			}
		case cellularEventResend:
			segment := &segments[event.index]
			segment.attempt += 1
			transmit(segment, now)
			if segment.lost {
				timeout := profile.retransmitTimeout() << min(segment.attempt, 6)
				schedule(now+min(timeout, cellularMaxRetransmitTimeout), cellularEventResend, event.index)
			}
		case cellularEventCross:
			crossAt := self.link.origin.Add(now)
			packet := crossTrain.packet(self.link, cellularDown, cellularMix(crossKey^cellularMix(uint64(event.index))), self.crossByteCount, crossAt)
			self.link.transmit(cellularDown, self.crossByteCount, packet, crossAt)
		}
	}
	// delivered in order: a segment waits for every one before it
	delivered := time.Duration(0)
	for i := range segments {
		delivered = max(delivered, segments[i].arrival)
		segments[i].arrival = delivered
	}
	next := 0
	for i := range messages {
		for segments[next].end <= offsets[i] {
			next += 1
		}
		crossings[i].headAt = segments[next].arrival
		crossings[i].offset = offsets[i]
		crossings[i].headEnd = segments[next].end
		crossings[i].end = offsets[i+1]
		last := next
		for segments[last].end < offsets[i+1] {
			last += 1
		}
		crossings[i].tailAt = segments[last].arrival
		// the header: the write's start on the edge's clock and the previous
		// write's duration, rounded up to a microsecond
		previousWrite := uint32(0)
		if 0 < i {
			previousWrite = uint32(max(1, crossings[i-1].writeDuration.Microseconds()))
		}
		header := newTransportDelayHeader(uint32(1_000_000+crossings[i].writeStart.Microseconds()), previousWrite, 0)
		copy(stream[offsets[i]+4:], header[:])
	}
	return crossings, stream, segments
}

// The peer's clock runs this far behind ours; the base delay cancels it.
const cellularPeerClockOffsetMicros = 7_000_000

// The time our reader takes to hand each message onward, well under the
// receiver-limited threshold.
const cellularReaderHandoff = 100 * time.Microsecond

// One interval a carrier's delay reader published: its first and last
// activity on the stream's clock, and its stats.
type cellularDelayInterval struct {
	start time.Duration
	end   time.Duration
	stats *TransportDelayStats
}

// Reads the stream's messages through each h1 carrier's delay reader, as
// they reached the device, and returns each carrier's published intervals.
func cellularReadDownStream(t *testing.T, messages []cellularEdgeMessage, crossings []cellularCrossing, stream []byte, segments []cellularSegment) map[string][]cellularDelayInterval {
	t.Helper()
	published := map[string][]cellularDelayInterval{}
	for _, carrier := range testTransportDelayLinkCarriers {
		delay, micros, stats := testTransportDelayLink(DefaultTransportDelaySettings())
		var conn H1MessageConn
		if carrier.name == "h1plus" {
			arriving := &testTransportDelayArrivingConn{micros: micros}
			for _, segment := range segments {
				arriving.arrivals = append(arriving.arrivals, testTransportDelayArrival{
					micros: segment.arrival.Microseconds() + cellularPeerClockOffsetMicros,
					bytes:  slices.Clone(stream[segment.start:segment.end]),
				})
			}
			framed, err := NewFramedMessageConn(arriving, H1FramerProtocol, 4096, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := framed.enableTransportDelay(delay); !ok {
				t.Fatal("the h1+ stream did not switch to the delay header")
			}
			conn = framed
		} else {
			webSocket := &cellularArrivingWebSocket{micros: micros}
			for i := range messages {
				// the frame's prefix stands for the WebSocket header
				start := crossings[i].offset + 4
				webSocket.messages = append(webSocket.messages, cellularArrivingMessage{
					headMicros:    crossings[i].headAt.Microseconds() + cellularPeerClockOffsetMicros,
					tailMicros:    crossings[i].tailAt.Microseconds() + cellularPeerClockOffsetMicros,
					headByteCount: max(0, crossings[i].headEnd-start),
					bytes:         slices.Clone(stream[start:crossings[i].end]),
				})
			}
			conn = &transportDelayWebSocketConn{
				H1MessageConn: webSocket,
				writeLane:     delay.newWriteLane(),
				readLane:      delay.newReadLane(transportDelayLaneOrdered),
			}
		}
		for range messages {
			testTransportDelayLinkRead(t, conn, micros, cellularReaderHandoff)
		}
		delay.flush()
		// the intervals' clock is the transport clock from the delay's start
		offset := cellularPeerClockOffsetMicros * time.Microsecond
		for _, interval := range *stats {
			published[carrier.name] = append(published[carrier.name], cellularDelayInterval{
				start: interval.StartTime.Sub(delay.startTime) - offset,
				end:   interval.EndTime.Sub(delay.startTime) - offset,
				stats: interval,
			})
		}
	}
	return published
}

// The light traffic of an idle tunnel: a small message every 200 ms from
// start for the duration.
func cellularLightMessages(start time.Duration, duration time.Duration) []cellularEdgeMessage {
	messages := []cellularEdgeMessage{}
	for at := start; at < start+duration; at += 200 * time.Millisecond {
		messages = append(messages, cellularEdgeMessage{wantAt: at, payload: testTransportDelayH1Payload(200, byte(len(messages)))})
	}
	return messages
}

// A link that carries a download at its rate has no queue of its own. The
// tunnel idles for 6 s, which sets the base delay, then the edge writes a
// 20 s download as fast as its buffers take it: 256 KB of them, the load
// balancer's and both sockets', a second of the poor LTE link and four of
// the very poor one. Once they are full, each of the edge's writes blocks
// until the link takes a message's bytes, and each message waits behind the
// edge's own backlog. Before D13 every message was a sample and read the
// backlog as the user's queue, a second and more, which raised "Poor signal"
// on a working link (cellular-1210 §2.7). The messages behind a blocked
// write, and those whose first bytes came with the segment before, give no
// sample: no interval reads a queue near the apps' bound.
//
// The idle seconds read. The edge writes each idle message promptly and the
// reader hands each onward at once, so one is a sample unless it was already
// buffered when the reader asked for it, and every interval in which the
// reader waited for three of them reads a queue (DELAY.md §4.2): that is
// what the readers promise. Loss takes samples away. A lost segment holds
// every message behind it until its resend, a retransmission timeout later,
// 1.4 s on the very poor link, and they reach the reader with it, already
// buffered; the resend is a sample of the timeout, not of a queue.
func TestCellularSteadySlowDownloadRaisesNoPoorSignal(t *testing.T) {
	settings := DefaultTransportDelaySettings()
	for _, profile := range cellularProfiles() {
		for _, seed := range cellularSeeds {
			link := newCellularLink(t.Context(), profile, seed)
			messages := cellularLightMessages(0, 6*time.Second)
			idleCount := len(messages)
			downloadByteCount := int(profile.downBitsPerSecond / 8 * 20)
			for i := 0; i*1000 < downloadByteCount; i += 1 {
				messages = append(messages, cellularEdgeMessage{wantAt: 6 * time.Second, payload: testTransportDelayH1Payload(1000, byte(i))})
			}
			stream := &cellularDownStream{link: link, bufferByteCount: 256 * 1024}
			crossings, bytes, segments := stream.run(messages)
			if end := crossings[len(crossings)-1].headAt; end < 20*time.Second {
				t.Fatalf("%s, seed %d: the download ended at %s, before the link could carry it", profile.name, seed, end)
			}
			// the idle messages that are samples: the reader asks for the
			// first before anything arrives, and for each next one as it
			// hands the one before onward. Each crosses in one segment.
			idleSampleArrivals := []time.Duration{}
			askedAt := time.Duration(0)
			for i := range idleCount {
				arrival := crossings[i].headAt.Truncate(time.Microsecond)
				if i == 0 || askedAt+settings.ReaderIdleThreshold <= arrival {
					idleSampleArrivals = append(idleSampleArrivals, arrival)
				}
				askedAt = max(askedAt, arrival) + cellularReaderHandoff
			}
			for carrier, intervals := range cellularReadDownStream(t, messages, crossings, bytes, segments) {
				promisedCount := 0
				for _, interval := range intervals {
					stats := interval.stats
					if stats.ReceiveQueueDelayValid && cellularPoorSignalQueueDelay/2 <= stats.ReceiveQueueDelay {
						t.Errorf("%s, seed %d, %s: the edge's backlog read as a %s standing queue on the link", profile.name, seed, carrier, stats.ReceiveQueueDelay)
					}
					sampleCount := 0
					for _, arrival := range idleSampleArrivals {
						if interval.start <= arrival && arrival <= interval.end {
							sampleCount += 1
						}
					}
					if sampleCount < settings.MinDelaySampleCount {
						continue
					}
					promisedCount += 1
					if !stats.ReceiveQueueDelayValid {
						t.Errorf("%s, seed %d, %s: the interval at %s had %d idle samples and read no queue", profile.name, seed, carrier, interval.start, sampleCount)
					}
				}
				if promisedCount == 0 {
					t.Errorf("%s, seed %d, %s: no interval had %d idle samples, so the idle seconds read nothing", profile.name, seed, carrier, settings.MinDelaySampleCount)
				}
			}
		}
	}
}

// The profile behind a deep radio buffer, which holds 4 s of the link, as a
// congested cell's often does.
func (self cellularLinkProfile) withDeepRadioQueue() cellularLinkProfile {
	self.name += ", deep radio queue"
	self.queue = 4 * time.Second
	return self
}

// A real queue on the link still reads in full. The tunnel's light traffic
// crosses a radio whose buffer the device's other traffic fills to 2 s at
// 6 s and keeps there for 15 s, at the link's rate: every message of the
// tunnel waits behind it. At least three intervals read the queue past the
// apps' bound, and none of the idle ones before it does.
func TestCellularDeepRadioQueueRaisesPoorSignal(t *testing.T) {
	for _, base := range cellularProfiles() {
		profile := base.withDeepRadioQueue()
		for _, seed := range cellularSeeds {
			link := newCellularLink(t.Context(), profile, seed)
			const crossByteCount = 1380
			crossAirTime := time.Duration(int64(crossByteCount) * 8 * int64(time.Second) / profile.downBitsPerSecond)
			cross := []time.Duration{}
			for range int(2 * time.Second / crossAirTime) {
				cross = append(cross, 6*time.Second)
			}
			for at := 6 * time.Second; at < 21*time.Second; at += crossAirTime {
				cross = append(cross, at)
			}
			stream := &cellularDownStream{link: link, bufferByteCount: 256 * 1024, crossByteCount: crossByteCount, cross: cross}
			messages := cellularLightMessages(0, 25*time.Second)
			crossings, bytes, segments := stream.run(messages)
			for carrier, intervals := range cellularReadDownStream(t, messages, crossings, bytes, segments) {
				queued := 0
				for i, interval := range intervals {
					stats := interval.stats
					if !stats.ReceiveQueueDelayValid {
						continue
					}
					if cellularPoorSignalQueueDelay <= stats.ReceiveQueueDelay {
						queued += 1
					} else if i < 5 && cellularPoorSignalQueueDelay/2 <= stats.ReceiveQueueDelay {
						t.Errorf("%s, seed %d, %s: idle interval %d read a %s queue", profile.name, seed, carrier, i, stats.ReceiveQueueDelay)
					}
				}
				if queued < 3 {
					t.Errorf("%s, seed %d, %s: %d intervals read the radio's 2 s queue past %s, expected at least 3", profile.name, seed, carrier, queued, cellularPoorSignalQueueDelay)
				}
			}
		}
	}
}

// A WebSocket whose messages arrive on the test's transport clock as their
// bytes do: its next message's reader is returned once the message's first
// bytes arrived, moving the clock to them, and reading the message waits
// for its last bytes.
type cellularArrivingWebSocket struct {
	H1MessageConn
	micros   *int64
	messages []cellularArrivingMessage
}

// One message of a cellularArrivingWebSocket: when its first and last bytes
// arrive, how many of its bytes arrive with its first, and its bytes, the
// delay header first.
type cellularArrivingMessage struct {
	headMicros    int64
	tailMicros    int64
	headByteCount int
	bytes         []byte
}

func (self *cellularArrivingWebSocket) NextReader() (int, io.Reader, error) {
	if len(self.messages) == 0 {
		return 0, nil, io.EOF
	}
	message := self.messages[0]
	self.messages = self.messages[1:]
	*self.micros = max(*self.micros, message.headMicros)
	return websocket.BinaryMessage, &cellularTailReader{message: message, micros: self.micros}, nil
}

// A message's reader: the bytes that arrived with its first are read at
// once, and reading past them waits for its last bytes, moving the clock to
// them.
type cellularTailReader struct {
	message cellularArrivingMessage
	read    int
	micros  *int64
}

func (self *cellularTailReader) Read(b []byte) (int, error) {
	if len(self.message.bytes) <= self.read {
		return 0, io.EOF
	}
	end := len(self.message.bytes)
	if self.read < self.message.headByteCount {
		end = min(end, self.message.headByteCount)
	} else {
		*self.micros = max(*self.micros, self.message.tailMicros)
	}
	n := copy(b, self.message.bytes[self.read:end])
	self.read += n
	return n, nil
}

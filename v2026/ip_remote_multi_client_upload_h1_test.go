package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The sending side of a phone's H1 connection, with its queues, their bytes and the order
// in which its writer takes from them.
type uploadTestH1 struct {
	ordinary  Route
	acks      chan []byte
	datagrams *h1DatagramQueue
	lanes     h1SendLanes
	limit     int
}

func newUploadTestH1() *uploadTestH1 {
	settings := DefaultPlatformTransportSettings()
	ApplyMobilePlatformTransportMemoryPolicy(settings, mib(32))
	settings.H1AckPriorityBufferSize = 8
	retained, places := newPlatformH1RetainedBudget(settings), newSendPlaces(settings.smallSendPlaceCount())
	h1 := &uploadTestH1{
		ordinary:  places.newQueue(),
		acks:      make(chan []byte, settings.H1AckPriorityBufferSize),
		datagrams: newH1DatagramQueue(settings.H1AckPriorityBufferSize, settings.TransportBufferSize, &retained.datagrams),
		lanes:     h1SendLanes{ordinary: places, acks: &retained.priority, datagrams: &retained.datagrams},
		limit:     int(DefaultClientSettings().MinimumMessageLenLimit()),
	}
	registerH1AckPriorityRoute(h1.ordinary, h1.acks)
	return h1
}

func (self *uploadTestH1) properties() TransferCarrierProperties {
	return TransferCarrierProperties{
		MaxMessageByteCount: self.limit,
		sendPlaces:          self.lanes.ordinary,
		h1PriorityRetained:  self.lanes.acks,
		h1Datagrams:         self.datagrams,
	}
}

func (self *uploadTestH1) queues() []Route {
	return []Route{self.ordinary, self.acks, self.datagrams.queue}
}

// Calls send for each message in turn, which returns when the line has taken it.
func (self *uploadTestH1) run(ctx context.Context, send func(message []byte)) {
	defer unregisterH1AckPriorityRoute(self.ordinary)
	for {
		var messages [][]byte
		var kinds []h1SendKind
		byteCount, ackCount := 0, 0
		take := func(message []byte, kind h1SendKind) {
			messages, kinds = append(messages, message), append(kinds, kind)
			byteCount += len(message)
			if ackCount += 1; kind != h1SendAck {
				ackCount = 0
			}
		}
		if message, kind, _, ready := h1NextReady(self.acks, self.datagrams, self.ordinary, 0); ready {
			take(message, kind)
		} else {
			select {
			case message := <-self.ordinary:
				self.datagrams.noteTurn(h1SendOrdinary, message, self.ordinary)
				take(message, h1SendOrdinary)
			case message := <-self.acks:
				take(message, h1SendAck)
			case message := <-self.datagrams.queue:
				take(message, h1SendDatagram)
			case <-ctx.Done():
				return
			}
		}
		for platformWebSocketWriteBatchCanDrain(len(messages), byteCount) {
			message, kind, _, ready := h1NextReady(self.acks, self.datagrams, self.ordinary, ackCount)
			if !ready {
				break
			}
			take(message, kind)
		}
		for _, message := range messages {
			send(message)
		}
		for index, kind := range kinds {
			self.lanes.lane(kind).releaseMessage(messages[index])
		}
	}
}

// A phone's lane waits inside its write until its H1 connection has the place for a large
// message of an upload. A call in that lane goes on: its packets leave at once while the
// connection has places for them. When it has none for a moment, one stays in the lane, and
// so do those behind it. They leave in their order once the upload's message has its place,
// and then the call's packets leave at once again.
func TestCallGoesOnWhileAnUploadOfItsLaneWaitsForTheConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		lane := newTunnelFullLaneWithSettings(t, newUploadTestLaneBudget(), 0, func(settings *SendBufferSettings) { settings.SequenceBufferSize = 8 })
		h1 := newUploadTestH1()
		defer unregisterH1AckPriorityRoute(h1.ordinary)
		lane.client.RouteManager().UpdateTransportWithProperties(lane.transport, []Route{h1.ordinary}, h1.properties())
		lane.unpark()
		send, datagrams := h1.lanes.ordinary, h1.lanes.datagrams
		// what the connection sends of one kind
		take := func(queue <-chan []byte, retained messageRoom) (packets [][]byte) {
			for synctest.Wait(); len(queue) != 0; synctest.Wait() {
				message := <-queue
				pack := decodeSendPackLifecycleWirePack(t, message)
				for _, frame := range pack.Frames {
					packets = append(packets, bytes.Clone(frame.MessageBytes))
				}
				if !pack.Nack {
					lane.client.sendBuffer.Ack(lane.peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0)
				}
				returnLaneMessage(message, retained)
			}
			return
		}
		require := func(what string, got [][]byte, want ...[]byte) {
			t.Helper()
			if !slices.EqualFunc(got, want, bytes.Equal) {
				t.Errorf("%s: the connection has %d packets, want %d in their order", what, len(got), len(want))
			}
		}
		call := func(what string) {
			t.Helper()
			packets := lane.call(1)
			if len(packets) != 1 {
				t.Errorf("%s: the lane had no place for a packet of the call", what)
			}
			require(what, take(h1.datagrams.queue, datagrams), packets...)
		}
		sequenceNumber := uint32(3000)
		uploadThatWaits := func() []byte {
			t.Helper()
			packet := groupRecoveryPacket(sequenceNumber, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 5000))
			sequenceNumber += 5000
			send.large <- struct{}{}
			offered := lane.offer(packet)
			if synctest.Wait(); offered != 1 || len(h1.ordinary) != 0 {
				t.Fatalf("premise: the lane took %d packets of the upload, and %d are on the connection", offered, len(h1.ordinary))
			}
			return packet
		}

		call("a call")
		upload := uploadThatWaits()
		for range 5 {
			call("while the lane waits")
		}
		if !datagrams.tryReserve(datagrams.byteLimit) {
			t.Fatal("premise: the connection holds a packet of the call already")
		}
		packets := lane.call(2)
		synctest.Wait()
		datagrams.release(datagrams.byteLimit)
		packets = append(packets, lane.call(3)...)
		if synctest.Wait(); len(packets) != 5 {
			t.Errorf("the lane took %d of 5 packets of the call", len(packets))
		}
		send.releaseMessage(upload)
		require("the upload", take(h1.ordinary, send), upload)
		require("the call that waited", take(h1.datagrams.queue, datagrams), packets...)
		call("after the upload")

		upload = uploadThatWaits()
		call("while the lane waits again")
		send.releaseMessage(upload)
		require("the upload again", take(h1.ordinary, send), upload)
		send.requireFree(t)
		if used := h1RetainedTestByteCount(datagrams); used != 0 {
			t.Errorf("%d bytes are still held for datagrams that left", used)
		}
	})
}

// Beside a call, a lane sends a message that could have been a large one and is not. Other
// lanes always have a small message ready. A large message still goes in its turn, behind
// those that have a place.
func TestLargeMessageGoesInItsTurnBesideSmallOnes(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, newUploadTestLaneBudget())
		h1 := newUploadTestH1()
		defer unregisterH1AckPriorityRoute(h1.ordinary)
		routes := lane.client.RouteManager()
		// to every peer
		routes.RemoveTransport(lane.transport)
		routes.UpdateTransportWithProperties(NewSendGatewayTransportWithType(TransportTypeH1), []Route{h1.ordinary}, h1.properties())
		places := h1.lanes.ordinary
		lane.unpark()
		lane.call(1)
		if synctest.Wait(); len(h1.datagrams.queue) != 1 {
			t.Fatal("premise: the connection carries no call")
		}
		returnLaneMessage(<-h1.datagrams.queue, h1.lanes.datagrams)
		offered := lane.offer(groupRecoveryPacket(3000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 3800)))
		if synctest.Wait(); offered != 1 || len(h1.ordinary) != 1 {
			t.Fatalf("premise: the lane took %d packets, and %d are on the connection", offered, len(h1.ordinary))
		}
		var senders sync.WaitGroup
		stop := make(chan struct{})
		for range 4 {
			senders.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
						if err := writeTestSendQueueMessage(routes, 7, 500); err != nil {
							t.Error(err)
							return
						}
					}
				}
			})
		}
		synctest.Wait()
		large := false
		senders.Go(func() {
			if err := writeTestSendQueueMessage(routes, 9, 9000); err != nil {
				t.Error(err)
			}
		})
		before := 0
		for ; !large && before < 100; before++ {
			synctest.Wait()
			message := <-h1.ordinary
			large = 9000 <= len(message)
			time.Sleep(5 * time.Millisecond)
			returnLaneMessage(message, places)
		}
		if before -= 1; cap(h1.ordinary) < before {
			t.Errorf("%d small messages went before the large one, want at most %d", before, cap(h1.ordinary))
		}
		close(stop)
		done := make(chan struct{})
		go func() {
			defer close(done)
			senders.Wait()
		}()
		for ended := false; !ended; {
			select {
			case message := <-h1.ordinary:
				returnLaneMessage(message, places)
			case <-done:
				ended = true
			}
		}
		for len(h1.ordinary) != 0 {
			returnLaneMessage(<-h1.ordinary, places)
		}
		places.requireFree(t)
	})
}

// An upload has used up the bound of a slow line, and more of it waits in line. A call's
// packets still leave at once, and so does another connection's short request, once the H1
// connection has a place for it. The upload goes on when its messages arrive.
func TestCallAndRequestLeaveWhileTheLinesBoundHoldsAnUpload(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, testCallAndRequestLeaveWhileTheLinesBoundHoldsAnUpload)
}

func testCallAndRequestLeaveWhileTheLinesBoundHoldsAnUpload(t *testing.T) {
	assertMessagePoolOwnership(t)
	const bound = 8 * 1024
	lane := newTunnelFullLane(t, newUploadTestLaneBudget())
	h1 := newUploadTestH1()
	defer unregisterH1AckPriorityRoute(h1.ordinary)
	lane.client.RouteManager().UpdateTransportWithProperties(lane.transport, []Route{h1.ordinary}, h1.properties())
	send := h1.lanes.ordinary
	// what the connection sends of one kind, and what the peer may confirm of it
	underWay := []*protocol.Ack{}
	take := func(queue <-chan []byte, retained messageRoom) (packets [][]byte) {
		for synctest.Wait(); len(queue) != 0; synctest.Wait() {
			message := <-queue
			pack := decodeSendPackLifecycleWirePack(t, message)
			for _, frame := range pack.Frames {
				packets = append(packets, bytes.Clone(frame.MessageBytes))
			}
			if !pack.Nack {
				underWay = append(underWay, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId})
			}
			returnLaneMessage(message, retained)
		}
		return
	}
	require := func(what string, got [][]byte, want [][]byte) {
		t.Helper()
		if !slices.EqualFunc(got, want, bytes.Equal) {
			t.Errorf("%s: the connection has %d packets, want %d in their order", what, len(got), len(want))
		}
		if taken := send.takenForTest(); taken != [2]int{} {
			t.Errorf("%s: the lane keeps %v of the connection's places", what, taken)
		}
	}
	call := func(what string) {
		t.Helper()
		packets := lane.call(1)
		if len(packets) != 1 {
			t.Errorf("%s: the lane had no place for a packet of the call", what)
		}
		if got := take(h1.datagrams.queue, h1.lanes.datagrams); !slices.EqualFunc(got, packets, bytes.Equal) {
			t.Errorf("%s: %d packets of the call left, want %d", what, len(got), len(packets))
		}
	}

	upload := lane.upload(3000, 4000)
	sequence := lane.laneZero()
	lane.client.boundWindowsByLine()
	sequence.resendQueue.budget.Count(windowLineByteCount())
	sequence.windowLine.Store(&windowLine{bounded: true, limit: bound, answeredAt: time.Now()})
	lane.unpark()
	call("before the bound is used up")
	left := take(h1.ordinary, send)
	lane.allowUpload(1000 + 1000*100)
	lane.countUpload()
	for sequenceNumber := uint32(4000); sequenceNumber < 20000; sequenceNumber += 1000 {
		upload = append(upload, lane.upload(sequenceNumber, sequenceNumber+1000)...)
		left = append(left, take(h1.ordinary, send)...)
	}
	if _, held := sequence.resendQueue.QueueSize(); len(upload) != 17 || len(left) == 0 || len(upload) < len(left)+5 || held < bound {
		t.Fatalf("premise: %d of %d packets of the upload left, and %d bytes are under way", len(left), len(upload), held)
	}
	if lane.parent.uploadLineBound.count.Load() == 0 {
		t.Fatal("premise: nothing waits in line")
	}
	require("the bound is used up", nil, nil)
	call("the bound is used up")

	if !send.takeAllForTest() {
		t.Fatal("premise: the connection holds something already")
	}
	request := lane.startWith(1, 0, func(path *IpPath, update *multiClientChannelUpdate) []byte {
		return ipOosTcpPacketSequence(path, tcpFlagAck, 1000, bytes.Repeat([]byte{7}, 200))
	})
	if len(request) != 1 {
		t.Fatal("the lane had no place for the request")
	}
	if got := take(h1.ordinary, send); len(got) != 0 {
		t.Errorf("%d packets are on the connection without room for them", len(got))
	}
	call("the request waits for the connection")
	send.releaseAllForTest()
	require("the request", take(h1.ordinary, send), request)
	call("the request has left")

	for len(underWay) != 0 {
		ack := underWay[0]
		underWay = underWay[1:]
		if !lane.client.sendBuffer.Ack(lane.peer, ack, 0) {
			t.Fatal("the lane refused the peer's confirmation")
		}
		left = append(left, take(h1.ordinary, send)...)
	}
	require("the upload", left, upload)
	lane.requireLine(0)
	lane.requireNoPlaceTaken()
}

// What a phone's lane may hold.
func newUploadTestLaneBudget() *TransferMemoryBudget {
	return NewTransferMemoryBudgetWithParent(mib(4), NewTransferMemoryBudget(mib(4)))
}

// The lanes of a client to several peers, on the one H1 connection of a phone.
type h1TestLanes struct {
	t      *testing.T
	client *Client
	h1     *uploadTestH1
	// how much each lane has sent of its app's upload
	sent map[Id]uint32
}

func newH1TestLanes(t *testing.T, ctx context.Context, id Id, oob OutOfBandControl, configure func(settings *ClientSettings)) *h1TestLanes {
	settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(16, mib(32))
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ControlPingTimeout = 0
	settings.Log = NewNoopLogger()
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	settings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
	settings.SendBufferSettings.ResendQueueBudget = newUploadTestLaneBudget()
	configure(settings)
	lanes := &h1TestLanes{t: t, client: NewClient(ctx, id, oob, settings), h1: newUploadTestH1(), sent: map[Id]uint32{}}
	lanes.client.RouteManager().UpdateTransportWithProperties(NewSendGatewayTransportWithType(TransportTypeH1), []Route{lanes.h1.ordinary}, lanes.h1.properties())
	return lanes
}

// A lane that needs no contract, and has sent its first message.
func (self *h1TestLanes) open() Id {
	self.t.Helper()
	peer := NewId()
	self.client.ContractManager().AddNoContractPeer(peer)
	if !self.send(peer, 1200) || self.take(peer) != 1 {
		self.t.Fatal("premise: a lane that needs no contract sends nothing")
	}
	return peer
}

// Offers the next packets of an app's connection to the peer's lane, each with so much data.
func (self *h1TestLanes) send(peer Id, byteCounts ...int) bool {
	self.t.Helper()
	packets, sequenceNumber := [][]byte{}, 1000+self.sent[peer]
	for _, byteCount := range byteCounts {
		packets = append(packets, groupRecoveryPacket(sequenceNumber, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, byteCount)))
		sequenceNumber += uint32(byteCount)
	}
	if !self.sendPackets(peer, true, packets...) {
		return false
	}
	self.sent[peer] = sequenceNumber - 1000
	return true
}

// Offers packets of one connection of an app to the peer's lane, as the device does.
func (self *h1TestLanes) sendPackets(peer Id, ack bool, packets ...[]byte) bool {
	self.t.Helper()
	channel := newPacketTransferTestChannel()
	channel.client, channel.args = self.client, &multiClientChannelArgs{Destination: RequireMultiHopId(peer)}
	group := &parsedPacketGroup{}
	for _, packet := range packets {
		parsed := *groupRecoveryParsed(self.t, packet)
		parsed.packet = MessagePoolCopy(packet)
		group.ipPath, group.packets, group.byteCount = parsed.ipPath, append(group.packets, parsed), group.byteCount+ByteCount(len(packet))
	}
	sent, err := channel.SendGroupDetailedWithAck(group, 0, ack)
	if err != nil {
		self.t.Error(err)
	}
	if !sent {
		for _, parsed := range group.packets {
			MessagePoolReturn(parsed.packet)
		}
	}
	return sent
}

// Takes what the connection sends, and returns how much it was. The given peers confirm
// theirs.
func (self *h1TestLanes) take(peers ...Id) (count int) {
	for synctest.Wait(); len(self.h1.ordinary) != 0; synctest.Wait() {
		message := <-self.h1.ordinary
		pack := decodeSendPackLifecycleWirePack(self.t, message)
		count += len(pack.Frames)
		for _, peer := range peers {
			if self.client.sendBuffer.Ack(peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0) {
				break
			}
		}
		returnLaneMessage(message, self.h1.lanes.ordinary)
	}
	return
}

func (self *h1TestLanes) close(cancel context.CancelFunc) {
	cancel()
	self.client.CloseAndWait(context.Background())
	synctest.Wait()
	self.take()
	self.h1.lanes.ordinary.requireFree(self.t)
	unregisterH1AckPriorityRoute(self.h1.ordinary)
}

// A call shares its lane with an upload, on a phone's H1 connection of 1 Mbit/s that carries
// another upload too, and in the second case four lanes that always have a small message
// ready. Both uploads get as much of the line, and every packet of the call arrives soon and
// in its order. While the call and the upload shared the places of one queue, 1 % of its
// packets arrived, a second or two after they were sent.
func TestCallAndUploadShareALaneBesideAnotherUpload(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, smallCount := range []int{0, 4} {
		t.Run(fmt.Sprintf("small=%d", smallCount), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testCallAndUploadShareALaneBesideAnotherUpload(t, smallCount) })
		})
	}
}

func testCallAndUploadShareALaneBesideAnotherUpload(t *testing.T, smallCount int) {
	ctx, cancel := context.WithCancel(context.Background())
	lanes := newH1TestLanes(t, ctx, NewId(), NewNoContractClientOob(), func(*ClientSettings) {})
	peers := []Id{}
	for range 2 + smallCount {
		peers = append(peers, lanes.open())
	}
	var line, senders sync.WaitGroup
	var stateLock sync.Mutex
	callTimes, came, longest := []time.Time{}, 0, time.Duration(0)
	carried := make([]int, len(peers))
	line.Go(func() {
		lanes.h1.run(ctx, func(message []byte) {
			defer MessagePoolReturn(message)
			byteCount := len(message)
			time.Sleep(time.Duration(byteCount) * 8 * time.Microsecond)
			pack := decodeSendPackLifecycleWirePack(t, message)
			if !pack.Nack {
				ack := &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}
				time.AfterFunc(100*time.Millisecond, func() {
					for index, peer := range peers {
						if lanes.client.sendBuffer.Ack(peer, ack, 0) {
							stateLock.Lock()
							defer stateLock.Unlock()
							carried[index] += byteCount
							return
						}
					}
				})
				return
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			for _, frame := range pack.Frames {
				if number := int(binary.BigEndian.Uint32(frame.MessageBytes[Ipv4HeaderSizeWithoutExtensions+UdpHeaderSize:])); number != came {
					t.Errorf("packet %d of the call came, want %d", number, came)
				}
				longest = max(longest, time.Since(callTimes[came]))
				came += 1
			}
		})
	})
	end := time.Now().Add(time.Minute)
	for index, peer := range peers {
		byteCounts := []int{200}
		if index < 2 {
			byteCounts = slices.Repeat([]int{1200}, 8)
		}
		lane := &h1TestLanes{t: t, client: lanes.client, sent: map[Id]uint32{peer: lanes.sent[peer]}}
		senders.Go(func() {
			for time.Now().Before(end) {
				if !lane.send(peer, byteCounts...) {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
	senders.Go(func() {
		path := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourcePort: 45000, DestinationPort: 443,
			SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 93)}
		for time.Now().Before(end) {
			payload := make([]byte, 200)
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				binary.BigEndian.PutUint32(payload, uint32(len(callTimes)))
				callTimes = append(callTimes, time.Now())
			}()
			if !lanes.sendPackets(peers[0], false, ipOosUdpPacket(path, payload)) {
				t.Error("the lane had no place for a packet of the call")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	senders.Wait()
	time.Sleep(10 * time.Second)
	cancel()
	line.Wait()
	lanes.close(cancel)
	uploads := carried[0] + carried[1]
	t.Logf("the uploads had %d and %d bytes, all lanes %v, %d packets of the call took %v at most", carried[0], carried[1], carried, came, longest)
	if came != len(callTimes) {
		t.Errorf("%d of %d packets of the call came", came, len(callTimes))
	}
	// two large messages may be before it on the line
	if 250*time.Millisecond < longest {
		t.Errorf("a packet of the call took %v, want 250ms at most", longest)
	}
	if share := float64(carried[0]) / float64(uploads); share < 0.4 || 0.6 < share {
		t.Errorf("the upload in the call's lane had %.0f%% of what both had, want about half", 100*share)
	}
}

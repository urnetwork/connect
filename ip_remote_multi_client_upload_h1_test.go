package connect

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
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
	retained, places := newPlatformH1RetainedBudget(settings), newSendPlaces()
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
		byteCounts := make([]ByteCount, len(messages))
		for index, message := range messages {
			byteCounts[index] = ByteCount(cap(message))
			send(message)
		}
		for index, kind := range kinds {
			self.lanes.lane(kind).release(byteCounts[index])
		}
	}
}

// A phone's H1 connection has no room for an upload's next message, and for a moment none
// for a call's packet. Once it has places for the call again, the call goes on, though
// the upload of its lane still waits, and the upload goes on when there is room for it.
// Before, the lane waited with the upload's message, and the packet behind it kept every
// later one of the call back.
func TestCallGoesOnWhileAnUploadOfItsLaneWaitsForTheConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		lane := newTunnelFullLane(t, nil)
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
		require := func(what string, got [][]byte, want [][]byte) {
			t.Helper()
			if !slices.EqualFunc(got, want, bytes.Equal) {
				t.Errorf("%s: the connection has %d packets, want %d in their order", what, len(got), len(want))
			}
		}
		first := lane.call(1)
		require("a call", take(h1.datagrams.queue, datagrams), first)

		if !send.takeAllForTest() || !datagrams.tryReserve(datagrams.byteLimit) {
			t.Fatal("premise: the connection holds something already")
		}
		lane.allowUpload(9000)
		lane.countUpload()
		upload := lane.upload(3000, 5000)
		synctest.Wait()
		call := lane.call(1)
		synctest.Wait()
		if len(upload) != 2 || len(call) != 1 || len(h1.ordinary) != 0 || len(h1.datagrams.queue) != 0 {
			t.Fatalf("premise: the lane took %d packets of the upload and %d of the call", len(upload), len(call))
		}
		datagrams.release(datagrams.byteLimit)
		require("the call that waited", take(h1.datagrams.queue, datagrams), call)
		for range 5 {
			call = lane.call(1)
			if len(call) != 1 {
				t.Error("the lane had no place for a packet of the call")
			}
			require("the call", take(h1.datagrams.queue, datagrams), call)
		}
		if len(h1.ordinary) != 0 {
			t.Error("the connection has a message without room for it")
		}
		send.releaseAllForTest()
		require("the upload", take(h1.ordinary, send), upload)
		send.requireFree(t)
		if used := h1RetainedTestByteCount(datagrams); used != 0 {
			t.Errorf("%d bytes are still held for datagrams that left", used)
		}
	})
}

// An upload has used up the bound of a slow line, and more of it waits in line. A call's
// packets still leave at once, and so does another connection's short request, once the H1
// connection has a place for it. What the lane took of those it gives back each time, and
// the upload goes on when its messages arrive.
func TestCallAndRequestLeaveWhileTheLinesBoundHoldsAnUpload(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, budgeted := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget=%t", budgeted), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testCallAndRequestLeaveWhileTheLinesBoundHoldsAnUpload(t, budgeted) })
		})
	}
}

func testCallAndRequestLeaveWhileTheLinesBoundHoldsAnUpload(t *testing.T, budgeted bool) {
	assertMessagePoolOwnership(t)
	const bound = 8 * 1024
	var budget *TransferMemoryBudget
	if budgeted {
		budget = newUploadTestLaneBudget()
	}
	lane := newTunnelFullLane(t, budget)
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
	// one that waits in the lane as well leaves before the request
	datagrams := h1.lanes.datagrams
	if !datagrams.tryReserve(datagrams.byteLimit) {
		t.Fatal("premise: the connection holds a packet of the call already")
	}
	waiting := lane.call(1)
	if got := take(h1.datagrams.queue, datagrams); len(waiting) != 1 || len(got) != 0 {
		t.Fatalf("premise: %d packets of the call left without room for them, %d are in the lane", len(got), len(waiting))
	}
	datagrams.release(datagrams.byteLimit)
	if got := take(h1.datagrams.queue, datagrams); !slices.EqualFunc(got, waiting, bytes.Equal) {
		t.Errorf("%d packets of the call left before the request, want the 1 that waited", len(got))
	}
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

// Beside a call, a lane has an upload whose window is used up, and another app's request
// that has no place on the connection. While it waits it keeps none, also not one that the
// upload could have, and both go on when there is something for them.
func TestLaneThatWaitsBesideACallLeavesThePlaces(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const bound, payload = 8 * 1024, 5000
		lane := newTunnelFullLane(t, newUploadTestLaneBudget())
		h1 := newUploadTestH1()
		defer unregisterH1AckPriorityRoute(h1.ordinary)
		lane.client.RouteManager().UpdateTransportWithProperties(lane.transport, []Route{h1.ordinary}, h1.properties())
		send, underWay := h1.lanes.ordinary, []*protocol.Ack{}
		// what the connection sends beside the call, as large messages and small ones
		take := func() (count [2]int) {
			for synctest.Wait(); len(h1.ordinary) != 0; synctest.Wait() {
				message := <-h1.ordinary
				if send.of(ByteCount(cap(message))) == send.large {
					count[0] += 1
				} else {
					count[1] += 1
				}
				if pack := decodeSendPackLifecycleWirePack(t, message); !pack.Nack {
					underWay = append(underWay, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId})
				}
				returnLaneMessage(message, send)
				h1.datagrams.notePlaced(time.Now())
			}
			return
		}
		offered, left := 0, 0
		offer := func() bool {
			if lane.offer(groupRecoveryPacket(uint32(3000+offered*payload), 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, payload))) != 1 {
				return false
			}
			offered += 1
			return true
		}
		if !offer() {
			t.Fatal("premise: the lane refused the upload's first packet")
		}
		sequence := lane.laneZero()
		lane.client.boundWindowsByLine()
		sequence.windowLine.Store(&windowLine{bounded: true, limit: bound, answeredAt: time.Now()})
		sequence.resendQueue.budget.Count(windowLineByteCount())
		h1.datagrams.notePlaced(time.Now())
		lane.unpark()
		left += take()[0]
		lane.allowUpload(1000 + 1000*100)
		lane.countUpload()
		for offered < 4 && offer() {
			left += take()[0]
		}
		if left == 0 || offered <= left {
			t.Fatalf("premise: %d of the upload's %d messages left, and none waits", left, offered)
		}
		for range cap(send.small) {
			send.small <- struct{}{}
		}
		request := lane.startWith(1, 0, func(path *IpPath, update *multiClientChannelUpdate) []byte {
			return ipOosTcpPacketSequence(path, tcpFlagAck, 1000, bytes.Repeat([]byte{7}, 200))
		})
		if got := take(); len(request) != 1 || got != [2]int{} {
			t.Fatalf("premise: the lane took %d requests, and %v messages left without a place", len(request), got)
		}
		if taken := send.takenForTest(); taken[0] != 0 {
			t.Error("the lane waits, and keeps the place for a large message")
		}
		for range cap(send.small) {
			<-send.small
		}
		if got := take(); got != [2]int{0, 1} {
			t.Errorf("%v messages left when the request had a place, want the request", got)
		}
		for len(underWay) != 0 {
			ack := underWay[0]
			underWay = underWay[1:]
			lane.client.sendBuffer.Ack(lane.peer, ack, 0)
			left += take()[0]
		}
		if left != offered {
			t.Errorf("%d of the upload's %d messages left", left, offered)
		}
		send.requireFree(t)
	})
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

// A lane that needs no contract, and has sent its first message. The connection carries a
// call from now on.
func (self *h1TestLanes) open() Id {
	self.t.Helper()
	peer := NewId()
	self.client.ContractManager().AddNoContractPeer(peer)
	if !self.send(peer) || self.take(peer) != 1 {
		self.t.Fatal("premise: a lane that needs no contract sends nothing")
	}
	return peer
}

// Offers the next packet of an app's upload to the peer's lane.
func (self *h1TestLanes) send(peer Id) bool {
	self.t.Helper()
	channel := newPacketTransferTestChannel()
	channel.client, channel.args = self.client, &multiClientChannelArgs{Destination: RequireMultiHopId(peer)}
	parsed := groupRecoveryParsed(self.t, groupRecoveryPacket(1000+self.sent[peer], 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1200)))
	parsed.packet = MessagePoolCopy(parsed.packet)
	sent, err := channel.SendGroupDetailedWithAck(&parsedPacketGroup{ipPath: parsed.ipPath, packets: []parsedPacket{*parsed}, byteCount: ByteCount(len(parsed.packet))}, 0, true)
	if err != nil {
		self.t.Fatal(err)
	}
	if !sent {
		MessagePoolReturn(parsed.packet)
		return false
	}
	self.sent[peer] += 1200
	return true
}

// Takes what the connection sends beside a call, and returns how much it was. The given
// peers confirm theirs.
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
	self.h1.datagrams.notePlaced(time.Now())
	return
}

// The lanes that wait keep nothing of the connection, and another one still sends.
func (self *h1TestLanes) requireRoom(ready Id) {
	self.t.Helper()
	self.h1.lanes.ordinary.requireFree(self.t)
	if !self.send(ready) || self.take(ready) != 1 {
		self.t.Error("the message of another lane waits as well")
	}
}

func (self *h1TestLanes) close(cancel context.CancelFunc) {
	cancel()
	self.client.CloseAndWait(context.Background())
	synctest.Wait()
	self.take()
	self.h1.lanes.ordinary.requireFree(self.t)
	unregisterH1AckPriorityRoute(self.h1.ordinary)
}

// Several lanes of a phone's H1 connection wait for their next contract beside a call. A
// lane that has one still sends at once. Before, each of them kept room on the connection
// for the message it could not send yet, until none was left for the others.
func TestLanesThatWaitForAContractLeaveTheConnectionToOthers(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		id, secret := NewId(), bytes.Repeat([]byte{7}, 32)
		oob := &laneContractOob{ctx: ctx, openingByteCount: kib(16),
			granting: &grantingClientOob{sourceId: id, settings: DefaultContractManagerSettingsNoNetworkEvents(),
				destSecretKey: func(Id) ([]byte, bool) { return secret, true }},
			// a lane's first contract comes, and no other
			answerDelay: func(opening bool, count int) time.Duration {
				if opening && count == 1 {
					return laneContractControlDelay
				}
				return -1
			}}
		lanes := newH1TestLanes(t, ctx, id, oob, func(settings *ClientSettings) {
			settings.ContractManagerSettings.InitialContractTransferByteCount = kib(16)
		})
		defer lanes.close(cancel)
		ready := lanes.open()
		waiting, sent, left := make([]Id, 8), 0, 0
		for index := range waiting {
			waiting[index] = NewId()
		}
		for range 24 {
			for _, peer := range waiting {
				if lanes.send(peer) {
					sent += 1
				}
			}
			left += lanes.take(waiting...)
			time.Sleep(laneContractControlDelay)
			left += lanes.take(waiting...)
		}
		if left < len(waiting) || sent-left < len(waiting) {
			t.Fatalf("premise: %d of %d messages left, and no lane waits for a contract", left, sent)
		}
		lanes.requireRoom(ready)
	})
}

// As above, with lanes that wait until their peers confirm what they have. They get their
// messages while the connection has no room, so that each has more than its window holds.
func TestLanesWithAFullWindowLeaveTheConnectionToOthers(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		lanes := newH1TestLanes(t, ctx, NewId(), NewNoContractClientOob(), func(settings *ClientSettings) {
			settings.SendBufferSettings.ResendQueueMaxByteCount = kib(8)
		})
		defer lanes.close(cancel)
		ready, send := lanes.open(), lanes.h1.lanes.ordinary
		waiting, sent := make([]Id, 8), 0
		for index := range waiting {
			waiting[index] = lanes.open()
		}
		if !send.takeAllForTest() {
			t.Fatal("premise: the connection holds something already")
		}
		for _, peer := range waiting {
			for range 12 {
				if lanes.send(peer) {
					sent += 1
				}
			}
		}
		synctest.Wait()
		send.releaseAllForTest()
		left := lanes.take()
		if left < len(waiting) || sent-left < len(waiting) {
			t.Fatalf("premise: %d of %d messages left, and no lane has a full window", left, sent)
		}
		lanes.requireRoom(ready)
	})
}

// Beside a call, a phone's H1 connection has one place left. A lane that took it for its
// next message sends that, and needs no other.
func TestLaneSendsWithThePlaceItTookOnTheConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		lanes := newH1TestLanes(t, ctx, NewId(), NewNoContractClientOob(), func(settings *ClientSettings) {})
		defer lanes.close(cancel)
		ready := lanes.open()
		send := lanes.h1.lanes.ordinary
		if !send.takeAllForTest() {
			t.Fatal("premise: the connection holds something already")
		}
		<-send.small
		for range 3 {
			if !lanes.send(ready) || lanes.take(ready) != 1 {
				t.Error("the lane waits for a place beside its own")
			}
		}
		send.small <- struct{}{}
		send.releaseAllForTest()
		lanes.take(ready)
	})
}

// A lane that ends beside a call, with the connection's place for its next message in hand,
// leaves it to the others.
func TestLaneThatEndsLeavesThePlaceItHolds(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var beforeWrite atomic.Pointer[func()]
		lane := newTunnelFullLaneWithSettings(t, nil, 0, func(settings *SendBufferSettings) {
			settings.afterTransferWriteDeadlineForTest = func(time.Time) {
				if before := beforeWrite.Load(); before != nil {
					(*before)()
				}
			}
		})
		h1 := newUploadTestH1()
		defer unregisterH1AckPriorityRoute(h1.ordinary)
		lane.client.RouteManager().UpdateTransportWithProperties(lane.transport, []Route{h1.ordinary}, h1.properties())
		lane.unpark()
		lane.call(1)
		for synctest.Wait(); len(h1.datagrams.queue) != 0; synctest.Wait() {
			returnLaneMessage(<-h1.datagrams.queue, h1.lanes.datagrams)
		}
		send, held := h1.lanes.ordinary, [2]int{}
		before := func() {
			held = send.takenForTest()
			lane.client.Cancel()
		}
		beforeWrite.Store(&before)
		lane.upload(3000, 4000)
		synctest.Wait()
		if held == [2]int{} {
			t.Fatal("premise: the lane had no place before it wrote")
		}
		for 0 < len(h1.ordinary) {
			returnLaneMessage(<-h1.ordinary, send)
		}
		send.requireFree(t)
	})
}

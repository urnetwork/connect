package connect

import (
	"bytes"
	"context"
	"slices"
	"strings"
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
	retained, sendLane := newPlatformH1RetainedBudget(settings), settings.newH1SendLane()
	h1 := &uploadTestH1{
		ordinary:  newSendRoute(sendLane, settings.TransportBufferSize),
		acks:      make(chan []byte, settings.H1AckPriorityBufferSize),
		datagrams: newH1DatagramQueue(settings.H1AckPriorityBufferSize, settings.TransportBufferSize, &retained.datagrams),
		lanes:     h1SendLanes{ordinary: sendLane, acks: &retained.priority, datagrams: &retained.datagrams},
		limit:     int(DefaultClientSettings().MinimumMessageLenLimit()),
	}
	registerH1AckPriorityRoute(h1.ordinary, h1.acks)
	return h1
}

func (self *uploadTestH1) properties() TransferCarrierProperties {
	return TransferCarrierProperties{
		MaxMessageByteCount: self.limit,
		sendLane:            self.lanes.ordinary,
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

// Takes room of a connection that holds nothing yet.
func holdH1TestRoom(t *testing.T, lane *transportSendLane, byteCount ByteCount) {
	t.Helper()
	if sendLaneTestByteCount(lane) != 0 {
		t.Fatal("premise: the connection holds something already")
	}
	if taken, _ := lane.holdOrSubscribe(byteCount); !taken {
		t.Fatal("premise: an empty connection has no room")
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
		take := func(queue <-chan []byte, counted messageLane) (packets [][]byte) {
			for synctest.Wait(); len(queue) != 0; synctest.Wait() {
				message := <-queue
				pack := decodeSendPackLifecycleWirePack(t, message)
				for _, frame := range pack.Frames {
					packets = append(packets, bytes.Clone(frame.MessageBytes))
				}
				if !pack.Nack {
					lane.client.sendBuffer.Ack(lane.peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0)
				}
				returnLaneMessage(message, counted)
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

		holdH1TestRoom(t, send, send.byteLimit)
		if !datagrams.tryReserve(datagrams.byteLimit) {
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
		send.release(send.byteLimit)
		require("the upload", take(h1.ordinary, send), upload)
		for _, used := range []ByteCount{sendLaneTestByteCount(send), h1RetainedTestByteCount(datagrams)} {
			if used != 0 {
				t.Errorf("%d bytes are still held for messages that left", used)
			}
		}
	})
}

// An upload has used up the bound of a slow line, and more of it waits in line. A call's
// packets still leave at once, and so does another connection's short request, once the H1
// connection has room for it. What the lane took of that room it gives back each time, and
// the upload goes on when its messages arrive.
func TestCallAndRequestLeaveWhileTheLinesBoundHoldsAnUpload(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const bound = 8 * 1024
		lane := newTunnelFullLane(t, nil)
		h1 := newUploadTestH1()
		defer unregisterH1AckPriorityRoute(h1.ordinary)
		lane.client.RouteManager().UpdateTransportWithProperties(lane.transport, []Route{h1.ordinary}, h1.properties())
		send := h1.lanes.ordinary
		// what the connection sends of one kind, and what the peer may confirm of it
		underWay := []*protocol.Ack{}
		take := func(queue <-chan []byte, counted messageLane) (packets [][]byte) {
			for synctest.Wait(); len(queue) != 0; synctest.Wait() {
				message := <-queue
				pack := decodeSendPackLifecycleWirePack(t, message)
				for _, frame := range pack.Frames {
					packets = append(packets, bytes.Clone(frame.MessageBytes))
				}
				if !pack.Nack {
					underWay = append(underWay, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId})
				}
				returnLaneMessage(message, counted)
			}
			return
		}
		require := func(what string, got [][]byte, want [][]byte) {
			t.Helper()
			if !slices.EqualFunc(got, want, bytes.Equal) {
				t.Errorf("%s: the connection has %d packets, want %d in their order", what, len(got), len(want))
			}
			if used := sendLaneTestByteCount(send); used != 0 {
				t.Errorf("%s: the lane keeps %d bytes of the connection's room", what, used)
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

		holdH1TestRoom(t, send, send.byteLimit)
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
		send.release(send.byteLimit)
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
	})
}

// The lanes of a client to several peers, on the one H1 connection of a phone.
type h1TestLanes struct {
	t      *testing.T
	client *Client
	h1     *uploadTestH1
}

func newH1TestLanes(t *testing.T, ctx context.Context, id Id, oob OutOfBandControl, configure func(settings *ClientSettings)) *h1TestLanes {
	settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(16, mib(32))
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ControlPingTimeout = 0
	settings.Log = NewNoopLogger()
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	settings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
	configure(settings)
	lanes := &h1TestLanes{t: t, client: NewClient(ctx, id, oob, settings), h1: newUploadTestH1()}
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

func (self *h1TestLanes) send(peer Id) bool {
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: strings.Repeat("x", 1200)})
	sent := self.client.SendWithTimeout(frame, peer, func(error) {}, 0)
	if !sent {
		MessagePoolReturn(frame.MessageBytes)
	}
	return sent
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
	if used := sendLaneTestByteCount(self.h1.lanes.ordinary); used != 0 {
		self.t.Errorf("the lanes that wait keep %d of the connection's %d bytes", used, self.h1.lanes.ordinary.byteLimit)
	}
	if !self.send(ready) || self.take(ready) != 1 {
		self.t.Error("the message of another lane waits as well")
	}
}

func (self *h1TestLanes) close(cancel context.CancelFunc) {
	cancel()
	self.client.CloseAndWait(context.Background())
	synctest.Wait()
	self.take()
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
		holdH1TestRoom(t, send, send.byteLimit)
		for _, peer := range waiting {
			for range 12 {
				if lanes.send(peer) {
					sent += 1
				}
			}
		}
		synctest.Wait()
		send.release(send.byteLimit)
		left := lanes.take()
		if left < len(waiting) || sent-left < len(waiting) {
			t.Fatalf("premise: %d of %d messages left, and no lane has a full window", left, sent)
		}
		lanes.requireRoom(ready)
	})
}

// Beside a call, a phone's H1 connection has room for one message. A lane that took the
// room for its next one sends it, and needs no room beside its own.
func TestLaneSendsWithTheRoomItTookOnTheConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		lanes := newH1TestLanes(t, ctx, NewId(), NewNoContractClientOob(), func(settings *ClientSettings) {})
		defer lanes.close(cancel)
		ready := lanes.open()
		send := lanes.h1.lanes.ordinary
		others := send.byteLimit - 1
		holdH1TestRoom(t, send, others)
		for range 3 {
			if !lanes.send(ready) || lanes.take(ready) != 1 {
				t.Error("the lane waits for room beside its own")
			}
		}
		send.release(others)
		lanes.take(ready)
	})
}

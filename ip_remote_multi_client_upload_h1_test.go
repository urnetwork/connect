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
	retained  *platformH1RetainedBudget
	limit     int
}

func newUploadTestH1() *uploadTestH1 {
	settings := DefaultPlatformTransportSettings()
	ApplyMobilePlatformTransportMemoryPolicy(settings, mib(32))
	settings.H1AckPriorityBufferSize = 8
	retained := newPlatformH1RetainedBudget(settings)
	h1 := &uploadTestH1{
		ordinary:  make(Route, settings.TransportBufferSize),
		acks:      make(chan []byte, settings.H1AckPriorityBufferSize),
		datagrams: newH1DatagramQueue(settings.H1AckPriorityBufferSize, settings.TransportBufferSize, &retained.datagrams),
		retained:  retained,
		limit:     int(DefaultClientSettings().MinimumMessageLenLimit()),
	}
	registerH1AckPriorityRoute(h1.ordinary, h1.acks)
	return h1
}

func (self *uploadTestH1) properties() TransferCarrierProperties {
	return TransferCarrierProperties{
		MaxMessageByteCount: self.limit,
		h1SendRetained:      &self.retained.send,
		h1PriorityRetained:  &self.retained.priority,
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
			self.retained.lane(kind).release(byteCounts[index])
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
		send, datagrams := &h1.retained.send, &h1.retained.datagrams
		// what the connection sends of one kind
		take := func(queue <-chan []byte, retained *platformH1RetainedLane) (packets [][]byte) {
			for synctest.Wait(); len(queue) != 0; synctest.Wait() {
				message := <-queue
				pack := decodeSendPackLifecycleWirePack(t, message)
				for _, frame := range pack.Frames {
					packets = append(packets, bytes.Clone(frame.MessageBytes))
				}
				if !pack.Nack {
					lane.client.sendBuffer.Ack(lane.peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0)
				}
				returnH1RetainedMessage(message, retained)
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

		if !send.tryReserve(send.byteLimit) || !datagrams.tryReserve(datagrams.byteLimit) {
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
		for _, retained := range []*platformH1RetainedLane{send, datagrams} {
			if used := h1RetainedTestByteCount(retained); used != 0 {
				t.Errorf("%d bytes are still held for messages that left", used)
			}
		}
	})
}

// Several lanes of a phone's H1 connection wait for their next contract beside a call. A
// lane that has one still sends at once. Before, each of them kept room on the connection
// for the message it could not send yet, until none was left for the others.
func TestLanesThatWaitForAContractLeaveTheConnectionToOthers(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(16, mib(32))
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.ControlPingTimeout = 0
		settings.Log = NewNoopLogger()
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		settings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
		settings.ContractManagerSettings.InitialContractTransferByteCount = kib(16)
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
		client := NewClient(ctx, id, oob, settings)
		h1 := newUploadTestH1()
		defer unregisterH1AckPriorityRoute(h1.ordinary)
		client.RouteManager().UpdateTransportWithProperties(NewSendGatewayTransportWithType(TransportTypeH1), []Route{h1.ordinary}, h1.properties())
		send := func(peer Id) bool {
			frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: strings.Repeat("x", 1200)})
			sent := client.SendWithTimeout(frame, peer, func(error) {}, 0)
			if !sent {
				MessagePoolReturn(frame.MessageBytes)
			}
			return sent
		}
		// what the connection sends for each lane, beside a call
		take := func(peers ...Id) (count int) {
			for synctest.Wait(); len(h1.ordinary) != 0; synctest.Wait() {
				message := <-h1.ordinary
				pack := decodeSendPackLifecycleWirePack(t, message)
				for _, peer := range peers {
					if client.sendBuffer.Ack(peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0) {
						count += len(pack.Frames)
						break
					}
				}
				returnH1RetainedMessage(message, &h1.retained.send)
			}
			h1.datagrams.placedAt.Store(time.Now().UnixNano())
			return
		}
		ready := NewId()
		client.ContractManager().AddNoContractPeer(ready)
		if !send(ready) || take(ready) != 1 {
			t.Fatal("premise: the lane that needs no contract sends nothing")
		}
		waiting, sent, left := make([]Id, 8), 0, 0
		for index := range waiting {
			waiting[index] = NewId()
		}
		for range 24 {
			for _, peer := range waiting {
				if send(peer) {
					sent += 1
				}
			}
			left += take(waiting...)
			time.Sleep(laneContractControlDelay)
			left += take(waiting...)
		}
		if left < len(waiting) || sent-left < len(waiting) {
			t.Fatalf("premise: %d of %d messages left, and no lane waits for a contract", left, sent)
		}
		if used := h1RetainedTestByteCount(&h1.retained.send); used != 0 {
			t.Errorf("lanes that wait for a contract keep %d of the connection's %d bytes", used, h1.retained.send.byteLimit)
		}
		if !send(ready) || take(ready) != 1 {
			t.Error("the message of another lane waits as well")
		}
		cancel()
		client.CloseAndWait(context.Background())
		synctest.Wait()
		take()
	})
}

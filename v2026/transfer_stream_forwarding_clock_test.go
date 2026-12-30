// A stream's lease waits for the platform clock while ordinary data already
// flows over the platform. Both proofs of a multihop stream can come in that
// wait. Each comes on one delivery, and nothing asks for it again.
package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// A client with the ordinary stream lifecycle and one StreamOpen for the
// middle station of path. Its clock answers only when the test asks.
type streamForwardingClockEndpoint struct {
	client  *Client
	manager *StreamManager
	tracker *streamOpenTestTracker
	open    *protocol.StreamOpen
}

func newStreamForwardingClockEndpoint(t *testing.T) *streamForwardingClockEndpoint {
	t.Helper()
	client := newBootstrapClockClient(t, &bootstrapClockOob{
		send: func(_ context.Context, clockId Id, callback OobResultFunction) {
			respondBootstrapClock(clockId, time.Now().UnixMilli(), callback)
		},
	})
	return &streamForwardingClockEndpoint{
		client: client, manager: client.streamManager,
		tracker: newStreamOpenTestTracker(client.streamManager.streamBuffer),
	}
}

// The platform orders the hops by logical endpoint id, so the lower endpoint
// has the middle station as its destination.
func (self *streamForwardingClockEndpoint) prepareOpen(streamId, peerId, middleId Id) {
	self.open = newBootstrapClockOpen(time.Now().UnixMilli())
	self.open.StreamId, self.open.PathHasIntermediaries = streamId.Bytes(), proto.Bool(true)
	if peerId.LessThan(self.client.ClientId()) {
		self.open.SourceId, self.open.DestinationId = middleId.Bytes(), nil
	} else {
		self.open.DestinationId = middleId.Bytes()
	}
}

// Delivers the clock, and with it the parked StreamOpen, then returns the
// binding of the stream, whose own work is held until the test ends.
func (self *streamForwardingClockEndpoint) binding(t *testing.T) *streamForwardingBinding {
	t.Helper()
	streamId := RequireIdFromBytes(self.open.StreamId)
	publication := self.tracker.expectPublication(streamId)
	t.Cleanup(publication.resume)
	self.manager.requestAuthorizationClock()
	publication.wait(t)
	return self.sequence(streamId).forwarding
}

func (self *streamForwardingClockEndpoint) sequence(streamId Id) *StreamSequence {
	self.manager.streamBuffer.mutex.Lock()
	defer self.manager.streamBuffer.mutex.Unlock()
	return self.manager.streamBuffer.streamSequencesByStreamId[streamId]
}

// One signed contract goes over the platform and is acknowledged once.
func streamForwardingOneDelivery(t *testing.T, contract *sequenceContract, source, destination *Client, reciprocal bool) streamForwardingGrant {
	t.Helper()
	ctx, path, sequenceId, messageId := t.Context(), contract.path, NewId(), NewId()
	sourcePlatform := newPlatformReceiveOwner(path.SourceId, ctx.Done(), nil, true)
	destinationPlatform := newPlatformReceiveOwner(path.DestinationId, ctx.Done(), nil, true)
	offer := newStreamForwardingOffer(contract, sequenceId, messageId, time.Now(), reciprocal)
	if offer == nil {
		t.Fatal("signed contract made no offer")
	}
	offer.sequenceNumber = 1
	sender := &SendSequence{ctx: ctx, client: source, destination: path.DestinationId, sequenceId: sequenceId}
	sender.forwardingOffer.Store(offer)
	receiver := &ReceiveSequence{ctx: ctx, client: destination, sequenceId: sequenceId, source: TransferPath{SourceId: path.SourceId}}
	receiver.noteStreamForwardingIntroduction(&receiveItem{
		transferItem: transferItem{messageId: messageId, sequenceNumber: 1},
		ack:          true,
		decodedOwner: &decodedPackOwner{receivePack: ReceivePack{
			carrier: &receivePackCarrier{provenance: destinationPlatform.provenance(platformReceiveH1)},
		}},
	}, contract, offer.wire[:])
	ack := &protocol.Ack{StreamForwardingAcceptance: receiver.streamForwardingDeliveryAcceptance(
		sequenceAck{messageId: messageId, sequenceNumber: 1})}
	sender.acceptStreamForwardingAck(receiveAckMessage{messageId: messageId, sequenceId: sequenceId}, 1, true,
		streamForwardingIngress(path.Reverse().LocalMask(),
			&receivePackCarrier{provenance: sourcePlatform.provenance(platformReceiveH1)}, ack))
	return offer.grant
}

// The platform can take the lease back while it waits. No proof outlives that.
func TestStreamForwardingProofsEndWithTheWaitingLease(t *testing.T) {
	for _, end := range []struct {
		name string
		run  func(*streamForwardingClockEndpoint, Id)
	}{
		{"closed", func(device *streamForwardingClockEndpoint, streamId Id) {
			device.manager.retireStreamAuthorization(streamId, device.open.AuthorizationGeneration)
		}},
		{"left out of a reset", func(device *streamForwardingClockEndpoint, streamId Id) {
			device.manager.retireAbsentAuthorizations(map[Id]bool{})
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			device, exit := newStreamForwardingClockEndpoint(t), newStreamForwardingClockEndpoint(t)
			path := TransferPath{SourceId: device.client.ClientId(), DestinationId: exit.client.ClientId(), StreamId: NewId()}
			device.prepareOpen(path.StreamId, path.DestinationId, NewId())
			queueBootstrapClockOpen(t, device.manager, device.open)
			deliver := func() streamForwardingGrant {
				return streamForwardingOneDelivery(t, testStreamForwardingContractForPath(t, time.Now(), path), device.client, exit.client, false)
			}
			staged := func() streamForwardingGrant {
				buffer := device.manager.streamBuffer
				buffer.mutex.Lock()
				defer buffer.mutex.Unlock()
				return buffer.pendingForwardingEnrollments[path.StreamId].grant
			}
			grant := deliver()
			device.manager.retireStreamAuthorization(path.StreamId, NewId().Bytes())
			if staged() != grant {
				t.Fatal("the waiting lease lost its proof, or lost it to another generation's end")
			}
			end.run(device, path.StreamId)
			if late := deliver(); staged() == late {
				t.Fatal("a retired lease took a proof")
			}
			device.manager.requestAuthorizationClock()
			if device.sequence(path.StreamId) != nil {
				t.Fatal("the clock opened a retired stream")
			}
		})
	}
}

// Either endpoint, or both, can still wait for the clock when the proofs come.
// The exit's data has to find the route between the stations afterwards,
// since the platform route may be gone by then.
func TestStreamForwardingProofsOutlastTheClockWait(t *testing.T) {
	for _, wait := range []struct {
		name         string
		device, exit bool
	}{
		{name: "neither waits"},
		{name: "the device waits", device: true},
		{name: "the exit waits", exit: true},
		{name: "both wait", device: true, exit: true},
	} {
		t.Run(wait.name, func(t *testing.T) {
			device, exit := newStreamForwardingClockEndpoint(t), newStreamForwardingClockEndpoint(t)
			path := TransferPath{SourceId: device.client.ClientId(), DestinationId: exit.client.ClientId(), StreamId: NewId()}
			middleId := NewId()
			device.prepareOpen(path.StreamId, path.DestinationId, middleId)
			exit.prepareOpen(path.StreamId, path.SourceId, middleId)
			endpoints := []struct {
				name string
				*streamForwardingClockEndpoint
				waits bool
			}{{"device", device, wait.device}, {"exit", exit, wait.exit}}
			for _, endpoint := range endpoints {
				if endpoint.waits {
					queueBootstrapClockOpen(t, endpoint.manager, endpoint.open)
				}
			}
			now := time.Now()
			forward := streamForwardingOneDelivery(t, testStreamForwardingContractForPath(t, now, path),
				device.client, exit.client, false)
			reverse := streamForwardingOneDelivery(t, testStreamForwardingContractForPath(t, now, path.Reverse()),
				exit.client, device.client, true)

			var binding *streamForwardingBinding
			for _, endpoint := range endpoints {
				if !endpoint.waits {
					queueBootstrapClockOpen(t, endpoint.manager, endpoint.open)
				}
				if endpoint.sequence(path.StreamId) != nil {
					t.Fatalf("the %s opened the stream before it had the clock", endpoint.name)
				}
				binding = endpoint.binding(t)
				association := binding.association.Load()
				if !association.live() || association.grant != forward {
					t.Errorf("the %s lost the agreement for the device's data", endpoint.name)
					continue
				}
				if reciprocal := association.reciprocal.Load(); !reciprocal.live() || reciprocal.grant != reverse {
					t.Errorf("the %s lost the agreement for the exit's data", endpoint.name)
				}
			}
			if t.Failed() {
				return
			}

			// the exit's, the last of the two
			answer := marshalStreamForwardingTestFrame(t, &protocol.TransferFrame{
				TransferPath: binding.association.Load().sendPath.ToProtobuf(),
				Pack: &protocol.Pack{
					MessageId: NewId().Bytes(), SequenceId: reverse.sequenceId.Bytes(), ForceStream: true,
					Frames: []*protocol.Frame{{MessageType: protocol.MessageType_IpIpPacketFromProvider,
						MessageBytes: []byte("synthetic answer"), Raw: true}},
				},
			})
			if !(streamForwardingWrite{inner: answer, contractId: &reverse.contractId}).matches(binding) {
				t.Error("the exit's data has no route without the platform")
			}
		})
	}
}

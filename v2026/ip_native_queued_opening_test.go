// Exercises optional queued opening evidence without a network or a clock.
package connect

import (
	"bytes"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestQueuedOpeningObservationRequiresLiveBoundFlow(t *testing.T) {
	for _, test := range []struct {
		name       string
		bound      bool
		winnerSeen bool
	}{
		{name: "unbound"},
		{name: "before_winner", bound: true},
		{name: "after_winner", bound: true, winnerSeen: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNativeSynAttestationFixture(t, 4)
			if !test.bound {
				fixture.update.synRetry = nil
			}
			fixture.prepare(fixture.group)
			request := fixture.group.synRetry
			if request == nil || (request.update != nil) != test.bound {
				t.Fatal("ordinary retry preparation did not produce the intended binding")
			}
			providerId, sequenceId, generationId := NewId(), NewId(), NewId()
			const ordinal = 7
			sequence := &SendSequence{
				ctx: fixture.update.context(), sequenceId: sequenceId, destination: providerId,
				resendQueue: newResendQueue(nil, 0),
			}
			channel := &multiClientChannel{
				args: &multiClientChannelArgs{Destination: RequireMultiHopId(providerId)},
				client: &Client{sendBuffer: &SendBuffer{
					sendSequencesBySequenceId: map[Id]*SendSequence{sequenceId: sequence},
				}},
			}
			group := fixture.group
			group.completionClient = channel
			offer := &connectSynOffer{}
			offer.materialized.Store(true)
			group.connectSynOffer = offer
			opening := &nativeRaceOpening{source: sequence.ctx.Done(), ordinal: ordinal, offer: offer}
			if test.bound && !test.winnerSeen {
				fixture.update.race = &multiClientChannelUpdateRace{
					clientStates: map[*multiClientChannel]*multiClientChannelRaceClientState{
						channel: {connectedOpening: opening},
					},
				}
			}
			item := &sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: ordinal}}
			item.acks.add(sendAckRecord{target: group})
			sequence.resendQueue.Add(item)
			payload, err := proto.Marshal(&protocol.QueuedOpeningOwned{
				SequenceId: sequenceId.Bytes(), OpeningOrdinal: ordinal, GenerationId: generationId.Bytes(),
			})
			if err != nil {
				t.Fatal(err)
			}
			channel.observeQueuedOpeningOwned(SourceId(providerId), &protocol.Frame{
				MessageType: protocol.MessageType_TransferQueuedOpeningOwned, MessageBytes: payload,
			}, Peer{})
			var expected Id
			if test.bound && !test.winnerSeen {
				expected = generationId
			}
			if opening.ownedGeneration != expected || offer.orderedAnswer.Load() || channel.connectSynAnswersPending.Load() {
				t.Fatal("ownership was saved outside a live race or changed the opening's deadline")
			}
		})
	}
}

func TestQueuedOpeningOptionalAckPreservesOrdinaryAckInBothCodecs(t *testing.T) {
	original := &protocol.Ack{MessageId: NewId().Bytes(), SequenceId: NewId().Bytes(), ConnectedRaceReset: 2}
	ordinary, err := proto.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	cancellation := &queuedOpeningCancellation{openingOrdinal: 1, resetOrdinal: 3, generation: NewId()}
	payload, err := proto.Marshal(cancellation.protocol())
	if err != nil {
		t.Fatal(err)
	}
	appendResult := func(body []byte, result []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(body, 18, protowire.BytesType), result)
	}
	for _, test := range []struct {
		name   string
		body   []byte
		result *queuedOpeningCancellation
	}{
		{name: "legacy", body: ordinary},
		{name: "bounded", body: appendResult(bytes.Clone(ordinary), payload), result: cancellation},
		{name: "repeated", body: appendResult(appendResult(bytes.Clone(ordinary), payload), payload)},
		{name: "outside_bound", body: appendResult(bytes.Clone(ordinary), make([]byte, queuedOpeningFeedbackMaxBytes+1))},
	} {
		t.Run(test.name, func(t *testing.T) {
			var owned decodedTransferFrame
			allocated, ok := decodeAck(test.body)
			if !ok || !decodeAckOwned(test.body, &owned) {
				t.Fatal("compact codec refused an ordinary cumulative ACK")
			}
			legacy := &protocol.Ack{}
			if err := decodeLegacyAck(test.body, legacy); err != nil {
				t.Fatal(err)
			}
			for _, ack := range []*protocol.Ack{allocated, &owned.ack, legacy} {
				handoff, err := receiveAckMessageFromProtocol(ack)
				if err != nil || !bytes.Equal(ack.MessageId, original.MessageId) ||
					!bytes.Equal(ack.SequenceId, original.SequenceId) || handoff.connectedRaceReset != original.ConnectedRaceReset {
					t.Fatalf("ordinary contents changed: %v", err)
				}
				var result *queuedOpeningCancellation
				if handoff.details != nil {
					result = handoff.details.queuedOpeningCancellation
				}
				if (result == nil) != (test.result == nil) || result != nil && *result != *test.result {
					t.Fatal("unexpected optional cancellation")
				}
			}
		})
	}
}

func TestQueuedOpeningAckRetryKeepsOnlyItsOwnHead(t *testing.T) {
	window := newSequenceAckWindow()
	result := &queuedOpeningCancellation{openingOrdinal: 1, resetOrdinal: 4, generation: NewId()}
	reset := sequenceAck{sequenceNumber: 4, messageId: NewId()}
	reset.setQueuedOpeningCancellation(result)
	head := sequenceAck{sequenceNumber: 5, messageId: NewId(), connectedRaceReset: 1}
	window.Update(reset)
	window.Update(head)
	taken, _ := window.takeResponse(nil, ackResponseMaxCount)
	if len(taken) != 1 || taken[0].queuedOpeningCancellation() != result || taken[0].connectedRaceReset != 1 {
		t.Fatal("initial cumulative emission did not retain both optional results")
	}
	window.Update(sequenceAck{sequenceNumber: head.sequenceNumber, messageId: head.messageId})
	retry := window.Snapshot(true).headAck
	if retry.queuedOpeningCancellation() != result || retry.connectedRaceReset != 1 {
		t.Fatal("same-head retry did not retain both optional results")
	}
	window.Update(sequenceAck{sequenceNumber: 6, messageId: NewId()})
	progress := window.Snapshot(false).headAck
	if progress.queuedOpeningCancellation() != nil || progress.connectedRaceReset != 0 {
		t.Fatal("unrelated cumulative progress inherited an already emitted result")
	}
	window.Restore(taken)
	restored := window.Snapshot(false).headAck
	if restored.queuedOpeningCancellation() != result || restored.connectedRaceReset != 1<<16|1 {
		t.Fatal("unwritten response lost its exact reset identities")
	}
}

// An exit's report of an opening packet travels with the packets that are ready
// with it, and costs no message of its own.
func TestQueuedOpeningReportJoinsReadyPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		ready := make(chan struct{})
		f := &receiveRootCutFixture{windowRoundFixture: newWindowRoundFixture(t, func(send *SendBufferSettings) {
			send.SequenceBufferSize = 8
			send.beforeRunSendSequenceForTest = func(sendSequenceId) { <-ready }
		}, nil, TransportTypeH1)}
		sendPacket := func(number int) {
			if frame := f.packetFrame(number); !f.sender.SendWithTimeout(frame, f.receiver.ClientId(), func(error) {}, 0) {
				MessagePoolReturn(frame.MessageBytes)
				t.Error("the sender refused a packet inside its window")
			}
		}
		sendPacket(1)
		const ordinal = 7
		opening := &providerRaceOpening{source: f.ctx.Done(), ordinal: ordinal, generation: NewId()}
		receipt := &receiveDeliveryReceipt{required: true, connectRace: true, queuedOpeningFeedback: true,
			queue: &receiveDeliveryQueue{sequence: &ReceiveSequence{ctx: f.ctx, sequenceId: NewId()}}}
		receipt.ack.sequenceNumber = ordinal
		owner := &providerReliablePacket{
			provider: &RemoteUserNatProvider{ctx: f.ctx, client: f.sender}, source: SourceId(f.receiver.ClientId()),
			peer:      Peer{ProvideMode: protocol.ProvideMode_Network},
			operation: &receiveDeliveryOperation{claim: &receiveDeliveryClaim{receipt: receipt}},
		}
		owner.publishQueuedOpeningOwned(&TcpSequence{ctx: f.ctx, connectedRace: opening})
		sendPacket(2)
		close(ready)

		kinds := []protocol.MessageType{}
		for _, frame := range f.take(f.senderOut).pack.Frames {
			kinds = append(kinds, frame.MessageType)
		}
		if !slices.Equal(kinds, []protocol.MessageType{protocol.MessageType_IpIpPacketFromProvider,
			protocol.MessageType_TransferQueuedOpeningOwned, protocol.MessageType_IpIpPacketFromProvider}) {
			t.Fatalf("the first message of the lane carries %v, want the report between the two packets", kinds)
		}
	})
}

package connect

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An encrypted companion reply waits in a sequence of our server role and a
// companion session. The per-class lookup never reads those keys, so a peer
// that stopped acknowledging looked drained in every class.
func TestResendQueuesIncludeEveryRoleAndSession(t *testing.T) {
	destinationId := NewId()
	transferFrameBytes, err := proto.Marshal(&protocol.TransferFrame{
		Pack: &protocol.Pack{Frames: []*protocol.Frame{{MessageType: protocol.MessageType_TestSimpleMessage}}},
	})
	AssertEqual(t, err, nil)
	newSequence := func(companion bool, role sequenceTlsRole, itemCount int) *SendSequence {
		sequence := &SendSequence{
			sequenceId:          NewId(),
			destination:         destinationId,
			companionContract:   companion,
			encryptionRole:      role,
			encryptionCompanion: companion,
			resendQueue:         newResendQueue(nil, 0),
		}
		for i := range itemCount {
			sequence.resendQueue.Add(&sendItem{
				transferItem: transferItem{
					messageId: NewId(), sequenceNumber: uint64(i), messageByteCount: 64,
				},
				transferFrameBytes: transferFrameBytes,
			})
		}
		return sequence
	}
	idle := newSequence(false, sequenceTlsRoleClient, 0)
	waiting := newSequence(true, sequenceTlsRoleServer, 2)
	client := &Client{sendBuffer: &SendBuffer{
		sendSequences: map[sendSequenceId]*SendSequence{idle.id(): idle, waiting.id(): waiting},
		// a live sequence can appear in both tables
		sendSequencesByDestination: map[Id]map[*SendSequence]bool{destinationId: {waiting: true}},
	}}

	for _, companionContract := range []bool{false, true} {
		for _, forceStream := range []bool{false, true} {
			itemCount, byteCount, _ := client.ResendQueueSize(destinationId, MultiHopId{}, companionContract, forceStream)
			AssertEqual(t, itemCount, 0)
			AssertEqual(t, byteCount, ByteCount(0))
		}
	}

	queues := client.ResendQueues(destinationId)
	AssertEqual(t, len(queues), 2)
	for _, queue := range queues {
		if queue.SequenceId == idle.sequenceId {
			AssertEqual(t, queue.ItemCount, 0)
			continue
		}
		AssertEqual(t, queue.SequenceId, waiting.sequenceId)
		AssertEqual(t, queue.CompanionContract, true)
		AssertEqual(t, queue.ItemCount, 2)
		AssertEqual(t, queue.ByteCount, ByteCount(2*len(transferFrameBytes)))
		AssertEqual(t, queue.MessageTypes, []protocol.MessageType{
			protocol.MessageType_TestSimpleMessage, protocol.MessageType_TestSimpleMessage,
		})
	}
	AssertEqual(t, len(client.ResendQueues(NewId())), 0)
}

// Received sequences are keyed by the full source path. A peer's sequences are
// found by its id alone, on the direct path and on a stream.
func TestReceiveQueuesIncludeEveryPathFromTheSource(t *testing.T) {
	sourceId := NewId()
	receiveSequences := map[receiveSequenceId]*ReceiveSequence{}
	for _, source := range []TransferPath{
		SourceId(sourceId),
		{SourceId: sourceId, StreamId: NewId()},
		SourceId(NewId()),
	} {
		sequence := &ReceiveSequence{
			sequenceId:     NewId(),
			source:         source,
			encryptionRole: sequenceTlsRoleServer,
			receiveQueue:   newReceiveQueue(nil, 0),
		}
		sequence.receiveQueue.Add(&receiveItem{transferItem: transferItem{
			messageId: NewId(), sequenceNumber: 1, messageByteCount: 64,
		}})
		receiveSequences[sequence.id()] = sequence
	}
	client := &Client{receiveBuffer: &ReceiveBuffer{receiveSequences: receiveSequences}}

	queues := client.ReceiveQueues(sourceId)
	AssertEqual(t, len(queues), 2)
	for _, queue := range queues {
		AssertEqual(t, queue.ItemCount, 1)
		AssertEqual(t, queue.ByteCount, ByteCount(64))
	}
	AssertEqual(t, len(client.ReceiveQueues(NewId())), 0)
}

package connect

import (
	"bytes"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
)

func TestNativeConnectedResetRecoversLostCumulativeWireAck(t *testing.T) {
	testNativeRetainedRaceReset(t, true, false, retainedNativeRaceLostWireAck)
}

// Capture immutable scalars at the real source's retained Pack publication.
type nativeResetWireOwner struct {
	source     Id
	provider   Id
	sequenceId Id
	messageId  Id
	ordinal    uint64
}

func nativeResetWireOwnerOf(source *SendSequence) *nativeResetWireOwner {
	ordinal := source.nextSequenceNumber - 1
	item := source.resendQueue.GetBySequenceNumber(ordinal)
	if item == nil {
		return nil
	}
	return &nativeResetWireOwner{
		source: source.client.ClientId(), provider: source.destination,
		sequenceId: source.sequenceId, messageId: item.messageId, ordinal: ordinal,
	}
}

func (self *nativeResetWireOwner) matchesReturn(path *protocol.TransferPath, ack *protocol.Ack) bool {
	return self != nil && path != nil && bytes.Equal(path.SourceId, self.provider[:]) &&
		bytes.Equal(path.DestinationId, self.source[:]) && bytes.Equal(ack.SequenceId, self.sequenceId[:]) &&
		bytes.Equal(ack.MessageId, self.messageId[:])
}

type nativeResetWireAck struct {
	outcome        uint32
	providerCopies int32
	sourceResends  int32
}

type nativeResetAckWireLoss struct {
	predecessor      atomic.Pointer[nativeResetWireOwner]
	reset            atomic.Pointer[nativeResetWireOwner]
	providerCopies   atomic.Int32
	providerAccepted atomic.Int32
	sourceResends    atomic.Int32
	resetAcks        atomic.Int32
	predecessorAck   chan struct{}
	firstAck         chan nativeResetWireAck
	nextAck          chan nativeResetWireAck
}

func newNativeResetAckWireLoss() *nativeResetAckWireLoss {
	return &nativeResetAckWireLoss{
		predecessorAck: make(chan struct{}, 1),
		firstAck:       make(chan nativeResetWireAck, 1),
		nextAck:        make(chan nativeResetWireAck, 1),
	}
}

func (self *nativeResetAckWireLoss) observeSend(event TransferWireMessageObservation) {
	reset := self.reset.Load()
	if reset != nil && event.Resend && event.MessageId == reset.messageId && event.SequenceNumber == reset.ordinal {
		self.sourceResends.Add(1)
	}
}

func (self *nativeResetAckWireLoss) observeProvider(event TransferProgressEvent) {
	reset := self.reset.Load()
	if reset == nil || event.NoAck || event.ClientId != reset.provider || event.PeerId != reset.source ||
		event.SequenceId != reset.sequenceId || event.MessageId != reset.messageId || event.SequenceNumber != reset.ordinal {
		return
	}
	switch event.Stage {
	case "receive_pack_begin":
		self.providerCopies.Add(1)
	case "receive_pack_end":
		if event.Success {
			self.providerAccepted.Add(1)
		}
	}
}

// Only the first exact proof-bearing frame is lost after local transmission.
// The original and the retry remain entirely under the ordinary Transfer paths.
func (self *nativeResetAckWireLoss) dropFirst(transfer *protocol.TransferFrame, ack *protocol.Ack) bool {
	if ack == nil || ack.Selective || ack.DeliveredImmediately || ack.ImmediateSequenceNumber != nil ||
		len(ack.MissingContractId) != 0 {
		return false
	}
	if self.predecessor.Load().matchesReturn(transfer.TransferPath, ack) {
		select {
		case self.predecessorAck <- struct{}{}:
		default:
		}
	}
	if !self.reset.Load().matchesReturn(transfer.TransferPath, ack) {
		return false
	}
	observed := nativeResetWireAck{
		outcome: ack.ConnectedRaceReset, providerCopies: self.providerCopies.Load(), sourceResends: self.sourceResends.Load(),
	}
	switch self.resetAcks.Add(1) {
	case 1:
		self.firstAck <- observed
		return observed.outcome != 0
	case 2:
		self.nextAck <- observed
	}
	return false
}

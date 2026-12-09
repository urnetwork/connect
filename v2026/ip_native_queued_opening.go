// Optional ownership evidence for exact native openings canceled before dial.
package connect

import (
	"context"
	"math"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

const queuedOpeningFeedbackMaxBytes = 64

const (
	queuedOpeningPending uint32 = iota
	queuedOpeningDialing
	queuedOpeningCanceled
)

// Keep ACK-window state independent of the pooled protocol wrapper.
type queuedOpeningCancellation struct {
	openingOrdinal uint64
	resetOrdinal   uint64
	generation     Id
}

func queuedOpeningCancellationFromProtocol(message *protocol.QueuedOpeningCancellation) *queuedOpeningCancellation {
	if message == nil || message.OpeningOrdinal >= message.ResetOrdinal ||
		message.ResetOrdinal-message.OpeningOrdinal > math.MaxUint16 {
		return nil
	}
	generation, err := IdFromBytes(message.GenerationId)
	if err != nil || generation == (Id{}) {
		return nil
	}
	return &queuedOpeningCancellation{
		openingOrdinal: message.OpeningOrdinal,
		resetOrdinal:   message.ResetOrdinal,
		generation:     generation,
	}
}

func (self *queuedOpeningCancellation) protocol() *protocol.QueuedOpeningCancellation {
	if self == nil {
		return nil
	}
	return &protocol.QueuedOpeningCancellation{
		OpeningOrdinal: self.openingOrdinal,
		ResetOrdinal:   self.resetOrdinal,
		GenerationId:   self.generation.Bytes(),
	}
}

// Publishes at most one ownership record after the original entered its live
// TCP queue. Transfer owns only the small independent reverse frame.
func (self *providerReliablePacket) publishQueuedOpeningOwned(sequence *TcpSequence) {
	opening := sequence.connectedRace
	receipt := self.connectedRaceReceipt()
	if opening == nil || opening.generation == (Id{}) || receipt == nil || !receipt.queuedOpeningFeedback ||
		receipt.ack.sequenceNumber != opening.ordinal || receipt.queue.sequence.ctx.Done() != opening.source ||
		sequence.ctx.Err() != nil || !opening.ownershipPublished.CompareAndSwap(false, true) {
		return
	}
	provider := self.provider
	if provider == nil || provider.client == nil || provider.ctx.Err() != nil {
		return
	}
	payload, err := proto.Marshal(&protocol.QueuedOpeningOwned{
		SequenceId:     receipt.queue.sequence.sequenceId.Bytes(),
		OpeningOrdinal: opening.ordinal,
		GenerationId:   opening.generation.Bytes(),
	})
	if err != nil || len(payload) > queuedOpeningFeedbackMaxBytes {
		return
	}
	mode := provider.sourceReturnProvideMode(self.source.SourceId, self.peer.ProvideMode)
	key := providerReplyTransferKey(self.peer.TransferKey, mode)
	options := providerReturnTransferOptions(provider.client.settings.DefaultTransferOpts, mode, key)
	provider.client.SendWithTimeout(&protocol.Frame{
		MessageType:  protocol.MessageType_TransferQueuedOpeningOwned,
		MessageBytes: payload,
	}, self.source.SourceId, func(error) {}, 0, options, key, Ctx(provider.ctx))
}

// Uses the current live send item as the only lookup owner. It releases queue
// locks before reading the race under the flow lock used by winner selection.
func (self *multiClientChannel) observeQueuedOpeningOwned(source TransferPath, frame *protocol.Frame, peer Peer) {
	if self.client == nil || !self.isConnectSynReturnSource(source) || peer.aheadOfGap ||
		frame.Raw || len(frame.MessageBytes) > queuedOpeningFeedbackMaxBytes {
		return
	}
	var message protocol.QueuedOpeningOwned
	if err := proto.Unmarshal(frame.MessageBytes, &message); err != nil {
		return
	}
	sequenceId, sequenceErr := IdFromBytes(message.SequenceId)
	generation, generationErr := IdFromBytes(message.GenerationId)
	if sequenceErr != nil || generationErr != nil || generation == (Id{}) {
		return
	}
	buffer := self.client.sendBuffer
	buffer.mutex.Lock()
	sequence := buffer.sendSequencesBySequenceId[sequenceId]
	buffer.mutex.Unlock()
	if sequence == nil || sequence.destination != source.SourceId || sequence.ctx.Err() != nil {
		return
	}
	group := sequence.queuedOpeningGroup(message.OpeningOrdinal)
	if group == nil || group.completionClient != self || group.synRetry == nil || group.synRetry.update == nil {
		return
	}
	update := group.synRetry.update
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if update.race == nil || update.IsDone() || update.sourceReset.Load() {
		return
	}
	state := update.race.clientStates[self]
	if state == nil || state.connectedOpening == nil {
		return
	}
	opening := state.connectedOpening
	if opening.offer == nil || opening.offer != group.connectSynOffer || opening.source != sequence.ctx.Done() ||
		opening.ordinal != message.OpeningOrdinal || opening.serial != update.synOpeningSerial ||
		!opening.offer.materialized.Load() || opening.ownershipConflict {
		return
	}
	if opening.ownedGeneration == (Id{}) {
		opening.ownedGeneration = generation
	} else if opening.ownedGeneration != generation {
		opening.ownedGeneration = Id{}
		opening.ownershipConflict = true
	}
}

// Copies a group pointer before the pooled send item can retire.
func (self *SendSequence) queuedOpeningGroup(ordinal uint64) *parsedPacketGroup {
	self.resendQueue.stateLock.Lock()
	defer self.resendQueue.stateLock.Unlock()
	item := self.resendQueue.sequenceNumberItems[ordinal]
	if item == nil || item.deliverImmediately || item.acks.count != 1 {
		return nil
	}
	record := &item.acks.records[0]
	target := record.target
	if record.group != nil {
		target = record.group.ack.target
	}
	group, _ := target.(*parsedPacketGroup)
	return group
}

// Takes the pre-dial transition only for the exact opted-in owner. A normal
// close or a dial already started leaves the optional result empty.
func (self *providerRaceOpening) cancelQueuedOpening(parent context.Context, owner *providerReliablePacket, tcp *parsedTcp) *queuedOpeningCancellation {
	receipt := owner.connectedRaceReceipt()
	if self.generation == (Id{}) || receipt == nil ||
		!tcp.rst || tcp.syn || tcp.ack || tcp.fin || tcp.psh || tcp.seq != 0 || len(tcp.payload) != 0 ||
		receipt.queue.sequence.ctx.Done() != self.source || receipt.ack.sequenceNumber <= self.ordinal ||
		receipt.ack.sequenceNumber-self.ordinal > math.MaxUint16 ||
		!self.dialStage.CompareAndSwap(queuedOpeningPending, queuedOpeningCanceled) {
		return nil
	}
	var result *queuedOpeningCancellation
	self.cancelOnce.Do(func() {
		self.cancel()
		if parent.Err() == nil {
			result = &queuedOpeningCancellation{
				openingOrdinal: self.ordinal,
				resetOrdinal:   receipt.ack.sequenceNumber,
				generation:     self.generation,
			}
		}
	})
	return result
}

// Matches the exact earlier observation and the retained reset before
// releasing evidence for the original offer.
func (self *SendSequence) applyQueuedOpeningCancellation(item *sendItem, ack sequenceAck, head uint64) {
	result := ack.queuedOpeningCancellation()
	if result == nil || !ack.allowsConnectedRaceReset() || ack.sequenceNumber != head ||
		result.resetOrdinal != item.sequenceNumber || result.resetOrdinal > head ||
		item.deliverImmediately || item.acks.count != 1 {
		return
	}
	record := &item.acks.records[0]
	target := record.target
	if record.group != nil {
		target = record.group.ack.target
	}
	group, ok := target.(*parsedPacketGroup)
	if !ok || group.nativeRaceReset == nil {
		return
	}
	opening := group.nativeRaceReset
	if opening.source != self.ctx.Done() || opening.resetOrdinal != result.resetOrdinal ||
		opening.ordinal != result.openingOrdinal || opening.ownedGeneration != result.generation ||
		!opening.offer.materialized.Load() {
		return
	}
	opening.offer.orderedAnswer.Store(true)
	group.completionClient.connectSynAnswersPending.Store(true)
}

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

// While the race is open, the live send item and the race state are the
// lookup owners; queue locks are released before reading the race under the
// flow lock used by winner selection. A loser's SYN that reached a congested
// provider late publishes ownership after this client chose the winner, or
// after the cumulative ACK that retired the original and carried the
// cancellation; then the opening is found through the unanswered offer the
// channel still holds.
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
	if group := sequence.queuedOpeningGroup(message.OpeningOrdinal); group != nil {
		if group.completionClient != self || group.synRetry == nil || group.synRetry.update == nil {
			return
		}
		if self.observeQueuedOpeningOwnedInRace(group, sequence, message.OpeningOrdinal, generation) {
			return
		}
	}
	self.stateLock.Lock()
	opening := self.trackedRaceOpeningWithLock(sequence.ctx.Done(), message.OpeningOrdinal)
	self.stateLock.Unlock()
	if opening != nil {
		opening.noteQueuedOpeningOwned(self, generation)
	}
}

// Decides the observation while a live race holds this channel's opening.
// Returns false when no live race does: winner selection removed it, or a
// later race of the flow has no opening here.
func (self *multiClientChannel) observeQueuedOpeningOwnedInRace(group *parsedPacketGroup, sequence *SendSequence, ordinal uint64, generation Id) bool {
	update := group.synRetry.update
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if update.race == nil {
		return false
	}
	if update.IsDone() || update.sourceReset.Load() {
		return true
	}
	state := update.race.clientStates[self]
	if state == nil || state.connectedOpening == nil {
		return false
	}
	opening := state.connectedOpening
	if opening.offer == nil || opening.offer != group.connectSynOffer || opening.source != sequence.ctx.Done() ||
		opening.ordinal != ordinal || opening.serial != update.synOpeningSerial ||
		!opening.offer.materialized.Load() {
		return true
	}
	opening.noteQueuedOpeningOwned(self, generation)
	return true
}

// Records the provider's ownership of the opening's queued generation. A
// cancellation of that same generation that arrived first answers now.
func (self *nativeRaceOpening) noteQueuedOpeningOwned(client *multiClientChannel, generation Id) {
	self.feedbackLock.Lock()
	defer self.feedbackLock.Unlock()
	if self.ownershipConflict {
		return
	}
	if self.ownedGeneration == (Id{}) {
		self.ownedGeneration = generation
	} else if self.ownedGeneration != generation {
		self.ownedGeneration = Id{}
		self.ownershipConflict = true
		return
	}
	if self.canceledGeneration == generation {
		self.answerQueuedOpening(client)
	}
}

// Records an exact pre-dial cancellation, answered once the provider's
// ownership of the same generation is known, in whichever order they arrive.
func (self *nativeRaceOpening) noteQueuedOpeningCanceled(client *multiClientChannel, generation Id) {
	self.feedbackLock.Lock()
	defer self.feedbackLock.Unlock()
	if self.ownershipConflict {
		return
	}
	if self.canceledGeneration == (Id{}) {
		self.canceledGeneration = generation
	} else if self.canceledGeneration != generation {
		self.canceledGeneration = Id{}
		self.ownershipConflict = true
		return
	}
	if self.ownedGeneration == generation {
		self.answerQueuedOpening(client)
	}
}

// Must be called with feedbackLock.
func (self *nativeRaceOpening) answerQueuedOpening(client *multiClientChannel) {
	self.offer.orderedAnswer.Store(true)
	client.connectSynAnswersPending.Store(true)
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
		opening.ordinal != result.openingOrdinal || !opening.offer.materialized.Load() {
		return
	}
	// the ownership frame travels separately and may still be in flight
	opening.noteQueuedOpeningCanceled(group.completionClient, result.generation)
}

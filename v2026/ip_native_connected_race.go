package connect

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The race owns this receipt from the original source ordinal to the generated
// reset. Its source channel identifies the worker without retaining its graph.
type nativeRaceOpening struct {
	source  <-chan struct{}
	ordinal uint64
	serial  uint64
	isn     uint32
	offer   *connectSynOffer
	// weak: the opening outlives its race, held for a refused reset or as the
	// losing exit's connect evidence, and must not keep the winner's exit
	winner       weak.Pointer[multiClientAffinitySelection]
	epoch        uint64
	resetOrdinal uint64
	// The provider's queued-opening evidence (ip_native_queued_opening.go):
	// its ownership of the queued TCP generation, a reverse frame, and its
	// pre-dial cancellation, carried by the reset's ACK, arrive in either
	// order and on either side of winner selection. A leaf lock: nothing else
	// is acquired while it is held.
	feedbackLock       sync.Mutex
	ownedGeneration    Id
	ownershipConflict  bool
	canceledGeneration Id
}

type nativeAbandonedCandidate struct {
	client  *multiClientChannel
	opening *nativeRaceOpening
}

// Called at the original ordinal assignment under the same flow lock as the
// winner. Other SYN offers, including retransmissions, keep independent debt.
func (group *parsedPacketGroup) noteConnectedRaceOpeningWithLock(source *SendSequence, ordinal uint64) bool {
	if !group.nativeRaceOpening() || group.connectSynOffer == nil || !group.connectSynOffer.orderedReturnEligible {
		return false
	}
	request := group.synRetry
	update := request.update
	race := update.race
	if race == nil || race.single || group.completionFlags.Load()&groupCompletionAbandoned != 0 ||
		request.openingSerial != update.synOpeningSerial || !update.dialFailedSynSeen ||
		group.packets[0].ipPath.SequenceNumber != update.dialFailedSyn {
		return false
	}
	state := race.clientStates[group.completionClient]
	if state == nil || state.connectedOpening != nil || state.collapseControl.closed || state.collapseControl.ambiguousSyn ||
		!state.collapseControl.synSeen || state.collapseControl.synNumber != update.dialFailedSyn ||
		state.collapseControl.sourceId != source.sequenceId ||
		state.collapseControl.synOrder == 0 || state.collapseControl.synOrder != group.collapseOrder() {
		return false
	}
	opening := &nativeRaceOpening{
		source: source.ctx.Done(), ordinal: ordinal, serial: request.openingSerial,
		isn: update.dialFailedSyn, offer: group.connectSynOffer,
	}
	state.connectedOpening = opening
	// a late loser's ownership arrives after the race is gone: the offer,
	// while the channel still holds it, keeps the way back to its opening
	group.connectSynOffer.raceOpening.Store(opening)
	return true
}

func (group *parsedPacketGroup) solicitConnectedRaceReset(source *SendSequence, ordinal uint64) bool {
	opening := group.nativeRaceReset
	update := group.collapseAdmission.update
	if opening == nil || update == nil {
		return false
	}
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	winner := opening.winner.Value()
	opening.winner = weak.Pointer[multiClientAffinitySelection]{}
	if opening.source != source.ctx.Done() || ordinal <= opening.ordinal || ordinal-opening.ordinal > math.MaxUint16 ||
		!opening.offer.materialized.Load() || winner == nil || update.client.loadSelection() != winner ||
		winner.client == group.completionClient ||
		update.sequenceAdmissionEpoch != opening.epoch || update.synOpeningSerial != opening.serial ||
		!update.dialFailedSynSeen || update.dialFailedSyn != opening.isn || !update.receivedInbound.Load() ||
		update.race != nil || update.sourceReset.Load() || update.IsDone() || group.completionClient.IsDone() {
		return false
	}
	opening.resetOrdinal = ordinal
	return true
}

// The provider records only a solicited, installed TCP generation. A matching
// source identity or allocated socket alone is insufficient; the dial must
// actually return before that same live generation processes its reset.
type providerRaceOpening struct {
	source     <-chan struct{}
	ordinal    uint64
	connected  atomic.Bool
	cancelOnce sync.Once
	cancel     context.CancelFunc
	// A nonzero generation opts into the separate pre-dial evidence.
	generation         Id
	ownershipPublished atomic.Bool
	dialStage          atomic.Uint32
}

func (owner *providerReliablePacket) connectedRaceReceipt() *receiveDeliveryReceipt {
	if owner == nil || owner.operation == nil || owner.operation.claim == nil {
		return nil
	}
	receipt := owner.operation.claim.receipt
	if receipt == nil || !receipt.connectRace || !receipt.required {
		return nil
	}
	return receipt
}

func (opening *providerRaceOpening) cancelNormally() {
	opening.cancelOnce.Do(func() {
		if opening.generation != (Id{}) {
			opening.dialStage.CompareAndSwap(queuedOpeningPending, queuedOpeningCanceled)
		}
		opening.cancel()
	})
}

func (opening *providerRaceOpening) cancelByReset(parent context.Context, owner *providerReliablePacket, tcp *parsedTcp) uint32 {
	receipt := owner.connectedRaceReceipt()
	if receipt == nil || !tcp.rst || tcp.syn || tcp.ack || tcp.fin || tcp.psh || tcp.seq != 0 || len(tcp.payload) != 0 ||
		!opening.connected.Load() || receipt.queue.sequence.ctx.Done() != opening.source ||
		receipt.ack.sequenceNumber <= opening.ordinal || receipt.ack.sequenceNumber-opening.ordinal > math.MaxUint16 {
		return 0
	}
	var outcome uint32
	// Normal close and this reset call the original CancelFunc through the
	// same once. The buffer parent can close independently, so check its
	// state after cancellation before crediting this reset with the action.
	opening.cancelOnce.Do(func() {
		opening.cancel()
		if parent.Err() == nil {
			outcome = uint32(receipt.ack.sequenceNumber - opening.ordinal)
		}
	})
	return outcome
}

// The optional results never exceed the channel's exact completed-opening
// ledger. The newest result occupies the original wire scalar; only a second
// distinct result needs an immutable supplemental owner.
const nativeConnectedRaceResetMaxCount = 8
const nativeConnectedRaceResetPredecessorMax = nativeConnectedRaceResetMaxCount - 1
const nativeConnectedRaceResetPredecessorBytes = 4 * nativeConnectedRaceResetPredecessorMax

type nativeConnectedRaceResetPredecessors struct {
	outcomes [nativeConnectedRaceResetPredecessorMax]uint32
	count    uint8
	queued   *queuedOpeningCancellation
}

func (self *nativeConnectedRaceResetPredecessors) values() []uint32 {
	if self == nil {
		return nil
	}
	return self.outcomes[:self.count]
}

func (self *nativeConnectedRaceResetPredecessors) appendWire(buf []byte) []byte {
	for _, outcome := range self.values() {
		buf = binary.LittleEndian.AppendUint32(buf, outcome)
	}
	return buf
}

// The new field is all-or-nothing optional evidence. A duplicate, reversed,
// oversized or invalid pair cannot affect the legacy result or ACK delivery.
func nativeConnectedRaceResetPredecessorsFromWire(primary uint32, raw []byte) *nativeConnectedRaceResetPredecessors {
	if uint16(primary) == 0 || len(raw) == 0 || len(raw) > nativeConnectedRaceResetPredecessorBytes || len(raw)%4 != 0 {
		return nil
	}
	var predecessors nativeConnectedRaceResetPredecessors
	previousDistance := primary >> 16
	for len(raw) != 0 {
		outcome := binary.LittleEndian.Uint32(raw)
		distance := outcome >> 16
		if uint16(outcome) == 0 || distance <= previousDistance {
			return nil
		}
		predecessors.outcomes[predecessors.count] = outcome
		predecessors.count++
		previousDistance = distance
		raw = raw[4:]
	}
	return &predecessors
}

func (ack *sequenceAck) allowsConnectedRaceReset() bool {
	return !ack.selective && !ack.contractMissing && !ack.deliveredImmediately && !ack.immediateSequenceNumberSet
}

func (self *sequenceAck) queuedOpeningCancellation() *queuedOpeningCancellation {
	if self.connectedRaceResetPredecessors == nil {
		return nil
	}
	return self.connectedRaceResetPredecessors.queued
}

func (self *sequenceAck) hasRaceResetFeedback() bool {
	return self.connectedRaceReset != 0 || self.queuedOpeningCancellation() != nil
}

func (self *sequenceAck) setQueuedOpeningCancellation(result *queuedOpeningCancellation) {
	if result == nil {
		return
	}
	var feedback nativeConnectedRaceResetPredecessors
	if self.connectedRaceResetPredecessors != nil {
		feedback = *self.connectedRaceResetPredecessors
	}
	feedback.queued = result
	self.connectedRaceResetPredecessors = &feedback
}

// Preserve distinct reset results in one ordinary cumulative prefix; writing
// a later cumulative ACK may retire the old source items before any separate
// feedback reaches them. Distances are always rebased against the real head.
func (ack *sequenceAck) inheritConnectedRaceReset(previous sequenceAck) {
	if ack.queuedOpeningCancellation() == nil && previous.queuedOpeningCancellation() != nil &&
		previous.allowsConnectedRaceReset() && ack.allowsConnectedRaceReset() &&
		previous.sequenceNumber <= ack.sequenceNumber {
		ack.setQueuedOpeningCancellation(previous.queuedOpeningCancellation())
	}
	if uint16(previous.connectedRaceReset) == 0 || !previous.allowsConnectedRaceReset() ||
		!ack.allowsConnectedRaceReset() || ack.sequenceNumber < previous.sequenceNumber {
		return
	}
	delta := ack.sequenceNumber - previous.sequenceNumber
	if delta > math.MaxUint16 {
		return
	}

	var retained [nativeConnectedRaceResetMaxCount]uint32
	count := 0
	keep := func(outcome uint32, rebase uint64) {
		distance := uint64(outcome >> 16)
		if uint16(outcome) == 0 || rebase > math.MaxUint16-distance {
			return
		}
		distance += rebase
		outcome = uint32(distance)<<16 | uint32(uint16(outcome))
		index := 0
		for index < count && uint64(retained[index]>>16) < distance {
			index++
		}
		if index == len(retained) || index < count && uint64(retained[index]>>16) == distance {
			// Keep an existing proof for the same reset. Never give a
			// conflicting pair a second claim on that exact source item.
			return
		}
		count = min(count+1, len(retained))
		copy(retained[index+1:count], retained[index:count-1])
		retained[index] = outcome
	}
	keep(ack.connectedRaceReset, 0)
	for _, outcome := range ack.connectedRaceResetPredecessors.values() {
		keep(outcome, 0)
	}
	keep(previous.connectedRaceReset, delta)
	for _, outcome := range previous.connectedRaceResetPredecessors.values() {
		keep(outcome, delta)
	}
	if count == 0 {
		return
	}
	if ack.connectedRaceReset == retained[0] && slices.Equal(ack.connectedRaceResetPredecessors.values(), retained[1:count]) {
		return
	}
	queued := ack.queuedOpeningCancellation()
	ack.connectedRaceReset = retained[0]
	ack.connectedRaceResetPredecessors = nil
	if count > 1 || queued != nil {
		predecessors := &nativeConnectedRaceResetPredecessors{count: uint8(count - 1), queued: queued}
		copy(predecessors.outcomes[:], retained[1:count])
		ack.connectedRaceResetPredecessors = predecessors
	}
}

// The ordinary peer and retained message checks have resolved this cumulative
// prefix. Match both ordinal distances to its real retained local reset and
// its own SYN offer before retiring any health evidence.
func (source *SendSequence) applyConnectedRaceReset(item *sendItem, ack sequenceAck, head uint64) {
	distance := uint64(ack.connectedRaceReset >> 16)
	originalDistance := uint64(uint16(ack.connectedRaceReset))
	if originalDistance == 0 || !ack.allowsConnectedRaceReset() || ack.sequenceNumber != head || distance > head ||
		head-distance != item.sequenceNumber || originalDistance > item.sequenceNumber ||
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
	if opening.source != source.ctx.Done() || opening.resetOrdinal != item.sequenceNumber ||
		opening.ordinal != item.sequenceNumber-originalDistance || !opening.offer.materialized.Load() {
		return
	}
	opening.offer.orderedAnswer.Store(true)
	group.completionClient.connectSynAnswersPending.Store(true)
}

// The ordinary response keeps its entire reservation. Size the optional result
// against the largest outer envelope permitted by the actual AES-GCM wire.
// Current nonce and tag widths are fixed by newSequenceCipher. This also
// protects a plaintext ACK if a session becomes ready before the actual write.
func nativeConnectedRaceAckFits(path TransferPath, plaintext, evictions int) bool {
	const gcmTagByteCount = 16
	ciphertext := sequenceTlsAeadNonceSize + plaintext + gcmTagByteCount
	largest := sizeEncryptedOuterTransferFrame(path, ciphertext, protocol.SequenceRole_SequenceRoleServer)
	return largest <= ackResponseEntryMaxByteCount+10*evictions
}

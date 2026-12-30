// Refused advancing feedback or a window reopening keeps one exact packet on
// its existing flow. The parent reaper consumes real protocol-admission turns;
// it creates no timer, worker, provider selection or synthetic acknowledgement.
//
// An app may have nothing to say after its last acknowledgement of a burst. When
// the lane refuses that one and nothing keeps it, the exit waits for it with a
// full window until a repeat of its oldest packet is answered, after 1, 3, 7 and
// 15 s, and each answer meets the same lane. So the newest refused
// acknowledgement is kept whatever the app sent since the last accepted one, and
// also out of a refused group. A kept packet costs its bytes and one
// tcpNativeAckRetry, once per flow (memoryByteCount).
//
// Three repeats of one acknowledgement tell the exit that a packet is lost
// (TcpSequence.acknowledgeReturnWithLock). So the kept one counts how often the app
// said it, and leaves as often.
package connect

import (
	"errors"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

var errNativeAckRetrySuperseded = errors.New("native TCP feedback superseded before serialization")

// A later native TCP offer on the same live owners can supersede a detached
// replay. A local FIN also needs independent peer-acknowledged DATA coverage.
var errSendPackNativeAckRetrySuperseded = &sendPackUnwrittenError{cause: errNativeAckRetrySuperseded}

// Reports an unwritten local pure ACK replay superseded by a later native TCP
// offer. The later packet's admission and delivery have their own outcomes.
func IsSendPackNativeAckRetrySuperseded(err error) bool {
	return err == errSendPackNativeAckRetrySuperseded
}

// The original synchronous attempt records only an actual raw-count refusal.
// A retry copies this immutable flow/source stamp, never the pending owner.
type tcpNativeAckRetryAttempt struct {
	update        *multiClientChannelUpdate
	selection     *multiClientAffinitySelection
	epoch         uint64
	serial        uint64
	source        *SendSequence
	gate          *resendCapacityGate
	refusalOrder  uint64
	sequence, ack uint32
	window        uint16
	replay        bool
	// How often the app offered it with this window, up to maxNativeAckOfferCount,
	// and whether the lane had taken the same before, so that each is a repeat.
	offerCount int
	repeat     bool
}

// An acknowledgement and the three repeats that the exit counts. More tell it nothing.
const maxNativeAckOfferCount = 4

// A real reliable DATA terminal can show that the same source has already
// delivered a greater inner ACK. This scalar receipt owns no packet bytes.
type nativeAckPeerDataReceipt struct {
	sourceId      Id
	epoch, order  uint64
	sequence, ack uint32
}

// Only flows with an actual observed retained ACK allocate this proof.
type nativeAckReplayEvidence struct {
	lastHardInvalidation uint64
	localFinOrder        uint64
	peerData             nativeAckPeerDataReceipt
}

// The parent index owns this node until a finite reaper visit returns it. The
// flow pointer is an identity index, not a second packet owner. While dispatch
// runs, inFlight keeps the node's contents; a newer native offer invalidates its
// serial, the ordinary source disposes a still-unwritten retry, and a refused
// newer one takes the flow's index with a node of its own.
type tcpNativeAckRetry struct {
	attempt tcpNativeAckRetryAttempt
	packet  []byte
	credit  *transferRetainedControlCredit
	// What the flows' ledger counts for it while the credit lives.
	memoryByteCount ByteCount
	inputSource     TransferPath
	provideMode     protocol.ProvideMode
	pin             flowPin
	waiter          resendCapacityWaiter
	installation    uint64
	indexed         bool
	inFlight        bool
	previous        *tcpNativeAckRetry
	next            *tcpNativeAckRetry
}

// Called inside the existing native group's flow lock, after policy and before
// admission. A later TCP offer passing the gate invalidates what waits unsent when
// it says more: a greater acknowledgement or a zero window. A repeat and another
// window of the same acknowledgement leave it, and an older one that the app's stack
// hands over late neither replaces nor ends the greater. Data says its
// acknowledgement once, so it ends the same one without repeats. Lifecycle controls
// also invalidate at noteConnectAttempt, before collapse. Covered redundant DATA has
// no new authority.
func (self *parsedPacketGroup) prepareNativeAckRetryWithLock(update *multiClientChannelUpdate) {
	self.nativeAckRetry = nil
	self.nativeAckRetrySerial = 0
	self.nativeAckRetrySelection = nil
	said, seen := update.newestAckWithLock()
	newest := self.newestPureTcpAck()
	if newest == nil {
		ack, ok := self.newestDataTcpAck()
		if !ok || !seen || 0 < int32(ack-said) {
			update.advanceNativeAckRetryWithLock(true)
		} else if ack == said {
			dataCount := update.nativeAckDataCount
			update.advanceNativeAckRetryWithLock(true)
			if dataCount != ^uint16(0) {
				update.nativeAckDataCount = dataCount + 1
			}
		}
		return
	}
	advance := int32(newest.ipPath.AckSequenceNumber - said)
	if seen && advance < 0 {
		return
	}
	// The serial 0 stands for none.
	if !seen || advance != 0 || newest.ipPath.TcpWindowSize == 0 || update.nativeAckSerial == 0 {
		update.advanceNativeAckRetryWithLock(true)
	}
	if newest.ipPath.TcpWindowSize == 0 {
		return
	}
	// Successful ordinary ACKs do not reparse bytes or scan retained claims.
	selection := update.client.loadSelection()
	if selection == nil || selection.client == nil || selection.client.IsDone() ||
		update.nativeAckSerial == ^uint64(0) || !update.receivedInbound.Load() ||
		update.IsDone() || update.sourceReset.Load() {
		return
	}
	// Ordinary advancing ACKs allocate nothing. The exact raw refusal below
	// materializes an attempt from these existing group/flow admission scalars.
	self.nativeAckRetrySelection = selection
	self.nativeAckRetrySerial = update.nativeAckSerial
}

// The newest acknowledgement of the flow: the kept one, or the last one that its
// lane took. A SYN carries none and leaves 0.
func (self *multiClientChannelUpdate) newestAckWithLock() (ack uint32, seen bool) {
	if kept := self.nativeAckRetry; kept != nil && kept.attempt.currentWithLock() {
		return kept.attempt.ack, true
	}
	ack = self.ackSequenceNumber
	if self.sequenceAdmissionStateSeen {
		ack = self.sequenceAdmissionAck
	}
	return ack, ack != 0
}

// The newest acknowledgement that a group with data carries. No plain one when a
// packet opens, closes or resets the connection.
func (self *parsedPacketGroup) newestDataTcpAck() (ack uint32, ok bool) {
	for index := range self.packets {
		path := self.packets[index].ipPath
		if !path.Ack || path.Syn || path.Fin || path.Rst {
			return 0, false
		}
		if index == 0 || 0 < int32(path.AckSequenceNumber-ack) {
			ack = path.AckSequenceNumber
		}
	}
	return ack, len(self.packets) != 0
}

// The acknowledgement that covers the others of the group; nil when the group
// carries anything else. The later one of two equal numbers has the later window.
func (self *parsedPacketGroup) newestPureTcpAck() *parsedPacket {
	if !self.onlyPureTcpAcks() {
		return nil
	}
	newest := &self.packets[0]
	for index := range self.packets[1:] {
		packet := &self.packets[1+index]
		if tcpSequenceAtOrAfter(packet.ipPath.AckSequenceNumber, newest.ipPath.AckSequenceNumber) {
			newest = packet
		}
	}
	return newest
}

// How many packets of the group say exactly what this one says to the exit.
func (self *parsedPacketGroup) offerCount(ack *parsedPacket) int {
	count := 0
	for index := range self.packets {
		path := self.packets[index].ipPath
		if path.AckSequenceNumber == ack.ipPath.AckSequenceNumber && path.TcpWindowSize == ack.ipPath.TcpWindowSize {
			count++
		}
	}
	return min(count, maxNativeAckOfferCount)
}

// Adds the app's earlier offers of the same acknowledgement. The exit doesn't count
// the first one with another window as a repeat, and keeps the repeats it has counted.
func (self *tcpNativeAckRetryAttempt) addEarlierOffersWithLock(earlier *tcpNativeAckRetryAttempt) {
	earlier.settleDataWithLock()
	self.repeat = earlier.repeat
	if self.window != earlier.window {
		self.offerCount--
		self.repeat = false
	}
	self.offerCount = min(self.offerCount+earlier.offerCount, maxNativeAckOfferCount)
}

// Data with the same acknowledgement has said it once since then, if the lane took it.
func (self *tcpNativeAckRetryAttempt) settleDataWithLock() {
	if !self.repeat && 1 < self.offerCount && self.serial != self.update.nativeAckSerial &&
		self.update.tookAckWithLock(self.ack, self.window) {
		self.offerCount--
		self.repeat = true
	}
}

// Whether the last acknowledgement that the lane took says the same.
func (self *multiClientChannelUpdate) tookAckWithLock(ack uint32, window uint16) bool {
	return self.sequenceAdmissionStateSeen && self.sequenceAdmissionAck == ack && self.sequenceAdmissionWindow == window
}

// Lifecycle controls, resets and teardown invalidate independently of native preparation.
func (self *multiClientChannelUpdate) invalidateNativeAckRetryWithLock() {
	self.advanceNativeAckRetryWithLock(false)
	if evidence := self.nativeAckReplayEvidence; evidence != nil {
		evidence.lastHardInvalidation = self.nativeAckSerial
		evidence.peerData = nativeAckPeerDataReceipt{}
	}
}

// Preserve which serials advanced solely on native TCP offers. Overflow permanently
// disables optional recovery. Waking the existing reaper takes no parent lock.
func (self *multiClientChannelUpdate) advanceNativeAckRetryWithLock(nativeOffer bool) {
	if self.nativeAckSerial != ^uint64(0) {
		self.nativeAckSerial++
	}
	self.nativeAckDataCount = 0
	if !nativeOffer {
		self.nativeAckLastUnrelatedSerial = self.nativeAckSerial
		if evidence := self.nativeAckReplayEvidence; evidence != nil {
			evidence.localFinOrder = 0
		}
	}
	if self.nativeAckRetry != nil && self.sequenceParent != nil {
		self.sequenceParent.notifyFlowReaper()
	}
}

// Ordinary admitted originals are never changed by this predicate. Only a
// newly offered local retry needs the complete generation/selection fence.
func (self *tcpNativeAckRetryAttempt) currentWithLock() bool {
	return self.update != nil && self.offerCurrentWithLock() && self.ownerCurrentWithLock()
}

// Whether no later offer says all that this one says. Data with the same
// acknowledgement leaves its repeats to be said.
func (self *tcpNativeAckRetryAttempt) offerCurrentWithLock() bool {
	return self.serial == self.update.nativeAckSerial ||
		(self.repeat || 1 < self.offerCount) && self.update.nativeAckSerial-uint64(self.update.nativeAckDataCount) <= self.serial
}

// The owner's lifetime, flow generation and selection stay independent from
// the feedback serial, which a newer native offer may advance while all live.
func (self *tcpNativeAckRetryAttempt) ownerCurrentWithLock() bool {
	update := self.update
	return update != nil && !update.IsDone() && !update.sourceReset.Load() &&
		update.receivedInbound.Load() &&
		update.sequenceAdmissionEpoch == self.epoch &&
		update.client.loadSelection() == self.selection && self.selection != nil && self.selection.client != nil &&
		!self.selection.client.IsDone() && !update.pendingCollapseCloseWithLock() &&
		(self.source == nil || self.source.ctx.Err() == nil)
}

// Whether the refused offer is still to be kept. Two offers can cross: the later
// one has then ended this one before its refusal, although this one is greater.
// So can the app's close, after which it may still read.
func (self *tcpNativeAckRetryAttempt) renewWithLock() bool {
	if !self.ownerCurrentWithLock() {
		return false
	}
	update := self.update
	said, seen := update.newestAckWithLock()
	greater := !seen || 0 < int32(self.ack-said)
	if update.nativeAckSerial == self.serial {
		return greater || self.ack == said
	}
	if !greater || update.nativeAckSerial == ^uint64(0) {
		return false
	}
	update.advanceNativeAckRetryWithLock(true)
	self.serial = update.nativeAckSerial
	return true
}

// Check the retry at chunk entry, before any application frame is serialized.
func (self *tcpNativeAckRetryAttempt) replayDisposition(source *SendSequence) error {
	if self.update == nil {
		return newUnwrittenSendPackError(errNativeAckRetrySuperseded)
	}
	self.update.stateLock.Lock()
	defer self.update.stateLock.Unlock()
	return self.replayDispositionWithLock(source)
}

// The final serialization fence calls this under the same lock as ordinal
// assignment. Native offers explain only the replay's local disposal.
func (self *tcpNativeAckRetryAttempt) replayDispositionWithLock(source *SendSequence) error {
	if self.source == source && self.ownerCurrentWithLock() {
		update := self.update
		if self.offerCurrentWithLock() {
			return nil
		}
		if self.replay && source != nil && self.serial != 0 && self.serial < update.nativeAckSerial &&
			update.nativeAckSerial != ^uint64(0) && (update.nativeAckLastUnrelatedSerial <= self.serial ||
			self.peerDataCoversLocalFinWithLock(source)) {
			return errSendPackNativeAckRetrySuperseded
		}
	}
	return newUnwrittenSendPackError(errNativeAckRetrySuperseded)
}

// The last unrelated change must be the ordered local FIN on this exact source.
// It supplies cause only. The independently completed DATA supplies coverage.
func (self *tcpNativeAckRetryAttempt) peerDataCoversLocalFinWithLock(source *SendSequence) bool {
	update := self.update
	evidence := update.nativeAckReplayEvidence
	if evidence == nil {
		return false
	}
	proof := evidence.peerData
	return evidence.lastHardInvalidation <= self.serial &&
		self.serial < update.nativeAckLastUnrelatedSerial && update.nativeAckLastUnrelatedSerial == update.nativeAckSerial &&
		update.egressFinSeen && !update.ingressFinSeen && evidence.localFinOrder != 0 &&
		evidence.localFinOrder == update.sequenceControlOrder && update.sequenceSourceId == source.sequenceId &&
		proof.sourceId != (Id{}) && proof.sourceId == source.sequenceId && proof.epoch == self.epoch &&
		self.refusalOrder < proof.order && proof.order < evidence.localFinOrder &&
		tcpSequenceAtOrAfter(proof.sequence, self.sequence) && int32(proof.ack-self.ack) > 0
}

func (self tcpControlObservation) ordinaryLocalFin() bool {
	return self.ack && self.fin && !self.syn && !self.rst && self.payloadByteCount == 0
}

func (self *tcpNativeAckRetryAttempt) current() bool {
	if self == nil || self.update == nil {
		return false
	}
	self.update.stateLock.Lock()
	defer self.update.stateLock.Unlock()
	return self.currentWithLock()
}

// Called only by the exact NoBudget, zero-timeout raw-admission refusal. No
// source callback or queued packet may read this original after false returns.
func (self *parsedPacketGroup) noteNativeAckCapacityRefusal(source *SendSequence, gate *resendCapacityGate) {
	attempt := self.nativeAckRetry
	if attempt == nil {
		newest := self.newestPureTcpAck()
		if self.nativeAckRetrySerial == 0 || self.nativeAckRetrySelection == nil || self.collapseAdmission.update == nil || newest == nil {
			return
		}
		update := self.collapseAdmission.update
		update.stateLock.Lock()
		refusalOrder := update.sequenceControlOrder
		update.stateLock.Unlock()
		attempt = &tcpNativeAckRetryAttempt{update: update,
			selection: self.nativeAckRetrySelection, epoch: self.collapseAdmission.epoch,
			serial: self.nativeAckRetrySerial, refusalOrder: refusalOrder,
			sequence: newest.ipPath.SequenceNumber, ack: newest.ipPath.AckSequenceNumber, window: newest.ipPath.TcpWindowSize}
		self.nativeAckRetry = attempt
	}
	if !attempt.replay || attempt.source == source {
		attempt.source, attempt.gate = source, gate
	}
}

// False remains a pre-Transfer result. The consuming native entry returns the
// original normally; this separate exact copy has no delivery callback and
// cannot rewrite the original refusal observation after public return.
func (self *RemoteUserNatMultiClient) retainNativeAckRetry(group *parsedPacketGroup, attempt *tcpNativeAckRetryAttempt, source TransferPath, mode protocol.ProvideMode) {
	if attempt == nil || attempt.replay || attempt.source == nil || attempt.gate == nil ||
		self.flowReaperDone == nil {
		return
	}
	newest := group.newestPureTcpAck()
	if newest == nil || !protocolClassPureTcpControl(newest.packet) {
		return
	}
	update := attempt.update
	var previous []byte
	var previousCredit *transferRetainedControlCredit
	self.stateLock.Lock()
	update.stateLock.Lock()
	if self.ctx.Err() != nil || self.affinityUpdateWithLock(update.ipPath) != update ||
		self.affinityTransitions[update] != nil || !attempt.renewWithLock() || attempt.gate.closed.Load() {
		update.stateLock.Unlock()
		self.stateLock.Unlock()
		return
	}
	owner := update.nativeAckRetry
	if owner != nil && owner.inFlight {
		// The reaper is sending that one and returns it, so this offer needs an
		// owner of its own.
		owner = nil
	}
	attempt.offerCount, attempt.repeat = group.offerCount(newest), update.tookAckWithLock(attempt.ack, attempt.window)
	if owner != nil && owner.attempt.currentWithLock() {
		attempt.addEarlierOffersWithLock(&owner.attempt)
	}
	size := nativeAckRetryByteCount(len(newest.packet))
	credit, ok := self.reserveFlowControlMemory(attempt.source, size)
	if !ok {
		update.stateLock.Unlock()
		self.stateLock.Unlock()
		return
	}
	if owner == nil {
		// The opening of a new connection waits for the same places. It has said
		// nothing yet, and every busy connection may have one kept.
		owner = &tcpNativeAckRetry{waiter: resendCapacityWaiter{yields: true}}
		update.nativeAckRetry = owner
	} else {
		self.removeNativeAckRetryWithLock(owner)
		owner.attempt.gate.abandonWatch(&owner.waiter, owner.installation)
		previous = owner.packet
		previousCredit = owner.credit
	}
	if observations := group.admissionObservations; observations != nil && observations.nativeReadyPureTcpAck &&
		update.nativeAckReplayEvidence == nil {
		update.nativeAckReplayEvidence = &nativeAckReplayEvidence{lastHardInvalidation: update.nativeAckLastUnrelatedSerial}
	}
	owner.credit, owner.memoryByteCount = credit, size
	owner.attempt = *attempt
	owner.packet = MessagePoolCopy(newest.packet)
	owner.inputSource, owner.provideMode, owner.pin = source, mode, group.pin()
	owner.installation = owner.attempt.gate.watch(&owner.waiter, self.flowReaperWake)
	self.appendNativeAckRetryWithLock(owner)
	update.stateLock.Unlock()
	self.stateLock.Unlock()
	if previous != nil {
		MessagePoolReturn(previous)
	}
	previousCredit.Release()
	// A closed gate returns no installation; the visit still returns its owner.
	self.notifyFlowReaper()
}

// What a kept acknowledgement of packetByteCount bytes holds: its copy and its record.
func nativeAckRetryByteCount(packetByteCount int) ByteCount {
	record := (ByteCount(unsafe.Sizeof(tcpNativeAckRetry{})) + 63) / 64 * 64
	return addReceiveQueueByteCount(retainedMessageCapacity(ByteCount(packetByteCount)), record)
}

func (self *RemoteUserNatMultiClient) appendNativeAckRetryWithLock(owner *tcpNativeAckRetry) {
	if owner.indexed {
		panic("native ACK retry already indexed")
	}
	owner.previous, owner.next, owner.indexed = self.nativeAckRetryTail, nil, true
	if owner.previous == nil {
		self.nativeAckRetryHead = owner
	} else {
		owner.previous.next = owner
	}
	self.nativeAckRetryTail = owner
	self.nativeAckRetryCount++
}

func (self *RemoteUserNatMultiClient) removeNativeAckRetryWithLock(owner *tcpNativeAckRetry) {
	if !owner.indexed {
		return
	}
	if owner.previous == nil {
		self.nativeAckRetryHead = owner.next
	} else {
		owner.previous.next = owner.next
	}
	if owner.next == nil {
		self.nativeAckRetryTail = owner.previous
	} else {
		owner.next.previous = owner.previous
	}
	owner.previous, owner.next, owner.indexed = nil, nil, false
	self.nativeAckRetryCount--
}

// One finite rotation per existing reaper wake. A consumed turn can rearm only
// after another actual raw-count refusal, never merely because capacity is open.
func (self *RemoteUserNatMultiClient) drainNativeAckRetries() {
	self.stateLock.Lock()
	count := self.nativeAckRetryCount
	self.stateLock.Unlock()
	for range count {
		self.stateLock.Lock()
		owner := self.nativeAckRetryHead
		if owner != nil {
			self.removeNativeAckRetryWithLock(owner)
			owner.attempt.update.stateLock.Lock()
			owner.inFlight = true
			owner.attempt.update.stateLock.Unlock()
		}
		self.stateLock.Unlock()
		if owner == nil {
			return
		}
		self.processNativeAckRetry(owner)
	}
}

func (self *RemoteUserNatMultiClient) processNativeAckRetry(owner *tcpNativeAckRetry) {
	update := owner.attempt.update
	self.stateLock.Lock()
	update.stateLock.Lock()
	valid := self.ctx.Err() == nil && update.nativeAckRetry == owner &&
		self.affinityUpdateWithLock(update.ipPath) == update && self.affinityTransitions[update] == nil &&
		owner.attempt.currentWithLock() && owner.installation != 0 && !owner.attempt.gate.closed.Load()
	granted := valid && owner.attempt.gate.watchGranted(&owner.waiter, owner.installation) &&
		owner.attempt.gate.passWatch(&owner.waiter, owner.installation)
	if valid && !granted {
		owner.inFlight = false
		self.appendNativeAckRetryWithLock(owner)
		update.stateLock.Unlock()
		self.stateLock.Unlock()
		return
	}
	owner.attempt.gate.abandonWatch(&owner.waiter, owner.installation)
	owner.installation = 0
	owner.inFlight = true
	owner.attempt.settleDataWithLock()
	update.stateLock.Unlock()
	self.stateLock.Unlock()

	retry := owner.attempt
	retry.replay, retry.gate = true, nil
	if granted {
		// One copy for all of them: the retained one keeps the app's window
		// (limitDownloadStart).
		packet := MessagePoolCopy(owner.packet)
		path, payload, err := ParseIpPathWithPayload(packet)
		packets := make([]parsedPacket, retry.offerCount)
		for index := range packets {
			if 0 < index {
				MessagePoolShareReadOnly(packet)
			}
			packets[index] = parsedPacket{packet: packet, ipPath: path, payload: payload, pin: owner.pin}
		}
		accepted := false
		if err == nil {
			group := &parsedPacketGroup{ipPath: path, pinAppId: owner.pin.appId, pinSite: owner.pin.site,
				byteCount: ByteCount(len(packets) * len(owner.packet)), nativeAckRetry: &retry, packets: packets}
			group.setMeasurement(update.exitPinned)
			admission := ipPacketGroupAdmission{expectedUpdate: update, expectedEpoch: retry.epoch}
			if retry.current() && group.prepareCollapseAdmissionWithRefusal(update, &admission, self) {
				group.completionSelection = retry.selection
				group.prepareAdmissionObservations(retry.selection.client, true)
				startOffer := update.limitDownloadStart(retry.selection.client.settings, group)
				accepted, err = retry.selection.client.SendGroupDetailed(group, 0)
				if group.admissionObservations != nil {
					group.admissionObservations.complete(accepted && err == nil)
				}
				if !accepted || err != nil {
					group.collapseAdmission.releaseTcpRecovery()
				} else {
					update.commitLimitedGroup(startOffer, group, retry.selection.client, retry.selection)
				}
			}
		}
		if !accepted || err != nil {
			for index := range packets {
				MessagePoolReturn(packets[index].packet)
			}
		}
	}
	self.stateLock.Lock()
	update.stateLock.Lock()
	owner.inFlight = false
	refused := granted && retry.gate != nil && retry.source == owner.attempt.source && self.ctx.Err() == nil &&
		retry.currentWithLock()
	if kept := update.nativeAckRetry; refused && kept != nil && kept != owner {
		// The app repeated it meanwhile, and the lane refused both.
		kept.attempt.addEarlierOffersWithLock(&owner.attempt)
	}
	if refused && update.nativeAckRetry == owner && !retry.gate.closed.Load() {
		owner.attempt.gate = retry.gate
		owner.installation = retry.gate.watch(&owner.waiter, self.flowReaperWake)
		closedDuringWatch := owner.installation == 0
		self.appendNativeAckRetryWithLock(owner)
		update.stateLock.Unlock()
		self.stateLock.Unlock()
		if closedDuringWatch {
			self.notifyFlowReaper()
		}
		return
	}
	if update.nativeAckRetry == owner {
		update.nativeAckRetry = nil
	}
	update.stateLock.Unlock()
	self.stateLock.Unlock()
	packet, credit := owner.packet, owner.credit
	owner.packet, owner.credit = nil, nil
	owner.memoryByteCount = 0
	MessagePoolReturn(packet)
	credit.Release()
}

// Parent cancellation invalidates every indexed request before this drain.
// The existing joined reaper is also the final owner of their packet copies.
func (self *RemoteUserNatMultiClient) discardNativeAckRetries() {
	for {
		self.stateLock.Lock()
		owner := self.nativeAckRetryHead
		if owner != nil {
			self.removeNativeAckRetryWithLock(owner)
			owner.attempt.update.stateLock.Lock()
			owner.inFlight = true
			owner.attempt.update.stateLock.Unlock()
		}
		self.stateLock.Unlock()
		if owner == nil {
			return
		}
		self.processNativeAckRetry(owner)
	}
}

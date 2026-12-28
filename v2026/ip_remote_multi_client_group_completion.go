// Group admission reuses its parsed descriptor; range storage starts only
// with reliable retention. The flow lock guards claims and immutable metadata
// observations. Terminal/return flags also cover callback-before-return.
package connect

import (
	"time"
	"unsafe"
)

const (
	groupCompletionAck uint64 = 1 << iota
	groupCompletionTracked
	groupCompletionAdmitted
	groupCompletionDequeued
	groupCompletionLinked
	groupCompletionDisposed
	groupCompletionDone
	groupCompletionTerminal
	groupCompletionReturned
	groupCompletionObserved
	groupCompletionCandidate
	groupCompletionAbandoned
	groupCompletionSourceControls
	groupCompletionSynOffer
	groupCompletionReceived
	groupCompletionCompactedMetadata
)

// Before dequeue, upper bits identify the exact candidate registration. The
// source replaces that stamp with FIFO order only after validating it.
func (self *parsedPacketGroup) collapseOrder() uint64 {
	flags := self.completionFlags.Load()
	if flags&groupCompletionDequeued == 0 {
		return 0
	}
	return flags >> 16
}

// Exhaustion fails open instead of wrapping into lifetime flags or making an
// old candidate registration equal to a new one. No packet owner is affected.
func (self *multiClientChannelUpdate) nextCollapseOrderWithLock() uint64 {
	if self.sequenceSourceOrder == 1<<48-1 {
		return 0
	}
	self.sequenceSourceOrder++
	return self.sequenceSourceOrder
}

// Only additional retained range state is allocated. The parsed descriptor
// already owns completion, source order, and provisional raw membership.
type tcpCollapseGroup struct {
	materialized uint64
	disposed     uint64
	stateWords   []uint64
	remaining    int
	published    int
	budget       *TransferMemoryBudget
	budgetBytes  ByteCount
	sourceId     Id
}

// Replaces the escaping callback and once without a prequeue allocation or
// reservation. Test seams keep their legacy whole-group admission contract.
func (self *multiClientChannel) prepareGroupCompletion(group *parsedPacketGroup, ack bool, raceOrder uint64) bool {
	// The same caller-owned descriptor can retry a refused offer. A refusal
	// never acquired source ownership, so no previous target remains live.
	group.completionFlags.Store(group.completionFlags.Load() & (groupCompletionSynOffer | groupCompletionCompactedMetadata))
	group.collapseOwner, group.collapseNext = nil, nil
	group.collapseSource, group.admissionTime = nil, time.Time{}
	group.completionClient = self
	group.affinitySourceRegistration, group.affinitySourceState = 0, 0
	if ack {
		group.completionFlags.Or(groupCompletionAck)
	}
	if ack && group.ipPath != nil && group.ipPath.Protocol == IpProtocolTcp &&
		len(group.packets) != 0 && group.collapseAdmission.update != nil && self.sendTransferForTest == nil {
		group.completionFlags.Or(groupCompletionTracked)
		update := group.collapseAdmission.update
		update.stateLock.Lock()
		if offer := group.connectSynOffer; offer != nil && len(group.packets) == 1 && !update.isProbe() {
			path := group.packets[0].ipPath
			offer.orderedReturnEligible = path.Syn && !path.Ack && !path.Fin && !path.Rst && path.TcpPayloadByteCount == 0
		}
		if group.isSynRetry() && (!group.validSynRetryWithLock(update) || update.synRetryRemoteTailRefusedWithLock(self)) {
			update.stateLock.Unlock()
			return false
		}
		if selection := group.completionSelection; selection != nil &&
			(selection.client != self || update.client.loadSelection() != selection) {
			update.stateLock.Unlock()
			return false
		}
		if !update.isProbe() {
			key, valid := self.affinitySourceKey()
			if !valid {
				group.completionSelection = nil
				update.stateLock.Unlock()
				return false
			}
			group.affinitySourceRegistration = update.affinitySources.enrollWithLock(key)
			if group.affinitySourceRegistration == 0 {
				group.completionSelection = nil
				update.stateLock.Unlock()
				return false
			}
		}
		if raceOrder != 0 {
			group.completionSelection = nil
			group.completionFlags.Or(groupCompletionCandidate | raceOrder<<16)
			group.validateCollapseCandidateWithLock()
		} else {
			if group.completionSelection == nil {
				group.completionSelection = update.client.loadSelection()
			}
			if selection := group.completionSelection; selection == nil || selection.client != self || update.client.loadSelection() != selection {
				group.completionFlags.Or(groupCompletionAbandoned)
			}
		}
		update.stateLock.Unlock()
	}
	return true
}

// Refusal drops only its close barrier, never generation or coverage. A true
// return has already transferred that barrier to the existing admitted claim.
func (self *parsedPacketGroup) finishCollapseSynOffer() {
	if self.completionFlags.Load()&groupCompletionSynOffer == 0 {
		return
	}
	if self.completionFlags.And(^groupCompletionSynOffer)&groupCompletionSynOffer == 0 {
		return
	}
	update := self.collapseAdmission.update
	update.stateLock.Lock()
	update.sequenceSynOffers--
	update.stateLock.Unlock()
	update.releaseCollapseClaims()
}

// A delayed producer must not join a replacement race merely because it
// contains the same provider. The committed stamp admits only its exact winner.
func (self *parsedPacketGroup) validateCollapseCandidateWithLock() {
	flags := self.completionFlags.Load()
	if flags&groupCompletionCandidate == 0 || flags&groupCompletionDequeued != 0 {
		return
	}
	update := self.collapseAdmission.update
	stamp := flags >> 16
	if update.client.Load() == self.completionClient && update.sequenceCommittedRaceOrder == stamp {
		return
	}
	if race := update.race; race != nil && race.collapseOrder == stamp && race.clientStates[self.completionClient] != nil {
		return
	}
	self.completionFlags.Or(groupCompletionAbandoned)
}

// Only this still-live registered candidate can retain metadata after terminal
// completion. Race clear marks every linked loser before a later race can start.
func (self *parsedPacketGroup) awaitingCollapsePromotionWithLock() bool {
	update := self.collapseAdmission.update
	flags := self.completionFlags.Load()
	return flags&groupCompletionCandidate != 0 && flags&groupCompletionAbandoned == 0 &&
		self.completionClient != update.client.Load() && !update.IsDone() && !self.completionClient.IsDone() &&
		update.race != nil && update.race.clientStates[self.completionClient] != nil
}

// Joint admission pays for lazy range storage and metadata retained through
// compaction or promotion before allocating the range owner.
func (self *parsedPacketGroup) sendGroupMemoryByteCount() ByteCount {
	if self.completionFlags.Load()&groupCompletionTracked == 0 || self.collapseOwner != nil {
		return 0
	}
	capacity := 0
	if len(self.packets) > 64 {
		words := 2 * ((len(self.packets) - 1) / 64)
		capacity = 2
		for capacity < words {
			capacity *= 2
		}
	}
	bytes := (ByteCount(unsafe.Sizeof(tcpCollapseGroup{}))+63)/64*64 + ByteCount(capacity)*8
	if self.synRetry != nil {
		bytes = addReceiveQueueByteCount(bytes, (ByteCount(unsafe.Sizeof(tcpSynRetryRequest{}))+63)/64*64)
	}
	if self.completionFlags.Load()&(groupCompletionCandidate|groupCompletionCompactedMetadata) != 0 {
		// Compaction retains the original metadata backing even for one ack.
		// Candidates also keep their graph through winner promotion.
		bytes = addReceiveQueueByteCount(bytes, self.collapsePromotionByteCount())
	}
	return bytes
}

// Every separately allocated descriptor/member/path is rounded conservatively.
// Optional observation storage is bounded by its existing fixed capacity.
func (self *parsedPacketGroup) collapsePromotionByteCount() ByteCount {
	round := func(bytes ByteCount) ByteCount { return (bytes + 63) / 64 * 64 }
	bytes := round(ByteCount(unsafe.Sizeof(parsedPacketGroup{})))
	bytes = addReceiveQueueByteCount(bytes, round(ByteCount(cap(self.packets))*ByteCount(unsafe.Sizeof(parsedPacket{}))))
	pathCount := max(ByteCount(len(self.packets)), ByteCount(self.retainedIpPathCount))
	bytes = addReceiveQueueByteCount(bytes, pathCount*round(ByteCount(unsafe.Sizeof(IpPath{}))))
	for index := range self.packets {
		packet := &self.packets[index]
		path := packet.ipPath
		bytes = addReceiveQueueByteCount(bytes, round(ByteCount(cap(path.SourceIp)+cap(path.DestinationIp))))
		bytes = addReceiveQueueByteCount(bytes, round(ByteCount(len(path.ServerName)+len(packet.pin.appId))))
		if packet.transportAttribution != nil {
			bytes = addReceiveQueueByteCount(bytes, round(ByteCount(unsafe.Sizeof(transportPacketAttribution{}))))
		}
	}
	if self.transportAttribution != nil {
		bytes = addReceiveQueueByteCount(bytes, round(ByteCount(unsafe.Sizeof(transportPacketAttribution{}))))
	}
	if self.admissionObservations != nil {
		bytes = addReceiveQueueByteCount(bytes, round(ByteCount(unsafe.Sizeof(sendPackAdmissionObservations{}))))
		bytes = addReceiveQueueByteCount(bytes, round(sendPackAdmissionObservationCapacity*
			ByteCount(unsafe.Sizeof(pendingSendPackAdmissionObservation{})+unsafe.Sizeof(pendingNoAckAdmissionObservation{}))))
	}
	return bytes
}

// What the group holds on the heap besides its packets, each object as the heap
// sizes it: the descriptor, the list of its packets, their paths with their
// addresses and server names, and its observers' records.
func (self *parsedPacketGroup) heldByteCount() ByteCount {
	byteCount := HeapObjectByteCount(int(unsafe.Sizeof(*self))) +
		HeapObjectByteCount(cap(self.packets)*int(unsafe.Sizeof(parsedPacket{})))
	if path := self.ipPath; path != nil {
		// the members' paths borrow its addresses
		byteCount += HeapObjectByteCount(int(unsafe.Sizeof(*path))) +
			HeapObjectByteCount(len(path.SourceIp)+len(path.DestinationIp))
	}
	memberPathCount := 0
	for index := range self.packets {
		packet := &self.packets[index]
		if packet.ipPath != nil {
			byteCount += HeapObjectByteCount(len(packet.ipPath.ServerName))
			if packet.ipPath != self.ipPath {
				memberPathCount += 1
			}
		}
		if packet.transportAttribution != nil && packet.transportAttribution != self.transportAttribution {
			byteCount += HeapObjectByteCount(int(unsafe.Sizeof(*packet.transportAttribution)))
		}
	}
	byteCount += HeapObjectByteCount(memberPathCount * int(unsafe.Sizeof(IpPath{})))
	if self.transportAttribution != nil {
		byteCount += HeapObjectByteCount(int(unsafe.Sizeof(*self.transportAttribution)))
	}
	if self.admissionObservations != nil {
		byteCount += HeapObjectByteCount(int(unsafe.Sizeof(*self.admissionObservations)))
	}
	return byteCount
}

// Reports whether the group counts what it holds itself (countHeld). The Pack
// of a tracked race candidate or compacted group counts it while it waits, and
// its first retained message then reserves it (sendGroupMemoryByteCount).
// Never changes between an offer and the group's end.
func (self *parsedPacketGroup) countsHeld() bool {
	if self.completionClient == nil || len(self.packets) == 0 {
		return false
	}
	flags := self.completionFlags.Load()
	return flags&groupCompletionTracked == 0 ||
		flags&(groupCompletionCandidate|groupCompletionCompactedMetadata) == 0
}

// Counts what the group holds besides its packets from when it is let into the
// queue until nothing refers to it: through the write and the wait for the peer's
// acknowledgement. The caller of a refused offer, or the last of the public
// return, the terminal callback and the flow's claim gives it back
// (uncountHeld), at the same size: only a refused group is compacted. One that is
// written without the queue is over at once and is not counted.
func (self *parsedPacketGroup) countHeld() {
	// a sequence that ends meanwhile can hand it to the next one
	if self.marks&groupMarkCounted == 0 {
		self.marks |= groupMarkCounted
		self.heldBudget().Count(self.heldByteCount())
	}
}

func (self *parsedPacketGroup) uncountHeld() {
	if self.marks&groupMarkCounted != 0 {
		self.heldBudget().Uncount(self.heldByteCount())
	}
}

// The budget of the exit the group was offered to, as its Pack's.
func (self *parsedPacketGroup) heldBudget() *TransferMemoryBudget {
	client := self.completionClient.client
	if client == nil {
		return nil
	}
	return client.settings.SendBufferSettings.ResendQueueBudget
}

// The serializer has already reserved this charge jointly with its item.
// Splitting it changes ownership, never the parent's total or availability.
func (self *parsedPacketGroup) retainGroupMemory(budget *TransferMemoryBudget, bytes ByteCount) {
	if self.completionFlags.Load()&groupCompletionTracked == 0 || self.collapseOwner != nil {
		return
	}
	owner := &tcpCollapseGroup{remaining: len(self.packets), budget: budget, budgetBytes: bytes}
	if len(self.packets) > 64 {
		words := 2 * ((len(self.packets) - 1) / 64)
		capacity := 2
		for capacity < words {
			capacity *= 2
		}
		owner.stateWords = make([]uint64, words, capacity)
	}
	update := self.collapseAdmission.update
	update.stateLock.Lock()
	owner.published = self.collapseStartWithLock()
	owner.sourceId = self.collapseSource.sequenceId
	self.collapseOwner = owner
	update.stateLock.Unlock()
}

// Promotion retains the source's numeric identity, never its worker graph.
func (self *parsedPacketGroup) collapseSourceIdWithLock() Id {
	if self.collapseSource != nil {
		return self.collapseSource.sequenceId
	}
	if self.collapseOwner != nil {
		return self.collapseOwner.sourceId
	}
	return Id{}
}

// A descriptor can span several generations. Its final accepted control
// starts both raw and durable proof, including when no range owner exists.
func (self *parsedPacketGroup) collapseStartWithLock() int {
	if self.completionFlags.Load()&groupCompletionDequeued == 0 {
		return 0
	}
	for index := range self.packets {
		if self.packets[index].collapseAdmission.epoch == self.collapseAdmission.epoch {
			return index
		}
	}
	return len(self.packets)
}

// Returns one original's exact state; only the flow lock reads these bits.
func (self *tcpCollapseGroup) stateWithLock(index int) (*uint64, *uint64, uint64) {
	if index < 64 {
		return &self.materialized, &self.disposed, uint64(1) << uint(index)
	}
	block := (index/64 - 1) * 2
	return &self.stateWords[block], &self.stateWords[block+1], uint64(1) << uint(index%64)
}

// Claims are descriptor links, not an additional raw queue or bitmap. Their
// list order is never used as evidence of a producer's enqueue order.
func (self *parsedPacketGroup) linkCollapseWithLock() {
	flags := self.completionFlags.Load()
	if flags&(groupCompletionLinked|groupCompletionDisposed|groupCompletionDone|groupCompletionAbandoned) != 0 {
		return
	}
	update := self.collapseAdmission.update
	if update.sequenceClaimsTail == nil {
		update.sequenceClaims = self
	} else {
		update.sequenceClaimsTail.collapseNext = self
	}
	update.sequenceClaimsTail = self
	self.completionFlags.Or(groupCompletionLinked)
}

// Unlinks this admission without subtracting overlapping durable coverage.
func (self *parsedPacketGroup) unlinkCollapseWithLock() {
	if self.completionFlags.Load()&groupCompletionLinked == 0 {
		return
	}
	update := self.collapseAdmission.update
	var previous *parsedPacketGroup
	for link := &update.sequenceClaims; *link != nil; link = &(*link).collapseNext {
		if *link == self {
			*link = self.collapseNext
			if update.sequenceClaimsTail == self {
				update.sequenceClaimsTail = previous
			}
			break
		}
		previous = *link
	}
	self.collapseNext = nil
	self.completionFlags.And(^groupCompletionLinked)
	if self.completionFlags.Load()&(groupCompletionTerminal|groupCompletionReturned) == groupCompletionTerminal|groupCompletionReturned {
		self.collapseNext = update.sequenceReleasedClaims.Load()
		update.sequenceReleasedClaims.Store(self)
	}
}

// Detached terminal descriptors need no new release owner. Drain their existing
// links outside the flow lock so budget notification never nests underneath it.
func (self *multiClientChannelUpdate) releaseCollapseClaims() {
	defer self.releaseSynRetryMemory()
	if self.sequenceReleasedClaims.Load() == nil && !self.sequenceCloseReady.Load() {
		return
	}
	self.stateLock.Lock()
	var parent *RemoteUserNatMultiClient
	if self.sequenceCloseReady.Load() && self.sequenceSynOffers == 0 && !self.pendingCollapseCloseWithLock() &&
		self.sequenceCloseReady.Swap(false) && self.cancel != nil && !self.IsDone() {
		// Serialize retirement with a later source SYN reset. Notification is
		// outside this lock; no callback or joining operation runs here.
		self.clearSynRetryWithLock()
		self.cancel()
		parent = self.sequenceParent
		self.clearRaceWithLock()
		self.abandonCollapseClaimsWithLock()
	}
	groups := self.sequenceReleasedClaims.Swap(nil)
	self.stateLock.Unlock()
	if parent != nil {
		parent.notifyFlowReaper()
	}
	for groups != nil {
		group := groups
		groups, group.collapseNext = group.collapseNext, nil
		group.releaseCollapseMemory()
	}
}

// Source replay, not producer return order, decides whether a pending reset
// closes or starts another cohort. Refused offers never enter this list.
func (self *multiClientChannelUpdate) pendingCollapseCloseWithLock() bool {
	client := self.client.Load()
	for group := self.sequenceClaims; group != nil; group = group.collapseNext {
		if group.completionFlags.Load()&(groupCompletionDequeued|groupCompletionAbandoned) != 0 ||
			client != nil && group.completionClient != client ||
			client == nil && !group.awaitingCollapsePromotionWithLock() {
			continue
		}
		for index := range group.packets {
			if path := group.packets[index].ipPath; path.Syn || path.Rst {
				return true
			}
		}
	}
	return false
}

// Race termination revokes promotion, not any retained source item. Its target
// still releases range charge after callback and public return have both ended.
func (self *multiClientChannelUpdate) abandonCollapseClaimsWithLock() {
	for group := self.sequenceClaims; group != nil; {
		next := group.collapseNext
		if self.IsDone() || group.completionClient != self.client.Load() {
			group.completionFlags.Or(groupCompletionAbandoned)
			group.unlinkCollapseWithLock()
		}
		group = next
	}
}

// Successful channel handoff and source dequeue may race. Either proves
// admission; exactly one records performance/hold time, before serialization.
func (self *parsedPacketGroup) sendGroupAdmitted(source *SendSequence) {
	if self.connectSynOffer != nil {
		self.completionClient.observeConnectSynAdmission(self.connectSynOffer)
	}
	self.admitAffinityTransition()
	if self.completionFlags.Load()&groupCompletionTracked == 0 {
		self.completionFlags.Or(groupCompletionAdmitted)
		return
	}
	update := self.collapseAdmission.update
	defer update.releaseCollapseClaims()
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	self.admitCollapseWithLock(source, false)
}

// Admission accounting is independent of coverage and source control order.
func (self *parsedPacketGroup) admitCollapseWithLock(source *SendSequence, sourceOrdered bool) {
	self.affinitySourceState |= affinitySourceAdmitted
	if self.affinitySourceRegistration != 0 {
		entry := self.collapseAdmission.update.affinitySources.entryWithLock(int(self.affinitySourceRegistration&0xff) - 1)
		if entry == nil || entry.epoch != self.affinitySourceRegistration>>8 {
			panic("affinity source admission lost its exact enrollment")
		}
		entry.seen = true
	}
	if self.completionFlags.Load()&groupCompletionAdmitted != 0 {
		return
	}
	self.completionFlags.Or(groupCompletionAdmitted)
	self.collapseSource = source
	self.admissionTime = time.Now()
	self.validateCollapseCandidateWithLock()
	if self.completionFlags.Load()&groupCompletionAbandoned != 0 {
		return
	}
	self.linkCollapseWithLock()
	update := self.collapseAdmission.update
	if self.completionClient != update.client.Load() || update.IsDone() || self.completionClient.IsDone() {
		return
	}
	self.observeCollapseAdmissionWithLock(sourceOrdered)
}

// A selected winner can adopt an admission after it was made. Metrics have
// their own SYN generation because a queued SYN need not be dequeued yet.
func (self *parsedPacketGroup) observeCollapseAdmissionWithLock(sourceOrdered bool) {
	update := self.collapseAdmission.update
	if self.completionFlags.Or(groupCompletionObserved)&groupCompletionObserved != 0 {
		return
	}
	if self.collapseAdmission.epoch == update.sequenceAdmissionEpoch {
		update.downloadStartWindow = max(update.downloadStartWindow, self.downloadStartWindow)
	}
	for index := range self.packets {
		path := self.packets[index].ipPath
		if dialProbePacket(path) && self.completionFlags.Load()&groupCompletionAbandoned == 0 {
			update.startSynWaitWithLock(self.completionClient, self.completionSelection, path, self.admissionTime)
		}
		if path.Syn && (!update.sequenceMetricSynSeen || update.sequenceMetricSynNumber != path.SequenceNumber) {
			update.ackPerformance.reset()
			update.sequenceMetricSynSeen, update.sequenceMetricSynNumber = true, path.SequenceNumber
		}
		if path.Protocol == IpProtocolTcp {
			update.ackPerformance.observe(self.admissionTime, path.Ack, path.AckSequenceNumber)
		}
		if !sourceOrdered && self.collapseOrder() == 0 {
			update.sequenceAdmissionAck = path.AckSequenceNumber
			update.sequenceAdmissionWindow = path.TcpWindowSize
			update.sequenceAdmissionStateSeen = true
		}
	}
	if admittedAt := self.admissionTime; update.sequenceTime.time().Before(admittedAt) {
		update.sequenceTime = monotonicTimeOf(admittedAt)
	}
	if self.collapseSource != nil {
		update.noteUploadWithLock(self.collapseSource.uploadRoom, self, self.admissionTime)
	}
}

// The sole source consumer supplies FIFO, including an unbuffered handoff.
// An offer's eventual public return cannot change this order.
func (self *parsedPacketGroup) sendGroupDequeued(source *SendSequence) {
	if self.connectSynOffer != nil {
		self.completionClient.observeConnectSynAdmission(self.connectSynOffer)
	}
	self.admitAffinityTransition()
	if self.completionFlags.Load()&groupCompletionTracked == 0 {
		self.completionFlags.Or(groupCompletionAdmitted)
		return
	}
	update := self.collapseAdmission.update
	defer update.releaseCollapseClaims()
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if self.completionFlags.Or(groupCompletionReceived)&groupCompletionReceived != 0 {
		return
	}
	if !self.nativeSynOpeningStampCurrentWithLock() {
		self.completionFlags.Or(groupCompletionAbandoned)
	}
	// A canceled receive still proves enqueue if its producer is paused.
	// Record only successful admission; never replay generation/close state.
	if source.ctx.Err() != nil {
		self.collapseSource = source
		following, ack, window, seen := self.followingCollapseStateWithLock()
		self.admitCollapseWithLock(source, false)
		if following && self.completionFlags.Load()&groupCompletionAbandoned == 0 &&
			self.completionClient == update.client.Load() && !update.IsDone() && !self.completionClient.IsDone() {
			update.sequenceAdmissionAck, update.sequenceAdmissionWindow = ack, window
			update.sequenceAdmissionStateSeen = seen
		}
		return
	}
	self.admitCollapseWithLock(source, true)
	self.validateCollapseCandidateWithLock()
	order := update.nextCollapseOrderWithLock()
	if order == 0 {
		self.completionFlags.Or(groupCompletionAbandoned)
		self.unlinkCollapseWithLock()
	}
	for {
		flags := self.completionFlags.Load()
		if self.completionFlags.CompareAndSwap(flags, flags&0xffff|groupCompletionDequeued|order<<16) {
			break
		}
	}
	if !self.nativeSynOpeningCurrentWithLock() {
		self.completionFlags.Or(groupCompletionAbandoned)
	}
	if self.completionFlags.Load()&groupCompletionAbandoned != 0 || update.IsDone() || self.completionClient.IsDone() {
		return
	}
	if self.completionClient != update.client.Load() {
		if self.awaitingCollapsePromotionWithLock() {
			self.observeCandidateControlWithLock()
		}
		return
	}
	self.observeCollapseAdmissionWithLock(true)
	self.activateCollapseWithLock()
}

// Accepted controls outlive an unfunded raw descriptor on the existing bounded
// race/provider owner. No packet, descriptor, source worker or range is retained.
type tcpCandidateControlState struct {
	sourceId       Id
	order          uint64
	synOrder       uint64
	synIndex       int
	rstOrder       uint64
	synNumber      uint32
	synEnd         uint32
	sequenceNumber uint32
	ackNumber      uint32
	window         uint16
	synSeen        bool
	ambiguousSyn   bool
	controlSeen    bool
	closed         bool
	finSeen        bool
	ackSeen        bool
	finSequence    uint32
	ackSequence    uint32
	admittedAt     time.Time
	performance    tcpAckPerformance
}

// Exact race validation precedes this call. Only the candidate's newest source
// may change its semantic tail; failed admission and cleanup receives never do.
func (self *parsedPacketGroup) observeCandidateControlWithLock() {
	update := self.collapseAdmission.update
	state := &update.race.clientStates[self.completionClient].collapseControl
	sourceId := self.collapseSourceIdWithLock()
	if sourceId.LessThan(state.sourceId) || self.collapseOrder() <= state.order {
		return
	}
	if state.order == 0 {
		state.synSeen, state.synNumber, state.synEnd = update.synGenerationSeen, update.synGenerationNumber, update.synGenerationEnd
		state.finSeen, state.finSequence = update.egressFinSeen, update.egressFinSequence
		state.ackSeen, state.ackSequence = update.egressAckSeen, update.egressAckSequence
		state.performance = update.ackPerformance
	}
	state.sourceId, state.order = sourceId, self.collapseOrder()
	if state.admittedAt.Before(self.admissionTime) {
		state.admittedAt = self.admissionTime
	}
	changed := false
	for index := range self.packets {
		path := self.packets[index].ipPath
		if path.Rst {
			state.rstOrder, state.closed, state.controlSeen = state.order, true, true
			changed = true
		}
		if path.Syn && (!state.synSeen || state.synNumber != path.SequenceNumber) {
			// Once histories may diverge, equal ISNs cannot re-establish
			// cross-candidate lineage. This sticky bit cannot wrap.
			state.ambiguousSyn = state.ambiguousSyn || state.synOrder != 0
			state.synSeen, state.synNumber, state.synOrder = true, path.SequenceNumber, state.order
			state.synEnd = tcpPacketNextSequenceNumberWithPayloadByteCount(path, path.TcpPayloadByteCount)
			state.synIndex = index
			state.closed, state.controlSeen = false, true
			state.finSeen, state.ackSeen = false, false
			state.finSequence, state.ackSequence = 0, 0
			state.performance.reset()
			changed = true
		}
		if path.Syn && state.synSeen && state.synNumber == path.SequenceNumber {
			end := tcpPacketNextSequenceNumberWithPayloadByteCount(path, path.TcpPayloadByteCount)
			if end-(state.synNumber+1) < 1<<31 && int32(end-state.synEnd) > 0 {
				state.synEnd = end
			}
		}
		state.sequenceNumber, state.ackNumber, state.window = path.SequenceNumber, path.AckSequenceNumber, path.TcpWindowSize
		state.performance.observe(self.admissionTime, path.Ack, path.AckSequenceNumber)
		if path.Ack {
			updateLatestTcpSequence(&state.ackSeen, &state.ackSequence, path.AckSequenceNumber)
		}
		if path.Fin {
			updateLatestTcpSequence(&state.finSeen, &state.finSequence, path.SequenceNumber+uint32(path.TcpPayloadByteCount)+1)
		}
	}
	if changed {
		update.observeCandidateCloseWithLock()
	}
}

// A reset closes its own known cohort. Another candidate's genuinely newer
// open cohort fails open; a late copy of its identical SYN cannot undo a reset.
func (self *multiClientChannelUpdate) observeCandidateCloseWithLock() {
	if self.race == nil {
		return
	}
	closed := false
	for _, candidate := range self.race.clientStates {
		state := &candidate.collapseControl
		if !state.controlSeen {
			continue
		}
		if state.closed {
			closed = true
			continue
		}
		matched := false
		for _, other := range self.race.clientStates {
			reset := &other.collapseControl
			if reset.controlSeen && reset.closed && !state.ambiguousSyn && !reset.ambiguousSyn && state.synSeen == reset.synSeen &&
				(!state.synSeen || state.synNumber == reset.synNumber) {
				matched = true
				break
			}
		}
		if !matched {
			self.sequenceCloseReady.Store(false)
			return
		}
	}
	self.sequenceCloseReady.Store(closed)
}

// Applies source controls and reconciles previously admitted ACK progress.
// Publishing/teardown never invokes this transition.
func (self *parsedPacketGroup) activateCollapseWithLock() {
	update := self.collapseAdmission.update
	if self.completionFlags.Load()&groupCompletionAbandoned != 0 {
		return
	}
	clientChanged := update.sequenceClient != self.completionClient
	sourceId := self.collapseSourceIdWithLock()
	if !clientChanged && sourceId.LessThan(update.sequenceSourceId) {
		return
	}
	forceSynIndex := -1
	if race := update.race; race != nil {
		if candidate := race.clientStates[self.completionClient]; candidate != nil &&
			candidate.collapseControl.synOrder == self.collapseOrder() {
			forceSynIndex = candidate.collapseControl.synIndex
		}
	}
	if self.collapseAdmission.epoch != update.sequenceAdmissionEpoch {
		reset := forceSynIndex >= 0
		for index := range self.packets {
			path := self.packets[index].ipPath
			reset = reset || path.Rst || path.Syn && (!update.synGenerationSeen || update.synGenerationNumber != path.SequenceNumber)
		}
		if !reset && (sourceId != update.sequenceResetSourceId || update.sequenceResetOrder == 0 ||
			self.collapseOrder() <= update.sequenceResetOrder) {
			return
		}
		self.collapseAdmission.epoch = update.sequenceAdmissionEpoch
	}
	if !clientChanged && self.collapseOrder() <= update.sequenceControlOrder {
		return
	}
	following, acceptedAck, acceptedWindow, acceptedStateSeen := self.followingCollapseStateWithLock()
	update.sequenceSourceId = sourceId
	update.sequenceControlOrder = self.collapseOrder()
	if clientChanged {
		update.sequenceCovered = false
		update.sequenceAckPositionSeen = false
		update.sequenceSynSeen = false
		update.sequenceRecovery.clear()
		update.sequenceClient = self.completionClient
	}
	for index := range self.packets {
		packet := &self.packets[index]
		path := packet.ipPath
		forceSyn := path.Syn && index == forceSynIndex
		if path.Rst || forceSyn || path.Syn && (!update.synGenerationSeen || update.synGenerationNumber != path.SequenceNumber) {
			admittedAt := update.sequenceTime
			if forceSyn && update.synGenerationSeen && update.synGenerationNumber == path.SequenceNumber {
				// The candidate source proved a new cohort even when an
				// intervening unwritten SYN vanished before winner replay.
				update.resetSynGenerationWithLock(path.SequenceNumber,
					tcpPacketNextSequenceNumberWithPayloadByteCount(path, path.TcpPayloadByteCount))
			}
			update.resetSequenceWithLock(packet)
			if path.Syn {
				update.restartSynWaitWithLock(self.completionClient, self.completionSelection, path, self.admissionTime)
			}
			update.sequenceTime = admittedAt
			self.collapseAdmission.epoch = update.sequenceAdmissionEpoch
			update.sequenceResetSourceId, update.sequenceResetOrder = sourceId, self.collapseOrder()
			update.sequenceSynSeen = false
			if owner := self.collapseOwner; owner != nil {
				owner.published = index
			}
			if observations := self.admissionObservations; observations != nil && path.Syn {
				proof := &observations.synAdmission
				if proof.update == update && proof.sequence == path.SequenceNumber && proof.responseClient == self.completionClient {
					update.receivedInbound.Store(true)
					update.deferredInboundHealth = !proof.responseHealthCredited
					update.synGenerationAwaiting = false
					update.observeTcpRecoveryAckWithLock(self.completionClient, proof.responseControl)
				}
			}
		}
		if path.Syn {
			update.sequenceMetricSynSeen, update.sequenceMetricSynNumber = true, path.SequenceNumber
			end := tcpPacketNextSequenceNumberWithPayloadByteCount(path, path.TcpPayloadByteCount)
			if update.synGenerationSeen && update.synGenerationNumber == path.SequenceNumber &&
				end-(update.synGenerationNumber+1) < 1<<31 && int32(end-update.synGenerationEnd) > 0 {
				update.synGenerationEnd = end
			}
		}
		// Source order reconciles a producer observation delayed after its
		// enqueue. ACK progress is monotonic, so an existing sample is not
		// counted twice; a new SYN deliberately resets its own metric cohort.
		update.ackPerformance.observe(self.admissionTime, path.Ack, path.AckSequenceNumber)
		update.sequenceAdmissionAck = path.AckSequenceNumber
		update.sequenceAdmissionWindow = path.TcpWindowSize
		update.sequenceAdmissionStateSeen = true
		packet.collapseAdmission.epoch = update.sequenceAdmissionEpoch
		if update.observeTcpControlAtSourceOrderWithLock(tcpControlFromIpPath(path), false, self.collapseOrder()) {
			update.sequenceCloseReady.Store(true)
		}
	}
	if following {
		update.sequenceAdmissionAck, update.sequenceAdmissionWindow = acceptedAck, acceptedWindow
		update.sequenceAdmissionStateSeen = acceptedStateSeen
	}
	self.publishCollapseWithLock()
}

// Every other raw claim on this same source follows the current dequeue.
// Keep its accepted control available for teardown even if it is later disposed.
// Conflicting raw controls retain the producer observation until FIFO resolves it.
func (self *parsedPacketGroup) followingCollapseStateWithLock() (bool, uint32, uint16, bool) {
	update := self.collapseAdmission.update
	found, coherent := false, true
	var ack uint32
	var window uint16
	for group := update.sequenceClaims; group != nil; group = group.collapseNext {
		if group == self || group.completionClient != self.completionClient ||
			group.completionFlags.Load()&(groupCompletionReceived|groupCompletionAbandoned) != 0 ||
			group.collapseSourceIdWithLock() != self.collapseSourceIdWithLock() {
			continue
		}
		path := group.packets[len(group.packets)-1].ipPath
		if found && (ack != path.AckSequenceNumber || window != path.TcpWindowSize) {
			coherent = false
		}
		found, ack, window = true, path.AckSequenceNumber, path.TcpWindowSize
	}
	if found && coherent {
		return true, ack, window, true
	}
	return found, update.sequenceAdmissionAck, update.sequenceAdmissionWindow, update.sequenceAdmissionStateSeen
}

// Before Run, a competing accepted SYN has no source-owned generation yet.
// Old ingress close edges must not retire it against the prior FIN cohort.
func (self *multiClientChannelUpdate) pendingCollapseResetWithLock() bool {
	for group := self.sequenceClaims; group != nil; group = group.collapseNext {
		if group.completionClient != self.client.Load() || group.collapseOrder() != 0 {
			continue
		}
		for index := range group.packets {
			path := group.packets[index].ipPath
			if path.Rst || path.Syn && (!self.synGenerationSeen || self.synGenerationNumber != path.SequenceNumber) {
				return true
			}
		}
	}
	return false
}

// A processed source cursor is never proof. Only the materialized bits may
// enter durable coverage; controls and admission clocks were already recorded.
func (self *parsedPacketGroup) publishCollapseWithLock() {
	owner := self.collapseOwner
	update := self.collapseAdmission.update
	if owner == nil || self.completionFlags.Load()&groupCompletionDequeued == 0 ||
		self.completionFlags.Load()&groupCompletionAbandoned != 0 ||
		self.collapseAdmission.epoch != update.sequenceAdmissionEpoch || self.completionClient != update.client.Load() ||
		update.IsDone() || self.completionClient.IsDone() {
		return
	}
	for owner.published < len(self.packets) {
		index := owner.published
		materialized, disposed, bit := owner.stateWithLock(index)
		if (*materialized|*disposed)&bit == 0 {
			break
		}
		owner.published++
		if *materialized&bit != 0 {
			packet := &self.packets[index]
			if packet.ipPath.Syn {
				update.sequenceSynSeen, update.sequenceSynNumber = true, packet.ipPath.SequenceNumber
				offer, selection := self.connectSynOffer, self.completionSelection
				if offer != nil && offer.orderedReturnEligible && offer.returnSource == (Id{}) && owner.sourceId != (Id{}) &&
					update.synGenerationSeen && update.synGenerationNumber == packet.ipPath.SequenceNumber &&
					selection != nil && selection == update.client.loadSelection() {
					proof := &update.connectSynReturn
					if proof.offer == nil || proof.selection != selection ||
						proof.offer.returnEpoch != update.sequenceAdmissionEpoch || proof.offer.returnSource != owner.sourceId {
						offer.returnSource, offer.returnEpoch = owner.sourceId, update.sequenceAdmissionEpoch
						*proof = tcpConnectSynReturn{offer: offer, selection: selection}
					}
				}
			}
			update.updateMaterializedSequenceWithLock(packet, packet.ipPath.TcpPayloadByteCount)
		}
	}
	if owner.remaining == 0 {
		self.unlinkCollapseWithLock()
	}
}

// Disposition precedes original pool return and follows successful retention.
// An unfunded first chunk disposes the raw group before its source waits.
func (self *parsedPacketGroup) sendGroupDisposition(start, end int, materialized bool) {
	if materialized && self.receiveAckOffer.use != nil && self.completionFlags.Load()&groupCompletionAck != 0 {
		disposition := receiveAckSourceDispatched
		offer := &self.receiveAckOffer
		const written = receiveAckClockSecured | receiveAckQuestionWritten
		if (offer.clockOffset != 0 || offer.silence != 0) && offer.disposition.Load()&written != written {
			// A retained reset-only prefix cannot supply the clock for a
			// response-bearing suffix that the source later disposes, nor one
			// that asks nothing the silence of a question in the suffix.
			for index := start; index < end && disposition&written != written; index++ {
				path := self.packets[index].ipPath
				if !terminalReceiveAckReset(path) {
					disposition |= receiveAckClockSecured
				}
				if receiveAckAsks(path) {
					disposition |= receiveAckQuestionWritten
				}
			}
		}
		offer.observeDisposition(disposition)
	}
	if offer := self.connectSynOffer; offer != nil && materialized {
		// The group callback joins only errors. A later unwritten chunk
		// cannot retract a SYN already taken by an earlier serializer.
		for index := start; index < end; index++ {
			if self.packets[index].ipPath.Syn {
				offer.materialized.Store(true)
				break
			}
		}
	}
	if self.completionFlags.Load()&groupCompletionTracked == 0 {
		// Chunks report in order: after the last one no packet of it waits.
		if end == len(self.packets) && self.completionFlags.Or(groupCompletionDisposed)&groupCompletionReturned != 0 {
			self.forgetPacketBytes(0, end)
		}
		return
	}
	update := self.collapseAdmission.update
	defer update.releaseCollapseClaims()
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if materialized {
		self.affinitySourceState |= affinitySourceMaterialized
	} else if start == 0 && end == len(self.packets) && self.completionFlags.Load()&groupCompletionAdmitted != 0 {
		// An admitted opening that never materialized has no remaining wake
		// source. A raw refusal, newer owner or retained prefix keeps its custody.
		request, opening := self.synRetry, update.synRetry
		if request != nil && request.serial != 0 && request.openingSerial != 0 && opening != nil &&
			opening.serial == request.serial && opening.openingSerial == request.openingSerial {
			update.clearSynRetryWithLock()
		}
	}
	owner := self.collapseOwner
	if owner == nil {
		if materialized {
			panic("materialized group without retained range ownership")
		}
		self.completionFlags.Or(groupCompletionDisposed)
		self.collapseAdmission.releaseTcpRecoveryWithLock()
		self.unlinkCollapseWithLock()
		return
	}
	for index := start; index < end; index++ {
		written, disposed, bit := owner.stateWithLock(index)
		if (*written|*disposed)&bit != 0 {
			continue
		}
		if materialized {
			*written |= bit
			self.noteSynRetryControlMaterializedWithLock(index)
		} else {
			*disposed |= bit
		}
		owner.remaining--
	}
	if self.completionFlags.Load()&groupCompletionReturned != 0 {
		self.forgetPacketBytes(start, end)
	}
	if !materialized {
		self.releaseDisposedTcpRecoveryWithLock()
	}
	self.publishCollapseWithLock()
	if owner.remaining == 0 && self.completionClient == update.client.Load() {
		self.unlinkCollapseWithLock()
	}
}

// The terminal callback preserves provider accounting and completion once.
// A range error cannot erase a successfully retained prefix.
func (self *parsedPacketGroup) sendAckResult(_ ByteCount, err error) {
	if self.completionFlags.Or(groupCompletionDone)&groupCompletionDone != 0 {
		return
	}
	defer func() {
		flags := self.completionFlags.Or(groupCompletionTerminal)
		if flags&(groupCompletionTracked|groupCompletionReturned) == groupCompletionReturned {
			self.uncountHeld()
		}
		self.releaseCollapseMemory()
		self.releaseLoserReset()
	}()
	if self.completionFlags.Load()&groupCompletionTracked != 0 {
		update := self.collapseAdmission.update
		update.stateLock.Lock()
		self.affinitySourceState |= affinitySourceTerminal
		if err != nil {
			self.affinitySourceState |= affinitySourceFailed
		} else if update.nativeAckReplayEvidence != nil {
			self.recordNativeAckPeerDataWithLock(update)
		}
		self.settleAffinitySourceWithLock()
		self.publishCollapseWithLock()
		self.collapseAdmission.releaseTcpRecoveryWithLock()
		self.collapseAdmission.revokeTcpRecoveryWithLock(err)
		if self.collapseOwner == nil || !self.awaitingCollapsePromotionWithLock() {
			self.unlinkCollapseWithLock()
		}
		update.stateLock.Unlock()
	} else {
		self.collapseAdmission.complete(err)
	}
	self.completionClient.observePacketGroupTransferCompletion(self, self.completionFlags.Load()&groupCompletionAck != 0, err)
}

// Only a materialized singleton proves the exact peer-acknowledged DATA
// member in constant time. A nil group terminal alone proves neither.
func (self *parsedPacketGroup) recordNativeAckPeerDataWithLock(update *multiClientChannelUpdate) {
	owner := self.collapseOwner
	const custody = groupCompletionAck | groupCompletionAdmitted | groupCompletionDequeued
	if owner == nil || owner.materialized&1 == 0 || len(self.packets) != 1 ||
		self.completionFlags.Load()&(custody|groupCompletionAbandoned) != custody ||
		self.collapseAdmission.epoch != update.sequenceAdmissionEpoch ||
		self.completionSelection == nil || self.completionSelection != update.client.loadSelection() ||
		owner.sourceId == (Id{}) {
		return
	}
	path := self.packets[0].ipPath
	if !path.Ack || path.Syn || path.Fin || path.Rst || path.TcpPayloadByteCount == 0 {
		return
	}
	proof := &update.nativeAckReplayEvidence.peerData
	order := self.collapseOrder()
	if proof.sourceId != owner.sourceId || proof.epoch != self.collapseAdmission.epoch || proof.order < order {
		*proof = nativeAckPeerDataReceipt{
			sourceId: owner.sourceId, epoch: self.collapseAdmission.epoch, order: order,
			sequence: path.SequenceNumber, ack: path.AckSequenceNumber,
		}
	}
}

// This defer is installed only after the stalled fast path. The caller still
// owns refused packet buffers, and no callback or source reads their contents.
func (self *parsedPacketGroup) finishGroupOffer() {
	flags := self.completionFlags.Or(groupCompletionReturned)
	if flags&groupCompletionTracked != 0 {
		update := self.collapseAdmission.update
		update.stateLock.Lock()
		if self.completionFlags.Load()&groupCompletionAdmitted == 0 {
			// A refused descriptor has no source reader and may be retried.
			self.completionSelection = nil
		} else if owner := self.collapseOwner; owner != nil {
			for index := range self.packets {
				if written, disposed, bit := owner.stateWithLock(index); (*written|*disposed)&bit != 0 {
					self.forgetPacketBytes(index, index+1)
				}
			}
		}
		self.affinitySourceState |= affinitySourceReturned
		self.settleAffinitySourceWithLock()
		update.stateLock.Unlock()
	} else {
		// Untracked callbacks do not read the selection receipt. Their
		// producer keeps its own exact local receipt through public return.
		self.completionSelection = nil
		const written = groupCompletionAdmitted | groupCompletionDisposed
		if flags&written == written {
			self.forgetPacketBytes(0, len(self.packets))
		}
		if flags&groupCompletionTerminal != 0 {
			self.uncountHeld()
		}
	}
	self.releaseCollapseMemory()
}

// Drops the references to the bytes of packets that were written or given up,
// once the offer has returned: the last of the two does it. Their buffers are
// back in the pools by then, while the group lasts until the acknowledgement,
// and a buffer that full pools drop would stay on the heap with it. What is
// still read of the packets is parsed (IpPath). A tracked group's caller holds
// its flow's lock.
func (self *parsedPacketGroup) forgetPacketBytes(start, end int) {
	for index := start; index < end; index++ {
		self.packets[index].packet = nil
		self.packets[index].payload = nil
	}
}

// The extra charge survives both the complete callback and the public offer.
// Budget release happens outside the flow lock and can occur exactly once.
func (self *parsedPacketGroup) releaseCollapseMemory() {
	flags := self.completionFlags.Load()
	if flags&(groupCompletionReturned|groupCompletionTerminal|groupCompletionTracked) !=
		groupCompletionReturned|groupCompletionTerminal|groupCompletionTracked {
		return
	}
	update := self.collapseAdmission.update
	update.stateLock.Lock()
	self.collapseSource = nil
	self.nativeAckRetry = nil
	self.nativeAckRetrySelection = nil
	self.nativeAckRetrySerial = 0
	if self.completionFlags.Load()&groupCompletionLinked != 0 {
		// No owner may read these roots after both ownership boundaries.
		// Existing parsed scalar metadata is sufficient for later promotion.
		for index := range self.packets {
			self.packets[index].packet = nil
			self.packets[index].payload = nil
		}
		update.stateLock.Unlock()
		return
	}
	self.completionSelection = nil
	// the callback and the public return can both get here
	counted := self.affinitySourceState&affinitySourceUncounted == 0
	self.affinitySourceState |= affinitySourceUncounted
	var budget *TransferMemoryBudget
	var bytes ByteCount
	if owner := self.collapseOwner; owner != nil {
		budget, bytes = owner.budget, owner.budgetBytes
		owner.budget, owner.budgetBytes = nil, 0
	}
	update.stateLock.Unlock()
	if counted {
		self.uncountHeld()
	}
	if budget != nil {
		budget.Release(bytes)
	}
}

// Only dequeued claims have source order. Winner promotion replays them in
// that order, without using the possibly inverted order of public returns.
func (self *multiClientChannelUpdate) commitCollapseClaimsWithLock(client *multiClientChannel) {
	pendingClose := self.sequenceCloseReady.Load()
	var state *tcpCandidateControlState
	if self.race != nil && self.race.clientStates[client] != nil {
		state = &self.race.clientStates[client].collapseControl
	}
	synPending, rstPending := state != nil && state.synOrder != 0, state != nil && state.closed && state.rstOrder != 0
	for group := self.sequenceClaims; group != nil; group = group.collapseNext {
		if group.completionClient == client {
			if group.completionSelection == nil && group.completionFlags.Load()&(groupCompletionCandidate|groupCompletionAbandoned) == groupCompletionCandidate {
				group.completionSelection = self.client.loadSelection()
			}
			group.observeCollapseAdmissionWithLock(group.collapseOrder() != 0)
		}
	}
	order := uint64(0)
	for {
		var next *parsedPacketGroup
		for group := self.sequenceClaims; group != nil; group = group.collapseNext {
			if group.completionClient == client && group.collapseOrder() > order &&
				(next == nil || group.collapseOrder() < next.collapseOrder()) {
				next = group
			}
		}
		if next == nil {
			break
		}
		order = next.collapseOrder()
		if synPending && state.synOrder < order {
			self.resetCandidateControlWithLock(client, state, true)
			synPending = false
		}
		if rstPending && state.rstOrder < order {
			self.resetCandidateControlWithLock(client, state, false)
			rstPending = false
		}
		next.observeCollapseAdmissionWithLock(true)
		next.activateCollapseWithLock()
		// An existing descriptor already replays every member in source order,
		// including opposite SYN/RST orders sharing one group ordinal.
		if state != nil {
			synPending = synPending && state.synOrder != order
			rstPending = rstPending && state.rstOrder != order
		}
		if next.completionFlags.Load()&groupCompletionDone != 0 {
			next.unlinkCollapseWithLock()
		}
	}
	if synPending {
		self.resetCandidateControlWithLock(client, state, true)
	}
	if rstPending {
		self.resetCandidateControlWithLock(client, state, false)
	}
	if state == nil || state.order == 0 {
		return
	}
	// Semantic admission is not retained proof. Preserve later raw admissions
	// until their own source replay resolves any unknown producer ordering.
	rawFollowing := false
	for group := self.sequenceClaims; group != nil; group = group.collapseNext {
		if group.completionClient == client && group.collapseSourceIdWithLock() == state.sourceId &&
			group.completionFlags.Load()&(groupCompletionReceived|groupCompletionAbandoned) == 0 {
			rawFollowing = true
			break
		}
	}
	if self.sequenceClient != client {
		self.sequenceCovered, self.sequenceAckPositionSeen, self.sequenceSynSeen = false, false, false
		self.sequenceRecovery.clear()
	}
	self.sequenceClient, self.sequenceSourceId, self.sequenceControlOrder = client, state.sourceId, state.order
	self.sequenceMetricSynSeen, self.sequenceMetricSynNumber = state.synSeen, state.synNumber
	if !rawFollowing {
		self.sequenceAdmissionAck, self.sequenceAdmissionWindow, self.sequenceAdmissionStateSeen = state.ackNumber, state.window, true
		self.ackPerformance = state.performance
	}
	if self.sequenceTime.time().Before(state.admittedAt) {
		self.sequenceTime = monotonicTimeOf(state.admittedAt)
	}
	self.egressFinSeen, self.egressFinSequence = state.finSeen, state.finSequence
	self.egressAckSeen, self.egressAckSequence = state.ackSeen, state.ackSequence
	self.sequenceCloseReady.Store(pendingClose || state.closed || self.observeTcpControlWithLock(tcpControlObservation{valid: true}, false))
}

// A source-dequeued but wholly unwritten reset has no retained descriptor.
// Reconcile its numeric semantic boundary without fabricating a range or SYN bit.
func (self *multiClientChannelUpdate) resetCandidateControlWithLock(client *multiClientChannel, state *tcpCandidateControlState, syn bool) {
	admittedAt := self.sequenceTime.time()
	if admittedAt.Before(state.admittedAt) {
		admittedAt = state.admittedAt
	}
	path := IpPath{Protocol: IpProtocolTcp, SequenceNumber: state.sequenceNumber,
		AckSequenceNumber: state.ackNumber, TcpWindowSize: state.window, Syn: syn, Rst: !syn}
	order := state.rstOrder
	if syn {
		path.SequenceNumber, order = state.synNumber, state.synOrder
		self.resetSynGenerationWithLock(state.synNumber, state.synEnd)
	}
	self.resetSequenceWithLock(&parsedPacket{ipPath: &path})
	if syn {
		self.restartSynWaitWithLock(client, self.client.loadSelection(), &path, state.admittedAt)
	}
	self.sequenceTime = monotonicTimeOf(admittedAt)
	self.sequenceSynSeen = false
	self.sequenceClient, self.sequenceSourceId, self.sequenceControlOrder = client, state.sourceId, order
	self.sequenceResetSourceId, self.sequenceResetOrder = state.sourceId, order
	self.sequenceCloseReady.Store(!syn)
}

// Unknown/conflicting controls fail open. A known exact pending original can
// suppress a duplicate, but never an intervening zero-window/ACK transition.
func (self *multiClientChannelUpdate) pendingSequenceCoversWithLock(packet *parsedPacket, client *multiClientChannel) bool {
	return self.pendingCandidateSequenceCoversWithLock(packet, client, nil)
}

// Candidate proof starts at its own latest SYN, including an unwritten one.
// A raw accepted claim has no dequeue order yet: only its current/newer live
// source may prove coverage, and unresolved conflicting controls still fail open.
func (self *multiClientChannelUpdate) pendingCandidateSequenceCoversWithLock(packet *parsedPacket, client *multiClientChannel, cohort *tcpCandidateControlState) bool {
	path := packet.ipPath
	covered := false
	for group := self.sequenceClaims; group != nil; group = group.collapseNext {
		if group.completionClient != client || group.collapseAdmission.epoch != self.sequenceAdmissionEpoch {
			continue
		}
		start := group.collapseStartWithLock()
		if group.collapseOrder() == 0 {
			for index := range group.packets {
				if prior := group.packets[index].ipPath; prior.Rst ||
					prior.Syn && (!path.Syn || prior.SequenceNumber != path.SequenceNumber) {
					return false
				}
			}
		}
		if cohort != nil {
			sourceId, order := group.collapseSourceIdWithLock(), group.collapseOrder()
			if sourceId == (Id{}) || sourceId.LessThan(cohort.sourceId) {
				continue
			}
			if order != 0 {
				if cohort.synSeen && cohort.synNumber != path.SequenceNumber || order < cohort.synOrder {
					continue
				}
				if order == cohort.synOrder {
					start = max(start, cohort.synIndex)
				}
			}
		}
		for index := start; index < len(group.packets); index++ {
			if owner := group.collapseOwner; owner != nil {
				_, disposed, bit := owner.stateWithLock(index)
				if *disposed&bit != 0 {
					continue
				}
			}
			original := &group.packets[index]
			prior := original.ipPath
			if path.Syn {
				if !prior.Syn || path.SequenceNumber != prior.SequenceNumber {
					continue
				}
				if len(packet.payload) == 0 {
					covered = true
					continue
				}
			}
			if prior.AckSequenceNumber != path.AckSequenceNumber || prior.TcpWindowSize != path.TcpWindowSize {
				if group.collapseOrder() == 0 {
					return false
				}
				continue
			}
			start := path.SequenceNumber
			end := tcpPacketNextSequenceNumber(path, packet.payload)
			originalEnd := tcpPacketNextSequenceNumberWithPayloadByteCount(prior, prior.TcpPayloadByteCount)
			if int32(end-start) >= 0 && int32(start-prior.SequenceNumber) >= 0 && int32(originalEnd-end) >= 0 {
				covered = true
			}
		}
	}
	return covered
}

// Retained SYN readiness owns identity metadata, never packet references.
// Existing parent reaper work consumes a granted FIFO turn; no timer or
// additional worker retries a capacity level.
package connect

import (
	"sync/atomic"
	"unsafe"
)

// Cache, index and active reaper references share this separately paid owner.
// Flow state guards slot/fence fields; the parent guards index links. A final
// reference releases credit outside both locks, independently of packet bytes.
type tcpSynRetryReadiness struct {
	parent             *RemoteUserNatMultiClient
	update             *multiClientChannelUpdate
	credit             *transferRetainedControlCredit
	references         atomic.Int32
	closed             atomic.Bool
	serial             uint64
	sequence           uint32
	epoch              uint64
	raceOrder          uint64
	sourceOrder        uint64
	attemptEpoch       uint64
	attemptSourceOrder uint64
	slots              []tcpSynRetryReadySlot
	count              int
	indexed            atomic.Bool
	previous, next     *tcpSynRetryReadiness
}

// Exact source/gate refusal and immutable installation token. The embedded
// intrusive waiter needs no allocation, notification channel or queue backing.
type tcpSynRetryReadySlot struct {
	source       *SendSequence
	gate         *resendCapacityGate
	waiter       resendCapacityWaiter
	installation uint64
	raceOrder    uint64
	sourceOrder  uint64
}

// Prepay the configured field and any already-created wider race. An admission
// that cannot pay this extra metadata keeps the original native-RTO fallback;
// the ordinary provider race is never narrowed to fit this quota.
func synRetryReadyCapacity(parent *RemoteUserNatMultiClient, update *multiClientChannelUpdate) int {
	capacity := 1
	if race := update.race; race != nil {
		capacity = max(capacity, race.clientLimit)
	}
	if parent != nil && parent.settings != nil {
		capacity = max(capacity, parent.settings.MultiRaceClientCount, parent.settings.MultiRaceDegradedClientCount, parent.settings.WindowSizeLimit)
		field := 0
		for _, settings := range parent.settings.WindowSizes {
			field = max(field, settings.WindowSizeMin, settings.WindowSizeMax, settings.WindowSizeHardMax, settings.FixedWindowSize)
		}
		// the limited window's exits join every selected window's field
		// (server FP2-PROTOCOL.md §7.5), at the configured fraction
		if _, limited := parent.windows[WindowTypeLimited]; limited {
			field += limitedWindowSize(limitedSizing{
				enabled:    true,
				fraction:   parent.settings.LimitedWindowSizeFraction,
				sizeMax:    parent.settings.LimitedWindowSizeMax,
				targetSize: field,
				hardMax:    field,
			}).WindowSizeMax
		}
		capacity = max(capacity, field)
	}
	return capacity
}

func newSynRetryReadiness(parent *RemoteUserNatMultiClient, update *multiClientChannelUpdate, source *SendSequence, serial uint64, sequence uint32, capacity int, noBudget ...bool) *tcpSynRetryReadiness {
	if parent == nil || parent.flowReaperDone == nil {
		return nil
	}
	slotBytes := int(unsafe.Sizeof(tcpSynRetryReadySlot{}))
	if capacity > int(^uint(0)>>1)/slotBytes {
		return nil
	}
	bytes := addReceiveQueueByteCount(retainedMessageCapacity(ByteCount(unsafe.Sizeof(tcpSynRetryReadiness{}))), retainedMessageCapacity(ByteCount(capacity*slotBytes)))
	var credit *transferRetainedControlCredit
	var ok bool
	if len(noBudget) != 0 && noBudget[0] {
		// a pure control's readiness is the flow's, charged to the flows'
		// ledger (ip_remote_multi_client_flow_memory.go)
		credit, ok = parent.reserveFlowControlMemory(source, bytes)
	} else {
		credit, ok = source.reserveRetainedControlMemory(bytes)
	}
	if !ok {
		return nil
	}
	ready := &tcpSynRetryReadiness{parent: parent, update: update, credit: credit, serial: serial, sequence: sequence, slots: make([]tcpSynRetryReadySlot, capacity)}
	ready.references.Store(1)
	return ready
}

func (ready *tcpSynRetryReadiness) release() {
	if ready == nil {
		return
	}
	references := ready.references.Add(-1)
	if references < 0 {
		panic("readiness owner lost its reference")
	}
	if references != 0 {
		return
	}
	if ready.indexed.Load() || ready.count != 0 {
		panic("readiness owner still indexed")
	}
	for index := range ready.slots {
		slot := &ready.slots[index]
		if slot.source != nil || slot.gate != nil || slot.waiter.owner.Load() != nil {
			panic("readiness owner still watches source")
		}
	}
	credit := ready.credit
	ready.credit, ready.parent, ready.update, ready.slots = nil, nil, nil, nil
	ready.previous, ready.next = nil, nil
	credit.Release()
}

// Selection publishes the actual attempt field without changing its race.
func (group *parsedPacketGroup) noteSynRetryReadinessWidth(width int) {
	if !group.isSynRetry() {
		if request := group.synRetry; request != nil && request.openingSerial != 0 {
			request.update.stateLock.Lock()
			request.openingWidth = max(request.openingWidth, width)
			request.update.stateLock.Unlock()
		}
		return
	}
	update := group.synRetry.update
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if owner := update.synRetry; owner != nil && group.validSynRetryWithLock(update) {
		owner.readinessWidth = max(owner.readinessWidth, width)
	}
}

// The exact source is known before its reliable admission. A wider legitimate
// field may acquire a full replacement metadata lease, without retaining the
// original funding source graph or silently remembering only its first gates.
func (group *parsedPacketGroup) prepareSynRetryReadinessCapacity(source *SendSequence) {
	if !group.isSynRetry() || source == nil {
		return
	}
	update := group.synRetry.update
	var replaced *tcpSynRetryReadiness
	update.stateLock.Lock()
	owner := update.synRetry
	if owner == nil || !group.validSynRetryWithLock(update) || owner.readinessOverflow {
		update.stateLock.Unlock()
		return
	}
	old := owner.readiness
	width := max(1, owner.readinessWidth)
	if old != nil && len(old.slots) >= width {
		update.stateLock.Unlock()
		return
	}
	parent := update.sequenceParent
	fresh := newSynRetryReadiness(parent, update, source, owner.serial, owner.sequence, width, owner.credit != nil && owner.credit.noBudget)
	if fresh == nil || old != nil && old.indexed.Load() {
		owner.readinessOverflow = true
		if parent != nil {
			parent.synRetryReadinessRefusals.Add(1)
		}
		update.stateLock.Unlock()
		if fresh != nil {
			fresh.release()
		}
		return
	}
	fresh.attemptEpoch, fresh.attemptSourceOrder = owner.readinessEpoch, owner.readinessSourceOrder
	if old != nil {
		for index := 0; index < old.count; index++ {
			from, to := &old.slots[index], &fresh.slots[index]
			to.source, to.gate, to.raceOrder, to.sourceOrder = from.source, from.gate, from.raceOrder, from.sourceOrder
		}
		fresh.count = old.count
		old.clearSlotsWithLock()
		old.closed.Store(true)
		replaced = old
	}
	owner.readiness = fresh
	update.stateLock.Unlock()
	if replaced != nil {
		replaced.release()
	}
}

// Synchronous false admission still owns the descriptor. Only a retained retry
// at this exact capacity boundary may record one source identity.
func (group *parsedPacketGroup) noteSynRetryCapacityRefusal(source *SendSequence, gate *resendCapacityGate) {
	if !group.isSynRetry() || source == nil || gate == nil {
		return
	}
	update := group.synRetry.update
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	owner := update.synRetry
	if owner == nil || !group.validSynRetryWithLock(update) || owner.readiness == nil || owner.readinessOverflow {
		return
	}
	ready := owner.readiness
	if ready.closed.Load() || ready.indexed.Load() || ready.attemptEpoch != update.sequenceAdmissionEpoch {
		return
	}
	for index := 0; index < ready.count; index++ {
		if ready.slots[index].source == source && ready.slots[index].gate == gate {
			return
		}
	}
	if ready.count == len(ready.slots) {
		owner.readinessOverflow = true
		ready.parent.synRetryReadinessRefusals.Add(1)
		return
	}
	slot := &ready.slots[ready.count]
	slot.source, slot.gate = source, gate
	slot.sourceOrder = ready.attemptSourceOrder
	if flags := group.completionFlags.Load(); flags&groupCompletionCandidate != 0 {
		slot.raceOrder = flags >> 16
		slot.sourceOrder = slot.raceOrder
	}
	ready.count++
}

// Parent and flow locks are held. Leaf gate methods only publish a nonblocking
// wake, never call back, so token publication and index insertion are atomic
// to the reaper even when watch grants immediately.
func (self *RemoteUserNatMultiClient) armSynRetryReadiness(owner *tcpSynRetry) {
	ready := owner.readiness
	if ready == nil {
		return
	}
	if hook := self.beforeSynRetryReadinessArmForTest; hook != nil {
		hook(owner.update)
	}
	defer owner.update.releaseSynRetryMemory()
	self.stateLock.Lock()
	update := owner.update
	update.stateLock.Lock()
	defer self.stateLock.Unlock()
	defer update.stateLock.Unlock()
	if self.ctx.Err() != nil || ready.closed.Load() || self.affinityUpdateWithLock(update.ipPath) != update || self.affinityTransitions[update] != nil || !owner.validWithLock(update) || owner.queued || owner.readinessOverflow || !owner.synRetrySelectionCurrentWithLock(update) || ready.attemptEpoch != update.sequenceAdmissionEpoch {
		ready.clearSlotsWithLock()
		update.retireUnwatchedSynOpeningWithLock(owner, ready)
		return
	}
	order := uint64(0)
	if race := update.race; race != nil {
		order = race.collapseOrder
		if !unansweredSynRetryRaceWithLock(update, order) {
			ready.clearSlotsWithLock()
			return
		}
	}
	ready.epoch, ready.raceOrder, ready.sourceOrder = update.sequenceAdmissionEpoch, order, update.sequenceSourceOrder
	watched := false
	for index := 0; index < ready.count; index++ {
		slot := &ready.slots[index]
		valid := slot.source != nil && slot.source.ctx.Err() == nil && slot.gate != nil && !slot.gate.closed.Load()
		if order == 0 {
			valid = valid && slot.sourceOrder == ready.sourceOrder
		} else {
			valid = valid && slot.raceOrder == order
		}
		if valid {
			slot.installation = slot.gate.watch(&slot.waiter, self.flowReaperWake)
			if slot.installation != 0 && slot.gate == &slot.source.resendCapacityUnavailable {
				slot.source.notifyRetainedAdmissionDemand()
			}
			watched = watched || slot.installation != 0
		}
		if slot.installation == 0 {
			slot.source, slot.gate = nil, nil
		}
	}
	if watched {
		ready.references.Add(1)
		self.appendSynRetryReadinessWithLock(ready)
	} else {
		update.retireUnwatchedSynOpeningWithLock(owner, ready)
	}
}

// Withdraws one source's watch without resetting the embedded installation epoch.
func (self *tcpSynRetryReadySlot) clearWithLock() {
	if self.gate != nil && self.installation != 0 {
		self.gate.abandonWatch(&self.waiter, self.installation)
		if self.gate == &self.source.resendCapacityUnavailable {
			self.source.notifyRetainedAdmissionDemand()
		}
	}
	self.source, self.gate, self.installation = nil, nil, 0
	self.raceOrder, self.sourceOrder = 0, 0
}

// Detaches remaining source affiliations before owner retirement or dispatch.
func (ready *tcpSynRetryReadiness) clearSlotsWithLock() {
	for index := range ready.count {
		ready.slots[index].clearWithLock()
	}
	ready.count = 0
}

// Consumes a live source's turn, keeping other watches in their original queues.
func (self *tcpSynRetryReadiness) takeGrantedSourceWithLock() (*SendSequence, bool) {
	waiting := false
	for index := range self.count {
		slot := &self.slots[index]
		if slot.gate == nil || slot.installation == 0 {
			continue
		}
		if slot.source.ctx.Err() != nil || slot.gate.closed.Load() || slot.waiter.owner.Load() != slot.gate {
			slot.clearWithLock()
			continue
		}
		if slot.gate.watchGranted(&slot.waiter, slot.installation) && slot.gate.passWatch(&slot.waiter, slot.installation) {
			source := slot.source
			slot.clearWithLock()
			if source.ctx.Err() == nil {
				return source, false
			}
			continue
		}
		waiting = true
	}
	return nil, waiting
}

func (self *RemoteUserNatMultiClient) appendSynRetryReadinessWithLock(ready *tcpSynRetryReadiness) {
	if ready.indexed.Load() {
		panic("readiness index already owns registration")
	}
	ready.previous, ready.next = self.synRetryReadyTail, nil
	ready.indexed.Store(true)
	if self.synRetryReadyTail == nil {
		self.synRetryReadyHead = ready
	} else {
		self.synRetryReadyTail.next = ready
	}
	self.synRetryReadyTail = ready
	self.synRetryReadyCount++
}

// The index reference transfers to the caller, or back into the same index.
func (self *RemoteUserNatMultiClient) removeSynRetryReadinessWithLock(ready *tcpSynRetryReadiness) bool {
	if !ready.indexed.Load() {
		return false
	}
	if ready.previous == nil {
		self.synRetryReadyHead = ready.next
	} else {
		ready.previous.next = ready.next
	}
	if ready.next == nil {
		self.synRetryReadyTail = ready.previous
	} else {
		ready.next.previous = ready.previous
	}
	ready.previous, ready.next = nil, nil
	ready.indexed.Store(false)
	self.synRetryReadyCount--
	return true
}

// Cancellation and a new legitimate attempt detach only this metadata. Credit
// releases and source wakeups happen after the parent/flow locks are released.
func (ready *tcpSynRetryReadiness) detach() {
	parent, update := ready.parent, ready.update
	parent.stateLock.Lock()
	update.stateLock.Lock()
	removed := parent.removeSynRetryReadinessWithLock(ready)
	ready.clearSlotsWithLock()
	update.stateLock.Unlock()
	parent.stateLock.Unlock()
	if removed {
		ready.release()
	}
}

// Identity and lifecycle fences remain separate from a temporary race-slot
// shortage, so only the current registration may return its retry request.
func (self *RemoteUserNatMultiClient) synRetryReadinessCurrentWithLock(ready *tcpSynRetryReadiness) (*tcpSynRetry, bool) {
	update := ready.update
	owner := update.synRetry
	valid := self.ctx.Err() == nil && !ready.closed.Load() && self.affinityUpdateWithLock(update.ipPath) == update && self.affinityTransitions[update] == nil && owner != nil && owner.readiness == ready && owner.serial == ready.serial && owner.sequence == ready.sequence && owner.validWithLock(update) && !owner.queued && owner.synRetrySelectionCurrentWithLock(update) && update.sequenceAdmissionEpoch == ready.epoch
	if ready.raceOrder == 0 {
		valid = valid && update.sequenceSourceOrder == ready.sourceOrder
	}
	return owner, valid
}

// A finite rotation inspects each indexed registration at most once per pass.
// Unchanged capacity requeues its identity without issuing another wake.
func (self *RemoteUserNatMultiClient) drainSynRetryReadiness() {
	self.stateLock.Lock()
	count := self.synRetryReadyCount
	self.stateLock.Unlock()
	for index := 0; index < count; index++ {
		self.stateLock.Lock()
		ready := self.synRetryReadyHead
		if ready != nil {
			self.removeSynRetryReadinessWithLock(ready)
		}
		self.stateLock.Unlock()
		if ready == nil {
			return
		}
		self.processSynRetryReadiness(ready)
	}
}

func (self *RemoteUserNatMultiClient) processSynRetryReadiness(ready *tcpSynRetryReadiness) {
	update := ready.update
	defer update.releaseSynRetryMemory()
	keep := false
	defer func() {
		if !keep {
			ready.release()
		}
	}()
	self.stateLock.Lock()
	update.stateLock.Lock()
	owner, current := self.synRetryReadinessCurrentWithLock(ready)
	valid := current && self.synRetryDispatchEligibleWithLock(update, ready.raceOrder)
	if current && !valid {
		owner.preserveRaceRequestWithLock(ready.raceOrder)
	}
	var grantedSource *SendSequence
	waiting := false
	if valid {
		grantedSource, waiting = ready.takeGrantedSourceWithLock()
	}
	if grantedSource == nil {
		if valid && waiting {
			self.appendSynRetryReadinessWithLock(ready)
			keep = true
		} else {
			ready.clearSlotsWithLock()
			update.retireUnwatchedSynOpeningWithLock(owner, ready)
		}
	}
	update.stateLock.Unlock()
	self.stateLock.Unlock()
	if grantedSource == nil {
		return
	}
	if hook := self.beforeSynRetryReadinessForTest; hook != nil {
		hook(update)
	}
	self.stateLock.Lock()
	update.stateLock.Lock()
	owner, current = self.synRetryReadinessCurrentWithLock(ready)
	valid = current && self.synRetryDispatchEligibleWithLock(update, ready.raceOrder)
	if current && !valid {
		owner.preserveRaceRequestWithLock(ready.raceOrder)
	}
	if valid && grantedSource.ctx.Err() != nil {
		grantedSource, waiting = ready.takeGrantedSourceWithLock()
	}
	switch {
	case valid && grantedSource != nil:
		ready.clearSlotsWithLock()
		self.queueSynRetryWithLock(owner, ready.raceOrder)
	case valid && waiting:
		// The passed source retired while unlocked. Preserve the other FIFO
		// places and this index reference. A single wake covers an edge
		// concurrent with returning the popped owner to the index.
		self.appendSynRetryReadinessWithLock(ready)
		keep = true
		self.notifyFlowReaper()
	default:
		ready.clearSlotsWithLock()
		update.retireUnwatchedSynOpeningWithLock(owner, ready)
	}
	update.stateLock.Unlock()
	self.stateLock.Unlock()
}

func (self *RemoteUserNatMultiClient) discardSynRetryReadiness() {
	for {
		self.stateLock.Lock()
		ready := self.synRetryReadyHead
		if ready != nil {
			self.removeSynRetryReadinessWithLock(ready)
		}
		self.stateLock.Unlock()
		if ready == nil {
			return
		}
		ready.update.stateLock.Lock()
		ready.clearSlotsWithLock()
		ready.update.stateLock.Unlock()
		ready.release()
	}
}

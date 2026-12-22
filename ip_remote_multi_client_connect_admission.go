// Connect-health evidence follows the SYN offer through admission and local
// expiry. An unaccepted or provably unwritten input is not provider silence.
package connect

import (
	"errors"
	"slices"
	"sync/atomic"
	"time"
)

// One offer owns only scalars, never packet bytes or a flow generation. The
// channel links admitted, unresolved offers until terminal completion. Except
// for the source's atomic materialization bit, fields use channel stateLock.
type connectSynOffer struct {
	started time.Time
	epoch   uint64
	// The channel's connectSynDeliveryCount when the offer started: an offer
	// made before the exit's last delivery is no part of its silence now.
	deliveryCount uint64
	// The connect's destination (connectSynDestinationKey), counted among the
	// attempt's distinct destinations once the offer is evidence. 0 for none.
	destination uint64
	previous    *connectSynOffer
	next        *connectSynOffer
	linked      bool
	finished    bool
	// Source range disposition precedes its chunk's terminal callback. A
	// successful SYN prefix must survive a different chunk's local expiry.
	materialized  atomic.Bool
	orderedAnswer atomic.Bool
	// The native race opening recorded for this offer at its original
	// ordinal (noteConnectedRaceOpeningWithLock), nil for none. The provider's
	// queued-opening ownership can arrive after the race that held it is gone.
	raceOpening atomic.Pointer[nativeRaceOpening]
	// Immutable when the group starts. The remaining scalars belong to its
	// exact flow's stateLock, separate from the channel's admission lock.
	orderedReturnEligible bool
	returnSource          Id
	returnReceiveToken    *byte
	returnEpoch           uint64
	returnNext            uint32
}

// Mixed exact local proof types remain local; any ambiguous leaf preserves
// debt. A materialized SYN is checked separately because joins omit nil chunks.
func packetGroupTransferUnwritten(err error) bool {
	if err == errSendPackExpiredUnwritten {
		return true
	}
	if _, ok := err.(*sendGroupCapacityError); ok {
		return true
	}
	// A superseded native opening, or a withdrawn loser reset, has no wire
	// ordinal when its source certifies the original Pack was still unwritten.
	if unwritten, ok := err.(*sendPackUnwrittenError); ok &&
		(errors.Is(unwritten.cause, errNativeSynOpeningSuperseded) || errors.Is(unwritten.cause, errLoserResetOver)) {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !packetGroupTransferUnwritten(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return packetGroupTransferUnwritten(wrapped.Unwrap())
	}
	return false
}

// Created in the existing send-accounting lock, only for SYN-bearing input.
// An offer captures the receive epoch, not an admitted operation's clock.
func (self *multiClientChannel) newConnectSynOfferWithLock(destination uint64) *connectSynOffer {
	return &connectSynOffer{epoch: self.connectSynEpoch, destination: destination}
}

// One scalar for a connect's destination address and port, 0 for none: the
// no-receive-syn verdict counts the distinct destinations of a connect
// attempt (connectSynDestinationCount) without keeping an address. A
// collision only counts two destinations as one, which holds a verdict, never
// fires one. FNV-1a over the address bytes and the port, with no allocation.
func connectSynDestinationKey(path *IpPath) uint64 {
	if path == nil || len(path.DestinationIp) == 0 {
		return 0
	}
	key := uint64(14695981039346656037)
	destinationIp := path.DestinationIp
	if ip4 := destinationIp.To4(); ip4 != nil {
		destinationIp = ip4
	}
	for _, b := range destinationIp {
		key ^= uint64(b)
		key *= 1099511628211
	}
	key ^= uint64(uint16(path.DestinationPort))
	key *= 1099511628211
	return max(key, 1)
}

// Starts the offer's clock once, at its first proof of accepted custody. Must
// be called with stateLock.
func (self *multiClientChannel) startConnectSynOfferWithLock(offer *connectSynOffer) {
	if offer.started.IsZero() {
		offer.started = self.packetTransferNow()
		offer.deliveryCount = self.connectSynDeliveryCount
	}
}

// Whether the exit has delivered nothing in order since the offer started.
// Must be called with stateLock.
func (self *multiClientChannel) connectSynOfferSilentWithLock(offer *connectSynOffer) bool {
	return offer.deliveryCount == self.connectSynDeliveryCount
}

// Adds the offer to the exit's silence, what the no-receive-syn verdict reads:
// its destination counts among the distinct ones from the offer's start, and
// that start may be the earliest. Must be called with stateLock, when the
// offer becomes evidence.
func (self *multiClientChannel) noteSilentConnectWithLock(offer *connectSynOffer) {
	if !self.connectSynOfferSilentWithLock(offer) {
		return
	}
	addConnectSynDestination(&self.connectSynDestinations, &self.connectSynDestinationCount, offer.destination, offer.started)
	self.recordSilentConnectTimeWithLock(offer.started)
}

// Must be called with stateLock.
func (self *multiClientChannel) recordSilentConnectTimeWithLock(started time.Time) {
	if self.silentConnectTime.IsZero() {
		self.wakeBlackholeWithLock()
	}
	if self.silentConnectTime.IsZero() || started.Before(self.silentConnectTime) {
		self.silentConnectTime = started
	}
}

// Ends the exit's silence: it delivered in order. The connects it has not
// answered keep their own clocks, but only one offered from now on can be
// evidence that the exit is silent. The receive path calls it per packet; with
// no silence to end it is one comparison. Must be called with stateLock.
func (self *multiClientChannel) endConnectSilenceWithLock() {
	if self.silentConnectTime.IsZero() {
		return
	}
	self.connectSynDeliveryCount++
	self.clearConnectSilenceWithLock()
}

// A destination the exit's silence covers, since the earliest of its connects.
type connectSynDestination struct {
	key     uint64
	started time.Time
}

// Counts the destination from started, or from the earlier start it already
// has. The destinations stay in start order, and past the most any bar or
// counter reads the oldest stay: evidence can arrive out of start order.
func addConnectSynDestination(destinations *[verdictRemovalDestinationBucketCount]connectSynDestination, count *int, key uint64, started time.Time) {
	if key == 0 {
		return
	}
	index := slices.IndexFunc(destinations[:*count], func(counted connectSynDestination) bool {
		return counted.key == key
	})
	if index < 0 {
		index = *count
		if index == len(destinations) {
			index -= 1
			if !started.Before(destinations[index].started) {
				return
			}
		} else {
			*count += 1
		}
	} else if !started.Before(destinations[index].started) {
		return
	}
	for ; 0 < index && started.Before(destinations[index-1].started); index -= 1 {
		destinations[index] = destinations[index-1]
	}
	destinations[index] = connectSynDestination{key: key, started: started}
}

// When the earliest unanswered connect to each counted destination started,
// oldest first. Must be called with stateLock.
func (self *multiClientChannel) connectSynDestinationTimesWithLock() (times [verdictRemovalDestinationBucketCount]time.Time) {
	for index, destination := range self.connectSynDestinations[:self.connectSynDestinationCount] {
		times[index] = destination.started
	}
	return
}

// Whether the silence still reaches as many destinations, each for as long, as
// when stats was sampled. Must be called with stateLock.
func (self *multiClientChannel) silentDestinationsHoldWithLock(stats *clientWindowStats) bool {
	if self.connectSynDestinationCount < stats.connectSynDestinationCount {
		return false
	}
	for index, destination := range self.connectSynDestinations[:stats.connectSynDestinationCount] {
		if destination.started.After(stats.connectSynDestinationTimes[index]) {
			return false
		}
	}
	return true
}

// Rebuilds the exit's silence, its clock and distinct destinations, from the
// evidence that is still unanswered: the opaque completed clock, which keeps
// every destination folded into it, and each tracked offer without an ordered
// answer. A connect the exit answered individually, or one proven unwritten,
// is not silence through the exit, so its destination no longer holds the bar
// for the others. Bounded by the tracked offers; runs only when evidence is
// answered or retracted, never per packet. Must be called with stateLock.
func (self *multiClientChannel) rebuildConnectSilenceWithLock() {
	self.silentConnectTime = self.connectSynOpaqueSilentTime
	self.connectSynDestinations = self.connectSynOpaqueDestinations
	self.connectSynDestinationCount = self.connectSynOpaqueDestinationCount
	for _, offer := range self.connectSynCompleted {
		if offer != nil && !offer.orderedAnswer.Load() {
			self.noteSilentConnectWithLock(offer)
		}
	}
	for offer := self.connectSynPending; offer != nil; offer = offer.next {
		if !offer.orderedAnswer.Load() {
			self.noteSilentConnectWithLock(offer)
		}
	}
}

// The native opening of an unanswered materialized offer this channel still
// holds as evidence, by the opening's source sequence and original ordinal.
// Bounded by the tracked offers, and read only for the provider's ownership
// frame. Must be called with stateLock.
func (self *multiClientChannel) trackedRaceOpeningWithLock(source <-chan struct{}, ordinal uint64) *nativeRaceOpening {
	match := func(offer *connectSynOffer) *nativeRaceOpening {
		if offer == nil || offer.orderedAnswer.Load() || !offer.materialized.Load() {
			return nil
		}
		if opening := offer.raceOpening.Load(); opening != nil && opening.source == source && opening.ordinal == ordinal {
			return opening
		}
		return nil
	}
	for _, offer := range self.connectSynCompleted {
		if opening := match(offer); opening != nil {
			return opening
		}
	}
	for offer := self.connectSynPending; offer != nil; offer = offer.next {
		if opening := match(offer); opening != nil {
			return opening
		}
	}
	return nil
}

// Forgets the exit's silence. Must be called with stateLock.
func (self *multiClientChannel) clearConnectSilenceWithLock() {
	self.silentConnectTime = time.Time{}
	self.connectSynOpaqueSilentTime = time.Time{}
	self.connectSynDestinations = [len(self.connectSynDestinations)]connectSynDestination{}
	self.connectSynDestinationCount = 0
	self.connectSynOpaqueDestinations = [len(self.connectSynOpaqueDestinations)]connectSynDestination{}
	self.connectSynOpaqueDestinationCount = 0
}

// A successful return admits unresolved evidence. A callback can already have
// completed it or a received SYN can already have acquitted the entire epoch.
func (self *multiClientChannel) resolveConnectSynAdmission(offer *connectSynOffer, admitted bool) {
	if offer == nil {
		return
	}
	if !admitted {
		self.finishConnectSynOffer(offer, false)
		return
	}
	self.observeConnectSynAdmission(offer)
}

// Source handoff or a successful public result proves accepted custody. The
// first observation owns the full clock; a delayed second observer cannot
// restart it, and time spent waiting for local admission is not provider debt.
func (self *multiClientChannel) observeConnectSynAdmission(offer *connectSynOffer) {
	if offer == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if offer.finished || offer.linked || offer.orderedAnswer.Load() || offer.epoch != self.connectSynEpoch {
		return
	}
	self.startConnectSynOfferWithLock(offer)
	// Earlier opaque completed evidence cannot be retired individually. This
	// offer cannot move its clock, so only its existing callback needs the token.
	// Opaque evidence from before the exit's last delivery is no silence, so
	// it stands in for no offer made since.
	if !self.connectSynOpaqueSilentTime.IsZero() && !offer.started.Before(self.connectSynOpaqueSilentTime) {
		return
	}
	offer.next = self.connectSynPending
	if offer.next != nil {
		offer.next.previous = offer
	}
	self.connectSynPending = offer
	offer.linked = true
	self.recordConnectSynTimeWithLock(offer.started)
	self.noteSilentConnectWithLock(offer)
}

// Definite local refusal/expiry removes only this offer. Success, materialized
// SYNs and ambiguous admitted failures retain evidence; the unchanged caller
// still applies the provider-error policy. Completion can precede Send's return.
func (self *multiClientChannel) finishConnectSynOffer(offer *connectSynOffer, retain bool) {
	if offer == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if offer.finished {
		return
	}
	offer.finished = true
	if offer.epoch != self.connectSynEpoch {
		return
	}
	if retain {
		// A terminal callback can prove admission before its public result.
		self.startConnectSynOfferWithLock(offer)
	}
	wasEarliest := self.packetStats.firstUnansweredSendSynTime.Equal(offer.started)
	// a linked offer counted its destination at admission
	wasLinked := offer.linked
	if offer.linked {
		if offer.previous == nil {
			self.connectSynPending = offer.next
		} else {
			offer.previous.next = offer.next
		}
		if offer.next != nil {
			offer.next.previous = offer.previous
		}
		offer.previous, offer.next, offer.linked = nil, nil, false
	}
	if retain && !offer.orderedAnswer.Load() {
		self.noteSilentConnectWithLock(offer)
		if offer.orderedReturnEligible {
			if index := self.takeConnectSynSlotWithLock(); 0 <= index {
				self.connectSynCompleted[index] = offer
				self.recordConnectSynTimeWithLock(offer.started)
				return
			}
		}
		if self.connectSynOfferSilentWithLock(offer) {
			addConnectSynDestination(&self.connectSynOpaqueDestinations, &self.connectSynOpaqueDestinationCount, offer.destination, offer.started)
			self.confirmSilentConnectWithLock(offer.started)
		}
		self.confirmConnectSynWithLock(offer.started)
	} else if wasEarliest {
		self.recomputeConnectSynWithLock()
	} else if wasLinked {
		// retracted or already answered: its destination is not silence
		self.rebuildConnectSilenceWithLock()
	}
}

// A slot for a completed offer, -1 for none: one that is free or answered, else
// the oldest one offered before the exit last delivered. That offer is no
// silence, so all it holds is the lifetime connect clock, which keeps its start:
// an offer of the silence must not lose its own answer to it. Must be called
// with stateLock.
func (self *multiClientChannel) takeConnectSynSlotWithLock() int {
	slot := -1
	for index, completed := range self.connectSynCompleted {
		if completed == nil || completed.orderedAnswer.Load() {
			return index
		}
		if !self.connectSynOfferSilentWithLock(completed) &&
			(slot < 0 || completed.started.Before(self.connectSynCompleted[slot].started)) {
			slot = index
		}
	}
	if 0 <= slot {
		self.confirmConnectSynWithLock(self.connectSynCompleted[slot].started)
	}
	return slot
}

// Completed opens without an individually tracked return retain their
// earliest clock until a received ordered SYN clears the episode. This also
// preserves stock evidence when the bounded exact-receipt slots are full.
func (self *multiClientChannel) confirmConnectSynWithLock(started time.Time) {
	if self.connectSynConfirmedTime.IsZero() || started.Before(self.connectSynConfirmedTime) {
		self.connectSynConfirmedTime = started
	}
	self.recordConnectSynTimeWithLock(started)
}

// The same opaque clock for the offers of the exit's silence. Must be called
// with stateLock.
func (self *multiClientChannel) confirmSilentConnectWithLock(started time.Time) {
	if self.connectSynOpaqueSilentTime.IsZero() || started.Before(self.connectSynOpaqueSilentTime) {
		self.connectSynOpaqueSilentTime = started
	}
	self.recordSilentConnectTimeWithLock(started)
}

// Publishes the earliest evidence without changing a survivor's deadline.
func (self *multiClientChannel) recordConnectSynTimeWithLock(started time.Time) {
	if self.packetStats.firstUnansweredSendSynTime.IsZero() || started.Before(self.packetStats.firstUnansweredSendSynTime) {
		self.packetStats.firstUnansweredSendSynTime = started
	}
}

// A received SYN acquits all earlier offers, including publishers that are
// still inside Send. Their late callbacks cannot reopen this cleared episode.
func (self *multiClientChannel) clearConnectSynWithLock() {
	self.connectSynEpoch++
	for offer := self.connectSynPending; offer != nil; {
		next := offer.next
		offer.previous, offer.next, offer.linked = nil, nil, false
		offer = next
	}
	self.connectSynPending = nil
	self.connectSynConfirmedTime = time.Time{}
	clear(self.connectSynCompleted[:])
	self.packetStats.firstUnansweredSendSynTime = time.Time{}
	self.clearConnectSilenceWithLock()
}

// Applies any exact answers published by flow or send-sequence owners before
// reading or acting on this channel's connect evidence.
func (self *multiClientChannel) refreshConnectSynAnswersWithLock() {
	if self.connectSynAnswersPending.Load() && self.connectSynAnswersPending.Swap(false) {
		self.recomputeConnectSynWithLock()
	}
}

// Recompute only when exact evidence was retracted or acquired an ordered
// answer. A different pending, completed or conservatively aggregated offer
// keeps its own original time.
func (self *multiClientChannel) recomputeConnectSynWithLock() {
	first := self.connectSynConfirmedTime
	for index, offer := range self.connectSynCompleted {
		if offer == nil {
			continue
		}
		if offer.orderedAnswer.Load() {
			self.connectSynCompleted[index] = nil
			continue
		}
		if first.IsZero() || offer.started.Before(first) {
			first = offer.started
		}
	}
	for offer := self.connectSynPending; offer != nil; offer = offer.next {
		if !offer.orderedAnswer.Load() && (first.IsZero() || offer.started.Before(first)) {
			first = offer.started
		}
	}
	self.packetStats.firstUnansweredSendSynTime = first
	if first.IsZero() {
		// no unanswered evidence is left: the attempt is over
		self.clearConnectSilenceWithLock()
	} else {
		self.rebuildConnectSilenceWithLock()
	}
}

// A loan of the already-owned SYN token to its exact flow selection. The
// corresponding channel stores only the offer, never the flow or selection.
type tcpConnectSynReturn struct {
	offer     *connectSynOffer
	selection *multiClientAffinitySelection
}

func (self *multiClientChannel) isConnectSynReturnSource(source TransferPath) bool {
	return source.SourceId != (Id{}) && self != nil && self.args != nil && self.args.Destination.Len() != 0 &&
		source.SourceId == self.args.Destination.Tail()
}

// A SYN-ACK ahead of a Transfer gap may establish the application handshake,
// while its connect-health debt remains. Retire only this original opening
// once its own ordered payload proves both TCP directions through that edge.
func (update *multiClientChannelUpdate) observeConnectSynReturnWithLock(client *multiClientChannel, control tcpControlObservation, firstInbound bool) {
	proof := &update.connectSynReturn
	offer := proof.offer
	if offer.returnEpoch != update.sequenceAdmissionEpoch || offer.returnSource != update.sequenceSourceId ||
		proof.selection != update.client.loadSelection() || update.sourceReset.Load() || update.IsDone() {
		*proof = tcpConnectSynReturn{}
		return
	}
	if !control.selectedSource || !control.valid {
		return
	}
	if control.rst {
		*proof = tcpConnectSynReturn{}
		return
	}
	if !control.ack || control.fin || control.reliableReceiveToken == nil {
		return
	}
	wantAck := update.synGenerationNumber + 1
	if control.syn {
		if control.ackSequenceNumber != wantAck || control.payloadByteCount != 0 {
			return
		}
		if control.aheadOfGap && firstInbound {
			offer.returnReceiveToken = control.reliableReceiveToken
			offer.returnNext = control.sequenceNumber + 1
		} else if !control.aheadOfGap {
			*proof = tcpConnectSynReturn{}
		}
		return
	}
	if control.aheadOfGap || offer.returnReceiveToken != control.reliableReceiveToken ||
		control.payloadByteCount == 0 ||
		control.sequenceNumber != offer.returnNext ||
		(control.ackSequenceNumber != wantAck &&
			(!update.sequenceCovered || !tcpSequenceAtOrAfter(control.ackSequenceNumber, wantAck) ||
				!tcpSequenceAtOrAfter(wantAck, update.sequenceCoveredFrom) ||
				!tcpSequenceAtOrAfter(update.sequenceCoveredTo, control.ackSequenceNumber))) {
		return
	}
	offer.orderedAnswer.Store(true)
	// Do not take the channel lock under the flow lock. The same channel
	// observes this proof under its stateLock before judging a new verdict.
	client.connectSynAnswersPending.Store(true)
	*proof = tcpConnectSynReturn{}
}

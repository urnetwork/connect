package connect

import (
	"errors"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/protocol"
)

var errReliableIngressNoFlow = errors.New("reliable TCP ingress has no live downstream flow")

// A packet whose flow holds uploads, when its nat's ledger has no return chunk
// free beside its credit (natFlowUploads).
var errNatUploadReturnChunk = errors.New("nat flow holds uploads and its ledger has no return chunk free")

// Lazy broadcast generation: no allocation or contended exchange on an
// ordinary dequeue when no reliable owner is waiting for capacity.
type receiveCapacitySignal struct {
	next atomic.Pointer[transferMemoryBudgetNotify]
}

func (s *receiveCapacitySignal) subscribe() <-chan struct{} {
	for {
		if current := s.next.Load(); current != nil {
			return current.channel
		}
		candidate := &transferMemoryBudgetNotify{channel: make(chan struct{})}
		if s.next.CompareAndSwap(nil, candidate) {
			return candidate.channel
		}
	}
}

func (s *receiveCapacitySignal) notify() {
	if s != nil && s.next.Load() != nil {
		if current := s.next.Swap(nil); current != nil {
			close(current.channel)
		}
	}
}

// Reliable TCP takes the same security/parser path under bounded callback
// workspace, but each frame must either secure an owner or fail its receipt.
// A denied security policy is an intentional consume/reset, not congestion.
//
// Decode workspace is transient and shared by every source: the data budget,
// then one prepaid fallback slot per kind, one after the other
// (awaitIngressSlot). A frame that only the data budget can hold, which has no
// room now, does not fail: its receipt would cancel this source's whole
// sequence. It is deferred on its receipt instead, and this sequence's worker
// retries it on the budget's capacity edge. Later data of the sequence queues
// behind deferred data, so each flow reaches the NAT in arrival order. A small
// control never queues behind it: as at final admission it may pass pending
// data, which it can release. A frame of a source that finds every place taken
// (acquireSourceLifecycleOrFull) is deferred the same way.
func (self *RemoteUserNatProvider) receiveReliableFrames(source TransferPath, frames []*protocol.Frame, peer Peer) {
	for _, frame := range frames {
		if !receiveDeliveryHasTcp([]*protocol.Frame{frame}) {
			ordinary := peer
			ordinary.delivery = nil
			self.ClientReceive(source, []*protocol.Frame{frame}, ordinary)
			continue
		}
		receipt := peer.deliveryReceipt()
		claim := receipt.hold()
		if claim == nil {
			return
		}
		control := reliableFrameControl(frame)
		if control || !receipt.queue.decodeDeferred() {
			if result := self.receiveReliableFrame(source, frame, peer); result != receiveDeliveryWaiting {
				claim.complete(result == receiveDeliverySecured)
				continue
			}
		}
		// The deferred operation holds its own claim on the receipt.
		claim.complete(self.deferReliableFrame(source, frame, peer, control))
	}
}

func reliableFrameControl(frame *protocol.Frame) bool {
	packet, err := ipPacketToProviderBytes(frame)
	return err == nil && smallNatControlPacket(packet)
}

// Decodes one frame under transient workspace. Waiting means no workspace, or
// no place for its source, can be had now but can later; the frame is
// untouched. A provider without prepaid workspace has no edge to wait on, and
// rejects a source without a place.
func (self *RemoteUserNatProvider) receiveReliableFrame(source TransferPath, frame *protocol.Frame, peer Peer) receiveDeliveryAttempt {
	if natProtocolOnlyFrames([]*protocol.Frame{frame}) {
		if self.memoryOperations != nil && !self.memoryOperations.start() {
			return receiveDeliveryRejected
		}
		if self.memoryOperations != nil {
			defer self.memoryOperations.finish()
		}
		return self.receiveReliableAdmitted(source, frame, peer)
	}
	bytes := providerFrameOperationBytes([]*protocol.Frame{frame})
	memory, admitted := self.startMemoryOperation(bytes)
	if !admitted {
		// These slots are prepaid in the provider envelope. A full
		// data budget must not block ACK/window control inspection.
		packet, err := ipPacketToProviderBytes(frame)
		if err != nil || self.memoryOperations == nil || !self.memoryOperations.start() {
			return receiveDeliveryRejected
		}
		fallback, fallbackBytes := self.ingressMemory, natProviderIngressBytes
		if smallNatControlPacket(packet) {
			fallback, fallbackBytes = self.ingressControlMemory, natProviderControlBytes
		}
		if fallback == nil || len(packet) > packetPoolSize {
			self.memoryOperations.finish()
			// Only the data budget can hold this frame, once it can ever fit.
			if data := self.memoryBudget(); data == nil || data.TotalByteCount() < bytes {
				return receiveDeliveryRejected
			}
			return receiveDeliveryWaiting
		}
		memory, admitted = self.awaitIngressSlot(fallback, fallbackBytes)
		if !admitted {
			self.memoryOperations.finish()
			return receiveDeliveryRejected
		}
	}
	defer self.finishMemoryOperation(&memory)
	return self.receiveReliableAdmitted(source, frame, peer)
}

func (self *RemoteUserNatProvider) receiveReliableAdmitted(source TransferPath, frame *protocol.Frame, peer Peer) receiveDeliveryAttempt {
	admitted, full := self.clientReceiveAdmitted(source, []*protocol.Frame{frame}, peer)
	if admitted {
		return receiveDeliverySecured
	}
	if full && self.ingressMemory != nil {
		return receiveDeliveryWaiting
	}
	return receiveDeliveryRejected
}

// Defers a frame refused workspace, or a place for its source, to an operation
// on its receipt, which owns a read-only share of the borrowed frame bytes. The
// NAT owner its decode creates takes a successor claim before the deferred
// claim completes.
func (self *RemoteUserNatProvider) deferReliableFrame(source TransferPath, frame *protocol.Frame, peer Peer, control bool) bool {
	deferred := &protocol.Frame{MessageType: frame.MessageType, Raw: frame.Raw,
		MessageBytes: MessagePoolShareReadOnly(frame.MessageBytes)}
	fallback := self.ingressMemory
	if control {
		fallback = self.ingressControlMemory
	}
	var subscribe func() <-chan struct{}
	if fallback != nil {
		subscribe = fallback.CapacityNotify
	}
	var op *receiveDeliveryOperation
	op = peer.deliveryReceipt().operation(ipPacketFlowKey{}, control, subscribe, func() receiveDeliveryAttempt {
		// Without a place it takes no workspace: giving that back would wake
		// this operation again at once. Only a freed place lets it go on, which
		// wakes the edge above, so it leaves the busy data budget's alone.
		if self.ingressMemory != nil && self.missSourcePlace(source.LocalMask().SourceId) {
			op.budget = nil
			return receiveDeliveryWaiting
		}
		if op.budget == nil && self.memoryBudget() != nil {
			// once more, with the data budget's edge subscribed
			op.budget = self.memoryBudget()
			peer.deliveryReceipt().queue.notify()
		}
		return self.receiveReliableFrame(source, deferred, peer)
	}, func() {
		MessagePoolReturn(deferred.MessageBytes)
	})
	if op == nil {
		MessagePoolReturn(deferred.MessageBytes)
		return false
	}
	// All sources are subscribed by the sequence worker before attempting.
	op.contexts = []<-chan struct{}{self.ctx.Done()}
	op.budget = self.memoryBudget()
	return true
}

// What the local NAT's budget is charged for one reliable packet's owner, beside
// the packet: no less than the owner takes, which grows with `Peer`.
const providerReliablePacketByteCount = ByteCount(max(320, unsafe.Sizeof(providerReliablePacket{})))

// One packet/claim survives NAT and final TCP queue pressure. No retry
// duplicates the original owner and no downstream WAN ACK is required.
type providerReliablePacket struct {
	provider  *RemoteUserNatProvider
	source    TransferPath
	peer      Peer
	packet    []byte
	memory    natMemoryReservation
	credit    natMemoryReservation
	operation *receiveDeliveryOperation
	// Bind retries without retaining the retired sequence's socket/flow graph.
	tcpGeneration <-chan struct{}
}

// How long a connect that finds no room is held for some, and behind how many
// separate ranges of messages delivered early (receiveImmediateHistory), as a
// part of the deliveries that its sequence has open at once. The messages behind a
// held one stay without a cumulative receipt, so it is held for a moment only.
const (
	providerOpeningHoldTime         = 1 * time.Second
	providerOpeningHoldRangeDivisor = 2
)

// What an attempt that found no room returns. The packet waits, but a connect
// not for long: the provider then drops it, which secures its receipt, and its
// app sends it again.
func (owner *providerReliablePacket) waitForRoom() receiveDeliveryAttempt {
	var path IpPath
	if _, err := parseIpPathWithPayloadBorrowed(owner.packet, &path); err != nil || !path.Syn || path.Ack || path.Rst {
		return receiveDeliveryWaiting
	}
	queue := owner.peer.deliveryReceipt().queue
	now := monotonicNanos()
	operation := owner.operation
	if operation.roomTimer == nil {
		operation.roomNanos = now
		operation.roomTimer = time.AfterFunc(providerOpeningHoldTime, queue.notify)
	}
	if now-operation.roomNanos < int64(providerOpeningHoldTime) && !queue.sequence.immediateDeliveryHistory.Load().filled(
		min(receiveImmediateDeliveryMaxCount, queue.maxCount), providerOpeningHoldRangeDivisor) {
		return receiveDeliveryWaiting
	}
	owner.provider.localUserNat.flowCounters.tcp.openingDropped()
	return receiveDeliverySecured
}

func (self *RemoteUserNatProvider) queueReliablePacket(source TransferPath, peer Peer,
	lifecycle *providerSourceLifecycle, path *IpPath, packet []byte) {
	flow, valid := ipPacketFlowKeyFromPath(path)
	if !valid || !lifecycle.admissions.start() {
		MessagePoolReturn(packet)
		if claim := peer.deliveryReceipt().hold(); claim != nil {
			claim.complete(false)
		}
		return
	}
	owner := &providerReliablePacket{provider: self, source: source, peer: peer, packet: packet}
	budget := self.localUserNat.settings.MemoryBudget
	// an acknowledgement takes no reservation (enterNat): counted, never refused
	countedByteCount := ByteCount(0)
	if budget != nil && protocolOnlyFrame(protocol.MessageType_IpIpPacketToProvider, true, packet) {
		countedByteCount = natSendPacketsMemoryByteCount([][]byte{packet})
		budget.Count(countedByteCount)
	}
	owner.operation = peer.deliveryReceipt().operation(flow, smallNatControlPacket(packet),
		self.localUserNat.reliableCapacity.subscribe, owner.enterNat, func() {
			MessagePoolReturn(owner.packet)
			owner.packet = nil
			owner.credit.release()
			owner.memory.release()
			budget.Uncount(countedByteCount)
			self.releaseSourceLifecycle(source.SourceId, lifecycle)
		})
	if owner.operation == nil {
		MessagePoolReturn(packet)
		budget.Uncount(countedByteCount)
		self.releaseSourceLifecycle(source.SourceId, lifecycle)
		return
	}
	owner.operation.pipelined = true
	// All sources are subscribed by the sequence worker before attempting.
	owner.operation.contexts = []<-chan struct{}{self.ctx.Done(), self.localUserNat.ctx.Done(), lifecycle.ctx.Done()}
	owner.operation.budget = budget
}

// Source retirement is terminal even before its asynchronous NAT tombstone.
func (owner *providerReliablePacket) alive() bool {
	for _, done := range owner.operation.contexts {
		select {
		case <-done:
			return false
		default:
		}
	}
	return owner.provider.ctx.Err() == nil && owner.provider.localUserNat.ctx.Err() == nil &&
		owner.peer.deliveryReceipt().queue.sequence.ctx.Err() == nil
}

func (owner *providerReliablePacket) enterNat() receiveDeliveryAttempt {
	if !owner.alive() {
		return receiveDeliveryRejected
	}
	nat := owner.provider.localUserNat
	protocolOnly := protocolOnlyFrame(protocol.MessageType_IpIpPacketToProvider, true, owner.packet)
	if !protocolOnly && owner.memory.budget == nil && nat.settings.MemoryBudget != nil {
		if result, taken := owner.takeNatMemory(); !taken {
			return result
		}
	}
	if !nat.beginSend() {
		return receiveDeliveryRejected
	}
	defer nat.sendWg.Done()
	queued := &SendPacket{source: owner.source, transferKey: owner.peer.TransferKey,
		provideMode: owner.peer.ProvideMode, packets: [][]byte{owner.packet}, reliable: owner}
	packetBytes := ByteCount(len(owner.packet))
	select {
	case nat.sendPackets <- queued:
		owner.provider.countRemoteIngress(owner.peer.TransportType, 1, packetBytes)
		return receiveDeliveryInFlight
	default:
		return receiveDeliveryWaiting
	}
}

// Takes the packet's charge on its nat's ledger: its owner's bytes
// (providerReliablePacketByteCount) and the packet's own (natPacketMemoryByteCount). False, with the attempt's
// result, when the ledger can never take it or has no room for it now.
func (owner *providerReliablePacket) takeNatMemory() (receiveDeliveryAttempt, bool) {
	budget := owner.provider.localUserNat.settings.MemoryBudget
	bytes := providerReliablePacketByteCount + natPacketMemoryByteCount(owner.packet)
	if budget == nil || budget.TotalByteCount() < bytes {
		return receiveDeliveryRejected, false
	}
	var accepted bool
	owner.memory, owner.operation.packetPrepaid, accepted = owner.peer.deliveryReceipt().takePacketCredit(budget, bytes)
	if !accepted {
		return owner.waitForRoom(), false
	}
	return receiveDeliveryInFlight, true
}

// Gives the packet's charge on its nat's ledger back, holding none of it,
// while it waits for its flow's earlier packets or for a return chunk
// (natFlowUploads). A charge takePacketCredit moved out of the receive item's
// prepaid delivery credit goes back to that credit, and the packet takes it
// again by the same move, with no new room. Released instead, the packet had
// to take new room on the ledger's root, which a cut of the root below the
// receive hold refuses for as long as the cut lasts, and the hold, this packet
// among it, keeps the root full
// (TestReceiveRootCutProviderTcpTailWaitingForAReturnChunkKeepsItsPrepaidCredit).
// Any other charge is released.
func (owner *providerReliablePacket) giveBackNatMemory() {
	prepaid := owner.operation.packetPrepaid
	owner.operation.packetPrepaid = false
	budget := owner.memory.budget
	if budget == nil {
		budget = owner.credit.budget
	}
	if prepaid && budget != nil && (owner.credit.budget == nil || owner.credit.budget == budget) {
		charge := natMemoryReservation{budget: budget, bytes: owner.memory.bytes + owner.credit.bytes}
		if owner.peer.deliveryReceipt().returnPacketCredit(charge) {
			owner.memory, owner.credit = natMemoryReservation{}, natMemoryReservation{}
			return
		}
	}
	owner.credit.release()
	owner.memory.release()
}

// An already-held Transfer reservation can move atomically within a shared
// root; otherwise admission uses the destination's ordinary exact ceiling.
// The retained receive metadata keeps a separate conservative allowance.
// prepaid says the charge was moved out of the item's prepaid delivery credit.
func (r *receiveDeliveryReceipt) takePacketCredit(target *TransferMemoryBudget, bytes ByteCount) (memory natMemoryReservation, prepaid bool, accepted bool) {
	q := r.queue
	q.mutex.Lock()
	defer q.mutex.Unlock()
	item := r.item
	// The packet's credit was prepaid before SACK, its bytes with the item's own.
	// The item has given those back by now (returnPackets), so the charge goes
	// with the only bytes that are left.
	if item != nil && item.memoryBudget != nil && bytes <= item.deliveryPrepaid &&
		item.memoryBudget.admissionRoot() == target.admissionRoot() {
		if !item.memoryBudget.tryMoveReservation(target, bytes) {
			return natMemoryReservation{}, false, false
		}
		item.deliveryPrepaid -= bytes
		item.queueByteCount -= bytes
		return natMemoryReservation{budget: target, bytes: bytes}, true, true
	}
	memory, accepted = reserveNatMemory(target, bytes)
	return memory, false, accepted
}

// The inverse of takePacketCredit's move: gives memory back to the item's
// prepaid delivery credit, on the item's budget, up to that budget's own total
// unscaled by a cut of the root (tryRestoreReservation). False, moving
// nothing, when the item has gone or its budget has no room for it.
func (r *receiveDeliveryReceipt) returnPacketCredit(memory natMemoryReservation) bool {
	if memory.budget == nil || memory.bytes <= 0 {
		return false
	}
	q := r.queue
	q.mutex.Lock()
	defer q.mutex.Unlock()
	item := r.item
	if item == nil || item.memoryBudget == nil || !memory.budget.tryRestoreReservation(item.memoryBudget, memory.bytes) {
		return false
	}
	item.deliveryPrepaid += memory.bytes
	item.queueByteCount = addReceiveQueueByteCount(item.queueByteCount, memory.bytes)
	return true
}

// Retains the original packet until queue custody or an applied terminal flow
// decision; a replacement generation never inherits this operation's bytes.
func (owner *providerReliablePacket) enterTcp(tcp4 *Tcp4Buffer, tcp6 *Tcp6Buffer) {
	if !owner.alive() {
		owner.operation.complete(false)
		return
	}
	var tcp parsedTcp
	var attempt func() (bool, error)
	var holdsUploads func() bool
	packet := owner.packet
	if packet[0]>>4 == 4 {
		protocol, source, destination, transport, valid := parseIpv4(packet)
		if !valid || protocol != ipProtocolNumberTcp || !parseTcpPacket(source, destination, transport, &tcp) {
			owner.operation.complete(false)
			return
		}
		tcp.ttl = packet[8]
		tcp.egressPeer = &owner.peer
		attempt = func() (bool, error) {
			return tcp4.sendTransferKeyWithOwner(owner.source, owner.peer.TransferKey, owner.peer.ProvideMode, &tcp, 0, owner.packet, &owner.credit, owner)
		}
		holdsUploads = func() bool {
			return tcp4.holdsUploads(owner.source, &tcp)
		}
	} else {
		protocol, source, destination, transport, valid := parseIpv6(packet)
		if !valid || protocol != ipProtocolNumberTcp || !parseTcpPacket(source, destination, transport, &tcp) {
			owner.operation.complete(false)
			return
		}
		tcp.ttl = packet[7]
		tcp.egressPeer = &owner.peer
		attempt = func() (bool, error) {
			return tcp6.sendTransferKeyWithOwner(owner.source, owner.peer.TransferKey, owner.peer.ProvideMode, &tcp, 0, owner.packet, &owner.credit, owner)
		}
		holdsUploads = func() bool {
			return tcp6.holdsUploads(owner.source, &tcp)
		}
	}
	if !protocolOnlyFrame(protocol.MessageType_IpIpPacketToProvider, true, packet) {
		var valid bool
		owner.credit, valid = owner.memory.split(natPacketMemoryByteCount(packet))
		if !valid {
			owner.operation.complete(false)
			return
		}
	}
	// whether the packet gave its charge back to wait for its flow's earlier
	// packets or for its nat's ledger (natFlowUploads)
	waitingWithoutCharge := false
	// what a connect that found no room needs, zero for any other packet
	waitingFlowByteCount := ByteCount(0)
	finalAttempt := func() receiveDeliveryAttempt {
		if !owner.alive() {
			return receiveDeliveryRejected
		}
		if !owner.operation.previousDataSecured() {
			// It waits for its flow's earlier packets holding none of the
			// ledger, a prepaid charge back in the receive item's credit.
			if owner.memory.budget != nil {
				owner.giveBackNatMemory()
				waitingWithoutCharge = true
			}
			return receiveDeliveryWaiting
		}
		if waitingWithoutCharge {
			// Its flow's held uploads, or the ledger's room beside them, wake
			// it as they go back. Taking a charge only to give it back would
			// wake it again at once.
			nat := owner.provider.localUserNat
			bytes := providerReliablePacketByteCount + natPacketMemoryByteCount(owner.packet)
			if holdsUploads() && nat.settings.MemoryBudget.Available() < bytes+natReturnChunkByteCount(natTcpMtu(nat.settings)) {
				return owner.waitForRoom()
			}
			if result, taken := owner.takeNatMemory(); !taken {
				return result
			}
			var valid bool
			if owner.credit, valid = owner.memory.split(natPacketMemoryByteCount(owner.packet)); !valid {
				return receiveDeliveryRejected
			}
			waitingWithoutCharge = false
		}
		settings := owner.provider.localUserNat.settings.TcpBufferSettings
		if 0 < waitingFlowByteCount && !natFlowMemoryFits(settings.flowLedger(), waitingFlowByteCount, settings.flowRoom()) {
			// whatever is given back anywhere under the ledger's root wakes it,
			// and a try builds the flow's settings anew
			return owner.waitForRoom()
		}
		accepted, err := attempt()
		if accepted {
			owner.packet = nil
			return receiveDeliverySecured
		}
		if err == errNatUploadReturnChunk {
			// The flow holds uploads and its ledger has no return chunk free
			// beside this packet's: wait for the ledger holding none of it,
			// a prepaid charge back in the receive item's credit.
			owner.giveBackNatMemory()
			waitingWithoutCharge = true
			return receiveDeliveryWaiting
		}
		if err == errReliableIngressObsoleteFlow {
			// The locked TCP decision consumed this operation's superseded
			// generation, not application data for the live replacement.
			// The ordinary operation release still owns its packet/credit.
			return receiveDeliverySecured
		}
		if err == errReliableIngressResetPending {
			return receiveDeliveryInFlight
		}
		if err != nil {
			owner.traceFinalRejection(&tcp, err)
			return receiveDeliveryRejected
		}
		if tcp.syn && !tcp.ack && !tcp.rst && waitingFlowByteCount == 0 {
			waitingFlowByteCount = natTcpFlowMemoryByteCount(settings)
		}
		return owner.waitForRoom()
	}
	// Healthy final admission stays on the existing NAT worker. Only actual
	// queue pressure installs a retry edge in the ReceiveSequence slow path.
	switch result := finalAttempt(); result {
	case receiveDeliverySecured:
		owner.operation.complete(true)
	case receiveDeliveryRejected:
		owner.operation.complete(false)
	case receiveDeliveryInFlight:
		// A terminal reset owns asynchronous completion of this receipt.
		return
	default:
		owner.operation.retry(owner.provider.localUserNat.reliableCapacity.subscribe, finalAttempt)
	}
}

package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Each read lease supplies its own intrusive node and one datagram's raw
// packetization owner. This sender adds no packet channel or per-flow worker.
// A refused zero-timeout Pack remains on that same bounded owner until retry.
type providerDatagramSender struct {
	provider *RemoteUserNatProvider
	mutex    sync.Mutex
	arrivals providerDatagramQueue
	closed   bool
	arrived  chan struct{} // a datagram is in arrivals
	wake     chan struct{} // something changed for one that waits
	done     chan struct{}
	// what the datagrams hold that wait behind an earlier one of their flow
	// (takeAheadCredit)
	aheadByteCount atomic.Int64
}

type providerDatagramReturn struct {
	sender                *providerDatagramSender
	next                  *providerDatagramReturn
	item                  providerReturnItem
	flowContext           context.Context
	path                  IpPath
	prepared              *preparedSendMemory
	aheadByteCount        ByteCount // its part of the sender's
	released              func()
	lease                 *udpReturnReadLease // told when the last packet waits in the send queue; nil when others own the read too
	singlePacket          [1][]byte           // the list of a datagram in one packet: the flow's own is the next read's by then
	ack                   *providerDatagramAck
	packetIndex           int
	awaiting              bool
	policyChecked         bool
	nextAttempt           time.Time
	ahead, behind         *providerDatagramReturn // its neighbours in the flow, while they are not done
	parked                bool                    // it waits behind one ahead, in no list
	ending                bool                    // its flow ended, and the send queue has to let it go
	publicDispatch        *providerDatagramPublicDispatch
	admissionObservations *sendPackAdmissionObservations
}

func newProviderDatagramSender(provider *RemoteUserNatProvider) *providerDatagramSender {
	sender := &providerDatagramSender{provider: provider, arrived: make(chan struct{}, 1), wake: make(chan struct{}, 1), done: make(chan struct{})}
	// every flow's datagrams leave through this one goroutine: a failure ends the
	// provider, as one of the nat's shards does, and nothing else of the process
	go func() {
		defer close(sender.done)
		HandleError(sender.run, provider.cancel)
	}()
	return sender
}

func providerDatagramPacketCredit(packetBytes int, legacy bool) ByteCount {
	return providerDatagramAckMemoryByteCount + (&sendItem{}).retainedMemoryByteCount(
		ByteCount(packetBytes)+512+32, 1, legacy)
}

// A flow can receive a path-MTU reduction concurrently. The pre-read claim
// uses the family's minimum fragment payload, not the current larger MTU.
func providerUdpReadCredit(sequence *UdpSequence, readBytes int, legacy bool) ByteCount {
	mtu := min(sequence.udpBufferSettings.Mtu, ipMinimumPathMtu(sequence.ipVersion))
	header := Ipv4HeaderSizeWithoutExtensions
	if sequence.ipVersion == 6 {
		header = Ipv6HeaderSize + ipv6FragmentHeaderSize
	}
	payload := max(8, (mtu-header)&^7)
	fragments := max(1, (readBytes+UdpHeaderSize+payload-1)/payload)
	packetBytes := min(sequence.udpBufferSettings.Mtu, readBytes+Ipv6HeaderSize+UdpHeaderSize)
	return ByteCount(fragments) * providerDatagramPacketCredit(packetBytes, legacy)
}

// Every return read of this provider is paid from this budget.
func (sender *providerDatagramSender) readCreditBudget() *TransferMemoryBudget {
	if budget := sender.provider.client.settings.SendBufferSettings.ResendQueueBudget; budget != nil {
		return budget
	}
	return sender.provider.memoryBudget()
}

// The part of the read budget that datagrams behind an earlier one of their flow may
// hold, all flows together: a quarter. The rest is for the downloads' messages and for
// the first datagram of each flow, which alone was read before.
const providerDatagramAheadBudgetDivisor = 4

// Whether a datagram that is read ahead could be paid for now.
func (sender *providerDatagramSender) aheadCreditFits(byteCount ByteCount) bool {
	budget := sender.readCreditBudget()
	return budget == nil || byteCount <= budget.Available() &&
		sender.aheadByteCount.Load()+int64(byteCount) <= int64(budget.liveTotalByteCount()/providerDatagramAheadBudgetDivisor)
}

// Pays for a datagram that is read while an earlier one of its flow waits in the send
// queue. It takes what is free and stands in no line for it: a refused flow asks again
// when one of its own has left, and gets the credit of a first one then at the latest.
func (sender *providerDatagramSender) takeAheadCredit(byteCount ByteCount) (*preparedSendMemory, bool) {
	budget := sender.readCreditBudget()
	if budget == nil {
		return nil, true
	}
	if sender.aheadByteCount.Add(int64(byteCount)) <= int64(budget.liveTotalByteCount()/providerDatagramAheadBudgetDivisor) {
		if credit, admitted := prepareSendMemory(budget, byteCount); admitted {
			return credit, true
		}
	}
	sender.aheadByteCount.Add(-int64(byteCount))
	return nil, false
}

func (sender *providerDatagramSender) prepareUdp(sequence *UdpSequence, readBytes int, released func()) (udpReturnReadConsumer, bool) {
	provider := sender.provider
	if provider.ctx.Err() != nil {
		return nil, false
	}
	creditByteCount := providerUdpReadCredit(sequence, readBytes, provider.settings.ProtocolVersion < 2)
	ahead := 0 < sequence.returnReadPlacedCount.Load()
	if ahead && !sender.aheadCreditFits(creditByteCount) {
		// Whatever memory comes free wakes all that ask, and beside a full line most
		// of them ask in vain.
		return nil, false
	}
	if !provider.memoryOperations.start() {
		return nil, false
	}
	if sequence.returnReadCreditQueued(sender.readCreditBudget()) {
		// Its credit's grant wakes it. Taking a place only to give it back
		// would keep that from a source that can use it.
		provider.memoryOperations.finish()
		return nil, false
	}
	source, transferKey := sequence.transferState.get()
	lifecycle := provider.acquireSourceLifecycle(source.SourceId)
	if lifecycle == nil {
		// Those with a place may need the credit to finish and free one.
		sequence.giveUpReturnReadCredit(sender.readCreditBudget())
		provider.memoryOperations.finish()
		return nil, false
	}
	var credit *preparedSendMemory
	var admitted bool
	aheadByteCount := ByteCount(0)
	if ahead {
		aheadByteCount = creditByteCount
		credit, admitted = sender.takeAheadCredit(creditByteCount)
	} else {
		credit, admitted = sequence.takeReturnReadCredit(sender.readCreditBudget(), creditByteCount)
	}
	if credit == nil {
		aheadByteCount = 0
	}
	if !admitted {
		provider.releaseSourceLifecycle(source.SourceId, lifecycle)
		provider.memoryOperations.finish()
		return nil, false
	}
	provideMode := provider.flowReturnProvideMode(source.SourceId, sequence.provideMode, sequence.IpPath())
	return &providerDatagramReturn{
		sender: sender, flowContext: sequence.ctx, path: *sequence.IpPath(), prepared: credit, released: released,
		aheadByteCount: aheadByteCount,
		item: providerReturnItem{
			source: source.LocalMask(), transferKey: providerReplyTransferKey(transferKey, provideMode),
			provideMode: provideMode, recoveryMode: receiveRecoveryModePreparedDatagram,
			ipProtocol: IpProtocolUdp, sourceLifecycle: lifecycle,
			schedulingKey: ipSendSchedulingKey(sequence.IpPath()), batch: true,
		},
	}, true
}

func (owner *providerDatagramReturn) abort() {
	owner.finish(false, false)
}

func (owner *providerDatagramReturn) leased(lease *udpReturnReadLease) {
	owner.lease = lease
}

func (owner *providerDatagramReturn) commit(packets [][]byte) {
	if len(packets) == 1 {
		owner.singlePacket[0] = packets[0]
		packets = owner.singlePacket[:]
	}
	owner.item.packets = packets
	actualCredit := ByteCount(0)
	for _, packet := range packets {
		owner.item.packetByteCount += ByteCount(len(packet))
		actualCredit += providerDatagramPacketCredit(len(packet), owner.sender.provider.settings.ProtocolVersion < 2)
	}
	if !owner.prepared.trim(actualCredit) {
		// A violated packetization bound must never consume uncharged bytes.
		// This is a real software failure, not an allowed network-loss sample.
		owner.finish(false, true)
		return
	}
	if 0 < owner.aheadByteCount {
		owner.sender.aheadByteCount.Add(int64(actualCredit - owner.aheadByteCount))
		owner.aheadByteCount = actualCredit
	}
	owner.sender.append(owner)
}

func (sender *providerDatagramSender) append(owner *providerDatagramReturn) {
	sender.mutex.Lock()
	if sender.closed {
		sender.mutex.Unlock()
		owner.finish(false, true)
		return
	}
	sender.arrivals.push(owner)
	sender.mutex.Unlock()
	select {
	case sender.arrived <- struct{}{}:
	default:
	}
}

func (sender *providerDatagramSender) takeAll() *providerDatagramReturn {
	sender.mutex.Lock()
	defer sender.mutex.Unlock()
	return sender.arrivals.takeAll()
}

func (sender *providerDatagramSender) run() {
	// those that arrived and are not done
	waiting := providerDatagramQueue{}
	defer func() {
		sender.mutex.Lock()
		sender.closed = true
		sender.mutex.Unlock()
		for _, owner := range [...]*providerDatagramReturn{waiting.takeAll(), sender.takeAll()} {
			for owner != nil {
				next := owner.next
				if behind := owner.behind; behind != nil && behind.parked {
					behind.next, next = next, behind
				}
				owner.next, owner.ahead, owner.behind = nil, nil, nil
				owner.finish(false, true)
				owner = next
			}
		}
	}()
	retry := sender.provider.settings.ReturnSendRetryTimeout
	if retry <= 0 {
		retry = 10 * time.Millisecond
	}
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	closing := false
	// Whether those that wait are looked at too. Nothing changes for them when
	// another datagram arrives, and many may wait.
	lookAtWaiting := true
	var capacity <-chan struct{}
	var deadline <-chan time.Time
	for {
		if sender.provider.ctx.Err() != nil {
			closing = true
			sender.mutex.Lock()
			sender.closed = true
			sender.mutex.Unlock()
		}
		if lookAtWaiting {
			if budget := sender.provider.client.settings.SendBufferSettings.ResendQueueBudget; budget != nil {
				capacity = budget.CapacityNotify()
			}
			waiting.step(waiting.takeAll(), retry)
		}
		arrivals := sender.takeAll()
		for owner := arrivals; owner != nil; owner = owner.next {
			owner.followFlow()
		}
		waiting.step(arrivals, retry)
		pending := waiting.head != nil
		if closing && !pending {
			return
		}
		providerDone := sender.provider.ctx.Done()
		if closing {
			providerDone = nil
		}
		if pending && deadline == nil {
			timer.Reset(retry)
			deadline = timer.C
		}
		lookAtWaiting = true
		select {
		case <-providerDone:
		case <-sender.wake:
			sender.provider.localUserNat.providerReturnCapacity.notify()
		case <-capacity:
			sender.provider.localUserNat.providerReturnCapacity.notify()
		case <-deadline:
			deadline = nil
		case <-sender.arrived:
			select {
			case <-sender.wake:
				// an earlier datagram of the same flow may have to go first
				sender.provider.localUserNat.providerReturnCapacity.notify()
			default:
				lookAtWaiting = closing
			}
		}
		if lookAtWaiting && deadline != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			deadline = nil
		}
	}
}

// Datagrams in the order in which they came.
type providerDatagramQueue struct {
	head, tail *providerDatagramReturn
}

func (queue *providerDatagramQueue) push(owner *providerDatagramReturn) {
	if queue.tail == nil {
		queue.head = owner
	} else {
		queue.tail.next = owner
	}
	queue.tail = owner
}

func (queue *providerDatagramQueue) takeAll() *providerDatagramReturn {
	head := queue.head
	queue.head, queue.tail = nil, nil
	return head
}

// Takes each from owner on one step further, and queues those that are not done. It
// publishes no wake for them: a refused Pack would drive a self-waking busy loop
// instead of a paced retry.
// A datagram in the send queue behind one of its flow leaves after that one, so it is
// looked at again only when that one is done, or when the flow has ended.
func (queue *providerDatagramQueue) step(owner *providerDatagramReturn, retry time.Duration) {
	for owner != nil {
		next := owner.next
		owner.next = nil
		waits := owner.step(retry)
		if behind := owner.behind; behind != nil && (!waits || owner.ending) {
			if behind.parked {
				behind.parked = false
				behind.next, next = next, behind
			}
			if !waits {
				owner.behind, behind.ahead = nil, nil
			}
		}
		if waits {
			if owner.ahead != nil && owner.placed() && !owner.ending {
				owner.parked = true
			} else {
				queue.push(owner)
			}
		}
		owner = next
	}
}

// Links a datagram that arrived to the one before it in its flow, if that one is not
// done. Only the sender's goroutine touches the links of its datagrams.
func (owner *providerDatagramReturn) followFlow() {
	if owner.lease == nil {
		return
	}
	if ahead := owner.lease.sequence.returnReadLast.Swap(owner); ahead != nil && ahead.sender == owner.sender {
		owner.ahead, ahead.behind = ahead, owner
	}
}

// Whether all of it is in the send queue.
func (owner *providerDatagramReturn) placed() bool {
	return owner.awaiting && owner.packetIndex+1 == len(owner.item.packets)
}

func (owner *providerDatagramReturn) step(retry time.Duration) bool {
	provider := owner.sender.provider
	if provider.ctx.Err() != nil || owner.flowContext.Err() != nil || owner.item.sourceLifecycle.ctx.Err() != nil {
		if owner.awaiting && !owner.ack.handoff.cancelBeforeHandoff() {
			// Provider teardown joins queued ownership, not a peer ACK. A
			// materialized reliable flight remains detached and charged.
			owner.ending = true
			return true
		}
		owner.finish(false, true)
		return false
	}
	if owner.publicDispatch != nil {
		if !owner.publicDispatch.tryEnqueue() {
			return true
		}
		owner.publicDispatch = nil
	}
	if !owner.policyChecked {
		owner.policyChecked = true
		provider.beginReturnSendObservation(&owner.item)
		// These packets were built from this exact socket's immutable tuple.
		// Inspect the same real server-to-client identity as the legacy path,
		// including fragmented datagrams, without a second reassembly queue.
		path := owner.path.ReverseValue()
		result, err := SecurityPolicyResultAllow, error(nil)
		if !shareEgressReturn(&owner.path, owner.item.provideMode) {
			result, err = inspectAndRefreshEgressForSenderBorrowed(provider.securityPolicy,
				owner.item.source.SourceId, owner.item.provideMode, path, nil)
		}
		if err != nil || result != SecurityPolicyResultAllow {
			provider.countBlockEgress(int64(len(owner.item.packets)), int64(owner.item.packetByteCount))
			provider.recordProviderBlock(owner.item.source.SourceId, false, len(owner.item.packets), owner.item.packetByteCount)
			provider.publishProviderDiagnostics(owner.item.source, owner.item.transferKey, owner.item.provideMode)
			owner.finish(false, false)
			return false
		}
	}
	if owner.awaiting {
		written, terminal, err := owner.ack.disposition()
		if written || (terminal && err == nil) {
			MessagePoolReturn(owner.item.packets[owner.packetIndex])
			owner.item.packets[owner.packetIndex] = nil
			owner.ack, owner.awaiting = nil, false
			owner.packetIndex++
			if owner.packetIndex == len(owner.item.packets) {
				owner.finish(true, false)
				return false
			}
		} else if terminal {
			if !providerDatagramUnwrittenRetry(err) {
				owner.finish(false, true)
				return false
			}
			// No wire attempt happened. The previous capsule is terminal;
			// its original credit and attribution move to the retry capsule.
			owner.ack = owner.newAck(owner.ack.credit, owner.ack.attribution)
			owner.awaiting = false
		} else {
			owner.ack.credit.growRequired()
			return true
		}
	}
	if time.Now().Before(owner.nextAttempt) && !(owner.ack != nil && owner.ack.place.ready()) {
		return true
	}
	packet := owner.item.packets[owner.packetIndex]
	if owner.ack == nil {
		credit, admitted := owner.prepared.split(providerDatagramPacketCredit(len(packet), provider.settings.ProtocolVersion < 2), providerDatagramAckMemoryByteCount)
		if !admitted {
			owner.finish(false, true)
			return false
		}
		owner.ack = owner.newAck(credit, newTransportPacketAttribution(provider.packetStatsCounters, 1, ByteCount(len(packet))))
	}
	if !owner.ack.credit.growRequired() {
		return true
	}
	owner.ack.place.behind = owner.lease.behindPlaced()
	options := providerReturnTransferOptions(provider.client.settings.DefaultTransferOpts, owner.item.provideMode, owner.item.transferKey)
	options.Ack = !provider.settings.UdpTransferNoAck
	// the observer holds the detached ack and the small stats edge, never the
	// provider, and raises the edge for the carrier move
	ack, statsChange := owner.ack, provider.packetStatsChange
	observeWrite := func(transport TransportType) {
		ack.observeWrite(transport)
		statsChange.raise()
	}
	opts := []any{options, owner.item.transferKey, Ctx(owner.item.sendContext(provider.ctx)),
		sendSchedulingKeyOption{key: owner.item.schedulingKey}, observeTransportWrite(observeWrite),
		provider.returnSendRecoveryOption(&owner.item)}
	lifecycleObserver := provider.client.settings.SendBufferSettings.SendPackLifecycleObserver
	noAckObserver := provider.client.settings.SendBufferSettings.NoAckSendObserver
	if lifecycleObserver != nil || noAckObserver != nil {
		if owner.admissionObservations == nil {
			owner.admissionObservations = &sendPackAdmissionObservations{}
		}
		if lifecycleObserver != nil {
			opts = append(opts, sendPackLifecycleObserverOption{observer: owner.admissionObservations.wrap(lifecycleObserver)})
		}
		if noAckObserver != nil {
			opts = append(opts, sendNoAckObserverOption{observer: owner.admissionObservations.wrapNoAck(noAckObserver)})
		}
	}
	var sent bool
	if provider.settings.ProtocolVersion >= 2 {
		share := MessagePoolShareReadOnly(packet)
		sent, _ = provider.client.sendRawWithTimeoutDetailed(protocol.MessageType_IpIpPacketFromProvider,
			share, owner.item.source.SourceId, owner.ack, 0, 0, opts...)
		if !sent {
			MessagePoolReturn(share)
		}
	} else {
		frame, err := ipPacketFromProviderFrame(packet, provider.settings.ProtocolVersion)
		if err != nil {
			owner.finish(false, true)
			return false
		}
		opts = append(opts, sendAckTargetOption{target: owner.ack})
		sent, _ = provider.client.SendWithTimeoutDetailed(frame, owner.item.source.SourceId, nil, 0, opts...)
		if !sent {
			MessagePoolReturn(frame.MessageBytes)
		}
	}
	if sent {
		// a write past the queue leaves the place unused
		owner.ack.place.leave()
		owner.awaiting = true
		owner.ack.admitted()
		provider.countReturnAdmitted(owner.ack.attribution)
		if written, _, _ := owner.ack.disposition(); !written && owner.placed() {
			owner.lease.releasePlace()
		}
	} else {
		owner.nextAttempt = time.Now().Add(retry)
	}
	return true
}

func (owner *providerDatagramReturn) newAck(credit *preparedSendMemory, attribution *transportPacketAttribution) *providerDatagramAck {
	provider := owner.sender.provider
	var evidence *sourceAckEvidence
	if !provider.settings.UdpTransferNoAck {
		evidence = owner.item.sourceLifecycle.evidence
	}
	return &providerDatagramAck{credit: credit, wake: owner.sender.wake,
		handoff:  preparedSendHandoff{upstreamWake: owner.sender.wake},
		place:    sendPackPlace{wake: owner.sender.wake},
		evidence: evidence, observer: provider.returnAckTargetForTest, attribution: attribution}
}

func (owner *providerDatagramReturn) finish(sent, softwareFailure bool) {
	provider := owner.sender.provider
	if owner.publicDispatch != nil {
		owner.publicDispatch.release()
		owner.publicDispatch = nil
	}
	transferred := owner.awaiting && owner.ack.handoff.transferred()
	if transferred && owner.packetIndex+1 == len(owner.item.packets) {
		sent = true
	}
	if softwareFailure {
		remainingBytes, remainingPackets := ByteCount(0), 0
		for index, packet := range owner.item.packets {
			if packet != nil && !(transferred && index == owner.packetIndex) {
				remainingPackets++
				remainingBytes += ByteCount(len(packet))
			}
		}
		provider.congestionDrops.addReturnSend(remainingPackets, remainingBytes)
	}
	if owner.ack != nil {
		owner.ack.abandon()
		owner.ack = nil
	}
	if owner.admissionObservations != nil {
		owner.admissionObservations.complete(sent)
	}
	if owner.item.observerToken != 0 {
		provider.observeReturnSend(&owner.item, providerReturnSendResult{packetCount: len(owner.item.packets), packetByteCount: owner.item.packetByteCount, sent: sent})
	}
	if owner.lease != nil {
		owner.lease.sequence.returnReadLast.CompareAndSwap(owner, nil)
	}
	owner.item.returnPackets()
	owner.prepared.release()
	owner.sender.aheadByteCount.Add(-int64(owner.aheadByteCount))
	owner.aheadByteCount = 0
	provider.releaseSourceLifecycle(owner.item.source.SourceId, owner.item.sourceLifecycle)
	provider.memoryOperations.finish()
	released := owner.released
	owner.item.sourceLifecycle = nil
	owner.released = nil
	if released != nil {
		released()
	}
}

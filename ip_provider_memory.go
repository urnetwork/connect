package connect

import (
	"context"
	"reflect"
	"slices"
	"sync"

	"github.com/urnetwork/connect/protocol"
	"google.golang.org/protobuf/proto"
)

// NatMemoryPolicyError is permanent configuration incompatibility, not a
// capacity refusal. Retrying unchanged settings cannot make it admissible.
type NatMemoryPolicyError struct{}

func (*NatMemoryPolicyError) Error() string {
	return "custom provider security policy has no bounded memory contract"
}

var ErrNatMemoryPolicy = &NatMemoryPolicyError{}

const (
	natProviderSourceLimit             = 16
	natProviderFragmentBytes           = 8 * 1024
	natProviderFixedBytes    ByteCount = 512 * 1024
	natProviderSourceBytes   ByteCount = 4 * 1024
	natProviderControlBytes  ByteCount = 32 * 1024
	natProviderIngressBytes  ByteCount = 32 * 1024
	natSmtpFlowBytes         ByteCount = 160 * 1024
	// One owner's smtp connection times (smtpOwnerConnections), apart from its
	// offsets: the record, its slice header and its map slot.
	natSmtpOwnerConnectionsFixedBytes ByteCount = 128
	// Fixed accounting rows of the existing callback partition, not batch
	// policy: two equal slots, a per-operation row, and per-packet wrapping.
	natProviderTcpReturnBytes                ByteCount = 64 * 1024
	natProviderTcpReturnSlotBytes            ByteCount = 32 * 1024
	natProviderPacketOperationFixedBytes     ByteCount = 24 * 1024
	natProviderPacketOperationPerPacketBytes ByteCount = 512
)

// As many sources as there are slots for TCP returns
// (acquireReturnSourceLifecycle).
const natProviderReturnPlaceLimit = int(natProviderTcpReturnBytes / natProviderTcpReturnSlotBytes)

// A provider prepays 512 KiB + 4 KiB/source (at most 576 KiB):
// 128 KiB four fragment caches, geometric metadata and reconstruction;
// 96 KiB built-in DPI (64 flows), stats (32 destinations/result) and clones;
// 96 KiB workers/channels/registrations and primary/transient retirement maps;
// 64 KiB precharged synchronous TCP callback/item workspace (two 32-KiB slots);
// 32 KiB ingress ACK/RST decoding/grouping workspace (one nonblocking slot);
// 32 KiB ordinary ingress decoding/grouping workspace (one slot, one after the other);
// 64 KiB allocator/map growth slack, with the evidence that is in use without
// a lifecycle (sourceAckEvidenceWithLock). The per-source row covers lifecycle,
// evidence, diagnostics, mode/priority maps and six leaf tombstones, of an
// active source and of a tombstone beside it (sourcePlacesTakenWithLock). The
// sources that returns bring with their slots (natProviderReturnPlaceLimit) are
// in it too, and their release workers in the workers' row.
// SMTP, bulk callback scratch and return roots are separately admitted dynamically.
// With the required 1-KiB stats registration per provider, two providers plus
// fallback/old/new NATs (96 KiB each) cost 1442 KiB, leaving 606 KiB of the
// shared 2-MiB child for useful traffic during generation overlap. What a NAT's
// fragments hold is counted beside that, at most 96 KiB (natFragmentMemory).
func natProviderMemoryByteCount(sourceCount int) ByteCount {
	return natProviderFixedBytes + ByteCount(sourceCount)*natProviderSourceBytes
}

func natProviderSourceCount(settings *RemoteUserNatProviderSettings) int {
	if settings != nil && settings.MaxSourceCount > 0 {
		return min(settings.MaxSourceCount, natProviderSourceLimit)
	}
	return natProviderSourceLimit
}

func natProviderPolicySupported(settings *RemoteUserNatProviderSettings) bool {
	if settings == nil || settings.SecurityPolicyGenerator == nil {
		return true
	}
	pointer := reflect.ValueOf(settings.SecurityPolicyGenerator).Pointer()
	return pointer == reflect.ValueOf(DefaultProviderSecurityPolicyWithStats).Pointer() ||
		pointer == reflect.ValueOf(DisableSecurityPolicyWithStats).Pointer()
}

// The provider's policy. A memory-bounded provider builds the built-in policy
// itself, whatever generator but the disabled one its settings name. An
// unbounded provider runs its generator, except that it builds the default
// generator's policy itself when the settings name `PublicUnicastPrefixes`, so
// they reach the built-in policy on both paths.
func newNatProviderSecurityPolicy(ctx context.Context, settings *RemoteUserNatProviderSettings, bounded bool) SecurityPolicy {
	stats := DefaultSecurityPolicyStatsCollector()
	cfaa := DefaultCfaaSecurityPolicySettings()
	cfaa.PublicUnicastPrefixes = slices.Clone(settings.PublicUnicastPrefixes)
	if !bounded {
		if len(cfaa.PublicUnicastPrefixes) == 0 || reflect.ValueOf(settings.SecurityPolicyGenerator).Pointer() !=
			reflect.ValueOf(DefaultProviderSecurityPolicyWithStats).Pointer() {
			return settings.SecurityPolicyGenerator(ctx, stats)
		}
		return newProviderSecurityPolicy(
			ctx,
			cfaa,
			DefaultDmcaSecurityPolicySettings(),
			DefaultWebStandardSettings(),
			DefaultProviderLocalSecurityPolicySettings(),
			processProviderLocalNetworks,
			stats,
		)
	}
	stats.settings.MaxDestinationsPerResult = 32
	if settings.SecurityPolicyGenerator != nil && reflect.ValueOf(settings.SecurityPolicyGenerator).Pointer() ==
		reflect.ValueOf(DisableSecurityPolicyWithStats).Pointer() {
		return DisableSecurityPolicyWithStats(ctx, stats)
	}
	dmca := DefaultDmcaSecurityPolicySettings()
	dmca.MaxFlows = 64
	return newProviderSecurityPolicy(
		ctx,
		cfaa,
		dmca,
		DefaultWebStandardSettings(),
		DefaultProviderLocalSecurityPolicySettings(),
		processProviderLocalNetworks,
		stats,
	)
}

func waitNatProviderSecurityPolicy(policy SecurityPolicy) {
	switch policy := policy.(type) {
	case *reverseSecurityPolicy:
		waitNatProviderSecurityPolicy(policy.policy)
	case *securityPolicy:
		if policy.dmca.runDone != nil {
			<-policy.dmca.runDone
		}
	}
}

// Called only after the provider's callbacks and detector worker have joined.
// The closed provider can remain referenced by SDK diagnostics without keeping
// its prepaid policy tables reachable after their fixed claim is returned.
func clearNatProviderSecurityPolicy(policy SecurityPolicy) {
	switch policy := policy.(type) {
	case *reverseSecurityPolicy:
		clearNatProviderSecurityPolicy(policy.policy)
	case *securityPolicy:
		for _, shard := range policy.dmca.shards {
			shard.mu.Lock()
			shard.flows = nil
			shard.mu.Unlock()
		}
	}
	stats := policy.Stats()
	stats.stateLock.Lock()
	stats.resultDestinationCounts = nil
	stats.stateLock.Unlock()
}

func (self *RemoteUserNatProvider) memoryBudget() *TransferMemoryBudget {
	return self.retainedMemoryBudget
}

// Saturation has one handoff per generation. It may call Close itself or wait
// for an SDK lock, so Close must not join it. Instead it retains the fixed
// envelope until both teardown and the handoff have finished. Admission is
// under stateLock, before Close can publish sourceLifecycleClosed.
func (self *RemoteUserNatProvider) retainSaturationCallbackWithLock(callback func()) {
	if callback != nil && self.memoryBudget() != nil {
		self.fixedMemoryOwners.Add(1)
	}
}

func (self *RemoteUserNatProvider) runSaturationCallback(callback func()) {
	if self.memoryBudget() != nil {
		defer self.releaseFixedMemoryOwner()
	}
	HandleError(callback)
}

func (self *RemoteUserNatProvider) releaseFixedMemoryOwner() {
	if self.memoryBudget() == nil || self.fixedMemoryOwners.Add(-1) == 0 {
		self.memory.release()
	}
}

// Start an externally captured callback before touching provider-owned maps.
// Close shuts this gate before releasing the fixed graph. Scratch admission
// also bounds simultaneous callback stacks and decoded/grouped packet owners.
func (self *RemoteUserNatProvider) startMemoryOperation(bytes ByteCount) (natMemoryReservation, bool) {
	if self.memoryOperations != nil && !self.memoryOperations.start() {
		return natMemoryReservation{}, false
	}
	memory, admitted := reserveNatMemory(self.memoryBudget(), bytes)
	if !admitted && self.memoryOperations != nil {
		self.memoryOperations.finish()
	}
	return memory, admitted
}

func (self *RemoteUserNatProvider) finishMemoryOperation(memory *natMemoryReservation) {
	memory.release()
	if self.memoryOperations != nil {
		self.memoryOperations.finish()
	}
}

// Ingress ACKs release socket replay owners, so their admission must not
// depend on those owners leaving data-budget capacity. The workspace is a
// prepaid partition of the provider's fixed claim, independent of both data
// admission and synchronous return callbacks. One small frame is decoded and
// dispatched at a time; mixed or large Packs cannot multiply this workspace.
func (self *RemoteUserNatProvider) receiveControlFrames(source TransferPath, frames []*protocol.Frame, peer Peer) {
	if self.ingressControlMemory == nil {
		return
	}
	for _, frame := range frames {
		if frame == nil || len(frame.MessageBytes) > 512 {
			continue
		}
		if source.IsControlSource() {
			if frame.MessageType != protocol.MessageType_TransferNetworkPeersUpdate {
				continue
			}
		} else if frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
			continue
		}
		self.receiveControlFrame(source, frame, peer)
	}
}

func (self *RemoteUserNatProvider) receiveControlFrame(source TransferPath, frame *protocol.Frame, peer Peer) {
	if !self.memoryOperations.start() {
		return
	}
	memory, admitted := reserveNatMemory(self.ingressControlMemory, natProviderControlBytes)
	if !admitted {
		self.memoryOperations.finish()
		return
	}
	defer self.finishMemoryOperation(&memory)
	if source.IsControlSource() {
		self.retireDisconnectedSenders([]*protocol.Frame{frame})
		return
	}
	packet := frame.MessageBytes
	if !frame.Raw {
		var message protocol.IpPacketToProvider
		if err := proto.Unmarshal(frame.MessageBytes, &message); err != nil || message.IpPacket == nil {
			return
		}
		packet = message.IpPacket.PacketBytes
	}
	if !smallNatControlPacket(packet) {
		return
	}
	// Transfer may lend an ACK slice backed by an entire received Pack. The
	// NAT's prepaid control queue must own a small packet, not retain that
	// potentially large parent through a read-only share.
	packet = MessagePoolCopy(packet)
	defer MessagePoolReturn(packet)
	control := protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true, MessageBytes: packet}
	self.clientReceiveAdmitted(source, []*protocol.Frame{&control}, peer)
}

func smallNatControlPacket(packet []byte) bool {
	return len(packet) <= smallPacketPoolSize && natControlPackets([][]byte{packet[:len(packet):len(packet)]})
}

// Retained flow/replay owners can leave enough space for an MTU-sized packet
// but less than the ordinary callback's 24-KiB scratch floor. Without a
// separately admitted workspace, an established flow then drops every input
// before decoding it, even when its socket is ready to drain that input.
// Process one small frame at a time under a prepaid slot. The NAT still must
// reserve the complete queued packet/flow lifetime from the original child;
// this is not uncharged packet capacity and cannot create a flow at a full
// budget. ACKs have a different slot, so data cannot consume their reserve.
func (self *RemoteUserNatProvider) receiveIngressFrames(source TransferPath, frames []*protocol.Frame, peer Peer) {
	if self.ingressMemory == nil || source.IsControlSource() {
		return
	}
	for _, frame := range frames {
		if frame == nil || len(frame.MessageBytes) > packetPoolSize || frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
			continue
		}
		// The ACK-only fallback already handled these. Avoid allocating or
		// contending on the ordinary slot for the common raw control path.
		if frame.Raw && smallNatControlPacket(frame.MessageBytes) {
			continue
		}
		self.receiveIngressFrame(source, frame, peer)
	}
}

// One packet after the other, in the order in which they came, datagrams and TCP
// alike. Each source comes with a worker of its own. Refused only when the
// provider ends.
func (self *RemoteUserNatProvider) awaitIngressSlot(slot *TransferMemoryBudget, bytes ByteCount) (natMemoryReservation, bool) {
	if reserved, waiter := slot.tryReserveOrQueue(bytes); !reserved {
		select {
		case <-waiter.ready:
		case <-self.ctx.Done():
			waiter.abandon()
			return natMemoryReservation{}, false
		}
	}
	return natMemoryReservation{budget: slot, bytes: bytes}, true
}

func (self *RemoteUserNatProvider) receiveIngressFrame(source TransferPath, frame *protocol.Frame, peer Peer) {
	if !self.memoryOperations.start() {
		return
	}
	memory, admitted := self.awaitIngressSlot(self.ingressMemory, natProviderIngressBytes)
	if !admitted {
		self.memoryOperations.finish()
		return
	}
	defer self.finishMemoryOperation(&memory)
	packet := frame.MessageBytes
	if !frame.Raw {
		var message protocol.IpPacketToProvider
		if err := proto.Unmarshal(frame.MessageBytes, &message); err != nil || message.IpPacket == nil {
			return
		}
		packet = message.IpPacket.PacketBytes
	}
	if smallNatControlPacket(packet) {
		return
	}
	// A raw frame may borrow an entire large Pack root. Normalize its owner
	// before the asynchronous NAT handoff; the slot covers two rounded roots
	// plus the ordinary per-frame scratch/metadata bound (at most 30,744 B).
	packet = MessagePoolCopy(packet)
	defer MessagePoolReturn(packet)
	owned := protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true, MessageBytes: packet}
	self.clientReceiveAdmitted(source, []*protocol.Frame{&owned}, peer)
}

// Direct workspace fixtures retain the provider-only reservation entry. Real
// callbacks pass their exact source and originating flow through the entry below.
func (self *RemoteUserNatProvider) startReturnMemoryOperation(packets [][]byte, recovery receiveRecoveryMode) (natMemoryReservation, bool) {
	memory, _, admitted := self.startReturnMemoryOperationForSource(packets, recovery, Id{}, nil)
	return memory, admitted
}

// A terminal reset pins the exact source before scratch admission. This keeps
// source retirement distinct from temporary memory pressure without changing
// the workspace or ownership policy of ordinary return producers. Borrows the
// reset packet; success transfers the memory operation and source lease.
// The reliable packet's operation already holds this source generation, so
// this retain cannot create a new source entry or fail the live-source cap.
// Its map entry remains covered by the provider's prepaid source envelope.
func (self *RemoteUserNatProvider) startTerminalResetMemoryOperation(
	sourceId Id,
	packet []byte,
	target *providerTerminalResetAckTarget,
) (natMemoryReservation, *providerSourceLifecycle, bool) {
	if self.memoryOperations != nil && !self.memoryOperations.start() {
		return natMemoryReservation{}, nil, false
	}
	sourceLifecycle := self.acquireSourceLifecycle(sourceId)
	if sourceLifecycle != nil {
		memory, admitted := reserveNatMemory(self.memoryBudget(), providerPacketOperationBytes([][]byte{packet}))
		if admitted {
			return memory, sourceLifecycle, true
		}
		self.congestionDrops.addReturnQueue(1, ByteCount(len(packet)))
		self.refuseTerminalReset(target, sourceLifecycle)
		self.releaseSourceLifecycle(sourceId, sourceLifecycle)
	}
	if self.memoryOperations != nil {
		self.memoryOperations.finish()
	}
	return natMemoryReservation{}, nil, false
}

// Dedicated TCP producers use the fixed prepaid partition. The memory gate
// protects the wait for a slot, and one exact source lease, taken once the slot
// is held, remains the callback's until its defer, independent of any child
// return item. A nonblocking callback keeps its original immediate scratch
// admission. The two prepaid slots grant in arrival order before a returning
// producer can reserve again, and a producer in line holds no place among the
// provider's sources: however many of them download, those in line leave the
// places to the others, and each gets its turn. The end of the provider or of
// the flow ends the wait and abandons that exact queued or granted slot. A
// terminal verdict ends its source's flows (retireSourceLifecycle), and one
// that comes as the slot is granted refuses the source, whose slot goes on. With
// its slot a producer brings its place if none is free
// (acquireReturnSourceLifecycle), so a download doesn't wait for what others
// send. A refused producer's flow offers the bytes again (runReturnRecovery).
// Borrows packets. Success gives the caller the memory operation and optional
// source lease; release the source before finishing the memory operation.
func (self *RemoteUserNatProvider) startReturnMemoryOperationForSource(
	packets [][]byte,
	recovery receiveRecoveryMode,
	sourceId Id,
	flowCtx context.Context,
) (natMemoryReservation, *providerSourceLifecycle, bool) {
	return self.startReturnMemoryOperationForSourceWithWorkspace(packets, recovery, sourceId, flowCtx, nil)
}

// Larger batches bring an exclusive witness for the extra 32 KiB already
// reserved by their socket flow. Every producer still takes one equal 32-KiB
// provider slot, preserving two-source concurrency and existing waiter order.
// The caller returns the witness only after the complete callback operation.
func (self *RemoteUserNatProvider) startReturnMemoryOperationForSourceWithWorkspace(
	packets [][]byte,
	recovery receiveRecoveryMode,
	sourceId Id,
	flowCtx context.Context,
	batchWorkspace *tcpReturnBatchWorkspace,
) (natMemoryReservation, *providerSourceLifecycle, bool) {
	if self.tcpReturnMemory == nil || !recovery.waitsForProviderReturnAdmission() {
		memory, admitted := self.startMemoryOperation(providerPacketOperationBytes(packets))
		return memory, nil, admitted
	}
	maximumPacketBytes := kib(8)
	maximumOperationBytes := natProviderTcpReturnSlotBytes
	if self.localUserNat.settings.TcpBufferSettings.MemoryColdWriteBatchSize < len(packets) {
		if batchWorkspace == nil || batchWorkspace.maximumBatch < len(packets) ||
			!batchWorkspace.inUse.Load() || batchWorkspace.ctx != flowCtx ||
			batchWorkspace.ctx.Err() != nil {
			return natMemoryReservation{}, nil, false
		}
		// The added flow scratch pays for legacy wrapping and larger callback
		// descriptors. The bounded packet roots fit the other 32 KiB; their
		// original owners remain charged to the flow's queue/held-root claim.
		maximumPacketBytes = natProviderTcpReturnSlotBytes
		maximumOperationBytes = 2 * natProviderTcpReturnSlotBytes
	}
	bytes := ByteCount(0)
	for _, packet := range packets {
		bytes += natPacketMemoryByteCount(packet)
	}
	if bytes > maximumPacketBytes ||
		providerPacketOperationBytes(packets) > maximumOperationBytes ||
		self.ctx.Err() != nil ||
		flowCtx != nil && flowCtx.Err() != nil || !self.memoryOperations.start() {
		return natMemoryReservation{}, nil, false
	}
	var flowDone <-chan struct{}
	if flowCtx != nil {
		flowDone = flowCtx.Done()
	}
	ownersCanceled := func() bool {
		return self.ctx.Err() != nil || flowCtx != nil && flowCtx.Err() != nil
	}
	if reserved, waiter := self.tcpReturnMemory.tryReserveOrQueue(natProviderTcpReturnSlotBytes); !reserved {
		// while the returns before it wait for room, its source does too
		if sourceId != (Id{}) {
			self.client.returnTurnWaitChanged(sourceId, true)
		}
		select {
		case <-self.ctx.Done():
		case <-flowDone:
		case <-waiter.ready:
			if self.afterReturnMemoryGrantForTest != nil {
				self.afterReturnMemoryGrantForTest()
			}
		}
		if sourceId != (Id{}) {
			self.client.returnTurnWaitChanged(sourceId, false)
		}
		// A closed ready channel owns real bytes, even if cancellation won
		// the select. Abandon returns a grant or removes the queued waiter.
		if ownersCanceled() {
			waiter.abandon()
			self.memoryOperations.finish()
			return natMemoryReservation{}, nil, false
		}
	}
	memory := natMemoryReservation{budget: self.tcpReturnMemory, bytes: natProviderTcpReturnSlotBytes}
	var sourceLifecycle *providerSourceLifecycle
	if sourceId != (Id{}) {
		sourceLifecycle = self.acquireReturnSourceLifecycle(sourceId)
	}
	// An immediate grant also races cancellation; do not pass a retired
	// source/flow into the callback just because its workspace was free.
	if sourceId != (Id{}) && sourceLifecycle == nil || ownersCanceled() {
		self.releaseSourceLifecycle(sourceId, sourceLifecycle)
		memory.release()
		self.memoryOperations.finish()
		return natMemoryReservation{}, nil, false
	}
	return memory, sourceLifecycle, true
}

func providerPacketOperationBytes(packets [][]byte) ByteCount {
	bytes := natProviderPacketOperationFixedBytes
	for _, packet := range packets {
		bytes = addReceiveQueueByteCount(bytes, natPacketMemoryByteCount(packet)+natProviderPacketOperationPerPacketBytes)
	}
	return bytes
}

func providerFrameOperationBytes(frames []*protocol.Frame) ByteCount {
	bytes := kib(24)
	for _, frame := range frames {
		if frame != nil {
			// Legacy protobuf decoding and the owned packet copy can coexist.
			root := retainedMessageCapacity(ByteCount(len(frame.MessageBytes)))
			bytes = addReceiveQueueByteCount(bytes, root+root+2048)
		}
	}
	return bytes
}

func (self *RemoteUserNatProvider) takeReturnItemForPackets(packets [][]byte, recovery receiveRecoveryMode) *providerReturnItem {
	if self.tcpReturnMemory != nil && recovery.waitsForProviderReturnAdmission() {
		// Synchronous item lifetime is nested within its prepaid callback slot.
		return self.takeReturnItem()
	}
	bytes := ByteCount(512 + 48*len(packets))
	for _, packet := range packets {
		bytes = addReceiveQueueByteCount(bytes, natPacketMemoryByteCount(packet))
	}
	memory, admitted := reserveNatMemory(self.memoryBudget(), bytes)
	if !admitted {
		return nil
	}
	item := self.takeReturnItem()
	item.memory = memory
	return item
}

// Async diagnostic work has its own admitted lifetime, not the callback's.
func (self *RemoteUserNatProvider) startMemoryWorker(run func()) bool {
	memory, admitted := self.startMemoryOperation(kib(8))
	if !admitted {
		return false
	}
	go HandleError(func() {
		defer self.finishMemoryOperation(&memory)
		run()
	})
	return true
}

type providerStatsSubscription struct {
	memory      natMemoryReservation
	gate        *lifecycleAdmission
	releaseOnce sync.Once
}

func (self *providerStatsSubscription) releaseIfDone() {
	select {
	case <-self.gate.Done():
		self.releaseOnce.Do(func() { self.memory.release() })
	default:
	}
}

func (self *providerStatsSubscription) close() {
	self.gate.close()
	self.releaseIfDone()
}

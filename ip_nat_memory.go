package connect

import (
	"cmp"
	"context"
	"errors"
	"sync/atomic"
	"unsafe"

	"github.com/urnetwork/connect/protocol"
)

var ErrNatMemoryBudget = errors.New("local NAT retained memory budget is full")

// A reservation follows the retained owner, not its queue membership. Copies
// transfer ownership; exactly one copy may release it.
type natMemoryReservation struct {
	budget *TransferMemoryBudget
	bytes  ByteCount
}

func reserveNatMemory(budget *TransferMemoryBudget, bytes ByteCount) (natMemoryReservation, bool) {
	if budget == nil {
		return natMemoryReservation{}, true
	}
	if !budget.TryReserve(bytes) {
		return natMemoryReservation{}, false
	}
	return natMemoryReservation{budget: budget, bytes: bytes}, true
}

// A flow's lifetime claim: as reserveNatMemory, but only when the ledger
// keeps room free after it: natFlowProgressByteCount, room for two flows'
// working sets, and a nat's own natFlowDataRoomBytes. A flow's claim is held
// for its life, idle or not, and the packets an established flow moves are
// charged only while it holds them (a chunk the socket reader builds, an
// upload until it is written), so claims that took the ledger's last room left
// every admitted flow unable to move a byte: at the iOS 32/32 nat ledger 17 TCP
// flows were admitted with 2,393 bytes free and none of them got any data back
// (owner 2026-12-19: count all, limit the big, received data and local nat TCP
// flows each always leaving room for one flow to make progress). With room for
// one working set, connections that
// all sent at once took turns at it, and the last waited out their senders'
// retransmission backoff: at the iOS ledger plus 10,000 bytes 12 of 17 finish
// their exchange by 3.6 s and the last at 21 s; with room for two, 16 are
// admitted and all finish by 0.6 s (owner 2026-12-19: double the room). The
// room is shared and no claim takes it: a flow's reader takes its next chunk's
// packets and replay copy together, waiting for them in the ledger's order
// with nothing held, at first for its cold batch and then for one packet's
// chunk (TcpSequence.awaitReturnChunk, tcpReturnReadQueue.reserveChunk), an
// upload batch takes as many of its packets as it has room for and drops the
// rest for their senders to resend (natSendPacketBatchAdmittableCount), and
// each gives its room back as its callback returns, its source acknowledges
// or its upstream takes it, none of which waits for the ledger, so some flow
// always moves. A reader that held its packets while it waited for the source's
// window, or for its replay copy, kept the room from every other flow: two
// flows whose apps stopped reading held it for as long as they liked, and the
// responses of every other flow on the ledger stopped.
func reserveNatFlowMemory(budget *TransferMemoryBudget, bytes ByteCount, room natFlowRoom) (natMemoryReservation, bool) {
	if budget == nil {
		return natMemoryReservation{}, true
	}
	if !budget.tryReserveLeavingOwn(bytes, room.progressByteCount, room.dataByteCount) {
		return natMemoryReservation{}, false
	}
	return natMemoryReservation{budget: budget, bytes: bytes}, true
}

// Whether reserveNatFlowMemory has room for the claim now, by a look that takes
// no lock.
func natFlowMemoryFits(budget *TransferMemoryBudget, bytes ByteCount, room natFlowRoom) bool {
	if budget == nil {
		return true
	}
	own := budget.liveTotalByteCount() - budget.usedByteCount.Load() - budget.quotaByteCount.Load()
	return bytes+room.progressByteCount <= budget.Available() && bytes+room.ledgerByteCount() <= own
}

// The mtu of a nat's TCP flows, 0 without their settings.
func natTcpMtu(settings *LocalUserNatSettings) int {
	if settings == nil || settings.TcpBufferSettings == nil {
		return 0
	}
	return settings.TcpBufferSettings.Mtu
}

// The room a reader's first return chunk takes when the nat ledger funds it at
// once (tcpReturnReadQueue.reserveChunk): the packets of its cold batch
// (natMemoryBatchCount, a TCP flow's MemoryColdWriteBatchSize by default),
// each a packet root of the mtu (natTcpReturnPacketChargeByteCount), the
// replay copy of their payload, at most the mtu less an ipv4 and a tcp header
// a packet (returnChunkChargeByteCount, ConnectionState.natPacketizationByteLimit),
// and its flow's first chunk rows (planReturnChunkWithLock), at either ip
// version (TestNatReturnChunkRoomFundsAReadersWholeChunk). A reader whose flow
// holds more chunks needs more rows, and its source's acknowledgements of
// those chunks give back more than they take.
func natReturnChunkByteCount(mtu int) ByteCount {
	mtu = max(1, mtu)
	payloadByteCount := natMemoryBatchCount * max(1, mtu-Ipv4HeaderSizeWithoutExtensions-TcpHeaderSizeWithoutExtensions)
	return ByteCount(natMemoryBatchCount)*retainedMessageCapacity(ByteCount(mtu)) +
		returnChunkChargeByteCount(payloadByteCount) +
		ByteCount(tcpReturnChunkFirstRowCount)*ByteCount(unsafe.Sizeof(tcpReturnChunk{}))
}

// A client's returns leave the other clients of the nat this part of what they hold
// (newNatClientReturnBudget).
const natClientReturnLeaveDivisor = 8

// The part of a nat's ledger for what is returned to one client, by all its TCP
// flows together. It leaves the others at least one packet of the mtu, as a provider
// takes it (providerReliablePacket.takeNatMemory). Nil without a ledger.
func newNatClientReturnBudget(settings *TcpBufferSettings) *TransferMemoryBudget {
	if settings.MemoryBudget == nil {
		return nil
	}
	uploadByteCount := providerReliablePacketByteCount + natTcpReturnPacketChargeByteCount(settings) + natPacketMemoryByteCount(nil)
	return newTransferMemoryBudgetLeavingWithParent(natClientReturnLeaveDivisor, uploadByteCount, settings.MemoryBudget)
}

// The bytes of one flow's uploads charged to its nat's ledger, from their
// admission until the flow's upstream or socket takes them (owner 2026-12-21:
// keep a return chunk free, a flow's first upload exempt). A flow that has
// none on its way to the upstream may take the ledger's last room with its
// next upload, so a request at the ledger's edge goes through
// (TestNatProviderMemoryTcpRequestProgressWithIngressHeadroom, 7,000 bytes
// free). What a TCP flow holds behind a missing segment is not on its way: it
// waits for that segment, which is therefore the flow's next upload and may
// take the last room, while a segment behind the gap never may
// (TcpSequence.isNextUpload). It is spare besides (holdSpare): the flow keeps
// it only while a return chunk is free, and its source, which has no
// acknowledgement of it, sends again what the flow dropped. Any other upload
// is taken only when the ledger keeps a reader's whole return chunk free after
// it (natReturnChunkByteCount); else the upload is refused, dropped for its
// sender to resend or, on provider reliable ingress, waiting for the ledger
// holding none of it, as a TCP sender backs off. An upstream that stops
// reading keeps its flow's uploads until the flow's write timeout
// (TcpBufferSettings.WriteTimeout, 60 s by default); when they could take the
// ledger's last room, one such flow held 9,904 bytes of a 14,136-byte progress
// room and no other flow got a byte back. Now it holds one upload. The chunk
// is the ledger's, not a flow's: a reader's chunk goes back as its callback
// returns and its source acknowledges it, none of which waits for the ledger,
// so one chunk's room serves every flow's downloads in turn. A nat's batches
// of packets are charged only until its send shard hands them to their flows,
// and are not counted here.
type natFlowUploads struct {
	byteCount atomic.Int64
	// those of them that wait behind a missing segment
	gapByteCount atomic.Int64
}

// Reserves an upload's bytes on budget and counts them in the flow's uploads,
// only when the ledger keeps leaveByteCount free after them.
func (self *natFlowUploads) reserve(budget *TransferMemoryBudget, bytes ByteCount, leaveByteCount ByteCount) (natMemoryReservation, bool) {
	if budget == nil {
		return natMemoryReservation{}, true
	}
	self.byteCount.Add(bytes)
	if !budget.tryReserveLeaving(bytes, leaveByteCount) {
		self.byteCount.Add(-bytes)
		return natMemoryReservation{}, false
	}
	return natMemoryReservation{budget: budget, bytes: bytes}, true
}

// Counts an upload the ledger already charged in the flow's uploads: a
// charge taken before the flow was known, such as a SYN's or a datagram's, or
// a provider's packet credit. False, counting nothing, when uploads of the
// flow are on their way and the ledger has no return chunk at mtu free beside
// it.
func (self *natFlowUploads) hold(memory natMemoryReservation, mtu int) bool {
	if memory.budget == nil || memory.bytes <= 0 {
		return true
	}
	if self.gapByteCount.Load() < self.byteCount.Add(memory.bytes)-memory.bytes && memory.budget.Available() < natReturnChunkByteCount(mtu) {
		self.byteCount.Add(-memory.bytes)
		return false
	}
	return true
}

// Whether uploads of the flow are on their way to the upstream.
func (self *natFlowUploads) onTheirWay() bool {
	return self.gapByteCount.Load() < self.byteCount.Load()
}

// Counts bytes of the flow's uploads that now wait behind a missing segment,
// or, negative, that no longer do. Nil counts nothing.
func (self *natFlowUploads) addBehindGap(bytes ByteCount) {
	if self != nil {
		self.gapByteCount.Add(bytes)
	}
}

// Uncounts bytes of the flow's uploads whose charge is released. Nil counts
// nothing.
func (self *natFlowUploads) release(bytes ByteCount) {
	if self != nil && 0 < bytes {
		self.byteCount.Add(-bytes)
	}
}

// What the flows of one nat leave its ledger free for their data beside the
// progress room (natFlowRoom). With the progress room alone, the last flows
// admitted leave all of them little to move data with: at the iOS ledger with
// two nats, 13 flows that download at once got 1.3 to 1.8 Mbps together, and 15
// that leave this room 10.9 to 12.7. Until 2026-12-24 a nat reserved as much
// for its fragments (natFragmentMemory), which kept it from flows and data
// alike, so a ledger with one nat admits as many flows as it did.
const natFlowDataRoomBytes ByteCount = 144 * 1024

// What a ledger keeps free after a flow's lifetime claim (reserveNatFlowMemory).
type natFlowRoom struct {
	// for flows to move data at all, in the ledger and its parents
	// (natFlowProgressByteCount)
	progressByteCount ByteCount
	// for them to move it well, in the ledger alone (natFlowDataRoomBytes). Its
	// parents need not have it: beside a full device root a new flow is
	// admitted as before.
	dataByteCount ByteCount
}

// What the flow's own ledger keeps free in all.
func (r natFlowRoom) ledgerByteCount() ByteCount {
	return r.progressByteCount + r.dataByteCount
}

// The ledger a flow's lifetime claim is taken from: the flows' own
// (LocalUserNatSettings.FlowMemoryBudget), or without one the nat's.
func (s *UdpBufferSettings) flowLedger() *TransferMemoryBudget {
	return cmp.Or(s.flowMemoryBudget, s.MemoryBudget)
}

func (s *TcpBufferSettings) flowLedger() *TransferMemoryBudget {
	return cmp.Or(s.flowMemoryBudget, s.MemoryBudget)
}

func (s *IcmpBufferSettings) flowLedger() *TransferMemoryBudget {
	return cmp.Or(s.flowMemoryBudget, s.MemoryBudget)
}

func (s *UdpBufferSettings) flowRoom() natFlowRoom {
	return natFlowRoom{progressByteCount: natFlowProgressByteCount(s.Mtu), dataByteCount: s.flowDataRoomByteCount}
}

func (s *TcpBufferSettings) flowRoom() natFlowRoom {
	return natFlowRoom{progressByteCount: natFlowProgressByteCount(s.Mtu), dataByteCount: s.flowDataRoomByteCount}
}

func (s *IcmpBufferSettings) flowRoom() natFlowRoom {
	return natFlowRoom{progressByteCount: natFlowProgressByteCount(s.Mtu), dataByteCount: s.flowDataRoomByteCount}
}

// How many flows' working sets the room a nat ledger keeps free beside its
// flows' lifetime claims holds (reserveNatFlowMemory, owner 2026-12-19:
// double the room).
const natFlowProgressWorkingSetCount = 2

// The room a nat ledger keeps free beside its flows' lifetime claims, so
// flows can always move data (reserveNatFlowMemory):
// natFlowProgressWorkingSetCount working sets, each a chunk of returned
// packets at the cold batch (natMemoryBatchCount, a TCP flow's
// MemoryColdWriteBatchSize by default), each a packet root of the flow's mtu
// (natTcpReturnPacketChargeByteCount), and one upload packet of the mtu as
// the nat admits a batch of one: SendPacketBatch's list (128 bytes and 24 a
// packet), the batch's queue (256 bytes and 64 a packet,
// reserveSendPacketsMemory) and the packet (natPacketMemoryByteCount). A
// working set does not count its chunk's replay copy, so the room is at least
// a whole chunk with its replay copy (natReturnChunkByteCount) beside an
// upload packet at its most, its batch with the packet's charge in its flow
// (TcpBuffer.tcpSendWithOwner): at mtus of 169 to 256 bytes, whose cold
// batch's payload takes a larger pool class than its packets, the working
// sets fell short of them. It holds three chunks of one packet too
// (TestNatFlowProgressRoomFundsReturnChunksWithTheirReplayCopies).
func natFlowProgressByteCount(mtu int) ByteCount {
	packetByteCount := retainedMessageCapacity(ByteCount(max(1, mtu)))
	uploadByteCount := 128 + 24 + 256 + 64 + packetByteCount + natPacketMemoryByteCount(nil)
	workingSetsByteCount := natFlowProgressWorkingSetCount * (ByteCount(natMemoryBatchCount)*packetByteCount + uploadByteCount)
	// the packet's charge in its flow, taken while its batch holds it
	flowPacketByteCount := packetByteCount + natPacketMemoryByteCount(nil)
	return max(workingSetsByteCount, natReturnChunkByteCount(mtu)+uploadByteCount+flowPacketByteCount)
}

// A fixed claim on a nat ledger, held for its owner's life: a nat's
// (natMemoryFixedBytes), a provider's (natProviderMemoryByteCount) or a
// provider's stats registration. Like a flow's lifetime claim
// (reserveNatFlowMemory) it is admitted only when the ledger keeps the flows'
// progress room free after it, the room at the largest mtu a bounded nat
// gives a flow (boundedNatMemorySettings). So a nat, provider or registration
// created under pressure is refused until room returns, instead of taking the
// room the ledger's flows need to move data (owner 2026-12-21). Its
// constructor returns ErrNatMemoryBudget, and a bounded host retries on the
// ledger's CapacityNotify.
func reserveNatFixedMemory(budget *TransferMemoryBudget, bytes ByteCount) (natMemoryReservation, bool) {
	return reserveNatFlowMemory(budget, bytes, natFlowRoom{progressByteCount: NatFixedClaimProgressByteCount()})
}

// NatFixedClaimProgressByteCount is the room a nat ledger keeps free after a
// fixed claim (reserveNatFixedMemory): a nat's, a provider's or a provider's
// stats registration is admitted only when this many bytes stay free after
// it. It is the flows' progress room at the largest mtu a bounded nat gives a
// flow, the same on every platform. A host that sizes a ledger for these
// claims adds it once.
func NatFixedClaimProgressByteCount() ByteCount {
	return natFlowProgressByteCount(DefaultTunnelMtu)
}

// NatFlowDataRoomByteCount is what a new flow leaves its nat's ledger free for
// the data of those open (natFlowDataRoomBytes), beside the room that lets them
// move data at all. It is the same on every platform.
func NatFlowDataRoomByteCount() ByteCount {
	return natFlowDataRoomBytes
}

// grow adds bytes to an owner's claim on the same ledger; false, changing
// nothing, when the ledger refuses them. True without a ledger, or for no
// bytes.
func (r *natMemoryReservation) grow(bytes ByteCount) bool {
	if r.budget == nil || bytes <= 0 {
		return true
	}
	if !r.budget.TryReserve(bytes) {
		return false
	}
	r.bytes += bytes
	return true
}

// As grow, for a flow's lifetime claim: only when the ledger keeps room free
// after it (reserveNatFlowMemory).
func (r *natMemoryReservation) growLeaving(bytes ByteCount, room natFlowRoom) bool {
	if r.budget == nil || bytes <= 0 {
		return true
	}
	if !r.budget.tryReserveLeavingOwn(bytes, room.progressByteCount, room.dataByteCount) {
		return false
	}
	r.bytes += bytes
	return true
}

func (r *natMemoryReservation) release() {
	if r.budget != nil {
		budget, bytes := r.budget, r.bytes
		*r = natMemoryReservation{}
		budget.Release(bytes)
	}
}

// split hands part of an already charged owner to its downstream packet.
// It changes neither a root counter nor its admission ceiling. The caller
// exclusively owns r; the returned value has exactly one release owner.
func (r *natMemoryReservation) split(bytes ByteCount) (natMemoryReservation, bool) {
	if bytes < 0 {
		return natMemoryReservation{}, false
	}
	if r.budget == nil {
		return natMemoryReservation{}, true
	}
	if r.bytes < bytes {
		return natMemoryReservation{}, false
	}
	part := natMemoryReservation{budget: r.budget, bytes: bytes}
	r.bytes -= bytes
	if r.bytes == 0 {
		*r = natMemoryReservation{}
	}
	return part, true
}

func (r *natMemoryReservation) moveTo(target *TransferMemoryBudget) bool {
	if r.budget == nil || target == nil {
		return r.budget == target
	}
	if !r.budget.tryMoveReservation(target, r.bytes) {
		return false
	}
	r.budget = target
	return true
}

func natPacketMemoryByteCount(packet []byte) ByteCount {
	return ByteCount(cap(packet)) + ByteCount(unsafe.Sizeof(TcpSendItem{})) + 128
}

const (
	natMemoryFragmentBytes = 16 * 1024
	natMemoryReadBytes     = 4 * 1024
	natMemoryBatchCount    = 2
	// How many sends wait for the nat's worker, each counted in the nat's ledger
	// while it waits. A call comes through beside a dozen downloads.
	natMemoryQueueCount = 96
)

// Fixed ledger, held for the nat's life: 64 KiB shared maps/channel backing,
// readiness buffers/workers and callback metadata, the two fragment caches'
// maps among them; 32 KiB allocator slack. Packet owners in dispatch and flow
// queues are separately admitted, never multiplied into a guessed per-flow
// count, and fragments are counted while the nat holds them
// (natFragmentMemory). The strict profile has one send shard.
const natMemoryFixedBytes ByteCount = 96 * 1024

// The most a nat's fragments and the packet rebuilt from them hold at once. The
// two 16-KiB fragment caches full of small packets, with their entries, hold 71
// KiB, and a packet rebuilt meanwhile 12 KiB more
// (TestNatKeepsAndCountsTheFragmentsOfEachWayIn). Fragments in smaller buffers,
// which only an embedder that brings its own can send, take more for their
// entries: past this their datagram is dropped
// (TestNatGoesOnAfterMoreSmallFragmentsThanItKeeps).
const natFragmentMemoryBytes ByteCount = 96 * 1024

const (
	// One held fragment beside its packet's backing: its row in its datagram's
	// list, 48 bytes, at the list's growth with the old and the new backing
	// live, and the pool's and the allocator's rounding.
	natFragmentRowBytes ByteCount = 256
	// One datagram with a held fragment: its record, about 100 bytes, and its
	// allocator rounding.
	natFragmentDatagramBytes ByteCount = 256
)

// What one bounded nat's fragments hold, counted in its ledger while its caches
// hold them (TransferMemoryBudget.Count), and a rebuilt packet until its flow
// has taken it. Until 2026-12-24 the nat reserved 144 KiB for its fragments for
// its life, though most nats hold none most of the time, so on a device cut to
// its smallest transfer root the two nats kept 288 KiB of it from the data the
// device received.
//
// Only the nat's one send shard uses it. A nil receiver, an unbudgeted nat's,
// counts nothing.
type natFragmentMemory struct {
	budget    *TransferMemoryBudget
	byteCount ByteCount
	// the rebuilt packet the shard is handing to its flow
	rebuiltByteCount ByteCount
}

// Counts byteCount more; false, counting nothing, past natFragmentMemoryBytes.
func (self *natFragmentMemory) hold(byteCount ByteCount) bool {
	if self == nil {
		return true
	}
	if natFragmentMemoryBytes < self.byteCount+byteCount {
		return false
	}
	self.byteCount += byteCount
	self.budget.Count(byteCount)
	return true
}

func (self *natFragmentMemory) release(byteCount ByteCount) {
	if self == nil {
		return
	}
	self.byteCount -= byteCount
	self.budget.Uncount(byteCount)
}

// Counts the packet a complete datagram is rebuilt into, until releaseRebuilt.
func (self *natFragmentMemory) holdRebuilt(packetByteCount int) bool {
	if self == nil {
		return true
	}
	byteCount := retainedMessageCapacity(ByteCount(packetByteCount))
	if !self.hold(byteCount) {
		return false
	}
	self.rebuiltByteCount += byteCount
	return true
}

// The rebuilt packet was handed on, to a flow that charges it, or dropped.
func (self *natFragmentMemory) releaseRebuilt() {
	if self == nil || self.rebuiltByteCount == 0 {
		return
	}
	self.release(self.rebuiltByteCount)
	self.rebuiltByteCount = 0
}

// A small, explicit working set for byte-budgeted NATs. Flow counts remain
// secondary FD safeguards; they cannot override exact byte admission. Larger
// unbudgeted provider/server profiles are unchanged.
func boundedNatMemorySettings(settings *LocalUserNatSettings) *LocalUserNatSettings {
	if settings.MemoryBudget == nil {
		return settings
	}
	copy := *settings
	copy.SendShardCount = 1
	copy.SequenceBufferSize = min(max(1, copy.SequenceBufferSize), natMemoryQueueCount)
	flowDataRoomByteCount := natFlowDataRoomBytes
	if copy.FlowMemoryBudget != nil {
		// no data in the flows' own ledger
		flowDataRoomByteCount = 0
	}
	udp := *copy.UdpBufferSettings
	udp.MemoryBudget = copy.MemoryBudget
	udp.flowMemoryBudget, udp.flowDataRoomByteCount = copy.FlowMemoryBudget, flowDataRoomByteCount
	udp.SequenceBufferSize = min(max(1, udp.SequenceBufferSize), 16)
	udp.WriteBatchSize = min(max(1, udp.WriteBatchSize), natMemoryBatchCount)
	udp.ReadBufferByteCount = min(max(1, udp.ReadBufferByteCount), natMemoryReadBytes)
	udp.ReceiveShardCount = min(max(1, udp.ReceiveShardCount), 2)
	udp.SocketReadShardCount = min(max(0, udp.SocketReadShardCount), 2)
	udp.Mtu = min(max(1, udp.Mtu), DefaultTunnelMtu)
	copy.UdpBufferSettings = &udp
	tcp := *copy.TcpBufferSettings
	tcp.MemoryBudget = copy.MemoryBudget
	tcp.flowMemoryBudget, tcp.flowDataRoomByteCount = copy.FlowMemoryBudget, flowDataRoomByteCount
	tcp.ReturnQueueBudget = copy.MemoryBudget
	tcp.SequenceBufferSize = min(max(1, tcp.SequenceBufferSize), 16)
	tcp.ReadBufferByteCount = min(max(1, tcp.ReadBufferByteCount), natMemoryReadBytes)
	tcp.Mtu = min(max(1, tcp.Mtu), DefaultTunnelMtu)
	copy.TcpBufferSettings = boundedNatTcpMemorySettings(&tcp, copy.MemoryBudget)
	icmp := *copy.IcmpBufferSettings
	icmp.MemoryBudget = copy.MemoryBudget
	icmp.flowMemoryBudget, icmp.flowDataRoomByteCount = copy.FlowMemoryBudget, flowDataRoomByteCount
	icmp.SequenceBufferSize = min(max(1, icmp.SequenceBufferSize), 8)
	icmp.ReadBufferByteCount = min(max(1, icmp.ReadBufferByteCount), natMemoryReadBytes)
	icmp.OutstandingLimit = min(max(1, icmp.OutstandingLimit), 2)
	icmp.Mtu = min(max(1, icmp.Mtu), DefaultTunnelMtu)
	copy.IcmpBufferSettings = &icmp
	return &copy
}

// The NAT and direct TCP buffer constructors share the same owned policy.
// Return an already-normalized instance unchanged so its sequence and NAT keep
// the exact settings identity; all normalization changes are made on a copy.
func boundedNatTcpMemorySettings(settings *TcpBufferSettings, budget *TransferMemoryBudget) *TcpBufferSettings {
	if budget == nil {
		return settings
	}
	tcp := *settings
	packetBytes := retainedMessageCapacity(ByteCount(max(1, tcp.Mtu))) + natPacketMemoryByteCount(nil)
	// The cold operation owns only one provider slot: keep both the existing
	// packet-root envelope and the complete wrapping/descriptor row inside it.
	tcp.MemoryColdWriteBatchSize = min(max(1, tcp.MemoryColdWriteBatchSize),
		max(1, tcp.WriteBatchSize), max(1, tcp.SequenceBufferSize),
		int(kib(8)/packetBytes),
		int((natProviderTcpReturnSlotBytes-natProviderPacketOperationFixedBytes)/
			(packetBytes+natProviderPacketOperationPerPacketBytes)))
	tcp.MemoryColdWriteBatchSize = max(1, tcp.MemoryColdWriteBatchSize)
	maximum := tcp.MemoryWriteBatchSize
	if maximum <= 0 {
		maximum = tcp.MemoryColdWriteBatchSize
	}
	// The hot operation owns one provider slot plus the separately funded
	// equal-sized flow workspace. Descriptor capacity is already in the
	// sequence's existing per-slot metadata claim. No count is a global policy.
	maximum = min(maximum, max(1, tcp.SequenceBufferSize),
		int(natProviderTcpReturnSlotBytes/packetBytes),
		int((2*natProviderTcpReturnSlotBytes-natProviderPacketOperationFixedBytes)/
			(packetBytes+natProviderPacketOperationPerPacketBytes)))
	tcp.WriteBatchSize = min(max(1, tcp.WriteBatchSize), max(1, maximum))
	tcp.MemoryColdWriteBatchSize = min(tcp.MemoryColdWriteBatchSize, tcp.WriteBatchSize)
	if tcp.WriteBatchSize == settings.WriteBatchSize &&
		tcp.MemoryColdWriteBatchSize == settings.MemoryColdWriteBatchSize {
		return settings
	}
	return &tcp
}

// An established flow's lifetime claim, reserved before the flow is indexed
// and held until it ends: what it holds idle. Its own state
// (FlowMemoryByteCount), its goroutines' stacks (FlowStackByteCount), its
// socket read buffer, which its reader keeps for the flow's life and blocks
// in, its queues' slots, 128 bytes a sequence buffer slot, and its recovery
// flight's cursor. With them, three regenerable controls (a SYN-ACK, a pure
// ACK, a replay or persist probe, a FIN or a reset), which its run or
// reader, its ack worker and its recovery worker each build one at a time:
// they are prepaid, so recovery never waits for the ledger, since a replay
// and its acknowledgement are what free it. The packets the flow returns are
// its working set, each charged only while the flow holds it
// (natTcpReturnPacketChargeByteCount); upload packet roots and return chunks
// are charged separately for their complete lifetime.
func natTcpFlowMemoryByteCount(s *TcpBufferSettings) ByteCount {
	s = boundedNatTcpMemorySettings(s, s.MemoryBudget)
	return max(0, s.FlowMemoryByteCount) + max(0, s.FlowStackByteCount) +
		ByteCount(unsafe.Sizeof(tcpReturnRecoveryFlight{})) + ByteCount(s.ReadBufferByteCount) +
		ByteCount(s.SequenceBufferSize)*128 +
		3*retainedMessageCapacity(ByteCount(s.Mtu))
}

// What each data packet a flow returns is charged, from before its reader
// builds it until its callback returns: its pool root. The reader reserves a
// chunk's packets with the chunk's replay copy before it builds them, as many
// as the chunk's bytes need up to its cold batch
// (tcpReturnReadQueue.reserveChunk), waiting for the ledger on its own
// goroutine with nothing held.
func natTcpReturnPacketChargeByteCount(s *TcpBufferSettings) ByteCount {
	return retainedMessageCapacity(ByteCount(s.Mtu))
}

// The packets at s's write batch: the configured producer slots, one queued
// batch and one callback-held batch.
func natTcpReturnPacketsByteCount(s *TcpBufferSettings) ByteCount {
	packets := s.MemoryColdWriteBatchSize + min(s.SequenceBufferSize, max(1, s.WriteBatchSize)) + s.WriteBatchSize
	return ByteCount(packets) * natTcpReturnPacketChargeByteCount(s)
}

// The most a flow holds: its lifetime claim, its packets at its hot write
// batch and its callback workspace.
func natTcpFundedFlowMemoryByteCount(s *TcpBufferSettings) ByteCount {
	s = boundedNatTcpMemorySettings(s, s.MemoryBudget)
	return natTcpFlowMemoryByteCount(s) + natTcpReturnBatchWorkspaceByteCount(s) + natTcpReturnPacketsByteCount(s)
}

// A larger callback borrows an exclusive witness after its read queue has
// reserved the workspace's claim. Equal 32-KiB provider slots and
// independently regenerable controls retain their original ownership.
type tcpReturnBatchWorkspace struct {
	ctx            context.Context
	incrementBytes ByteCount
	maximumBatch   int
	funded         atomic.Bool
	inUse          atomic.Bool
}

// The fixed-cap8 comparator includes this scratch in its funded-flow total.
// The adaptive queue reserves it before it admits any root beyond the
// configured cold count or publishes a larger callback; the roots themselves
// are charged each as the reader builds them.
func natTcpReturnBatchWorkspaceByteCount(settings *TcpBufferSettings) ByteCount {
	if settings.MemoryBudget != nil && settings.MemoryColdWriteBatchSize < settings.WriteBatchSize {
		return natProviderTcpReturnSlotBytes
	}
	return 0
}

// A cold constructor publishes identity only. The queue may publish funded
// permission after exact incremental admission; cancellation forbids borrow.
func newTcpReturnBatchWorkspace(ctx context.Context, settings *TcpBufferSettings) *tcpReturnBatchWorkspace {
	settings = boundedNatTcpMemorySettings(settings, settings.MemoryBudget)
	if natTcpReturnBatchWorkspaceByteCount(settings) == 0 {
		return nil
	}
	// the packets of a larger batch are charged each, as they are built
	return &tcpReturnBatchWorkspace{ctx: ctx, maximumBatch: settings.WriteBatchSize,
		incrementBytes: natTcpReturnBatchWorkspaceByteCount(settings)}
}

// Borrowing does not release or move the queue's incremental reservation.
// Only callback return permits the queue to consider demotion.
func (self *tcpReturnBatchWorkspace) acquire() bool {
	if self == nil || !self.funded.Load() || self.ctx.Err() != nil || !self.inUse.CompareAndSwap(false, true) {
		return false
	}
	if self.ctx.Err() != nil {
		self.inUse.Store(false)
		return false
	}
	return true
}

// The original callback is the only owner allowed to end a successful borrow.
func (self *tcpReturnBatchWorkspace) release() {
	if !self.inUse.CompareAndSwap(true, false) {
		panic("TCP return workspace released without its callback owner")
	}
}

// A protocol packet carries no application bytes. Count and existing flow
// limits own its lifetime; no DATA credit or separate byte reserve is used.
func natProtocolOnlyPackets(packets [][]byte) bool {
	if len(packets) == 0 {
		return false
	}
	for _, packet := range packets {
		if !protocolOnlyFrame(protocol.MessageType_IpIpPacketToProvider, true, packet) {
			return false
		}
	}
	return true
}

// Only actual ToProvider TCP packets enter the byte-free provider workspace;
// control enums and empty lists do not confer NAT packet authority.
func natProtocolOnlyFrames(frames []*protocol.Frame) bool {
	if len(frames) == 0 {
		return false
	}
	for _, frame := range frames {
		if frame == nil || frame.MessageType != protocol.MessageType_IpIpPacketToProvider ||
			!protocolOnlyFrame(frame.MessageType, frame.Raw, frame.MessageBytes) {
			return false
		}
	}
	return true
}

// Small ACK/RST packets can pass pending DATA without consuming sequence
// space. SYN/FIN retain their ordinary ordering; this is not byte admission.
func natControlPackets(packets [][]byte) bool {
	if len(packets) == 0 || len(packets) > 16 {
		return false
	}
	for _, packet := range packets {
		if len(packet) == 0 || cap(packet) > 512 || isIpFragmentPacket(packet) {
			return false
		}
		var protocol ipProtocolNumber
		var transport []byte
		var ok bool
		if packet[0]>>4 == 4 {
			protocol, _, _, transport, ok = parseIpv4(packet)
		} else if packet[0]>>4 == 6 {
			protocol, _, _, transport, ok = parseIpv6(packet)
		}
		if !ok || protocol != ipProtocolNumberTcp || len(transport) < 20 ||
			int(transport[12]>>4)*4 != len(transport) || transport[13]&0x07 != 0 && transport[13]&0x04 == 0 ||
			transport[13]&0x14 == 0 {
			return false
		}
	}
	return true
}

func (self *ConnectionState) natPacketizationByteLimit(mtu int, maximumPackets int) int {
	header := Ipv6HeaderSize + TcpHeaderSizeWithoutExtensions
	if self.ipVersion == 4 {
		header = Ipv4HeaderSizeWithoutExtensions + TcpHeaderSizeWithoutExtensions
	}
	options := 0
	if self.enableTimestamp {
		options = tcpTimestampOptionByteCount
	}
	payload := self.clampPathMtu(mtu) - header - options
	if self.peerMss != 0 {
		payload = min(payload, int(self.peerMss)-options)
	}
	return max(1, maximumPackets) * max(1, payload)
}

// The claim a new UDP flow reserves: its own state on the shared readers, when
// its settings run them, else on the portable reader and send loop
// (natUdpFallbackFlowMemoryByteCount). A flow whose socket the shared readers
// cannot take, or whose platform has none, grows its claim to the latter
// before it starts them.
func natUdpFlowMemoryByteCount(s *UdpBufferSettings) ByteCount {
	if s.SharedSocketLifecycle && 0 < s.SocketReadShardCount {
		// The shard reads into its own buffer and packetizes one datagram at a
		// time; the packets are charged when the dispatcher queues them or the
		// provider's return takes them (udpReceiveDispatcher.enqueue,
		// providerUdpReadCredit).
		return max(0, s.FlowMemoryByteCount)
	}
	return natUdpFallbackFlowMemoryByteCount(s)
}

// A flow on the portable reader and send loop: its own state, its read buffer,
// one complete datagram and every pool-rounded fragment coexisting during its
// reader's packetization, its send queue, and its two goroutines' stacks.
func natUdpFallbackFlowMemoryByteCount(s *UdpBufferSettings) ByteCount {
	// At a 576-byte path MTU, several small fragments each own a 2-KiB root;
	// multiplying only the payload length undercounts this working set.
	acceptedReadBytes := udpReadScratchByteCount(s.ReadBufferByteCount) - 1
	packetization := ByteCount(0)
	for _, ipVersion := range [...]int{4, 6} {
		header := Ipv4HeaderSizeWithoutExtensions
		fragmentHeader := header
		if ipVersion == 6 {
			header = Ipv6HeaderSize
			fragmentHeader = header + ipv6FragmentHeaderSize
		}
		working := retainedMessageCapacity(ByteCount(header + UdpHeaderSize + acceptedReadBytes))
		mtu := min(s.Mtu, ipMinimumPathMtu(ipVersion))
		fragmentPayload := (mtu - fragmentHeader) &^ 7
		if fragmentPayload >= 8 {
			count := (acceptedReadBytes + UdpHeaderSize + fragmentPayload - 1) / fragmentPayload
			working += ByteCount(count)*(retainedMessageCapacity(ByteCount(s.Mtu))+24) + 128
		}
		packetization = max(packetization, working)
	}
	// Include the reader's extra detection byte in the prepaid flow claim.
	return max(0, s.FlowMemoryByteCount) + max(0, s.FlowStackByteCount) +
		ByteCount(acceptedReadBytes+1) + packetization +
		ByteCount(s.SequenceBufferSize)*16
}

// The stack of a shared flow's opener (UdpSequence.openSharedSocket), which
// its claim holds while its socket opens: one goroutine's, of the two
// FlowStackByteCount counts. A flow on the portable reader and send loop
// opens its socket on its send loop, whose stack its claim already holds.
func natUdpFlowOpenerMemoryByteCount(s *UdpBufferSettings) ByteCount {
	return max(0, s.FlowStackByteCount/2)
}

func natIcmpFlowMemoryByteCount(s *IcmpBufferSettings) ByteCount {
	return kib(16) + ByteCount(2+s.OutstandingLimit*2)*ByteCount(s.ReadBufferByteCount+256) +
		ByteCount(s.SequenceBufferSize)*16 + retainedMessageCapacity(ByteCount(s.Mtu)) +
		icmpEchoesInFlightByteCount(s)
}

func (item *UdpSendItem) release() {
	MessagePoolReturn(item.ipPacket)
	item.ipPacket = nil
	item.udp = parsedUdp{}
	item.flowUploads.release(item.memory.bytes)
	item.flowUploads = nil
	item.memory.release()
}

func (item *TcpSendItem) clearPacketViews() {
	// Flags and sequence numbers are still needed after a payload handoff.
	item.tcp.sourceIp = nil
	item.tcp.destinationIp = nil
	item.tcp.options = nil
	item.tcp.payload = nil
}

func (item *TcpSendItem) release() {
	MessagePoolReturn(item.ipPacket)
	item.ipPacket = nil
	item.clearPacketViews()
	item.flowUploads.release(item.memory.bytes)
	item.flowUploads = nil
	item.memory.release()
	item.admissionCapacity.notify()
}

func (item *IcmpSendItem) release() {
	MessagePoolReturn(item.ipPacket)
	item.ipPacket = nil
	item.icmp = parsedIcmp{}
	item.flowUploads.release(item.memory.bytes)
	item.flowUploads = nil
	item.memory.release()
}

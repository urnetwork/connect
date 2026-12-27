package connect

// A local user nat's flow counters: how many flows it holds, the most it has
// held at once, and what it refused, dropped or evicted for want of room. They
// are fixed-size atomics shared by every dispatch shard and address family, so
// reading them never takes a flow table's lock and they retain no flow
// details. A flow is counted while it is in its buffer's flow index: from the
// moment its claim is admitted and it is indexed until it is removed from the
// index (idle reap, teardown, eviction, a source's retirement). Reads are
// concurrent-safe, not an atomic multi-field view.

import (
	"sync/atomic"
)

// A snapshot of a local user nat's flows (LocalUserNat.FlowStats). Counts of
// flows are the current number in the nat's flow indexes; peaks are the most
// held at once since the nat was created; refusals, drops and evictions are
// cumulative.
type LocalUserNatFlowStats struct {
	// flows held now, by protocol and in all
	UdpFlowCount  int64
	TcpFlowCount  int64
	IcmpFlowCount int64
	FlowCount     int64
	// the most flows held at once, by protocol and in all. The all-protocol
	// peak is its own high-water mark, not the sum of the per-protocol peaks.
	UdpPeakFlowCount  int64
	TcpPeakFlowCount  int64
	IcmpPeakFlowCount int64
	PeakFlowCount     int64
	// new flows the memory ledger refused: their claim did not fit, so no
	// flow opened and the opening packet dropped
	UdpFlowLedgerRefusalCount  uint64
	TcpFlowLedgerRefusalCount  uint64
	IcmpFlowLedgerRefusalCount uint64
	// connects a provider dropped after they had waited for room
	// (providerReliablePacket.waitForRoom); their apps send them again
	TcpOpeningDropCount uint64
	// egress packets the memory ledger refused, for a new flow or an open
	// one: at the nat's send queue, or at a flow's send queue
	PacketLedgerRefusalCount uint64
	// of the flow and packet refusals above, those the nat's ledger itself
	// had room for when the refusal read it, so a parent ledger (the
	// owner's transfer root) refused. A racy read, for diagnosis only.
	ParentLedgerRefusalCount uint64
	// egress packets dropped because their open flow's send queue was full:
	// the dispatch shard hands a packet to its flow without waiting, so a flow
	// whose upstream stopped reading never holds up other flows' packets. A
	// TCP source resends what was dropped; a UDP datagram or echo is lost, as
	// at any full queue. A provider UDP flow on the shared readers
	// (SharedSocketLifecycle) has no send queue of its own: its queue is its
	// socket's kernel send buffer, whose datagram the kernel cannot take now
	// is dropped, and while its socket opens, the datagrams it holds, up to
	// SequenceBufferSize. Also the UDP datagrams and echoes a socket write
	// found no room for in the kernel (EAGAIN, or ENOBUFS, a full interface
	// output queue on Darwin and the BSDs), which lose that one packet and
	// keep the flow.
	FlowQueueFullDropCount uint64
	// open flows closed to make room for a new one under a flow cap
	// (GlobalLimit or UserLimit)
	UdpFlowLimitEvictionCount  uint64
	TcpFlowLimitEvictionCount  uint64
	IcmpFlowLimitEvictionCount uint64
	// echoes dropped because their source was over what it may ping
	// (IcmpBufferSettings.EchoLimit)
	IcmpEchoLimitDropCount uint64
	// the nat's memory ledger (LocalUserNatSettings.MemoryBudget) now: what
	// it holds and its limit. The ledger may be shared with other nats, so
	// the bytes used are all its owners', not this nat's alone. Zero without
	// a ledger.
	LedgerUsedByteCount  ByteCount
	LedgerTotalByteCount ByteCount
}

// Shared across the owning nat's dispatch shards and address families.
type natFlowCounters struct {
	flowCount                atomic.Int64
	peakFlowCount            atomic.Int64
	packetLedgerRefusalCount atomic.Uint64
	parentLedgerRefusalCount atomic.Uint64
	flowQueueFullDropCount   atomic.Uint64
	echoLimitDropCount       atomic.Uint64

	udp  natProtocolFlowCounters
	tcp  natProtocolFlowCounters
	icmp natProtocolFlowCounters
}

// One protocol's counters. A buffer holds a pointer to its protocol's; a nil
// pointer (a buffer outside a nat) counts nothing.
type natProtocolFlowCounters struct {
	// the nat's all-protocol counters, set when the nat is built
	all *natFlowCounters

	flowCount              atomic.Int64
	peakFlowCount          atomic.Int64
	flowLedgerRefusalCount atomic.Uint64
	flowLimitEvictionCount atomic.Uint64
	openingDropCount       atomic.Uint64
}

// Links each protocol's counters to the all-protocol ones. Called once, before
// the counters are shared.
func (self *natFlowCounters) init() {
	self.udp.all = self
	self.tcp.all = self
	self.icmp.all = self
}

// Raises peak to count when count is higher.
func storeNatFlowPeak(peak *atomic.Int64, count int64) {
	for {
		current := peak.Load()
		if count <= current || peak.CompareAndSwap(current, count) {
			return
		}
	}
}

// The ledger refused a claim of byteCount: counts it as a parent's refusal
// when the ledger itself had room for it.
func (self *natFlowCounters) ledgerRefused(budget *TransferMemoryBudget, byteCount ByteCount) {
	if budget == nil || budget.parent == nil {
		return
	}
	if byteCount <= budget.TotalByteCount()-budget.UsedByteCount()-ByteCount(budget.quotaByteCount.Load()) {
		self.parentLedgerRefusalCount.Add(1)
	}
}

// The ledger refused packetCount egress packets claiming byteCount at the
// nat's send queue.
func (self *natFlowCounters) packetsLedgerRefused(budget *TransferMemoryBudget, byteCount ByteCount, packetCount int) {
	self.packetLedgerRefusalCount.Add(uint64(packetCount))
	self.ledgerRefused(budget, byteCount)
}

// A flow entered its buffer's flow index.
func (self *natProtocolFlowCounters) indexed() {
	if self == nil {
		return
	}
	storeNatFlowPeak(&self.peakFlowCount, self.flowCount.Add(1))
	storeNatFlowPeak(&self.all.peakFlowCount, self.all.flowCount.Add(1))
}

// A flow left its buffer's flow index.
func (self *natProtocolFlowCounters) unindexed() {
	if self == nil {
		return
	}
	self.flowCount.Add(-1)
	self.all.flowCount.Add(-1)
}

// The ledger refused a new flow's claim of byteCount, which it admits only
// leaving progressByteCount free after it (reserveNatFlowMemory): a refusal
// the ledger's own room for both explains is the ledger's, not its parent's.
func (self *natProtocolFlowCounters) flowLedgerRefused(budget *TransferMemoryBudget, byteCount ByteCount, progressByteCount ByteCount) {
	if self == nil {
		return
	}
	self.flowLedgerRefusalCount.Add(1)
	self.all.ledgerRefused(budget, byteCount+progressByteCount)
}

// A flow cap closed an open flow to make room.
func (self *natProtocolFlowCounters) flowLimitEvicted() {
	if self == nil {
		return
	}
	self.flowLimitEvictionCount.Add(1)
}

// A provider dropped a connect that had waited for room.
func (self *natProtocolFlowCounters) openingDropped() {
	if self == nil {
		return
	}
	self.openingDropCount.Add(1)
}

// The ledger refused an egress packet claiming byteCount at a flow's send
// queue.
func (self *natProtocolFlowCounters) packetLedgerRefused(budget *TransferMemoryBudget, byteCount ByteCount) {
	if self == nil {
		return
	}
	self.all.packetsLedgerRefused(budget, byteCount, 1)
}

// An egress packet was dropped because its open flow's send queue was full.
func (self *natProtocolFlowCounters) flowQueueFullDropped() {
	if self == nil {
		return
	}
	self.all.flowQueueFullDropCount.Add(1)
}

// An echo was dropped because its source was over the echo limit.
func (self *natProtocolFlowCounters) echoLimitDropped() {
	if self == nil {
		return
	}
	self.all.echoLimitDropCount.Add(1)
}

// This nat's flows, peaks, refusals and evictions, and its ledger's use. Safe
// for concurrent use; allocates nothing.
func (self *LocalUserNat) FlowStats() LocalUserNatFlowStats {
	c := &self.flowCounters
	stats := LocalUserNatFlowStats{
		UdpFlowCount:               c.udp.flowCount.Load(),
		TcpFlowCount:               c.tcp.flowCount.Load(),
		IcmpFlowCount:              c.icmp.flowCount.Load(),
		FlowCount:                  c.flowCount.Load(),
		UdpPeakFlowCount:           c.udp.peakFlowCount.Load(),
		TcpPeakFlowCount:           c.tcp.peakFlowCount.Load(),
		IcmpPeakFlowCount:          c.icmp.peakFlowCount.Load(),
		PeakFlowCount:              c.peakFlowCount.Load(),
		UdpFlowLedgerRefusalCount:  c.udp.flowLedgerRefusalCount.Load(),
		TcpFlowLedgerRefusalCount:  c.tcp.flowLedgerRefusalCount.Load(),
		IcmpFlowLedgerRefusalCount: c.icmp.flowLedgerRefusalCount.Load(),
		TcpOpeningDropCount:        c.tcp.openingDropCount.Load(),
		PacketLedgerRefusalCount:   c.packetLedgerRefusalCount.Load(),
		ParentLedgerRefusalCount:   c.parentLedgerRefusalCount.Load(),
		FlowQueueFullDropCount:     c.flowQueueFullDropCount.Load(),
		UdpFlowLimitEvictionCount:  c.udp.flowLimitEvictionCount.Load(),
		TcpFlowLimitEvictionCount:  c.tcp.flowLimitEvictionCount.Load(),
		IcmpFlowLimitEvictionCount: c.icmp.flowLimitEvictionCount.Load(),
		IcmpEchoLimitDropCount:     c.echoLimitDropCount.Load(),
	}
	if budget := self.settings.MemoryBudget; budget != nil {
		stats.LedgerUsedByteCount = budget.UsedByteCount()
		stats.LedgerTotalByteCount = budget.TotalByteCount()
	}
	return stats
}

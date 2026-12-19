package connect

import (
	"math"
	"time"
)

// The memory the remote route's flows hold, charged to the owner's ledger
// (MultiClientSettings.FlowMemoryBudget; on a device its flows share, owner
// 2026-12-17: "the budget can't work if it doesn't count the real memory
// usage"). Each charge is the state's measured size (the settings' doc names
// the measurements), reserved before the state is built and released exactly
// once when it ends, on every path:
//   - a flow generation (FlowGenerationByteCount), reserved in sendUpdate, or
//     when an affinity transition reserves its renewal, and released when the
//     generation leaves the flow table (removeFlowUpdateWithLock: the reaper,
//     the flow table's cap, a quarantine's reset) or closes, whichever is
//     first (a renewal never admitted, the multi client's Close);
//   - a race (FlowRaceByteCount), reserved when the race starts and released
//     when it closes (clearRaceWithLock: its commit, its abandonment, the
//     generation's close), with one FlowRaceExitByteCount for each candidate
//     state it holds at once, reserved when a candidate registers and kept
//     for the next one when a candidate leaves;
//   - a flow's SYN retry and its readiness, the pure TCP control state its
//     source's queue does not charge, reserved at their computed
//     backing-class size when the retry is kept and released with its
//     credit (reserveFlowControlMemory);
//   - a provider probe (FlowProbeByteCount, and FlowProbeQuestionByteCount a
//     DNS question it asks), reserved when the probe registers and released
//     when its update closes;
//   - a window channel's stats path (FlowWindowPathByteCount) and receive-ack
//     destination (FlowReceiveAckDestinationByteCount, whatever number of
//     buckets it sends in), reserved when the stats window first holds it and
//     released when it leaves the window or the channel ends.
//
// The stats never cost a connection its room. A generation, its renewal, its
// race, an exit of it and its SYN retry take what the ledger lacks from the
// stats windows first (tryReserveReclaiming), each channel forgetting its
// least recently sent paths and destinations down to the newest
// FlowWindowStatsKeepCount of each, which its exit's verdicts read.
//
// What the ledger then cannot fund is refused, never queued: the packet path
// drops it for its sender to retry (CODESTYLE "Packet flow and durable state").
//   - A new flow: at the flow table's cap, which the ledger sets, the table
//     first retires the cheapest generation (ip_remote_multi_client_flow_table_cap.go),
//     whose charge funds the new one. Below the cap, when the ledger cannot
//     fund the new generation, the table retires a generation that is cheap
//     to lose, with its race, at most FlowLedgerRetireMaxCount of them: one
//     already done, one not TCP, a TCP connection not answered
//     or idle past MaxFlowCountTcpLiveTimeout, the least recently active
//     first, never a live TCP connection. A startup's dead flows (a QUIC
//     Initial no exit answers, a SYN to a closed server) would otherwise hold
//     the share until they idle out while every new flow is refused. With
//     none cheap to lose the flow is refused, its packet dropped, and its
//     sender's retransmission opens it later. A renewal is refused the same
//     way, and its incumbent stays.
//
// On a device the flows' ledger is a slice of its own, taken out of the
// transfer root (sdk flowMemoryTargetFraction), so a root full of a
// download's held data never refuses a new flow, and the flows never take the
// transfer data's room.
//   - A race: it races the exits the ledger funds, best first, at least one,
//     the narrower field a slow first answer costs; one it cannot fund even
//     one exit of is refused, its packet dropped, and the flow's generation
//     stays for its sender's retransmission to race again.
//   - A probe: not asked, as one with no free source port is not; a probe
//     is optional by construction.
//   - A stats path or destination: counted and not keyed, as one past
//     StatsWindowMaxPathCount, so the window's counts are those of the paths
//     and destinations it holds.
//
// The flow table's cap follows the ledger: the generations the ledger funds
// once FlowRaceLedgerFraction is left to races, so a table at its cap still
// leaves the races of its new flows room, and a new flow at the cap retires a
// generation as before. Without a ledger nothing is charged and the cap is
// MaxFlowCount's.

// The flows' ledger, nil for none.
func (self *RemoteUserNatMultiClient) flowMemoryBudget() *TransferMemoryBudget {
	if self.settings == nil {
		return nil
	}
	return self.settings.FlowMemoryBudget
}

// The generations the flows' ledger funds beside the races' room, or 0 for no
// ledger or no generation charge.
func (self *RemoteUserNatMultiClient) flowMemoryMaxGenerationCount() int {
	budget := self.flowMemoryBudget()
	if budget == nil || self.settings.FlowGenerationByteCount <= 0 {
		return 0
	}
	totalByteCount := budget.TotalByteCount()
	if fraction := self.settings.FlowRaceLedgerFraction; 0 <= fraction && fraction < 1 {
		totalByteCount -= ByteCount(float64(totalByteCount) * fraction)
	}
	return max(1, int(totalByteCount/self.settings.FlowGenerationByteCount))
}

// Admits a new generation: retires held generations to the cap
// (makeFlowRoomWithLock), which the ledger sets, then reserves the
// generation's charge. Returns the generations retired, which the caller
// finishes with no lock held, and the bytes reserved for the new generation;
// false refuses the flow. Below the cap the table's own generations do not
// hold the shortfall: races, SYN retries, probes or stats paths do, for a
// while, or the ledger's ancestors do, so retiring a held flow would end it
// for a flow that may still not race. The new flow is refused instead, and its
// sender's retransmission finds the room they release.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) admitFlowGenerationWithLock(now time.Time) (retired []retiredMultiClientFlow, byteCount ByteCount, admitted bool) {
	retired = self.makeFlowRoomWithLock(now)
	budget := self.flowMemoryBudget()
	byteCount = self.settings.FlowGenerationByteCount
	if budget == nil || byteCount <= 0 {
		return retired, 0, true
	}
	for range max(0, self.settings.FlowLedgerRetireMaxCount) {
		// the stats' room before another connection's
		if budget.reclaim(byteCount) {
			break
		}
		victim := self.flowLedgerVictimWithLock(now)
		if victim == nil {
			break
		}
		flow := self.detachFlowWithLock(victim)
		flow.flowTableCap = true
		retired = append(retired, flow)
	}
	if !budget.tryReserveReclaiming(byteCount) {
		self.flowMemoryRefusedCount.Add(1)
		return retired, 0, false
	}
	return retired, byteCount, true
}

// The generation to retire when the flows' ledger is short below the cap: the
// flow table cap's victim (flowTableCapVictimWithLock) when it is cheap to
// lose, ranked below a live TCP connection; nil otherwise.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) flowLedgerVictimWithLock(now time.Time) *multiClientChannelUpdate {
	victim := self.flowTableCapVictimWithLock(now)
	if victim == nil || victim.flowOrder == nil {
		return nil
	}
	var tcpLiveTimeout time.Duration
	if self.settings != nil {
		tcpLiveTimeout = self.settings.MaxFlowCountTcpLiveTimeout
	}
	for class := range self.flowOrders {
		if &self.flowOrders[class] == victim.flowOrder {
			if flowTableCapRank(victim, class, now, tcpLiveTimeout) < 2 {
				return victim
			}
			return nil
		}
	}
	return nil
}

// Reserves a renewal's charge (an affinity transition's next generation),
// with no retirement: a renewal replaces the generation it cancels. 0 and
// true when nothing is charged.
func (self *RemoteUserNatMultiClient) reserveFlowRenewal() (ByteCount, bool) {
	budget := self.flowMemoryBudget()
	if budget == nil || self.settings.FlowGenerationByteCount <= 0 {
		return 0, true
	}
	if !budget.tryReserveReclaiming(self.settings.FlowGenerationByteCount) {
		self.flowMemoryRefusedCount.Add(1)
		return 0, false
	}
	return self.settings.FlowGenerationByteCount, true
}

// Reserves a probe's charge, with questionCount DNS questions, before it is
// built. 0 and true when nothing is charged; false when the ledger refuses.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) reserveFlowProbeWithLock(questionCount int) (ByteCount, bool) {
	budget := self.flowMemoryBudget()
	if budget == nil {
		return 0, true
	}
	byteCount := max(0, self.settings.FlowProbeByteCount) + ByteCount(questionCount)*max(0, self.settings.FlowProbeQuestionByteCount)
	if byteCount <= 0 {
		return 0, true
	}
	if !budget.TryReserve(byteCount) {
		self.flowMemoryRefusedCount.Add(1)
		return 0, false
	}
	return byteCount, true
}

// Reserves the retained control credit of a pure TCP control a flow keeps:
// its SYN retry, with the SYN's copy, and the retry's readiness. The source's
// queue charges such a control nothing (a detached token,
// SendSequence.reserveRetainedControlMemory), since each flow keeps at most
// one; with a flows ledger the credit carries requiredBytes of it, the
// control's backing-class envelope, released with the credit. False when the
// source or the ledger refuses: the flow keeps no retry, and its sender's
// retransmission stands in for it.
func (self *RemoteUserNatMultiClient) reserveFlowControlMemory(source *SendSequence, requiredBytes ByteCount) (*transferRetainedControlCredit, bool) {
	credit, reserved := source.reserveRetainedControlMemory(requiredBytes, true)
	if !reserved || self == nil {
		return credit, reserved
	}
	budget := self.flowMemoryBudget()
	if budget == nil || requiredBytes <= 0 {
		return credit, true
	}
	if !budget.tryReserveReclaiming(requiredBytes) {
		self.flowMemoryRefusedCount.Add(1)
		credit.Release()
		return nil, false
	}
	credit.budget, credit.byteCount = budget, requiredBytes
	return credit, true
}

// Hands a generation the bytes reserved for it, before it is published.
func (self *multiClientChannelUpdate) holdFlowMemory(budget *TransferMemoryBudget, byteCount ByteCount) {
	if budget == nil || byteCount <= 0 {
		return
	}
	self.flowMemoryBudget = budget
	self.flowMemoryByteCount.Store(byteCount)
}

// Releases the generation's charge, once, whichever path ends it first. Safe
// with or without the parent lock.
func (self *multiClientChannelUpdate) releaseFlowMemory() {
	if byteCount := self.flowMemoryByteCount.Swap(0); 0 < byteCount && self.flowMemoryBudget != nil {
		self.flowMemoryBudget.Release(byteCount)
	}
}

// Starts the update's race with its charge, or refuses it (false) when the
// flows' ledger cannot fund it. A race that exists is kept.
//
// called with the update's stateLock
func (self *RemoteUserNatMultiClient) startRaceWithLock(update *multiClientChannelUpdate) bool {
	if update.race != nil {
		return true
	}
	budget := self.flowMemoryBudget()
	var byteCount ByteCount
	if budget != nil {
		byteCount = max(0, self.settings.FlowRaceByteCount)
		if 0 < byteCount && !budget.tryReserveReclaiming(byteCount) {
			self.flowMemoryRefusedCount.Add(1)
			return false
		}
	}
	update.initRaceWithLock()
	if 0 < byteCount {
		update.race.memoryBudget = budget
		update.race.memoryByteCount = byteCount
	}
	return true
}

// Funds one more candidate state of the race: a slot a candidate left, or a
// new one the flows' ledger reserves. False when it cannot fund one; the
// caller races the candidates it funded.
//
// called with the update's stateLock
func (self *RemoteUserNatMultiClient) fundRaceExitWithLock(race *multiClientChannelUpdateRace) bool {
	if len(race.clientStates) < race.exitSlotCount {
		return true
	}
	budget := self.flowMemoryBudget()
	byteCount := ByteCount(0)
	if budget != nil {
		byteCount = max(0, self.settings.FlowRaceExitByteCount)
	}
	if 0 < byteCount {
		if !budget.tryReserveReclaiming(byteCount) {
			self.flowMemoryRefusedCount.Add(1)
			return false
		}
		race.memoryBudget = budget
		race.memoryByteCount += byteCount
	}
	race.exitSlotCount += 1
	return true
}

// Releases what the race holds in the flows' ledger, once.
//
// called with the update's stateLock
func (self *multiClientChannelUpdateRace) releaseMemory() {
	if 0 < self.memoryByteCount && self.memoryBudget != nil {
		self.memoryBudget.Release(self.memoryByteCount)
	}
	self.memoryByteCount = 0
	self.exitSlotCount = 0
}

// The new flows, renewals, races and race exits the flows' ledger refused.
func (self *RemoteUserNatMultiClient) FlowMemoryRefusedCount() uint64 {
	return self.flowMemoryRefusedCount.Load()
}

// The most flow generations the flow table holds: MaxFlowCount lowered to
// what the flows' ledger funds and to the tunnel nat's cap; 0 for none.
func (self *RemoteUserNatMultiClient) FlowTableCap() int {
	return self.maxFlowCount()
}

// Reserves byteCount of the flows' ledger for the stats window: true when the
// ledger has it or nothing is charged, false when the ledger refuses or the
// channel's charges have ended. What the window holds gives way to a
// connection that needs the room (releaseRetained), so the channel's first
// charge registers it with the ledger.
//
// called with stateLock
func (self *multiClientChannel) reserveWindowStatsMemoryWithLock(byteCount ByteCount) bool {
	if self.settings == nil || self.settings.FlowMemoryBudget == nil || byteCount <= 0 {
		return true
	}
	if self.windowStatsMemoryEnded || !self.settings.FlowMemoryBudget.TryReserve(byteCount) {
		return false
	}
	self.windowStatsMemoryByteCount += byteCount
	if !self.windowStatsMemoryRetained {
		self.windowStatsMemoryRetained = true
		self.settings.FlowMemoryBudget.retainers.add(self)
	}
	return true
}

// The paths and receive-ack destinations the window would give back for a
// connection: all but the newest FlowWindowStatsKeepCount of each, the
// evidence its exit's verdicts read (blackholeReasonFromStats).
//
// called with stateLock
func (self *multiClientChannel) spareWindowStatsWithLock() (pathCount int, destinationCount int) {
	keepCount := max(0, self.settings.FlowWindowStatsKeepCount)
	return max(0, self.ip4WindowPaths.len()+self.ip6WindowPaths.len()-keepCount),
		max(0, self.receiveAckDestinations.len()-keepCount)
}

// What the stats window could give back to a connection (memoryRetainer).
func (self *multiClientChannel) retainedByteCount() ByteCount {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pathCount, destinationCount := self.spareWindowStatsWithLock()
	return min(self.windowStatsMemoryByteCount,
		ByteCount(pathCount)*self.settings.FlowWindowPathByteCount+
			ByteCount(destinationCount)*self.settings.FlowReceiveAckDestinationByteCount)
}

// Forgets the least recently sent paths and destinations, until byteCount of
// the flows' ledger is given back or the newest alone are left: a connection
// needs their room more (memoryRetainer). A forgotten path that sends again is
// counted anew.
func (self *multiClientChannel) releaseRetained(byteCount ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	keptByteCount := self.windowStatsMemoryByteCount - byteCount
	for max(0, keptByteCount) < self.windowStatsMemoryByteCount {
		pathCount, destinationCount := self.spareWindowStatsWithLock()
		ip4Path, ip6Path, destination := self.ip4WindowPaths.oldest, self.ip6WindowPaths.oldest, self.receiveAckDestinations.oldest
		// the oldest of the three, a path before a destination of its bucket
		const none = math.MaxUint64
		ip4Serial, ip6Serial, destinationSerial := uint64(none), uint64(none), uint64(none)
		if 0 < pathCount && ip4Path != nil {
			ip4Serial = ip4Path.lastBucketSerial
		}
		if 0 < pathCount && ip6Path != nil {
			ip6Serial = ip6Path.lastBucketSerial
		}
		if 0 < destinationCount && destination != nil {
			destinationSerial = destination.lastBucketSerial
		}
		switch oldestSerial := min(ip4Serial, ip6Serial, destinationSerial); oldestSerial {
		case none:
			return
		case ip4Serial:
			self.expireWindowIp4PathWithLock(oldestSerial + 1)
		case ip6Serial:
			self.expireWindowIp6PathWithLock(oldestSerial + 1)
		default:
			self.expireReceiveAckDestinationWithLock(oldestSerial + 1)
		}
	}
}

// Funds a path the stats window just added; false when the ledger refuses.
//
// called with stateLock
func (self *multiClientChannel) fundWindowPathWithLock() bool {
	return self.reserveWindowStatsMemoryWithLock(self.settings.FlowWindowPathByteCount)
}

// Releases byteCount of what the stats window holds in the flows' ledger: a
// path or a destination leaving the window.
//
// called with stateLock
func (self *multiClientChannel) releaseWindowStatsMemoryWithLock(byteCount ByteCount) {
	if self.settings == nil || self.settings.FlowMemoryBudget == nil {
		return
	}
	byteCount = min(max(0, byteCount), self.windowStatsMemoryByteCount)
	if byteCount <= 0 {
		return
	}
	self.windowStatsMemoryByteCount -= byteCount
	self.settings.FlowMemoryBudget.Release(byteCount)
}

// Releases all the stats window holds in the flows' ledger when the channel
// ends, however it ends (Cancel, Close, its health loop's return); the window
// holds nothing new after. Idempotent.
func (self *multiClientChannel) endWindowStatsMemory() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.windowStatsMemoryEnded = true
	self.releaseWindowStatsMemoryWithLock(self.windowStatsMemoryByteCount)
	if self.windowStatsMemoryRetained {
		self.windowStatsMemoryRetained = false
		self.settings.FlowMemoryBudget.retainers.remove(self)
	}
}

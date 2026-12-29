package connect

import (
	"math"
	"time"
)

// The memory the remote route's flows hold, counted in the owner's ledger
// (MultiClientSettings.FlowMemoryBudget; on a device its flows share). Each
// count is the state's measured size (the settings' doc names the
// measurements), counted before the state is built and given back exactly
// once when it ends, on every path:
//   - a flow generation (FlowGenerationByteCount), counted in sendUpdate, or
//     when an affinity transition reserves its renewal, and given back when
//     the generation leaves the flow table (removeFlowUpdateWithLock: the
//     reaper, the flow table's cap, a quarantine's reset) or closes, whichever
//     is first (a renewal never admitted, or admitted once the multi client's
//     close began, at its transition's finish; the multi client's Close), with
//     one FlowAffinityGroupByteCount for each affinity group it joins past its
//     first (countFlowGroupsWithLock), given back with it;
//   - a race (FlowRaceByteCount), counted when the race starts and given back
//     when it closes (clearRaceWithLock: its commit, its abandonment, the
//     generation's close), with one FlowRaceExitByteCount for each candidate
//     state it holds at once, counted when a candidate registers and kept
//     for the next one when a candidate leaves;
//   - a flow's SYN retry and its readiness, the pure TCP control state its
//     source's queue does not charge, counted at their computed backing-class
//     size when the retry is kept and given back with its credit
//     (reserveFlowControlMemory), also for a first SYN that waits for an exit
//     (countFlowControlMemory);
//   - a flow's newest acknowledgement that its exit's full lane refused
//     (nativeAckRetryByteCount), counted when it is kept and given back with
//     its credit when it has left, was replaced, or its flow ended
//     (reserveFlowControlMemory);
//   - a moved connection's latest packet, for the exit after the one that has it
//     (movedPacket), counted with its pool buffer when it is kept and given back
//     when the exit answers, a newer one replaces it, or the generation ends. All
//     of them together have a limit (movedPacketsMaxByteCount);
//   - a losing exit's reset that the exit refused (loserResetByteCount), counted
//     when it is held and given back when it is given up, or when the group of
//     the exit that took it ends (loserReset.release);
//   - a provider probe (FlowProbeByteCount, and FlowProbeQuestionByteCount a
//     DNS question it asks), counted when the probe registers and given back
//     when its update closes;
//   - a window channel's stats path (FlowWindowPathByteCount) and receive-ack
//     destination (FlowReceiveAckDestinationByteCount, whatever number of
//     buckets it sends in), counted when the stats window first holds it and
//     given back when it leaves the window or the channel ends;
//   - a window channel's list of unanswered keepalives (keepAliveSendsByteCount),
//     counted at its first keepalive and given back when the channel ends.
//
// All of it is small work, counted and never refused (owner 2026-12-19: count
// all, limit the big; TransferMemoryBudget.Count): a new flow, its race, its
// exits, its SYN retry and a probe go on whatever the ledger holds. The
// strict charging refused them when the ledger was full, and a flow table
// capped at what the ledger funded, 128 generations at 32 MiB, reset an
// active video call's flows and live connections past 128. What bounds the
// flows is the flow table's plain count cap (MaxFlowCount, lowered to the
// tunnel nat's cap; ip_remote_multi_client_flow_table_cap.go), which retires
// the least recently active flow, and the device's measured memory backstop,
// which stops new flows when the process's real memory nears its line.
//
// The stats give way. Once the ledger holds more than its total, a
// generation, its renewal, its race, an exit of it and its SYN retry take the
// excess back from the stats windows (countGivingWay), each channel
// forgetting its least recently sent paths and destinations down to the
// newest FlowWindowStatsKeepCount of each, which its exit's verdicts read.
//
// On a device the flows' ledger is a slice of its own, taken out of the
// transfer root (sdk flowMemoryTargetFraction): the room the flows are
// planned to hold, which the device's memory report shows them holding.

// The flows' ledger, nil for none.
func (self *RemoteUserNatMultiClient) flowMemoryBudget() *TransferMemoryBudget {
	if self.settings == nil {
		return nil
	}
	return self.settings.FlowMemoryBudget
}

// Admits a new generation: retires held generations to the flow table's cap
// (makeFlowRoomWithLock), then counts the generation in the flows' ledger,
// which never refuses it. Returns the generations retired, which the caller
// finishes with no lock held, and the bytes counted for the new generation.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) admitFlowGenerationWithLock(now time.Time) (retired []retiredMultiClientFlow, byteCount ByteCount) {
	retired = self.makeFlowRoomWithLock(now)
	budget := self.flowMemoryBudget()
	byteCount = self.settings.FlowGenerationByteCount
	if budget == nil || byteCount <= 0 {
		return retired, 0
	}
	budget.countGivingWay(byteCount)
	return retired, byteCount
}

// Counts a renewal's generation (an affinity transition's next generation),
// with no retirement: a renewal replaces the generation it cancels. 0 when
// nothing is counted.
func (self *RemoteUserNatMultiClient) countFlowRenewal() ByteCount {
	budget := self.flowMemoryBudget()
	if budget == nil || self.settings.FlowGenerationByteCount <= 0 {
		return 0
	}
	budget.countGivingWay(self.settings.FlowGenerationByteCount)
	return self.settings.FlowGenerationByteCount
}

// Counts the affinity groups a generation is about to join past its first,
// which FlowGenerationByteCount holds. The count is the generation's, given
// back with it.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) countFlowGroupsWithLock(update *multiClientChannelUpdate, groupCount int) {
	update.addFlowMemory(ByteCount(max(0, groupCount-1)) * max(0, self.settings.FlowAffinityGroupByteCount))
}

// Counts a probe, with questionCount DNS questions, before it is built. 0
// when nothing is counted.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) countFlowProbeWithLock(questionCount int) ByteCount {
	budget := self.flowMemoryBudget()
	if budget == nil {
		return 0
	}
	byteCount := max(0, self.settings.FlowProbeByteCount) + ByteCount(questionCount)*max(0, self.settings.FlowProbeQuestionByteCount)
	if byteCount <= 0 {
		return 0
	}
	budget.Count(byteCount)
	return byteCount
}

// Reserves the retained control credit of a pure TCP control a flow keeps:
// its SYN retry, with the SYN's copy, the retry's readiness, and its kept
// acknowledgement. The source's
// queue charges such a control nothing (a detached token,
// SendSequence.reserveRetainedControlMemory), since each flow keeps at most
// one; with a flows ledger the credit counts requiredBytes of it there, the
// control's backing-class envelope, given back with the credit. False when
// the source refuses (it is closing): the flow keeps no retry, and its
// sender's retransmission stands in for it. The ledger never refuses it.
func (self *RemoteUserNatMultiClient) reserveFlowControlMemory(source *SendSequence, requiredBytes ByteCount) (*transferRetainedControlCredit, bool) {
	credit, reserved := source.reserveRetainedControlMemory(requiredBytes, true)
	if !reserved || self == nil {
		return credit, reserved
	}
	self.countFlowControlCredit(credit, requiredBytes)
	return credit, true
}

// The same count for a control that no source has yet: a flow's first SYN that
// found no exit.
func (self *RemoteUserNatMultiClient) countFlowControlMemory(requiredBytes ByteCount) *transferRetainedControlCredit {
	credit := &transferRetainedControlCredit{noBudget: true}
	self.countFlowControlCredit(credit, requiredBytes)
	return credit
}

func (self *RemoteUserNatMultiClient) countFlowControlCredit(credit *transferRetainedControlCredit, requiredBytes ByteCount) {
	budget := self.flowMemoryBudget()
	if budget == nil || requiredBytes <= 0 {
		return
	}
	budget.countGivingWay(requiredBytes)
	credit.budget, credit.byteCount, credit.counted = budget, requiredBytes, true
}

// Hands a generation the bytes counted for it, before it is published.
func (self *multiClientChannelUpdate) holdFlowMemory(budget *TransferMemoryBudget, byteCount ByteCount) {
	if budget == nil || byteCount <= 0 {
		return
	}
	self.flowMemoryBudget = budget
	self.flowMemoryByteCount.Store(byteCount)
}

// Counts byteCount more for a generation that holds its count; one that holds
// none, uncounted or already given back, counts nothing more.
func (self *multiClientChannelUpdate) addFlowMemory(byteCount ByteCount) {
	if self.flowMemoryBudget == nil || byteCount <= 0 {
		return
	}
	self.flowMemoryBudget.countGivingWay(byteCount)
	for {
		held := self.flowMemoryByteCount.Load()
		if held == 0 {
			self.flowMemoryBudget.Uncount(byteCount)
			return
		}
		if self.flowMemoryByteCount.CompareAndSwap(held, held+byteCount) {
			return
		}
	}
}

// Gives back the generation's count, once, whichever path ends it first.
// Safe with or without the parent lock.
func (self *multiClientChannelUpdate) releaseFlowMemory() {
	self.movedPacket.end()
	if byteCount := self.flowMemoryByteCount.Swap(0); 0 < byteCount && self.flowMemoryBudget != nil {
		self.flowMemoryBudget.Uncount(byteCount)
	}
}

// Starts the update's race, counting it in the flows' ledger. A race that
// exists is kept.
//
// called with the update's stateLock
func (self *RemoteUserNatMultiClient) startRaceWithLock(update *multiClientChannelUpdate) {
	if update.race != nil {
		return
	}
	budget := self.flowMemoryBudget()
	var byteCount ByteCount
	if budget != nil {
		byteCount = max(0, self.settings.FlowRaceByteCount)
		budget.countGivingWay(byteCount)
	}
	update.initRaceWithLock()
	if 0 < byteCount {
		update.race.memoryBudget = budget
		update.race.memoryByteCount = byteCount
	}
}

// Counts one more candidate state of the race, or reuses a slot a candidate
// left.
//
// called with the update's stateLock
func (self *RemoteUserNatMultiClient) fundRaceExitWithLock(race *multiClientChannelUpdateRace) {
	if len(race.clientStates) < race.exitSlotCount {
		return
	}
	budget := self.flowMemoryBudget()
	byteCount := ByteCount(0)
	if budget != nil {
		byteCount = max(0, self.settings.FlowRaceExitByteCount)
	}
	if 0 < byteCount {
		budget.countGivingWay(byteCount)
		race.memoryBudget = budget
		race.memoryByteCount += byteCount
	}
	race.exitSlotCount += 1
}

// Gives back what the race counts in the flows' ledger, once.
//
// called with the update's stateLock
func (self *multiClientChannelUpdateRace) releaseMemory() {
	if 0 < self.memoryByteCount && self.memoryBudget != nil {
		self.memoryBudget.Uncount(self.memoryByteCount)
	}
	self.memoryByteCount = 0
	self.exitSlotCount = 0
}

// The most flow generations the flow table holds: MaxFlowCount lowered to the
// tunnel nat's cap; 0 for none.
func (self *RemoteUserNatMultiClient) FlowTableCap() int {
	return self.maxFlowCount()
}

// Counts byteCount in the flows' ledger for the stats window: true when it is
// counted or nothing is, false once the channel's counts have ended. What the
// window holds gives way to the flows' work once the ledger holds more than
// its total (releaseRetained), so the channel's first count registers it with
// the ledger. The window's own counts take nothing back: it holds its lock.
//
// called with stateLock
func (self *multiClientChannel) reserveWindowStatsMemoryWithLock(byteCount ByteCount) bool {
	if self.settings == nil || self.settings.FlowMemoryBudget == nil || byteCount <= 0 {
		return true
	}
	if self.windowStatsMemoryEnded {
		return false
	}
	self.settings.FlowMemoryBudget.Count(byteCount)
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
// the flows' ledger is given back or the newest alone are left: the flows'
// work needs their room more (memoryRetainer). A forgotten path that sends again is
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

// Counts a path the stats window just added; false once the channel's counts
// have ended.
//
// called with stateLock
func (self *multiClientChannel) fundWindowPathWithLock() bool {
	return self.reserveWindowStatsMemoryWithLock(self.settings.FlowWindowPathByteCount)
}

// Gives back byteCount of what the stats window counts in the flows' ledger:
// a path or a destination leaving the window.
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
	self.settings.FlowMemoryBudget.Uncount(byteCount)
}

// Gives back all the stats window counts in the flows' ledger when the
// channel ends, however it ends (Cancel, Close, its health loop's return); the window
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

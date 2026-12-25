package connect

import (
	"math/bits"
	"time"
)

// The multi client's flow table cap. flowUpdates holds every ordinary flow
// generation until it is retired, and MultiClientSettings.MaxFlowCount, lowered
// to the device's tunnel nat's cap when one is set, a plain count, bounds how
// many (ip_remote_multi_client_flow_memory.go counts each generation's
// measured state, FlowGenerationByteCount, in the owner's flows ledger, and
// never refuses one: owner 2026-12-19, count all, limit the big). Before,
// only the shared reaper's idle timeouts (five minutes for UDP, ten for TCP)
// bounded the table, so it followed the rate of new flows: every flow the
// tunnel nat evicted or ended kept its generation, then about 6 KB with its indexes,
// and at 30 new flows a second a P2P or scanning app held about 9,000 of them,
// over the iOS extension's memory limit on its own.
//
// With a tunnel nat every device packet crosses it
// (ip_remote_multi_client_tunnel_nat.go) and the multi client keys its flows
// by the nat's entries, so each generation is a nat flow, and one past the
// nat's cap belongs to a flow the nat has dropped: the device can no longer
// send on it, since its next packet leaves from a new port, a new generation.
//
// A new generation at the cap first retires one held generation, the cheapest
// to lose, ranked by its recent activity, whatever its protocol:
//  0. one already done: a completed or replaced generation the reaper has not
//     taken yet;
//  1. a flow not answered by its last packet (an unanswered SYN, a datagram
//     with no reply), or one idle past MaxFlowCountLiveTimeout (300 s, the
//     provider's TCP reaper);
//  2. a live flow: answered, and active within that timeout.
//
// Within a rank the least recently active goes first. So a live flow goes
// only when every generation held is one, and then the one idle longest: an
// active video call's UDP flows, a packet every few milliseconds, outlast
// every connection that has sat idle since its page loaded. Before, every
// flow but TCP ranked with the unanswered ones, so a new connection at the
// cap retired an active call's flow ahead of any idle connection, and the
// call reset (owner 2026-12-19: rank by recent activity, not protocol). A
// generation an affinity transition reserves stays, as the reaper keeps it
// (detachIdleFlows).
//
// The retirement is the reaper's own: under the parent lock the generation
// leaves flowUpdates, its tuple's route and affinity entries when the tuple is
// still its own, and its client's entry (detachFlowWithLock); with the lock
// released it records its rewards, its source gets the reset or unreachable an
// idle flow gets, and Close returns its pooled buffers (finishRetiredFlows).
// sendUpdate finishes what it retires on the sending goroutine, so the table
// never holds more than the cap and nothing retired waits on the reaper. An
// affinity transition's admission adds its renewal without a retirement, since
// it cancels the generation it replaces; the next new flow takes the excess.
//
// Cost: no scan. Each generation is linked in one of two activity orders, by
// its class at its last packet: not answered, answered. Every packet that
// stamps activityTime (sendUpdate, receiveUpdate) moves its generation to the
// back of its order, in O(1) under the parent lock it already holds, so each
// order runs least recently active first and the cheapest generation is at
// the front of one of the two: a retirement reads two fronts. Ranks need no
// order of their own. A generation done since its last packet waits for the
// reaper, which its cancel woke: it ranks first at a front, and by its class
// behind one. A flow idle past the timeout is at the front of the answered
// order if any is. A flow is answered between two of its packets (the
// answer's own, then the device's next), so one filed unanswered and answered
// since has had no packet after its answer, no live flow, and ranks as
// unanswered. One filed answered whose generation a new SYN restarted since
// ranks as unanswered at the front, and as live behind it until its next
// packet. Memory: three pointers a generation.

// The classes of the activity orders, by a generation's class at its last
// packet.
const (
	multiClientFlowOrderUnanswered = iota
	multiClientFlowOrderAnswered
	multiClientFlowOrderCount
)

// One activity order: generations least recently active first, linked through
// their flowOrderPrev and flowOrderNext. Guarded by the parent stateLock.
type multiClientFlowOrder struct {
	head *multiClientChannelUpdate
	tail *multiClientChannelUpdate
}

// Links an unlinked update at the back.
func (self *multiClientFlowOrder) pushBack(update *multiClientChannelUpdate) {
	update.flowOrder = self
	update.flowOrderPrev = self.tail
	update.flowOrderNext = nil
	if self.tail == nil {
		self.head = update
	} else {
		self.tail.flowOrderNext = update
	}
	self.tail = update
}

// Unlinks an update linked here.
func (self *multiClientFlowOrder) remove(update *multiClientChannelUpdate) {
	if update.flowOrderPrev == nil {
		self.head = update.flowOrderNext
	} else {
		update.flowOrderPrev.flowOrderNext = update.flowOrderNext
	}
	if update.flowOrderNext == nil {
		self.tail = update.flowOrderPrev
	} else {
		update.flowOrderNext.flowOrderPrev = update.flowOrderPrev
	}
	update.flowOrder = nil
	update.flowOrderPrev = nil
	update.flowOrderNext = nil
}

// The class of the activity order the update belongs in now, whatever its
// protocol.
func (self *multiClientChannelUpdate) flowOrderClass() int {
	if self.receivedInbound.Load() {
		return multiClientFlowOrderAnswered
	}
	return multiClientFlowOrderUnanswered
}

// The most generations flowUpdates holds: MaxFlowCount, lowered to the tunnel
// nat's cap when one is set, or 0 for no cap (see MultiClientSettings). Both
// are fixed at construction.
func (self *RemoteUserNatMultiClient) maxFlowCount() int {
	if self.settings == nil {
		return 0
	}
	maxFlowCount := max(0, self.settings.MaxFlowCount)
	if natMaxFlowCount := self.settings.TunnelNat.MaxFlowCount(); 0 < natMaxFlowCount && (maxFlowCount == 0 || natMaxFlowCount < maxFlowCount) {
		maxFlowCount = natMaxFlowCount
	}
	return maxFlowCount
}

// Adds a new generation to flowUpdates at the back of its activity order.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) addFlowUpdateWithLock(update *multiClientChannelUpdate) {
	if self.flowUpdates == nil {
		self.flowUpdates = map[*multiClientChannelUpdate]bool{}
	}
	self.flowUpdates[update] = true
	if update.flowOrder == nil {
		self.flowOrders[update.flowOrderClass()].pushBack(update)
	}
}

// Removes a generation from flowUpdates and its activity order, and gives back
// its count in the flows' ledger (ip_remote_multi_client_flow_memory.go).
//
// called with stateLock
func (self *RemoteUserNatMultiClient) removeFlowUpdateWithLock(update *multiClientChannelUpdate) {
	delete(self.flowUpdates, update)
	if order := update.flowOrder; order != nil {
		order.remove(update)
	}
	update.releaseFlowMemory()
}

// Stamps a packet of the generation, and moves a generation of flowUpdates to
// the back of the activity order of its class now. A probe, which flowUpdates
// does not hold, is only stamped.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) touchFlowUpdateWithLock(update *multiClientChannelUpdate, now time.Time) {
	update.activityTime = monotonicTimeOf(now)
	order := update.flowOrder
	if order == nil {
		return
	}
	next := &self.flowOrders[update.flowOrderClass()]
	if order == next && next.tail == update {
		return
	}
	order.remove(update)
	next.pushBack(update)
}

// Unlinks every activity order, for Close, which clears flowUpdates.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) clearFlowOrdersWithLock() {
	for class := range self.flowOrders {
		order := &self.flowOrders[class]
		for order.head != nil {
			order.remove(order.head)
		}
	}
}

// Where a generation at the front of the order of class stands at the cap, 0
// first (see the file comment).
func flowTableCapRank(update *multiClientChannelUpdate, class int, now time.Time, liveTimeout time.Duration) int {
	switch {
	case update.IsDone():
		return 0
	case class != multiClientFlowOrderAnswered:
		return 1
	case !update.receivedInbound.Load():
		return 1
	case 0 < liveTimeout && liveTimeout <= now.Sub(update.activityTime.time()):
		return 1
	default:
		return 2
	}
}

// The generation to retire for a new one at the cap: of the two fronts, the
// lowest rank, then the least recently active. Nil when every generation
// linked is reserved by an affinity transition. The reserved ones it passes
// are bounded by the live transitions, each joined by its sender.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) flowTableCapVictimWithLock(now time.Time) *multiClientChannelUpdate {
	var liveTimeout time.Duration
	if self.settings != nil {
		liveTimeout = self.settings.MaxFlowCountLiveTimeout
	}
	var victim *multiClientChannelUpdate
	victimRank := 0
	for class := range self.flowOrders {
		update := self.flowOrders[class].head
		for update != nil && self.affinityTransitions[update] != nil {
			update = update.flowOrderNext
		}
		if update == nil {
			continue
		}
		rank := flowTableCapRank(update, class, now, liveTimeout)
		if victim == nil || rank < victimRank || rank == victimRank && update.activityTime.time().Before(victim.activityTime.time()) {
			victim, victimRank = update, rank
		}
	}
	return victim
}

// Retires held generations until a new one fits under the cap, each detached
// as the reaper detaches an idle one. The caller finishes them with no lock
// held (finishRetiredFlows). Retires one, unless an affinity transition's
// renewal took the table past the cap.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) makeFlowRoomWithLock(now time.Time) (retired []retiredMultiClientFlow) {
	maxFlowCount := self.maxFlowCount()
	if maxFlowCount <= 0 {
		return nil
	}
	for maxFlowCount <= len(self.flowUpdates) {
		victim := self.flowTableCapVictimWithLock(now)
		if victim == nil {
			break
		}
		flow := self.detachFlowWithLock(victim)
		flow.flowTableCap = true
		retired = append(retired, flow)
	}
	return retired
}

// Counts the generations the cap retired, and logs at each power of two, an
// unguarded Info line (log.go: abnormal behavior): a table at its cap is one
// whose flows are opening faster than the tunnel nat or the reaper ends them.
func (self *RemoteUserNatMultiClient) addFlowTableCapRetiredCount(count uint64) {
	if count == 0 {
		return
	}
	current := self.flowTableCapRetiredCount.Add(count)
	previous := current - count
	nextPower := uint64(1)
	if 0 < previous {
		nextPower = 1 << uint64(bits.Len64(previous))
	}
	if nextPower <= current {
		self.log.Infof("[multi]flow table at its cap of %d; retired %d flows in all\n", self.maxFlowCount(), current)
	}
}

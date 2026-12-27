// An answered udp flow that loses its exit is moved to another one
// (rebindFlowsWithLock), which opens an upstream of its own for it and can refuse
// to. The flow then moves on to a third exit, and ends when no other takes it.
package connect

import (
	"slices"
	"sync/atomic"
	"time"
)

// How many exits may refuse a flow for one move before it ends. The app hears of
// the end at once, and can go on over tcp.
const movedFlowMaxRefusals = 3

const (
	flowAnsweredBit uint32 = 1 << iota
	flowMovedBit
	// counts the exits that have refused the flow since it was moved
	flowRefusalUnit
)

// flowAnswer is whether an exit has answered a flow, and whether the one that has
// the flow now has. Written with the flow's stateLock held, and read without.
type flowAnswer struct {
	state atomic.Uint32
}

// Whether any exit has answered the flow.
func (self *flowAnswer) Load() bool {
	return self.state.Load()&flowAnsweredBit != 0
}

// Answered by the exit that has the flow, or by none.
func (self *flowAnswer) Store(answered bool) {
	if answered {
		self.state.Store(flowAnsweredBit)
	} else {
		self.state.Store(0)
	}
}

// Whether the exit that has the flow has answered it.
func (self *flowAnswer) byCurrentExit() bool {
	return self.state.Load()&(flowAnsweredBit|flowMovedBit) == flowAnsweredBit
}

// Marks the answer of the exit that has the flow, and returns whether it is the
// exit's first.
func (self *flowAnswer) markCurrentExit() bool {
	if self.byCurrentExit() {
		return false
	}
	self.state.Store(flowAnsweredBit)
	return true
}

// Another exit gets the flow. One that no exit has answered is as before.
func (self *flowAnswer) move() {
	if state := self.state.Load(); state&flowAnsweredBit != 0 {
		self.state.Store(state | flowMovedBit)
	}
}

// Whether another exit has answered the flow, and the one that has it now has not.
func (self *flowAnswer) waitsForNewExit() bool {
	const waits = flowAnsweredBit | flowMovedBit
	return self.state.Load()&waits == waits
}

// How many exits have refused the flow since it was moved.
func (self *flowAnswer) refusalCount() int {
	return int(self.state.Load() / flowRefusalUnit)
}

func (self *flowAnswer) addRefusal() {
	self.state.Add(flowRefusalUnit)
}

func (self *flowAnswer) forgetRefusals() {
	self.state.And(flowRefusalUnit - 1)
}

func quicFlow(ipPath *IpPath) bool {
	return ipPath != nil && ipPath.Protocol == IpProtocolUdp && ipPath.DestinationPort == 443
}

// Whether client has the flow, which another exit has answered and client has
// not.
//
// called with stateLock
func (self *multiClientChannelUpdate) movedToWithLock(client *multiClientChannel) bool {
	return client != nil && self.client.Load() == client &&
		self.receivedInbound.Load() && !self.receivedInbound.byCurrentExit()
}

// movesOnExitLoss is whether a flow goes to another exit when the one that has it
// goes away, if there is another: an answered quic connection does, since its app
// can go on over the new exit.
func (self *RemoteUserNatMultiClient) movesOnExitLoss(update *multiClientChannelUpdate) bool {
	return self.reliabilitySettings().QuicRebindOnExitLoss &&
		update.ipPath.Protocol == IpProtocolUdp &&
		update.ipPath.DestinationPort == 443 &&
		update.receivedInbound.Load()
}

// startMoveWithLock hands an answered flow to another exit because the one that
// has it goes away. Every exit may be asked again: a move after a refusal does
// not come here, so that two exits cannot pass a flow back and forth.
//
// called with stateLock
func (self *multiClientChannelUpdate) startMoveWithLock(client *multiClientChannel) {
	self.dialFailedClients, self.dialFailureSignaledClients = nil, nil
	self.receivedInbound.forgetRefusals()
	self.movedPacket.put(nil)
	self.selectAffinityClient(client)
}

// movedFlowRefused handles client's refusal of the flow ipPath, and returns
// whether client has that flow from a move and has not answered it. The flow goes
// to another exit in one step, or ends: the app hears that the destination is
// unreachable, and its next packet is a new flow's. A flow of a pinned app or site
// ends at the first refusal, since moving on would take it to one more address.
//
// The refusal is remembered for the destination, but is no strike: three of them
// would bench the exit, which resets the tcp flows it carries.
//
// Must be called with no lock held: the candidates are read under the windows'
// locks.
func (self *RemoteUserNatMultiClient) movedFlowRefused(client *multiClientChannel, ipPath *IpPath) bool {
	// called with the parent stateLock
	movedFlow := func() *multiClientChannelUpdate {
		update := self.affinityUpdateWithLock(ipPath)
		// a transition moves its flow itself
		if update == nil || self.affinityTransitions[update] != nil {
			return nil
		}
		update.stateLock.Lock()
		defer update.stateLock.Unlock()
		if !update.movedToWithLock(client) {
			return nil
		}
		return update
	}

	self.stateLock.Lock()
	update := movedFlow()
	self.stateLock.Unlock()
	if update == nil {
		// also every refusal after the first of a burst, which costs no gather
		return false
	}

	offered := self.rebindCandidates(client)
	live := []*multiClientChannel{}
	for _, window := range self.windows {
		live = append(live, window.unorderedClients()...)
	}

	var next *multiClientChannel
	var kept *movedPacket
	moved := false
	var retired []retiredMultiClientFlow
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if movedFlow() != update {
			return
		}
		if !update.pinned && update.receivedInbound.refusalCount()+1 < movedFlowMaxRefusals {
			next = self.movedFlowExitWithLock(update, client, offered, live, time.Now())
		}
		if !func() bool {
			update.stateLock.Lock()
			defer update.stateLock.Unlock()
			// the exit's answer goes before its refusal
			if !update.movedToWithLock(client) {
				return false
			}
			update.dialFailedClients = append(update.dialFailedClients, client)
			update.receivedInbound.addRefusal()
			update.selectAffinityClient(next)
			kept = update.movedPacket.take()
			return true
		}() {
			return
		}
		self.recordDestinationServiceFailureWithLock(client, ipPath)
		if updates, ok := self.clientUpdates[client]; ok {
			delete(updates, update)
			if len(updates) == 0 {
				delete(self.clientUpdates, client)
			}
		}
		if next == nil {
			retired = append(retired, self.detachFlowWithLock(update))
			return
		}
		moved = true
		updates, ok := self.clientUpdates[next]
		if !ok {
			updates = map[*multiClientChannelUpdate]bool{}
			self.clientUpdates[next] = updates
		}
		updates[update] = true
		update.finishServiceRefreshBinding(next)
	}()
	if moved {
		self.reliabilityMetrics.flowReraced()
		self.sendMovedPacket(update, next, kept)
	} else {
		kept.release()
	}
	self.finishRetiredFlows(retired)
	return true
}

// movedFlowExitWithLock is the exit that takes a flow which client refuses, nil
// for none: the one that the rest of its site has gone to, else one of those the
// windows offer, else any that is live, such as the one the flow was moved off.
// Never one that has refused the flow since that move.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) movedFlowExitWithLock(
	update *multiClientChannelUpdate,
	client *multiClientChannel,
	offered []*multiClientChannel,
	live []*multiClientChannel,
	now time.Time,
) *multiClientChannel {
	update.stateLock.Lock()
	refused := append([]*multiClientChannel{client}, update.dialFailedClients...)
	update.stateLock.Unlock()
	hasRefused := func(exit *multiClientChannel) bool {
		return slices.Contains(refused, exit)
	}

	if exit := self.movedFlowSiteExitWithLock(update, func(exit *multiClientChannel) bool {
		return !hasRefused(exit) && exit.supportsIpPath(update.ipPath) &&
			self.rebindUsableWithLock(exit, self.reliabilitySettings().AffinityStickyPastCap, false, now) &&
			self.destinationServiceFailureTimeWithLock(exit, update.ipPath, now).IsZero()
	}, now); exit != nil {
		return exit
	}
	if exit := self.rebindExitWithLock(update, slices.DeleteFunc(slices.Clone(offered), hasRefused), false, now); exit != nil {
		return exit
	}
	return self.rebindExitWithLock(update, slices.DeleteFunc(live, hasRefused), true, now)
}

// movedFlowSiteExitWithLock is the exit that the rest of the flow's site is on, nil
// for none: that of its newest connection, of the ones that their exit has answered
// if there are any, however long it has been there. The site is the flows that share
// a group with this one, as where flows are moved together (rebindFlowsWithLock).
// usable says whether an exit counts.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) movedFlowSiteExitWithLock(
	update *multiClientChannelUpdate,
	usable func(exit *multiClientChannel) bool,
	now time.Time,
) *multiClientChannel {
	var newest *multiClientChannel
	var newestTime time.Time
	newestAnswered := false
	note := func(flow *multiClientChannelUpdate, joinTime time.Time) {
		if flow == nil || flow == update {
			return
		}
		answered := flow.receivedInbound.byCurrentExit()
		if newest != nil && (newestAnswered && !answered || newestAnswered == answered && !joinTime.After(newestTime)) {
			return
		}
		if exit := flow.client.Load(); exit != nil && usable(exit) {
			newest, newestTime, newestAnswered = exit, joinTime, answered
		}
	}
	for _, group := range update.affinityIp4Paths {
		for path, joinTime := range affinityDonorMembers(self.affinityIp4Paths[group], nil, true, now, 0) {
			note(self.ip4PathUpdates[path], joinTime)
		}
	}
	for _, group := range update.affinityIp6Paths {
		for path, joinTime := range affinityDonorMembers(self.affinityIp6Paths[group], nil, true, now, 0) {
			note(self.ip6PathUpdates[path], joinTime)
		}
	}
	return newest
}

// rebindUsableWithLock is whether an exit may take a flow of another one. As a
// last resort every live exit may: a warned or a full one is better than none.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) rebindUsableWithLock(client *multiClientChannel, pastCap bool, lastResort bool, now time.Time) bool {
	if client.IsDone() || client.serviceRefreshReservation.Load() == &serviceRefreshRetiringOwner {
		return false
	}
	if lastResort {
		// never a draining or unhealthy exit's own death in progress: IsDone
		// covers that
		return client.preemptServiceRefresh()
	}
	// a moved flow is a new flow to its replacement: never one that has stopped
	// making progress (ip_remote_multi_client_exit_stall.go)
	return !client.isWarning() && (pastCap || !self.clientAtFlowCapWithLock(client)) && !client.placementStalled(now)
}

// rebindExitWithLock is the candidate that takes a flow of another exit, nil for
// none: one not known to refuse the flow's destination, else the one whose refusal
// is the oldest, as for a new flow (filterDestinationServiceFailures). Of several,
// the one with the fewest flows, then the first.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) rebindExitWithLock(
	update *multiClientChannelUpdate,
	candidates []*multiClientChannel,
	lastResort bool,
	now time.Time,
) *multiClientChannel {
	var best *multiClientChannel
	var bestFailureTime time.Time
	bestCount := 0
	for _, client := range candidates {
		if !self.rebindUsableWithLock(client, false, lastResort, now) || update.ipPath != nil && !client.supportsIpPath(update.ipPath) {
			continue
		}
		failureTime := self.destinationServiceFailureTimeWithLock(client, update.ipPath, now)
		count := len(self.clientUpdates[client])
		order := failureTime.Compare(bestFailureTime)
		if best == nil || order < 0 || order == 0 && count < bestCount {
			best, bestFailureTime, bestCount = client, failureTime, count
		}
	}
	return best
}

// How many destinations of a group sortRebindCandidatesWithLock reads. An exit's
// end can move hundreds of groups under the parent lock.
const rebindSortDestinationMaxCount = 8

// sortRebindCandidatesWithLock puts the candidates that are known to refuse one of
// the first destinations of the flows last, the oldest refusal first, and keeps the
// order of the others.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) sortRebindCandidatesWithLock(
	candidates []*multiClientChannel,
	updates []*multiClientChannelUpdate,
	now time.Time,
) {
	if len(self.destinationServiceFailures) == 0 {
		return
	}
	destinations := make([]*IpPath, 0, rebindSortDestinationMaxCount)
	for _, update := range updates {
		if len(destinations) == cap(destinations) {
			break
		}
		if path := update.ipPath; path != nil && !slices.ContainsFunc(destinations, func(destination *IpPath) bool {
			return destination.Protocol == path.Protocol && destination.DestinationPort == path.DestinationPort &&
				destination.DestinationIp.Equal(path.DestinationIp)
		}) {
			destinations = append(destinations, path)
		}
	}
	failureTimes := map[*multiClientChannel]time.Time{}
	for _, client := range candidates {
		for _, destination := range destinations {
			if failureTime := self.destinationServiceFailureTimeWithLock(client, destination, now); failureTime.After(failureTimes[client]) {
				failureTimes[client] = failureTime
			}
		}
	}
	slices.SortStableFunc(candidates, func(a *multiClientChannel, b *multiClientChannel) int {
		return failureTimes[a].Compare(failureTimes[b])
	})
}

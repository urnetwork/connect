// A site's second connect goes through another exit.
//
// A new tcp flow takes the exit of its site's newest healthy flow for
// AffinityMaxTime. When that exit leaves a connect unanswered, the caller's
// second connect (the dial race of a hosted tunnel, a browser's backup connect)
// took the same exit into the same silence, until the inferred dial failure
// moved the flow (inferredDialFailureTimeout).
//
// With MultiClientSettings.SecondConnectWait, an exit that has left a connect of
// the site unanswered for that long places no new tcp flow of the site. The new
// flow takes another exit of the site, or races secondConnectExitCount others.
// The first connect stays where it is and may still win at its caller, which
// closes the loser: a losing attempt carries handshake packets only.
//
// A site that is being used keeps its address: while the exit carries an open
// connection of the site, new flows keep following it. A pinned flow, a flow to
// a destination pinned to one exit and a profile of one exit never leave
// theirs. A silence counts until inferredDialFailureTimeout, when the inferred
// dial failure takes over.
package connect

import (
	"bytes"
	"slices"
	"time"
)

// How many other exits a second connect races. Two keep it from depending on one
// exit that refuses the packet, and bound what a slow site costs: a race for a
// site without an exit asks every exit of the window.
const secondConnectExitCount = 2

// The flows of one site, as a new flow's placement groups them: the same
// destination, or a shared affinity group.
type secondConnectSite struct {
	path   *IpPath
	groups []IpPath
}

// Must be called with the parent stateLock, under which a flow's groups change.
func (self *secondConnectSite) hasWithLock(update *multiClientChannelUpdate) bool {
	path := update.ipPath
	if path == nil {
		return false
	}
	if path.Version == self.path.Version && path.DestinationPort == self.path.DestinationPort &&
		bytes.Equal(path.DestinationIp, self.path.DestinationIp) {
		return true
	}
	for i := range self.groups {
		switch path.Version {
		case 4:
			if update.affinityIp4Paths.has(self.groups[i].ToIp4Path()) {
				return true
			}
		case 6:
			if update.affinityIp6Paths.has(self.groups[i].ToIp6Path()) {
				return true
			}
		}
	}
	return false
}

// Must be called with the parent stateLock.
func (self *RemoteUserNatMultiClient) secondConnectSiteWithLock(path *IpPath) secondConnectSite {
	site := secondConnectSite{path: path}
	if self.settings.DestinationAffinity {
		site.groups = self.appendAffinityIpPathsWithLock(nil, path)
	}
	return site
}

// The exits that have left a connect of update's site unanswered for
// SecondConnectWait, nil for nearly every flow. A flow that keeps its exit
// whatever its site does has none: a pinned flow, a flow to a destination
// pinned to one exit, any flow but a new tcp connect.
//
// Every connect that can count sent its last packet within
// inferredDialFailureTimeout and has no answer, so the scan reads the back of
// the unanswered activity order (ip_remote_multi_client_flow_table_cap.go) that
// far and no other flow of the device. Only a connect that waits pays for
// naming the site.
//
// Must be called with stateLock. Per-flow locks are leaves.
func (self *RemoteUserNatMultiClient) silentExitsWithLock(update *multiClientChannelUpdate, now time.Time) []*multiClientChannel {
	if self.settings == nil || self.settings.SecondConnectWait <= 0 ||
		update == nil || update.pinned || update.exitPinned {
		return nil
	}
	path := update.ipPath
	if path == nil || path.Protocol != IpProtocolTcp || !path.Syn || path.Ack {
		return nil
	}
	var exits []*multiClientChannel
	var site secondConnectSite
	for flow := self.flowOrders[multiClientFlowOrderUnanswered].tail; flow != nil; flow = flow.flowOrderPrev {
		// the flow being placed is filed before its first packet is stamped,
		// and a flow without a time says nothing about those before it
		if flow == update || flow.activityTime.IsZero() {
			continue
		}
		if inferredDialFailureTimeout <= now.Sub(flow.activityTime.time()) {
			break
		}
		exit := flow.connectUnanswered(self.settings.SecondConnectWait, now)
		if exit == nil || slices.Contains(exits, exit) {
			continue
		}
		if site.path == nil {
			// one address for everything is what a profile of one exit asks for
			if _, windowSize, ok := self.config.Load().performanceProfile.FixedWindow(); ok && windowSize.FixedWindowSize == 1 {
				return nil
			}
			site = self.secondConnectSiteWithLock(path)
		}
		if site.hasWithLock(flow) {
			exits = append(exits, exit)
		}
	}
	return exits
}

// Reports whether client carries an open connection of update's site. It reads
// every flow of the exit, and only a silent exit is asked.
//
// Must be called with stateLock and without client's.
func (self *RemoteUserNatMultiClient) siteOpenWithLock(update *multiClientChannelUpdate, client *multiClientChannel) bool {
	site := self.secondConnectSiteWithLock(update.ipPath)
	for flow := range self.clientUpdates[client] {
		if flow != nil && flow != update && flow.connectionOpen() && site.hasWithLock(flow) {
			return true
		}
	}
	return false
}

// Reports whether client has left a connect of update's site unanswered for
// SecondConnectWait and carries no open connection of it, so that a new flow of
// the site goes elsewhere.
//
// Must be called with stateLock and without client's.
func (self *RemoteUserNatMultiClient) connectUnansweredWithLock(
	update *multiClientChannelUpdate,
	client *multiClientChannel,
	now time.Time,
) bool {
	return slices.Contains(self.silentExitsWithLock(update, now), client) && !self.siteOpenWithLock(update, client)
}

// The exits a flow races: its candidates, or for a second connect the first
// secondConnectExitCount of those that have not left the site's connect
// unanswered. When every candidate has, the silence says nothing about one
// exit, and the first of them all are raced.
//
// Takes stateLock.
func (self *RemoteUserNatMultiClient) secondConnectCandidates(
	candidates []*multiClientChannel,
	update *multiClientChannelUpdate,
) []*multiClientChannel {
	if self.settings.SecondConnectWait <= 0 || len(candidates) <= 1 {
		return candidates
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	silentExits := self.silentExitsWithLock(update, time.Now())
	if len(silentExits) == 0 {
		return candidates
	}
	answering := make([]*multiClientChannel, 0, len(candidates))
	for _, client := range candidates {
		if !slices.Contains(silentExits, client) || self.siteOpenWithLock(update, client) {
			answering = append(answering, client)
		}
	}
	if len(answering) == len(candidates) {
		return candidates
	}
	if len(answering) == 0 {
		answering = candidates
	}
	return answering[:min(len(answering), secondConnectExitCount)]
}

// The exit that took this flow's tcp connect at least wait ago and has answered
// nothing, within the time the inferred dial failure gives it, or nil.
func (self *multiClientChannelUpdate) connectUnanswered(wait time.Duration, now time.Time) *multiClientChannel {
	if self.receivedInbound.Load() || self.IsDone() ||
		self.ipPath == nil || self.ipPath.Protocol != IpProtocolTcp {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.synWaitStart.IsZero() || self.sourceReset.Load() {
		return nil
	}
	waited := now.Sub(self.synWaitStart.time())
	if waited < wait || inferredDialFailureTimeout <= waited {
		return nil
	}
	return self.synWaitClient
}

// Reports whether the flow has been answered and neither side has begun to
// close it.
func (self *multiClientChannelUpdate) connectionOpen() bool {
	if !self.receivedInbound.Load() || self.IsDone() || self.sourceReset.Load() {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return !self.egressFinSeen && !self.ingressFinSeen
}

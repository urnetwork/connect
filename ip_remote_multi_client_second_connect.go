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

// Reports whether client has left a connect of update's site unanswered for
// SecondConnectWait and carries no open connection of it, so that a new flow of
// the site goes elsewhere.
//
// clientUpdates bounds the scan to the exit's own flows, and only an exit with
// an unanswered connect pays for naming the site.
//
// Must be called with stateLock and without client's. Per-flow locks are
// leaves.
func (self *RemoteUserNatMultiClient) connectUnansweredWithLock(
	update *multiClientChannelUpdate,
	client *multiClientChannel,
	now time.Time,
) bool {
	if self.settings == nil || self.settings.SecondConnectWait <= 0 ||
		update == nil || update.pinned || update.exitPinned || client == nil {
		return false
	}
	path := update.ipPath
	if path == nil || path.Protocol != IpProtocolTcp || !path.Syn || path.Ack {
		return false
	}
	wait := self.settings.SecondConnectWait
	flows := self.clientUpdates[client]
	unanswered := false
	for flow := range flows {
		if flow != update && flow.connectUnanswered(client, wait, now) {
			unanswered = true
			break
		}
	}
	if !unanswered {
		return false
	}
	// one address for everything is what a profile of one exit asks for
	if _, windowSize, ok := self.config.Load().performanceProfile.FixedWindow(); ok && windowSize.FixedWindowSize == 1 {
		return false
	}

	var groupArray [4]IpPath
	site := secondConnectSite{path: path}
	if self.settings.DestinationAffinity {
		site.groups = self.appendAffinityIpPathsWithLock(groupArray[:0], path)
	}
	unanswered = false
	for flow := range flows {
		if flow == nil || flow == update || !site.hasWithLock(flow) {
			continue
		}
		if flow.connectionOpen() {
			return false
		}
		unanswered = unanswered || flow.connectUnanswered(client, wait, now)
	}
	return unanswered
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
	now := time.Now()
	answering := make([]*multiClientChannel, 0, len(candidates))
	self.stateLock.Lock()
	for _, client := range candidates {
		if !self.connectUnansweredWithLock(update, client, now) {
			answering = append(answering, client)
		}
	}
	self.stateLock.Unlock()
	if len(answering) == len(candidates) {
		return candidates
	}
	if len(answering) == 0 {
		answering = candidates
	}
	return answering[:min(len(answering), secondConnectExitCount)]
}

// Reports whether client took this flow's tcp connect at least wait ago and has
// answered nothing, within the time the inferred dial failure gives it.
func (self *multiClientChannelUpdate) connectUnanswered(client *multiClientChannel, wait time.Duration, now time.Time) bool {
	if self == nil || self.receivedInbound.Load() || self.IsDone() ||
		self.ipPath == nil || self.ipPath.Protocol != IpProtocolTcp {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.synWaitClient != client || self.synWaitStart.IsZero() || self.sourceReset.Load() {
		return false
	}
	waited := now.Sub(self.synWaitStart.time())
	return wait <= waited && waited < inferredDialFailureTimeout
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

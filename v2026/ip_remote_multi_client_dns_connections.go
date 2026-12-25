// The tunnel's DNS connections prefer different exits. A question whose first
// server is slow is asked of a second one, over that server's own connection
// (DohSettings.DohServerWarmStagger). That helps only while the two connections
// do not wait in one queue, behind the same downloads.
//
// So a new DNS connection prefers an exit that carries no connection to another
// DNS server. It is a preference in the race, not a smaller offer: every exit
// offered is asked, and the first to answer still wins unless it carries another
// DNS connection already. Then the race waits for an exit that carries none,
// DnsExitWaitTimeout from the first answer at most, and goes to the first answer
// when none comes. So an exit that answers nothing costs a DNS connection that
// wait and no retry, two connections that open at the same moment part too, and
// where one exit is offered there is no race and nothing changes.
//
// An exit is preferred only where it carries every kind of flow that the ones
// that answered carry (carriesAllOf), since the sites whose names it answers
// follow it.
//
// The preference places a connection as it opens. Two that share an exit already
// stay as they are, since moving one costs a new handshake. A new DNS connection
// follows no affinity group either: the addresses of servers in use at the same
// time come to share a group (ClusterAffinityFallback), and with it an exit. It
// still joins its groups, so what follows a DNS connection there does as before,
// but only where the group has no other connection to follow: a DNS connection that
// opens again can be on another exit than the site it shares the group with.
package connect

import (
	"slices"
	"time"
)

// prefersExitWithoutDns reports whether a flow has the preference: it is a DNS
// connection of the tunnel, and the user did not fix the number of exits to one.
// Then every connection belongs on that one, also while the window still holds
// others.
func (self *RemoteUserNatMultiClient) prefersExitWithoutDns(dnsConnection bool) bool {
	if !dnsConnection || self.settings.DnsExitWaitTimeout <= 0 {
		return false
	}
	if config := self.config.Load(); config != nil {
		if _, windowSize, ok := config.performanceProfile.FixedWindow(); ok && windowSize.FixedWindowSize == 1 {
			return false
		}
	}
	return true
}

// dnsConnectionExits is the providers that carry a DNS connection of the tunnel
// to another server than ipPath's. A connection to the same server is one that
// this connection replaces.
func (self *RemoteUserNatMultiClient) dnsConnectionExits(ipPath *IpPath) map[MultiHopId]bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	exits := map[MultiHopId]bool{}
	for update := range self.flowUpdates {
		if !update.dnsConnection || update.IsDone() || update.ipPath.DestinationIp.Equal(ipPath.DestinationIp) {
			continue
		}
		if client := update.client.Load(); client != nil && !client.IsDone() {
			exits[client.Destination()] = true
		}
	}
	return exits
}

// dnsRaceFieldWithLock narrows the exits that answered a DNS connection's race
// to those it prefers. When there is none it returns them all, and until when the
// race may wait for an exit that has not answered yet: zero when none is left or
// the time is over. An exit that ended since its answer is none of them: while the
// race waits the flow is on no exit, so nothing would reset it.
//
// called with the update's stateLock
func (self *multiClientChannelUpdateRace) dnsRaceFieldWithLock(
	answered []*multiClientChannel,
	dnsExits map[MultiHopId]bool,
	waitTimeout time.Duration,
) (field []*multiClientChannel, waitUntil time.Time) {
	answered = slices.DeleteFunc(answered, (*multiClientChannel).IsDone)
	prefers := func(client *multiClientChannel) bool {
		return !dnsExits[client.Destination()] && client.carriesAllOf(answered)
	}
	var firstAnswerTime time.Time
	for _, client := range answered {
		if prefers(client) {
			field = append(field, client)
		}
		if answerTime := self.clientStates[client].receiveTime; firstAnswerTime.IsZero() || answerTime.Before(firstAnswerTime) {
			firstAnswerTime = answerTime
		}
	}
	if 0 < len(field) || len(answered) == 0 {
		return field, time.Time{}
	}
	if end := firstAnswerTime.Add(waitTimeout); time.Now().Before(end) {
		for client, state := range self.clientStates {
			if len(state.packets) == 0 && !client.IsDone() && prefers(client) {
				return answered, end
			}
		}
	}
	return answered, time.Time{}
}

// waitRaceCompletion puts a race that was taken to be completed back among the
// pending completions until the deadline. The next exit to answer completes it
// before that (completeEarly). False when the race is to be completed now.
//
// called with the update's stateLock
func (self *RemoteUserNatMultiClient) waitRaceCompletion(race *multiClientChannelUpdateRace, deadline time.Time) bool {
	if self.raceCompletionTimer == nil {
		// bare fixtures complete a race once, on a timer of its own
		return false
	}
	self.raceCompletionLock.Lock()
	defer self.raceCompletionLock.Unlock()
	if race.ctx.Err() != nil || race.completionLinked {
		return false
	}
	race.completionEnded = false
	race.completionDeadline = deadline
	self.linkRaceCompletionWithLock(race)
	if self.raceCompletionHead == race {
		self.armRaceCompletionWithLock()
	}
	return true
}

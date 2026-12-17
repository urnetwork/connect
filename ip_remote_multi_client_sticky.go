package connect

// ip_remote_multi_client_sticky.go — the user's Fixed IP (a "sticky" window).
//
// Every app maps its Fixed IP toggle to window min = max = 1, which the sdk
// turns into a fixed profile with FixedWindowSize 1. The user asked for one
// egress ip for the session, so a sticky window:
//   - holds no standing-reserve spare (standingReserveTarget): a spare is a
//     second selectable exit, and new flows could leave on its ip,
//   - never drains its exit on the lifetime clock (lifetimeDrainDue), which
//     also skips the drain's quic migration,
//   - never gives its exit's slot to a candidate of another capability: no
//     family swap for ipv6 (ip_remote_multi_client_family.go) and no udp swap
//     (udpSwapShortfall). A v6-capable exit is still asked for first when the
//     window forms or replaces a lost exit,
//   - dials the same provider again when its exit is lost to transport loss
//     rather than to a verdict (stickyRedial), so a provider that is still
//     online comes back with the same egress ip.
//
// The exit is then replaced only when it is lost: sustained unhealthy, a
// send-stall conviction, a blackhole verdict, or transport loss. Rotation in
// auto mode and in fixed profiles of any other size is unchanged.
//
// Threading: the predicate reads the window profile under the window
// stateLock. The pending re-dial has its own small lock and never takes the
// window lock, so it may be used from the resize pass, the enumerator and
// SetPerformanceProfile alike.

import (
	"sync"
	"time"
)

// Reports whether a performance profile is the user's Fixed IP: a fixed window
// type sized to exactly one exit. It reads the profile, never
// settings.WindowSizes: auto mode's internal speed window is FixedWindowSize 1
// too, and it keeps rotating as designed.
func stickyExitProfile(performanceProfile *PerformanceProfile) bool {
	_, windowSize, ok := performanceProfile.FixedWindow()
	return ok && windowSize.FixedWindowSize == 1
}

// Reports whether this window holds the user's Fixed IP. See stickyExitProfile.
func (self *multiClientWindow) stickyExit() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return stickyExitProfile(self.performanceProfile)
}

// Reports whether a healthy client is past its removeTime and is drain-warned
// this pass. Draining is rotation policy, not a health verdict (see the drain
// branch in resize). A sticky window never drains on the clock: the user asked
// for a stable egress ip, so its exit is replaced only when it is lost. A zero
// removeTime (MaxClientLifetime 0, rotation disabled) never drains either.
func lifetimeDrainDue(stats *clientWindowStats, now time.Time, stickyExit bool) bool {
	return !stickyExit && !stats.removeTime.IsZero() && stats.removeTime.Before(now)
}

// The exit a sticky window lost to an outage of ours (lostToOurOutage): the
// window's own route to the provider went down, which says nothing against the
// provider. The next discovery round asks the platform for that provider first
// (see enumerateStickyRedial). A verdict against the provider (blackhole, send
// stall, sustained unhealthy) is never remembered for a re-dial: those exits
// are replaced by Fixed IP's backup when the profile names one
// (stickyBackupLoss, ip_remote_multi_client_sticky_backup.go), else by
// discovery as before.
//
// One pending exit at most. The zero value is ready, so bare test windows
// need no setup.
type stickyRedial struct {
	stateLock   sync.Mutex
	destination MultiHopId
	stats       DestinationStats
	pending     bool
}

// Holds a lost exit for the next discovery round, replacing any exit already
// held.
func (self *stickyRedial) Remember(destination MultiHopId, stats DestinationStats) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.destination = destination
	self.stats = stats
	self.pending = true
}

// Hands the held exit to one discovery round and clears it, so an exit that
// does not come back costs one platform round trip, not a retry loop.
func (self *stickyRedial) Take() (destination MultiHopId, stats DestinationStats, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.pending {
		return
	}
	destination, stats, ok = self.destination, self.stats, true
	self.destination = MultiHopId{}
	self.stats = DestinationStats{}
	self.pending = false
	return
}

// Drops the held exit: the user changed the profile or asked for new exits, and
// either way the old exit is no longer what they want back.
func (self *stickyRedial) Forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.destination = MultiHopId{}
	self.stats = DestinationStats{}
	self.pending = false
}

// Reports whether a window client was lost to an outage of ours rather than
// to evidence against its provider: its route set stayed empty for the whole
// migration grace (errTransportDownTimeout), or it ended while its route set
// was empty. The second is what most outages of ours end as: a send into the
// outage outlives the window client's send-ack lifetime
// (MultiClientSettings.AckTimeout: 12 s on an app device, 30 s by default),
// which closes the send sequence ("Send sequence closed.") and ends the
// channel well before the grace (60 s) can. Nothing the channel sent could
// leave the device, so that says nothing against the provider either. A
// cancellation (the user's removal, a drain, a shuffle, a close) is neither.
func lostToOurOutage(client *multiClientChannel, err error) bool {
	switch windowRemovalCauseOf(err) {
	case windowRemovalTransportDown:
		return true
	case windowRemovalVerdict:
		return client.endedInOurOutage()
	default:
		return false
	}
}

// Records an exit the resize pass removes, when the window is sticky and the
// removal is an outage of ours (lostToOurOutage) rather than a verdict.
// Reports whether it was remembered.
func (self *multiClientWindow) rememberStickyRedial(client *multiClientChannel, err error, stickyExit bool) bool {
	if !stickyExit || !lostToOurOutage(client, err) || client.args == nil {
		return false
	}
	self.stickyRedial.Remember(client.args.Destination, client.args.DestinationStats)
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"sticky_redial",
		"exit", client.ClientId(),
		"provider", client.args.Destination.Tail(),
		"action", "remember",
	))
	return true
}

// Runs ahead of a discovery round: when the window holds a lost exit
// (stickyRedial) it asks the generator for that provider by client id, and ok
// reports a round of that one destination. The platform still applies its
// exclusions to a named provider, so an answer without it falls back to
// discovery in the same round. A platform that cannot be reached keeps the exit
// pending for the enumerator's retry, which repeats the round. The destination
// the window held is dialed with the stats it was discovered with: a named
// answer carries no location or address family, and the egress is the provider
// either way. With no lost exit held, an exit lost to a verdict is replaced
// by Fixed IP's backup (enumerateStickyBackupLoss), so is a backup a new one
// retired (enumerateStickyBackupSwitch), and a backup place whose last try
// failed tries its next provider (enumerateStickyPlaceTries).
func (self *multiClientWindow) enumerateStickyRedial(
	excludeDestinations []MultiHopId,
	rankMode string,
) (redial enumeratedDestination, ok bool, err error) {
	destination, stats, pending := self.stickyRedial.Take()
	if !pending {
		if redial, ok, err = self.enumerateStickyBackupLoss(excludeDestinations, rankMode); ok || err != nil {
			return
		}
		if redial, ok, err = self.enumerateStickyBackupSwitch(excludeDestinations, rankMode); ok || err != nil {
			return
		}
		redial, ok = self.enumerateStickyPlaceTries(excludeDestinations, rankMode)
		return redial, ok, nil
	}
	if !self.stickyExit() {
		return
	}
	if _, fixed := self.generator.FixedDestinationSize(); fixed {
		// a fixed destination set already names its providers
		return
	}
	// a fixed exit the window moved off goes first, ahead of the exit it
	// lost since (ip_remote_multi_client_sticky_backup.go)
	primary, primaryOk, err := self.enumerateStickyPrimary(destination, excludeDestinations, rankMode)
	if err != nil {
		self.stickyRedial.Remember(destination, stats)
		return enumeratedDestination{}, false, err
	}
	if primaryOk {
		return primary, true, nil
	}
	clientIdGenerator, capable := self.generator.(MultiClientGeneratorWithClientId)
	if !capable {
		return
	}
	answer, err := windowGeneratorCall(
		self.ctx,
		self.settings.WindowGeneratorTimeout,
		func() (capabilityDiscovery, error) {
			// a sticky window's one exit is the one being replaced
			return self.lookupClientId(
				clientIdGenerator,
				destination.Tail(),
				excludeDestinations,
				nil,
				rankMode,
			)
		},
		nil,
	)
	if err != nil {
		self.stickyRedial.Remember(destination, stats)
		return enumeratedDestination{}, false, err
	}
	for candidate, candidateStats := range answer.destinations {
		if candidate.Tail() == destination.Tail() {
			loggerOrDefault(self.log).Infof("%s\n", relEvent(
				"sticky_redial",
				"provider", destination.Tail(),
				"action", "dial",
			))
			// a primary the window moved off is back
			self.stickyPrimary.ForgetDestination(destination)
			return enumeratedDestination{
				destination:  destination,
				stats:        relabelledStats(stats, candidateStats, answer.selectorMode),
				stickyRedial: true,
			}, true, nil
		}
	}
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"sticky_redial",
		"provider", destination.Tail(),
		"action", "unavailable",
	))
	// the fixed exit is offline: Fixed IP's backup, before discovery
	// (ip_remote_multi_client_sticky_backup.go)
	if backup, ok := self.enumerateStickyBackup(destination, stats, excludeDestinations, rankMode); ok {
		return backup, true, nil
	}
	return enumeratedDestination{}, false, nil
}

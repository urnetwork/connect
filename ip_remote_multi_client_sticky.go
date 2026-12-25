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
// The exit that follows a lost fixed exit is the one the user named: the same
// provider again, or Fixed IP's backup
// (ip_remote_multi_client_sticky_backup.go). The enumerator may hold a
// discovery candidate it minted ahead, for up to WindowExpandArgsTimeout, and a
// pass takes what is held first, so such a candidate took the named exit's
// place: the user's egress ip changed, or the backup was never used. The window
// counts each exit the user named as it becomes due (rememberStickyNamed), a
// round takes one with the count it is due under (takeStickyNamed), every
// candidate carries the count it was listed or taken under, and a pass returns
// one listed before the newest unbuilt, as it returns one listed under a
// retired profile (stickyNamedRefuses). A window that is not sticky never
// counts, so a candidate held for it fills its next hole as before.
//
// Threading: the predicate reads the window profile under the window
// stateLock. The pending re-dial has its own small lock and never takes the
// window lock, so it may be used from the resize pass, the enumerator and
// SetPerformanceProfile alike. The count and the three slots of exits due
// are remembered and taken under the window's stickyNamedLock, which orders
// after the window stateLock and before the slots' own locks.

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
// discovery as before. So is one asked for again here that stays silent for more
// than one evaluation.
//
// One pending exit at most. What its stats keep is counted in the window's
// ledger while it is held (ip_remote_multi_client_window_records.go). The
// zero value is ready, so bare test windows need no setup.
type stickyRedial struct {
	stateLock   sync.Mutex
	destination MultiHopId
	stats       DestinationStats
	pending     bool
	memory      windowRecordMemory
}

// Counts what the held exit's stats keep in the window's ledger.
//
// called with stateLock
func (self *stickyRedial) settleMemoryWithLock() {
	byteCount := ByteCount(0)
	if self.pending {
		byteCount = destinationStatsByteCount(self.stats)
	}
	self.memory.settleWithLock(byteCount)
}

// Gives back what the slot counts in the window's ledger, for the window's
// close; the slot counts nothing after.
func (self *stickyRedial) endMemory() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memory.endWithLock()
}

// Holds a lost exit for the next discovery round, replacing any exit already
// held. The window remembers through rememberStickyNamed, which counts it.
func (self *stickyRedial) Remember(destination MultiHopId, stats DestinationStats) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.destination = destination
	self.stats = stats
	self.pending = true
	self.settleMemoryWithLock()
}

// Holds an exit a round took but could not ask for, for the enumerator's
// retry. It was due already, so it counts nothing, and an exit remembered
// since the round took it stays.
func (self *stickyRedial) Restore(destination MultiHopId, stats DestinationStats) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.pending {
		return
	}
	self.destination = destination
	self.stats = stats
	self.pending = true
	self.settleMemoryWithLock()
}

// Whether an exit is held.
func (self *stickyRedial) Pending() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.pending
}

// Hands the held exit to one discovery round and clears it, so an exit the
// platform does not answer costs one round trip, not a retry loop.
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
	self.settleMemoryWithLock()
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
	self.settleMemoryWithLock()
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
	self.rememberStickyNamed(&self.stickyRedial, client.args.Destination, client.args.DestinationStats)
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
// either way. A lost exit dialed here that does not answer its evaluation is asked
// for again, a few times at most, and then leaves the next round to Fixed IP's
// backup, or to discovery with none (noteStickyExitFailed). With no lost exit
// held, an exit lost to a verdict is replaced by Fixed IP's backup
// (enumerateStickyBackupLoss), so is a backup a new one retired
// (enumerateStickyBackupSwitch), and a backup place whose last try failed tries
// its next provider (enumerateStickyPlaceTries). generation is the count of
// named exits due that the round lists under, read as the exit is taken
// (takeStickyNamed), in every outcome.
func (self *multiClientWindow) enumerateStickyRedial(
	excludeDestinations []MultiHopId,
	rankMode string,
) (redial enumeratedDestination, ok bool, generation uint64, err error) {
	taken := self.takeStickyNamed()
	generation = taken.generation
	switch taken.slot {
	case nil:
		redial, ok = self.enumerateStickyPlaceTries(excludeDestinations, rankMode)
		return
	case &self.stickyBackupLoss:
		redial, ok, err = self.enumerateStickyBackupLoss(taken.destination, taken.stats, excludeDestinations, rankMode)
		return
	case &self.stickyBackupSwitch:
		redial, ok, err = self.enumerateStickyBackupSwitch(taken.destination, taken.stats, excludeDestinations, rankMode)
		return
	}
	destination, stats := taken.destination, taken.stats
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
		self.stickyRedial.Restore(destination, stats)
		return enumeratedDestination{}, false, generation, err
	}
	if primaryOk {
		return primary, true, generation, nil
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
		self.stickyRedial.Restore(destination, stats)
		return enumeratedDestination{}, false, generation, err
	}
	for candidate, candidateStats := range answer.destinations {
		if candidate.Tail() == destination.Tail() {
			loggerOrDefault(self.log).Infof("%s\n", relEvent(
				"sticky_redial",
				"provider", destination.Tail(),
				"action", "dial",
			))
			// a primary the window moved off is back
			primary, _, _, waitedFor := self.stickyPrimary.Get()
			back := waitedFor && primary == destination
			self.stickyPrimary.ForgetDestination(destination)
			return enumeratedDestination{
				destination:    destination,
				stats:          relabelledStats(stats, candidateStats, answer.selectorMode),
				stickyRedial:   true,
				stickyLostExit: !back,
				stickyBackExit: back,
			}, true, generation, nil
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
		return backup, true, generation, nil
	}
	return enumeratedDestination{}, false, generation, nil
}

// An exit the user named, taken for a round with the count it is due under.
// slot is nil with none due; generation is then the count a round lists
// under.
type stickyNamedTake struct {
	slot        *stickyRedial
	destination MultiHopId
	stats       DestinationStats
	generation  uint64
}

// Holds an exit the user named for the next round in slot, one of the
// window's stickyRedial, stickyBackupLoss or stickyBackupSwitch, and counts it:
// a candidate listed before is of no use (stickyNamedRefuses). Takes
// stickyNamedLock, then the slot's, so it may be called under the window
// stateLock, as checkStickyPrimary does to remember with what it reads.
func (self *multiClientWindow) rememberStickyNamed(slot *stickyRedial, destination MultiHopId, stats DestinationStats) {
	self.stickyNamedLock.Lock()
	defer self.stickyNamedLock.Unlock()
	slot.Remember(destination, stats)
	self.stickyNamedCount += 1
}

// Takes the first exit the user named that is due, in the order a round asks
// for them: the fixed exit lost or back (stickyRedial), then the fixed exit
// lost to a verdict (stickyBackupLoss), then the backup a new one retired
// (stickyBackupSwitch), with the count, as one step. A round reads its count
// here, so an exit remembered while it lists is either the one it takes or
// newer than its count.
func (self *multiClientWindow) takeStickyNamed() stickyNamedTake {
	self.stickyNamedLock.Lock()
	defer self.stickyNamedLock.Unlock()
	for _, slot := range []*stickyRedial{&self.stickyRedial, &self.stickyBackupLoss, &self.stickyBackupSwitch} {
		if destination, stats, ok := slot.Take(); ok {
			return stickyNamedTake{
				slot:        slot,
				destination: destination,
				stats:       stats,
				generation:  self.stickyNamedCount,
			}
		}
	}
	return stickyNamedTake{generation: self.stickyNamedCount}
}

// How many exits the user named became due in this window
// (rememberStickyNamed), and whether one is still to be asked for by name. A
// window that is not sticky stays at zero.
func (self *multiClientWindow) stickyNamedGeneration() (generation uint64, pending bool) {
	self.stickyNamedLock.Lock()
	defer self.stickyNamedLock.Unlock()
	pending = self.stickyRedial.Pending() || self.stickyBackupLoss.Pending() || self.stickyBackupSwitch.Pending()
	return self.stickyNamedCount, pending
}

// Whether a candidate would take the place of an exit the user named: it was
// listed or taken before that exit became due, or listed by plain discovery
// while the exit is still to be asked for. A round that asks for the exit and
// gets no answer lists the candidates that may take its place, under the count
// it took the exit with. A fixed generator's destinations are the user's own
// choice.
func (self *multiClientWindow) stickyNamedRefuses(args *multiClientChannelArgs) bool {
	if args.deferredClientArgs || args.FixedDestination {
		return false
	}
	generation, pending := self.stickyNamedGeneration()
	return args.stickyNamedGeneration != generation || pending && !args.stickyRedial
}

package connect

// ip_remote_multi_client_sticky_backup.go -- Fixed IP's backup (the sdk's
// advanced provider settings): the exit or place a sticky window falls back to
// while its fixed exit is offline, and the way back once it returns.
//
// The window loses its fixed exit in one of two ways:
//
//   - To an outage of ours (lostToOurOutage): the next round asks for the
//     fixed exit by name first (enumerateStickyRedial). When the platform does
//     not answer it, the exit is offline, and when the profile names a backup
//     (PerformanceProfile.FixedIpBackup) the same round asks for the backup
//     before plain discovery. When the platform still answers it but the exit
//     does not answer its evaluation, the next round asks for it by name once
//     more, and so it does after an evaluation that failed for a reason of the
//     device's own. An exit silent then too carries no traffic, whatever the
//     platform knows of it: from then on it is an exit lost to a verdict, the
//     next case (noteStickyExitFailed). So is, after one evaluation, the
//     primary that is back but silent.
//   - To a verdict against the provider (blackhole, send stall, a send the
//     provider never acknowledged within the send-ack lifetime, sustained
//     unhealthy): the provider stopped carrying the window's traffic, which is
//     what an exit that went offline looks like from here (the setting's own
//     words in the apps: "Used only if the fixed exit goes offline"). The next
//     round asks for the backup before plain discovery, and never for the
//     lost exit (stickyBackupLoss, enumerateStickyBackupLoss).
//
// The backup is an exit asked for by name, through lookupClientId, as the
// fixed exit is asked for, or a place or collection found through a discovery
// of that spec (MultiClientGeneratorWithSpecs). It is evaluated alone, as a
// re-dial is, so a faster candidate cannot take its slot. Of a place the window
// tries one provider at a time, lowest id first, never the lost exit and never
// one the generator excludes (a provider the user removed), and moves on to
// the next one each round its last try did not reach the window, up to
// MultiClientSettings.StickyBackupPlaceTryCount (owner, 2026-12-08: "Try
// others there first"; stickyPlaceTries). A backup the platform does not
// answer, a place out of tries, or a backup that is the lost exit itself falls
// back to discovery in the same round. A user's removal of the fixed exit is
// neither loss: it is a cancellation, and discovery replaces the exit from the
// same destination as before (owner, 2026-12-08: "Keep: pick another exit").
//
// After an outage of ours the window remembers the fixed exit as its primary
// while it holds any other exit, the backup or what discovery found when the
// backup was not there either, and asks for the primary by name every
// MultiClientSettings.StickyPrimaryRecheckInterval. Once the platform answers
// it, the window retires the exit it holds and the next round dials the
// primary again, as a re-dial. A lost exit of a window on its backup is asked
// for by name as before; the primary goes first.
//
// After a verdict the window stays on the backup (owner, 2026-12-08: "after a
// verdict, stay on the backup"): the verdict is evidence against the provider,
// and returning to a provider the platform still answers but that carries
// nothing would trade the backup for the same verdict again at every recheck.
//
// A new backup while the window holds the backup it dialed switches to the new
// one at once, and the fixed exit's way back carries over unchanged (owner,
// 2026-12-08: "a backup change while on the backup switches to the new backup
// now, and the fixed exit's return rule (outage or verdict) carries over
// unchanged"; switchStickyBackup): after an outage of ours the fixed exit is
// still waited for and goes first, after a verdict it is not. The switch is no
// loss, so the new backup may be the provider the window left (a place that
// holds it). A backup cleared, a new backup that names the exit the window
// holds, or a new backup while the window holds any other exit changes nothing
// the window holds. Any other profile change, or a shuffle, forgets the
// primary and stops the wait for it, and forgets a pending verdict loss or
// switch and the backup the window holds too.
//
// The same holds while the window is still on its way to the backup it
// dialed: asking for it, building or evaluating its candidate, or about to
// dial it again after an outage of ours. The switch used to find no client of
// the backup then and change nothing, so the candidate was installed and the
// window stayed on the backup the user had replaced until its next loss. The
// window keeps the backup spec it dialed each backup for (stickyBackupHeld), and
// neither builds nor installs a named dial of it once the profile names
// another backup (stickyBackupRetires, read at install under the stateLock the
// new backup is installed under): the refusal retires it as the switch does,
// and the next round asks for the new backup (retireStickyBackupDial).
//
// Threading: the primary, the verdict loss, the switch, the backup held and
// the place tries each have their own small lock and never take the window
// lock; the watch runs on its own goroutine for the window's lifetime at most,
// one at a time, and makes its by-name requests with no lock held.

import (
	"slices"
	"sync"
	"time"
)

// An optional generator capability: discovery for specs other than the
// generator's own, as one find-providers2 request with its exclusions. A place
// or collection that is Fixed IP's backup is found this way.
type MultiClientGeneratorWithSpecs interface {
	NextDestinationsForSpecs(specs []*ProviderSpec, count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error)
}

// The fixed exit of a sticky window that moved off it, waited for. What its
// stats keep is counted in the window's ledger while it is remembered
// (ip_remote_multi_client_window_records.go). The zero value is none. Safe
// for concurrent use.
type stickyPrimary struct {
	stateLock   sync.Mutex
	destination MultiHopId
	stats       DestinationStats
	set         bool
	// increments on every change, so a watch of an earlier primary ends
	generation uint64
	watching   bool
	memory     windowRecordMemory
}

// Counts what the primary's stats keep in the window's ledger.
//
// called with stateLock
func (self *stickyPrimary) settleMemoryWithLock() {
	byteCount := ByteCount(0)
	if self.set {
		byteCount = destinationStatsByteCount(self.stats)
	}
	self.memory.settleWithLock(byteCount)
}

// Gives back what the primary counts in the window's ledger, for the window's
// close; it counts nothing after.
func (self *stickyPrimary) endMemory() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memory.endWithLock()
}

// Remembers the fixed exit, unless one is remembered already: the first fixed
// exit stays the primary through any number of backups.
func (self *stickyPrimary) Remember(destination MultiHopId, stats DestinationStats) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.set {
		return
	}
	self.destination = destination
	self.stats = stats
	self.set = true
	self.generation += 1
	self.settleMemoryWithLock()
}

func (self *stickyPrimary) Get() (destination MultiHopId, stats DestinationStats, generation uint64, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.destination, self.stats, self.generation, self.set
}

// Drops the primary: it is back, or no longer wanted.
func (self *stickyPrimary) Forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.set {
		return
	}
	self.destination = MultiHopId{}
	self.stats = DestinationStats{}
	self.set = false
	self.generation += 1
	self.settleMemoryWithLock()
}

// Drops the primary only when it is destination.
func (self *stickyPrimary) ForgetDestination(destination MultiHopId) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.set || self.destination != destination {
		return
	}
	self.destination = MultiHopId{}
	self.stats = DestinationStats{}
	self.set = false
	self.generation += 1
	self.settleMemoryWithLock()
}

// Claims the watch of the current primary; false while one runs or with none.
func (self *stickyPrimary) startWatch() (generation uint64, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.set || self.watching {
		return 0, false
	}
	self.watching = true
	return self.generation, true
}

func (self *stickyPrimary) endWatch() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.watching = false
}

// The exit a sticky window last dialed as Fixed IP's backup, which it may hold
// since, and the backup spec it was dialed for, which it keeps past a new
// backup. What the stats and the spec keep is counted in the window's ledger
// while they are held (ip_remote_multi_client_window_records.go). The zero
// value is none. Safe for concurrent use.
type stickyBackupHeld struct {
	stateLock   sync.Mutex
	destination MultiHopId
	stats       DestinationStats
	spec        *ProviderSpec
	set         bool
	memory      windowRecordMemory
}

// Counts what the backup's stats and spec keep in the window's ledger.
//
// called with stateLock
func (self *stickyBackupHeld) settleMemoryWithLock() {
	byteCount := ByteCount(0)
	if self.set {
		byteCount = destinationStatsByteCount(self.stats) + windowRecordProviderSpecByteCount(self.spec)
	}
	self.memory.settleWithLock(byteCount)
}

// Gives back what the backup counts in the window's ledger, for the window's
// close; it counts nothing after.
func (self *stickyBackupHeld) endMemory() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memory.endWithLock()
}

func (self *stickyBackupHeld) Remember(destination MultiHopId, stats DestinationStats, spec *ProviderSpec) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.destination = destination
	self.stats = stats
	self.spec = spec
	self.set = true
	self.settleMemoryWithLock()
}

// The exit held and the backup spec it was dialed for.
func (self *stickyBackupHeld) dialedFor() (destination MultiHopId, spec *ProviderSpec, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.destination, self.spec, self.set
}

func (self *stickyBackupHeld) Get() (destination MultiHopId, stats DestinationStats, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.destination, self.stats, self.set
}

func (self *stickyBackupHeld) Forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.destination = MultiHopId{}
	self.stats = DestinationStats{}
	self.spec = nil
	self.set = false
	self.settleMemoryWithLock()
}

// The tries of a place or collection that is Fixed IP's backup: the exit they
// stand in for, under its log key, the exits never to try, and the providers
// of the place dialed so far, in order. What the two lists keep is counted in
// the window's ledger while they are held
// (ip_remote_multi_client_window_records.go). The zero value is none. Safe for
// concurrent use.
type stickyPlaceTries struct {
	stateLock  sync.Mutex
	subjectKey string
	subject    MultiHopId
	avoid      []MultiHopId
	tried      []MultiHopId
	memory     windowRecordMemory
}

// Counts what the lists keep in the window's ledger: their backing arrays.
// The log key is a literal of the callers'.
//
// called with stateLock
func (self *stickyPlaceTries) settleMemoryWithLock() {
	self.memory.settleWithLock(
		windowRecordSliceByteCount(cap(self.avoid), multiHopIdByteCount) +
			windowRecordSliceByteCount(cap(self.tried), multiHopIdByteCount),
	)
}

// Gives back what the tries count in the window's ledger, for the window's
// close; they count nothing after.
func (self *stickyPlaceTries) endMemory() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memory.endWithLock()
}

// Starts over, with no try yet.
func (self *stickyPlaceTries) Start(subjectKey string, subject MultiHopId, avoid []MultiHopId) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subjectKey = subjectKey
	self.subject = subject
	self.avoid = slices.Clone(avoid)
	self.tried = []MultiHopId{}
	self.settleMemoryWithLock()
}

func (self *stickyPlaceTries) Add(destination MultiHopId) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.tried != nil {
		self.tried = append(self.tried, destination)
	}
	self.settleMemoryWithLock()
}

// The tries so far; ok is false with none under way.
func (self *stickyPlaceTries) Get() (subjectKey string, subject MultiHopId, avoid []MultiHopId, tried []MultiHopId, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.tried) == 0 {
		return
	}
	return self.subjectKey, self.subject, slices.Clone(self.avoid), slices.Clone(self.tried), true
}

func (self *stickyPlaceTries) Forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subjectKey = ""
	self.subject = MultiHopId{}
	self.avoid = nil
	self.tried = nil
	self.settleMemoryWithLock()
}

// Whether a profile change is a new backup and nothing else: the user's Fixed
// IP in both, with the same window and the same direct and post-quantum
// choices.
func stickyBackupChange(previous *PerformanceProfile, next *PerformanceProfile) bool {
	if !stickyExitProfile(previous) || !stickyExitProfile(next) {
		return false
	}
	return previous.WindowType == next.WindowType &&
		previous.WindowSize == next.WindowSize &&
		previous.AllowDirect == next.AllowDirect &&
		previous.PostQuantumEncryption == next.PostQuantumEncryption &&
		!providerSpecsEqual(previous.FixedIpBackup, next.FixedIpBackup)
}

// After a new backup: when the window holds the backup it dialed, it retires
// it and the next round asks for the new one in its place
// (enumerateStickyBackupSwitch), so a fixed exit still waited for goes first. A
// cleared backup, a new backup that names the exit the window holds, or a
// window that holds any other exit keeps what it holds. A window still on its
// way to the backup it dialed holds no client of it here: its dial is refused
// and retired when the expansion takes or installs it (stickyBackupRetires).
// Called with no lock held.
func (self *multiClientWindow) switchStickyBackup() {
	held, heldStats, ok := self.stickyBackupHeld.Get()
	spec := self.stickyBackup()
	if !ok || spec == nil {
		return
	}
	if spec.ClientId != nil && RequireMultiHopId(*spec.ClientId) == held {
		// already on the new backup
		return
	}
	heldClients := self.liveClientsOf(held)
	if len(heldClients) == 0 {
		return
	}
	self.retireStickyBackup(held, heldStats, heldClients)
}

// The window's clients of the destination that have not ended.
func (self *multiClientWindow) liveClientsOf(destination MultiHopId) []*multiClientChannel {
	clients := []*multiClientChannel{}
	for _, client := range self.unorderedClients() {
		if !client.IsDone() && client.Destination() == destination {
			clients = append(clients, client)
		}
	}
	return clients
}

// Retires the backup the window dialed for a backup the user replaced: it no
// longer keeps it as its backup, cancels the clients it holds of it, and the
// next round asks for the new backup in its place
// (enumerateStickyBackupSwitch). Called with no lock held.
func (self *multiClientWindow) retireStickyBackup(held MultiHopId, heldStats DestinationStats, heldClients []*multiClientChannel) {
	self.stickyBackupHeld.Forget()
	self.rememberStickyNamed(&self.stickyBackupSwitch, held, heldStats)
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"sticky_backup",
		"held", held.Tail(),
		"action", "switch",
	))
	for _, client := range heldClients {
		client.Cancel()
	}
	if self.resizeMonitor != nil {
		self.resizeMonitor.NotifyAll()
	}
}

// Whether a candidate dials a backup the user replaced since it was dialed: a
// named dial (the backup's own, or its re-dial after an outage of ours) of the
// exit the window keeps as its backup (stickyBackupHeld), dialed for another
// backup than the profile names now. As for a backup the window holds
// (switchStickyBackup), a cleared backup or a new backup that names the exit
// keeps it. Must be called with stateLock, so an install that reads the
// profile here either precedes the new backup, which then finds the client
// installed, or finds it.
func (self *multiClientWindow) stickyBackupRetiresWithLock(args *multiClientChannelArgs) bool {
	if !args.stickyRedial || args.FixedDestination || !stickyExitProfile(self.performanceProfile) {
		return false
	}
	held, heldSpec, ok := self.stickyBackupHeld.dialedFor()
	if !ok || held != args.Destination {
		return false
	}
	spec := self.performanceProfile.FixedIpBackup
	if spec == nil || providerSpecsEqual(spec, heldSpec) {
		return false
	}
	return spec.ClientId == nil || RequireMultiHopId(*spec.ClientId) != held
}

// stickyBackupRetiresWithLock, for a caller with no lock held.
func (self *multiClientWindow) stickyBackupRetires(args *multiClientChannelArgs) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.stickyBackupRetiresWithLock(args)
}

// After the expansion refused a dial of a backup the user replaced
// (stickyBackupRetires): retired as when the window holds it
// (switchStickyBackup), so the next round asks for the new backup, a fixed
// exit still waited for first. A dial already retired changes nothing. Called
// with no lock held.
func (self *multiClientWindow) retireStickyBackupDial(args *multiClientChannelArgs) {
	held, heldStats, ok := self.stickyBackupHeld.Get()
	if !ok || held != args.Destination {
		return
	}
	self.retireStickyBackup(held, heldStats, self.liveClientsOf(held))
}

// The round after a new backup retired the backup the window held
// (switchStickyBackup), which the round took (takeStickyNamed): a fixed exit
// still waited for goes first, as for any loss of a window on its backup, then
// the new backup, which may even be the provider the window left (a place that
// holds it). ok reports a round of that one destination.
func (self *multiClientWindow) enumerateStickyBackupSwitch(
	switched MultiHopId,
	switchedStats DestinationStats,
	excludeDestinations []MultiHopId,
	rankMode string,
) (backup enumeratedDestination, ok bool, err error) {
	if !self.stickyExit() {
		return
	}
	if _, fixed := self.generator.FixedDestinationSize(); fixed {
		// a fixed destination set already names its providers
		return
	}
	primary, primaryOk, err := self.enumerateStickyPrimary(switched, excludeDestinations, rankMode)
	if err != nil {
		self.stickyBackupSwitch.Restore(switched, switchedStats)
		return enumeratedDestination{}, false, err
	}
	if primaryOk {
		return primary, true, nil
	}
	spec := self.stickyBackup()
	if spec == nil {
		return
	}
	backup, ok = self.lookupStickyBackup(spec, "switched", switched, nil, excludeDestinations, rankMode)
	return backup, ok, nil
}

// The fixed exit is back: no backup is held, tried or switched to from here.
func (self *multiClientWindow) forgetStickyBackupHeld() {
	self.stickyBackupHeld.Forget()
	self.stickyPlaceTries.Forget()
	self.stickyBackupSwitch.Forget()
}

// The backup the window's profile names, nil for none or a window that is not
// sticky.
func (self *multiClientWindow) stickyBackup() *ProviderSpec {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !stickyExitProfile(self.performanceProfile) {
		return nil
	}
	return self.performanceProfile.FixedIpBackup
}

// Asks for the remembered primary by name, ahead of a lost exit that is not
// it. ok reports a round of that one destination; the primary is then no
// longer waited for.
func (self *multiClientWindow) enumerateStickyPrimary(
	lost MultiHopId,
	excludeDestinations []MultiHopId,
	rankMode string,
) (primary enumeratedDestination, ok bool, err error) {
	destination, stats, _, remembered := self.stickyPrimary.Get()
	if !remembered || destination == lost {
		return
	}
	primary, ok, err = self.lookupStickyDestination(destination, stats, excludeDestinations, rankMode)
	if ok {
		primary.stickyBackExit = true
		self.stickyPrimary.Forget()
		self.forgetStickyBackupHeld()
	}
	return
}

// Asks the platform for the destination by name, for a round of that one
// destination with the stats it was discovered with. A platform that cannot
// be reached is an error for the enumerator's retry.
func (self *multiClientWindow) lookupStickyDestination(
	destination MultiHopId,
	stats DestinationStats,
	excludeDestinations []MultiHopId,
	rankMode string,
) (enumeratedDestination, bool, error) {
	clientIdGenerator, capable := self.generator.(MultiClientGeneratorWithClientId)
	if !capable {
		return enumeratedDestination{}, false, nil
	}
	answer, err := windowGeneratorCall(
		self.ctx,
		self.settings.WindowGeneratorTimeout,
		func() (capabilityDiscovery, error) {
			// a sticky window's one exit is the one being replaced
			return self.lookupClientId(clientIdGenerator, destination.Tail(), excludeDestinations, nil, rankMode)
		},
		nil,
	)
	if err != nil {
		return enumeratedDestination{}, false, err
	}
	for candidate, candidateStats := range answer.destinations {
		if candidate.Tail() == destination.Tail() {
			self.failedProviders.keepNamed(destination.Tail())
			return enumeratedDestination{
				destination:  destination,
				stats:        relabelledStats(stats, candidateStats, answer.selectorMode),
				stickyRedial: true,
			}, true, nil
		}
	}
	return enumeratedDestination{}, false, nil
}

// Asks for the profile's backup, for a sticky window whose fixed exit lost is
// offline. ok reports a round of that one destination. A failed request is not
// an error: the round falls back to discovery, which reaches the platform
// again. The fixed exit is remembered as the primary whether or not the backup
// answers, and its watch starts.
func (self *multiClientWindow) enumerateStickyBackup(
	lost MultiHopId,
	lostStats DestinationStats,
	excludeDestinations []MultiHopId,
	rankMode string,
) (backup enumeratedDestination, ok bool) {
	spec := self.stickyBackup()
	if spec == nil {
		return
	}
	self.stickyPrimary.Remember(lost, lostStats)
	self.watchStickyPrimary()
	return self.lookupStickyBackup(spec, "primary", lost, []MultiHopId{lost}, excludeDestinations, rankMode)
}

// Records an exit the resize pass removes from a sticky window whose profile
// names a backup, when the removal is a verdict against the provider rather
// than an outage of ours or a cancellation: the next round asks for the backup
// in its place (enumerateStickyBackupLoss). Reports whether it was remembered.
func (self *multiClientWindow) rememberStickyBackupLoss(client *multiClientChannel, err error, stickyExit bool) bool {
	if !stickyExit || client.args == nil ||
		windowRemovalCauseOf(err) != windowRemovalVerdict || lostToOurOutage(client, err) ||
		self.stickyBackup() == nil {
		return false
	}
	self.rememberStickyNamed(&self.stickyBackupLoss, client.args.Destination, client.args.DestinationStats)
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"sticky_backup",
		"exit", client.ClientId(),
		"lost", client.args.Destination.Tail(),
		"action", "remember",
	))
	return true
}

// After a candidate failed its evaluation, as its provider's own failure
// (providerFailure, counted by now, noteFailedDestination) or for a reason of the
// device's own: when it was the fixed exit, asked for by name, the platform still
// answers it.
//
// An exit lost to an outage of ours that is silent may be back in a moment, so the
// next round asks for it by name again for as long as it keeps its place
// (userExitKeptFailureCount). The window went on to discovery after one
// evaluation, which finds the exit again by chance at most, so the user lost it to
// 30 seconds of silence. An evaluation that failed because the carrier came up
// late, the link was silent or changed, or the device had no room or memory is no
// failure of the exit, and the next round asks again too: the user lost the exit
// to the end of the outage that way. All requests are userExitRequestCount at
// most.
//
// After that the next round asks for the backup in its place, as after a
// verdict, when the profile names one (enumerateStickyBackupLoss). Discovery
// could take any provider and lists no backup in another place, so the backup
// was not used while the fixed exit was offline.
//
// A fixed exit that is back was left for a backup that worked, and the window
// retired the backup to ask for it (checkStickyPrimary). So it has one evaluation,
// and the window is on the backup again after it.
//
// With no backup it discovers. Each time the next pass runs at once: the wait
// after a pass that found no exit paces repeated searches, and the window has not
// searched yet (stickyRequestsEndedCount). A search that finds none is followed
// by the wait as ever.
//
// Known limits: the backup is asked for once, so where its own evaluation fails
// for a reason of the device's own the window goes on to discovery. And a window
// that went back to the backup stays there, also where the fixed exit's one
// evaluation failed for a reason of the device's own.
//
// A shuffle or a new profile since the exit was lost asks for new exits, and
// neither for the lost one nor for its backup. Called with no window lock held.
func (self *multiClientWindow) noteStickyExitFailed(args *multiClientChannelArgs, providerFailure bool) {
	if !args.stickyLostExit && !args.stickyBackExit || !self.failedProviders.kept(args.Destination.Tail()) {
		return
	}
	reason := "silent"
	if !providerFailure {
		reason = "local"
	}
	again := args.stickyLostExit && self.failedProviders.noteFailedRequest(args.Destination.Tail(), self.failedProviderMaxCount())
	if again {
		self.rememberStickyNamed(&self.stickyRedial, args.Destination, args.DestinationStats)
		loggerOrDefault(self.log).Infof("%s\n", relEvent(
			"sticky_redial",
			"exit", args.ClientId,
			"provider", args.Destination.Tail(),
			"action", "remember",
			"reason", reason,
		))
	} else if self.stickyBackup() != nil {
		self.rememberStickyNamed(&self.stickyBackupLoss, args.Destination, args.DestinationStats)
		loggerOrDefault(self.log).Infof("%s\n", relEvent(
			"sticky_backup",
			"exit", args.ClientId,
			"lost", args.Destination.Tail(),
			"action", "remember",
			"reason", reason,
		))
	} else {
		self.stickyRequestsEndedCount.Add(1)
	}
	if self.resizeMonitor != nil {
		self.resizeMonitor.NotifyAll()
	}
}

// Runs ahead of a discovery round with no lost exit to re-dial: when the
// window holds an exit lost to a verdict (stickyBackupLoss), which the round
// took (takeStickyNamed), the round asks for a fixed exit the window moved off
// first, as a re-dial does, then for the profile's backup, never for the lost
// exit, and the window does not wait for the lost exit to return. ok reports a
// round of that one destination. A platform that cannot be reached for the
// moved-off exit keeps the loss for the enumerator's retry; a backup the
// platform does not answer falls back to discovery in the same round.
func (self *multiClientWindow) enumerateStickyBackupLoss(
	lost MultiHopId,
	lostStats DestinationStats,
	excludeDestinations []MultiHopId,
	rankMode string,
) (backup enumeratedDestination, ok bool, err error) {
	if !self.stickyExit() {
		return
	}
	if _, fixed := self.generator.FixedDestinationSize(); fixed {
		// a fixed destination set already names its providers
		return
	}
	primary, primaryOk, err := self.enumerateStickyPrimary(lost, excludeDestinations, rankMode)
	if err != nil {
		self.stickyBackupLoss.Restore(lost, lostStats)
		return enumeratedDestination{}, false, err
	}
	if primaryOk {
		return primary, true, nil
	}
	spec := self.stickyBackup()
	if spec == nil {
		return
	}
	backup, ok = self.lookupStickyBackup(spec, "lost", lost, []MultiHopId{lost}, excludeDestinations, rankMode)
	return backup, ok, nil
}

// Asks for the backup spec names in place of subject, the exit the window
// lost or left: an exit by name, or the first try of a place or collection
// (lookupStickyPlace), never an exit of avoid. ok reports a round of that one
// destination, which the window then holds as its backup (stickyBackupHeld).
// subjectKey names subject in the log.
func (self *multiClientWindow) lookupStickyBackup(
	spec *ProviderSpec,
	subjectKey string,
	subject MultiHopId,
	avoid []MultiHopId,
	excludeDestinations []MultiHopId,
	rankMode string,
) (backup enumeratedDestination, ok bool) {
	// a place tried for an earlier loss is not tried for this one
	self.stickyPlaceTries.Forget()
	if spec.ClientId != nil {
		backupDestination := RequireMultiHopId(*spec.ClientId)
		if slices.Contains(avoid, backupDestination) {
			return
		}
		backup, ok, _ = self.lookupStickyDestination(backupDestination, DestinationStats{}, excludeDestinations, rankMode)
		if ok {
			self.stickyBackupHeld.Remember(backup.destination, backup.stats, spec)
			self.logStickyBackup(subjectKey, subject, "dial")
		} else {
			self.logStickyBackup(subjectKey, subject, "unavailable")
		}
		return
	}
	self.stickyPlaceTries.Start(subjectKey, subject, avoid)
	return self.lookupStickyPlace(spec, subjectKey, subject, avoid, nil, excludeDestinations, rankMode)
}

// One try of a place or collection backup: the lowest id of its providers the
// platform answers, but those of avoid, the tried ones and the round's
// exclusions, all excluded from the request too. The generator leaves out a
// provider it excludes (one the user removed), so such a provider is never a
// try. ok reports a round of that one destination, which is then a try
// (stickyPlaceTries) and the window's backup.
func (self *multiClientWindow) lookupStickyPlace(
	spec *ProviderSpec,
	subjectKey string,
	subject MultiHopId,
	avoid []MultiHopId,
	tried []MultiHopId,
	excludeDestinations []MultiHopId,
	rankMode string,
) (backup enumeratedDestination, ok bool) {
	specsGenerator, capable := self.generator.(MultiClientGeneratorWithSpecs)
	if !capable {
		return
	}
	requestExcludeDestinations := slices.Concat(excludeDestinations, avoid, tried)
	destinations, err := windowGeneratorCall(
		self.ctx,
		self.settings.WindowGeneratorTimeout,
		func() (map[MultiHopId]DestinationStats, error) {
			return specsGenerator.NextDestinationsForSpecs([]*ProviderSpec{spec}, 1, requestExcludeDestinations, rankMode)
		},
		nil,
	)
	if err != nil || len(destinations) == 0 {
		self.logStickyBackup(subjectKey, subject, "unavailable")
		return
	}
	// one exit of the place at a time, the same one for the same answer
	candidates := []MultiHopId{}
	for destination := range destinations {
		if !slices.Contains(requestExcludeDestinations, destination) {
			candidates = append(candidates, destination)
		}
	}
	if len(candidates) == 0 {
		self.logStickyBackup(subjectKey, subject, "unavailable")
		return
	}
	slices.SortFunc(candidates, func(a MultiHopId, b MultiHopId) int {
		return a.Tail().Cmp(b.Tail())
	})
	self.stickyPlaceTries.Add(candidates[0])
	self.stickyBackupHeld.Remember(candidates[0], destinations[candidates[0]], spec)
	self.logStickyBackup(subjectKey, subject, "dial")
	return enumeratedDestination{
		destination:  candidates[0],
		stats:        destinations[candidates[0]],
		stickyRedial: true,
	}, true
}

// Runs ahead of a discovery round with neither a lost exit, a verdict loss nor
// a switch pending: while a place backup's last try did not reach the window
// (its evaluation failed), the round tries the place's next provider, up to
// MultiClientSettings.StickyBackupPlaceTryCount tries, and then leaves the
// round to discovery. A last try in the window ends the tries. ok reports a
// round of that one destination.
func (self *multiClientWindow) enumerateStickyPlaceTries(
	excludeDestinations []MultiHopId,
	rankMode string,
) (backup enumeratedDestination, ok bool) {
	subjectKey, subject, avoid, tried, pending := self.stickyPlaceTries.Get()
	if !pending {
		return
	}
	last := tried[len(tried)-1]
	if slices.ContainsFunc(self.unorderedClients(), func(client *multiClientChannel) bool {
		return !client.IsDone() && client.Destination() == last
	}) {
		self.stickyPlaceTries.Forget()
		return
	}
	spec := self.stickyBackup()
	if spec == nil || spec.ClientId != nil {
		self.stickyPlaceTries.Forget()
		return
	}
	if max(1, self.settings.StickyBackupPlaceTryCount) <= len(tried) {
		self.stickyPlaceTries.Forget()
		self.logStickyBackup(subjectKey, subject, "tried")
		return
	}
	backup, ok = self.lookupStickyPlace(spec, subjectKey, subject, avoid, tried, excludeDestinations, rankMode)
	if !ok {
		self.stickyPlaceTries.Forget()
	}
	return
}

// One line per backup decision, for the exit named under subjectKey.
func (self *multiClientWindow) logStickyBackup(subjectKey string, subject MultiHopId, action string) {
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"sticky_backup",
		subjectKey, subject.Tail(),
		"action", action,
	))
}

// Starts the wait for the primary, unless one runs: every
// StickyPrimaryRecheckInterval it asks for the primary by name, and once the
// platform answers it, it retires the exits the window holds and leaves the
// primary for the next round (checkStickyPrimary). It ends when the primary is
// back, forgotten or replaced, or the window ends.
func (self *multiClientWindow) watchStickyPrimary() {
	interval := self.settings.StickyPrimaryRecheckInterval
	if interval <= 0 {
		return
	}
	generation, ok := self.stickyPrimary.startWatch()
	if !ok {
		return
	}
	go HandleError(func() {
		defer self.stickyPrimary.endWatch()
		for {
			select {
			case <-self.ctx.Done():
				return
			case <-time.After(interval):
			}
			if !self.checkStickyPrimary(generation) {
				return
			}
		}
	}, self.stickyPrimary.endWatch)
}

// One check of the primary of generation. Returns whether to keep waiting.
// Once the platform answers the primary, the window's other exits are retired
// and the primary is left as the lost exit for the next round, which dials it
// by name.
//
// The lookup is a platform round trip, and the window moves on while it is
// out: a shuffle, a new profile or a round that found the primary forgets it,
// and the window may admit an exit. So after the lookup the primary is read
// again, and the window's exits are read with the primary remembered for the
// next round (rememberStickyNamed), all under the window stateLock, which a
// new profile forgets the primary under and an admission reads the count and
// installs under: an exit admitted before is among those retired, and one
// after is refused (stickyNamedRefuses).
func (self *multiClientWindow) checkStickyPrimary(generation uint64) bool {
	destination, stats, currentGeneration, remembered := self.stickyPrimary.Get()
	if !remembered || currentGeneration != generation || !self.stickyExit() {
		return false
	}
	primaryInWindow := func(client *multiClientChannel) bool {
		return !client.IsDone() && client.Destination() == destination
	}
	if slices.ContainsFunc(self.unorderedClients(), primaryInWindow) {
		// the primary is back in the window
		self.stickyPrimary.ForgetDestination(destination)
		return false
	}
	_, back, err := self.lookupStickyDestination(destination, stats, nil, self.requestRankMode())
	if err != nil || !back {
		return true
	}
	if _, _, currentGeneration, remembered = self.stickyPrimary.Get(); !remembered || currentGeneration != generation {
		return false
	}
	// no backup is held, tried or switched to once the primary is back
	self.forgetStickyBackupHeld()
	var clients []*multiClientChannel
	waited := false
	primaryBack := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		_, _, currentGeneration, remembered = self.stickyPrimary.Get()
		waited = remembered && currentGeneration == generation && stickyExitProfile(self.performanceProfile)
		if !waited {
			return
		}
		for _, client := range self.clients {
			if primaryInWindow(client) {
				primaryBack = true
				return
			}
		}
		self.rememberStickyNamed(&self.stickyRedial, destination, stats)
		clients = make([]*multiClientChannel, 0, len(self.clients))
		for _, client := range self.clients {
			clients = append(clients, client)
		}
	}()
	if !waited {
		return false
	}
	if primaryBack {
		self.stickyPrimary.ForgetDestination(destination)
		return false
	}
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"sticky_backup",
		"primary", destination.Tail(),
		"action", "return",
	))
	for _, client := range clients {
		if client.Destination() != destination {
			client.Cancel()
		}
	}
	if self.resizeMonitor != nil {
		self.resizeMonitor.NotifyAll()
	}
	return false
}

// Implements MultiClientGeneratorWithSpecs: one find-providers2 request for the
// specs, with the generator's exclusions and its modern requirement, in legacy
// mode. Every destination the request excluded, or excluded while it was out,
// is left out, and so is one outside the specs' location once the user keeps
// to it (ip_remote_multi_client_strict_location.go).
func (self *ApiMultiClientGenerator) NextDestinationsForSpecs(
	specs []*ProviderSpec,
	count int,
	excludeDestinations []MultiHopId,
	rankMode string,
) (map[MultiHopId]DestinationStats, error) {
	if self.destinationHold.Load() {
		return map[MultiHopId]DestinationStats{}, nil
	}
	excludeDestinationsIds := [][]Id{}
	for _, excludeDestination := range excludeDestinations {
		excludeDestinationsIds = append(excludeDestinationsIds, excludeDestination.Ids())
	}
	result, err := self.findProviders2(self.ctx, &FindProviders2Args{
		Specs:                 specs,
		ExcludeClientIds:      self.ExcludeClientIds(),
		ExcludeDestinations:   excludeDestinationsIds,
		Count:                 count,
		RankMode:              rankMode,
		RequireModernProvider: self.postQuantumEncryption.Load(),
	})
	if err != nil {
		return nil, err
	}
	destinations := map[MultiHopId]DestinationStats{}
	addProviderDestinations(destinations, result.Providers, false)
	for destination, stats := range destinations {
		if self.excludesDestination(destination) || self.refusesLocationMatch(stats.LocationMatch) ||
			slices.Contains(excludeDestinations, destination) {
			delete(destinations, destination)
		}
	}
	self.destinationLocations.putAll(destinations)
	return destinations, nil
}

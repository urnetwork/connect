package connect

// ip_remote_multi_client_sticky_backup.go -- Fixed IP's backup (the sdk's
// advanced provider settings): the exit or place a sticky window falls back to
// while its fixed exit is offline, and the way back once it returns.
//
// The fixed exit goes offline when the window loses it to transport loss: the
// next round asks for it by name first (enumerateStickyRedial). When the
// platform does not answer it and the profile names a backup
// (PerformanceProfile.FixedIpBackup), the same round asks for the backup
// before plain discovery: an exit by name, through lookupClientId, as the
// fixed exit is asked for; a place or collection through a discovery of that
// spec (MultiClientGeneratorWithSpecs). The backup is evaluated alone, as a
// re-dial is, so a faster candidate cannot take its slot.
//
// From then on the window remembers the fixed exit as its primary while it
// holds any other exit, the backup or what discovery found when the backup was
// not there either, and asks for the primary by name every
// MultiClientSettings.StickyPrimaryRecheckInterval. Once the platform answers
// it, the window retires the exit it holds and the next round dials the
// primary again, as a re-dial. A lost exit of a window on its backup is asked
// for by name as before; the primary goes first.
//
// Only an offline fixed exit is waited for: a verdict against it (blackhole,
// send stall, sustained unhealthy) is evidence against the provider, and is
// replaced by discovery as before. A profile change or a shuffle forgets the
// primary, and stops the wait for it.
//
// Threading: the primary has its own small lock and never takes the window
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

// The fixed exit of a sticky window that moved off it, waited for. The zero
// value is none. Safe for concurrent use.
type stickyPrimary struct {
	stateLock   sync.Mutex
	destination MultiHopId
	stats       DestinationStats
	set         bool
	// increments on every change, so a watch of an earlier primary ends
	generation uint64
	watching   bool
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
		self.stickyPrimary.Forget()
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
			return self.lookupClientId(clientIdGenerator, destination.Tail(), excludeDestinations, rankMode)
		},
		nil,
	)
	if err != nil {
		return enumeratedDestination{}, false, err
	}
	for candidate, candidateStats := range answer.destinations {
		if candidate.Tail() == destination.Tail() {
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

	logBackup := func(action string) {
		loggerOrDefault(self.log).Infof("%s\n", relEvent(
			"sticky_backup",
			"primary", lost.Tail(),
			"action", action,
		))
	}
	if spec.ClientId != nil {
		backupDestination := RequireMultiHopId(*spec.ClientId)
		if backupDestination == lost {
			return
		}
		backup, ok, _ = self.lookupStickyDestination(backupDestination, DestinationStats{}, excludeDestinations, rankMode)
		if ok {
			logBackup("dial")
		} else {
			logBackup("unavailable")
		}
		return
	}
	specsGenerator, capable := self.generator.(MultiClientGeneratorWithSpecs)
	if !capable {
		return
	}
	destinations, err := windowGeneratorCall(
		self.ctx,
		self.settings.WindowGeneratorTimeout,
		func() (map[MultiHopId]DestinationStats, error) {
			return specsGenerator.NextDestinationsForSpecs([]*ProviderSpec{spec}, 1, excludeDestinations, rankMode)
		},
		nil,
	)
	if err != nil || len(destinations) == 0 {
		logBackup("unavailable")
		return
	}
	// one exit of the place, the same one for the same answer
	candidates := []MultiHopId{}
	for destination := range destinations {
		if destination != lost && !slices.Contains(excludeDestinations, destination) {
			candidates = append(candidates, destination)
		}
	}
	if len(candidates) == 0 {
		logBackup("unavailable")
		return
	}
	slices.SortFunc(candidates, func(a MultiHopId, b MultiHopId) int {
		return a.Tail().Cmp(b.Tail())
	})
	logBackup("dial")
	return enumeratedDestination{
		destination:  candidates[0],
		stats:        destinations[candidates[0]],
		stickyRedial: true,
	}, true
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
func (self *multiClientWindow) checkStickyPrimary(generation uint64) bool {
	destination, stats, currentGeneration, remembered := self.stickyPrimary.Get()
	if !remembered || currentGeneration != generation || !self.stickyExit() {
		return false
	}
	clients := self.unorderedClients()
	if slices.ContainsFunc(clients, func(client *multiClientChannel) bool {
		return !client.IsDone() && client.Destination() == destination
	}) {
		// the primary is back in the window
		self.stickyPrimary.ForgetDestination(destination)
		return false
	}
	_, back, err := self.lookupStickyDestination(destination, stats, nil, self.requestRankMode())
	if err != nil || !back {
		return true
	}
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"sticky_backup",
		"primary", destination.Tail(),
		"action", "return",
	))
	self.stickyRedial.Remember(destination, stats)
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
// is left out.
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
	for destination := range destinations {
		if self.excludesDestination(destination) || slices.Contains(excludeDestinations, destination) {
			delete(destinations, destination)
		}
	}
	self.destinationLocations.putAll(destinations)
	return destinations, nil
}

package connect

// ip_remote_multi_client_removed_providers.go — the providers the user removed
// from a window (RemoteUserNatMultiClient.RemoveProvider), never brought back
// by a candidate listed before the removal.
//
// RemoveProvider excludes the provider from the generator's discovery and
// cancels the window's clients of it. Discovery runs ahead of the expansion,
// so a candidate listed before the removal can still be waiting for its
// identity, held by the enumerator, or in evaluation: it is in no window yet,
// and the cut misses it. The window used to refuse such a candidate only when
// the generator reported the exclusion (multiClientGeneratorExclusions), which
// no generator outside this package can implement. With any other generator,
// an embedder's (sdk NewPlatformDeviceLocal) or a fixture's, the candidate was
// evaluated and installed, and the removed provider was back in the window: 10
// of 2,000 runs of the sdk's TestUserRemovalOfTheFixedExitIsNotOffline.
//
// The window now keeps the user's removals itself, counted. Every candidate
// carries the count of removals the round that listed it read before its
// discovery request (multiClientChannelArgs.removedProviderListing). The
// expansion neither builds (acceptDiscoveryDemandArgs) nor installs
// (admitCandidate) a candidate listed before a removal of any hop of its
// destination, as the generator's exclusion leaves out any hop. The install
// reads the removals under the window stateLock, and removeProvider notes the
// removal before it takes that lock to find the clients it cancels, so either
// the cut finds the installed client or the install finds the removal.
//
// A candidate listed after the removal is the generator's to leave out, under
// its own retention (MultiClientGeneratorExcluder). A fixed destination set is
// never excluded (RemoveProvider), and its removal is not noted: the window
// dials the provider again.
//
// Bounds: MultiClientSettings.RemovedProviderMaxCount removals per window, the
// oldest dropped first. Every candidate listed before a dropped removal is
// refused, so a removal is never undone by a candidate older than it; such a
// candidate is listed again by a later round. What the removals hold is
// counted in the window's ledger until the window closes
// (ip_remote_multi_client_window_records.go).
//
// Threading: its own lock, taken under the window stateLock and never the
// reverse.

import (
	"sync"
)

type removedProviderListing struct {
	stateLock sync.Mutex
	// each removed provider's place in the count of removals
	clientIdCounts map[Id]uint64
	// the removals so far, never reset
	count uint64
	// the newest removal the bound dropped: every candidate listed before it
	// is refused
	droppedCount uint64
	// the most removals the map held, the one past the bound before it drops
	// the oldest included, and what the removals hold, counted in the
	// window's ledger
	peakCount int
	memory    windowRecordMemory
}

// Notes the user's removal of the provider, keeping at most maxCount removals,
// the newest. Non-positive keeps none, so every candidate listed before the
// newest removal is refused.
func (self *removedProviderListing) remove(clientId Id, maxCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.clientIdCounts == nil {
		self.clientIdCounts = map[Id]uint64{}
	}
	self.count += 1
	self.clientIdCounts[clientId] = self.count
	self.peakCount = max(self.peakCount, len(self.clientIdCounts))
	for max(0, maxCount) < len(self.clientIdCounts) {
		var oldestClientId Id
		oldestCount := uint64(0)
		for removedClientId, count := range self.clientIdCounts {
			if oldestCount == 0 || count < oldestCount {
				oldestClientId, oldestCount = removedClientId, count
			}
		}
		delete(self.clientIdCounts, oldestClientId)
		self.droppedCount = max(self.droppedCount, oldestCount)
	}
	self.settleMemoryWithLock()
}

// Counts what the removals hold in the window's ledger.
//
// called with stateLock
func (self *removedProviderListing) settleMemoryWithLock() {
	self.memory.settleWithLock(windowRecordMapByteCount(self.peakCount, len(self.clientIdCounts), removedProviderMapBaseByteCount, removedProviderSlotByteCount, 0))
}

// Gives back what the removals count in the window's ledger, for the
// window's close; the removals count nothing after.
func (self *removedProviderListing) endMemory() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memory.endWithLock()
}

// The count of removals a round lists under, read before its discovery
// request.
func (self *removedProviderListing) listing() uint64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.count
}

// Whether a candidate for destination, listed under count listing, names a
// provider the user removed since.
func (self *removedProviderListing) refuses(destination MultiHopId, listing uint64) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if listing < self.droppedCount {
		return true
	}
	for _, clientId := range destination.Ids() {
		if listing < self.clientIdCounts[clientId] {
			return true
		}
	}
	return false
}

// The removals the window keeps (MultiClientSettings.RemovedProviderMaxCount).
// A bare window with no settings keeps none, so it still refuses every
// candidate listed before its newest removal.
func (self *multiClientWindow) removedProviderMaxCount() int {
	if self.settings == nil {
		return 0
	}
	return self.settings.RemovedProviderMaxCount
}

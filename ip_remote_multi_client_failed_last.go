package connect

// ip_remote_multi_client_failed_last.go — the order a window tries providers
// in: one that failed comes after every provider that has not failed since.
//
// The cool-off (ip_remote_multi_client_cooloff.go) leaves a provider that
// failed out of discovery, but not while the window holds no exit: a window
// offered one provider has to try it again. The provider then stood in the list
// where it had before, which could be first. A user with Fixed IP on a phone,
// whose window tries one provider at a time, could therefore stay without a
// connection where one provider did not answer, though others there worked:
// every search tried that one again, for 30 seconds each.
//
// Each round now orders what it lists by failure first: the providers that
// have not failed, in the order discovery gave them, then the ones that did,
// the oldest failure first. So a window goes once through all it is offered
// before it tries any of them again, and what discovery prefers decides
// between providers in the same state only. A window offered one provider
// tries it again as before.
//
// Fixed IP is the user's wish to keep one exit, so the user's own exits keep
// the place discovery gives them after a failure: the exit the window lost last
// (keepLostExit), and the one it last asked for by name, the backup or a fixed
// exit it waited for (keepNamed). An exit that did not answer just then is
// found again by discovery. Behind all others the user would have lost it to a
// short outage of its own. A new profile and a shuffle ask for new exits, and
// end this (releaseKept).
//
// Such an exit keeps its place for userExitKeptFailureCount failures in a row.
// From the next on it is tried in its turn, as any that failed: a phone's
// window that found it first in every list had no exit for as long as it did not
// answer, with others offered. The fixed exit lost to an outage of ours is asked
// for by name again for as long as it keeps its place (noteStickyExitFailed):
// discovery lists an exit without ipv6 in no order, and one in another place not
// at all. It is asked for userExitRequestCount times at most, and loses its place
// after the last.
//
// A failure is what the cool-off notes (noteFailedJudgment), and it counts
// until the provider answers an evaluation or the network changes, which says
// as little for the new path here as there. It outlasts the cool-off and the
// window's silent rebuild, since a turn through a few providers that do not
// answer takes longer than either.
//
// Bounds: the cool-off's own (EvaluationFailureCooloffMaxCount), the oldest
// failure dropped first. What the failures hold is counted in the window's
// ledger (ip_remote_multi_client_window_records.go). It has its own lock and
// takes no other.

import (
	"cmp"
	"slices"
	"sync"
)

// How many evaluations in a row an exit of the user's own may fail and keep its
// place. Each takes 30 seconds, and the window waits up to 10 and 20 seconds
// after the first two that found no exit, so with one a phone is at another exit
// after a minute and a half at most. Each more leaves the user longer without a
// connection when the exit does not come back.
const userExitKeptFailureCount = 1

// How many times a window asks for its lost fixed exit by name before it goes on
// to the backup or the other providers, for as long as the exit does not answer
// (noteStickyExitFailed). An evaluation that failed for a reason of the device's
// own is no failure of the exit, so it takes none of the attempts the exit keeps
// its place for, and right after an outage of ours one is likely, or two where the
// network changes too. Each takes up to 30 seconds, and a device whose link stays
// bad must get to the other providers: with three, after a minute and a half.
const userExitRequestCount = 3

// An exit of the user's own: its provider, zero for none, how many evaluations it
// failed since it last answered, and how many requests for it by name failed since
// then, for whichever reason.
type userExit struct {
	clientId           Id
	failureCount       int
	failedRequestCount int
}

// The provider is the exit from now on. One that was already goes on with its
// count. Reports whether it is another than before.
func (self *userExit) set(clientId Id) bool {
	if self.clientId == clientId {
		return false
	}
	*self = userExit{clientId: clientId}
	return true
}

// The providers of a window that failed since they last answered.
type failedProviderOrder struct {
	stateLock sync.Mutex
	// each provider's last failure, by its place in the count of failures
	clientIdFailures map[Id]uint64
	// the failures so far, never reset
	count uint64
	// the exits of the user's own, whose first failures are not noted
	lostExit  userExit
	namedExit userExit
	// the most providers the map held since it was made, and what they hold,
	// counted in the window's ledger
	peakCount int
	memory    windowRecordMemory
}

// Notes that the provider failed now, keeping at most maxCount providers, the
// newest failures. The first failures of the user's own exits are not noted, only
// counted, whatever maxCount.
func (self *failedProviderOrder) note(clientId Id, maxCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, exit := range self.exitsWithLock(clientId) {
		exit.failureCount += 1
	}
	if !self.keepsPlaceWithLock(clientId) {
		self.failWithLock(clientId, maxCount)
	}
}

// The provider failed now: it comes after all that failed before.
//
// called with stateLock
func (self *failedProviderOrder) failWithLock(clientId Id, maxCount int) {
	if self.clientIdFailures == nil {
		self.clientIdFailures = map[Id]uint64{}
	}
	self.count += 1
	self.clientIdFailures[clientId] = self.count
	self.peakCount = max(self.peakCount, len(self.clientIdFailures))
	for max(0, maxCount) < len(self.clientIdFailures) {
		var oldestClientId Id
		oldest := uint64(0)
		for failedClientId, failure := range self.clientIdFailures {
			if oldest == 0 || failure < oldest {
				oldestClientId, oldest = failedClientId, failure
			}
		}
		delete(self.clientIdFailures, oldestClientId)
	}
	self.settleMemoryWithLock()
}

// The provider answered.
func (self *failedProviderOrder) forget(clientId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, exit := range self.exitsWithLock(clientId) {
		exit.failureCount = 0
		exit.failedRequestCount = 0
	}
	delete(self.clientIdFailures, clientId)
	self.settleMemoryWithLock()
}

// The provider is the exit a Fixed IP window loses now.
func (self *failedProviderOrder) keepLost(clientId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.lostExit.set(clientId) {
		delete(self.clientIdFailures, clientId)
		self.settleMemoryWithLock()
	}
}

// The provider is the exit a Fixed IP window asks for by name now.
func (self *failedProviderOrder) keepNamed(clientId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.namedExit.set(clientId) {
		delete(self.clientIdFailures, clientId)
		self.settleMemoryWithLock()
	}
}

// Whether the provider is an exit of the user's own, as long as the user asked
// for no new exits since.
func (self *failedProviderOrder) kept(clientId Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return 0 < len(self.exitsWithLock(clientId))
}

// The exits of the user's own that are the provider.
//
// called with stateLock
func (self *failedProviderOrder) exitsWithLock(clientId Id) []*userExit {
	exits := []*userExit{}
	for _, exit := range []*userExit{&self.lostExit, &self.namedExit} {
		if exit.clientId == clientId {
			exits = append(exits, exit)
		}
	}
	return exits
}

// Counts a request for the provider by name whose evaluation failed, for whichever
// reason; a failure of the provider's own is noted before (note). Reports whether
// it is an exit of the user's own to ask for by name again. One that is not is
// tried in its turn from now on. A network change does not start this count over,
// so a device whose link comes and goes gets to the other providers too.
func (self *failedProviderOrder) noteFailedRequest(clientId Id, maxCount int) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	exits := self.exitsWithLock(clientId)
	for _, exit := range exits {
		exit.failedRequestCount += 1
	}
	if 0 < len(exits) && !self.keepsPlaceWithLock(clientId) {
		self.failWithLock(clientId, maxCount)
	}
	return self.keepsPlaceWithLock(clientId)
}

// Whether the provider is an exit of the user's own that did not fail often
// enough in a row, nor was asked for by name often enough, to lose its place.
//
// called with stateLock
func (self *failedProviderOrder) keepsPlaceWithLock(clientId Id) bool {
	exits := self.exitsWithLock(clientId)
	return 0 < len(exits) && !slices.ContainsFunc(exits, func(exit *userExit) bool {
		return userExitKeptFailureCount < exit.failureCount || userExitRequestCount <= exit.failedRequestCount
	})
}

// The user asks for new exits.
func (self *failedProviderOrder) releaseKept() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lostExit = userExit{}
	self.namedExit = userExit{}
}

func (self *failedProviderOrder) clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lostExit.failureCount = 0
	self.namedExit.failureCount = 0
	self.clientIdFailures = nil
	self.settleMemoryWithLock()
}

// Drops the map once it is empty, and counts what it holds in the window's
// ledger.
//
// called with stateLock
func (self *failedProviderOrder) settleMemoryWithLock() {
	if len(self.clientIdFailures) == 0 {
		self.clientIdFailures = nil
		self.peakCount = 0
	}
	self.memory.settleWithLock(windowRecordMapByteCount(self.peakCount, len(self.clientIdFailures), removedProviderMapBaseByteCount, removedProviderSlotByteCount, 0))
}

// Gives back what the failures count in the window's ledger, for the window's
// close; they count nothing after.
func (self *failedProviderOrder) endMemory() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memory.endWithLock()
}

// The destinations in the order a round tries them: those that have not failed
// as they are, then the failed ones, the oldest failure first. The list given
// is not changed.
func (self *failedProviderOrder) order(destinations []enumeratedDestination) []enumeratedDestination {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.clientIdFailures) == 0 {
		return destinations
	}
	ordered := slices.Clone(destinations)
	slices.SortStableFunc(ordered, func(a enumeratedDestination, b enumeratedDestination) int {
		// zero for none
		return cmp.Compare(self.clientIdFailures[a.destination.Tail()], self.clientIdFailures[b.destination.Tail()])
	})
	return ordered
}

// Whether the provider failed since it last answered.
func (self *failedProviderOrder) failed(clientId Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.clientIdFailures[clientId] != 0
}

// The most failed providers the window orders, none with the cool-off off.
func (self *multiClientWindow) failedProviderMaxCount() int {
	if self.cooloffTimeout() <= 0 {
		return 0
	}
	return self.cooloffMaxCount()
}

// Notes the exit a Fixed IP window removes with cause as the user's own. An exit
// that was closed, by the user, a shuffle or a new profile, was not lost.
func (self *multiClientWindow) keepLostExit(client *multiClientChannel, cause windowRemovalCause, stickyExit bool) {
	if !stickyExit || cause == windowRemovalClosed || client.args == nil || client.args.Destination.Len() == 0 {
		return
	}
	self.failedProviders.keepLost(client.args.Destination.Tail())
}

// When a window below its minimum counts as connected.
//
// A discovery window's minimum is what it looks for (two exits for Web and
// Streaming), not what the user's traffic needs: one exit carries all of it.
// Where the platform has no second provider to offer, the window held one exit
// for good and never read as connected, so the app showed "reconnecting", or
// "finding providers", for as long as the connection lasted, while everything
// worked.
//
// The minimum therefore also counts as met while the window holds a usable
// exit and its last search added none: it has what there is. A usable exit is
// one the minimum already counts (hardMinimumClientCount).
//
// A search is an expansion pass. It added none when the platform answered it
// with nothing beside the candidates the pass was evaluating, or when it added
// no exit, and in both cases only if every candidate the pass tried was
// admitted or failed as its provider's own failure. A search that failed, was
// refused or was cancelled, or one of whose candidates was dropped for a reason
// of ours, says nothing of the providers and changes nothing here. Neither does
// a request for one kind of provider alone, as a probe's or a waiting flow's.
//
// This only changes what the window reports. It searches on as before, but for
// one thing: a pass that nobody else is offered to ends once every exit has
// ended (searchLeftWithEndedExit), so that the next asks for their providers
// too.
package connect

// What a discovery window's searches found. Guarded by the window stateLock.
type windowSearch struct {
	// the last search that says something of the providers added no exit
	addedNone bool
	// counts the passes, so an answer is only its own pass's
	passCount uint64
	// the pass's last answer held no provider
	answeredEmpty bool
	// notified when answeredEmpty becomes true, made by the first subscriber
	changed *Monitor
}

// A pass begins, or the profile retired the window's clients: no answer asked
// for before counts.
//
// must be called with stateLock
func (self *multiClientWindow) beginSearchWithLock() {
	self.search.passCount += 1
	self.search.answeredEmpty = false
	// ip_remote_multi_client_fill.go
	self.pool.passGeneration = self.formation.Load().currentGeneration()
	self.pool.empty = false
}

func (self *multiClientWindow) beginSearch() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.beginSearchWithLock()
}

// The pass a request made now is asked for.
func (self *multiClientWindow) searchPass() uint64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.search.passCount
}

// Records the platform's answer to a request for the whole pool, asked for
// pass. Providers offered to a window with no usable exit form it anew. One
// with an exit stays as it is while they are evaluated: one more exit never
// makes it less connected.
func (self *multiClientWindow) noteSearchAnswer(pass uint64, offered bool) {
	formsAnew := offered && self.hardMinimumClientCount(false) == 0
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if formsAnew {
		self.search.addedNone = false
	}
	if self.search.passCount != pass {
		return
	}
	self.search.answeredEmpty = !offered
	if !offered && self.search.changed != nil {
		self.search.changed.NotifyAll()
	}
}

// Settles the current pass's search as far as it got: the candidates it tried,
// the ones of them that failed as their providers' own failures, and the ones
// admitted. Returns whether the last search added none.
func (self *multiClientWindow) settleSearch(triedCount int, providerFailedCount int, admittedCount int) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	addedNone := self.search.answeredEmpty || 0 < triedCount && admittedCount == 0
	if addedNone && triedCount == providerFailedCount+admittedCount {
		self.search.addedNone = true
	}
	self.settlePoolWithLock(triedCount, admittedCount)
	return self.search.addedNone
}

// Whether nobody else is on offer to the current pass, whose requests leave out
// the provider of an exit that has ended (discoveryRoundExclusions), and no exit
// of the connection is left. The window clears an ended exit away between
// passes, so a pass that waited out its time here would keep the connection
// without any exit, though the providers of those it had are there to be had.
// The next pass asks for them, unless they are left out for a reason of their
// own (ip_remote_multi_client_cooloff.go).
//
// Clearing an exit away resets the flows it still has. While another exit is
// left, a connection attempt that the ended one never answered goes on there
// with its next retransmit (clientDialFailure), so the pass then waits out its
// time. A warned exit is one too: it carries flows until it ends.
//
// An exit that ended ends one pass at most: between passes the window lets it
// go, or keeps it warned while many fail at once (verdictRemovalAllowed), and
// the requests of a pass name no warned exit.
func (self *multiClientWindow) searchLeftWithEndedExit() bool {
	// the limited window has no formation, and doesn't know of the others' exits
	formation := self.formation.Load()
	// before this window's lock: two windows' locks are never held at once
	if formation == nil || formation.holdsExitBeside(self) {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.search.answeredEmpty {
		return false
	}
	leftOut := false
	for _, client := range self.clients {
		if !client.IsDone() {
			return false
		}
		leftOut = leftOut || !client.isWarning()
	}
	return leftOut
}

// Notifies the pass of its next empty answer.
func (self *multiClientWindow) searchNotify() <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.search.changed == nil {
		self.search.changed = NewMonitor()
	}
	return self.search.changed.NotifyChannel()
}

// Whether the last search that says something of the providers added none.
func (self *multiClientWindow) searchAddedNone() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.search.addedNone
}

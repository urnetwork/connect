// When the windows hold the exits they look for, and which formation of the
// windows that is.
//
// WindowExpandEvent.MinSatisfied says that traffic can flow: with no fixed
// window type it is met by the first exit of the speed window, while the
// quality window still holds none. TargetSize is no measure of it either: a
// window publishes what it holds as its target at the end of each pass, and a
// place with fewer providers never reaches the target. What an app does once,
// when the exits it will use are there, such as measuring them, reads these two
// fields instead:
//   - Filled: every window the profile uses holds its target, the standing
//     reserve included, or holds a usable exit and every provider there is
//     (windowPool). False while a cold device's window is held to one exit
//     (ip_remote_multi_client_cold_hold.go). Where the platform goes on
//     offering providers that fail, a window short of its target never reads
//     filled, so a reader needs a time limit of its own. The limited window is
//     left out, as in MinSatisfied.
//   - FormGeneration: changes when the windows of one connection start over: a
//     profile change that chooses another window or size, or that the exits
//     cannot carry (performanceProfileRetiresClients), a shuffle, and the end
//     of every exit the windows it uses held; what a window it does not use
//     holds counts for nothing. Replacing some of the exits does not change it,
//     nor does a network change, which keeps them. A new connection has new
//     windows and counts from zero.
//
// The two are published together, and the merged event is filled only when every
// window it merges has published in the newest formation, that it is filled or
// that the profile does not use it. A reader that sees Filled in a
// FormGeneration it has not acted on acts once, so a new formation must never
// read filled by what a window knew before it:
//   - A pass judges its window by the target it planned. One that began under
//     another profile than the window has now publishes not filled; the next pass,
//     which the profile change woke, plans under the new one. The profile is on
//     every window before the formation it starts, and a shuffle ends the exits
//     before it starts one, so both are read after the generation.
//   - That a window holds every provider there is counts in the formation its
//     pass began in alone.
//   - A window that was not used says nothing of a formation it has not
//     published in: the new profile may use it. Every new formation therefore
//     wakes all windows to publish.
//
// Threading: a window's fill is read and published under its fillLock, so a
// later read is never overwritten by an earlier one. fillLock is taken before
// the window and channel locks and never under them.
package connect

import (
	"sync"
	"sync/atomic"
)

// The formation of one connection's normal windows. Safe for concurrent use;
// nil, for a bare window, counts nothing.
type windowFormation struct {
	stateLock sync.Mutex
	// written under stateLock
	generation atomic.Uint64
	// the ends of the exits each window the profile uses held when it last
	// published
	windowExitDones map[WindowType][]<-chan struct{}
	// wake the windows to publish under a new generation. Not changed once made.
	resizeMonitors []*Monitor
	// every window of the connection, the limited one too. Set before the
	// windows read the formation, and not changed after.
	windows []*multiClientWindow
}

func newWindowFormation(resizeMonitors ...*Monitor) *windowFormation {
	return &windowFormation{
		windowExitDones: map[WindowType][]<-chan struct{}{},
		resizeMonitors:  resizeMonitors,
	}
}

// The windows start over, once they took what caused it.
func (self *windowFormation) start() {
	if self == nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.startWithLock()
	}()
	self.wake()
}

func (self *windowFormation) startWithLock() {
	self.generation.Add(1)
	// what they held before says nothing of the new formation
	clear(self.windowExitDones)
}

func (self *windowFormation) currentGeneration() uint64 {
	if self == nil {
		return 0
	}
	return self.generation.Load()
}

// Whether another window than except that takes the connection's traffic holds
// an exit that has not ended. Takes each window's lock in turn, never two at
// once, so it is called with no window lock held.
func (self *windowFormation) holdsExitBeside(except *multiClientWindow) bool {
	for _, window := range self.windows {
		if window != except && !window.profileInactive() && window.hasUsableExit() {
			return true
		}
	}
	return false
}

func (self *windowFormation) wake() {
	for _, resizeMonitor := range self.resizeMonitors {
		resizeMonitor.NotifyAll()
	}
}

// Records the ends of the exits the window holds now, and returns the
// generation. The windows start over when every exit they held has ended,
// though a window may hold new ones by the time it publishes.
func (self *windowFormation) note(windowType WindowType, exitDones []<-chan struct{}) uint64 {
	if self == nil {
		return 0
	}
	generation, started := func() (uint64, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		held := false
		survived := false
		for _, windowExitDones := range self.windowExitDones {
			for _, exitDone := range windowExitDones {
				held = true
				select {
				case <-exitDone:
				default:
					survived = true
				}
			}
		}
		started := held && !survived
		if started {
			self.startWithLock()
		}
		self.windowExitDones[windowType] = exitDones
		return self.generation.Load(), started
	}()
	if started {
		self.wake()
	}
	return generation
}

// Whether a profile change starts the windows over: it chooses another window
// or size, or its clients cannot carry it.
func performanceProfileStartsFormation(previous *PerformanceProfile, next *PerformanceProfile) bool {
	previousWindowType, previousWindowSize, previousFixed := previous.FixedWindow()
	nextWindowType, nextWindowSize, nextFixed := next.FixedWindow()
	return previousFixed != nextFixed ||
		previousWindowType != nextWindowType ||
		previousWindowSize != nextWindowSize ||
		performanceProfileRetiresClients(previous, next)
}

// Whether a window holds every provider there is, as its passes find out. The
// search's own note (ip_remote_multi_client_search.go) doesn't say that: a pass
// whose candidates all failed added no exit, where the platform may have many
// more, and that note stays for as long as the window holds an exit. Guarded by
// the window stateLock.
type windowPool struct {
	// the formation the pass began in
	passGeneration uint64
	// the platform's last answer to the pass held no provider beside the
	// window's exits and candidates, and the pass left none out
	// (ip_remote_multi_client_cooloff.go)
	empty bool
	// found by a pass that began in heldGeneration, and no provider has been
	// offered or admitted since
	held           bool
	heldGeneration uint64
}

// Records the platform's answer to a request for the whole pool, asked for
// pass. leftOutCount is the providers the request left out though the window
// has none of them.
func (self *multiClientWindow) notePoolAnswer(pass uint64, offered bool, leftOutCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	empty := !offered && leftOutCount == 0
	if !empty {
		self.pool.held = false
	}
	if self.search.passCount == pass {
		self.pool.empty = empty
	}
}

// An exit joined the window: what it holds is counted anew.
func (self *multiClientWindow) notePoolAdmission() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.pool.held = false
}

// Settles what the current pass found: with nobody else on offer, the window
// holds every provider there is once each candidate the pass tried is an exit.
// One that failed is still on offer. So may be the provider of an exit that has
// ended, which the pass's requests left out: the next pass clears such an exit
// away before it asks.
//
// must be called with stateLock
func (self *multiClientWindow) settlePoolWithLock(triedCount int, admittedCount int) {
	if self.pool.empty && triedCount == admittedCount && !self.holdsEndedExitWithLock() {
		self.pool.held = true
		self.pool.heldGeneration = self.pool.passGeneration
	}
}

// must be called with stateLock
func (self *multiClientWindow) holdsEndedExitWithLock() bool {
	for _, client := range self.clients {
		if client.IsDone() {
			return true
		}
	}
	return false
}

// Whether the window was found, in this formation, to hold every provider there
// is.
func (self *multiClientWindow) holdsPool(generation uint64) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.pool.held && self.pool.heldGeneration == generation
}

// What a pass judges its window's fill by.
type windowFillPlan struct {
	// the pass's target, before a degraded control api caps it
	targetSize       int
	fixedDestination bool
	// the cold hold holds the window
	held bool
	// the profile the pass read
	performanceProfile *PerformanceProfile
}

// Publishes whether the window holds the plan's target, or all there is; never
// while it is held cold, nor when its profile is no longer the plan's. Must be
// called with no window or channel lock held.
func (self *multiClientWindow) publishFill(plan windowFillPlan) {
	if self.windowType == WindowTypeLimited {
		return
	}
	self.fillLock.Lock()
	defer self.fillLock.Unlock()
	isUnused := func() bool {
		return !plan.fixedDestination && self.profileInactive()
	}
	var exitDones []<-chan struct{}
	if !isUnused() {
		exitDones = self.liveExitDones()
	}
	generation := self.formation.Load().note(self.windowType, exitDones)
	// read after the generation (see the file comment)
	performanceProfile, _ := self.performanceProfileSnapshot()
	unused := isUnused()
	usableCount := self.hardMinimumClientCount(plan.fixedDestination)
	filled := !plan.held && !unused && performanceProfile == plan.performanceProfile &&
		0 < plan.targetSize && 0 < usableCount &&
		(plan.targetSize <= usableCount || !plan.fixedDestination && self.holdsPool(generation))
	self.monitor.setFill(filled, unused, generation)
}

// The ends of the window's exits that have not ended, warned ones included.
func (self *multiClientWindow) liveExitDones() []<-chan struct{} {
	exitDones := []<-chan struct{}{}
	for _, client := range self.unorderedClients() {
		if !client.IsDone() {
			exitDones = append(exitDones, client.Done())
		}
	}
	return exitDones
}

// Records the window's fill, and whether the profile leaves the window unused,
// on the expand event and dispatches to listeners when it changed.
func (self *RemoteUserNatMultiClientMonitor) setFill(filled bool, unused bool, formGeneration uint64) {
	var windowExpandEvent WindowExpandEvent
	changed := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.windowExpandEvent.Filled != filled || self.windowExpandEvent.fillUnused != unused || self.windowExpandEvent.FormGeneration != formGeneration {
			self.windowExpandEvent.Filled = filled
			self.windowExpandEvent.fillUnused = unused
			self.windowExpandEvent.FormGeneration = formGeneration
			changed = true
		}
		windowExpandEvent = self.windowExpandEvent
	}()
	if !changed {
		return
	}
	for _, callback := range self.monitorEventCallbacks.Get() {
		callback.Dispatch(&windowExpandEvent, nil, false)
	}
}

// The merge of several windows' fill (see the file comment).
type windowFillMerge struct {
	generation  uint64
	windowCount int
	// the windows that were filled in generation, and those that were unused
	filledCount int
	unusedCount int
}

func (self *windowFillMerge) add(windowExpandEvent *WindowExpandEvent) {
	if self.generation < windowExpandEvent.FormGeneration {
		self.generation = windowExpandEvent.FormGeneration
		self.filledCount, self.unusedCount = 0, 0
	}
	self.windowCount += 1
	if windowExpandEvent.FormGeneration != self.generation {
		return
	}
	if windowExpandEvent.fillUnused {
		self.unusedCount += 1
	} else if windowExpandEvent.Filled {
		self.filledCount += 1
	}
}

func (self *windowFillMerge) filled() bool {
	return 0 < self.filledCount && self.filledCount+self.unusedCount == self.windowCount
}

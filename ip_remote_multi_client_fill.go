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
//     reserve included, or holds a usable exit while its last search added none
//     (ip_remote_multi_client_search.go): it has what there is. False while a
//     cold device's window is held to one exit
//     (ip_remote_multi_client_cold_hold.go), and while the control api is
//     degraded and the window short of its target. A window that loses an exit
//     reads false until it is replaced, unless its last search had already
//     found no other. The limited window is left out, as in MinSatisfied.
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
//     every window before the formation it starts, so it is read after the
//     generation.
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
)

// The formation of one connection's normal windows. Safe for concurrent use;
// nil, for a bare window, counts nothing.
type windowFormation struct {
	stateLock  sync.Mutex
	generation uint64
	// the ends of the exits each window the profile uses held when it last
	// published
	windowExitDones map[WindowType][]<-chan struct{}
	// wake the windows to publish under a new generation. Not changed once made.
	resizeMonitors []*Monitor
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
	self.generation += 1
	// what they held before says nothing of the new formation
	clear(self.windowExitDones)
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
		return self.generation, started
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

// Publishes whether the window holds the plan's target, or all there are; never
// while it is held cold, nor when its profile is no longer the plan's. Must be
// called with no window or channel lock held.
func (self *multiClientWindow) publishFill(plan windowFillPlan) {
	if self.windowType == WindowTypeLimited {
		return
	}
	self.fillLock.Lock()
	defer self.fillLock.Unlock()
	usableCount := self.hardMinimumClientCount(plan.fixedDestination)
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
	filled := !plan.held && !unused && performanceProfile == plan.performanceProfile &&
		0 < plan.targetSize && 0 < usableCount &&
		(plan.targetSize <= usableCount || !plan.fixedDestination && self.searchAddedNone())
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

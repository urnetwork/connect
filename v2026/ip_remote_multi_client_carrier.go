package connect

// Window carriers (owner, 2026-12-08: "Prioritize + wait for a slot").
//
// Every window client, member or candidate, holds one platform carrier of its
// device's carrier budget (PlatformTransportBudget) from its construction to
// its end, and the device's provider holds its own beside them. On a 64 MiB
// phone the budget holds 16 carriers and the provider 3, so the windows share
// 13, while they are configured for quality 10, speed 2 and limited 10. Once
// they held 13, every new candidate's transport waited for a carrier while its
// evaluation clock ran out, the windows that decide Connected (quality and
// speed) could not replace the exits they lost, and the limited window kept
// the carriers they needed (device stall 2026-12-08 07:01-07:09Z).
//
// MultiClientSettings.WindowCarrierCapacity is how many carriers the windows
// may hold together, members and candidates. The owner sets it from its budget
// and the other carriers it holds, and RemoteUserNatMultiClient
// .SetWindowCarrierCapacity follows a change. Zero leaves every window
// unbounded by carriers, as before. Under a capacity:
//
//   - The members of all windows hold at most the capacity minus
//     WindowCarrierCandidateReserve, so a candidate can always be evaluated,
//     and at least one carrier, so a capacity at or below the reserve still
//     lets the windows reach Connected.
//   - The windows of WindowCarrierPriority, in its order, take their minimums
//     first and then grow toward their hard max, each from what the ones before
//     it leave: a window's minimum and hard max are capped to its share, so a
//     share smaller than the configured minimum lowers the minimum, and with it
//     what the window needs to count as satisfied. A window below its minimum
//     takes a free carrier ahead of every window after it.
//   - A window not listed (the limited window) holds, members and candidates,
//     only what the listed windows leave: the member carriers minus each listed
//     window's members or minimum, whichever is more, so a listed window's
//     minimum stays its own while it is below it. When the capacity drops, or a
//     listed window grows past its minimum, the leftover shrinks, and the
//     unlisted window's capacity collapse gives up its excess exits: idle ones
//     at once (one that never carried traffic too, once its age passes the
//     grace period), and ones carrying flows past the collapse deadline, as
//     every capacity collapse does.
//   - A candidate's client is built only once its window holds a carrier for it
//     (acquireCandidateCarrier), so its transport never waits for one and its
//     evaluation clock starts after the carrier is assigned. A pass that gets
//     no carrier builds nothing and leaves the expansion backoff alone, and the
//     window passes again when a carrier frees. No carrier is granted until
//     every window has published its sizing in its first pass, so none takes
//     a carrier that another's share needs before that one has sized itself.
//
// The policy does not reserve the budget itself: the capacity is the owner's
// count of what the budget leaves the windows, and the budget still gates
// every transport. Safe for concurrent use. Its lock is a leaf: wakes run
// after it is released.

import (
	"slices"
	"sync"
)

// One window's sizing as its last resize pass computed it, before the carrier
// caps, and its members then.
type windowCarrierState struct {
	// whether the window routes flows: a fixed window profile leaves the other
	// normal window inactive, and an inactive window takes no share
	active bool
	// the window's clients, warned ones included: each holds a carrier
	members int
	// the window's minimum (its fixed size, for a fixed window)
	minSize int
	// the window's hard max; 0 is unbounded
	hardMax int
}

// The shares of one capacity. Read-only once computed.
type windowCarrierAllocation struct {
	// each active listed window's minimum and hard max under the carriers
	minimum map[WindowType]int
	maximum map[WindowType]int
	// what the unlisted windows may hold, members and candidates
	leftover int
}

// The shares of capacity carriers among the windows, given each window's
// state: the member carriers (capacity minus reserve, at least one of a
// positive capacity) go to the active listed windows in priority order,
// minimums first and then growth toward each hard max, and what the listed
// windows' members or minimums leave is the unlisted windows'. Pure, so it is
// tested directly.
func allocateWindowCarriers(
	capacity int,
	reserve int,
	priority []WindowType,
	states map[WindowType]windowCarrierState,
) windowCarrierAllocation {
	allocation := windowCarrierAllocation{
		minimum: map[WindowType]int{},
		maximum: map[WindowType]int{},
	}
	memberCarriers := max(min(max(0, capacity), 1), capacity-max(0, reserve))
	listed := []WindowType{}
	for _, windowType := range priority {
		if state, ok := states[windowType]; ok && state.active && !slices.Contains(listed, windowType) {
			listed = append(listed, windowType)
		}
	}
	remaining := memberCarriers
	for _, windowType := range listed {
		minimum := min(max(0, states[windowType].minSize), remaining)
		allocation.minimum[windowType] = minimum
		remaining -= minimum
	}
	for _, windowType := range listed {
		extra := remaining
		if hardMax := states[windowType].hardMax; 0 < hardMax {
			extra = min(extra, max(0, hardMax-allocation.minimum[windowType]))
		}
		allocation.maximum[windowType] = allocation.minimum[windowType] + extra
		remaining -= extra
	}
	used := 0
	for _, windowType := range listed {
		used += max(states[windowType].members, allocation.minimum[windowType])
	}
	allocation.leftover = max(0, memberCarriers-used)
	return allocation
}

type windowCarrierPolicy struct {
	stateLock sync.Mutex
	capacity  int
	reserve   int
	priority  []WindowType
	// the carriers each window's clients hold: one from the grant before a
	// candidate's client is built until its channel ends, members included
	held map[WindowType]int
	// each window's state from its last resize pass
	states map[WindowType]windowCarrierState
	// the windows of the multi client: no carrier is granted until each has
	// published its state, so no window takes a carrier another one's share
	// needs before that window has sized itself
	windows map[WindowType]bool
	// the windows' resize wakes, called with no lock held
	wakes []func()
}

func newWindowCarrierPolicy(settings *MultiClientSettings) *windowCarrierPolicy {
	return &windowCarrierPolicy{
		capacity: max(0, settings.WindowCarrierCapacity),
		reserve:  max(0, settings.WindowCarrierCandidateReserve),
		priority: slices.Clone(settings.WindowCarrierPriority),
		held:     map[WindowType]int{},
		states:   map[WindowType]windowCarrierState{},
		windows:  map[WindowType]bool{},
	}
}

// Registers a window and its resize wake. Called while the windows are built,
// before their resize passes start.
func (self *windowCarrierPolicy) addWindow(windowType WindowType, wake func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.windows[windowType] = true
	self.wakes = append(self.wakes, wake)
}

func (self *windowCarrierPolicy) wakeAll(wakes []func()) {
	for _, wake := range wakes {
		wake()
	}
}

// Sets the capacity, and wakes every window to size itself under it.
func (self *windowCarrierPolicy) setCapacity(capacity int) {
	capacity = max(0, capacity)
	wakes := func() []func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.capacity == capacity {
			return nil
		}
		self.capacity = capacity
		return slices.Clone(self.wakes)
	}()
	self.wakeAll(wakes)
}

func (self *windowCarrierPolicy) capacitySnapshot() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.capacity
}

// Records a window's state from its resize pass. A change wakes the windows,
// whose shares follow from every window's state.
func (self *windowCarrierPolicy) publish(windowType WindowType, state windowCarrierState) {
	wakes := func() []func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if previous, ok := self.states[windowType]; ok && previous == state {
			return nil
		}
		self.states[windowType] = state
		if self.capacity <= 0 {
			return nil
		}
		return slices.Clone(self.wakes)
	}()
	self.wakeAll(wakes)
}

// Must be called with stateLock.
func (self *windowCarrierPolicy) allocationWithLock() windowCarrierAllocation {
	return allocateWindowCarriers(self.capacity, self.reserve, self.priority, self.states)
}

// Must be called with stateLock.
func (self *windowCarrierPolicy) listedWithLock(windowType WindowType) bool {
	return slices.Contains(self.priority, windowType)
}

// Must be called with stateLock. A window's carriers: its grants, or its
// members when more of them hold carriers than it was granted.
func (self *windowCarrierPolicy) heldWithLock(windowType WindowType) int {
	return max(self.held[windowType], self.states[windowType].members)
}

// The window's size under its carrier share: a listed window's minimum,
// fixed size, maximum and hard max are capped to its share, and an unlisted
// window's to the leftover. A share of 0 leaves the hard max as it is, since 0
// there is unbounded; memberCeiling bounds the members then. Without a
// capacity the size is returned unchanged.
func (self *windowCarrierPolicy) capWindowSize(windowType WindowType, size WindowSizeSettings) WindowSizeSettings {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.capacity <= 0 {
		return size
	}
	allocation := self.allocationWithLock()
	var minimum int
	var maximum int
	if self.listedWithLock(windowType) {
		state, ok := self.states[windowType]
		if !ok || !state.active {
			return size
		}
		minimum = allocation.minimum[windowType]
		maximum = allocation.maximum[windowType]
	} else {
		minimum = allocation.leftover
		maximum = allocation.leftover
	}
	return capWindowSizeSettings(size, minimum, maximum)
}

// size with its minimum and fixed size at most minimum, and its maximum, hard
// max and the counts within it at most maximum.
func capWindowSizeSettings(size WindowSizeSettings, minimum int, maximum int) WindowSizeSettings {
	minimum = min(minimum, maximum)
	size.WindowSizeMin = min(size.WindowSizeMin, minimum)
	size.WindowSizeMax = min(size.WindowSizeMax, maximum)
	if 0 < size.FixedWindowSize {
		// a fixed window keeps its fixed target, smaller; a share of none
		// leaves it nothing to build
		size.FixedWindowSize = min(size.FixedWindowSize, minimum)
	}
	if 0 < maximum && (size.WindowSizeHardMax <= 0 || maximum < size.WindowSizeHardMax) {
		size.WindowSizeHardMax = maximum
	}
	size.WindowSizeMinP2pOnly = min(size.WindowSizeMinP2pOnly, maximum)
	size.WindowSizeMinIpv6Capable = min(size.WindowSizeMinIpv6Capable, maximum)
	size.KeepHealthiestCount = min(size.KeepHealthiestCount, maximum)
	return size
}

// The most members the window may hold under its share, and whether a
// capacity bounds it: the capacity collapse sheds the members above it, to
// none when the share is none.
func (self *windowCarrierPolicy) memberCeiling(windowType WindowType) (int, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.capacity <= 0 {
		return 0, false
	}
	allocation := self.allocationWithLock()
	if self.listedWithLock(windowType) {
		state, ok := self.states[windowType]
		if !ok || !state.active {
			return 0, false
		}
		return allocation.maximum[windowType], true
	}
	return allocation.leftover, true
}

// A carrier for one candidate of the window, granted only when one is free
// and no window ahead of it needs it: a listed window below its minimum is
// ahead of every window after it, and every listed window is ahead of an
// unlisted one. A listed window holds at most its share and the candidate
// reserve beyond it; an unlisted window holds at most the leftover. Returns
// the release, which may be called more than once, and false when no carrier
// is granted. Without a capacity every candidate gets one, still counted, so
// a capacity set later starts from what the windows hold.
func (self *windowCarrierPolicy) tryAcquire(windowType WindowType) (func(), bool) {
	granted := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if 0 < self.capacity && !self.grantableWithLock(windowType) {
			return false
		}
		self.held[windowType] += 1
		return true
	}()
	if !granted {
		return nil, false
	}
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			self.release(windowType)
		})
	}, true
}

// Must be called with stateLock and a positive capacity.
func (self *windowCarrierPolicy) grantableWithLock(windowType WindowType) bool {
	for registeredWindowType := range self.windows {
		if _, ok := self.states[registeredWindowType]; !ok {
			// a window has not sized itself: its share is unknown. Every
			// window publishes at the start of its first pass
			return false
		}
	}
	windowTypes := map[WindowType]bool{}
	for heldWindowType := range self.held {
		windowTypes[heldWindowType] = true
	}
	for stateWindowType := range self.states {
		windowTypes[stateWindowType] = true
	}
	held := 0
	for heldWindowType := range windowTypes {
		held += self.heldWithLock(heldWindowType)
	}
	free := self.capacity - held
	if free <= 0 {
		return false
	}
	allocation := self.allocationWithLock()
	listed := self.listedWithLock(windowType)
	ahead := 0
	for _, priorityWindowType := range self.priority {
		if listed && priorityWindowType == windowType {
			break
		}
		if minimum, ok := allocation.minimum[priorityWindowType]; ok {
			ahead += max(0, minimum-self.heldWithLock(priorityWindowType))
		}
	}
	if free <= ahead {
		return false
	}
	if listed {
		state, ok := self.states[windowType]
		if !ok || !state.active {
			// a window that has not sized itself, or routes nothing, takes
			// from the free carriers only
			return true
		}
		maximum := allocation.maximum[windowType]
		return 0 < maximum && self.heldWithLock(windowType) < maximum+self.reserve
	}
	return self.heldWithLock(windowType) < allocation.leftover
}

func (self *windowCarrierPolicy) release(windowType WindowType) {
	wakes := func() []func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if 0 < self.held[windowType] {
			self.held[windowType] -= 1
		}
		if self.capacity <= 0 {
			return nil
		}
		return slices.Clone(self.wakes)
	}()
	self.wakeAll(wakes)
}

// The carriers the windows hold and the capacity, for tests and diagnostics.
func (self *windowCarrierPolicy) heldSnapshot() (held map[WindowType]int, capacity int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held = map[WindowType]int{}
	for windowType := range self.held {
		held[windowType] = self.heldWithLock(windowType)
	}
	return held, self.capacity
}

// --- window ---

// Publishes this window's sizing for the carriers and returns its size
// under its share (windowCarrierPolicy.capWindowSize). size is the pass's
// size before the caps; fixedWindowType is the profile's fixed window, nil in
// auto. Must be called with no lock held.
func (self *multiClientWindow) carrierWindowSize(size WindowSizeSettings, fixedWindowType *WindowType) WindowSizeSettings {
	policy := self.carrierPolicy
	if policy == nil {
		return size
	}
	fixedDestinationSize, fixedDestination := 0, false
	if self.generator != nil {
		fixedDestinationSize, fixedDestination = self.generator.FixedDestinationSize()
	}
	state := windowCarrierState{
		active:  fixedWindowType == nil || *fixedWindowType == self.windowType,
		minSize: size.WindowSizeMin,
		hardMax: size.WindowSizeHardMax,
	}
	if 0 < size.FixedWindowSize {
		state.minSize = size.FixedWindowSize
	}
	if fixedDestination {
		state.active = true
		state.minSize = fixedDestinationSize
		state.hardMax = fixedDestinationSize
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		state.members = len(self.clients)
	}()
	policy.publish(self.windowType, state)
	return policy.capWindowSize(self.windowType, size)
}

// The window's size under its share, from the state it last published. Must
// be called with stateLock; takes only the policy's leaf lock.
func (self *multiClientWindow) carrierCappedWindowSizeWithLock(size WindowSizeSettings) WindowSizeSettings {
	if self.carrierPolicy == nil {
		return size
	}
	return self.carrierPolicy.capWindowSize(self.windowType, size)
}

// A carrier for one candidate of this window (windowCarrierPolicy.tryAcquire).
// Without a policy every candidate gets one.
func (self *multiClientWindow) acquireCandidateCarrier() (func(), bool) {
	if self.carrierPolicy == nil {
		return func() {}, true
	}
	return self.carrierPolicy.tryAcquire(self.windowType)
}

// The most members this window may hold under its share, and whether a
// capacity bounds it (windowCarrierPolicy.memberCeiling).
func (self *multiClientWindow) carrierMemberCeiling() (int, bool) {
	if self.carrierPolicy == nil {
		return 0, false
	}
	return self.carrierPolicy.memberCeiling(self.windowType)
}

// SetWindowCarrierCapacity sets how many platform carriers the windows may
// hold together, members and candidates (MultiClientSettings
// .WindowCarrierCapacity), as the owner's carrier budget and its other
// carriers change. Zero removes the bound.
func (self *RemoteUserNatMultiClient) SetWindowCarrierCapacity(capacity int) {
	if self.carrierPolicy != nil {
		self.carrierPolicy.setCapacity(capacity)
	}
}

// WindowCarrierCapacity is how many platform carriers the windows may hold
// together now (SetWindowCarrierCapacity); 0 is unbounded.
func (self *RemoteUserNatMultiClient) WindowCarrierCapacity() int {
	if self.carrierPolicy == nil {
		return 0
	}
	return self.carrierPolicy.capacitySnapshot()
}

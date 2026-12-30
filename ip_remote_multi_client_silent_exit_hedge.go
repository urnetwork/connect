// The silent exit hedge: the cold hold's answer to a first exit that returns
// nothing (ip_remote_multi_client_cold_hold.go).
//
// A held device carries its first request over one exit. The exit passed its
// evaluation, but it can still return nothing for the user's connection: its
// path, its egress or its registration went away since. The hold ends with the
// device's first user traffic, which cannot come over such an exit, so the
// first connection's repeated SYNs would go back to the exit that lost them
// until the blackhole verdict takes it out, after most clients have given up.
//
// While a held device has sent its first TCP SYN and no flow of it has had an
// answer:
//   - SilentExitHedgeTimeout after that SYN the lead window builds a second
//     exit.
//   - SilentExitSecondHedgeTimeout after it the other normal window builds
//     one too.
//   - The added exit is none of the exits the device holds, nor of their
//     parties, in either window (hedgeHeldDestinations): a window's own
//     requests may name an exit again once it is warned, as a silent one soon
//     is.
//   - A connection that waits is offered to the added exit at once, with a copy
//     of its SYN, and not only at its client's next repeat, which may be
//     seconds away (offerAddedExit).
//   - The exits it already waits on stay in its race, so the first of them to
//     answer has the connection: a slow exit is not a dead one.
//   - Each window adds one exit at most, once for the device's life, so a
//     device adds two at most, and never more than its windows hold anyway once
//     it carries traffic. The window's own size still bounds the target.
//   - A window that finds no exit to add within SilentExitHedgeBuildTimeout
//     asks for no other and gives up for good.
//   - A device that sent no SYN for SilentExitHedgeTimeout has no client that
//     waits, and adds nothing until its next one.
//   - The first answer to any flow, a reset included, ends the hedge. The hold
//     itself ends as before, with the first user traffic.
//   - The host's devices share a budget (SilentExitHedgeBudget) that earns a
//     part of an exit with each device opened. When every exit is silent at
//     once, the hedges raise the exits built by that part, not by a multiple.
//
// Apps set no budget and are never held, so nothing here applies to them.
package connect

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type SilentExitHedgeBudgetSettings struct {
	// The part of an exit that each opened device adds to the budget: the most
	// the hedges add to the exits built, as a share of the devices opened,
	// while more devices ask than it covers. Nonpositive adds none.
	ExitsPerDevice float64
	// The most exits the budget saves up, and what it starts with: the hedges
	// a short burst may take at once.
	MaxSavedExits float64
}

func DefaultSilentExitHedgeBudgetSettings() *SilentExitHedgeBudgetSettings {
	return &SilentExitHedgeBudgetSettings{
		// about twice what the hedges take while supply is ordinary
		ExitsPerDevice: 0.25,
		MaxSavedExits:  32,
	}
}

// The exits the silent exit hedges of all of a host's devices may still build.
// Safe for concurrent use.
type SilentExitHedgeBudget struct {
	settings *SilentExitHedgeBudgetSettings

	stateLock sync.Mutex
	// guarded by stateLock
	savedExits float64
}

func NewSilentExitHedgeBudgetWithDefaults() *SilentExitHedgeBudget {
	return NewSilentExitHedgeBudget(DefaultSilentExitHedgeBudgetSettings())
}

func NewSilentExitHedgeBudget(settings *SilentExitHedgeBudgetSettings) *SilentExitHedgeBudget {
	return &SilentExitHedgeBudget{
		settings:   settings,
		savedExits: settings.MaxSavedExits,
	}
}

// A device opened. Nil-safe.
func (self *SilentExitHedgeBudget) deviceOpened() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.savedExits = min(self.settings.MaxSavedExits, self.savedExits+max(0, self.settings.ExitsPerDevice))
}

// Takes one exit from the budget, or reports that it holds none. Nil-safe.
func (self *SilentExitHedgeBudget) take() bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.savedExits < 1 {
		return false
	}
	self.savedExits -= 1
	return true
}

// One window's hedge.
type windowSilentExitHedge struct {
	// when a refused hedge asks the budget again; zero before a refusal
	retryTime time.Time
	// when the budget gave the window its exit; zero before
	grantTime time.Time
	// the window's last pass builds toward the exit
	building bool
	// the window has the exit or gave up on it, and adds no other
	ended bool
}

// A device's start, from its first TCP SYN to the first answer any flow of it
// has: what the hedge acts on and the host's counters measure. nil for a device
// with neither, whose every call is a no-op. Safe for concurrent use.
type deviceColdStart struct {
	// nil: the device does not hedge
	budget        *SilentExitHedgeBudget
	stats         *ColdStartStats
	hedgeTimeout  time.Duration
	secondTimeout time.Duration
	buildTimeout  time.Duration

	// when the device sent its first TCP SYN, and its last before any answer
	startTime atomic.Pointer[time.Time]
	synTime   atomic.Pointer[time.Time]
	answered  atomic.Bool
	closed    atomic.Bool

	stateLock sync.Mutex
	// guarded by stateLock
	windowHedges map[WindowType]*windowSilentExitHedge
	// the exits the hedges added, guarded by stateLock
	addedClientIds []Id
}

// The device's start as its settings ask for it: with a budget it hedges, which
// needs the host's record of user traffic, and with counters it is measured. A
// fixed destination has neither: its exit is the user's choice.
func newDeviceColdStart(settings *MultiClientSettings, fixedDestination bool) *deviceColdStart {
	if settings == nil || fixedDestination {
		return nil
	}
	coldStart := &deviceColdStart{
		stats:         settings.ColdStartStats,
		hedgeTimeout:  settings.SilentExitHedgeTimeout,
		secondTimeout: settings.SilentExitSecondHedgeTimeout,
		buildTimeout:  settings.SilentExitHedgeBuildTimeout,
		windowHedges:  map[WindowType]*windowSilentExitHedge{},
	}
	if settings.UserTrafficCarried != nil {
		coldStart.budget = settings.SilentExitHedgeBudget
	}
	if coldStart.budget == nil && coldStart.stats == nil {
		return nil
	}
	coldStart.budget.deviceOpened()
	coldStart.stats.addDevice()
	return coldStart
}

// A flow of the device sent a TCP SYN. True when the held windows then plan
// their hedge: at the device's first, and at one after a pause in which they
// may have passed the device over.
func (self *deviceColdStart) noteSyn() bool {
	if self == nil || self.answered.Load() {
		return false
	}
	now := time.Now()
	previousSynTime := self.synTime.Swap(&now)
	if self.startTime.CompareAndSwap(nil, &now) {
		self.stats.addStart()
		return self.budget != nil
	}
	return self.budget != nil && previousSynTime != nil && self.hedgeTimeout <= now.Sub(*previousSynTime)
}

// A flow of the device had its first answer, over the exit.
func (self *deviceColdStart) noteAnswer(client *multiClientChannel) {
	if self == nil || self.answered.Load() || !self.answered.CompareAndSwap(false, true) {
		return
	}
	if startTime := self.startTime.Load(); startTime != nil {
		self.stats.addAnswer(time.Since(*startTime), self.addedExit(client.ClientId()))
	}
}

// The device's multi client closed.
func (self *deviceColdStart) close() {
	if self == nil || !self.closed.CompareAndSwap(false, true) {
		return
	}
	if self.startTime.Load() != nil && !self.answered.Load() {
		self.stats.addUnanswered()
	}
}

func (self *deviceColdStart) addedExit(clientId Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, addedClientId := range self.addedClientIds {
		if addedClientId == clientId {
			return true
		}
	}
	return false
}

// Whether a held window's pass at `now` builds the window's one added exit, or
// when to look again; zero when nothing but the device's own events changes
// that. `ready` is whether the window holds exactly what the hold gives it: a
// lead window that lost its exit builds a new one without a hedge.
func (self *deviceColdStart) hedge(now time.Time, windowType WindowType, lead bool, ready bool) (bool, time.Time) {
	if self == nil || self.budget == nil || self.answered.Load() {
		return false, time.Time{}
	}
	startTime := self.startTime.Load()
	timeout := self.secondTimeout
	if lead {
		timeout = self.hedgeTimeout
	}
	if startTime == nil || timeout <= 0 {
		return false, time.Time{}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	windowHedge := self.windowHedges[windowType]
	if windowHedge == nil {
		windowHedge = &windowSilentExitHedge{}
		self.windowHedges[windowType] = windowHedge
	}
	if windowHedge.ended {
		return false, time.Time{}
	}
	hedgeTime := startTime.Add(timeout)
	if hedgeTime.Before(windowHedge.retryTime) {
		hedgeTime = windowHedge.retryTime
	}
	if now.Before(hedgeTime) {
		return false, hedgeTime
	}
	if !ready {
		return false, now.Add(timeout)
	}
	if windowHedge.grantTime.IsZero() {
		if self.hedgeTimeout <= now.Sub(*self.synTime.Load()) {
			// no client waits; the next SYN wakes the window
			return false, time.Time{}
		}
		if !self.budget.take() {
			self.stats.addHedgeRefused()
			windowHedge.retryTime = now.Add(timeout)
			return false, windowHedge.retryTime
		}
		windowHedge.grantTime = now
	}
	endTime := windowHedge.grantTime.Add(self.buildTimeout)
	if !now.Before(endTime) {
		windowHedge.ended = true
		return false, time.Time{}
	}
	windowHedge.building = true
	return true, endTime
}

// The window admitted an exit. True for the hedge's: the one that comes while
// the window builds it.
func (self *deviceColdStart) noteExitAdded(windowType WindowType, client *multiClientChannel) bool {
	if self == nil || self.budget == nil {
		return false
	}
	added := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		windowHedge := self.windowHedges[windowType]
		if windowHedge == nil || !windowHedge.building {
			return false
		}
		windowHedge.building = false
		windowHedge.ended = true
		self.addedClientIds = append(self.addedClientIds, client.ClientId())
		return true
	}()
	if added {
		self.stats.addHedgeExit()
	}
	return added
}

// The parent's record of the device's start; nil before the parent published
// it, and for a device that keeps none.
func (self *multiClientWindow) coldStart() *deviceColdStart {
	if hooks := self.coldHoldHooks.Load(); hooks != nil {
		return hooks.coldStart
	}
	return nil
}

// Adds the window's hedge against a silent first exit to its cold hold. Must be
// called with no lock held.
func (self *multiClientWindow) silentExitHedgePlan(now time.Time, coldHold windowColdHold, lead bool) windowColdHold {
	coldStart := self.coldStart()
	if coldStart == nil {
		return coldHold
	}
	ready := self.hardMinimumClientCount(false) == coldHold.target
	hedge, hedgeTime := coldStart.hedge(now, self.windowType, lead, ready)
	if hedge {
		coldHold.added = 1
	}
	if !hedgeTime.IsZero() && (coldHold.hedgeTime.IsZero() || hedgeTime.Before(coldHold.hedgeTime)) {
		coldHold.hedgeTime = hedgeTime
	}
	return coldHold
}

// A pass of the window begins to plan: it builds no exit for the hedge until
// hedge says so. Nil-safe.
func (self *deviceColdStart) beginPass(windowType WindowType) {
	if self == nil || self.budget == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if windowHedge := self.windowHedges[windowType]; windowHedge != nil {
		windowHedge.building = false
	}
}

// Whether the window's last pass builds the exit of its hedge. Nil-safe.
func (self *deviceColdStart) buildingExit(windowType WindowType) bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	windowHedge := self.windowHedges[windowType]
	return windowHedge != nil && windowHedge.building
}

// While the window builds the exit of its hedge, the destinations of the exits
// the device holds, warned ones included: those are what it has no answer from,
// so the window's requests exclude them and name them as its own
// (ip_remote_multi_client_window_destinations.go). None at any other time.
// Must be called with no lock held.
func (self *multiClientWindow) hedgeHeldDestinations() []MultiHopId {
	hooks := self.coldHoldHooks.Load()
	if hooks == nil || hooks.heldDestinations == nil || !hooks.coldStart.buildingExit(self.windowType) {
		return nil
	}
	return hooks.heldDestinations()
}

// The destinations of the exits the device's normal windows hold, in id order.
// Takes each window's lock in turn, never two at once.
func (self *RemoteUserNatMultiClient) heldDestinations() []MultiHopId {
	destinations := []MultiHopId{}
	for windowType, window := range self.windows {
		if windowType == WindowTypeLimited || window == nil {
			continue
		}
		func() {
			window.stateLock.Lock()
			defer window.stateLock.Unlock()
			for _, client := range window.clients {
				destinations = append(destinations, client.Destination())
			}
		}()
	}
	slices.SortFunc(destinations, compareMultiHopIds)
	return slices.Compact(destinations)
}

// The window admitted an exit: when a hedge added it, the device's waiting
// connections are offered to it. Must be called with no lock held, once the
// exit takes flows.
func (self *multiClientWindow) noteColdStartExit(client *multiClientChannel) {
	hooks := self.coldHoldHooks.Load()
	if hooks != nil && hooks.coldStart.noteExitAdded(self.windowType, client) && hooks.offerAddedExit != nil {
		hooks.offerAddedExit(client)
	}
}

// Offers the exit a hedge added to the connections that wait for their first
// answer. Each one's own paid copy of its SYN goes out again over the ordinary
// retry (ip_remote_multi_client_syn_retry.go), to the added exit and to the
// exits it waits on (addedExitField). Must be called with no lock held.
func (self *RemoteUserNatMultiClient) offerAddedExit(client *multiClientChannel) {
	if self.flowReaperDone == nil || !self.reliabilitySettings().DialFailureRerace {
		return
	}
	var updates []*multiClientChannelUpdate
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for owner := self.synPublicationOwnerHead; owner != nil && len(updates) < self.settings.SynRetryPublicationBatchSize; owner = owner.publicationNext {
			updates = append(updates, owner.update)
		}
	}()
	for _, update := range updates {
		if !client.supportsIpPath(update.ipPath) || !update.takeAddedExit(client, self.settings.SilentExitHedgeTimeout) {
			continue
		}
		if bound := update.client.Load(); bound != nil {
			self.unbindWaitingFlow(update, bound)
		}
		self.enqueueSynRetry(update)
	}
}

// Unbinds a flow that has no answer from its exit, for a race that keeps the
// exit in it. Unlike a failed connect (clientDialFailure) this holds nothing
// against the exit: no strike, and no failure at the destination.
func (self *RemoteUserNatMultiClient) unbindWaitingFlow(update *multiClientChannelUpdate, client *multiClientChannel) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if standing, _, _ := update.dialFailureStanding(client, true, false, true); standing != dialFailureBound {
		return
	}
	if updates, ok := self.clientUpdates[client]; ok {
		delete(updates, update)
		if len(updates) == 0 {
			delete(self.clientUpdates, client)
		}
	}
}

// Has the flow's next retry take the added exit along, for which an open race
// gets one more place. False when the flow's connection does not wait for its
// first answer, or its client no longer sends for it.
func (self *multiClientChannelUpdate) takeAddedExit(client *multiClientChannel, sourceTimeout time.Duration) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	owner := self.synRetry
	if self.exitPinned || owner == nil || !owner.validWithLock(self) ||
		sourceTimeout <= time.Since(self.nativeSynOfferTime.time()) {
		return false
	}
	if race := self.race; race != nil {
		if !unansweredSynRetryRaceWithLock(self, race.collapseOrder) || race.clientStates[client] != nil {
			return false
		}
		race.clientLimit += 1
	}
	owner.addedClient = client
	return true
}

// The exits a retry for an added exit goes to: the added one, then those the
// flow waits on. None once the added exit has the SYN, failed the flow or is
// gone; the retry is then placed like any other.
func (self *RemoteUserNatMultiClient) addedExitField(update *multiClientChannelUpdate, addedClient *multiClientChannel) []*multiClientChannel {
	if addedClient == nil || !self.synPublicationClientAvailable(addedClient) {
		return nil
	}
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if slices.Contains(update.dialFailedClients, addedClient) ||
		update.race != nil && update.race.clientStates[addedClient] != nil {
		return nil
	}
	clients := []*multiClientChannel{addedClient}
	for _, client := range update.dialFailedClients {
		if !client.IsDone() && !slices.Contains(update.dialFailureSignaledClients, client) {
			clients = append(clients, client)
		}
	}
	return clients
}

// A flow sent a TCP SYN, which may start the held windows' wait for its answer.
// A flow pinned to one exit is a measurement, not the user's.
func (self *RemoteUserNatMultiClient) noteColdStartSyn(update *multiClientChannelUpdate) {
	if update.exitPinned || !self.coldStart.noteSyn() {
		return
	}
	for _, window := range self.windows {
		if window != nil {
			window.wakeColdHold()
		}
	}
}

// A flow had its first answer over the exit: a proven upstream connect, which
// clears the exit's record of failures at the destination. Must be called with
// no lock held.
func (self *RemoteUserNatMultiClient) noteFlowConnected(client *multiClientChannel, ipPath *IpPath) {
	client.addConnectSuccess(ipPath.Version)
	self.coldStart.noteAnswer(client)
	self.clearDestinationServiceFailure(client, ipPath)
	self.logSmtpProviderOutcome(ipPath, client, "connected")
}

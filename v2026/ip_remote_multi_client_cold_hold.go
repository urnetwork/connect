// The cold hold (server docs/DB-GROWTH-1217.md, L1; owner, 2026-12-17: "Yes,
// measure then build").
//
// A hosted device is built on its proxy's first open: an HTTP request, a SOCKS
// sign-in or dial, or a WireGuard session's first packet. Its windows then
// formed in full at once: a free device's two quality exits and one speed
// exit, a Pro device's five and one. Each exit is a window client with its own
// registration, an opening contract on each of its send sequences, and the
// provider's return contracts, and every contract row stays on the platform's
// disk for the reaper's horizon. On Main on 2026-12-17 the hosted proxy built
// about 73 devices a second, and 15 to 17 a second closed having carried no
// user traffic: their request's dial failed, or their client left before a byte
// was relayed. Their windows opened about 8% of all the platform's contracts.
//
// With the cold hold, the discovery windows of a device that has carried no
// user traffic hold one exit between them:
//   - The lead window (the quality window, or the window a performance profile
//     fixes; udpLeadWindow) builds one exit, which carries the device's first
//     request.
//   - The other normal window builds nothing, unless the device still holds no
//     exit ColdHoldHedgeTimeout after the window started: then it builds one,
//     a hedge against a lead candidate that is slow to answer or fails, so a
//     cold device's first request does not wait out one candidate's
//     evaluation and the expansion backoff after it. Until the device holds an
//     exit, each of its windows tries what failed another one last
//     (coldHoldFailedLast).
//   - The device's first user traffic, which the host records
//     (UserTrafficCarried) and signals (NoteUserActivity), ends the hold for
//     good: every window expands to its target at once. An open of the device
//     is not traffic, and neither is the upkeep its tun sends through it.
//   - A held window asks for no v6-capable or udp exit beyond its one, and
//     swaps none for one: a udp flow is user traffic, which ends the hold.
//   - The hold removes nothing. Its target is also the window's minimum, so
//     the one exit reads as ready.
//   - With a host budget for it, a device whose first connection has had no
//     answer adds an exit in each window
//     (ip_remote_multi_client_silent_exit_hedge.go). The minimum stays.
//
// Apps leave UserTrafficCarried nil: their windows form in full as they
// start. Fixed destinations are unaffected, among them a hosted proxy pinned
// to one exit.
package connect

import (
	"time"
)

// The parent's reads a held window makes of its siblings, published once the
// windows map is complete.
type windowColdHoldHooks struct {
	// whether any normal window of the device holds an exit that takes new
	// flows. Takes each window's lock in turn, never two at once.
	exitHeld func() bool
	// whether the provider failed for any normal window of the device since it
	// last answered that window
	providerFailed func(clientId Id) bool
	// the device's start, for the silent exit hedge and the host's counters;
	// nil when it keeps neither
	coldStart *deviceColdStart
	// offers an exit the hedge added to the connections that wait
	offerAddedExit func(client *multiClientChannel)
	// the destinations of the exits the device's normal windows hold
	heldDestinations func() []MultiHopId
}

// One resize pass's cold hold.
type windowColdHold struct {
	// the device has carried no user traffic, so the window is held
	held bool
	// the most exits the held window builds toward, but for `added`
	target int
	// the exits beyond the target that the pass builds toward because the
	// device's first connection has had no answer
	added int
	// when a held window's hedge is due, and it looks again; zero when it does
	// not wait for one
	hedgeTime time.Time
}

// The pass's target and minimum under the hold: neither above the hold's
// target, which an added exit raises for the target alone.
func (self windowColdHold) targets(targetWindowSize int, windowSizeMin int) (int, int) {
	if !self.held {
		return targetWindowSize, windowSizeMin
	}
	return min(targetWindowSize, self.target+self.added), min(windowSizeMin, self.target)
}

// The host's opt-in, on a normal discovery window.
func (self *multiClientWindow) coldHoldEnabled(fixedDestination bool) bool {
	if self == nil || self.settings == nil || self.settings.UserTrafficCarried == nil {
		return false
	}
	return !fixedDestination && self.windowType != WindowTypeLimited
}

// The window's cold hold for a pass at `now`, which the window's enumerator
// then reads (coldHoldListingHeld). `lead` is the window that carries the
// device's first flows; an inactive window (a profile's other window) is not
// held, since it builds nothing anyway. While held, the host's activity signal
// wakes the window's resize pass. Must be called with no lock held: the hedge
// reads the sibling windows' exits.
func (self *multiClientWindow) coldHoldPlan(now time.Time, fixedDestination bool, inactive bool, lead bool) windowColdHold {
	self.coldStart().beginPass(self.windowType)
	coldHold := self.coldHoldPlanAt(now, fixedDestination, inactive, lead)
	if coldHold.held {
		self.coldHoldTarget.Store(int32(coldHold.target+coldHold.added) + 1)
	} else {
		self.coldHoldTarget.Store(0)
	}
	return coldHold
}

func (self *multiClientWindow) coldHoldPlanAt(now time.Time, fixedDestination bool, inactive bool, lead bool) windowColdHold {
	if !self.coldHoldEnabled(fixedDestination) || inactive {
		return windowColdHold{}
	}
	if self.settings.UserTrafficCarried() {
		self.coldHoldWake.Store(false)
		return windowColdHold{}
	}
	// armed before the re-check: from here the host's signal wakes the pass
	self.coldHoldWake.Store(true)
	// traffic recorded before the wake was armed still ends the hold
	if self.settings.UserTrafficCarried() {
		self.coldHoldWake.Store(false)
		return windowColdHold{}
	}
	if lead {
		return self.silentExitHedgePlan(now, windowColdHold{held: true, target: 1}, lead)
	}
	if self.settings.ColdHoldHedgeTimeout <= 0 || self.coldHoldExitHeld() {
		return self.silentExitHedgePlan(now, windowColdHold{held: true, target: 0}, lead)
	}
	hedgeTime := self.coldHoldSince.Add(self.settings.ColdHoldHedgeTimeout)
	if !now.Before(hedgeTime) {
		return windowColdHold{held: true, target: 1}
	}
	return windowColdHold{held: true, target: 0, hedgeTime: hedgeTime}
}

// Whether the device holds an exit that takes new flows: the parent's read of
// every normal window, or this window's own before the parent publishes it.
// Must be called with no lock held.
func (self *multiClientWindow) coldHoldExitHeld() bool {
	if hooks := self.coldHoldHooks.Load(); hooks != nil {
		return hooks.exitHeld()
	}
	return 0 < self.hardMinimumClientCount(false)
}

// Whether the enumerator must list and mint nothing for the window now: the
// window's last pass held it cold and it holds what the hold lets it, which
// before the first pass is nothing. A pass the hold lets build asks the
// enumerator itself, and a strict window's enumerator hands that pass only the
// candidates it asks for, so a cold window mints none ahead of its next pass.
// Must be called with no lock held.
func (self *multiClientWindow) coldHoldListingHeld() bool {
	encodedTarget := self.coldHoldTarget.Load()
	if encodedTarget <= 0 {
		return false
	}
	// traffic since the pass: the pass it woke expands the window
	if self.settings.UserTrafficCarried != nil && self.settings.UserTrafficCarried() {
		return false
	}
	return int(encodedTarget-1) <= self.hardMinimumClientCount(false)
}

// The host's activity signal, or the device's first TCP SYN: a held window's
// resize pass wakes and reads both again. Lock-free while the window is not
// held.
func (self *multiClientWindow) wakeColdHold() {
	if self.coldHoldWake.CompareAndSwap(true, false) && self.resizeMonitor != nil {
		self.resizeMonitor.NotifyAll()
	}
}

// Whether any normal window of the device holds an exit that takes new
// flows, for the cold hold's hedge. The windows map is complete and immutable
// by the time a window calls this. Takes each window's lock in turn, never two
// at once.
func (self *RemoteUserNatMultiClient) coldHoldExitHeld() bool {
	for windowType, window := range self.windows {
		if windowType == WindowTypeLimited || window == nil {
			continue
		}
		if 0 < window.hardMinimumClientCount(false) {
			return true
		}
	}
	return false
}

// Whether the provider failed for any normal window of the device since it last
// answered that window: what the lead learned, the hedge knows. Must be called
// with no lock held.
func (self *RemoteUserNatMultiClient) coldHoldProviderFailed(clientId Id) bool {
	for windowType, window := range self.windows {
		if windowType == WindowTypeLimited || window == nil {
			continue
		}
		if window.failedProviders.failed(clientId) {
			return true
		}
	}
	return false
}

// The listing as a held window tries it while the device holds no exit: a
// provider that failed any window of the device comes after those that did not.
// The window's own failures are last already (failedProviderOrder), but the
// hedge starts with none, and would try the provider the lead just waited for
// again. One asked for by name keeps its place. The list given is not changed.
// Must be called with no lock held.
func (self *multiClientWindow) coldHoldFailedLast(destinations []enumeratedDestination) []enumeratedDestination {
	if self.coldHoldTarget.Load() <= 0 {
		return destinations
	}
	hooks := self.coldHoldHooks.Load()
	if hooks == nil || hooks.providerFailed == nil || hooks.exitHeld() {
		return destinations
	}
	ordered := make([]enumeratedDestination, 0, len(destinations))
	failed := []enumeratedDestination{}
	for _, enumerated := range destinations {
		if !enumerated.stickyRedial && !enumerated.recentExit && hooks.providerFailed(enumerated.destination.Tail()) {
			failed = append(failed, enumerated)
		} else {
			ordered = append(ordered, enumerated)
		}
	}
	return append(ordered, failed...)
}

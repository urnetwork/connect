// The user's opt-out of nearby locations, in a connection that is in use
// (ExitFilter.Strict).
//
// While the city or region the user chose has no provider for them, the
// platform answers from the region or the country above it, and each provider
// found there carries its level (location_match.go). With the opt-out every
// request asks for the chosen location only (FindProviders2Args.Strict), which
// keeps the answers to it, but not what the connection has already found:
//
//   - An exit in a window that was found outside the location. It ends at once
//     (SyncStrictLocation), as a provider the user removes does: the user's
//     traffic must not leave from elsewhere once they said so. Exits in the
//     location stay, with everything the user has open on them.
//   - A candidate listed before the opt-out and still on its way into a window.
//     It is neither built (acceptDiscoveryDemandArgs) nor installed
//     (admitCandidate). The install reads the filter under the window
//     stateLock, and the filter is set before the windows are read for the
//     exits that end, so either the cut finds the installed exit or the install
//     finds the opt-out.
//   - An answer to a request from before the opt-out, and an exit asked for
//     again by name: the generator leaves both out.
//   - An exit resumed after a restart of the process, which the opt-out can
//     fall in. Its identity is kept with its level
//     (WindowClientIdentity.LocationMatch), and is forgotten.
//
// Nothing is excluded: once the user allows nearby locations again, the same
// providers may be found again. The windows then ask again at once, as they do
// after the opt-out, whatever backoff their last empty passes left. A search in
// progress asks again too: it lists once and then waits for candidates, up to
// WindowExpandTimeout, and its answer is from before the change.
//
// Threading: the filter has its own small lock, taken under the window
// stateLock and never the reverse.
package connect

// An optional generator capability: whether the generator, as its filter
// stands now, keeps to the requested location and so refuses a provider found
// at this level. A window reads a generator without it as one that refuses
// none.
type multiClientGeneratorStrictLocation interface {
	refusesLocationMatch(locationMatch LocationMatch) bool
}

// Implements multiClientGeneratorStrictLocation. A level this build does not
// know is outside the location too.
func (self *ApiMultiClientGenerator) refusesLocationMatch(locationMatch LocationMatch) bool {
	return locationMatch != LocationMatchExact && self.exitFilter.get().Strict
}

// Makes the connection follow a change of the generator's strict location
// (ApiMultiClientGenerator.SetExitFilter), which the caller has made: the exits
// outside the location end while it is strict, and the windows ask again at
// once either way. Exits in the location are not touched.
func (self *RemoteUserNatMultiClient) SyncStrictLocation() {
	self.logAction("sync_strict_location")
	for _, window := range self.windows {
		window.syncStrictLocation()
	}
}

// Ends the window's exits outside the location the generator keeps to, and
// wakes the window's search. Called with no lock held.
func (self *multiClientWindow) syncStrictLocation() {
	for _, client := range self.unorderedClients() {
		if !self.strictLocationRefuses(client.args) {
			continue
		}
		// its identity leaves the restore snapshot now, not at its
		// asynchronous retirement, so a restart that outruns the retirement
		// does not dial it again
		self.forgetRemovedIdentityRestore(client)
		client.Cancel()
	}
	self.askAgain()
}

// Asks the platform again at once after a change of what the window asks for:
// whatever backoff its last empty passes left, and in a search in progress too.
func (self *multiClientWindow) askAgain() {
	self.clearDiscoveryExpandRetry()
	self.listAgainInSearch()
	self.resizeMonitor.NotifyAll()
}

// Makes a search in progress list again. A window that is not searching lists
// with its next pass, so a change that leaves it full mints no identity.
func (self *multiClientWindow) listAgainInSearch() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.discoveryDemand.owner != nil {
		self.generatorMonitor.NotifyAll()
	}
}

// Whether the generator refuses the provider of args for where it was found.
func (self *multiClientWindow) strictLocationRefuses(args *multiClientChannelArgs) bool {
	if args == nil {
		return false
	}
	generator, ok := self.generator.(multiClientGeneratorStrictLocation)
	return ok && generator.refusesLocationMatch(args.LocationMatch)
}

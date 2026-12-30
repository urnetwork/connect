// Retiring a provider: RemoveProvider for a caller that nobody asked, which
// must not cut what the person has open.
//
// RemoveProvider ends every connection on the provider's exit at once.
// RetireProvider leaves them: the provider is kept out as a removed one is,
// new connections take the other exits, and the exit leaves by the rule an
// exit past its lifetime leaves by (retiringMayLeave): nothing carried over the
// stats window and no connection left, or past the collapse deadline. The
// first packet of a connection being opened is carried too, so it keeps the
// exit.
//
// The window counts a retiring exit as gone from its size, as every warned
// one, so its replacement is built at once where there is room. A strict
// window at its hard max has none: there the exit hands its slot to the
// replacement once it may leave (ip_remote_multi_client_strict_handover.go),
// so the window neither exceeds its hard max nor falls below its count.
//
// While no other exit is alive a retiring one still serves, as every warned
// one does (lastResortClients).
package connect

import (
	"slices"
	"time"
)

// RetireProvider takes the provider with this egress (destination tail) client
// id out of the connection without ending what runs over it: it is excluded
// from near-term discovery as RemoveProvider excludes it, no new connection
// uses it, and it leaves once its connections ended. Returns whether an exit
// of the provider retires. A retired provider can still be removed at once
// with RemoveProvider. A connection to fixed destinations retires nothing, as
// nothing would replace the exit.
func (self *RemoteUserNatMultiClient) RetireProvider(egressClientId Id) bool {
	if _, fixed := self.generator.FixedDestinationSize(); fixed {
		return false
	}
	self.excludeProvider(egressClientId)
	retired := false
	for _, window := range self.windows {
		if window.retireProvider(egressClientId) {
			retired = true
		}
	}
	return retired
}

// Retires each of the window's clients that routes to this egress client id,
// and wakes the resize loop, which replaces it.
func (self *multiClientWindow) retireProvider(egressClientId Id) bool {
	self.forgetProvider(egressClientId)
	retired := false
	for _, client := range self.unorderedClients() {
		if client.Destination().Tail() != egressClientId || client.IsDone() {
			continue
		}
		if client.retire(time.Now()) {
			self.forgetRemovedIdentityRestore(client)
			loggerOrDefault(self.log).Infof("%s\n", relEvent(
				"retire",
				"exit", client.ClientId(),
				"action", "start",
				"flows", self.flowCount(client),
			))
		}
		retired = true
	}
	if retired {
		self.resizeMonitor.NotifyAll()
	}
	return retired
}

// Notes how long a retiring client that left the window stayed: how long the
// connections it kept went on.
func (self *multiClientWindow) noteRetired(client *multiClientChannel) {
	retireTime := client.retiringSince()
	if retireTime.IsZero() {
		return
	}
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"retire",
		"exit", client.ClientId(),
		"action", "end",
		"age", time.Since(retireTime),
	))
}

// The warned clients that retire and may leave now, given that the window has
// its target without them. In a strict window short of it the handover takes
// them, one for each replacement, unless it is off. Must be called with no
// window or channel lock held (see flowCount).
func (self *multiClientWindow) retiredClients(
	warnedClients []*multiClientChannel,
	weights map[*multiClientChannel]float32,
	durations map[*multiClientChannel]time.Duration,
	targetMet bool,
) []*multiClientChannel {
	if !targetMet && !(self.settings.StrictWindowSizeHardMax && !self.strictWindowHandoverEnabled()) {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(warnedClients), func(client *multiClientChannel) bool {
		return client.retiringSince().IsZero() || !self.retiringMayLeave(client, weights[client], durations[client])
	})
}

// The capacity collapse's test of one client, for a retiring one: past the
// stats grace, a zero weight over the stats window, and flowless or past the
// collapse deadline. Must be called with no window or channel lock held (see
// flowCount).
func (self *multiClientWindow) retiringMayLeave(client *multiClientChannel, weight float32, clientDuration time.Duration) bool {
	return self.settings.StatsWindowGraceperiod <= clientDuration && weight <= 0 &&
		self.collapseRemovalAllowed(client, clientDuration)
}

// How long the client has been in use, as the removal rules read it. The stats
// count from the first traffic they closed a bucket of. A client that carried
// less, such as one opened connection that stayed silent, has no such time and
// would never be old enough to leave: it is as old as it is.
func (self *multiClientChannel) retiringDuration(clientDuration time.Duration) time.Duration {
	if 0 < clientDuration || self.createTime.IsZero() {
		return clientDuration
	}
	return time.Since(self.createTime)
}

// Takes the client out of new-flow selection until it leaves the window.
// Returns whether this call did.
func (self *multiClientChannel) retire(now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.retireTime.IsZero() {
		return false
	}
	self.retireTime = now
	return true
}

// Whether new flows avoid the client for a warning of the resize pass, or
// because it was retired: the next pass warns a retired one, and until then it
// takes no flow either. Must be called with stateLock.
func (self *multiClientChannel) warnedWithLock() bool {
	return self.warning || !self.retireTime.IsZero()
}

// When the client was retired, zero when it is not.
func (self *multiClientChannel) retiringSince() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.retireTime
}

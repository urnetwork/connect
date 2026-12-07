package connect

// A destination pinned to one exit (the sdk's speed check): every flow to the
// destination address leaves through the window exit of one provider and no
// other, so a download from that address measures that exit. The speed check
// gives each exit its own address in the synthetic speed range
// (198.18.0.0/15), which every provider's NAT answers itself
// (ip_synthetic_speed.go), and dials it through the device.
//
// A pinned flow joins no affinity group and adopts no donor's exit: its race
// field is the pinned provider's exit alone, and nothing while that provider
// has no live exit in the windows, so its packets wait out the send timeout
// and drop rather than leave through another exit. A pinned tcp flow whose
// exit ends is torn down with it, as every tcp flow is; only established quic
// is ever rebound. A pin applies to flows that start after it; a flow already
// placed keeps its exit when the pin goes.

import (
	"net/netip"
)

// Pins new flows to destination onto the exit of the provider
// providerClientId (its destination's egress client id), replacing any pin of
// the destination. Returns the unpin, which removes this pin only and may be
// called more than once.
func (self *RemoteUserNatMultiClient) PinDestinationExit(destination netip.Addr, providerClientId Id) (unpin func()) {
	destination = destination.Unmap()
	pin := &destinationExitPin{providerClientId: providerClientId}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.destinationExitPins == nil {
			self.destinationExitPins = map[netip.Addr]*destinationExitPin{}
		}
		self.destinationExitPins[destination] = pin
	}()
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.destinationExitPins[destination] == pin {
			delete(self.destinationExitPins, destination)
		}
	}
}

// One pin. A pointer, so an unpin removes its own pin and never a later one.
type destinationExitPin struct {
	providerClientId Id
}

// The provider the flow's destination is pinned to. Must be called with the
// parent stateLock.
func (self *RemoteUserNatMultiClient) destinationExitPinWithLock(ipPath *IpPath) (Id, bool) {
	if len(self.destinationExitPins) == 0 || ipPath == nil || ipPath.DestinationIp == nil {
		return Id{}, false
	}
	destination, ok := netip.AddrFromSlice(ipPath.DestinationIp)
	if !ok {
		return Id{}, false
	}
	pin, ok := self.destinationExitPins[destination.Unmap()]
	if !ok {
		return Id{}, false
	}
	return pin.providerClientId, true
}

// The race field of a pinned flow: the pinned provider's live exit that can
// carry it, from any window, else nothing. Must be called with no lock held:
// it reads each window under its own lock.
func (self *RemoteUserNatMultiClient) pinnedExitField(providerClientId Id, need flowNeed) []*multiClientChannel {
	for _, window := range self.windows {
		if window == nil {
			continue
		}
		for _, client := range window.unorderedClients() {
			if client.IsDone() || client.providerClientId() != providerClientId {
				continue
			}
			if !client.supportsFlow(need.ipVersion, need.ipProtocol) {
				continue
			}
			return []*multiClientChannel{client}
		}
	}
	return nil
}

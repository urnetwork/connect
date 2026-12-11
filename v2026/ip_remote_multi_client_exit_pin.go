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
//
// A pinned flow is a measurement, judged like a provider probe
// (ip_remote_multi_client_probe.go): its sends book no evidence against the
// exit (parsedPacketGroup.measurement), so an unanswered or refused
// measurement cannot walk an idle exit into the no-receive-syn verdict, and
// its failed connects feed nothing (measurementDialFailure). What the exit
// answers it, and the peer's acknowledgements of its sends, count as
// delivery, as any answer does.

import (
	"net/netip"

	"github.com/urnetwork/connect/v2026/protocol"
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

// measurementDialFailure takes a failed connect of a flow pinned to one exit,
// a measurement (the sdk's speed check), off the dial-failure path: like a
// provider probe's (probeDialFailure), it is no strike, no service failure, no
// re-race, no metric and no uplink stamp. A provider too old to serve the
// synthetic speed range refuses the flow, and that refusal says nothing of
// how the exit carries the user's traffic. The app that dialed the
// measurement still hears a provider's refusal at once, as the destination
// unreachable the provider sent, over the flow's SYN sequence; the silent
// form (signaled false) delivers nothing. Reports whether the flow is a
// measurement, which consumes the failure either way.
//
// Called only for a dial failure, never per packet. Must be called with no
// lock held.
func (self *RemoteUserNatMultiClient) measurementDialFailure(
	sourceClient *multiClientChannel,
	egressIpPath *IpPath,
	signaled bool,
) bool {
	if egressIpPath == nil {
		return false
	}
	var update *multiClientChannelUpdate
	var synSequence uint32
	synSeen := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		switch egressIpPath.Version {
		case 4:
			update = self.ip4PathUpdates[egressIpPath.ToIp4Path()]
		case 6:
			update = self.ip6PathUpdates[egressIpPath.ToIp6Path()]
		}
		if update == nil || !update.exitPinned {
			update = nil
			return
		}
		if signaled {
			// the per-flow leaf lock under the parent lock, as clientDialFailure
			// takes it
			synSequence, synSeen = update.synSequence()
		}
	}()
	if update == nil {
		return false
	}
	// only the pinned exit's refusal of a connect still waiting for its
	// first answer reaches the app; any other is stale and only consumed
	if !signaled || update.receivedInbound.Load() || update.IsDone() ||
		sourceClient == nil || sourceClient.providerClientId() != update.exitPinProviderClientId {
		return true
	}
	forwardPath := *egressIpPath
	if synSeen {
		forwardPath.SequenceNumber = synSequence
	}
	if packet, ok := ipOosUnreachable(&forwardPath); ok {
		self.deliverAffinityReceivePacket(&receivePacket{
			Source: TransferPath{}, ProvideMode: protocol.ProvideMode_Network,
			IpPath: egressIpPath, Packet: packet, generation: update,
		})
	}
	return true
}

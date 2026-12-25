// The tunnel's DNS connections are offered the exits that nobody has checked
// yet as well.
//
// An exit is proven by a passed check or by traffic of its own. Until then it
// ranks one step lower (effectiveTier), and only the best rank is offered, so in
// the first seconds after connecting every new connection goes to the exit that
// answered first: the DNS connections, the sites their answers place
// (bindDnsResultToExit), and any download that fills it. The first check comes
// seconds after an exit joins.
//
// The unchecked exits come in addition: the proven ones stay on offer as
// without them. One that never answers wins no race and delays none. Only a DNS
// connection of the tunnel is offered them. A site is placed by its DNS answer,
// all its connections alike, so it stays on one exit; connections without an
// answer keep the offer they had, for which the added exits are not proven by
// what they deliver before their first check.
package connect

import "slices"

// Whether nobody has checked the provider yet, and it has delivered nothing that
// proves it. One that was checked without success is not unchecked, nor one whose
// proof is too old.
func (self *RemoteUserNatMultiClient) providerUnchecked(destination MultiHopId) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry, ok := self.qualification[destination]
	return !ok || entry.lastProbeAt.IsZero()
}

// withUncheckedExits adds to the offer of a DNS connection of the tunnel the
// unchecked exits of its windows that only the rank of an unproven exit keeps
// out. offer has passed every filter, and is only added to. The added ones come
// after it, so a race that is bounded to its first exits tries the proven ones
// first, and they are only as many as leave a race that ends with its first
// answer. What they deliver proves none of them until their first check.
func (self *RemoteUserNatMultiClient) withUncheckedExits(
	update *multiClientChannelUpdate,
	offer []*multiClientChannel,
	ipPath *IpPath,
	window *multiClientWindow,
) []*multiClientChannel {
	if !update.dnsConnection || !dialProbePacket(ipPath) || update.receivedInbound.Load() {
		return offer
	}
	reliabilitySettings := self.reliabilitySettings()
	if !reliabilitySettings.ProviderProbe || !reliabilitySettings.EffectiveTierSelection {
		// no exit ranks lower for being unproven
		return offer
	}
	if config := self.config.Load(); config != nil {
		if _, windowSize, ok := config.performanceProfile.FixedWindow(); ok && 0 < windowSize.FixedWindowSize {
			// the user fixed how many exits there are
			return offer
		}
	}
	for _, client := range offer {
		client.releaseTrafficProof()
	}
	windows := []*multiClientWindow{window}
	if limitedWindow := self.windows[WindowTypeLimited]; limitedWindow != nil && limitedWindow != window {
		windows = append(windows, limitedWindow)
	}
	wider := slices.Clip(offer)
	for _, window := range windows {
		bestTier, found := 0, false
		for _, client := range offer {
			if client.windowType() != window.windowType {
				continue
			}
			if tier := client.effectiveTier(); !found || tier < bestTier {
				bestTier, found = tier, true
			}
		}
		if !found {
			continue
		}
		for _, client := range self.underFlowCap(window.orderedClients(true, flowNeedOf(ipPath))) {
			if 1 < int(float32(len(wider)+1)*self.settings.MultiRaceClientEarlyCompleteFraction) {
				break
			}
			if !slices.Contains(offer, client) && client.carriesAllOf(offer) &&
				self.addsUncheckedExit(update, client, offer, bestTier, ipPath) {
				client.holdTrafficProof()
				wider = append(wider, client)
			}
		}
	}
	return wider
}

// addsUncheckedExit reports whether the exit is unchecked, and nothing else
// speaks against it: it ranks with bestTier otherwise, its rules are not older
// ones that are avoided now, it carries no warning, neither a failure of the
// destination's service nor the site's reputation list names it, and offer has no
// fast exit of the user's own network that is preferred to it.
func (self *RemoteUserNatMultiClient) addsUncheckedExit(
	update *multiClientChannelUpdate,
	client *multiClientChannel,
	offer []*multiClientChannel,
	bestTier int,
	ipPath *IpPath,
) bool {
	if client.providerQualifiedFunc == nil || !self.providerUnchecked(client.probeDestination()) {
		return false
	}
	candidate := []*multiClientChannel{client}
	return client.effectiveTier()-1 <= bestTier &&
		client.policyPreference().demerit(client.providerPolicyGeneration()) == 0 &&
		!clientFailsUpdateReputation(client, update) &&
		!self.destinationServiceFailurePresent(candidate, ipPath) &&
		0 < len(healthyCrossWindowCandidates(candidate)) &&
		(client.windowType() != WindowTypeQuality ||
			slices.Contains(self.preferFastSameNetworkCandidates(append(slices.Clone(offer), client), ipPath, ""), client))
}

// carriesAllOf reports whether the exit carries every kind of flow that one of
// clients does. A site whose DNS answer came through an exit that carries less
// would leave it for its other flows.
func (self *multiClientChannel) carriesAllOf(clients []*multiClientChannel) bool {
	for _, ipVersion := range []int{4, 6} {
		for _, ipProtocol := range []IpProtocol{IpProtocolTcp, IpProtocolUdp} {
			if self.supportsFlow(ipVersion, ipProtocol) {
				continue
			}
			for _, client := range clients {
				if client.supportsFlow(ipVersion, ipProtocol) {
					return false
				}
			}
		}
	}
	return true
}

// holdTrafficProof keeps what the exit delivers from proving it, until its first
// check ends or a connection is offered it in its own right
// (releaseTrafficProof). Otherwise the exit that only a DNS connection was
// offered would be offered to every connection from its first answer on, and
// connections of one site that no DNS answer has placed would race it.
func (self *multiClientChannel) holdTrafficProof() {
	self.trafficProofHeld.Store(true)
}

func (self *multiClientChannel) releaseTrafficProof() {
	if self.trafficProofHeld.Load() {
		self.trafficProofHeld.Store(false)
	}
}

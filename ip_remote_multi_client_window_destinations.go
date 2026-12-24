package connect

// The exits a window holds or is evaluating, named in each of its discovery
// requests (FindProviders2Args.WindowDestinations).
//
// A window spreads a device's flows across its exits so that no one party sees
// them all. The platform answers at most one exit of a payout group, a party
// that pays out to one wallet, across the exits a request names as its
// window's and the answer (server provider_payout_diversity.go), so colluding
// exits need as many parties as the window has slots. Only the platform can
// tell exits apart by payer: an answer names each exit by client id and
// location, never by network or wallet, so a window cannot enforce the rule
// itself and instead tells the platform which exits to count.
//
// The window list is sent on its own because a round's exclusions are not
// the window: they also carry the providers cooling off (up to
// MultiClientSettings.EvaluationFailureCooloffMaxCount of them, in no order),
// a service refresh's refusals, the remembered exits and a sticky window's
// tried ones, and an exit counted that the window does not hold withholds its
// party's other exits. The window list
// holds every client of the window in id order, a warned one included, since
// a warned exit still carries the flows it has, and then, in id order, every
// candidate the window has handed to its expansion and not yet admitted or
// dropped (windowCandidateName): an expansion asks for its next candidate
// while the earlier ones are still being evaluated, and any of them may yet be
// admitted. One discovery round makes up to three requests, the udp fill, the
// main fill and the ipv6 fill, and the platform limits each on its own, so
// every later request of a round names the exits the earlier ones listed as
// the window's, and excludes them, and the rule holds across the round. The
// remembered exits a round asks for by client id count as the window's too:
// they come back in the same round. Each of their lookups names the window
// list, so a remembered exit whose party the window took again while it was
// out is not dialed back beside it. A sticky window's lookups name none: its
// one exit is the one being replaced.
//
// Only the api generator itself is asked this way (windowDiscoveryGenerator).
// Any other generator is asked as before, and the platform then limits each
// answer on its own, as for an older client.
//
// A named candidate is not excluded, so an answer may still list it, and a
// generator asked as before is not told of it. While a pass evaluates a
// candidate, the next answer may therefore list its provider again beside
// another. The window then takes the other (withoutWindowRepeats).

import (
	"context"
	"slices"
)

// Discovery whose request also names the asking window's window list (see
// the file comment). The api generator has it, and a window asks through it
// only where windowDiscoveryGenerator gives it.
type multiClientGeneratorWindowDiscovery interface {
	// One discovery request in the generator's own lifetime, as
	// NextDestinationsWithCapabilities asks it, or NextDestinationsWithIpFamily
	// for a nil providerSelect, that also names windowDestinations.
	nextDestinationsForWindow(
		count int,
		excludeDestinations []MultiHopId,
		windowDestinations []MultiHopId,
		rankMode string,
		ipFamily IpFamilyFilter,
		providerSelect *FindProvidersSelect,
	) (destinations map[MultiHopId]DestinationStats, selectorMode bool, err error)
	// The same request, bounded by ctx.
	nextDestinationsForWindowContext(
		ctx context.Context,
		count int,
		excludeDestinations []MultiHopId,
		windowDestinations []MultiHopId,
		rankMode string,
		ipFamily IpFamilyFilter,
		providerSelect *FindProvidersSelect,
	) (destinations map[MultiHopId]DestinationStats, selectorMode bool, err error)
	// One by-id request, as NextDestinationsForClientIdWithCapabilities asks
	// it, or NextDestinationsForClientId for a nil providerSelect, that also
	// names windowDestinations.
	nextDestinationsForClientIdForWindow(
		clientId Id,
		excludeDestinations []MultiHopId,
		windowDestinations []MultiHopId,
		rankMode string,
		providerSelect *FindProvidersSelect,
	) (destinations map[MultiHopId]DestinationStats, selectorMode bool, err error)
}

// The window discovery of generator, which only the api generator itself
// gives. A type that embeds the api generator inherits these methods, which
// no type outside this package can override, while it may answer the public
// discovery methods its own way: a fixture with a fixed path, a wrapper that
// filters. A window must not route around those, so it asks such a generator
// through its public methods, which name no window.
func windowDiscoveryGenerator(generator MultiClientGenerator) (multiClientGeneratorWindowDiscovery, bool) {
	apiGenerator, ok := generator.(*ApiMultiClientGenerator)
	if !ok || apiGenerator == nil {
		return nil, false
	}
	return apiGenerator, true
}

// Orders destinations by their ids, hop by hop.
func compareMultiHopIds(a MultiHopId, b MultiHopId) int {
	return slices.CompareFunc(a.Ids(), b.Ids(), func(x Id, y Id) int {
		return x.Cmp(y)
	})
}

// The window list: the destinations of the exits the window holds, once each
// and in id order, then the same way those of the candidates it is evaluating
// that it does not hold (windowCandidateName). The platform counts at most the
// first 64 (server PayoutGroupWindowMaxCount), so the held exits come first.
// While the window builds the exit of a silent exit hedge, its siblings' exits
// follow (hedgeSiblingDestinations). Must be called with no lock held.
func (self *multiClientWindow) windowListDestinations() []MultiHopId {
	var held []MultiHopId
	var candidates []MultiHopId
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		held = make([]MultiHopId, 0, len(self.clients))
		for _, client := range self.clients {
			held = append(held, client.Destination())
		}
		candidates = make([]MultiHopId, 0, len(self.candidateDestinations))
		for destination := range self.candidateDestinations {
			candidates = append(candidates, destination)
		}
	}()
	slices.SortFunc(held, compareMultiHopIds)
	held = slices.Compact(held)
	candidates = slices.DeleteFunc(candidates, func(destination MultiHopId) bool {
		_, found := slices.BinarySearchFunc(held, destination, compareMultiHopIds)
		return found
	})
	slices.SortFunc(candidates, compareMultiHopIds)
	destinations := append(held, candidates...)
	for _, destination := range self.hedgeSiblingDestinations() {
		if !slices.Contains(destinations, destination) {
			destinations = append(destinations, destination)
		}
	}
	return destinations
}

// A window's naming of one candidate in its window list, from the candidate's
// hand-out to the expansion (offerPassCandidate) until it is admitted, when
// its exit is named as one the window holds, or dropped. The name rides the
// candidate's args (multiClientChannelArgs.candidateName): the expansion that
// drops a candidate unbuilt ends it, as does the candidate's channel when it
// ends and the admission that installs it, and the pass ends any left when it
// ends, since by then it has admitted or dropped every candidate it took.
type windowCandidateName struct {
	window      *multiClientWindow
	destination MultiHopId
	// guarded by the window's stateLock
	released bool
}

// Names destination as a candidate's (windowCandidateName). Must be called
// with no lock held.
func (self *multiClientWindow) nameCandidate(destination MultiHopId) *windowCandidateName {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.candidateDestinations == nil {
		self.candidateDestinations = map[MultiHopId]int{}
	}
	self.candidateDestinations[destination] += 1
	return &windowCandidateName{
		window:      self,
		destination: destination,
	}
}

// Ends the naming: the candidate was admitted or dropped. A nil name, or one
// ended before, does nothing. Must be called with no window lock held.
func (self *windowCandidateName) release() {
	if self == nil {
		return
	}
	self.window.stateLock.Lock()
	defer self.window.stateLock.Unlock()
	self.releaseWithLock()
}

// release, with the naming window's stateLock held.
func (self *windowCandidateName) releaseWithLock() {
	if self == nil || self.released {
		return
	}
	self.released = true
	if count := self.window.candidateDestinations[self.destination]; 1 < count {
		self.window.candidateDestinations[self.destination] = count - 1
	} else {
		delete(self.window.candidateDestinations, self.destination)
	}
}

// The exclusions and the window destinations of one request of a discovery
// round: the round's, each followed by the exits the round has listed so far
// that it does not already name, so the platform neither answers them again
// nor answers another exit of their parties.
func discoveryRoundRequest(
	excludeDestinations []MultiHopId,
	windowDestinations []MultiHopId,
	listed []enumeratedDestination,
) (requestExcludeDestinations []MultiHopId, requestWindowDestinations []MultiHopId) {
	requestExcludeDestinations = slices.Clone(excludeDestinations)
	requestWindowDestinations = slices.Clone(windowDestinations)
	excluded := map[MultiHopId]bool{}
	for _, destination := range excludeDestinations {
		excluded[destination] = true
	}
	held := map[MultiHopId]bool{}
	for _, destination := range windowDestinations {
		held[destination] = true
	}
	for _, enumerated := range listed {
		if !excluded[enumerated.destination] {
			excluded[enumerated.destination] = true
			requestExcludeDestinations = append(requestExcludeDestinations, enumerated.destination)
		}
		if !held[enumerated.destination] {
			held[enumerated.destination] = true
			requestWindowDestinations = append(requestWindowDestinations, enumerated.destination)
		}
	}
	return
}

// An answer without its repeats, the providers whose exit the window holds, as
// a round's exclusions name them (discoveryRoundExclusions), or whose candidate
// it has handed out and not yet admitted or dropped (windowCandidateName). An
// answer of repeats alone is all the window is offered and stays as it is: a
// window with one provider fills with that provider's exits. Read once the
// answer is in, since a candidate may be admitted while the request is out. It
// does not reach a candidate listed earlier that still waits for a pass. Must
// be called with no lock held.
func (self *multiClientWindow) withoutWindowRepeats(destinations []enumeratedDestination) []enumeratedDestination {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := map[MultiHopId]bool{}
	for _, client := range self.clients {
		if !client.isWarning() || client.serviceRefreshReservation.Load() != nil {
			held[client.Destination()] = true
		}
	}
	others := []enumeratedDestination{}
	for _, enumerated := range destinations {
		if !held[enumerated.destination] && self.candidateDestinations[enumerated.destination] == 0 {
			others = append(others, enumerated)
		}
	}
	if len(others) == 0 {
		return destinations
	}
	return others
}

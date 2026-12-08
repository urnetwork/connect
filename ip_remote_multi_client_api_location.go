package connect

// The locations of a generator's destinations, so a provider shows where it is
// whether discovery found it or not:
//
//   - Discovery answers each provider's location (DestinationStats.Location).
//     The generator keeps it by destination, and the window identity it
//     records for the destination carries it (WindowClientIdentity.Location),
//     so the identity store persists it.
//   - A restored identity's destination bypasses discovery: its stats carry
//     the location saved with the identity, so a provider resumed after a
//     restart shows where it is at once (owner, 2026-12-07: two providers read
//     "Location unknown" after a restart).
//   - With post-quantum encryption the platform confirms the restored and
//     fixed destinations (FindProviders2Args.RequireModernProvider), and its
//     answer carries each provider's location: that location, fresher than a
//     saved one, is the destination's. A fixed destination without one stays
//     unknown, as before.
//
// Each names only the places the platform knows: not a region or city that
// repeats the country (provider_location_places.go).

import (
	"sync"
)

// The discovered locations by destination, bounded: the oldest go first. Safe
// for concurrent use.
type destinationLocations struct {
	stateLock sync.Mutex
	// the most kept; non-positive keeps none
	maxCount  int
	locations map[MultiHopId]*ProviderLocation
	// the destinations by when their location was first kept
	order []MultiHopId
}

func newDestinationLocations(maxCount int) *destinationLocations {
	return &destinationLocations{
		maxCount:  maxCount,
		locations: map[MultiHopId]*ProviderLocation{},
	}
}

// Keeps the location of each destination that has one.
func (self *destinationLocations) putAll(destinations map[MultiHopId]DestinationStats) {
	if self == nil || self.maxCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for destination, stats := range destinations {
		if stats.Location == nil {
			continue
		}
		if _, ok := self.locations[destination]; !ok {
			self.order = append(self.order, destination)
		}
		self.locations[destination] = stats.Location
	}
	for self.maxCount < len(self.order) {
		delete(self.locations, self.order[0])
		self.order = self.order[1:]
	}
}

// The location kept for the destination, nil for none.
func (self *destinationLocations) get(destination MultiHopId) *ProviderLocation {
	if self == nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.locations[destination]
}

// The location of an undiscovered destination (a fixed one, or a restored
// identity's): its egress provider's in the confirmation's answer, else the
// one saved with a restored identity, else nil.
func (self *ApiMultiClientGenerator) undiscoveredLocation(destination MultiHopId, confirmedLocations map[Id]*ProviderLocation) *ProviderLocation {
	if location := confirmedLocations[destination.Tail()]; location != nil {
		return location
	}
	return self.identityState.RestoredLocation(destination)
}

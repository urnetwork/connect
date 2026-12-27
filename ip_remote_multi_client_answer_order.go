// The order a window tries the providers of one find-providers2 answer in.
//
// The platform fills an answer band by band, and a provider's tier says which
// band it came from: first the providers that pass the request's own rank
// mode, then the ones borrowed from the other mode, then the ones that are only
// online, and for a best-available request the caller's own country before all
// of that again from the fill's (GEOMAP.md §10.3, server FP2-PROTOCOL.md
// §6). An answer often lists more than a window tries: at most
// multiClientExpandStepMax at a time, of which it keeps the first that answer.
// So a window tries the bands in turn, the lowest first.
//
// A generator answers with a map. Its order says nothing, and is no even draw
// either: it starts at a random entry and mostly goes on as the entries were
// put in, so the first band of a small answer, which the platform lists first,
// stays together, its silent providers one behind the other. So a window
// shuffles the answer before it orders it.
//
// Inside a band the order stays the shuffle's. The tier orders a band's
// providers too, but a place with few providers answers every device alike, and
// all of them would then try the same first ones. Among the exits it holds a
// window prefers the lower tier by itself (minTierClients).
//
// The first exit is what the user waits for. A provider that does not answer
// holds its place in a pass for the whole evaluation, and a window that wants
// one exit may try one provider at a time, and go on with the same answer when
// it does not answer. Were the first tries always of a small first band, a band
// that does not answer would be met at every start. So a window that holds no
// exit draws the first firstExitTryCount it tries from the whole answer, and
// tries the bands in turn from there on. A discovery demand
// (ip_remote_multi_client_discovery_demand.go), which takes one provider for a
// flow that waits, draws from the whole answer too.
//
// A fixed or restored destination was ranked by no answer
// (DestinationStats.undiscovered). It keeps the random place it has among the
// others, neither ahead of the fresh providers nor behind them.
//
// Only the order changes: a window asks for, dials and waits for as much as
// before, on any link.
package connect

import (
	"cmp"
	mathrand "math/rand/v2"
	"slices"
)

// The tiers of one band of an answer: the platform adds this much to a tier for
// each band a provider's own comes after (server BackfillTierOffset). Its own
// tiers end far below, so one the platform raises still tells the bands apart.
const answerTierBandSize = 11

func answerTierBand(tier int) int {
	return max(0, tier) / answerTierBandSize
}

// How many providers a window that holds no exit tries in the order listed
// before it goes by band. With two, a window that tries one at a time meets two
// silent ones in a row no more often than in an answer with no order, and so
// does one that tries two at once, while one that tries four at once still has
// two of them by band.
const firstExitTryCount = 2

// How a window orders one answer.
type answerOrder struct {
	// the window holds no exit: the first firstExitTryCount providers listed
	// keep their places
	firstExit bool
	// the providers that carry ipv6 come before all others, each part in the
	// order of its bands
	ipv6First bool
}

// The order of the window's next answer. Must be called with no window or
// channel lock held.
func (self *multiClientWindow) answerOrder(ipv6First bool) answerOrder {
	return answerOrder{
		firstExit: !self.hasAddedExit(),
		ipv6First: ipv6First,
	}
}

// The destinations of one answer in the order a window tries them, from an even
// draw of all of them.
func (self answerOrder) destinations(destinations map[MultiHopId]DestinationStats) []enumeratedDestination {
	listed := make([]enumeratedDestination, 0, len(destinations))
	for destination, stats := range destinations {
		listed = append(listed, enumeratedDestination{
			destination: destination,
			stats:       stats,
		})
	}
	mathrand.Shuffle(len(listed), func(i int, j int) {
		listed[i], listed[j] = listed[j], listed[i]
	})
	return self.order(listed)
}

// The listed destinations band by band, those of one band as listed. An
// undiscovered one keeps its place, and so do the first tries of a window that
// holds no exit: the others trade places among themselves. The list given is
// not changed.
func (self answerOrder) order(listed []enumeratedDestination) []enumeratedDestination {
	ordered := slices.Clone(listed)
	if self.ipv6First {
		slices.SortStableFunc(ordered, self.compareIpv6)
	}
	keepsPlace := func(i int) bool {
		return ordered[i].stats.undiscovered || self.firstExit && i < firstExitTryCount
	}
	ranked := []enumeratedDestination{}
	for i, enumerated := range ordered {
		if !keepsPlace(i) {
			ranked = append(ranked, enumerated)
		}
	}
	// the providers that carry ipv6 trade places only with one another
	slices.SortStableFunc(ranked, func(a enumeratedDestination, b enumeratedDestination) int {
		return cmp.Or(self.compareIpv6(a, b), cmp.Compare(answerTierBand(a.stats.Tier), answerTierBand(b.stats.Tier)))
	})
	next := 0
	for i := range ordered {
		if !keepsPlace(i) {
			ordered[i] = ranked[next]
			next += 1
		}
	}
	return ordered
}

func (self answerOrder) compareIpv6(a enumeratedDestination, b enumeratedDestination) int {
	if !self.ipv6First || a.stats.IpFamily.SupportsIpv6() == b.stats.IpFamily.SupportsIpv6() {
		return 0
	}
	if a.stats.IpFamily.SupportsIpv6() {
		return -1
	}
	return 1
}

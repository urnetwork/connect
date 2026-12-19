package connect

import (
	"math"
	"net/netip"
	"slices"
	"time"
)

// The path weight of an extender (EXTENDER.md E8, owner 2026-11-29): how close
// the extender lies to the path this client's traffic already takes to the
// operator's platform,
//
//	weight = d(client, platform) / (d(client, extender) + d(extender, platform))
//
// with d the great-circle distance. It is 1 for an extender on the path -- one
// beside the client, one at the platform, one between them -- and falls toward
// 0 the further the extender takes the path out of its way; by the triangle
// inequality it is never above 1. It is used twice. The client strategy
// multiplies each extender dialer's weight by it in the weighted selection
// that orders its dialers (ClientStrategy.dialerWeightsSnapshot). And the
// directory's draw of candidates orders each class by it, the greater first,
// in place of the hinted continent (candidatesWithLock; owner 2026-11-29,
// "Within each class"): the gated preference's classes and verified before
// unverified still lead, and measured latency still orders the extenders the
// path weight places alike, which are those of one country.
//
// Where the three points come from:
//   - The platform: the operator's hint (GetExtenderHint), which says where
//     the platform answering it is. The directory stores it.
//   - This client: the operator's hint as well, which places the client's own
//     address -- read directly, never through an extender -- with the
//     precedence the spoof country follows (SpoofCountryCode): the hint while
//     it is current, else the network country the host reports, else the
//     hint's last answer within CountryHintMaxAge. The hint's coordinates pair
//     with its country and live in memory only, as the store keeps the country
//     and nothing finer; a host's country that is the hint's takes them while
//     they last. Where there are none -- a restart, an operator that predates
//     them, a host's country of its own -- the country stands in at its point
//     (extenderCountryPoints).
//   - An extender: its signed record's country, at that country's point, since
//     the record places it no finer. An extender in this client's own country
//     is placed with the client: the client's own path leaves that country
//     first, so at the resolution of a country it is on the path.
//
// The fallbacks:
//   - No point for this client or for the platform: every weight is 1, so the
//     selection is what it was, and the draw orders by the hinted continent as
//     it did.
//   - No point for an extender -- an unverified address, a record without a
//     country, a country with no point: the mean of the known weights among
//     those weighed together, so it is neither preferred nor passed over
//     against them. The mean is the neutral value because it leaves the pool's
//     expected weight as it was; 1 would prefer the unknown extender over every
//     known one off the path, and 0 would bury it behind them all. With no
//     known extender every weight is 1.
//   - A two-hop distance of zero: the client, the extender and the platform are
//     one place, and the extender is on the path, 1.
//   - Every known weight zero -- the client at the platform, every extender
//     away from it: there is no direction to prefer, every weight is 1, and the
//     draw orders by the hinted continent.
//
// The weights of one selection are normalized to the largest known one, so the
// best placed extender keeps the weight it had against the other dialers of
// the selection and no extender gains on them. Between extenders the path
// weight decides in exactly the owner's ratio.

// The mean earth radius, km (IUGG), of the sphere the great-circle distance is
// measured on.
const extenderEarthRadiusKm = 6371.0088

// The great-circle distance between two points, km (haversine).
func extenderGreatCircleKm(a LocationCoordinates, b LocationCoordinates) float64 {
	radPerDeg := math.Pi / 180
	sinLat := math.Sin((b.Lat - a.Lat) * radPerDeg / 2)
	sinLon := math.Sin((b.Lon - a.Lon) * radPerDeg / 2)
	h := sinLat*sinLat + math.Cos(a.Lat*radPerDeg)*math.Cos(b.Lat*radPerDeg)*sinLon*sinLon
	// rounding can carry h a hair past 1 between antipodes
	return 2 * extenderEarthRadiusKm * math.Asin(math.Sqrt(min(max(h, 0), 1)))
}

// The owner's ratio for one extender: the direct distance from this client to
// the platform over the two-hop distance through the extender, in [0, 1]. A
// two-hop distance of zero puts all three at one place, which is on the path.
func extenderPathWeight(
	client LocationCoordinates,
	extender LocationCoordinates,
	platform LocationCoordinates,
) float64 {
	twoHopKm := extenderGreatCircleKm(client, extender) + extenderGreatCircleKm(extender, platform)
	if twoHopKm <= 0 {
		return 1
	}
	// the triangle inequality holds the ratio to 1; rounding may not
	return min(max(extenderGreatCircleKm(client, platform)/twoHopKm, 0), 1)
}

// The weights of one selection: every address of `extenderLocations` gets one,
// its normalized path weight, or the neutral value where its location is nil.
// A nil client or platform is no bias, every weight 1. Reports whether the
// weights carry a direction; with none every weight is 1.
func extenderPathWeights(
	client *LocationCoordinates,
	platform *LocationCoordinates,
	extenderLocations map[netip.Addr]*LocationCoordinates,
) (map[netip.Addr]float32, bool) {
	weights := map[netip.Addr]float32{}
	noBias := func() (map[netip.Addr]float32, bool) {
		for ip := range extenderLocations {
			weights[ip] = 1
		}
		return weights, false
	}
	if client == nil || platform == nil {
		return noBias()
	}
	// in address order, so the mean's sum is the same in every run
	ips := []netip.Addr{}
	for ip := range extenderLocations {
		ips = append(ips, ip)
	}
	slices.SortFunc(ips, func(a netip.Addr, b netip.Addr) int {
		return a.Compare(b)
	})
	knownWeights := map[netip.Addr]float64{}
	maxWeight := float64(0)
	for _, ip := range ips {
		if location := extenderLocations[ip]; location != nil {
			weight := extenderPathWeight(*client, *location, *platform)
			knownWeights[ip] = weight
			maxWeight = max(maxWeight, weight)
		}
	}
	if maxWeight <= 0 {
		// nothing known, or nothing on any path there is
		return noBias()
	}
	sum := float64(0)
	for _, ip := range ips {
		if weight, ok := knownWeights[ip]; ok {
			normalized := weight / maxWeight
			weights[ip] = float32(normalized)
			sum += normalized
		}
	}
	neutral := float32(sum / float64(len(knownWeights)))
	for _, ip := range ips {
		if _, ok := knownWeights[ip]; !ok {
			weights[ip] = neutral
		}
	}
	return weights, true
}

// The point of a country (extenderCountryPoints), nil for an empty or malformed
// code and for a country with none. The point is the caller's.
func extenderCountryPoint(countryCode string) *LocationCoordinates {
	point, ok := extenderCountryPoints()[NormalizeSpoofCountryCode(countryCode)]
	if !ok {
		return nil
	}
	return &point
}

// A copy of a wgs84 point when it is one -- finite, the latitude within
// [-90, 90] and the longitude within [-180, 180] -- and nil otherwise, nil
// included.
func extenderValidCoordinates(coordinates *LocationCoordinates) *LocationCoordinates {
	if coordinates == nil {
		return nil
	}
	if math.IsNaN(coordinates.Lat) || math.IsNaN(coordinates.Lon) {
		return nil
	}
	if coordinates.Lat < -90 || 90 < coordinates.Lat || coordinates.Lon < -180 || 180 < coordinates.Lon {
		return nil
	}
	copied := *coordinates
	return &copied
}

// The path weight of each of `ips` as one selection weighs them (EXTENDER.md
// E8): every ip passed gets a weight, keyed by its unmapped form, 1 for every
// one while this client or the platform has no point. A caller multiplies a
// dialer's weight by its address's.
func (self *ExtenderDirectory) PathWeights(ips []netip.Addr) map[netip.Addr]float32 {
	now := self.settings.Now()
	// an atomic of the process, read before the lock
	networkCountryCode := NetworkCountryCode()

	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	weights, _ := self.pathWeightsWithLock(ips, now, networkCountryCode)
	return weights
}

// The weights of PathWeights, and whether they carry a direction, which the
// draw orders a class by only when they do (candidatesWithLock).
//
// This client is placed by the operator's hint while it is current; else by
// the network country the host reports, at the hint's coordinates when the
// hint, within its max age, is of that same country, and at the country's
// point otherwise; else by the hint's last answer within CountryHintMaxAge;
// else nowhere. A hint without coordinates places it at its country's point.
func (self *ExtenderDirectory) pathWeightsWithLock(
	ips []netip.Addr,
	now time.Time,
	networkCountryCode string,
) (map[netip.Addr]float32, bool) {
	client, clientCountryCode := func() (*LocationCoordinates, string) {
		hintClient := func() *LocationCoordinates {
			if self.countryHintCoordinates != nil {
				copied := *self.countryHintCoordinates
				return &copied
			}
			return extenderCountryPoint(self.countryHint)
		}
		if self.countryHintCurrent && self.countryHint != "" {
			return hintClient(), self.countryHint
		}
		hintUsable := self.countryHint != "" && self.countryHintWithinMaxAge(self.countryHintTime, now)
		if networkCountryCode != "" {
			if hintUsable && networkCountryCode == self.countryHint {
				return hintClient(), networkCountryCode
			}
			return extenderCountryPoint(networkCountryCode), networkCountryCode
		}
		if hintUsable {
			return hintClient(), self.countryHint
		}
		return nil, ""
	}()
	extenderLocations := map[netip.Addr]*LocationCoordinates{}
	for _, ip := range ips {
		ip = ip.Unmap()
		extenderLocations[ip] = func() *LocationCoordinates {
			address := self.ipAddresses[ip]
			if address == nil || address.publicKeyHex == "" {
				return nil
			}
			keyRecord := self.keyHexRecords[address.publicKeyHex]
			if keyRecord == nil || keyRecord.recordBody == nil {
				return nil
			}
			countryCode := NormalizeSpoofCountryCode(keyRecord.recordBody.CountryCode)
			if countryCode == "" {
				return nil
			}
			if countryCode == clientCountryCode {
				// on the path at the resolution of a country
				return client
			}
			return extenderCountryPoint(countryCode)
		}()
	}
	return extenderPathWeights(client, self.platformCoordinates, extenderLocations)
}

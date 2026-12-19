package connect

// provider_location_places.go -- a provider's location names only the places
// the platform knows.
//
// The platform stores a provider it could locate only to its country, or only
// to its region, with the country's id again in place of the missing region
// and city (its location columns are not null), and its answers named them:
// a provider read "United States, United States, United States" (device
// finding, 2026-12-08). A region or city that is the location's own country,
// or a city that is its own region, is not known. The generator leaves them
// out of every location it takes in: discovery's answer, the post-quantum
// confirmation's, and a restored identity's saved location, which an earlier
// version kept as answered. So the apps show just the country. The ids say it
// exactly; the names cannot, since a city may share its country's name
// (Singapore). The coordinates stay: they are the best position known, where
// the provider plots.

// The location without a region or city that repeats its country, or a city
// that repeats its region: the location itself when it repeats none, nil for
// nil. It never changes the location, which answers and saved identities
// share.
func (self *ProviderLocation) withoutRepeatedPlaces() *ProviderLocation {
	if self == nil {
		return nil
	}
	repeatedRegion := self.RegionLocationId != nil && self.CountryLocationId != nil &&
		*self.RegionLocationId == *self.CountryLocationId
	repeatedCity := self.CityLocationId != nil &&
		((self.CountryLocationId != nil && *self.CityLocationId == *self.CountryLocationId) ||
			(self.RegionLocationId != nil && *self.CityLocationId == *self.RegionLocationId))
	if !repeatedRegion && !repeatedCity {
		return self
	}
	location := *self
	if repeatedRegion {
		location.Region = ""
		location.RegionLocationId = nil
	}
	if repeatedCity {
		location.City = ""
		location.CityLocationId = nil
	}
	return &location
}

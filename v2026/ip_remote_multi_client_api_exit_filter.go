package connect

// The exit filter of an api generator: the kind of exit every find-providers2
// request it makes asks for (`FindProviders2Args.ExitClass`, `Carrier` and
// `Strict`), the user's residential exits only, carrier choice and opt-out of
// nearby locations (the sdk's advanced provider settings). Every request
// carries it: a window's discovery, a family top-up, a modern confirmation, a
// Fixed IP backup's place and a named redial alike, so a provider named by
// client id is held to the exit class too, as the server filters it.
//
// The filter is live: each request reads it as it stands when the request is
// built. Exits already in a window stay until their owner replaces them
// (RemoteUserNatMultiClient.SyncExitFilter), or, for Strict alone, ends those
// outside the requested location (RemoteUserNatMultiClient.SyncStrictLocation).
// Either way the windows then ask at once with the new filter: the user who
// drops a filter that found nothing doesn't wait out the search it left empty.
//
// What the server says about the filter is handed to the observer after each
// answer, outside every lock: a refusal for UR Pro
// (`FindProviders2Result.Error.UpgradeRequired`), a discovery that answered no
// provider, and a carrier the answer did not echo, which marks a server that
// predates the carrier filter and answered unfiltered
// (`FindProviders2Result.Carrier`). There is no fallback to other exits: a
// refused or empty answer leaves the window without the exits it cannot have
// (server HOSTED-PROXY-RESIDENTIAL-LOCK.md §3.5).

import (
	"sync"
)

// `FindProviders2Args.ExitClass` for exits on a consumer access ISP.
const ExitClassResidential = "residential"

type ExitFilter struct {
	// ExitClassResidential, or "" for any exit
	ExitClass string
	// a carrier id as the carrier list gives it, opaque; "" for any
	Carrier string
	// the requested location only, never one in the region or country above it
	// (ip_remote_multi_client_strict_location.go)
	Strict bool
}

// Whether the filter asks for anything.
func (self ExitFilter) IsSet() bool {
	return self.ExitClass != "" || self.Carrier != "" || self.Strict
}

// What one find-providers2 answer said about the filter it was asked with.
type ExitFilterObservation struct {
	Filter ExitFilter
	// the server refused the request: the filter needs UR Pro
	UpgradeRequired bool
	// a request that discovers providers (not one that only names them) was
	// answered with no provider and no refusal
	NoProviders bool
	// the request carried a carrier the answer did not echo: the server
	// predates the carrier filter and its providers are not filtered
	CarrierIgnored bool
}

// The generator's filter and its observer. The zero value is no filter and no
// observer. Safe for concurrent use.
type apiExitFilter struct {
	stateLock sync.Mutex
	filter    ExitFilter
	observer  func(ExitFilterObservation)
}

func (self *apiExitFilter) set(filter ExitFilter) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.filter = filter
}

func (self *apiExitFilter) get() ExitFilter {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.filter
}

func (self *apiExitFilter) setObserver(observer func(ExitFilterObservation)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.observer = observer
}

// The request as sent: its own copy, with the filter as it stands. A part of
// the filter that is not set leaves the request's own value: a discovery
// beneath the generator may set its own class (the hosted proxy's lock) or
// make the request strict (a hosted proxy kept to its location).
func (self *apiExitFilter) stamp(findProviders2 *FindProviders2Args) (*FindProviders2Args, ExitFilter) {
	filter := self.get()
	if !filter.IsSet() {
		return findProviders2, filter
	}
	request := *findProviders2
	if filter.ExitClass != "" {
		request.ExitClass = filter.ExitClass
	}
	if filter.Carrier != "" {
		request.Carrier = filter.Carrier
	}
	if filter.Strict {
		request.Strict = true
	}
	return &request, filter
}

// Hands the answer to a filtered request to the observer, with no lock held. A
// failed request says nothing about the filter, and an unfiltered request
// nothing to observe.
func (self *apiExitFilter) observe(
	filter ExitFilter,
	findProviders2 *FindProviders2Args,
	result *FindProviders2Result,
	err error,
) {
	if !filter.IsSet() || err != nil || result == nil {
		return
	}
	self.stateLock.Lock()
	observer := self.observer
	self.stateLock.Unlock()
	if observer == nil {
		return
	}
	observation := ExitFilterObservation{Filter: filter}
	if result.Error != nil {
		observation.UpgradeRequired = result.Error.UpgradeRequired
	} else {
		observation.NoProviders = len(result.Providers) == 0 && discoversProviders(findProviders2.Specs)
		observation.CarrierIgnored = filter.Carrier != "" && result.Carrier == ""
	}
	HandleError(func() {
		observer(observation)
	})
}

// Whether a request's specs discover providers rather than only name them.
func discoversProviders(specs []*ProviderSpec) bool {
	for _, spec := range specs {
		if spec != nil && spec.ClientId == nil {
			return true
		}
	}
	return false
}

// Sets the exit filter of every later request (see the file comment). The
// zero filter asks for any exit.
func (self *ApiMultiClientGenerator) SetExitFilter(exitFilter ExitFilter) {
	self.exitFilter.set(exitFilter)
}

func (self *ApiMultiClientGenerator) ExitFilter() ExitFilter {
	return self.exitFilter.get()
}

// Makes the connection follow a change of the generator's exit class or carrier
// (ApiMultiClientGenerator.SetExitFilter), which the caller has made: the
// windows replace their exits, as a shuffle does, and ask at once with the new
// filter. For a change of Strict alone, SyncStrictLocation keeps the exits in
// the location.
func (self *RemoteUserNatMultiClient) SyncExitFilter() {
	self.Shuffle()
	for _, window := range self.windows {
		window.askAgain()
	}
}

// Sets the function told what each answer to a filtered request said about the
// filter. Called with no lock held, on the requesting goroutine; it must not
// block. nil removes it.
func (self *ApiMultiClientGenerator) SetExitFilterObserver(observer func(ExitFilterObservation)) {
	self.exitFilter.setObserver(observer)
}

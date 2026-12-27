package connect

import (
	"context"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// The order a window tries an answer's providers in
// (ip_remote_multi_client_answer_order.go), over the api generator with a
// local find-providers2.

// The rounds that show an order to be random or not. An order that is right
// one time in two passes them all once in 2^64.
const answerOrderTestRoundCount = 64

// count providers of each tier, all able to carry any flow, in no order.
func answerOrderTestProviders(count int, tiers ...int) []*FindProvidersProvider {
	providers := []*FindProvidersProvider{}
	for _, tier := range tiers {
		for range count {
			providers = append(providers, &FindProvidersProvider{
				ClientId: NewId(),
				Tier:     tier,
				IpFamily: IpFamilyDualstack,
				Capabilities: &ProviderCapabilities{
					Ip:       ProviderIpCapabilityDualstack,
					Protocol: ProviderProtocolCapabilityDualproto,
				},
			})
		}
	}
	rand.Shuffle(len(providers), func(i int, j int) {
		providers[i], providers[j] = providers[j], providers[i]
	})
	return providers
}

// A generator whose find-providers2 answers with the providers, in selector
// mode or as an older server.
func answerOrderTestGenerator(t *testing.T, ctx context.Context, providers []*FindProvidersProvider, selectorMode bool) *ApiMultiClientGenerator {
	t.Helper()
	discovery := localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
		result := &FindProviders2Result{Providers: slices.Clone(providers)}
		if selectorMode {
			result.Select = args.Select
		}
		return result, nil
	})
	return newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}}, discovery)
}

func answerOrderTestBands(destinations []enumeratedDestination) []int {
	bands := []int{}
	for _, enumerated := range destinations {
		bands = append(bands, answerTierBand(enumerated.stats.Tier))
	}
	return bands
}

// A window on the generator that holds an exit, or none yet.
func answerOrderTestWindow(t *testing.T, ctx context.Context, generator MultiClientGenerator, exitHeld bool) *multiClientWindow {
	t.Helper()
	settings := DefaultMultiClientSettings()
	window := familyTestWindow(ctx, generator, settings)
	if exitHeld {
		client := familyTestChannel(t, ctx, settings, IpFamilyDualstack)
		window.clients[client.ClientId()] = client
	}
	return window
}

// A generator that knows of no selectors: a window asks it by family alone.
type answerOrderFamilyTestGenerator struct {
	MultiClientGenerator
	generator *ApiMultiClientGenerator
}

func (self *answerOrderFamilyTestGenerator) NextDestinationsWithIpFamily(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	return self.generator.NextDestinationsWithIpFamily(count, excludeDestinations, rankMode, ipFamily)
}

// A window that holds an exit tries the bands of the answer in turn, whether the
// server knows selector mode or not, and through a generator that asks by family
// alone. Inside a band no provider is always first, so devices that get the
// same answer do not all start with the same one.
func TestWindowTriesTheAnswersBandsInTurn(t *testing.T) {
	for name, test := range map[string]struct {
		selectorMode bool
		familyOnly   bool
	}{
		"selector mode": {selectorMode: true},
		"older server":  {},
		"family only":   {familyOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// two tiers of the request's own band, then a borrowed, an online
			// and an overflow provider's
			providers := answerOrderTestProviders(3, 0, 3, 11, 25, 33)
			apiGenerator := answerOrderTestGenerator(t, ctx, providers, test.selectorMode)
			var generator MultiClientGenerator = apiGenerator
			if test.familyOnly {
				generator = &answerOrderFamilyTestGenerator{MultiClientGenerator: apiGenerator, generator: apiGenerator}
			}
			window := answerOrderTestWindow(t, ctx, generator, true)
			first := map[MultiHopId]bool{}
			for range answerOrderTestRoundCount {
				destinations, err := window.enumerateDestinations(nil, false)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := answerOrderTestBands(destinations), []int{0, 0, 0, 0, 0, 0, 1, 1, 1, 2, 2, 2, 3, 3, 3}; !slices.Equal(got, want) {
					t.Fatalf("tried the bands %v, want %v", got, want)
				}
				first[destinations[0].destination] = true
			}
			if len(first) < 2 {
				t.Errorf("the same provider came first in all %d rounds", answerOrderTestRoundCount)
			}
		})
	}
}

// A window that holds no exit draws its first tries from the whole answer, so a
// small first band is not what every start waits for, and tries the bands in turn
// from there on.
func TestFirstExitIsDrawnFromTheWholeAnswer(t *testing.T) {
	for _, selectorMode := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		providers := slices.Concat(answerOrderTestProviders(2, 1), answerOrderTestProviders(8, 12))
		window := answerOrderTestWindow(t, ctx, answerOrderTestGenerator(t, ctx, providers, selectorMode), false)
		firstBandCount := 0
		for range answerOrderTestRoundCount {
			destinations, err := window.enumerateDestinations(nil, false)
			if err != nil {
				t.Fatal(err)
			}
			bands := answerOrderTestBands(destinations)
			if len(bands) != 10 || !slices.IsSorted(bands[firstExitTryCount:]) {
				t.Fatalf("tried the bands %v, want them in turn from place %d on", bands, firstExitTryCount)
			}
			if bands[0] == 0 {
				firstBandCount += 1
			}
		}
		// two of ten are of the first band: half of the rounds or more is out
		// of reach by chance
		if answerOrderTestRoundCount/2 <= firstBandCount {
			t.Errorf("the first band came first in %d of %d rounds", firstBandCount, answerOrderTestRoundCount)
		}
	}
}

// With two silent providers for a first band among ten, in every way the answer
// can list them: a window that tries one provider at a time, or two at once,
// starts with as many silent tries as in the answer's own order.
func TestFirstTriesMeetNoMoreSilentProvidersThanListed(t *testing.T) {
	const providerCount = 10
	silentTries := func(destinations []enumeratedDestination, tryCount int) int {
		tries := 0
		for try := range slices.Chunk(destinations, tryCount) {
			if slices.ContainsFunc(try, func(enumerated enumeratedDestination) bool {
				return answerTierBand(enumerated.stats.Tier) != 0
			}) {
				break
			}
			tries += 1
		}
		return tries
	}
	for _, tryCount := range []int{1, 2} {
		// how many of the ways start with each number of silent tries
		listedWays, orderedWays := map[int]int{}, map[int]int{}
		for i := range providerCount {
			for j := range i {
				listed := []enumeratedDestination{}
				for place := range providerCount {
					tier := answerTierBandSize
					if place == i || place == j {
						tier = 0
					}
					listed = append(listed, enumeratedDestination{destination: RequireMultiHopId(NewId()), stats: DestinationStats{Tier: tier}})
				}
				listedWays[silentTries(listed, tryCount)] += 1
				orderedWays[silentTries(answerOrder{firstExit: true}.order(listed), tryCount)] += 1
			}
		}
		if !maps.Equal(listedWays, orderedWays) {
			t.Errorf("%d at once: the ways by silent tries = %v, want %v as listed", tryCount, orderedWays, listedWays)
		}
	}
}

// The first tries of a window that holds no exit are an even draw of the answer,
// however the platform listed it: two providers it listed first are both among
// the first two tries no more often than any two are. In the order of the map
// they stay together, and are so more than three times as often.
func TestFirstTriesAreAnEvenDrawOfASmallAnswer(t *testing.T) {
	const providerCount = 8
	const drawCount = 10000
	bothCount := 0
	for range drawCount {
		destinations := map[MultiHopId]DestinationStats{}
		for i := range providerCount {
			tier := 0
			if 2 <= i {
				tier = answerTierBandSize
			}
			destinations[RequireMultiHopId(NewId())] = DestinationStats{Tier: tier}
		}
		bands := answerOrderTestBands(answerOrder{firstExit: true}.destinations(destinations))
		if bands[0] == 0 && bands[1] == 0 {
			bothCount += 1
		}
	}
	// one pair in the 28 there are, 357 of the draws, give or take 19
	if bothCount < 257 || 457 < bothCount {
		t.Errorf("the two listed first were the first two tries in %d of %d draws, want about %d", bothCount, drawCount, drawCount*2/(providerCount*(providerCount-1)))
	}
}

// A live test's network, whose silent providers are the first band of its
// answers.
type answerOrderTestNetwork struct {
	*windowSearchTestNetwork
}

func (self *answerOrderTestNetwork) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	destinations, err := self.windowSearchTestNetwork.NextDestinations(count, excludeDestinations, rankMode)
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	for destination, stats := range destinations {
		if !slices.Contains(self.deadIds, destination.Tail()) {
			stats.Tier = answerTierBandSize
			destinations[destination] = stats
		}
	}
	return destinations, err
}

// A window that wants one exit and tries one provider at a time, on an answer
// whose first band does not answer: most starts have their first exit at once,
// as with an answer in no order, where one start in five meets a silent
// provider.
func TestSilentFirstBandDoesNotHoldEveryStart(t *testing.T) {
	const startCount = 20
	heldCount := 0
	for range startCount {
		stickyNamedTestBubble(t, func(t *testing.T, stickyNetwork *stickyNamedTestNetwork) {
			network := &answerOrderTestNetwork{newWindowSearchTestNetwork(stickyNetwork)}
			for range 2 {
				network.addDeadProvider()
			}
			for range 8 {
				network.addProvider(true)
			}
			multi := newStickyNamedTestClientWithGenerator(t, stickyNetwork, network, unfixedTestProfile(WindowTypeQuality), false, func(settings *MultiClientSettings) {
				settings.EvaluationPoolMultiple = 1
				settings.UserTrafficCarried = func() bool { return false }
			})
			// the profile's own window: the other one fills beside it
			window := multi.windows[WindowTypeQuality]
			if 5*time.Second < waitStickyNamedTestExits(t, "the first exit", multi, 5*time.Minute, func(map[Id]Id) bool {
				return 0 < len(window.unorderedClients())
			}) {
				heldCount += 1
			}
		})
	}
	t.Logf("%d of %d starts waited for a silent provider", heldCount, startCount)
	// one start in five by chance, and every start by band
	if 13 <= heldCount {
		t.Errorf("%d of %d starts waited for a silent provider", heldCount, startCount)
	}
}

// The identities a restart restores.
type answerOrderTestIdentityStore struct {
	identities []*WindowClientIdentity
}

func (self *answerOrderTestIdentityStore) LoadWindowClientIdentities() []*WindowClientIdentity {
	return self.identities
}

func (self *answerOrderTestIdentityStore) StoreWindowClientIdentities([]*WindowClientIdentity) {}

// A restored exit was ranked by no answer. It has a random place among the
// answer's providers, not one ahead of or behind them all, and the bands keep
// their order around it.
func TestRestoredExitHasNoPlaceOfItsOwnInTheOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	generator := answerOrderTestGenerator(t, ctx, answerOrderTestProviders(3, 1, 12, 23), true)
	restored := RequireMultiHopId(NewId())
	generator.SetIdentityStore(&answerOrderTestIdentityStore{identities: []*WindowClientIdentity{
		{ClientId: NewId(), ByJwt: "jwt", InstanceId: NewId(), Destination: restored},
	}})
	window := answerOrderTestWindow(t, ctx, generator, true)
	places := map[int]bool{}
	for range answerOrderTestRoundCount {
		destinations, err := window.enumerateDestinations(nil, false)
		if err != nil {
			t.Fatal(err)
		}
		place := slices.IndexFunc(destinations, func(enumerated enumeratedDestination) bool {
			return enumerated.destination == restored
		})
		if place < 0 {
			t.Fatal("the restored exit is not listed")
		}
		places[place] = true
		if got, want := answerOrderTestBands(slices.Delete(destinations, place, place+1)), []int{0, 0, 0, 1, 1, 1, 2, 2, 2}; !slices.Equal(got, want) {
			t.Fatalf("tried the bands %v around the restored exit, want %v", got, want)
		}
	}
	if len(places) < 3 {
		t.Errorf("the restored exit had only the places %v in %d rounds", places, answerOrderTestRoundCount)
	}
}

// The order itself, of a given list: band by band, those of a band as listed, and
// an undiscovered one where it was. For the first exit the first tries stay too,
// of those that carry ipv6 where they come first.
func TestAnswerOrderMovesOnlyTheRanked(t *testing.T) {
	ranked := func(tier int) enumeratedDestination {
		return enumeratedDestination{destination: RequireMultiHopId(NewId()), stats: DestinationStats{Tier: tier}}
	}
	undiscovered := func() enumeratedDestination {
		return enumeratedDestination{destination: RequireMultiHopId(NewId()), stats: DestinationStats{undiscovered: true}}
	}
	online, restored, slowOwn, borrowed, fixed, own := ranked(22), undiscovered(), ranked(3), ranked(11), undiscovered(), ranked(0)
	listed := []enumeratedDestination{online, restored, slowOwn, borrowed, fixed, own}
	tails := func(destinations []enumeratedDestination) []Id {
		ids := []Id{}
		for _, enumerated := range destinations {
			ids = append(ids, enumerated.destination.Tail())
		}
		return ids
	}
	before := tails(listed)
	want := tails([]enumeratedDestination{slowOwn, restored, own, borrowed, fixed, online})
	if got := tails(answerOrder{}.order(listed)); !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	want = tails([]enumeratedDestination{online, restored, slowOwn, own, fixed, borrowed})
	if got := tails(answerOrder{firstExit: true}.order(listed)); !slices.Equal(got, want) {
		t.Errorf("order for the first exit = %v, want %v", got, want)
	}

	dualstack := func(enumerated enumeratedDestination) enumeratedDestination {
		enumerated.stats.IpFamily = IpFamilyDualstack
		return enumerated
	}
	borrowed6, own6, online6 := dualstack(ranked(12)), dualstack(ranked(1)), dualstack(ranked(23))
	mixed := []enumeratedDestination{borrowed, borrowed6, own, online6, slowOwn, own6}
	want = tails([]enumeratedDestination{own6, borrowed6, online6, own, slowOwn, borrowed})
	if got := tails(answerOrder{ipv6First: true}.order(mixed)); !slices.Equal(got, want) {
		t.Errorf("order with ipv6 first = %v, want %v", got, want)
	}
	want = tails([]enumeratedDestination{borrowed6, online6, own6, own, slowOwn, borrowed})
	if got := tails(answerOrder{firstExit: true, ipv6First: true}.order(mixed)); !slices.Equal(got, want) {
		t.Errorf("order for the first exit with ipv6 first = %v, want %v", got, want)
	}
	if !slices.Equal(tails(listed), before) {
		t.Error("the list given was changed")
	}
}

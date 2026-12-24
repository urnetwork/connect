package connect

// Tests that an answer that lists a provider the window does not have hands out
// no second candidate of one it has, and that an answer of repeats alone stays
// as it is (withoutWindowRepeats).

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A pool of providers that answers each request with every one of them the
// request does not exclude, as a platform that reads no window list does.
// Safe for concurrent use.
type windowRepeatsTestPool struct {
	stateLock    sync.Mutex
	destinations []MultiHopId
	requestCount int
	// called with no lock held while a request is out, before its answer
	whileOut func()
}

func (self *windowRepeatsTestPool) set(destinations ...MultiHopId) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.destinations = slices.Clone(destinations)
}

func (self *windowRepeatsTestPool) setWhileOut(whileOut func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.whileOut = whileOut
}

func (self *windowRepeatsTestPool) requests() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requestCount
}

func (self *windowRepeatsTestPool) answer(excluded func(destination MultiHopId) bool) []MultiHopId {
	var whileOut func()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requestCount += 1
		whileOut = self.whileOut
		self.whileOut = nil
	}()
	if whileOut != nil {
		whileOut()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	answered := []MultiHopId{}
	for _, destination := range self.destinations {
		if !excluded(destination) {
			answered = append(answered, destination)
		}
	}
	return answered
}

// A generator that is not told the window list, over the pool.
type windowRepeatsTestGenerator struct {
	testingEmptyMultiClientGenerator
	pool *windowRepeatsTestPool
}

func (self *windowRepeatsTestGenerator) FixedDestinationSize() (int, bool) {
	return 0, false
}

func (self *windowRepeatsTestGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	destinations := map[MultiHopId]DestinationStats{}
	for _, destination := range self.pool.answer(func(destination MultiHopId) bool {
		return slices.Contains(excludeDestinations, destination)
	}) {
		destinations[destination] = DestinationStats{}
	}
	return destinations, nil
}

func (self *windowRepeatsTestGenerator) NewClientArgs() (*MultiClientGeneratorClientArgs, error) {
	return &MultiClientGeneratorClientArgs{ClientId: NewId()}, nil
}

// The api generator over the pool, on a platform that reads no window list.
func newWindowRepeatsTestApiGenerator(t *testing.T, ctx context.Context, pool *windowRepeatsTestPool) *ApiMultiClientGenerator {
	t.Helper()
	fixture := newDiscoveryIdentityReuseFixture(t, ctx, func(settings *ApiMultiClientGeneratorSettings) {
		settings.ProviderDiscovery = localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
			providers := []*FindProvidersProvider{}
			for _, destination := range pool.answer(func(destination MultiHopId) bool {
				return slices.ContainsFunc(args.ExcludeDestinations, func(ids []Id) bool {
					return slices.Equal(ids, destination.Ids())
				})
			}) {
				providers = append(providers, &FindProvidersProvider{
					ClientId:                destination.Tail(),
					IpFamily:                IpFamilyDualstack,
					EstimatedBytesPerSecond: 1024,
				})
			}
			return &FindProviders2Result{Providers: providers}, nil
		})
	})
	return fixture.generator
}

// A window whose real enumerator runs, with the test in place of its passes:
// it asks for candidates, takes them, and admits or drops each.
type windowRepeatsTestWindow struct {
	*multiClientWindow
}

// Runs body with a window over the pool, inside a bubble. The pool offers one
// provider, first, when the window lists it.
func windowRepeatsTestRun(
	t *testing.T,
	generatorOf func(t *testing.T, ctx context.Context, pool *windowRepeatsTestPool) MultiClientGenerator,
	body func(t *testing.T, pool *windowRepeatsTestPool, first MultiHopId, window *windowRepeatsTestWindow),
) {
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pool := &windowRepeatsTestPool{}
		window := outcomeTestWindow(ctx, newRecordingLogger())
		window.cancel = cancel
		window.generator = generatorOf(t, ctx, pool)
		window.clientChannelArgs = make(chan *multiClientChannelArgs)
		window.contractStatusCallbacks = NewCallbackList[*contractStatusCallbackWorker]()
		window.budgetFailThrottle = newLogThrottle(window.settings.EvaluationFailureLogInterval)
		window.backendDegradedForTest = func() bool { return false }

		enumerateDone := make(chan struct{})
		defer func() {
			cancel()
			<-enumerateDone
			if generator, ok := window.generator.(*ApiMultiClientGenerator); ok {
				if err := generator.CloseAndWait(t.Context()); err != nil && !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}
			synctest.Wait()
		}()
		first := RequireMultiHopId(NewId())
		pool.set(first)
		go func() {
			defer close(enumerateDone)
			window.randomEnumerateClientArgs()
		}()
		body(t, pool, first, &windowRepeatsTestWindow{window})
	})
}

// Every candidate the enumerator hands out before it waits for the next ask,
// each held as a pass holds one it evaluates.
func (self *windowRepeatsTestWindow) take() []*multiClientChannelArgs {
	taken := []*multiClientChannelArgs{}
	for {
		synctest.Wait()
		args := windowCandidatesTestOffered(self.multiClientWindow)
		if args == nil {
			return taken
		}
		taken = append(taken, args)
	}
}

// Asks for candidates, as a pass does for each one it builds, and takes what
// the round hands out.
func (self *windowRepeatsTestWindow) ask(t *testing.T, pool *windowRepeatsTestPool) []*multiClientChannelArgs {
	t.Helper()
	requestCount := pool.requests()
	synctest.Wait()
	self.generatorMonitor.NotifyAll()
	taken := self.take()
	if pool.requests() == requestCount {
		t.Fatal("the round asked the generator nothing")
	}
	return taken
}

// The window drops a candidate it took.
func (self *windowRepeatsTestWindow) drop(args *multiClientChannelArgs) {
	args.candidateName.release()
	self.generator.RemoveClientArgs(&args.MultiClientGeneratorClientArgs)
}

// The window admits a candidate it took, as admitCandidate installs one.
func (self *windowRepeatsTestWindow) admit(args *multiClientChannelArgs) *multiClientChannel {
	client := cooloffTestHeldChannel()
	client.args.Destination = args.Destination
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.clients[client.ClientId()] = client
	args.candidateName.releaseWithLock()
	return client
}

func windowRepeatsTestDestinations(taken []*multiClientChannelArgs) []MultiHopId {
	destinations := []MultiHopId{}
	for _, args := range taken {
		destinations = append(destinations, args.Destination)
	}
	slices.SortFunc(destinations, compareMultiHopIds)
	return destinations
}

func requireWindowRepeatsTestTaken(t *testing.T, what string, taken []*multiClientChannelArgs, want ...MultiHopId) {
	t.Helper()
	slices.SortFunc(want, compareMultiHopIds)
	if got := windowRepeatsTestDestinations(taken); !slices.Equal(got, want) {
		t.Fatalf("%s: the round handed out %v, want %v", what, got, want)
	}
}

var windowRepeatsTestGenerators = []struct {
	name        string
	generatorOf func(t *testing.T, ctx context.Context, pool *windowRepeatsTestPool) MultiClientGenerator
}{
	{"generator without a window list", func(_ *testing.T, _ context.Context, pool *windowRepeatsTestPool) MultiClientGenerator {
		return &windowRepeatsTestGenerator{pool: pool}
	}},
	{"platform that reads no window list", func(t *testing.T, ctx context.Context, pool *windowRepeatsTestPool) MultiClientGenerator {
		return newWindowRepeatsTestApiGenerator(t, ctx, pool)
	}},
}

// While a pass evaluates its first candidate it asks for the next, and the
// answer lists the first one's provider again beside another, since a round
// excludes only the exits the window holds. The round hands out the other
// alone. A dropped candidate's provider is no repeat any more.
func TestDiscoveryHandsOutNoRepeatBesideAnotherProvider(t *testing.T) {
	for _, test := range windowRepeatsTestGenerators {
		t.Run(test.name, func(t *testing.T) {
			windowRepeatsTestRun(t, test.generatorOf, func(t *testing.T, pool *windowRepeatsTestPool, first MultiHopId, window *windowRepeatsTestWindow) {
				evaluated := window.take()
				requireWindowRepeatsTestTaken(t, "the first round", evaluated, first)

				other := RequireMultiHopId(NewId())
				pool.set(first, other)
				beside := window.ask(t, pool)
				requireWindowRepeatsTestTaken(t, "one of two in evaluation", beside, other)

				window.drop(evaluated[0])
				again := window.ask(t, pool)
				requireWindowRepeatsTestTaken(t, "the first dropped, the other in evaluation", again, first)
				window.drop(again[0])
				window.drop(beside[0])
			})
		})
	}
}

// A round reads its exclusions before its request, so a candidate admitted
// while the request is out is in neither: no exit yet when the exclusions were
// read, and no candidate any more when the answer lists its provider. The round
// finds it as an exit the window holds.
func TestDiscoveryHandsOutNoRepeatOfAnExitAdmittedDuringTheRequest(t *testing.T) {
	for _, test := range windowRepeatsTestGenerators {
		t.Run(test.name, func(t *testing.T) {
			windowRepeatsTestRun(t, test.generatorOf, func(t *testing.T, pool *windowRepeatsTestPool, first MultiHopId, window *windowRepeatsTestWindow) {
				evaluated := window.take()
				requireWindowRepeatsTestTaken(t, "the first round", evaluated, first)
				other := RequireMultiHopId(NewId())
				pool.set(first, other)
				pool.setWhileOut(func() {
					window.admit(evaluated[0])
				})
				beside := window.ask(t, pool)
				requireWindowRepeatsTestTaken(t, "one of two admitted during the request", beside, other)
				window.drop(beside[0])
			})
		})
	}
}

// An answer of repeats alone is all the window is offered. It is handed out as
// it is, with one provider and with several, so a window fills with the
// providers there are.
func TestDiscoveryHandsOutTheRepeatsOfAnAnswerWithNoOtherProvider(t *testing.T) {
	for _, test := range windowRepeatsTestGenerators {
		t.Run(test.name, func(t *testing.T) {
			windowRepeatsTestRun(t, test.generatorOf, func(t *testing.T, pool *windowRepeatsTestPool, first MultiHopId, window *windowRepeatsTestWindow) {
				evaluated := window.take()
				requireWindowRepeatsTestTaken(t, "the first round", evaluated, first)
				alone := window.ask(t, pool)
				requireWindowRepeatsTestTaken(t, "the one provider in evaluation", alone, first)
				window.drop(alone[0])

				other := RequireMultiHopId(NewId())
				pool.set(other)
				evaluated = append(evaluated, window.ask(t, pool)...)
				pool.set(first, other)
				both := window.ask(t, pool)
				requireWindowRepeatsTestTaken(t, "both providers in evaluation", both, first, other)
				for _, args := range append(evaluated, both...) {
					window.drop(args)
				}
			})
		})
	}
}

// An exit out of new-flow selection is being replaced, so its provider is no
// repeat, beside another provider either.
func TestDiscoveryHandsOutAWarnedExitsProvider(t *testing.T) {
	for _, test := range windowRepeatsTestGenerators {
		t.Run(test.name, func(t *testing.T) {
			windowRepeatsTestRun(t, test.generatorOf, func(t *testing.T, pool *windowRepeatsTestPool, first MultiHopId, window *windowRepeatsTestWindow) {
				exit := window.admit(window.take()[0])
				exit.setWarning(true, warnDraining)
				other := RequireMultiHopId(NewId())
				pool.set(first, other)
				taken := window.ask(t, pool)
				requireWindowRepeatsTestTaken(t, "its exit draining", taken, first, other)
				for _, args := range taken {
					window.drop(args)
				}
			})
		})
	}
}

// The providers of the window's exits, in id order, one entry for each exit.
func windowRepeatsTestExits(window *multiClientWindow) []MultiHopId {
	providers := []MultiHopId{}
	for _, client := range window.unorderedClients() {
		providers = append(providers, client.Destination())
	}
	slices.SortFunc(providers, compareMultiHopIds)
	return providers
}

func requireWindowRepeatsTestExits(t *testing.T, what string, window *multiClientWindow, want ...Id) {
	t.Helper()
	providers := []MultiHopId{}
	for _, providerId := range want {
		providers = append(providers, RequireMultiHopId(providerId))
	}
	slices.SortFunc(providers, compareMultiHopIds)
	if got := windowRepeatsTestExits(window); !slices.Equal(got, providers) {
		t.Fatalf("%s: the window's exits are of %v, want %v", what, got, providers)
	}
}

// A connection whose window wants two exits, with none in reserve, so one
// provider twice is all it takes.
func newWindowRepeatsTestClient(t *testing.T, network *stickyNamedTestNetwork) *RemoteUserNatMultiClient {
	return newStickyNamedTestClient(t, network, unfixedTestProfile(WindowTypeQuality), false, func(settings *MultiClientSettings) {
		settings.StandingReserve = false
	})
}

// The root cause of a forming window that ended with both exits on one provider
// while it was offered another, as the speed window of the sdk's
// TestFixedIpOffIgnoresTheBackup did now and then. The window evaluates its
// first candidate when the next answer lists that provider again beside
// another, and both of the first provider's candidates answer before the
// other's. The other answers 300 ms later than the first, so in either order of
// that answer the repeat wins where it is handed out, and loses where the round
// hands out the other alone.
func TestFormingWindowTakesTheOtherProviderItIsOffered(t *testing.T) {
	stickyNamedTestBubble(t, func(t *testing.T, network *stickyNamedTestNetwork) {
		first := network.addProviderWithAnswerDelay(time.Second)
		multi := newWindowRepeatsTestClient(t, network)
		window := multi.windows[WindowTypeQuality]
		start := time.Now()
		for len(window.windowListDestinations()) == 0 {
			if time.Minute < time.Since(start) {
				t.Fatal("the window handed out no candidate")
			}
			time.Sleep(time.Millisecond)
		}
		if exits := windowRepeatsTestExits(window); len(exits) != 0 {
			t.Fatalf("the window already holds %v", exits)
		}
		other := network.addProviderWithAnswerDelay(1300 * time.Millisecond)
		time.Sleep(time.Minute)
		synctest.Wait()
		requireWindowRepeatsTestExits(t, "another provider offered while the first is evaluated", window, first, other)
	})
}

// With one provider to offer, a window fills with that provider's exits, as
// intended: its minimum counts exits, and with one it would read as connecting
// for good. The second candidate is listed while the first is evaluated.
func TestWindowWithOneProviderFillsWithItsExits(t *testing.T) {
	stickyNamedTestBubble(t, func(t *testing.T, network *stickyNamedTestNetwork) {
		first := network.addProviderWithAnswerDelay(time.Second)
		multi := newWindowRepeatsTestClient(t, network)
		time.Sleep(time.Minute)
		synctest.Wait()
		requireWindowRepeatsTestExits(t, "one provider offered", multi.windows[WindowTypeQuality], first, first)
		if expand, _ := multi.Monitor().Events(); !expand.MinSatisfied {
			t.Error("a window filled with its one provider's exits does not count as connected")
		}
	})
}

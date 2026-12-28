package connect

// Tests for the exits a window names in its discovery requests
// (ip_remote_multi_client_window_destinations.go), through the api generator
// to the find-providers2 request the platform receives.

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A discovery stub that records each request as the JSON the platform
// receives and answers it with one provider it has not answered before, or
// with the one a by-id request names. It does not echo `select`, as a server
// before selector mode.
type windowDestinationsTestDiscovery struct {
	stateLock sync.Mutex
	requests  []map[string]json.RawMessage
	answered  []Id
}

func (self *windowDestinationsTestDiscovery) discovery(t *testing.T) NetworkProviderDiscovery {
	return localDiscoveryTestFunc(func(callCtx context.Context, token string, args *FindProviders2Args) (*FindProviders2Result, error) {
		body, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, err
		}
		// a by-id request is answered with the provider it names
		clientId := NewId()
		if len(args.Specs) == 1 && args.Specs[0].ClientId != nil {
			clientId = *args.Specs[0].ClientId
		}
		provider := &FindProvidersProvider{
			ClientId: clientId,
			IpFamily: IpFamilyDualstack,
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requests = append(self.requests, fields)
		self.answered = append(self.answered, provider.ClientId)
		return &FindProviders2Result{Providers: []*FindProvidersProvider{provider}}, nil
	})
}

func (self *windowDestinationsTestDiscovery) recorded() ([]map[string]json.RawMessage, []Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.requests), slices.Clone(self.answered)
}

// A request's destination list member, each destination as its last hop;
// nil when the request has none.
func windowDestinationsTestTails(t *testing.T, fields map[string]json.RawMessage, name string) []Id {
	t.Helper()
	raw, ok := fields[name]
	if !ok {
		return nil
	}
	destinations := [][]Id{}
	if err := json.Unmarshal(raw, &destinations); err != nil {
		t.Fatal(err)
	}
	tails := []Id{}
	for _, destination := range destinations {
		if len(destination) == 0 {
			t.Fatalf("%s holds an empty destination", name)
		}
		tails = append(tails, destination[len(destination)-1])
	}
	return tails
}

// Destinations' tails in id order.
func windowDestinationsTestSortedTails(destinations []MultiHopId) []Id {
	tails := []Id{}
	for _, destination := range destinations {
		tails = append(tails, destination.Tail())
	}
	slices.SortFunc(tails, func(a Id, b Id) int {
		return a.Cmp(b)
	})
	return tails
}

// One discovery round asks the platform up to three times: here the udp fill,
// the main fill and, on the answer that shows a server without selector mode,
// the ipv6 fill. The platform limits each answer to one exit of a payout
// group across the exits the request names as the window's, so each later
// request of the round names the exits the window holds and those the earlier
// requests listed, and excludes them too. A provider cooling off is excluded
// but is not the window's. Before, every request of the round carried the
// same exclusions and named no window, so a round could list one exit of a
// party from each request.
func TestDiscoveryRoundNamesEachEarlierAnswerAsTheWindows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stub := &windowDestinationsTestDiscovery{}
	generator := newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}}, stub.discovery(t))
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	window := familyTestWindow(ctx, generator, settings)
	held := []MultiHopId{}
	for range 2 {
		client := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
		window.clients[client.ClientId()] = client
		held = append(held, client.Destination())
	}
	cooling := RequireMultiHopId(NewId())
	window.setIpv6Shortfall(1)
	window.setUdpShortfall(1)

	listed, err := window.enumerateDestinations(append(slices.Clone(held), cooling), false)
	if err != nil {
		t.Fatal(err)
	}
	requests, answered := stub.recorded()
	if len(requests) != 3 {
		t.Fatalf("the round made %d requests, want the udp fill, the main fill and the ipv6 fill", len(requests))
	}
	if len(listed) != 3 {
		t.Errorf("the round listed %d exits, want the 3 answered", len(listed))
	}
	heldTails := windowDestinationsTestSortedTails(held)
	for i, fields := range requests {
		windowTails := windowDestinationsTestTails(t, fields, "window_destinations")
		if len(windowTails) != len(heldTails)+i {
			t.Errorf("request %d names %d window destinations, want the %d held and the %d answered before it", i, len(windowTails), len(heldTails), i)
		} else if !slices.Equal(windowTails[:len(heldTails)], heldTails) {
			t.Errorf("request %d names window destinations %v first, want the held exits %v in id order", i, windowTails[:len(heldTails)], heldTails)
		}
		for _, clientId := range answered[:i] {
			if !slices.Contains(windowTails, clientId) {
				t.Errorf("request %d does not name the earlier answer %s as the window's", i, clientId)
			}
		}
		if slices.Contains(windowTails, cooling.Tail()) {
			t.Errorf("request %d names the provider cooling off as the window's", i)
		}
		excludeTails := windowDestinationsTestTails(t, fields, "exclude_destinations")
		for _, clientId := range append(append(slices.Clone(heldTails), cooling.Tail()), answered[:i]...) {
			if !slices.Contains(excludeTails, clientId) {
				t.Errorf("request %d does not exclude %s", i, clientId)
			}
		}
	}
}

// The window list is the exits the window holds, whatever else the round
// excludes: with the cool-off full (EvaluationFailureCooloffMaxCount
// providers, read in map order) every request names exactly the held exits, in id order, and still
// excludes all of them. Before, the platform could only count the exclusions
// as the window, so a cooling-off exit withheld its party's other exits, and
// past its read bound a held exit went uncounted.
func TestDiscoveryNamesOnlyTheHeldExitsAsTheWindows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stub := &windowDestinationsTestDiscovery{}
	generator := newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}}, stub.discovery(t))
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	window := familyTestWindow(ctx, generator, settings)
	held := []MultiHopId{}
	for range 3 {
		client := cooloffTestHeldChannel()
		window.clients[client.ClientId()] = client
		held = append(held, client.Destination())
	}
	cooloffMaxCount := window.cooloffMaxCount()
	cooling := map[MultiHopId]bool{}
	for range cooloffMaxCount {
		destination := RequireMultiHopId(NewId())
		window.noteFailedDestination(destination, cooloffReasonEvaluation)
		cooling[destination] = true
	}
	heldTails := windowDestinationsTestSortedTails(held)

	rounds := 8
	for round := range rounds {
		// the round's exclusions and listing as the enumeration loop makes them
		excluded, cooloffExcluded, _ := window.discoveryRoundExclusions(false, nil)
		if cooloffExcluded != cooloffMaxCount {
			t.Fatalf("round %d excluded %d cooling-off providers, want %d", round, cooloffExcluded, cooloffMaxCount)
		}
		if _, err := window.enumerateDestinations(slices.Collect(maps.Keys(excluded)), false); err != nil {
			t.Fatal(err)
		}
		requests, _ := stub.recorded()
		if len(requests) != round+1 {
			t.Fatalf("round %d made %d requests in all, want one each", round, len(requests))
		}
		fields := requests[round]
		if windowTails := windowDestinationsTestTails(t, fields, "window_destinations"); !slices.Equal(windowTails, heldTails) {
			t.Errorf("round %d names window destinations %v, want exactly the held exits %v", round, windowTails, heldTails)
		}
		excludeTails := windowDestinationsTestTails(t, fields, "exclude_destinations")
		if len(excludeTails) != len(held)+cooloffMaxCount {
			t.Errorf("round %d excludes %d destinations, want the %d held and the %d cooling off", round, len(excludeTails), len(held), cooloffMaxCount)
		}
		for _, clientId := range heldTails {
			if !slices.Contains(excludeTails, clientId) {
				t.Errorf("round %d does not exclude the held exit %s", round, clientId)
			}
		}
	}
}

// A remembered exit is looked up by client id while the window may have taken
// another exit of its party, so the lookup names the exits the window holds,
// and the platform answers the remembered exit only if its party holds none of
// them. Before, the lookup named no window and was limited on its own: one
// exit, which always passed.
func TestRememberedExitLookupNamesTheHeldExitsAsTheWindows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stub := &windowDestinationsTestDiscovery{}
	generator := newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}}, stub.discovery(t))
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	window := familyTestWindow(ctx, generator, settings)
	held := []MultiHopId{}
	for range 2 {
		client := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
		window.clients[client.ClientId()] = client
		held = append(held, client.Destination())
	}
	remembered := RequireMultiHopId(NewId())
	exit := recentExit{
		destination: remembered,
		stats:       DestinationStats{IpFamily: IpFamilyDualstack},
		lostTime:    time.Now(),
		reason:      "transport",
	}

	answers := window.lookupRecentExits(generator, []recentExit{exit}, nil, "quality")()
	if len(answers) != 1 || !answers[0].found {
		t.Fatalf("the remembered exit was not found: %+v", answers)
	}
	requests, _ := stub.recorded()
	if len(requests) != 1 {
		t.Fatalf("the lookup made %d requests, want 1", len(requests))
	}
	specs := []*ProviderSpec{}
	if err := json.Unmarshal(requests[0]["specs"], &specs); err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 || specs[0].ClientId == nil || *specs[0].ClientId != remembered.Tail() {
		t.Fatalf("the lookup asked for %+v, want the remembered exit by client id", specs)
	}
	heldTails := windowDestinationsTestSortedTails(held)
	if windowTails := windowDestinationsTestTails(t, requests[0], "window_destinations"); !slices.Equal(windowTails, heldTails) {
		t.Errorf("the lookup names window destinations %v, want the held exits %v", windowTails, heldTails)
	}
}

// Remembered exits are looked up all at once and come back in the same round,
// so each lookup also names the remembered exits before it: of two exits of
// one party, the platform answers only the first. Before, each lookup named
// only the window list, and both could come back.
func TestRememberedExitLookupsNameTheEarlierRememberedExits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stub := &windowDestinationsTestDiscovery{}
	generator := newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}}, stub.discovery(t))
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	window := familyTestWindow(ctx, generator, settings)
	client := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	window.clients[client.ClientId()] = client
	held := []MultiHopId{client.Destination()}
	exits := []recentExit{}
	for range 3 {
		exits = append(exits, recentExit{
			destination: RequireMultiHopId(NewId()),
			stats:       DestinationStats{IpFamily: IpFamilyDualstack},
			lostTime:    time.Now(),
			reason:      "transport",
		})
	}

	window.lookupRecentExits(generator, exits, nil, "quality")()
	requests, _ := stub.recorded()
	if len(requests) != len(exits) {
		t.Fatalf("the lookups made %d requests, want %d", len(requests), len(exits))
	}
	for _, request := range requests {
		specs := []*ProviderSpec{}
		if err := json.Unmarshal(request["specs"], &specs); err != nil {
			t.Fatal(err)
		}
		if len(specs) != 1 || specs[0].ClientId == nil {
			t.Fatalf("a lookup asked for %+v, want one exit by client id", specs)
		}
		index := slices.IndexFunc(exits, func(exit recentExit) bool {
			return exit.destination.Tail() == *specs[0].ClientId
		})
		if index < 0 {
			t.Fatalf("a lookup asked for %s, no remembered exit", *specs[0].ClientId)
		}
		named := append(slices.Clone(held), exits[0].destination, exits[1].destination, exits[2].destination)[:len(held)+index]
		want := windowDestinationsTestSortedTails(named)
		got := windowDestinationsTestTails(t, request, "window_destinations")
		slices.SortFunc(got, func(a Id, b Id) int {
			return a.Cmp(b)
		})
		if !slices.Equal(got, want) {
			t.Errorf("the lookup of remembered exit %d names %v, want the held exit and the %d remembered before it %v", index, got, index, want)
		}
	}
}

// A generator that embeds the api generator and lists its own exit, as a
// fixture with a fixed path does. It inherits the window discovery methods but
// answers the public ones itself.
type windowDestinationsTestWrapper struct {
	*ApiMultiClientGenerator
	destination MultiHopId

	stateLock sync.Mutex
	calls     int
}

func (self *windowDestinationsTestWrapper) NextDestinationsWithCapabilities(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls += 1
	return map[MultiHopId]DestinationStats{
		self.destination: {IpFamily: IpFamilyDualstack},
	}, false, nil
}

func (self *windowDestinationsTestWrapper) NextDestinationsWithCapabilitiesContext(ctx context.Context, count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.NextDestinationsWithCapabilities(count, excludeDestinations, rankMode, ipFamily, providerSelect)
}

func (self *windowDestinationsTestWrapper) callCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.calls
}

// A generator that embeds the api generator and answers discovery itself is
// asked through its own methods, which name no window, rather than around
// them through the window methods it inherits. Before, the window asked the
// embedded api generator, which went to the platform past the fixture's fixed
// path.
func TestDiscoveryAsksAWrappingGeneratorThroughItsOwnMethods(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stub := &windowDestinationsTestDiscovery{}
	wrapper := &windowDestinationsTestWrapper{
		ApiMultiClientGenerator: newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}}, stub.discovery(t)),
		destination:             RequireMultiHopId(NewId()),
	}
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	window := familyTestWindow(ctx, wrapper, settings)
	client := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	window.clients[client.ClientId()] = client

	listed, err := window.enumerateDestinations([]MultiHopId{client.Destination()}, false)
	if err != nil {
		t.Fatal(err)
	}
	if wrapper.callCount() == 0 {
		t.Errorf("the window did not ask the wrapping generator's own discovery")
	}
	if requests, _ := stub.recorded(); len(requests) != 0 {
		t.Errorf("the window went past the wrapping generator to the platform %d times", len(requests))
	}
	found := false
	for _, enumerated := range listed {
		if enumerated.destination == wrapper.destination {
			found = true
		}
	}
	if !found {
		t.Errorf("the window did not list the wrapping generator's exit: %v", listed)
	}
}

// The platform of a country where one operator runs every provider. As the
// payout rule does, it answers none of the operator's exits to a request that
// names one of them as the window's, and otherwise the next of them it has not
// answered yet. It records each request's window list, as last hops.
type windowCandidatesTestOperator struct {
	exits []MultiHopId

	stateLock sync.Mutex
	answered  map[MultiHopId]bool
	windows   [][]Id
}

func newWindowCandidatesTestOperator(exitCount int) *windowCandidatesTestOperator {
	operator := &windowCandidatesTestOperator{answered: map[MultiHopId]bool{}}
	for range exitCount {
		operator.exits = append(operator.exits, RequireMultiHopId(NewId()))
	}
	return operator
}

func (self *windowCandidatesTestOperator) discovery() NetworkProviderDiscovery {
	return localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
		names := func(destinations [][]Id, exit MultiHopId) bool {
			return slices.ContainsFunc(destinations, func(ids []Id) bool {
				return slices.Equal(ids, exit.Ids())
			})
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		window := []Id{}
		for _, destination := range args.WindowDestinations {
			window = append(window, destination[len(destination)-1])
		}
		self.windows = append(self.windows, window)
		providers := []*FindProvidersProvider{}
		if !slices.ContainsFunc(self.exits, func(exit MultiHopId) bool {
			return names(args.WindowDestinations, exit)
		}) {
			for _, exit := range self.exits {
				if !self.answered[exit] && !names(args.ExcludeDestinations, exit) {
					self.answered[exit] = true
					providers = append(providers, &FindProvidersProvider{
						ClientId:                exit.Tail(),
						IpFamily:                IpFamilyDualstack,
						EstimatedBytesPerSecond: 1024,
					})
					break
				}
			}
		}
		return &FindProviders2Result{Providers: providers}, nil
	})
}

func (self *windowCandidatesTestOperator) recordedWindows() [][]Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.windows)
}

// The candidate the window's enumerator is offering now, or nil.
func windowCandidatesTestOffered(window *multiClientWindow) *multiClientChannelArgs {
	select {
	case args := <-window.clientChannelArgs:
		return args
	default:
		return nil
	}
}

// In a country one operator dominates, the platform answers at most one of
// its exits across a request's window list and the answer. A discovery round
// answers the operator's first exit, which the expansion takes (here the test
// takes it, and holds it as a pass does while the exit's initial ping is out),
// and the pass asks for its next candidate before the first is admitted or
// dropped. The next round must name the first exit as the window's, so it is
// not answered the operator's second, which would be admitted beside the
// first. Before, a round named only the exits the window held.
func TestDiscoveryRoundNamesTheCandidatesStillBeingEvaluated(t *testing.T) {
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		operator := newWindowCandidatesTestOperator(2)
		fixture := newDiscoveryIdentityReuseFixture(t, ctx, func(settings *ApiMultiClientGeneratorSettings) {
			settings.ProviderDiscovery = operator.discovery()
		})
		window := outcomeTestWindow(ctx, newRecordingLogger())
		window.cancel = cancel
		window.generator = fixture.generator
		window.windowSizeLimit = 1
		window.clientChannelArgs = make(chan *multiClientChannelArgs)
		window.contractStatusCallbacks = NewCallbackList[*contractStatusCallbackWorker]()
		window.budgetFailThrottle = newLogThrottle(window.settings.EvaluationFailureLogInterval)
		window.backendDegradedForTest = func() bool { return false }

		enumerateDone := make(chan struct{})
		go func() {
			defer close(enumerateDone)
			window.randomEnumerateClientArgs()
		}()
		taken := []*multiClientChannelArgs{}
		defer func() {
			for _, args := range taken {
				fixture.generator.RemoveClientArgs(&args.MultiClientGeneratorClientArgs)
			}
			cancel()
			<-enumerateDone
			if err := fixture.generator.CloseAndWait(t.Context()); err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
			synctest.Wait()
		}()

		synctest.Wait()
		first := windowCandidatesTestOffered(window)
		if first == nil {
			t.Fatal("the first round handed out no candidate")
		}
		taken = append(taken, first)
		if first.Destination != operator.exits[0] {
			t.Fatalf("the first round handed out %s, want the operator's first exit %s", first.Destination, operator.exits[0])
		}
		roundOneRequestCount := len(operator.recordedWindows())

		// the pass asks for its next candidate, as it does for each one it
		// builds, while the first is still being evaluated
		window.generatorMonitor.NotifyAll()
		synctest.Wait()
		windows := operator.recordedWindows()
		if len(windows) <= roundOneRequestCount {
			t.Fatal("the second round asked the platform nothing")
		}
		for i, requestWindow := range windows[roundOneRequestCount:] {
			if !slices.Contains(requestWindow, first.Destination.Tail()) {
				t.Errorf("request %d of the second round names window destinations %v, want the candidate %s still being evaluated", i, requestWindow, first.Destination.Tail())
			}
		}
		if second := windowCandidatesTestOffered(window); second != nil {
			taken = append(taken, second)
			t.Errorf("the second round handed out %s, the operator's second exit, while its first was still being evaluated", second.Destination)
		}
	})
}

// The window names a candidate in its window list from its hand-out until
// it is admitted, when the window names it as an exit it holds, or dropped:
// its initial ping times out, the pass ends, or the evaluation is canceled.
// No name outlives the candidate. Before, the list named only the exits the
// window held, so a candidate whose ping was out was not named at all.
func TestWindowListNamesACandidateUntilItIsAdmittedOrDropped(t *testing.T) {
	for _, outcome := range []string{"admitted", "ping timed out", "pass ended", "evaluation canceled"} {
		t.Run(outcome, func(t *testing.T) {
			fixture := newMultiClientExpandLifecycleFixture(t)
			window := fixture.window
			expirePing := make(chan struct{})
			window.expireExpandPingForTest = expirePing
			expirePass := make(chan struct{})
			window.expireExpandPassForTest = expirePass
			// the fixture queues its one candidate; hand it out as the
			// enumerator does
			args := <-window.clientChannelArgs
			if !window.offerPassCandidate(nil, args, time.Now().Add(time.Minute)) {
				t.Fatal("the candidate was not handed out")
			}

			expandDone := fixture.start()
			fixture.wait(t, "held initial-ping result", fixture.pingResultEntered)
			if got := window.windowListDestinations(); !slices.Equal(got, []MultiHopId{args.Destination}) {
				t.Fatalf("while its initial ping is out the window list is %v, want the candidate %s", got, args.Destination)
			}

			admittedCount := 0
			switch outcome {
			case "admitted":
				fixture.releasePing()
				fixture.wait(t, "healthy initial-ping callback", fixture.pingResultDone)
				admittedCount = 1
			case "ping timed out":
				fixture.send(t, "initial-ping timeout", expirePing)
			case "pass ended":
				fixture.send(t, "terminal pass deadline", expirePass)
			case "evaluation canceled":
				fixture.cancelEvaluation()
			}
			if got := fixture.result(t, expandDone); got != admittedCount {
				t.Fatalf("the pass admitted %d, want %d", got, admittedCount)
			}
			want := []MultiHopId{}
			if admittedCount == 1 {
				want = append(want, args.Destination)
			}
			if got := window.windowListDestinations(); !slices.Equal(got, want) {
				t.Fatalf("after the pass the window list is %v, want %v", got, want)
			}
			if admittedCount == 1 {
				// the exit leaves the window, and nothing names it any more
				window.stateLock.Lock()
				clear(window.clients)
				window.stateLock.Unlock()
				if got := window.windowListDestinations(); len(got) != 0 {
					t.Fatalf("after the admitted exit left, the window list is %v, want none", got)
				}
			}
		})
	}
}

// A candidate the pass drops unbuilt, here a minted handoff for a discovery
// demand slot that is no longer current, loses its name when the pass goes
// back for its next candidate, not when the pass ends, so the platform may
// answer its party again while the pass evaluates the next one.
func TestWindowListEndsAnUnbuiltCandidatesNameWhenThePassMovesOn(t *testing.T) {
	fixture := newMultiClientExpandLifecycleFixture(t)
	window := fixture.window
	ordinary := <-window.clientChannelArgs
	window.clientChannelArgs = make(chan *multiClientChannelArgs)
	generator := window.generator.(*multiClientExpandLifecycleGenerator).TestMultiClientGenerator
	staleClientArgs, err := generator.NewClientArgs()
	if err != nil {
		t.Fatal(err)
	}
	stale := &multiClientChannelArgs{
		MultiClientGeneratorClientArgs: *staleClientArgs,
		Destination:                    RequireMultiHopId(NewId()),
		discoveryDemandOwner:           &multiClientEvaluationOwner{},
		discoveryDemandSlot:            1,
	}
	// named at their hand-out, as offerPassCandidate names them
	stale.candidateName = window.nameCandidate(stale.Destination)
	ordinary.candidateName = window.nameCandidate(ordinary.Destination)

	expandDone := fixture.start()
	// the handoff is unbuffered: the second send completes only once the
	// pass, having dropped the first, waits for its next candidate
	for _, args := range []*multiClientChannelArgs{stale, ordinary} {
		select {
		case window.clientChannelArgs <- args:
		case <-fixture.waitCtx.Done():
			t.Fatalf("hand out %s: %v", args.Destination, fixture.waitCtx.Err())
		}
	}
	fixture.wait(t, "held initial-ping result", fixture.pingResultEntered)
	if got := window.windowListDestinations(); !slices.Equal(got, []MultiHopId{ordinary.Destination}) {
		t.Fatalf("while the pass evaluates its next candidate the window list is %v, want only that candidate %s", got, ordinary.Destination)
	}
	fixture.releasePing()
	if got := fixture.result(t, expandDone); got != 1 {
		t.Fatalf("the pass admitted %d, want 1", got)
	}
	if got := window.windowListDestinations(); !slices.Equal(got, []MultiHopId{ordinary.Destination}) {
		t.Fatalf("after the pass the window list is %v, want the admitted exit %s", got, ordinary.Destination)
	}
}

// Two candidates for one destination name it once, until both are admitted
// or dropped, and ending a name twice ends it once. The held exits come first
// in the window list, a candidate it holds is not named twice, and the list
// is in id order within each part.
func TestWindowListNamesEachCandidateDestinationOnceUntilAllEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	window := familyTestWindow(ctx, nil, settings)
	held := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	window.clients[held.ClientId()] = held

	destinations := []MultiHopId{RequireMultiHopId(NewId()), RequireMultiHopId(NewId())}
	slices.SortFunc(destinations, compareMultiHopIds)
	first := window.nameCandidate(destinations[1])
	second := window.nameCandidate(destinations[1])
	other := window.nameCandidate(destinations[0])
	again := window.nameCandidate(held.Destination())
	want := []MultiHopId{held.Destination(), destinations[0], destinations[1]}
	if got := window.windowListDestinations(); !slices.Equal(got, want) {
		t.Fatalf("the window list is %v, want the held exit then the candidates in id order %v", got, want)
	}

	first.release()
	first.release()
	if got := window.windowListDestinations(); !slices.Equal(got, want) {
		t.Fatalf("with one of its two candidates ended, the window list is %v, want %v", got, want)
	}
	second.release()
	other.release()
	again.release()
	want = []MultiHopId{held.Destination()}
	if got := window.windowListDestinations(); !slices.Equal(got, want) {
		t.Fatalf("with every candidate ended, the window list is %v, want only the held exit %v", got, want)
	}
}

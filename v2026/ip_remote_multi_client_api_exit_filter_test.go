package connect

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// An api generator whose find-providers2 requests go to a local discovery that
// records each request and answers with answer(request).
type exitFilterDiscoveryFixture struct {
	generator *ApiMultiClientGenerator

	stateLock    sync.Mutex
	requests     []FindProviders2Args
	observations []ExitFilterObservation
}

func newExitFilterDiscoveryFixture(
	t *testing.T,
	answer func(*FindProviders2Args) *FindProviders2Result,
) *exitFilterDiscoveryFixture {
	t.Helper()
	fixture := &exitFilterDiscoveryFixture{}
	discovery := localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
		func() {
			fixture.stateLock.Lock()
			defer fixture.stateLock.Unlock()
			fixture.requests = append(fixture.requests, *args)
		}()
		return answer(args), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	fixture.generator = newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}}, discovery)
	fixture.generator.SetExitFilterObserver(func(observation ExitFilterObservation) {
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		fixture.observations = append(fixture.observations, observation)
	})
	return fixture
}

func (self *exitFilterDiscoveryFixture) take() ([]FindProviders2Args, []ExitFilterObservation) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	requests, observations := self.requests, self.observations
	self.requests, self.observations = nil, nil
	return requests, observations
}

func testingFoundProvider() *FindProvidersProvider {
	return &FindProvidersProvider{ClientId: NewId()}
}

// Every request the generator makes, a window's discovery and a named redial
// alike, carries the exit class and the carrier while they are set, and only
// then; a request without the filter is sent as it was built.
func TestApiGeneratorExitFilterRidesEveryRequest(t *testing.T) {
	fixture := newExitFilterDiscoveryFixture(t, func(args *FindProviders2Args) *FindProviders2Result {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{testingFoundProvider()}, Carrier: args.Carrier}
	})
	ask := func() {
		if _, err := fixture.generator.NextDestinations(2, nil, "quality"); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.generator.NextDestinationsForClientId(NewId(), nil, "quality"); err != nil {
			t.Fatal(err)
		}
	}

	ask()
	requests, observations := fixture.take()
	if len(requests) != 2 || len(observations) != 0 {
		t.Fatalf("unfiltered: %d requests, %d observations", len(requests), len(observations))
	}
	for _, request := range requests {
		if request.ExitClass != "" || request.Carrier != "" {
			t.Fatalf("an unfiltered request asked for %q %q", request.ExitClass, request.Carrier)
		}
	}

	filter := ExitFilter{ExitClass: ExitClassResidential, Carrier: "carrier-a"}
	fixture.generator.SetExitFilter(filter)
	if fixture.generator.ExitFilter() != filter {
		t.Fatal("the filter did not read back")
	}
	ask()
	requests, observations = fixture.take()
	if len(requests) != 2 {
		t.Fatalf("filtered: %d requests", len(requests))
	}
	for _, request := range requests {
		if request.ExitClass != ExitClassResidential || request.Carrier != "carrier-a" {
			t.Fatalf("a filtered request asked for %q %q", request.ExitClass, request.Carrier)
		}
	}
	for _, observation := range observations {
		if observation.Filter != filter || observation.UpgradeRequired || observation.NoProviders || observation.CarrierIgnored {
			t.Fatalf("a served request observed %+v", observation)
		}
	}

	fixture.generator.SetExitFilter(ExitFilter{})
	ask()
	requests, _ = fixture.take()
	if slices.ContainsFunc(requests, func(request FindProviders2Args) bool { return request.ExitClass != "" || request.Carrier != "" }) {
		t.Fatal("a cleared filter still rode a request")
	}
}

// The observer hears a refusal for UR Pro, a discovery that found no provider,
// and a carrier the server did not echo; a named request answered empty is not
// "no providers", and a filter-free request is not observed.
func TestApiGeneratorExitFilterObservesTheAnswers(t *testing.T) {
	var answer func(*FindProviders2Args) *FindProviders2Result
	fixture := newExitFilterDiscoveryFixture(t, func(args *FindProviders2Args) *FindProviders2Result {
		return answer(args)
	})
	fixture.generator.SetExitFilter(ExitFilter{ExitClass: ExitClassResidential, Carrier: "carrier-a"})
	cases := []struct {
		name   string
		answer func(*FindProviders2Args) *FindProviders2Result
		named  bool
		want   ExitFilterObservation
	}{
		{
			name: "refused",
			answer: func(*FindProviders2Args) *FindProviders2Result {
				return &FindProviders2Result{Providers: []*FindProvidersProvider{}, Error: &FindProviders2Error{UpgradeRequired: true, Message: "pro"}}
			},
			want: ExitFilterObservation{UpgradeRequired: true},
		},
		{
			name: "no residential supply",
			answer: func(args *FindProviders2Args) *FindProviders2Result {
				return &FindProviders2Result{Providers: []*FindProvidersProvider{}, Carrier: args.Carrier}
			},
			want: ExitFilterObservation{NoProviders: true},
		},
		{
			name: "a named provider answered empty",
			answer: func(args *FindProviders2Args) *FindProviders2Result {
				return &FindProviders2Result{Providers: []*FindProvidersProvider{}, Carrier: args.Carrier}
			},
			named: true,
			want:  ExitFilterObservation{},
		},
		{
			name: "a server before the carrier filter",
			answer: func(*FindProviders2Args) *FindProviders2Result {
				return &FindProviders2Result{Providers: []*FindProvidersProvider{testingFoundProvider()}}
			},
			want: ExitFilterObservation{CarrierIgnored: true},
		},
		{
			name: "served",
			answer: func(args *FindProviders2Args) *FindProviders2Result {
				return &FindProviders2Result{Providers: []*FindProvidersProvider{testingFoundProvider()}, Carrier: args.Carrier}
			},
			want: ExitFilterObservation{},
		},
	}
	for _, c := range cases {
		answer = c.answer
		var err error
		if c.named {
			_, err = fixture.generator.NextDestinationsForClientId(NewId(), nil, "quality")
		} else {
			_, err = fixture.generator.NextDestinations(2, nil, "quality")
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, observations := fixture.take()
		if len(observations) != 1 {
			t.Fatalf("%s: %d observations", c.name, len(observations))
		}
		observation := observations[0]
		observation.Filter = ExitFilter{}
		if observation != c.want {
			t.Fatalf("%s: observed %+v, want %+v", c.name, observation, c.want)
		}
	}

	// a request built with no filter of the generator's own is not observed,
	// even with a class a discovery beneath set itself
	fixture.generator.SetExitFilter(ExitFilter{})
	answer = func(*FindProviders2Args) *FindProviders2Result {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{}}
	}
	if _, err := fixture.generator.NextDestinations(2, nil, "quality"); err != nil {
		t.Fatal(err)
	}
	if _, observations := fixture.take(); len(observations) != 0 {
		t.Fatalf("an unfiltered request was observed: %+v", observations)
	}
}

// The user drops a filter that no provider on offer meets. The window asks at
// once without it, whether it searches, with the old filter's empty answer in
// hand, or waits out the backoff of its empty searches.
func TestExitFilterChangeAsksAtOnce(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, searching := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			// what the generator's filter leaves out, it does not list
			var generator *nearbyTestGenerator
			harness := newReraceHarnessFormingExits(t, []reraceExitSpec{
				{name: "filtered", tier: 0},
			}, exitStallWindowSettings(2, nil), func(inner *reraceGenerator) MultiClientGenerator {
				generator = newNearbyTestGenerator(inner, "filtered")
				generator.setStrict(true)
				return generator
			}, nil, 0)
			window := harness.multiClient.windows[WindowTypeQuality]
			if searching {
				select {
				case <-generator.listed:
				case <-time.After(time.Minute):
					t.Fatal("the window never searched")
				}
				synctest.Wait()
			} else {
				deadline := time.Now().Add(time.Minute)
				for deferred := false; !deferred; _, deferred = window.discoveryExpandDeferral(time.Now()) {
					if deadline.Before(time.Now()) {
						t.Fatal("an empty search did not put the next one off")
					}
					harness.sleep(time.Second)
				}
				// by a minute at least
				for range 8 {
					window.noteDiscoveryExpandUnproductive(time.Now())
				}
			}
			requireStrictLocationExit(t, harness, "filtered", nil)

			generator.setStrict(false)
			harness.multiClient.SyncExitFilter()
			harness.sleep(5 * time.Second)
			if exitStallChannel(harness, "filtered") == nil {
				t.Fatalf("searching %t: the window did not ask at once without the filter", searching)
			}
		})
	}
}

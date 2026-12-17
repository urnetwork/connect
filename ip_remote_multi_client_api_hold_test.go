package connect

import (
	"context"
	"sync"
	"testing"
)

// A held generator gives no destination, named or discovered, and asks the
// platform nothing; released, it gives both again.
func TestApiGeneratorDestinationHoldGivesNothing(t *testing.T) {
	var stateLock sync.Mutex
	requestCount := 0
	discovery := localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
		stateLock.Lock()
		defer stateLock.Unlock()
		requestCount += 1
		return &FindProviders2Result{Providers: []*FindProvidersProvider{testingFoundProvider()}}, nil
	})
	requests := func() int {
		stateLock.Lock()
		defer stateLock.Unlock()
		count := requestCount
		requestCount = 0
		return count
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	named := NewId()
	generator := newPostQuantumDiscoveryGenerator(t, ctx, []*ProviderSpec{{BestAvailable: true}, {ClientId: &named}}, discovery)

	generator.SetDestinationHold(true)
	if !generator.DestinationHold() {
		t.Fatal("the hold did not take")
	}
	destinations, err := generator.NextDestinations(4, nil, "quality")
	if err != nil || len(destinations) != 0 {
		t.Fatalf("held: %d destinations, %v", len(destinations), err)
	}
	destinations, err = generator.NextDestinationsForClientId(NewId(), nil, "quality")
	if err != nil || len(destinations) != 0 {
		t.Fatalf("held named redial: %d destinations, %v", len(destinations), err)
	}
	destinations, err = generator.NextDestinationsForSpecs([]*ProviderSpec{{BestAvailable: true}}, 2, nil, "quality")
	if err != nil || len(destinations) != 0 {
		t.Fatalf("held backup: %d destinations, %v", len(destinations), err)
	}
	if count := requests(); count != 0 {
		t.Fatalf("a held generator made %d requests", count)
	}

	generator.SetDestinationHold(false)
	destinations, err = generator.NextDestinations(4, nil, "quality")
	if err != nil {
		t.Fatal(err)
	}
	namedDestination, _ := NewMultiHopId(named)
	if _, ok := destinations[namedDestination]; !ok || len(destinations) != 2 {
		t.Fatalf("released: %d destinations, named %t", len(destinations), ok)
	}
	if count := requests(); count == 0 {
		t.Fatal("a released generator did not discover")
	}
}

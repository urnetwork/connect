package connect

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The test providers with the public exclusion only
// (MultiClientGeneratorExcluder), as every generator outside this package
// has: it cannot have this package's multiClientGeneratorExclusions. An
// excluded provider is listed no more; each client the window builds is
// announced on built with its provider's client id; and while a hold is set
// (holdMints), each identity minted waits, announced on minting with its
// provider's client id, until the hold is released.
type removedProviderPublicGenerator struct {
	*reraceGenerator
	built   chan Id
	minting chan Id

	stateLock sync.Mutex
	excluded  map[Id]bool
	// closed when the hold is released; nil without one
	mintHold chan struct{}
}

// The test providers of inner, with no exclusion and no hold yet.
func newRemovedProviderPublicGenerator(inner *reraceGenerator) *removedProviderPublicGenerator {
	return &removedProviderPublicGenerator{
		reraceGenerator: inner,
		built:           make(chan Id, 64),
		minting:         make(chan Id, 64),
		excluded:        map[Id]bool{},
	}
}

// Implements MultiClientGeneratorExcluder.
func (self *removedProviderPublicGenerator) ExcludeClientId(clientId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.excluded[clientId] = true
}

// Holds every identity minted from now on until the returned release is
// called.
func (self *removedProviderPublicGenerator) holdMints() (release func()) {
	released := make(chan struct{})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.mintHold = released
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.mintHold = nil
		close(released)
	}
}

// Leaves out the excluded destinations of a listing, any hop excluded.
func (self *removedProviderPublicGenerator) filter(destinations map[MultiHopId]DestinationStats) map[MultiHopId]DestinationStats {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for destination := range destinations {
		for _, clientId := range destination.Ids() {
			if self.excluded[clientId] {
				delete(destinations, destination)
				break
			}
		}
	}
	return destinations
}

// The test providers' listing, less the excluded ones.
func (self *removedProviderPublicGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	destinations, err := self.reraceGenerator.NextDestinations(count, excludeDestinations, rankMode)
	return self.filter(destinations), err
}

// The test providers' family listing, less the excluded ones.
func (self *removedProviderPublicGenerator) NextDestinationsWithIpFamily(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	destinations, err := self.reraceGenerator.NextDestinationsWithIpFamily(count, excludeDestinations, rankMode, ipFamily)
	return self.filter(destinations), err
}

// Mints the test identity once any hold is released. A listed destination is
// minted whatever was excluded since, as the platform mints an identity for a
// destination it was asked for.
func (self *removedProviderPublicGenerator) NewClientArgsForDestination(destination MultiHopId) (*MultiClientGeneratorClientArgs, error) {
	self.stateLock.Lock()
	released := self.mintHold
	self.stateLock.Unlock()
	if released != nil {
		self.minting <- destination.Tail()
		<-released
	}
	return self.reraceGenerator.NewClientArgsForDestination(destination)
}

// Builds the test client, and announces its provider on built.
func (self *removedProviderPublicGenerator) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, clientSettings *ClientSettings) (*Client, error) {
	self.reraceGenerator.mutex.Lock()
	exit := self.reraceGenerator.clientExits[args.ClientId]
	self.reraceGenerator.mutex.Unlock()
	client, err := self.reraceGenerator.NewClient(ctx, args, clientSettings)
	if err == nil && exit != nil {
		select {
		case self.built <- exit.provider.ClientId():
		default:
		}
	}
	return client, err
}

// The sdk's TestUserRemovalOfTheFixedExitIsNotOffline failed 1 run in 200 to
// 400: the window listed the provider twice while it formed, installed the
// first candidate, and the user removed the provider before the expansion
// took the second. RemoveProvider excluded the provider and cancelled the
// installed client, but the window refused a candidate listed before the
// removal only through multiClientGeneratorExclusions, which no generator
// outside this package can have, so the second candidate was evaluated and
// installed and the removed provider was back. The window keeps the user's
// removals itself now. Here the identity of the provider's candidate is
// minted after the removal from a listing made before it.
func TestProviderRemovedBetweenItsListingAndItsCandidateIsNeverInstalled(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var generator *removedProviderPublicGenerator
		harness := newReraceHarnessWithGenerator(t, []reraceExitSpec{
			{name: "kept", tier: 1},
		}, exitStallWindowSettings(2, nil), func(inner *reraceGenerator) MultiClientGenerator {
			generator = newRemovedProviderPublicGenerator(inner)
			return generator
		})
		// the kept provider is in the window, so the next identity minted is
		// the new provider's
		release := generator.holdMints()
		removed := harness.addExit(reraceExitSpec{name: "removed", tier: 0})
		removedId := removed.provider.ClientId()

		// the window lists the provider, and its identity waits to be minted
		select {
		case clientId := <-generator.minting:
			AssertEqual(t, clientId, removedId)
		case <-time.After(2 * time.Minute):
			t.Fatal("the window never listed the provider")
		}

		// the user removes the provider, then the listing's candidate goes on
		harness.multiClient.RemoveProvider(removedId)
		release()
		harness.sleep(time.Second)
		if exitStallChannel(harness, "removed") != nil {
			t.Fatal("the removed provider was installed from a listing made before its removal")
		}
		harness.sleep(time.Minute)
		if exitStallChannel(harness, "removed") != nil {
			t.Fatal("the removed provider was installed later")
		}
		if exitStallChannel(harness, "kept") == nil {
			t.Fatal("the kept provider left its window")
		}
	})
}

// TestProviderRemovedWhileItsCandidateIsEvaluatedIsNeverInstalled with a
// generator outside this package: the provider's candidate is already being
// evaluated when the user removes it, and the install must find the removal
// without the generator's help.
func TestProviderRemovedWhileItsCandidateIsEvaluatedIsNeverInstalledWithAnyGenerator(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var generator *removedProviderPublicGenerator
		harness := newReraceHarnessWithGenerator(t, []reraceExitSpec{
			{name: "kept", tier: 1},
		}, exitStallWindowSettings(2, nil), func(inner *reraceGenerator) MultiClientGenerator {
			generator = newRemovedProviderPublicGenerator(inner)
			return generator
		})
		hold := newReraceProviderHold()
		hold.set(true)
		t.Cleanup(func() { hold.set(false) })
		removed := harness.addExit(reraceExitSpec{name: "removed", tier: 0, providerHold: hold})

		// the window builds a candidate for the provider, whose evaluation
		// ping waits on the held provider
		removedId := removed.provider.ClientId()
		watchdog := time.After(2 * time.Minute)
		for building := true; building; {
			select {
			case clientId := <-generator.built:
				building = clientId != removedId
			case <-watchdog:
				t.Fatal("the window never built a candidate for the provider")
			}
		}
		synctest.Wait()
		AssertEqual(t, exitStallChannel(harness, "removed"), (*multiClientChannel)(nil))

		// the user removes the provider mid-evaluation, then its answer lands
		harness.multiClient.RemoveProvider(removedId)
		hold.set(false)
		harness.sleep(time.Second)
		if exitStallChannel(harness, "removed") != nil {
			t.Fatal("the removed provider was installed after its evaluation")
		}
		harness.sleep(time.Minute)
		if exitStallChannel(harness, "removed") != nil {
			t.Fatal("the removed provider was installed later")
		}
		if exitStallChannel(harness, "kept") == nil {
			t.Fatal("the kept provider left its window")
		}
	})
}

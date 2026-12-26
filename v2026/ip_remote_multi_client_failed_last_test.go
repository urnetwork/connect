package connect

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A window tries a provider that failed after all it is offered that have not
// (ip_remote_multi_client_failed_last.go), through a live window in virtual
// time, as in ip_remote_multi_client_sticky_named_test.go.

// The in-process network behind a platform that labels its providers' ip
// families. A dead provider is offered and answers nothing. While the device's
// own network is down, a window client reaches nothing. Safe for concurrent use.
type failedLastTestNetwork struct {
	*stickyNamedTestNetwork

	familyLock sync.Mutex
	dualstack  map[Id]bool
	dead       map[Id]bool
	// the providers of the place a request for a place asks for
	placeIds []Id
	down     bool
	// the window clients made while the network was down
	unreached map[*Client]bool
	// how many of the next window clients the platform does not set up
	setupFailureCount int
}

func newFailedLastTestNetwork(network *stickyNamedTestNetwork) *failedLastTestNetwork {
	return &failedLastTestNetwork{
		stickyNamedTestNetwork: network,
		dualstack:              map[Id]bool{},
		dead:                   map[Id]bool{},
		unreached:              map[*Client]bool{},
	}
}

func (self *failedLastTestNetwork) add(dualstack bool, dead bool) Id {
	providerId := self.addProvider(true)
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	self.dualstack[providerId] = dualstack
	self.dead[providerId] = dead
	return providerId
}

// From here on the provider answers nothing, the window clients it has
// included, and stays offered.
func (self *failedLastTestNetwork) silence(providerId Id) {
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.dead[providerId] = true
	for _, kills := range self.kills {
		// none for a window client older than the provider
		if kill := kills[providerId]; kill != nil {
			kill()
		}
	}
}

// From here on the provider answers the window clients made for it.
func (self *failedLastTestNetwork) revive(providerId Id) {
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	self.dead[providerId] = false
}

// From here on the provider is answered by name and in no listing.
func (self *failedLastTestNetwork) listByNameOnly(providerId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.discoveredIds = slices.DeleteFunc(self.discoveredIds, func(discoveredId Id) bool {
		return discoveredId == providerId
	})
}

// The device's own network ends, or is back, for the window clients made from
// here on.
func (self *failedLastTestNetwork) setDown(down bool) {
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	self.down = down
}

// The platform does not set up the next count window clients.
func (self *failedLastTestNetwork) failSetups(count int) {
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	self.setupFailureCount = count
}

func (self *failedLastTestNetwork) takeSetupFailure() bool {
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	if self.setupFailureCount == 0 {
		return false
	}
	self.setupFailureCount -= 1
	return true
}

// Implements MultiClientGeneratorCarrierWitness.
func (self *failedLastTestNetwork) ClientMayHaveConnected(client *Client) bool {
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	return !self.unreached[client]
}

func (self *failedLastTestNetwork) label(destinations map[MultiHopId]DestinationStats, ipFamily IpFamilyFilter) map[MultiHopId]DestinationStats {
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	labelled := map[MultiHopId]DestinationStats{}
	for destination, stats := range destinations {
		stats.IpFamily = IpFamilyV4Only
		if self.dualstack[destination.Tail()] {
			stats.IpFamily = IpFamilyDualstack
		} else if ipFamily == IpFamilyFilterV6Capable {
			continue
		}
		labelled[destination] = stats
	}
	return labelled
}

// Implements MultiClientGeneratorWithCapabilities, as a platform that reads
// the selectors.
func (self *failedLastTestNetwork) NextDestinationsWithCapabilities(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	destinations, err := self.NextDestinations(count, excludeDestinations, rankMode)
	return self.label(destinations, ipFamily), true, err
}

func (self *failedLastTestNetwork) NextDestinationsWithCapabilitiesContext(ctx context.Context, count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.NextDestinationsWithCapabilities(count, excludeDestinations, rankMode, ipFamily, providerSelect)
}

func (self *failedLastTestNetwork) NextDestinationsForClientIdWithCapabilities(clientId Id, excludeDestinations []MultiHopId, rankMode string, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	destinations, err := self.NextDestinationsForClientId(clientId, excludeDestinations, rankMode)
	return self.label(destinations, IpFamilyFilterV4Capable), true, err
}

// Implements MultiClientGeneratorWithSpecs, with one place.
func (self *failedLastTestNetwork) NextDestinationsForSpecs(specs []*ProviderSpec, count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	time.Sleep(stickyNamedTestDiscoverDelay)
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	destinations := map[MultiHopId]DestinationStats{}
	for _, providerId := range self.placeIds {
		if destination := RequireMultiHopId(providerId); !slices.Contains(excludeDestinations, destination) {
			destinations[destination] = DestinationStats{IpFamily: IpFamilyV4Only}
		}
	}
	return destinations, nil
}

func (self *failedLastTestNetwork) SelectorMode() (selectorMode bool, known bool) {
	return true, true
}

func (self *failedLastTestNetwork) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, clientSettings *ClientSettings) (*Client, error) {
	if self.takeSetupFailure() {
		return nil, &multiClientSetupError{err: context.DeadlineExceeded}
	}
	client, err := self.stickyNamedTestNetwork.NewClient(ctx, args, clientSettings)
	self.familyLock.Lock()
	defer self.familyLock.Unlock()
	if self.down {
		self.unreached[client] = true
		self.cutWindowClient(args.ClientId)
		return client, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for providerId, dead := range self.dead {
		if dead {
			self.kills[args.ClientId][providerId]()
		}
	}
	return client, err
}

// A connection under Fixed IP, and what its window tried.
type failedLastTestCase struct {
	name       string
	windowType WindowType
	phone      bool
}

var failedLastTestCases = []failedLastTestCase{
	{"web on a phone", WindowTypeQuality, true},
	{"streaming on a phone", WindowTypeSpeed, true},
	{"web", WindowTypeQuality, false},
	{"streaming", WindowTypeSpeed, false},
}

func failedLastTestRun(t *testing.T, tests []failedLastTestCase, body func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork)) {
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stickyNamedTestBubble(t, func(t *testing.T, network *stickyNamedTestNetwork) {
				body(t, test, newFailedLastTestNetwork(network))
			})
		})
	}
}

// The window of a connection, and the window clients it tried.
type failedLastTestWindow struct {
	*multiClientWindow
	multi *RemoteUserNatMultiClient
	seen  map[Id]bool
}

// Connects under Fixed IP and waits for the window's exit (awaitExit). The
// connection closes with the test.
func (self failedLastTestCase) connect(t *testing.T, network *failedLastTestNetwork, bound time.Duration, tried func(providerIds []Id)) (providerIds []Id, exit Id, window *failedLastTestWindow) {
	t.Helper()
	return self.connectWithProfile(t, network, fixedIpTestProfile(self.windowType), bound, tried)
}

// The same with a provider as Fixed IP's backup.
func (self failedLastTestCase) connectWithBackup(t *testing.T, network *failedLastTestNetwork, backup Id) (exit Id, window *failedLastTestWindow) {
	t.Helper()
	profile := fixedIpTestProfile(self.windowType)
	profile.FixedIpBackup = &ProviderSpec{ClientId: &backup}
	_, exit, window = self.connectWithProfile(t, network, profile, time.Minute, nil)
	return
}

func (self failedLastTestCase) connectWithProfile(t *testing.T, network *failedLastTestNetwork, profile *PerformanceProfile, bound time.Duration, tried func(providerIds []Id)) (providerIds []Id, exit Id, window *failedLastTestWindow) {
	t.Helper()
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	settings.DefaultPerformanceProfile = profile
	if self.phone {
		// as a phone's windows are set, whose passes ask for one candidate
		settings.StrictWindowSizeHardMax = true
		settings.StrictWindowHandover = true
		settings.EvaluationPoolMultiple = 1
	}
	multi := NewRemoteUserNatMultiClient(network.ctx, network, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, protocol.ProvideMode_Network, settings)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := multi.CloseAndWait(ctx); err != nil {
			t.Errorf("multi client close: %v", err)
		}
		// the platform calls the close left behind end on their own
		time.Sleep(time.Second)
	})
	window = &failedLastTestWindow{multiClientWindow: multi.windows[self.windowType], multi: multi, seen: map[Id]bool{}}
	providerIds, exit = window.awaitExit(t, bound, tried)
	return
}

// Polls until the window has its exit, within bound. Calls tried with the
// providers the window tried since the call, once each attempt, in order.
// Returns all of them and the exit's provider.
func (self *failedLastTestWindow) awaitExit(t *testing.T, bound time.Duration, tried func(providerIds []Id)) (providerIds []Id, exit Id) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		synctest.Wait()
		_, providerEvents := self.multi.Monitor().Events()
		for windowClientId, providerEvent := range providerEvents {
			if self.seen[windowClientId] || providerEvent.EgressClientId == (Id{}) {
				continue
			}
			self.seen[windowClientId] = true
			providerIds = append(providerIds, providerEvent.EgressClientId)
			if tried != nil {
				tried(providerIds)
			}
		}
		for _, client := range self.unorderedClients() {
			return providerIds, client.Destination().Tail()
		}
		if bound < time.Since(start) {
			t.Fatalf("no exit within %s, after %d attempts at %d providers", bound, len(providerIds), len(failedLastTestDistinct(providerIds)))
		}
	}
}

// Waits until the window lost its exit.
func (self *failedLastTestWindow) awaitLoss(t *testing.T) {
	t.Helper()
	for start := time.Now(); 0 < len(self.unorderedClients()); time.Sleep(10 * time.Millisecond) {
		if 2*time.Minute < time.Since(start) {
			t.Fatal("the window did not lose its exit")
		}
		synctest.Wait()
	}
}

// Waits out a listing that was under way as the window's exit came in, before
// the test offers more providers. The enumerator of a phone's window lists again
// where the pass that admitted the exit ended before it got to look, and would
// hold one of those providers for the next pass, ahead of the exit lost next.
func (self *failedLastTestWindow) settle() {
	time.Sleep(time.Second)
	synctest.Wait()
}

func failedLastTestDistinct(providerIds []Id) map[Id]bool {
	distinct := map[Id]bool{}
	for _, providerId := range providerIds {
		distinct[providerId] = true
	}
	return distinct
}

// The root cause of a phone that did not connect under Fixed IP where one of a
// place's providers did not answer: it stood first in every list, and the
// window tried it again each time while five that work were offered. The second
// attempt now goes to another. A desktop's window tries two at a time, so its
// first two hold one that works.
func TestWindowWithoutAnExitTriesAnotherProviderAfterOneFailed(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases[:2], func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		dead := network.add(true, true)
		for range 5 {
			network.add(false, false)
		}
		start := time.Now()
		providerIds, exit, _ := test.connect(t, network, time.Minute, nil)
		if len(providerIds) != 2 || providerIds[0] != dead || exit != providerIds[1] {
			t.Fatalf("an exit after %d attempts at %d providers, want the second attempt's", len(providerIds), len(failedLastTestDistinct(providerIds)))
		}
		t.Logf("an exit after %s", time.Since(start))
	})
}

// None of six providers answers but the one tried last: the window reaches it
// after one turn through the others, however long that takes.
func TestWindowWithoutAnExitTriesEachProviderOnceBeforeAnyAgain(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		offered := []Id{network.add(true, true)}
		for range 5 {
			offered = append(offered, network.add(false, true))
		}
		start := time.Now()
		providerIds, exit, _ := test.connect(t, network, 20*time.Minute, func(providerIds []Id) {
			if len(providerIds) != len(failedLastTestDistinct(providerIds)) {
				t.Fatalf("a provider tried again as attempt %d, with %d of %d not tried yet", len(providerIds), len(offered)-len(failedLastTestDistinct(providerIds)), len(offered))
			}
			if len(providerIds) == len(offered)-1 {
				last := slices.IndexFunc(offered, func(providerId Id) bool { return !slices.Contains(providerIds, providerId) })
				network.revive(offered[last])
			}
		})
		if len(providerIds) != len(offered) || exit != providerIds[len(providerIds)-1] {
			t.Fatalf("an exit after %d attempts, want the last of %d", len(providerIds), len(offered))
		}
		t.Logf("an exit after %s", time.Since(start))
	})
}

// The only provider offered does not answer at first: the window goes on
// trying it, and has its exit once it answers.
func TestWindowOfferedOneProviderTriesItAgain(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		only := network.add(true, true)
		providerIds, exit, _ := test.connect(t, network, 5*time.Minute, func(providerIds []Id) {
			if len(providerIds) == 2 {
				network.revive(only)
			}
		})
		if exit != only || len(providerIds) != 3 {
			t.Fatalf("an exit after %d attempts, want the third's", len(providerIds))
		}
	})
}

// A provider that carries ipv6 is still tried first where it has not failed.
func TestWindowWithoutAnExitTriesAnIpv6ProviderFirst(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		for range 3 {
			network.add(false, false)
		}
		dualstack := network.add(true, false)
		for range 2 {
			network.add(false, false)
		}
		providerIds, exit, _ := test.connect(t, network, time.Minute, nil)
		if exit != dualstack || providerIds[0] != dualstack {
			t.Fatalf("the exit is not the ipv6 provider, or it was not the first of %d tried", len(providerIds))
		}
	})
}

// Waits for the next exit of a window that lost one, with the user's own exit
// silent for the first attempt alone, and requires that it is the user's own.
func failedLastTestRequireKept(t *testing.T, network *failedLastTestNetwork, window *failedLastTestWindow, userExit Id) {
	t.Helper()
	start := time.Now()
	providerIds, exit := window.awaitExit(t, 5*time.Minute, func(providerIds []Id) {
		// silent for the first attempt alone
		if len(providerIds) == 1 {
			network.revive(userExit)
		}
	})
	if providerIds[0] != userExit {
		t.Fatal("the user's own exit was not tried first")
	}
	if exit != userExit {
		t.Fatalf("the user's own exit missed one evaluation and was lost to another of %d tried", len(providerIds))
	}
	t.Logf("the user's own exit is back after %s", time.Since(start))
}

// The exit a Fixed IP user has does not answer for a short while, and the
// window lost it, to an outage of its own network or to that silence. So the
// exit misses the first evaluation after, the one by name or the one discovery
// lists first. It is listed first again, and the user keeps it, whether Fixed
// IP was on from the start or turned on after. The window of a desktop that lost
// it to the silence evaluates another beside it and takes the one that answers,
// now as before, so that case is not here.
func TestFixedIpExitThatMissedAnEvaluationIsKept(t *testing.T) {
	for _, loss := range []struct {
		tests         []failedLastTestCase
		outage        bool
		turnedOnAfter bool
	}{
		{failedLastTestCases, true, false},
		{failedLastTestCases, true, true},
		{failedLastTestCases[:2], false, false},
	} {
		failedLastTestRun(t, loss.tests, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			userExit := network.add(true, false)
			profile := fixedIpTestProfile(test.windowType)
			if loss.turnedOnAfter {
				profile = unfixedTestProfile(test.windowType)
			}
			_, _, window := test.connectWithProfile(t, network, profile, time.Minute, nil)
			if loss.turnedOnAfter {
				if err := window.multi.SetPerformanceProfile(fixedIpTestProfile(test.windowType)); err != nil {
					t.Fatal(err)
				}
				// the search for a second exit is over
				time.Sleep(time.Minute)
			}
			window.settle()
			for range 5 {
				network.add(false, false)
			}
			network.silence(userExit)
			if loss.outage {
				network.cutWindowClient(window.unorderedClients()[0].ClientId())
			}
			window.awaitLoss(t)
			failedLastTestRequireKept(t, network, window, userExit)
		})
	}
}

// The same for the exit the user named as Fixed IP's backup, silent as the
// window first asks for it.
func TestFixedIpBackupThatMissedAnEvaluationIsKept(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		fixedExit := network.add(true, false)
		backup := network.add(true, true)
		network.setListed(backup, false)
		_, window := test.connectWithBackup(t, network, backup)
		window.settle()
		for range 5 {
			network.add(false, false)
		}
		network.setListed(backup, true)
		network.setListed(fixedExit, false)
		network.silence(fixedExit)
		window.awaitLoss(t)
		failedLastTestRequireKept(t, network, window, backup)
	})
}

// The same for the fixed exit a window on its backup waited for: offline, then
// back, and silent as the window first asks for it again. The backup is offline by
// then; a window whose backup is there is on it again
// (TestFixedIpBackupFollowsAnExitThatIsBackButSilent).
func TestFixedIpExitThatIsBackAndMissedAnEvaluationIsKept(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		fixedExit := network.add(true, false)
		backup := network.add(false, false)
		network.setListed(backup, false)
		_, window := test.connectWithBackup(t, network, backup)
		network.setListed(backup, true)
		network.setListed(fixedExit, false)
		network.silence(fixedExit)
		network.cutWindowClient(window.unorderedClients()[0].ClientId())
		window.awaitLoss(t)
		if _, exit := window.awaitExit(t, time.Minute, nil); exit != backup {
			t.Fatal("the window did not move to the backup")
		}
		window.settle()
		for range 5 {
			network.add(false, false)
		}
		network.setListed(backup, false)
		network.setListed(fixedExit, true)
		window.awaitLoss(t)
		failedLastTestRequireKept(t, network, window, fixedExit)
	})
}

// Connects under Fixed IP to an exit that carries ipv6, offers five others, and
// loses the exit to an outage of the device's network, or to its own silence. It
// answers nothing from then on.
func (self failedLastTestCase) loseSilentExit(t *testing.T, network *failedLastTestNetwork, outage bool) (userExit Id, window *failedLastTestWindow) {
	t.Helper()
	userExit = network.add(true, false)
	_, _, window = self.connect(t, network, time.Minute, nil)
	window.settle()
	for range 5 {
		network.add(false, false)
	}
	network.silence(userExit)
	if outage {
		network.cutWindowClient(window.unorderedClients()[0].ClientId())
	}
	window.awaitLoss(t)
	return
}

// The root cause of a phone that stayed without a connection as the user's
// Fixed IP exit went silent for good, though five others were offered: the exit
// kept the first place in every list, so the window tried it again and again.
// It keeps the place after one failure, and the attempt after the second goes to
// another, whether the window lost it to an outage or to that silence. A
// desktop's window evaluates another beside it from discovery's first attempt
// on, now as before.
func TestFixedIpExitSilentForGoodIsReplaced(t *testing.T) {
	for _, outage := range []bool{true, false} {
		failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			userExit, window := test.loseSilentExit(t, network, outage)
			want := 2
			if !test.phone && !outage {
				want = 1
			}
			// each attempt fails at the end of its evaluation, and the wait for
			// the next search doubles from DiscoveryExpandRetryMin
			// (ip_remote_multi_client_discovery_retry.go)
			bound := time.Duration(want)*(window.settings.PingTimeout+time.Second) +
				time.Duration(1<<want-1)*window.settings.DiscoveryExpandRetryMin
			start := time.Now()
			providerIds, exit := window.awaitExit(t, bound, nil)
			attempts := 0
			for _, providerId := range providerIds {
				if providerId == userExit {
					attempts += 1
				}
			}
			if exit == userExit || attempts != want {
				t.Fatalf("another exit after %d attempts at the user's own, want %d", attempts, want)
			}
			t.Logf("another exit after %s", time.Since(start))
		})
	}
}

// The evaluations that fail while the device's own network is down are not the
// exit's: after three of them that discovery's search made it still keeps its
// place after one of its own. An exit asked for by name has a limit
// (userExitRequestCount), and this one, lost to its own silence, is not.
func TestFixedIpExitKeepsItsPlaceThroughAnOutageOfOurs(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases[:2], func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		userExit, window := test.loseSilentExit(t, network, false)
		network.setDown(true)
		providerIds, exit := window.awaitExit(t, 10*time.Minute, func(providerIds []Id) {
			switch len(providerIds) {
			case 3:
				// the third is made without a network, the next ones with it
				network.setDown(false)
			case 4:
				network.revive(userExit)
			}
		})
		if exit != userExit || len(providerIds) != 5 || len(failedLastTestDistinct(providerIds)) != 1 {
			t.Fatalf("the exit is not the user's own at its fifth attempt, after %d attempts at %d providers", len(providerIds), len(failedLastTestDistinct(providerIds)))
		}
	})
}

// A provider that failed and then answered is tried in its usual place again.
func TestProviderThatAnsweredIsNotTriedLast(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		only := network.add(true, true)
		_, _, window := test.connect(t, network, 5*time.Minute, func(providerIds []Id) {
			if len(providerIds) == 2 {
				network.revive(only)
			}
		})
		listed := []enumeratedDestination{{destination: RequireMultiHopId(only)}, {destination: RequireMultiHopId(NewId())}}
		if ordered := window.failedProviders.order(listed); ordered[0].destination != listed[0].destination {
			t.Fatal("the provider that has the exit now is still tried last")
		}
	})
}

// The failures of the user's own exit count in a row: an answer and a network
// change start over, and being asked for by name again does not.
func TestFixedIpExitFailuresCountInARow(t *testing.T) {
	window := &multiClientWindow{log: NewNoopLogger(), settings: DefaultMultiClientSettings(), resizeMonitor: NewMonitor()}
	userExit, other := NewId(), NewId()
	listed := []enumeratedDestination{{destination: RequireMultiHopId(userExit)}, {destination: RequireMultiHopId(other)}}
	fail := func() {
		window.noteFailedDestination(RequireMultiHopId(userExit), cooloffReasonEvaluation)
	}
	requireFirst := func(what string, want Id) {
		t.Helper()
		if first := window.failedProviders.order(listed)[0].destination.Tail(); first != want {
			t.Fatalf("%s: the user's own exit is first: %t", what, first == userExit)
		}
	}
	for _, keep := range []func(clientId Id){window.failedProviders.keepLost, window.failedProviders.keepNamed} {
		window.failedProviders.releaseKept()
		keep(userExit)
		fail()
		requireFirst("one failure", userExit)
		window.failedProviders.forget(userExit)
		fail()
		requireFirst("an answer, then one failure", userExit)
		window.clearCooloffForNetworkChange()
		fail()
		requireFirst("a network change, then one failure", userExit)
		fail()
		requireFirst("two failures", other)
		keep(userExit)
		requireFirst("the user's own again after two failures", other)
		window.failedProviders.forget(userExit)
		requireFirst("an answer after two failures", userExit)
	}
}

// The user's own exit that acknowledges what it is sent and answers nothing,
// which the resize pass removes as unhealthy, keeps its place too.
func TestFixedIpExitRemovedAsUnhealthyKeepsItsPlace(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newReraceHarness(t, []reraceExitSpec{{name: "a", answer: reraceAlways(reraceSilent)}}, func(settings *MultiClientSettings) {
			settings.DefaultPerformanceProfile = fixedIpTestProfile(WindowTypeQuality)
			// the resize pass is what removes it
			settings.BlackholeReceiveTimeout = 0
		})
		channel := h.channel("a")
		bound := channel.settings.StatsWindowKeepUnhealthyDuration + channel.settings.StatsWindowDuration
		for start := time.Now(); !channel.IsDone() && time.Since(start) < bound; {
			h.send(ipOosUdpPacket(reraceUdpFlow(4, 1, 45001), []byte("query")))
			h.sleep(2 * time.Second)
		}
		if !channel.IsDone() || h.metrics().VerdictRemovals.Count(VerdictRemovalUnhealthy, 1, false) != 1 {
			t.Fatalf("the silent exit was not removed as unhealthy within %s", bound)
		}
		window := h.multiClient.windows[WindowTypeQuality]
		window.noteFailedDestination(channel.Destination(), cooloffReasonEvaluation)
		listed := []enumeratedDestination{{destination: channel.Destination()}, {destination: RequireMultiHopId(NewId())}}
		if ordered := window.failedProviders.order(listed); ordered[0].destination != listed[0].destination {
			t.Fatal("the user's own exit is tried last after one failed evaluation")
		}
	})
}

// The order itself: providers that have not failed as listed, then the failed
// ones, the oldest failure first, until they answer or the network changes.
func TestFailedProvidersAreOrderedLast(t *testing.T) {
	window := &multiClientWindow{log: NewNoopLogger(), settings: DefaultMultiClientSettings(), resizeMonitor: NewMonitor()}
	a, b, c, d := NewId(), NewId(), NewId(), NewId()
	listed := []enumeratedDestination{}
	for _, clientId := range []Id{a, b, c, d} {
		listed = append(listed, enumeratedDestination{destination: RequireMultiHopId(clientId)})
	}
	requireOrder := func(what string, want ...Id) {
		t.Helper()
		got := []Id{}
		for _, enumerated := range window.failedProviders.order(listed) {
			got = append(got, enumerated.destination.Tail())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", what, got, want)
		}
	}
	fail := func(clientId Id) {
		window.noteFailedDestination(RequireMultiHopId(clientId), cooloffReasonEvaluation)
	}
	requireOrder("none failed", a, b, c, d)
	fail(b)
	fail(a)
	requireOrder("b failed before a", c, d, b, a)
	window.clearCooloff("rebuild")
	requireOrder("after the silent rebuild", c, d, b, a)
	fail(c)
	fail(d)
	requireOrder("all failed", b, a, c, d)
	fail(b)
	requireOrder("b failed again", a, c, d, b)
	window.failedProviders.forget(c)
	requireOrder("c answered", c, a, d, b)
	window.clearCooloffForNetworkChange()
	requireOrder("the network changed", a, b, c, d)

	// the user's own exits keep their place until the user asks for others
	fail(a)
	window.failedProviders.keepLost(a)
	fail(a)
	requireOrder("the exit lost failed", a, b, c, d)
	window.failedProviders.keepNamed(b)
	fail(b)
	requireOrder("the exit named failed", a, b, c, d)
	window.shuffle()
	fail(a)
	fail(b)
	requireOrder("both failed after a shuffle", c, d, a, b)
	client := &multiClientChannel{args: &multiClientChannelArgs{Destination: RequireMultiHopId(a)}}
	window.keepLostExit(client, windowRemovalClosed, true)
	window.keepLostExit(client, windowRemovalVerdict, false)
	fail(a)
	fail(b)
	requireOrder("an exit closed, and one lost without Fixed IP", c, d, a, b)
	window.failedProviders.keepLost(a)
	window.failedProviders.keepNamed(b)
	window.SetPerformanceProfile(fixedIpTestProfile(WindowTypeSpeed))
	fail(b)
	fail(a)
	requireOrder("both failed under another profile", c, d, b, a)
	window.failedProviders.keepLost(a)
	window.failedProviders.keepLost(c)
	fail(a)
	requireOrder("another exit is lost", c, d, b, a)
	window.shuffle()
	window.clearCooloffForNetworkChange()

	// past the bound the oldest failure is forgotten
	window.settings.EvaluationFailureCooloffMaxCount = 2
	fail(a)
	fail(b)
	fail(c)
	requireOrder("a bound of two", a, d, b, c)
}

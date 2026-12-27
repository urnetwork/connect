package connect

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A window below its minimum that holds all there is counts as connected
// (ip_remote_multi_client_search.go), through a live window in virtual time, as
// in ip_remote_multi_client_sticky_named_test.go.

// The app shows a lost connection once it has lasted this long.
const windowSearchTestShownAfter = 7 * time.Second

// The in-process network behind a platform that reads the window list: it
// answers no provider the asking window holds or is evaluating. Safe for
// concurrent use.
type windowSearchTestNetwork struct {
	*stickyNamedTestNetwork

	searchLock sync.Mutex
	// the connection's windows by the rank mode their requests carry
	rankModeWindows map[string]*multiClientWindow
	// the providers that answer nothing they are sent
	deadIds []Id
	// every request fails, as when the platform cannot be reached
	away bool
	// a new window client has no route at all, an outage of ours
	cutOff       bool
	cutOffClient map[Id]bool
	// what each window's requests were answered with, by rank mode
	rankModeCounts map[string]*windowSearchTestCounts
	// called each time a window asks whether its destinations are fixed, as its
	// pass does between clearing its ended exits away and looking for others
	fixedAsked func()
}

type windowSearchTestCounts struct {
	offered int
	empty   int
	failed  int
}

func newWindowSearchTestNetwork(network *stickyNamedTestNetwork) *windowSearchTestNetwork {
	return &windowSearchTestNetwork{
		stickyNamedTestNetwork: network,
		rankModeWindows:        map[string]*multiClientWindow{},
		rankModeCounts:         map[string]*windowSearchTestCounts{},
		cutOffClient:           map[Id]bool{},
	}
}

func (self *windowSearchTestNetwork) setWindows(multi *RemoteUserNatMultiClient) {
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	for windowType, window := range multi.windows {
		if windowType != WindowTypeLimited {
			self.rankModeWindows[windowType.RankMode()] = window
		}
	}
}

func (self *windowSearchTestNetwork) setFixedAsked(fixedAsked func()) {
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	self.fixedAsked = fixedAsked
}

func (self *windowSearchTestNetwork) FixedDestinationSize() (int, bool) {
	self.searchLock.Lock()
	fixedAsked := self.fixedAsked
	self.searchLock.Unlock()
	if fixedAsked != nil {
		fixedAsked()
	}
	return self.stickyNamedTestNetwork.FixedDestinationSize()
}

func (self *windowSearchTestNetwork) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	destinations, err := self.stickyNamedTestNetwork.NextDestinations(count, excludeDestinations, rankMode)
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	counts := self.rankModeCounts[rankMode]
	if counts == nil {
		counts = &windowSearchTestCounts{}
		self.rankModeCounts[rankMode] = counts
	}
	if self.away {
		counts.failed += 1
		return nil, errors.New("the platform is away")
	}
	if window := self.rankModeWindows[rankMode]; window != nil {
		for _, destination := range window.windowListDestinations() {
			delete(destinations, destination)
		}
	}
	if len(destinations) == 0 {
		counts.empty += 1
	} else {
		counts.offered += 1
	}
	return destinations, err
}

// A window client reaches the dead providers and is never answered.
func (self *windowSearchTestNetwork) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, clientSettings *ClientSettings) (*Client, error) {
	client, err := self.stickyNamedTestNetwork.NewClient(ctx, args, clientSettings)
	self.searchLock.Lock()
	deadIds := slices.Clone(self.deadIds)
	cutOff := self.cutOff
	if cutOff {
		self.cutOffClient[args.ClientId] = true
	}
	self.searchLock.Unlock()
	if cutOff {
		self.cutWindowClient(args.ClientId)
		return client, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, deadId := range deadIds {
		self.kills[args.ClientId][deadId]()
	}
	return client, err
}

// Implements MultiClientGeneratorCarrierWitness, as the api generator does: a
// window client that never had a route reached no provider.
func (self *windowSearchTestNetwork) ClientMayHaveConnected(client *Client) bool {
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	return !self.cutOffClient[client.ClientId()]
}

// A provider the platform offers and that answers nothing.
func (self *windowSearchTestNetwork) addDeadProvider() {
	deadId := self.addProvider(false)
	self.searchLock.Lock()
	self.deadIds = append(self.deadIds, deadId)
	self.searchLock.Unlock()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.discoveredIds = append(self.discoveredIds, deadId)
}

func (self *windowSearchTestNetwork) setCutOff(cutOff bool) {
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	self.cutOff = cutOff
}

func (self *windowSearchTestNetwork) setAway(away bool) {
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	self.away = away
}

func (self *windowSearchTestNetwork) requestCounts(windowType WindowType) windowSearchTestCounts {
	self.searchLock.Lock()
	defer self.searchLock.Unlock()
	if counts := self.rankModeCounts[windowType.RankMode()]; counts != nil {
		return *counts
	}
	return windowSearchTestCounts{}
}

// The connection under a profile, as a desktop's or a phone's.
type windowSearchTestCase struct {
	name       string
	windowType WindowType
	strict     bool
}

var windowSearchTestCases = []windowSearchTestCase{
	{"web", WindowTypeQuality, false},
	{"web on a phone", WindowTypeQuality, true},
	{"streaming", WindowTypeSpeed, false},
	{"streaming on a phone", WindowTypeSpeed, true},
}

// Runs body in a bubble for each case, on a network with no provider yet.
// connect opens the connection under a profile.
func windowSearchTestRun(
	t *testing.T,
	body func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient),
) {
	for _, test := range windowSearchTestCases {
		t.Run(test.name, func(t *testing.T) {
			stickyNamedTestBubble(t, func(t *testing.T, stickyNetwork *stickyNamedTestNetwork) {
				network := newWindowSearchTestNetwork(stickyNetwork)
				body(t, test, network, func(profile *PerformanceProfile) *RemoteUserNatMultiClient {
					multi := newStickyNamedTestClientWithGenerator(t, stickyNetwork, network, profile, test.strict)
					network.setWindows(multi)
					return multi
				})
			})
		})
	}
}

// Whether a pass of the window waits for candidates.
func windowSearchTestSearching(window *multiClientWindow) bool {
	window.stateLock.Lock()
	defer window.stateLock.Unlock()
	return window.discoveryDemand.owner != nil
}

func windowSearchTestConnected(multi *RemoteUserNatMultiClient) bool {
	expand, _ := multi.Monitor().Events()
	return expand.MinSatisfied
}

// Watches the window for duration. Returns the longest it did not count as
// connected at a time.
func windowSearchTestWatch(multi *RemoteUserNatMultiClient, duration time.Duration) time.Duration {
	longest := time.Duration(0)
	start := time.Now()
	last := start
	for time.Since(start) < duration {
		if windowSearchTestConnected(multi) {
			last = time.Now()
		}
		longest = max(longest, time.Since(last))
		time.Sleep(10 * time.Millisecond)
	}
	return longest
}

// The exits of the window the profile chose: window client id -> provider id.
// The other window forms too, and its state is masked.
func (self windowSearchTestCase) exits(multi *RemoteUserNatMultiClient) map[Id]Id {
	exits := map[Id]Id{}
	for _, client := range multi.windows[self.windowType].unorderedClients() {
		exits[client.ClientId()] = client.Destination().Tail()
	}
	return exits
}

func (self windowSearchTestCase) requireExits(t *testing.T, what string, multi *RemoteUserNatMultiClient, want ...Id) {
	t.Helper()
	synctest.Wait()
	providers := []Id{}
	for _, provider := range self.exits(multi) {
		providers = append(providers, provider)
	}
	compare := func(a Id, b Id) int { return a.Cmp(b) }
	slices.SortFunc(providers, compare)
	slices.SortFunc(want, compare)
	if !slices.Equal(providers, want) {
		t.Fatalf("%s: the window's exits are of %v, want %v", what, providers, want)
	}
}

func (self windowSearchTestCase) waitExitCount(t *testing.T, what string, multi *RemoteUserNatMultiClient, count int) time.Duration {
	t.Helper()
	start := time.Now()
	for len(self.exits(multi)) != count {
		if 2*time.Minute < time.Since(start) {
			t.Fatalf("%s: the window's exits are %v after %s, want %d", what, self.exits(multi), time.Since(start), count)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(start)
}

// Connects under Fixed IP where the platform has two providers, so the
// window's last search found one more than it holds.
func (self windowSearchTestCase) connectFixedIpBesideAnother(
	t *testing.T,
	network *windowSearchTestNetwork,
	connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient,
) (multi *RemoteUserNatMultiClient, fixedExit Id, other Id) {
	t.Helper()
	providers := []Id{network.addProvider(true), network.addProvider(true)}
	multi = connect(fixedIpTestProfile(self.windowType))
	self.waitExitCount(t, "the fixed exit", multi, 1)
	// past the life of a candidate minted ahead
	time.Sleep(10 * time.Minute)
	for _, fixedExit = range self.exits(multi) {
	}
	if held := stickyNamedTestHeldCandidates(multi.windows[self.windowType]); held != 0 {
		t.Fatalf("the window holds %d candidates", held)
	}
	other = providers[0]
	if other == fixedExit {
		other = providers[1]
	}
	return
}

// The root cause of an app that said "reconnecting" for as long as the
// connection lasted, after the user turned Fixed IP off where the platform has
// one provider to offer: the window wanted two exits, had the only one there
// is, and never counted as connected.
func TestWindowWithTheOneExitThereIsStaysConnectedAsFixedIpTurnsOff(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		provider := network.addProvider(true)
		multi := connect(fixedIpTestProfile(test.windowType))
		test.waitExitCount(t, "the fixed exit", multi, 1)
		time.Sleep(time.Minute)
		if !windowSearchTestConnected(multi) {
			t.Fatal("not connected under Fixed IP")
		}
		if err := multi.SetPerformanceProfile(unfixedTestProfile(test.windowType)); err != nil {
			t.Fatal(err)
		}
		longest := windowSearchTestWatch(multi, 10*time.Minute)
		test.requireExits(t, "one provider offered", multi, provider)
		if windowSearchTestShownAfter <= longest {
			t.Errorf("not connected for %s with the one exit there is", longest)
		}
		t.Logf("not connected for %s at most", longest)
	})
}

// The same without Fixed IP: the app said "finding providers" for good.
func TestWindowWithTheOneExitThereIsConnects(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		provider := network.addProvider(true)
		multi := connect(unfixedTestProfile(test.windowType))
		exitAfter := test.waitExitCount(t, "the exit", multi, 1)
		longest := windowSearchTestWatch(multi, 10*time.Minute)
		test.requireExits(t, "one provider offered", multi, provider)
		if windowSearchTestShownAfter <= longest {
			t.Errorf("not connected for %s with the one exit there is", longest)
		}
		t.Logf("the exit after %s, connected %s later at most", exitAfter, longest)
	})
}

// The user switches between Web and Streaming where there is one exit to have.
// The other window has it too. Its own search may be minutes away, or under way
// for as long as a pass waits for more.
func TestWindowWithTheOneExitThereIsStaysConnectedAsTheUserSwitches(t *testing.T) {
	for _, searching := range []bool{false, true} {
		t.Run(fmt.Sprintf("searching=%t", searching), func(t *testing.T) {
			windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
				provider := network.addProvider(true)
				multi := connect(unfixedTestProfile(test.windowType))
				test.waitExitCount(t, "the exit", multi, 1)
				time.Sleep(10 * time.Minute)
				test.windowType = map[WindowType]WindowType{WindowTypeQuality: WindowTypeSpeed, WindowTypeSpeed: WindowTypeQuality}[test.windowType]
				window := multi.windows[test.windowType]
				for start := time.Now(); windowSearchTestSearching(window) != searching; time.Sleep(10 * time.Millisecond) {
					if 10*time.Minute < time.Since(start) {
						t.Fatalf("the other window's pass stayed searching=%t", !searching)
					}
				}
				if err := multi.SetPerformanceProfile(unfixedTestProfile(test.windowType)); err != nil {
					t.Fatal(err)
				}
				longest := windowSearchTestWatch(multi, 10*time.Minute)
				test.requireExits(t, "one provider offered", multi, provider)
				if windowSearchTestShownAfter <= longest {
					t.Errorf("not connected for %s with the one exit there is", longest)
				}
				t.Logf("not connected for %s at most", longest)
			})
		})
	}
}

// One of two exits is lost and the platform has no other: the one left is all
// there is.
func TestWindowThatLosesOneOfTwoExitsStaysConnected(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		lost := network.addProvider(true)
		kept := network.addProvider(true)
		multi := connect(unfixedTestProfile(test.windowType))
		test.waitExitCount(t, "both exits", multi, 2)
		time.Sleep(time.Minute)
		if !windowSearchTestConnected(multi) {
			t.Fatal("not connected with two exits")
		}
		for windowClientId, provider := range test.exits(multi) {
			if provider == lost {
				network.killProvider(lost, windowClientId)
			}
		}
		test.waitExitCount(t, "one exit lost", multi, 1)
		longest := windowSearchTestWatch(multi, 10*time.Minute)
		test.requireExits(t, "one of two lost", multi, kept)
		if windowSearchTestShownAfter <= longest {
			t.Errorf("not connected for %s with the one exit left", longest)
		}
		t.Logf("not connected for %s at most", longest)
	})
}

// The user asks for at least four exits and the platform has one, then two:
// one more exit does not make the window less connected.
func TestWindowBelowItsMinimumStaysConnectedAsAnotherExitJoins(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		first := network.addProvider(true)
		profile := unfixedTestProfile(test.windowType)
		profile.WindowSize.WindowSizeMin = 4
		multi := connect(profile)
		test.waitExitCount(t, "the exit", multi, 1)
		time.Sleep(time.Minute)
		// the provider's candidate takes longer than a search does
		second := network.addProviderWithAnswerDelay(time.Second)
		longest := windowSearchTestWatch(multi, 10*time.Minute)
		test.requireExits(t, "another provider offered", multi, first, second)
		if 0 < longest {
			t.Errorf("not connected for %s as another exit joined", longest)
		}
	})
}

// A provider the platform offers that never answers adds no exit either. The
// search that offered it counts once it failed, before any search comes back
// with nothing.
func TestWindowWhoseOfferedProviderFailsIsConnected(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		multi, fixedExit, other := test.connectFixedIpBesideAnother(t, network, connect)
		network.setListed(other, false)
		for range 8 {
			network.addDeadProvider()
		}
		before := network.requestCounts(test.windowType)
		if err := multi.SetPerformanceProfile(unfixedTestProfile(test.windowType)); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		// the window's next pass publishes it below its minimum
		time.Sleep(100 * time.Millisecond)
		for !windowSearchTestConnected(multi) {
			if time.Minute < time.Since(start) {
				t.Fatal("not connected with the only exit that works")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if counts := network.requestCounts(test.windowType); counts.offered == before.offered || counts.empty != before.empty {
			t.Fatalf("connected after searches answered %+v, want offers alone since %+v", counts, before)
		}
		test.requireExits(t, "the offered providers never answer", multi, fixedExit)
		t.Logf("connected after %s", time.Since(start))
	})
}

// A candidate that fails because the device's own connection does says nothing
// of its provider: there is one more to have, and the window waits for it.
func TestWindowWhoseCandidatesFailWithUsIsNotConnected(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		multi, fixedExit, other := test.connectFixedIpBesideAnother(t, network, connect)
		network.setCutOff(true)
		if err := multi.SetPerformanceProfile(unfixedTestProfile(test.windowType)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		for start := time.Now(); time.Since(start) < 5*time.Minute; time.Sleep(100 * time.Millisecond) {
			if windowSearchTestConnected(multi) {
				t.Fatalf("connected with one exit of two, %s into an outage of ours", time.Since(start))
			}
		}
		test.requireExits(t, "new connections cut off", multi, fixedExit)
		network.setCutOff(false)
		// the next search may be a whole backoff away
		time.Sleep(3 * time.Minute)
		test.requireExits(t, "the outage over", multi, fixedExit, other)
	})
}

// Two providers appear, one of them slow to answer: the window forms, and does
// not count as connected while it holds one of them and still evaluates the
// other.
func (self windowSearchTestCase) requireFormsWithBoth(t *testing.T, multi *RemoteUserNatMultiClient) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		// read before the exits: the other may join between the two
		connected := windowSearchTestConnected(multi)
		exitCount := len(self.exits(multi))
		if 2 <= exitCount {
			return
		}
		if 5*time.Minute < time.Since(start) {
			t.Fatal("the window did not form")
		}
		if exitCount == 1 && connected {
			t.Fatal("connected with one exit while the other is evaluated")
		}
	}
}

// A window that forms counts as connected no sooner than before: with one exit
// in and another still evaluated, it waits for the other, though the platform
// has no third to offer.
func TestWindowWaitsForTheCandidateItEvaluates(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		network.addProvider(true)
		network.addProviderWithAnswerDelay(3 * time.Second)
		multi := connect(unfixedTestProfile(test.windowType))
		test.requireFormsWithBoth(t, multi)
	})
}

// The only exit dies: the window is not connected, and forms anew once the
// platform has providers.
func TestWindowThatLosesItsOnlyExitIsNotConnected(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		provider := network.addProvider(true)
		multi := connect(unfixedTestProfile(test.windowType))
		test.waitExitCount(t, "the exit", multi, 1)
		time.Sleep(time.Minute)
		for windowClientId := range test.exits(multi) {
			network.killProvider(provider, windowClientId)
		}
		test.waitExitCount(t, "the exit lost", multi, 0)
		// the pass that removed it publishes as it ends
		time.Sleep(windowSearchTestShownAfter)
		for start := time.Now(); time.Since(start) < 10*time.Minute; time.Sleep(100 * time.Millisecond) {
			if windowSearchTestConnected(multi) {
				t.Fatalf("connected with no exit, %s after it was lost", time.Since(start))
			}
		}
		network.addProvider(true)
		network.addProviderWithAnswerDelay(3 * time.Second)
		test.requireFormsWithBoth(t, multi)
	})
}

// A search that fails says nothing of the providers: the window stays below
// its minimum for as long as the platform is away.
func TestWindowWhoseSearchFailsIsNotConnected(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		multi, fixedExit, _ := test.connectFixedIpBesideAnother(t, network, connect)
		network.setAway(true)
		before := network.requestCounts(test.windowType)
		if err := multi.SetPerformanceProfile(unfixedTestProfile(test.windowType)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(windowSearchTestShownAfter)
		for start := time.Now(); time.Since(start) < 10*time.Minute; time.Sleep(100 * time.Millisecond) {
			if windowSearchTestConnected(multi) {
				t.Fatalf("connected %s into an outage of the platform with one exit of two", time.Since(start))
			}
		}
		test.requireExits(t, "the platform away", multi, fixedExit)
		if network.requestCounts(test.windowType).failed == before.failed {
			t.Fatal("the window did not search")
		}
	})
}

// A second provider appears later: it joins with the next search, and the
// window counts as connected once that pass is over at the latest. From the
// first moment it counts as connected, it stays so.
func TestWindowTakesTheProviderOfferedLater(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		first := network.addProvider(true)
		multi := connect(unfixedTestProfile(test.windowType))
		test.waitExitCount(t, "the exit", multi, 1)
		time.Sleep(4 * time.Minute)
		second := network.addProvider(true)
		connected := false
		// the wait between two searches is two minutes at most, and a quarter
		// more. The watch ends before the exits, which answer no probe here,
		// are warned as silent.
		var joined time.Time
		for start := time.Now(); joined.IsZero() || time.Since(joined) < 2*time.Minute; time.Sleep(10 * time.Millisecond) {
			next := windowSearchTestConnected(multi)
			if connected && !next {
				t.Fatalf("not connected any more %s after another provider appeared", time.Since(start))
			}
			connected = next
			if joined.IsZero() {
				if len(test.exits(multi)) == 2 {
					joined = time.Now()
				} else if 3*time.Minute < time.Since(start) {
					t.Fatal("the other provider did not join")
				}
			} else if !connected && 16*time.Second < time.Since(joined) {
				t.Fatal("not connected with two exits")
			}
		}
		test.requireExits(t, "another provider offered", multi, first, second)
	})
}

// An answer that arrives once its pass is over says nothing of the next one's
// search: a candidate it left out as evaluated may have failed with us since.
func TestWindowSearchCountsItsOwnAnswersOnly(t *testing.T) {
	window := &multiClientWindow{}
	window.beginSearch()
	pass := window.searchPass()
	window.beginSearch()
	window.noteSearchAnswer(pass, false)
	AssertEqual(t, window.settleSearch(0, 0, 0), false)
	window.noteSearchAnswer(window.searchPass(), false)
	AssertEqual(t, window.settleSearch(0, 0, 0), true)
}

// Waits until a pass of the window searches on though nobody else is on offer,
// or, unanswered, until one has begun that knows of no answer yet.
func (self windowSearchTestCase) waitSearch(t *testing.T, multi *RemoteUserNatMultiClient, answeredEmpty bool) {
	t.Helper()
	window := multi.windows[self.windowType]
	searching := func() bool {
		window.stateLock.Lock()
		defer window.stateLock.Unlock()
		return window.discoveryDemand.owner != nil && window.search.answeredEmpty == answeredEmpty
	}
	for start := time.Now(); !searching(); time.Sleep(10 * time.Millisecond) {
		if 5*time.Minute < time.Since(start) {
			t.Fatal("the window doesn't search")
		}
	}
}

// The platform has one provider for a window of two exits or more, and its exit
// ends while the window searches for others: the window asks for the provider
// again at once, not when the search has waited out its time.
func TestWindowThatSearchesTakesItsEndedExitBackAtOnce(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		provider := network.addProvider(true)
		multi := connect(unfixedTestProfile(test.windowType))
		window := multi.windows[test.windowType]
		for _, end := range []struct {
			name string
			exit func()
		}{
			{"ended", func() { window.unorderedClients()[0].Cancel() }},
			{"shuffled", multi.Shuffle},
		} {
			// in the middle of a search
			time.Sleep(time.Minute)
			test.waitSearch(t, multi, true)
			time.Sleep(time.Second)
			test.requireExits(t, "searching", multi, provider)
			end.exit()
			start := time.Now()
			for window.hardMinimumClientCount(false) == 0 {
				if 2*time.Second < time.Since(start) {
					t.Fatalf("%s: no exit for %s, though its provider is on offer", end.name, time.Since(start))
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	})
}

// Ends the window's exits while a search is left with nobody else, and requires
// one new search in the time a search waits.
func (self windowSearchTestCase) requireOneSearchAfter(t *testing.T, multi *RemoteUserNatMultiClient, end func()) {
	t.Helper()
	window := multi.windows[self.windowType]
	time.Sleep(time.Minute)
	self.waitSearch(t, multi, true)
	time.Sleep(time.Second)
	pass := window.searchPass()
	end()
	time.Sleep(10 * time.Second)
	if passCount := window.searchPass() - pass; passCount != 1 {
		t.Errorf("%d new searches, want 1", passCount)
	}
}

// The window's exit of the provider.
func (self windowSearchTestCase) exitOf(t *testing.T, multi *RemoteUserNatMultiClient, provider Id) *multiClientChannel {
	t.Helper()
	exits := multi.windows[self.windowType].unorderedClients()
	i := slices.IndexFunc(exits, func(exit *multiClientChannel) bool {
		return exit.Destination().Tail() == provider
	})
	if i < 0 {
		t.Fatal("the window doesn't hold the provider")
	}
	return exits[i]
}

// The provider is gone with its exit: the window asks for it once, with a new
// search that then waits out its time.
func TestWindowThatSearchesAsksOnceForAnEndedExitThatIsGone(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		gone := network.addProvider(true)
		multi := connect(windowFillTestSixProfileOf(test.windowType))
		test.requireOneSearchAfter(t, multi, func() {
			network.setListed(gone, false)
			test.exitOf(t, multi, gone).Cancel()
		})
		test.requireExits(t, "its provider gone", multi)
	})
}

// An exit ends while the search has no answer yet, and the platform offers
// others: the search goes on and takes them.
func TestWindowThatSearchesGoesOnUntilItsAnswerWhenAnExitEnds(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		provider := network.addProvider(true)
		multi := connect(windowFillTestSixProfileOf(test.windowType))
		window := multi.windows[test.windowType]
		time.Sleep(time.Minute)
		test.waitSearch(t, multi, true)
		test.waitSearch(t, multi, false)
		pass := window.searchPass()
		test.requireExits(t, "searching", multi, provider)
		other := network.addProvider(true)
		window.unorderedClients()[0].Cancel()
		start := time.Now()
		for !slices.Contains(slices.Collect(maps.Values(test.exits(multi))), other) {
			if 2*time.Second < time.Since(start) {
				t.Fatalf("no other exit for %s, though one is on offer", time.Since(start))
			}
			time.Sleep(10 * time.Millisecond)
		}
		if passCount := window.searchPass() - pass; passCount != 0 {
			t.Errorf("%d new searches before the other exit joined, want none", passCount)
		}
	})
}

// Many exits failed at once, so that the window keeps the next that fails,
// warned, though it has ended: the searches don't end one after the other for as
// long as it is there.
func TestWindowThatKeepsAnEndedExitSearchesAsBefore(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		gone := network.addProvider(true)
		failed := network.addProvider(true)
		multi := connect(windowFillTestSixProfileOf(test.windowType))
		window := multi.windows[test.windowType]
		test.requireOneSearchAfter(t, multi, func() {
			network.setListed(gone, false)
			test.exitOf(t, multi, gone).Cancel()
			for window.verdictRemovalAllowed(time.Now()) {
			}
			exit := test.exitOf(t, multi, failed)
			exit.addVerdictError(errors.New("Blackhole (test)"), time.Now())
			exit.cancel()
		})
		test.requireExits(t, "the failed exit kept", multi, failed)
	})
}

// One of the exits ends while the window searches with nobody else on offer. An
// exit is left, of the window or of the other one that the traffic uses, so the
// search waits out its time, and the ended exit keeps its flows until then.
func TestWindowThatSearchesWaitsOutItsTimeWhileAnExitIsLeft(t *testing.T) {
	windowSearchTestRun(t, func(t *testing.T, test windowSearchTestCase, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile) *RemoteUserNatMultiClient) {
		provider := network.addProvider(true)
		multi := connect(windowFillTestSixProfileOf(test.windowType))
		window := multi.windows[test.windowType]
		requireNoSearch := func(what string) {
			t.Helper()
			// the first seconds of a search
			time.Sleep(time.Minute)
			test.waitSearch(t, multi, true)
			test.waitSearch(t, multi, false)
			test.waitSearch(t, multi, true)
			pass := window.searchPass()
			ended := test.exitOf(t, multi, provider)
			ended.Cancel()
			time.Sleep(5 * time.Second)
			if passCount := window.searchPass() - pass; passCount != 0 {
				t.Errorf("%s: %d new searches, want none", what, passCount)
			}
			if !slices.Contains(window.unorderedClients(), ended) {
				t.Errorf("%s: the ended exit is cleared away before its search is over", what)
			}
		}
		other := network.addProvider(true)
		test.waitExitCount(t, "another exit", multi, 2)
		requireNoSearch("another exit")
		network.setListed(other, false)
		test.exitOf(t, multi, other).Cancel()
		if err := multi.SetPerformanceProfile(nil); err != nil {
			t.Fatal(err)
		}
		test.waitExitCount(t, "without the other exit", multi, 1)
		requireNoSearch("an exit of the other window")
	})
}

// Which exits keep a search that is left with an ended one waiting.
func TestSearchEndsForAnEndedExitOnlyWhereNoneIsLeft(t *testing.T) {
	exit := func(ended bool, warned bool) *multiClientChannel {
		client := reputationTestClient(DestinationStats{})
		client.ctx, client.cancel = context.WithCancel(context.Background())
		if ended {
			client.cancel()
		}
		client.setWarning(warned, warnUnhealthy)
		return client
	}
	live, warned := exit(false, false), exit(false, true)
	ended, kept := exit(true, false), exit(true, true)
	for name, test := range map[string]struct {
		unanswered  bool
		noFormation bool
		exits       []*multiClientChannel
		siblings    map[WindowType][]*multiClientChannel
		profile     *PerformanceProfile
		ends        bool
	}{
		"its only exit":             {exits: []*multiClientChannel{ended}, ends: true},
		"no answer yet":             {exits: []*multiClientChannel{ended}, unanswered: true},
		"no exit":                   {},
		"the others not known":      {exits: []*multiClientChannel{ended}, noFormation: true},
		"another exit":              {exits: []*multiClientChannel{ended, live}},
		"a warned exit":             {exits: []*multiClientChannel{ended, warned}},
		"one kept beside it":        {exits: []*multiClientChannel{ended, kept}, ends: true},
		"only one that is kept":     {exits: []*multiClientChannel{kept}},
		"an exit elsewhere":         {exits: []*multiClientChannel{ended}, siblings: map[WindowType][]*multiClientChannel{WindowTypeSpeed: {live}}},
		"a warned exit elsewhere":   {exits: []*multiClientChannel{ended}, siblings: map[WindowType][]*multiClientChannel{WindowTypeSpeed: {warned}}},
		"an ended exit elsewhere":   {exits: []*multiClientChannel{ended}, siblings: map[WindowType][]*multiClientChannel{WindowTypeSpeed: {ended}}, ends: true},
		"an exit not in use":        {exits: []*multiClientChannel{ended}, siblings: map[WindowType][]*multiClientChannel{WindowTypeSpeed: {live}}, profile: unfixedTestProfile(WindowTypeQuality), ends: true},
		"an exit of the limited":    {exits: []*multiClientChannel{ended}, siblings: map[WindowType][]*multiClientChannel{WindowTypeLimited: {live}}, profile: unfixedTestProfile(WindowTypeQuality)},
		"the limited's exit, ended": {exits: []*multiClientChannel{ended}, siblings: map[WindowType][]*multiClientChannel{WindowTypeLimited: {ended}}, ends: true},
	} {
		t.Run(name, func(t *testing.T) {
			formation := newWindowFormation()
			newWindow := func(windowType WindowType, exits []*multiClientChannel) *multiClientWindow {
				window := &multiClientWindow{windowType: windowType, performanceProfile: test.profile, clients: map[Id]*multiClientChannel{}}
				for _, exit := range exits {
					window.clients[NewId()] = exit
				}
				window.formation.Store(formation)
				formation.windows = append(formation.windows, window)
				return window
			}
			window := newWindow(WindowTypeQuality, test.exits)
			for windowType, exits := range test.siblings {
				newWindow(windowType, exits)
			}
			if test.noFormation {
				window.formation.Store(nil)
			}
			window.beginSearch()
			window.noteSearchAnswer(window.searchPass(), test.unanswered)
			if ends := window.searchLeftWithEndedExit(); ends != test.ends {
				t.Errorf("the search ends: %t, want %t", ends, test.ends)
			}
		})
	}
}

// What an app sees of it: its exit ends while a connection attempt has no answer
// yet, the window searches with nobody else on offer, and another exit is left.
// The attempt goes on there with a retransmit, and the app hears of no error.
func TestConnectionAttemptOutlivesItsExitWhereAnotherIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := reraceFlow(4, 0, 45100)
		harness := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0, answer: func(candidate *IpPath) reraceAnswer {
				if reraceSameFlow(candidate, path) {
					return reraceSilent
				}
				return reraceAccept
			}},
			{name: "b", tier: 1},
		}, nil)
		// an exit is given up for its silence only while it carries others
		reraceHealthySibling(t, harness, 4)
		// the start of a search, which the platform answers at once
		window := harness.multiClient.windows[WindowTypeQuality]
		for pass := window.searchPass(); window.searchPass() == pass; time.Sleep(10 * time.Millisecond) {
			if 5*time.Minute < time.Since(harness.start) {
				t.Fatal("the window doesn't search")
			}
		}
		windowSearchTestCase{windowType: WindowTypeQuality}.waitSearch(t, harness.multiClient, true)

		start := time.Now()
		harness.syn(path)
		a := harness.channel("a")
		if harness.boundTo(path) != a {
			t.Fatal("the attempt is not with the exit of the best tier")
		}
		a.Cancel()
		for _, offset := range reraceSynSchedule[1:4] {
			if harness.waitForSynAck(path, start.Add(offset)) {
				break
			}
			harness.syn(path)
		}
		harness.settle()
		packets := harness.delivered(path)
		if len(packets) != 1 {
			t.Fatalf("the app received %d packets, want the answer alone", len(packets))
		}
		if _, ok := harness.synAck(path); !ok || harness.boundTo(path) != harness.channel("b") {
			t.Fatal("the attempt did not go on at the exit that is left")
		}
	})
}

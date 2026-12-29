package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// When the windows hold the exits they look for
// (ip_remote_multi_client_fill.go), through live windows in virtual time, as in
// ip_remote_multi_client_search_test.go.

func windowFillTestState(multi *RemoteUserNatMultiClient) (filled bool, formGeneration uint64, minSatisfied bool) {
	expand, _ := multi.Monitor().Events()
	return expand.Filled, expand.FormGeneration, expand.MinSatisfied
}

// Polls in virtual time until the windows are filled in a formation past
// after. Returns the formation.
func windowFillTestWait(t *testing.T, what string, multi *RemoteUserNatMultiClient, bound time.Duration, met func(formGeneration uint64) bool) uint64 {
	t.Helper()
	start := time.Now()
	for {
		filled, formGeneration, _ := windowFillTestState(multi)
		if filled && met(formGeneration) {
			return formGeneration
		}
		if bound < time.Since(start) {
			t.Fatalf("%s: filled=%t in formation %d after %s", what, filled, formGeneration, bound)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func windowFillTestAny(uint64) bool { return true }

// Runs body on a network whose platform reads the window list, with no fixed
// window type unless the profile has one, on a desktop's and a phone's windows.
func windowFillTestRun(t *testing.T, body func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient)) {
	for name, strict := range map[string]bool{"desktop": false, "phone": true} {
		t.Run(name, func(t *testing.T) {
			stickyNamedTestBubble(t, func(t *testing.T, stickyNetwork *stickyNamedTestNetwork) {
				network := newWindowSearchTestNetwork(stickyNetwork)
				body(t, network, func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient {
					multi := newStickyNamedTestClientWithGenerator(t, stickyNetwork, network, profile, strict, configure...)
					network.setWindows(multi)
					return multi
				})
			})
		})
	}
}

// With no fixed window type the first exit connects. The windows are filled
// only once each of them holds its target.
func TestWindowsAreFilledOnlyOnceEachHoldsItsTarget(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		// one provider answers at once, the others take a while
		network.addProvider(true)
		for range 20 {
			network.addProviderWithAnswerDelay(2 * time.Second)
		}
		multi := connect(nil)
		connectedUnfilled := false
		start := time.Now()
		for {
			filled, _, minSatisfied := windowFillTestState(multi)
			quality := multi.windows[WindowTypeQuality].hardMinimumClientCount(false)
			speed := multi.windows[WindowTypeSpeed].hardMinimumClientCount(false)
			if filled {
				if quality < 6 || speed < 1 {
					t.Fatalf("filled with %d quality and %d speed exits", quality, speed)
				}
				break
			}
			connectedUnfilled = connectedUnfilled || minSatisfied
			if 2*time.Minute < time.Since(start) {
				t.Fatalf("not filled with %d quality and %d speed exits", quality, speed)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !connectedUnfilled {
			t.Error("the windows were never connected before they were filled")
		}
	})
}

// Where the platform has fewer providers than the window looks for, the window
// is filled once it holds them and nobody else is on offer.
func TestWindowWithAllThereIsIsFilled(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		network.addProvider(true)
		multi := connect(unfixedTestProfile(WindowTypeQuality))
		windowFillTestWait(t, "one provider offered", multi, time.Minute, windowFillTestAny)
	})
}

// A window of at least six exits.
func windowFillTestSixProfile() *PerformanceProfile {
	return windowFillTestSixProfileOf(WindowTypeQuality)
}

func windowFillTestSixProfileOf(windowType WindowType) *PerformanceProfile {
	return &PerformanceProfile{
		WindowType: windowType,
		WindowSize: WindowSizeSettings{WindowSizeMin: 6, WindowSizeMax: 6},
	}
}

// A pass whose candidates all failed is no sign that the window holds all there
// is: two of six exits are not filled, for as long as the providers that fail
// are on offer, and the window fills up once others are.
func TestWindowWhoseCandidatesFailIsNotFilled(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		for range 2 {
			network.addProvider(true)
		}
		for range 6 {
			network.addDeadProvider()
		}
		multi := connect(windowFillTestSixProfile())
		quality := multi.windows[WindowTypeQuality]
		requireNoneShort := func(duration time.Duration) (filled bool) {
			t.Helper()
			for start := time.Now(); time.Since(start) < duration && !filled; time.Sleep(10 * time.Millisecond) {
				filled, _, _ = windowFillTestState(multi)
				if count := quality.hardMinimumClientCount(false); filled && count < 6 {
					t.Fatalf("filled with %d exits after %s", count, time.Since(start))
				}
			}
			return filled
		}
		requireNoneShort(10 * time.Minute)
		if count := quality.hardMinimumClientCount(false); count != 2 {
			t.Fatalf("the window holds %d exits, want the 2 that answer", count)
		}
		for range 10 {
			network.addProvider(true)
		}
		if !requireNoneShort(10 * time.Minute) {
			t.Errorf("not filled with %d exits", quality.hardMinimumClientCount(false))
		}
	})
}

// A shuffle where the platform has three providers for a window of six: the new
// formation is filled once all three are back, not with the first of them.
func TestWindowOfAllThereIsIsFilledAgainOnlyWithAllOfThem(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		// one provider answers at once, the others take a while
		network.addProvider(true)
		for range 2 {
			network.addProviderWithAnswerDelay(2 * time.Second)
		}
		multi := connect(windowFillTestSixProfile())
		quality := multi.windows[WindowTypeQuality]
		formGeneration := uint64(0)
		for _, what := range []string{"connected", "shuffled", "shuffled again"} {
			after := formGeneration
			formGeneration = windowFillTestWait(t, what, multi, 10*time.Minute, func(formGenerationNow uint64) bool {
				return what == "connected" || after < formGenerationNow
			})
			if count := quality.hardMinimumClientCount(false); count != 3 {
				t.Fatalf("%s: filled with %d of the 3 exits there are", what, count)
			}
			// past the search that found nobody else
			time.Sleep(5 * time.Minute)
			multi.Shuffle()
		}
	})
}

// A shuffle that ends an exit once the pass has cleared the ended ones away: the
// pass's requests leave the exit's provider out, so that nobody else is offered
// doesn't mean the window holds all there is.
func TestWindowShuffledAsItsPassBeginsIsFilledOnlyWithAllThereIs(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		for range 3 {
			network.addProvider(true)
		}
		multi := connect(windowFillTestSixProfile())
		quality := multi.windows[WindowTypeQuality]
		formGeneration := windowFillTestWait(t, "connected", multi, time.Minute, windowFillTestAny)
		// past the search that found nobody else
		time.Sleep(5 * time.Minute)

		// the window's pass clears two ended exits away, and the shuffle comes
		// before it looks for others
		removedCount := atomic.Int64{}
		unwatch := quality.monitor.addMonitorEventRelay(func(providerEvents map[Id]*ProviderEvent, _ bool) {
			for _, providerEvent := range providerEvents {
				if providerEvent.State == ProviderStateRemoved {
					removedCount.Add(1)
				}
			}
		})
		defer unwatch()
		shuffled := atomic.Bool{}
		network.setFixedAsked(func() {
			if removedCount.Load() == 2 && shuffled.CompareAndSwap(false, true) {
				multi.Shuffle()
			}
		})
		exits := quality.unorderedClients()
		if len(exits) != 3 {
			t.Fatalf("the window holds %d exits, want 3", len(exits))
		}
		for _, exit := range exits[:2] {
			exit.Cancel()
		}
		windowFillTestWait(t, "shuffled", multi, 10*time.Minute, func(formGenerationNow uint64) bool {
			return formGeneration < formGenerationNow
		})
		if !shuffled.Load() {
			t.Fatal("not shuffled as the pass began")
		}
		if count := quality.hardMinimumClientCount(false); count != 3 {
			t.Errorf("filled with %d of the 3 exits there are", count)
		}
	})
}

// The window held all there was, others are offered since, and the user chooses
// a larger size, which keeps the exits: the new formation is filled by its own
// search, not by what the one before had found.
func TestWindowOfAllThereIsIsFilledUnderALargerSizeOnlyByItsOwnSearch(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		network.addProvider(true)
		multi := connect(unfixedTestProfile(WindowTypeQuality))
		quality := multi.windows[WindowTypeQuality]
		formGeneration := windowFillTestWait(t, "one provider offered", multi, time.Minute, windowFillTestAny)
		// past the search that found nobody else
		time.Sleep(5 * time.Minute)
		for range 10 {
			network.addProviderWithAnswerDelay(2 * time.Second)
		}
		if err := multi.SetPerformanceProfile(windowFillTestSixProfile()); err != nil {
			t.Fatal(err)
		}
		windowFillTestWait(t, "a larger size chosen", multi, 10*time.Minute, func(formGenerationNow uint64) bool {
			return formGeneration < formGenerationNow
		})
		if count := quality.hardMinimumClientCount(false); count < 6 {
			t.Errorf("filled with %d exits, want 6 at least", count)
		}
	})
}

// What makes a window hold every provider there is, one step at a time: a pass
// that is offered nobody, leaves nobody out, neither by name nor as an exit that
// has ended, and admits whomever it tried, for as long as its formation lasts and
// nobody else is offered or joins.
func TestWindowHoldsAllThereIsOnlyWhenItsPassSaysSo(t *testing.T) {
	type step func(window *multiClientWindow, formation *windowFormation)
	begin := func(window *multiClientWindow, formation *windowFormation) { window.beginSearch() }
	start := func(window *multiClientWindow, formation *windowFormation) { formation.start() }
	admit := func(window *multiClientWindow, formation *windowFormation) { window.notePoolAdmission() }
	answer := func(offered bool, leftOutCount int) step {
		return func(window *multiClientWindow, formation *windowFormation) {
			window.notePoolAnswer(window.searchPass(), offered, leftOutCount)
		}
	}
	lateAnswer := func(window *multiClientWindow, formation *windowFormation) {
		window.notePoolAnswer(window.searchPass()-1, false, 0)
	}
	settle := func(triedCount int, failedCount int, admittedCount int) step {
		return func(window *multiClientWindow, formation *windowFormation) {
			window.settleSearch(triedCount, failedCount, admittedCount)
		}
	}
	endedCtx, end := context.WithCancel(context.Background())
	end()
	endedExit := reputationTestClient(DestinationStats{})
	endedExit.ctx = endedCtx
	endedExitId := NewId()
	exitEnds := func(window *multiClientWindow, formation *windowFormation) {
		window.clients[endedExitId] = endedExit
	}
	exitCleared := func(window *multiClientWindow, formation *windowFormation) {
		delete(window.clients, endedExitId)
	}
	for _, test := range []struct {
		name  string
		steps []step
		held  bool
	}{
		{"nobody else offered", []step{begin, answer(false, 0), settle(0, 0, 0)}, true},
		{"nobody beside the ones it admitted", []step{begin, answer(true, 0), answer(false, 0), admit, settle(3, 0, 3)}, true},
		{"no answer", []step{begin, settle(0, 0, 0)}, false},
		{"every candidate failed", []step{begin, answer(true, 0), settle(4, 4, 0)}, false},
		{"nobody else offered, and one candidate failed", []step{begin, answer(false, 0), settle(3, 1, 2)}, false},
		{"a candidate still evaluated", []step{begin, answer(false, 0), settle(3, 0, 2)}, false},
		{"some left out", []step{begin, answer(false, 2), settle(0, 0, 0)}, false},
		{"the answer to the pass before", []step{begin, begin, lateAnswer, settle(0, 0, 0)}, false},
		{"offered since", []step{begin, answer(false, 0), settle(0, 0, 0), begin, answer(true, 0)}, false},
		{"left out since", []step{begin, answer(false, 0), settle(0, 0, 0), begin, answer(false, 1)}, false},
		{"admitted since", []step{begin, answer(false, 0), settle(0, 0, 0), admit}, false},
		{"found again", []step{begin, answer(false, 0), settle(0, 0, 0), begin, answer(true, 0), answer(false, 0), admit, settle(1, 0, 1)}, true},
		{"a new formation since", []step{begin, answer(false, 0), settle(0, 0, 0), start}, false},
		{"a new formation during the pass", []step{begin, start, answer(false, 0), settle(0, 0, 0)}, false},
		{"an exit that ended still in the window", []step{exitEnds, begin, answer(false, 0), settle(0, 0, 0)}, false},
		{"an exit ended after the answer", []step{begin, answer(false, 0), exitEnds, settle(0, 0, 0)}, false},
		{"found again once the ended exit is cleared away", []step{exitEnds, begin, answer(false, 0), settle(0, 0, 0), exitCleared, begin, answer(false, 0), settle(0, 0, 0)}, true},
		{"found again in the new formation", []step{begin, start, answer(false, 0), settle(0, 0, 0), begin, answer(false, 0), settle(0, 0, 0)}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			formation := newWindowFormation()
			window := &multiClientWindow{clients: map[Id]*multiClientChannel{
				NewId(): reputationTestClient(DestinationStats{}),
				NewId(): reputationTestClient(DestinationStats{}),
			}}
			window.formation.Store(formation)
			for _, step := range test.steps {
				step(window, formation)
			}
			if held := window.holdsPool(formation.currentGeneration()); held != test.held {
				t.Errorf("held=%t, want %t", held, test.held)
			}
		})
	}
}

// The window's exits end and the windows start over while a pass publishes: what
// the window held before does not fill the new formation.
func TestExitsThatEndWhileTheFillIsPublishedDoNotFillTheNewFormation(t *testing.T) {
	formation := newWindowFormation()
	window := &multiClientWindow{
		windowType: WindowTypeQuality,
		clients:    map[Id]*multiClientChannel{},
		monitor:    NewRemoteUserNatMultiClientMonitorWithDefaults(),
	}
	window.formation.Store(formation)
	exit := reputationTestClient(DestinationStats{})
	ending := &windowFillTestEndingContext{Context: context.Background(), done: make(chan struct{})}
	exit.ctx = ending
	window.clients[NewId()] = exit
	plan := windowFillPlan{targetSize: 1}

	window.publishFill(plan)
	if event := window.monitor.WindowExpandEvent(); !event.Filled || event.FormGeneration != 0 {
		t.Fatalf("filled=%t in formation %d with its exit, want true 0", event.Filled, event.FormGeneration)
	}

	// each read of the window's exits looks at the exit's end once or more: the
	// second look is after the first count, whatever is counted first
	ending.endAtLook(2, formation.start)
	window.publishFill(plan)
	if !exit.IsDone() {
		t.Fatal("the exit did not end")
	}
	if event := window.monitor.WindowExpandEvent(); event.Filled || event.FormGeneration != 1 {
		t.Errorf("filled=%t in formation %d with no exit, want false 1", event.Filled, event.FormGeneration)
	}
}

// Ends at the given look at its end, after which it calls ended. Not safe for
// concurrent use.
type windowFillTestEndingContext struct {
	context.Context
	done chan struct{}
	// the looks left before the end, zero for no end to come
	lookCount int
	ended     func()
}

func (self *windowFillTestEndingContext) endAtLook(lookCount int, ended func()) {
	self.lookCount = lookCount
	self.ended = ended
}

func (self *windowFillTestEndingContext) Done() <-chan struct{} {
	if 0 < self.lookCount {
		self.lookCount -= 1
		if self.lookCount == 0 {
			close(self.done)
			self.ended()
		}
	}
	return self.done
}

// A cold device's window holds its hold's one exit, not what it looks for.
func TestWindowHeldColdIsNotFilled(t *testing.T) {
	// with one window used, its hold's exit is all the device's windows hold,
	// and with no spare it is also the held window's whole target
	for name, test := range map[string]struct {
		profile         *PerformanceProfile
		standingReserve bool
	}{
		"every window":         {nil, true},
		"one window":           {unfixedTestProfile(WindowTypeQuality), true},
		"one window, no spare": {unfixedTestProfile(WindowTypeQuality), false},
	} {
		t.Run(name, func(t *testing.T) {
			windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
				for range 20 {
					network.addProvider(true)
				}
				carried := make(chan struct{})
				multi := connect(test.profile, func(settings *MultiClientSettings) {
					settings.StandingReserve = test.standingReserve
					settings.UserTrafficCarried = func() bool {
						select {
						case <-carried:
							return true
						default:
							return false
						}
					}
				})
				connected := false
				for range 6000 {
					filled, _, minSatisfied := windowFillTestState(multi)
					if filled {
						t.Fatal("filled while held cold")
					}
					connected = connected || minSatisfied
					time.Sleep(10 * time.Millisecond)
				}
				_, formGeneration, _ := windowFillTestState(multi)
				if !connected {
					t.Fatal("not connected while held cold")
				}
				close(carried)
				multi.NoteUserActivity()
				if after := windowFillTestWait(t, "the hold ended", multi, time.Minute, windowFillTestAny); after != formGeneration {
					t.Errorf("the hold's end changed the formation: %d -> %d", formGeneration, after)
				}
			})
		})
	}
}

// One exit replaced is the same formation. A shuffle, another window type, and
// the loss of every exit are new ones, each filled again.
func TestFormationChangesOnlyAsTheWindowsStartOver(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		for range 40 {
			network.addProvider(true)
		}
		multi := connect(nil)
		formGeneration := windowFillTestWait(t, "connected", multi, time.Minute, windowFillTestAny)

		// the speed window's exits all go, and the quality window's stay
		for _, client := range multi.windows[WindowTypeSpeed].unorderedClients() {
			multi.DropExit(client.ClientId())
		}
		multi.RemoveProvider(multi.windows[WindowTypeQuality].unorderedClients()[0].Destination().Tail())
		time.Sleep(time.Minute)
		if after := windowFillTestWait(t, "some exits replaced", multi, time.Minute, windowFillTestAny); after != formGeneration {
			t.Errorf("replacing some exits changed the formation: %d -> %d", formGeneration, after)
		}
		multi.NotifyNetworkChanged()
		time.Sleep(time.Second)
		if after := windowFillTestWait(t, "the network changed", multi, time.Minute, windowFillTestAny); after != formGeneration {
			t.Errorf("a network change changed the formation: %d -> %d", formGeneration, after)
		}

		// all but one exit removed at once, as an app removes slow ones
		providers := map[Id]bool{}
		for _, windowType := range []WindowType{WindowTypeQuality, WindowTypeSpeed} {
			for _, client := range multi.windows[windowType].unorderedClients() {
				providers[client.Destination().Tail()] = true
			}
		}
		for provider := range providers {
			if 1 < len(providers) {
				delete(providers, provider)
				multi.RemoveProvider(provider)
			}
		}
		if filled, _, _ := windowFillTestState(multi); filled {
			time.Sleep(time.Millisecond)
		}
		if filled, _, _ := windowFillTestState(multi); filled {
			t.Error("filled as all but one exit went")
		}
		if after := windowFillTestWait(t, "all but one exit removed", multi, time.Minute, windowFillTestAny); after != formGeneration {
			t.Errorf("removing all but one exit changed the formation: %d -> %d", formGeneration, after)
		}

		newer := func(formGenerationNow uint64) bool { return formGeneration < formGenerationNow }
		multi.Shuffle()
		formGeneration = windowFillTestWait(t, "shuffled", multi, time.Minute, newer)
		if err := multi.SetPerformanceProfile(unfixedTestProfile(WindowTypeSpeed)); err != nil {
			t.Fatal(err)
		}
		formGeneration = windowFillTestWait(t, "streaming chosen", multi, time.Minute, newer)
		for _, window := range multi.windows {
			for _, client := range window.unorderedClients() {
				multi.DropExit(client.ClientId())
			}
		}
		windowFillTestWait(t, "every exit lost", multi, 5*time.Minute, newer)
	})
}

// The merged event is filled only when every window the profile uses was filled
// in the newest formation.
func TestMergedFillWaitsForEveryActiveWindowOfTheNewestFormation(t *testing.T) {
	quality := NewRemoteUserNatMultiClientMonitorWithDefaults()
	speed := NewRemoteUserNatMultiClientMonitorWithDefaults()
	merged := NewMergedMultiClientMonitor([]MultiClientMonitor{quality, speed})
	require := func(what string, filled bool, formGeneration uint64) {
		t.Helper()
		event := merged.WindowExpandEvent()
		if event.Filled != filled || event.FormGeneration != formGeneration {
			t.Errorf("%s: filled=%t formation=%d, want %t %d", what, event.Filled, event.FormGeneration, filled, formGeneration)
		}
	}
	require("nothing published", false, 0)
	speed.setFill(true, false, 0)
	require("one of two filled", false, 0)
	quality.setFill(true, false, 0)
	require("both filled", true, 0)
	speed.setFill(true, false, 1)
	require("one filled in an older formation", false, 1)
	quality.setFill(true, false, 1)
	require("both filled in the newest", true, 1)
	speed.setFill(false, false, 1)
	require("one short", false, 1)
	speed.setFill(false, true, 1)
	require("the short one unused", true, 1)
	quality.addWindowExpandEvent(true, 6, false, false, false)
	require("a size published after the fill", true, 1)

	// the next profile may use the window that was unused: what it last
	// published says nothing of the new formation
	quality.setFill(true, false, 2)
	require("the unused one heard nothing of the newest formation", false, 2)
	// it learns that it is used before its size is published
	speed.addWindowExpandEvent(false, 0, false, false, true)
	speed.setFill(false, false, 2)
	require("the unused one is used, its size not published", false, 2)
	speed.setFill(false, true, 2)
	require("the unused one is unused in the newest formation", true, 2)

	speed.setFill(false, true, 3)
	quality.setFill(false, true, 3)
	require("every window unused", false, 3)
}

// A pass that began under a smaller profile does not fill the formation of a
// larger one, whatever it still admits: a window reads filled in the new
// formation only with the new target.
func TestPassOfTheProfileBeforeDoesNotFillTheNewFormation(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		// one provider answers at once, the others while the profile changes
		network.addProvider(true)
		for range 20 {
			network.addProviderWithAnswerDelay(3 * time.Second)
		}
		multi := connect(unfixedTestProfile(WindowTypeQuality))
		quality := multi.windows[WindowTypeQuality]
		waitStickyNamedTestExits(t, "the first exit", multi, time.Minute, func(exits map[Id]Id) bool {
			return 0 < len(exits)
		})
		filled, formGeneration, _ := windowFillTestState(multi)
		if filled {
			t.Fatal("filled at the first exit")
		}

		// read as it is published: the next pass corrects it at once
		var publishLock sync.Mutex
		publishedCount := 0
		shortCounts := []int{}
		quality.monitor.monitorEventCallbacks.Add(&monitorEventRelay{
			relay: func(map[Id]*ProviderEvent, bool) {
				event := quality.monitor.WindowExpandEvent()
				if event.FormGeneration == formGeneration {
					return
				}
				publishLock.Lock()
				defer publishLock.Unlock()
				publishedCount += 1
				if count := quality.hardMinimumClientCount(false); event.Filled && count < 6 {
					shortCounts = append(shortCounts, count)
				}
			},
		})
		if err := multi.SetPerformanceProfile(nil); err != nil {
			t.Fatal(err)
		}
		if after := windowFillTestWait(t, "every window chosen", multi, 2*time.Minute, windowFillTestAny); after == formGeneration {
			t.Error("the larger profile started no formation")
		}
		publishLock.Lock()
		defer publishLock.Unlock()
		if publishedCount == 0 {
			t.Error("the window published nothing in the new formation")
		}
		if 0 < len(shortCounts) {
			t.Errorf("the quality window read filled in the new formation with %v exits", shortCounts)
		}
	})
}

// The loss of every exit starts a formation in the window that sees it. The
// window the profile leaves unused, which looks at nothing for a while, does
// not hold the new formation back.
func TestUnusedWindowDoesNotHoldBackTheFormationAfterALoss(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		for range 40 {
			network.addProvider(true)
		}
		multi := connect(unfixedTestProfile(WindowTypeQuality))
		formGeneration := windowFillTestWait(t, "connected", multi, time.Minute, windowFillTestAny)
		quality := multi.windows[WindowTypeQuality]
		for _, client := range quality.unorderedClients() {
			multi.DropExit(client.ClientId())
		}
		start := time.Now()
		for event := quality.monitor.WindowExpandEvent(); !event.Filled || event.FormGeneration == formGeneration; event = quality.monitor.WindowExpandEvent() {
			if 5*time.Minute < time.Since(start) {
				t.Fatal("the window was not filled again")
			}
			time.Sleep(10 * time.Millisecond)
		}
		windowFillTestWait(t, "the used window filled again", multi, 100*time.Millisecond, func(formGenerationNow uint64) bool {
			return formGeneration < formGenerationNow
		})
	})
}

// The windows start over when every exit they held has ended, whichever window
// publishes first and whatever it holds by then, and only once.
func TestFormationStartsOverOnceEveryExitHasEnded(t *testing.T) {
	exits := func(count int) (dones []<-chan struct{}, end func()) {
		done := make(chan struct{})
		for range count {
			dones = append(dones, done)
		}
		return dones, sync.OnceFunc(func() { close(done) })
	}
	for name, publish := range map[string]func(formation *windowFormation, replacements []<-chan struct{}){
		"seen empty": func(formation *windowFormation, replacements []<-chan struct{}) {
			formation.note(WindowTypeQuality, nil)
			formation.note(WindowTypeSpeed, nil)
			formation.note(WindowTypeQuality, replacements)
		},
		"replaced before it was seen empty": func(formation *windowFormation, replacements []<-chan struct{}) {
			formation.note(WindowTypeQuality, replacements)
			formation.note(WindowTypeSpeed, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			formation := newWindowFormation()
			quality, endQuality := exits(3)
			speed, endSpeed := exits(1)
			replacements, _ := exits(2)
			formation.note(WindowTypeQuality, quality)
			formation.note(WindowTypeSpeed, speed)
			endQuality()
			if got := formation.note(WindowTypeQuality, nil); got != 0 {
				t.Errorf("one window lost its exits, the other holds one: formation %d, want 0", got)
			}
			endSpeed()
			publish(formation, replacements)
			if got := formation.note(WindowTypeSpeed, nil); got != 1 {
				t.Errorf("every exit ended: formation %d, want 1", got)
			}
		})
	}
}

package connect

import (
	"sync"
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
// is filled once its search says so.
func TestWindowWithAllThereIsIsFilled(t *testing.T) {
	windowFillTestRun(t, func(t *testing.T, network *windowSearchTestNetwork, connect func(profile *PerformanceProfile, configure ...func(settings *MultiClientSettings)) *RemoteUserNatMultiClient) {
		network.addProvider(true)
		multi := connect(unfixedTestProfile(WindowTypeQuality))
		windowFillTestWait(t, "one provider offered", multi, time.Minute, windowFillTestAny)
	})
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

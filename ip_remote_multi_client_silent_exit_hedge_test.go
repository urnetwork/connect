// The silent exit hedge (see ip_remote_multi_client_silent_exit_hedge.go), over
// the cold hold's harness: a hosted Pro device's windows over in-process
// providers in a synctest bubble. A silent provider passes its evaluation and
// answers no connection.
package connect

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The providers of a test's device, which it can turn silent by name.
type silentExitTestProviders struct {
	silent map[string]*atomic.Bool
	specs  []reraceExitSpec
}

func newSilentExitTestProviders() *silentExitTestProviders {
	providers := &silentExitTestProviders{silent: map[string]*atomic.Bool{}}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		silent := &atomic.Bool{}
		providers.silent[name] = silent
		providers.specs = append(providers.specs, reraceExitSpec{name: name, answer: func(*IpPath) reraceAnswer {
			if silent.Load() {
				return reraceSilent
			}
			return reraceAccept
		}})
	}
	return providers
}

func (self *silentExitTestProviders) setAll(silent bool) {
	for _, providerSilent := range self.silent {
		providerSilent.Store(silent)
	}
}

// The provider of the exit.
func silentExitTestProvider(h *reraceHarness, client *multiClientChannel) *reraceExit {
	h.t.Helper()
	for _, exit := range h.generator.exitList() {
		if exit.destination == client.Destination() {
			return exit
		}
	}
	h.t.Fatal("the exit has no provider")
	return nil
}

// A hosted Pro device over the providers. A nil budget is a device without the
// hedge.
func newSilentExitTestHarness(t *testing.T, providers *silentExitTestProviders, host *coldHoldTestHost, budget *SilentExitHedgeBudget, stats *ColdStartStats) (*reraceHarness, *coldHoldTestGenerator) {
	t.Helper()
	return newColdHoldTestHarnessOverExits(t, providers.specs, host, nil, func(settings *MultiClientSettings) {
		settings.SilentExitHedgeBudget = budget
		settings.ColdStartStats = stats
		settings.WindowClientStats = NewWindowClientStats()
	})
}

// Waits for the cold device's first exit and turns its provider silent.
func silenceFirstExit(h *reraceHarness, providers *silentExitTestProviders) *multiClientChannel {
	h.t.Helper()
	h.waitForExits(1)
	h.sleep(time.Second)
	first := h.liveChannels()[0]
	providers.silent[silentExitTestProvider(h, first).name].Store(true)
	return first
}

// A client's connect whose first SYN is sent now: it repeats the SYN on
// reraceSynSchedule through the given offset, whatever is answered.
func (self *reraceHarness) synsThrough(path *IpPath, last time.Duration) {
	start := time.Now()
	for _, offset := range reraceSynSchedule {
		if last < offset {
			return
		}
		self.sleep(start.Add(offset).Sub(time.Now()))
		self.syn(path)
	}
}

// The root cause of a hosted device's first connection that waits out a silent
// exit: the device is held at one exit until user traffic arrives, which cannot
// arrive over that exit, so each repeat of the SYN goes back to it. With the
// host's budget the lead window adds one exit SilentExitHedgeTimeout after the
// first SYN, and the connection completes over it then, without another SYN of
// its client. The first exit is still in its window, and no second hedge
// follows.
func TestColdDeviceConnectsPastASilentFirstExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		h, generator := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), stats)
		first := silenceFirstExit(h, providers)

		path := reraceFlow(4, 0, 42100)
		synCount, elapsed, ok := h.connect(path)
		if !ok {
			t.Fatal("the first connection never completed")
		}
		hedgeTimeout := DefaultMultiClientSettings().SilentExitHedgeTimeout
		if synCount != 3 || elapsed < hedgeTimeout || hedgeTimeout+500*time.Millisecond < elapsed {
			t.Fatalf("the first connection completed after SYN %d and %s, want after SYN 3 and %s", synCount, elapsed, hedgeTimeout)
		}
		if bound := h.boundTo(path); bound == nil || bound == first {
			t.Fatal("the connection is not on the added exit")
		}
		if first.IsDone() {
			t.Fatal("the hedge removed the first exit")
		}
		h.sleep(20 * time.Second)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeSpeed), 0)
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 2)
		counts := stats.Counts()
		if counts.Devices != 1 || counts.Starts != 1 || counts.HedgeExits != 1 || counts.HedgesRefused != 0 ||
			counts.Candidates != 2 || counts.FirstExitAnswers.Count != 0 || counts.AddedExitAnswers.Count != 1 ||
			counts.AddedExitAnswers.CumulativeCounts[3] != 0 || counts.AddedExitAnswers.CumulativeCounts[5] != 1 {
			t.Fatalf("the device's start counted as %+v", counts)
		}
		// the first exit and the added one, until the device ends
		AssertEqual(t, counts.HeldExits, int64(2))
		h.multiClient.Close()
		h.sleep(time.Second)
		AssertEqual(t, stats.Counts().HeldExits, int64(0))
	})
}

// The same device without the hedge: the connection waits until the silent
// exit's window takes another one, for the SYN at 15 s.
func TestColdDeviceWithoutTheHedgeWaitsOutASilentFirstExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		h, _ := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, nil, stats)
		silenceFirstExit(h, providers)

		_, elapsed, ok := h.connect(reraceFlow(4, 0, 42101))
		if ok && elapsed < reraceSynSchedule[4] {
			t.Fatalf("the first connection completed after %s with no exit but the silent one", elapsed)
		}
		if counts := stats.Counts(); counts.HedgeExits != 0 || counts.Starts != 1 {
			t.Fatalf("the device's start counted as %+v", counts)
		}
	})
}

// Two silent exits: the other window's added exit gets the waiting connection
// at once too, beside the two that have not answered.
func TestColdDeviceConnectsPastTwoSilentExits(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		providers.setAll(true)
		h, generator := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), stats)
		h.waitForExits(1)
		h.sleep(time.Second)
		time.AfterFunc(6*time.Second, func() {
			built := map[string]bool{}
			for _, client := range h.liveChannels() {
				built[silentExitTestProvider(h, client).name] = true
			}
			for name, silent := range providers.silent {
				silent.Store(built[name])
			}
		})
		path := reraceFlow(4, 0, 42107)
		synCount, elapsed, ok := h.connect(path)
		secondTimeout := DefaultMultiClientSettings().SilentExitSecondHedgeTimeout
		if !ok || synCount != 4 || elapsed < secondTimeout || secondTimeout+500*time.Millisecond < elapsed {
			t.Fatalf("the first connection completed %t after SYN %d and %s, want after SYN 4 and %s", ok, synCount, elapsed, secondTimeout)
		}
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 3)
		if counts := stats.Counts(); counts.HedgeExits != 2 || counts.AddedExitAnswers.Count != 1 {
			t.Fatalf("the device's start counted as %+v", counts)
		}
	})
}

// A hedge asks for an exit that is none of the device's and of none of their
// parties, in either window, though the first exit is warned by then; at any
// other time a window's requests name its own exits alone.
func TestSilentExitHedgeNamesTheExitsTheDeviceHolds(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers := newSilentExitTestProviders()
		h, _ := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), nil)
		first := silenceFirstExit(h, providers)
		h.syn(reraceFlow(4, 0, 42115))

		first.setWarning(true, warnUnhealthy)
		coldStart, speed := h.multiClient.coldStart, h.multiClient.windows[WindowTypeSpeed]
		if named := speed.windowListDestinations(); len(named) != 0 {
			t.Fatalf("a window that builds nothing names %d exits", len(named))
		}
		hedgeTime := time.Now().Add(DefaultMultiClientSettings().SilentExitSecondHedgeTimeout)
		coldStart.synTime.Store(&hedgeTime)
		for _, windowType := range []WindowType{WindowTypeQuality, WindowTypeSpeed} {
			window := h.multiClient.windows[windowType]
			if hedge, _ := coldStart.hedge(hedgeTime, windowType, windowType == WindowTypeQuality, true); !hedge {
				t.Fatalf("the %v window does not hedge", windowType)
			}
			if named := window.windowListDestinations(); len(named) != 1 || named[0] != first.Destination() {
				t.Errorf("the %v window's request names %v, want the first exit", windowType, named)
			}
			if excluded, _, _ := window.discoveryRoundExclusions(false, nil); !excluded[first.Destination()] {
				t.Errorf("the %v window's request does not exclude the first exit", windowType)
			}
		}
	})
}

// Two exits hold the connection's SYN, and only that: the client's request goes
// through the one that answered, and the other's connection is reset.
func TestSilentExitHedgeSendsTheRequestThroughOneExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers := newSilentExitTestProviders()
		h, _ := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), nil)
		first := silentExitTestProvider(h, silenceFirstExit(h, providers))

		path := reraceFlow(4, 0, 42108)
		if _, _, ok := h.connect(path); !ok {
			t.Fatal("the first connection never completed")
		}
		added := silentExitTestProvider(h, h.boundTo(path))
		request := []byte("request")
		h.send(reraceSegment(path, 0, request))
		h.sleep(5 * time.Second)

		if first == added || len(first.syns(path)) == 0 || len(added.syns(path)) != 1 {
			t.Fatalf("the first exit got %d SYNs and the added one %d", len(first.syns(path)), len(added.syns(path)))
		}
		requestCount := 0
		for _, packet := range added.received(path) {
			if 0 < len(packet.payload) {
				requestCount += 1
			}
		}
		if requestCount != 1 {
			t.Errorf("the added exit got the request %d times, want once", requestCount)
		}
		reset := false
		for _, packet := range first.received(path) {
			reset = reset || packet.path.Rst
			if !packet.path.Syn && !packet.path.Rst || 0 < len(packet.payload) {
				t.Errorf("the first exit got more than the SYN: %+v with %d bytes", packet.path, len(packet.payload))
			}
		}
		if !reset {
			t.Error("the first exit's connection was not reset")
		}
	})
}

// A refused connection is an answer: the exit works and the destination says
// no, so nothing is hedged.
func TestSilentExitHedgeTakesARefusedConnectionForAnAnswer(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		h, generator := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), stats)
		first := silenceFirstExit(h, providers)

		path := reraceFlow(4, 0, 42109)
		h.syn(path)
		silentExitTestProvider(h, first).sendTo(first.ClientId(), reraceTcpPacket(path.Reverse(), tcpFlagRst|tcpFlagAck, 0, path.SequenceNumber+1, nil))
		// the client connects again, with a silent exit
		h.sleep(time.Second)
		h.synsThrough(reraceFlow(4, 0, 42110), 15*time.Second)
		if len(h.delivered(path)) != 1 {
			t.Fatalf("the client got %d packets for its refused connection, want the reset", len(h.delivered(path)))
		}
		if counts := stats.Counts(); counts.HedgeExits != 0 || counts.HedgesRefused != 0 || counts.FirstExitAnswers.Count != 1 {
			t.Fatalf("the device's start counted as %+v", counts)
		}
		if coldHoldTestExits(h, WindowTypeSpeed) != 0 {
			_, _, mints, _ := generator.counts()
			t.Fatalf("the refused connection was hedged, with %d mints", mints)
		}
	})
}

// A device whose client gave up adds no exit; when the client comes back, its
// SYN finds the hedge due.
func TestSilentExitHedgeWaitsForAClientThatStillSends(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		h, _ := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), stats)
		silenceFirstExit(h, providers)

		h.syn(reraceFlow(4, 0, 42111))
		h.sleep(12 * time.Second)
		if counts := stats.Counts(); counts.HedgeExits != 0 || counts.HedgesRefused != 0 || counts.Starts != 1 {
			t.Fatalf("a device with no client counted as %+v", counts)
		}
		h.syn(reraceFlow(4, 0, 42112))
		h.sleep(500 * time.Millisecond)
		if counts := stats.Counts(); counts.HedgeExits != 2 || counts.Starts != 1 {
			t.Fatalf("a device whose client came back counted as %+v", counts)
		}
	})
}

// The bound when there is nothing to add: with one provider that takes clients
// and the others' evaluations failing, the hedge ends for good after
// SilentExitHedgeBuildTimeout, with a few candidates tried. Windows that form
// in full are bound by the expansion's own backoff, whose count is logged.
func TestSilentExitHedgeGivesUpWithoutAnotherProvider(t *testing.T) {
	candidateCounts := func(host *coldHoldTestHost, budget *SilentExitHedgeBudget, failing bool) (candidates uint64, late uint64) {
		GetMessagePoolAggregateStats()
		synctest.Test(t, func(t *testing.T) {
			providers, stats := newSilentExitTestProviders(), NewColdStartStats()
			if !failing {
				providers.specs = providers.specs[:1]
			} else if host == nil {
				// its windows would hold every exit before the first was silent
				for i := range providers.specs[1:] {
					providers.specs[1+i].failEvaluations = 1 << 20
				}
			}
			h, _ := newSilentExitTestHarness(t, providers, host, budget, stats)
			if host == nil {
				h.sleep(5 * time.Second)
				providers.silent[providers.specs[0].name].Store(true)
			} else {
				first := silentExitTestProvider(h, silenceFirstExit(h, providers))
				for _, exit := range h.generator.exitList() {
					if exit != first {
						exit.failNextEvaluations(1 << 20)
					}
				}
			}
			h.synsThrough(reraceFlow(4, 0, 42113), 15*time.Second)
			h.sleep(5 * time.Second)
			candidates = stats.Counts().Candidates
			h.synsThrough(reraceFlow(4, 1, 42114), 31*time.Second)
			late = stats.Counts().Candidates - candidates
			if counts := stats.Counts(); counts.HedgeExits != 0 {
				t.Errorf("the hedges added %d exits, want none", counts.HedgeExits)
			}
		})
		return candidates, late
	}
	for _, failing := range []bool{false, true} {
		heldCandidates, heldLate := candidateCounts(&coldHoldTestHost{}, nil, failing)
		candidates, late := candidateCounts(&coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), failing)
		fullCandidates, fullLate := candidateCounts(nil, nil, failing)
		t.Logf("candidates in the first 20 s and the next 31 s: held %d and %d, hedged %d and %d, in full %d and %d",
			heldCandidates, heldLate, candidates, late, fullCandidates, fullLate)
		if heldCandidates+heldLate+8 < candidates+late {
			t.Errorf("without another provider the hedges tried %d candidates and then %d, against %d and %d without them", candidates, late, heldCandidates, heldLate)
		}
	}
}

// The pass of a hedge that finds no exit ends with the hedge, and not after
// WindowExpandTimeout.
func TestSilentExitHedgeEndsItsPassWhenItGivesUp(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, settings := newSilentExitTestProviders(), DefaultMultiClientSettings()
		providers.specs = providers.specs[:1]
		h, _ := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), nil)
		silenceFirstExit(h, providers)
		start := time.Now()
		h.synsThrough(reraceFlow(4, 0, 42116), 7*time.Second)
		for _, c := range []struct {
			windowType   WindowType
			hedgeTimeout time.Duration
		}{
			{WindowTypeQuality, settings.SilentExitHedgeTimeout},
			{WindowTypeSpeed, settings.SilentExitSecondHedgeTimeout},
		} {
			endTime := start.Add(c.hedgeTimeout + settings.SilentExitHedgeBuildTimeout)
			h.sleep(time.Until(endTime) - 500*time.Millisecond)
			if !h.multiClient.coldStart.buildingExit(c.windowType) {
				t.Errorf("the %v window builds no exit before its hedge gives up", c.windowType)
			}
			h.sleep(time.Second)
			if h.multiClient.coldStart.buildingExit(c.windowType) {
				t.Errorf("the %v window still asks for an exit once its hedge gave up", c.windowType)
			}
		}
	})
}

// The hedge's time to build counts from its grant, not from each pass: a window
// that lost its silent exit meanwhile and holds a new one doesn't hedge again.
func TestSilentExitHedgeStaysGivenUpOnceItsWindowIsReadyAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultMultiClientSettings()
		settings.UserTrafficCarried = func() bool { return false }
		settings.SilentExitHedgeBudget = NewSilentExitHedgeBudgetWithDefaults()
		coldStart := newDeviceColdStart(settings, false)
		coldStart.noteSyn()
		time.Sleep(settings.SilentExitHedgeTimeout)
		// the client still sends
		coldStart.noteSyn()
		if hedge, _ := coldStart.hedge(time.Now(), WindowTypeQuality, true, true); !hedge {
			t.Fatal("the lead window doesn't hedge its silent exit")
		}
		time.Sleep(settings.SilentExitHedgeBuildTimeout)
		if hedge, _ := coldStart.hedge(time.Now(), WindowTypeQuality, true, false); hedge {
			t.Fatal("a window without its exit hedges")
		}
		for range 2 {
			if hedge, _ := coldStart.hedge(time.Now(), WindowTypeQuality, true, true); hedge {
				t.Fatalf("the hedge builds again %v after its grant", time.Since(*coldStart.startTime.Load())-settings.SilentExitHedgeTimeout)
			}
			time.Sleep(settings.SilentExitHedgeBuildTimeout)
		}
	})
}

// A slow exit is not a dead one: when the added exit has not answered either,
// the first exit's late answer has the connection, at its own time, though the
// SYN went out again since, and the connection stays there.
func TestSilentExitHedgeKeepsASlowFirstExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		holds := map[string]*reraceProviderHold{}
		for i := range providers.specs {
			hold := newReraceProviderHold()
			holds[providers.specs[i].name] = hold
			providers.specs[i].providerHold = hold
		}
		h, generator := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), stats)
		h.waitForExits(1)
		h.sleep(time.Second)
		first := h.liveChannels()[0]
		slowProvider := silentExitTestProvider(h, first)
		hold := holds[slowProvider.name]
		hold.set(true)
		providers.setAll(true)
		providers.silent[slowProvider.name].Store(false)

		slow := DefaultMultiClientSettings().SilentExitHedgeTimeout + 2*time.Second
		time.AfterFunc(slow, func() {
			hold.set(false)
		})
		path := reraceFlow(4, 0, 42102)
		_, elapsed, ok := h.connect(path)
		if !ok || elapsed < slow || slow+reraceSettle < elapsed {
			t.Fatalf("the first connection completed %t after %s, want over the slow exit at %s", ok, elapsed, slow)
		}
		if h.boundTo(path) != first || first.IsDone() {
			t.Fatal("the connection is not on the slow first exit")
		}
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 2)
		if counts := stats.Counts(); counts.HedgeExits != 1 || counts.FirstExitAnswers.Count != 1 || counts.AddedExitAnswers.Count != 0 {
			t.Fatalf("the device's start counted as %+v", counts)
		}
	})
}

// An exit that answers the device's first connection is never hedged, however
// long the device stays without user traffic to its host. The answer comes just
// before the hedge is due, so the client's last SYN is recent then, and only
// the answer keeps the window at one exit.
func TestSilentExitHedgeAddsNothingOnceAFlowWasAnswered(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		hold := newReraceProviderHold()
		for i := range providers.specs {
			providers.specs[i].providerHold = hold
		}
		h, generator := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), stats)
		h.waitForExits(1)
		h.sleep(time.Second)
		hold.set(true)
		slow := DefaultMultiClientSettings().SilentExitHedgeTimeout - 500*time.Millisecond
		time.AfterFunc(slow, func() {
			hold.set(false)
		})
		synCount, elapsed, ok := h.connect(reraceFlow(4, 0, 42103))
		if !ok || synCount != 3 || elapsed < slow || slow+reraceSettle < elapsed {
			t.Fatalf("the first connection completed %t after SYN %d and %s, want after SYN 3 and %s", ok, synCount, elapsed, slow)
		}
		// a later connection the exit loses is not the device's first
		providers.setAll(true)
		h.syn(reraceFlow(4, 1, 42104))
		h.sleep(20 * time.Second)
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 1)
		if counts := stats.Counts(); counts.HedgeExits != 0 || counts.FirstExitAnswers.Count != 1 {
			t.Fatalf("the device's start counted as %+v", counts)
		}
	})
}

// The bound for one device: with every provider silent, the hedge adds one exit
// to each window and no more, however long the device keeps trying.
func TestSilentExitHedgeAddsAtMostOneExitToEachWindow(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers, stats := newSilentExitTestProviders(), NewColdStartStats()
		providers.setAll(true)
		h, generator := newSilentExitTestHarness(t, providers, &coldHoldTestHost{}, NewSilentExitHedgeBudgetWithDefaults(), stats)
		h.waitForExits(1)
		h.sleep(time.Second)

		settings := DefaultMultiClientSettings()
		path := reraceFlow(4, 0, 42105)
		h.synsThrough(path, 3*time.Second)
		h.sleep(settings.SilentExitHedgeTimeout - 3*time.Second - time.Millisecond)
		AssertEqual(t, coldHoldTestDeviceExits(h), 1)
		h.sleep(time.Second)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeQuality), 2)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeSpeed), 0)
		h.sleep(2 * time.Second)
		h.syn(path)
		h.sleep(settings.SilentExitSecondHedgeTimeout - settings.SilentExitHedgeTimeout - 2*time.Second)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeQuality), 2)
		AssertEqual(t, coldHoldTestExits(h, WindowTypeSpeed), 1)
		h.sleep(10 * time.Second)
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 3)

		for i := range 60 {
			h.syn(reraceFlow(4, 1+i, 42200+i))
			h.sleep(5 * time.Second)
			if exits := coldHoldTestDeviceExits(h); 3 < exits {
				t.Fatalf("the device holds %d exits, want at most 3", exits)
			}
		}
		if counts := stats.Counts(); counts.HedgeExits != 2 {
			t.Fatalf("the hedges added %d exits, want 2", counts.HedgeExits)
		}
	})
}

// The bound for a host: when every exit is silent at once and every device asks
// for both of its hedges, they add the budget's saved exits and its part of an
// exit for each device, not one or two for each.
func TestSilentExitHedgesOfAHostStayWithinTheBudget(t *testing.T) {
	budgetSettings := DefaultSilentExitHedgeBudgetSettings()
	if 0.25 < budgetSettings.ExitsPerDevice {
		t.Fatalf("each device adds %.2f exits to the budget, want at most a quarter", budgetSettings.ExitsPerDevice)
	}
	settings := DefaultMultiClientSettings()
	settings.UserTrafficCarried = func() bool { return false }
	settings.SilentExitHedgeBudget = NewSilentExitHedgeBudget(budgetSettings)
	settings.ColdStartStats = NewColdStartStats()

	deviceCount := 10000
	addedCount := 0
	for range deviceCount {
		coldStart := newDeviceColdStart(settings, false)
		coldStart.noteSyn()
		dueTime := coldStart.startTime.Load().Add(settings.SilentExitSecondHedgeTimeout)
		// each window asks, again and again
		for range 3 {
			// the client still sends
			coldStart.synTime.Store(&dueTime)
			for windowType, lead := range map[WindowType]bool{WindowTypeQuality: true, WindowTypeSpeed: false} {
				hedge, retryTime := coldStart.hedge(dueTime, windowType, lead, true)
				if hedge {
					addedCount += 1
					coldStart.noteExitAdded(windowType, &multiClientChannel{args: &multiClientChannelArgs{}})
				} else if !retryTime.IsZero() && !dueTime.Before(retryTime) {
					t.Fatal("a refused hedge asks again at once")
				}
			}
			dueTime = dueTime.Add(settings.SilentExitSecondHedgeTimeout)
		}
	}
	maxCount := int(budgetSettings.MaxSavedExits + budgetSettings.ExitsPerDevice*float64(deviceCount))
	if addedCount < maxCount-1 || maxCount < addedCount {
		t.Fatalf("%d devices added %d exits, want the budget's %d", deviceCount, addedCount, maxCount)
	}
	if counts := settings.ColdStartStats.Counts(); counts.HedgeExits != uint64(addedCount) || counts.HedgesRefused == 0 {
		t.Fatalf("the hedges counted as %+v", counts)
	}
}

// An app has no part in it: the default settings hold no budget and no
// counters, and a budget without the host's record of user traffic, which turns
// the cold hold on, hedges nothing. Its windows form in full, and a silent exit
// adds none to them.
func TestSilentExitHedgeNeedsAHostsColdDevice(t *testing.T) {
	settings := DefaultMultiClientSettings()
	if settings.SilentExitHedgeBudget != nil || settings.ColdStartStats != nil {
		t.Fatal("the default settings hedge or count a device's start")
	}
	if newDeviceColdStart(settings, false) != nil {
		t.Fatal("an app keeps a record of its start")
	}
	settings.SilentExitHedgeBudget = NewSilentExitHedgeBudgetWithDefaults()
	if newDeviceColdStart(settings, false) != nil {
		t.Fatal("a device that is not held hedges")
	}
	settings.UserTrafficCarried = func() bool { return false }
	if newDeviceColdStart(settings, true) != nil {
		t.Fatal("a fixed destination hedges")
	}
	if newDeviceColdStart(settings, false) == nil {
		t.Fatal("a held device does not hedge")
	}

	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		providers := newSilentExitTestProviders()
		providers.setAll(true)
		h, generator := newSilentExitTestHarness(t, providers, nil, NewSilentExitHedgeBudgetWithDefaults(), nil)
		h.sleep(2 * time.Second)
		h.syn(reraceFlow(4, 0, 42106))
		h.sleep(12 * time.Second)
		// a silent exit may be warned by now
		for windowType, want := range map[WindowType]int{WindowTypeQuality: 5, WindowTypeSpeed: 1} {
			installedCount, _ := strictHandoverTestCounts(h.multiClient.windows[windowType])
			AssertEqual(t, installedCount, want)
		}
		_, _, mints, _ := generator.counts()
		AssertEqual(t, mints, 6)
	})
}

// An added exit raises what the pass builds toward and never what the window
// needs to read as ready, and the window's own size bounds it.
func TestSilentExitHedgeLeavesTheWindowsMinimum(t *testing.T) {
	hedged := windowColdHold{held: true, target: 1, added: 1}
	if target, minimum := hedged.targets(5, 5); target != 2 || minimum != 1 {
		t.Errorf("a hedged window of 5 builds toward %d and needs %d, want 2 and 1", target, minimum)
	}
	if target, minimum := hedged.targets(1, 1); target != 1 || minimum != 1 {
		t.Errorf("a hedged window of 1 builds toward %d and needs %d, want 1 and 1", target, minimum)
	}
}

// The counters keep a device that never had an answer, once, at its close; one
// that never sent a SYN is neither started nor unanswered.
func TestColdStartStatsCountAnUnansweredDeviceAtItsClose(t *testing.T) {
	settings := DefaultMultiClientSettings()
	settings.ColdStartStats = NewColdStartStats()
	unused := newDeviceColdStart(settings, false)
	unused.close()
	silent := newDeviceColdStart(settings, false)
	silent.noteSyn()
	silent.noteSyn()
	silent.close()
	silent.close()
	if counts := settings.ColdStartStats.Counts(); counts.Devices != 2 || counts.Starts != 1 || counts.Unanswered != 1 {
		t.Fatalf("the devices' starts counted as %+v", counts)
	}
}

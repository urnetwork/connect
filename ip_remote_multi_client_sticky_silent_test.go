package connect

import (
	"slices"
	"testing"
	"time"
)

// A fixed exit that the platform still answers and that carries nothing, after
// an outage of ours (noteStickyExitFailed), through a live window in virtual
// time, as in ip_remote_multi_client_failed_last_test.go.

// Connects with an exit under Fixed IP and the backup, offers five other
// providers, and loses the exit to an outage of ours (stickySilentTestLoseAgain).
// The exit is one that discovery lists no more, as the platform lists a few of the
// many it has.
func stickySilentTestLoseExit(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork, backup *ProviderSpec, failures string) (fixedExit Id, others []Id, window *failedLastTestWindow) {
	t.Helper()
	fixedExit = network.add(false, false)
	profile := fixedIpTestProfile(test.windowType)
	profile.FixedIpBackup = backup
	_, _, window = test.connectWithProfile(t, network, profile, time.Minute, nil)
	window.settle()
	network.listByNameOnly(fixedExit)
	for range 5 {
		others = append(others, network.add(false, false))
	}
	stickySilentTestLoseAgain(t, network, window, fixedExit, failures)
	return
}

// Loses the window's exit to an outage of ours. The exit stays listed and answers
// nothing from then on, and its evaluations fail as failures has it, one letter
// each (stickySilentTestFail).
func stickySilentTestLoseAgain(t *testing.T, network *failedLastTestNetwork, window *failedLastTestWindow, fixedExit Id, failures string) {
	t.Helper()
	network.silence(fixedExit)
	stickySilentTestFail(network, window, failures, 0)
	network.cutWindowClient(window.unorderedClients()[0].ClientId())
	window.awaitLoss(t)
}

// Called at the start of each evaluation of the silent exit, with the count of
// them so far: an evaluation is
//   - s, the exit's to fail;
//   - l, over a carrier that comes up 25 seconds into it;
//   - c, over a network that changes 20 seconds into it.
//
// The last two leave the exit less than half of its 30 seconds, so the failure is
// the device's own (EvaluationMinCarrierShare).
func stickySilentTestFail(network *failedLastTestNetwork, window *failedLastTestWindow, failures string, attemptCount int) {
	if 0 < attemptCount && attemptCount <= len(failures) && failures[attemptCount-1] == 'c' {
		time.AfterFunc(20*time.Second, window.multi.NotifyNetworkChanged)
	}
	// the carrier of the next
	carrierDelay := time.Duration(0)
	if attemptCount < len(failures) && failures[attemptCount] == 'l' {
		carrierDelay = 25 * time.Second
	}
	network.setCarrierDelay(carrierDelay)
}

// The root cause of a Fixed IP exit lost to a short silence after an outage of
// ours: the window asked for it by name once, and one evaluation later went on to
// discovery, or to the backup. It asks by name twice now, and keeps the exit that
// answers the second time.
func TestFixedIpExitSilentOnceAfterAnOutageIsKept(t *testing.T) {
	for _, withBackup := range []bool{false, true} {
		failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			var spec *ProviderSpec
			if withBackup {
				backup := network.addProvider(false)
				spec = &ProviderSpec{ClientId: &backup}
			}
			fixedExit, _, window := stickySilentTestLoseExit(t, test, network, spec, "")
			start := time.Now()
			providerIds, exit := window.awaitExit(t, window.settings.PingTimeout+5*time.Second, func(providerIds []Id) {
				network.revive(fixedExit)
			})
			if exit != fixedExit || !slices.Equal(providerIds, []Id{fixedExit, fixedExit}) {
				t.Fatalf("the fixed exit is not back at its second attempt, after %d attempts at %d providers", len(providerIds), len(failedLastTestDistinct(providerIds)))
			}
			t.Logf("the fixed exit is back after %s", time.Since(start))
		})
	}
}

// The root cause of a Fixed IP exit lost to the end of an outage of ours: the
// carrier of the window client that asked for the exit came up 25 seconds into
// its evaluation, the exit's answer missed the 30, and the next round went on to
// discovery, as if the request had been the exit's to fail. It asks for the exit
// by name again now, also where the network changed under one evaluation and the
// carrier on the new one was late for the next, and keeps the exit, with a backup
// and without. An exit that answered has all its requests again when it is lost
// the next time.
func TestFixedIpExitAskedForOverALateCarrierIsKept(t *testing.T) {
	for _, failures := range []string{"l", "ll", "cl"} {
		for _, withBackup := range []bool{false, true} {
			failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
				var spec *ProviderSpec
				if withBackup {
					backup := network.addProvider(false)
					spec = &ProviderSpec{ClientId: &backup}
				}
				fixedExit, _, window := stickySilentTestLoseExit(t, test, network, spec, failures)
				for loss := range 2 {
					if 0 < loss {
						window.settle()
						stickySilentTestLoseAgain(t, network, window, fixedExit, failures)
					}
					start := time.Now()
					providerIds, exit := window.awaitExit(t, time.Duration(len(failures))*window.settings.PingTimeout+5*time.Second, func(providerIds []Id) {
						stickySilentTestFail(network, window, failures, len(providerIds))
						if len(providerIds) == len(failures) {
							network.revive(fixedExit)
						}
					})
					if exit != fixedExit || len(providerIds) != len(failures)+1 || len(failedLastTestDistinct(providerIds)) != 1 {
						t.Fatalf("loss %d, failures %s: the fixed exit is not back at attempt %d, after %d attempts at %d providers", loss+1, failures, len(failures)+1, len(providerIds), len(failedLastTestDistinct(providerIds)))
					}
					t.Logf("loss %d, failures %s: the fixed exit is back after %s", loss+1, failures, time.Since(start))
				}
			})
		}
	}
}

// The same where the platform does not set up the window client that asks for the
// exit: the next request follows at once, not at the window's next pass, and after
// three of them so does the search.
func TestFixedIpExitWhoseWindowClientIsNotSetUpIsKept(t *testing.T) {
	for _, failureCount := range []int{1, userExitRequestCount} {
		failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			fixedExit, others, window := stickySilentTestLoseExit(t, test, network, nil, "")
			network.revive(fixedExit)
			network.failSetups(failureCount)
			start := time.Now()
			_, exit := window.awaitExit(t, window.settings.WindowResizeTimeout/2, nil)
			if kept := failureCount < userExitRequestCount; kept && exit != fixedExit || !kept && !slices.Contains(others, exit) {
				t.Fatalf("after %d window clients that were not set up the exit is the fixed one: %t", failureCount, exit == fixedExit)
			}
			t.Logf("%d window clients not set up: an exit after %s", failureCount, time.Since(start))
		})
	}
}

// The root cause of a phone that was without its exit for longer where such a window
// client failed at once: the search noted the candidate as taken only after the next
// pass had begun, which then asked for none and waited out its time. The search is
// held for that long here, as on a busy phone.
func TestPassAfterAWindowClientThatFailedAtOnceAsksForTheNext(t *testing.T) {
	for _, failureCount := range []int{1, userExitRequestCount} {
		failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			fixedExit, others, window := stickySilentTestLoseExit(t, test, network, nil, "")
			network.revive(fixedExit)
			network.failSetups(failureCount)
			func() {
				window.stateLock.Lock()
				defer window.stateLock.Unlock()
				window.beforeStrictPassChargeForTest = func() {
					time.Sleep(10 * time.Millisecond)
				}
			}()
			start := time.Now()
			_, exit := window.awaitExit(t, window.settings.WindowResizeTimeout/2, nil)
			if kept := failureCount < userExitRequestCount; kept && exit != fixedExit || !kept && !slices.Contains(others, exit) {
				t.Fatalf("after %d window clients that were not set up the exit is the fixed one: %t", failureCount, exit == fixedExit)
			}
			t.Logf("%d window clients not set up: an exit after %s", failureCount, time.Since(start))
		})
	}
}

// The root cause of a phone without an exit for longer where the user changed
// something while its window's one candidate was made: the pass refused the candidate,
// which was listed before, and got no other in its place. The search for the lost exit
// is answered by then, and its window client is still being made.
func TestPassThatRefusesItsCandidateGetsAnother(t *testing.T) {
	changes := map[string]func(network *failedLastTestNetwork, window *failedLastTestWindow, fixedExit Id){
		"the provider is removed": func(network *failedLastTestNetwork, window *failedLastTestWindow, fixedExit Id) {
			network.listByNameOnly(fixedExit)
			window.multi.RemoveProvider(fixedExit)
		},
		// in the window alone: the connection's own network keeps it on
		"direct mode is turned off": func(network *failedLastTestNetwork, window *failedLastTestWindow, fixedExit Id) {
			window.SetPerformanceProfile(fixedIpTestProfile(window.windowType))
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
				fixedExit := network.add(false, false)
				_, _, window := test.connect(t, network, time.Minute, nil)
				for range 5 {
					network.add(false, false)
				}
				window.settle()
				stickySilentTestLoseAgain(t, network, window, fixedExit, "")
				network.revive(fixedExit)
				time.Sleep(stickyNamedTestDiscoverDelay + stickyNamedTestMintDelay/2)
				change(network, window, fixedExit)
				start := time.Now()
				_, exit := window.awaitExit(t, window.settings.WindowResizeTimeout/2, nil)
				t.Logf("an exit after %s, the same: %t", time.Since(start), exit == fixedExit)
			})
		})
	}
}

// The exit that stays silent, and a device whose link stays bad, or changes in
// each evaluation: the exit has two attempts, evaluations that failed for the
// device's own reason are made up for, up to three in all, and then the backup or,
// with none, another provider is the exit. The window waits for no search in
// between.
func TestFixedIpExitSilentAfterAnOutageIsReplaced(t *testing.T) {
	for _, failures := range []string{"ss", "lss", "sls", "lls", "lll", "ccc"} {
		for _, withBackup := range []bool{false, true} {
			failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
				var spec *ProviderSpec
				if withBackup {
					backup := network.addProvider(false)
					spec = &ProviderSpec{ClientId: &backup}
				}
				fixedExit, others, window := stickySilentTestLoseExit(t, test, network, spec, failures)
				start := time.Now()
				providerIds, exit := window.awaitExit(t, time.Duration(len(failures))*window.settings.PingTimeout+5*time.Second, func(providerIds []Id) {
					stickySilentTestFail(network, window, failures, len(providerIds))
				})
				wanted := slices.Contains(others, exit)
				if withBackup {
					wanted = exit == *spec.ClientId && len(providerIds) == len(failures)+1
				}
				// the attempts at the fixed exit, before any other
				tryCount := slices.IndexFunc(providerIds, func(providerId Id) bool { return providerId != fixedExit })
				if !wanted || tryCount != len(failures) || slices.Contains(providerIds[tryCount:], fixedExit) {
					t.Fatalf("failures %s, backup %t: an exit after %d attempts at %d providers, %d of them first at the fixed exit", failures, withBackup, len(providerIds), len(failedLastTestDistinct(providerIds)), tryCount)
				}
				t.Logf("failures %s, backup %t: another exit after %s", failures, withBackup, time.Since(start))
			})
		}
	}
}

// The same with an exit that carries ipv6, which discovery lists first: once its
// requests by name are used up it is tried in its turn too, though no failure was
// its own, so the search takes another.
func TestFixedIpExitListedFirstIsReplacedAfterItsRequests(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		const failures = "ccc"
		fixedExit := network.add(true, false)
		_, _, window := test.connect(t, network, time.Minute, nil)
		window.settle()
		for range 5 {
			network.add(false, false)
		}
		stickySilentTestLoseAgain(t, network, window, fixedExit, failures)
		start := time.Now()
		providerIds, exit := window.awaitExit(t, time.Duration(len(failures))*window.settings.PingTimeout+5*time.Second, func(providerIds []Id) {
			stickySilentTestFail(network, window, failures, len(providerIds))
		})
		tryCount := slices.IndexFunc(providerIds, func(providerId Id) bool { return providerId != fixedExit })
		if exit == fixedExit || tryCount != len(failures) {
			t.Fatalf("an exit after %d attempts at %d providers, %d of them first at the fixed exit", len(providerIds), len(failedLastTestDistinct(providerIds)), tryCount)
		}
		t.Logf("another exit after %s", time.Since(start))
	})
}

// The first search after the lost exit's attempts does not wait, once. No
// provider answers it, and the second waits as every search after one that found
// no exit.
func TestFixedIpSearchAfterTheLostExitIsPaced(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		fixedExit, others, window := stickySilentTestLoseExit(t, test, network, nil, "")
		for _, providerId := range others {
			network.silence(providerId)
		}
		start := time.Now()
		var searchTime, nextSearchTime time.Duration
		window.awaitExit(t, 5*time.Minute, func(providerIds []Id) {
			elapsed := time.Since(start)
			if searchTime == 0 && providerIds[len(providerIds)-1] != fixedExit {
				searchTime = elapsed
			} else if nextSearchTime == 0 && 0 < searchTime && searchTime+window.settings.PingTimeout <= elapsed {
				nextSearchTime = elapsed
				for _, providerId := range others {
					network.revive(providerId)
				}
			}
		})
		// the least that the wait takes
		wait := window.settings.DiscoveryExpandRetryMin / 2
		if bound := 2*window.settings.PingTimeout + wait; bound < searchTime {
			t.Errorf("the first search is %s after the loss, want within %s", searchTime, bound)
		}
		if least := searchTime + window.settings.PingTimeout + wait; nextSearchTime < least {
			t.Errorf("the second search is %s after the loss, want %s at least", nextSearchTime, least)
		}
		t.Logf("searches %s and %s after the loss", searchTime, nextSearchTime)
	})
}

// The root cause of a Fixed IP backup that was not used while the fixed exit
// was offline: the platform still listed the exit, so the window asked for it by
// name, and once it had not answered went on to discovery. Discovery took another
// provider, or the silent exit again, and a backup in another place, which it
// never lists, could not come. The backup is asked for after the exit's two
// attempts now, an exit or a place, and the window stays on it.
func TestFixedIpBackupFollowsAnExitThatIsListedButSilent(t *testing.T) {
	for _, place := range []bool{false, true} {
		failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			// in another place: discovery does not list it
			backup := network.addProvider(false)
			spec := &ProviderSpec{ClientId: &backup}
			if place {
				placeId := NewId()
				spec = &ProviderSpec{LocationId: &placeId}
				network.placeIds = []Id{backup}
			}
			fixedExit, _, window := stickySilentTestLoseExit(t, test, network, spec, "")
			start := time.Now()
			// two evaluations of the silent exit, and the backup's
			providerIds, exit := window.awaitExit(t, 2*window.settings.PingTimeout+5*time.Second, nil)
			if exit != backup || !slices.Equal(providerIds, []Id{fixedExit, fixedExit, backup}) {
				t.Fatalf("the exit after the silent one is not the backup, after %d attempts at %d providers", len(providerIds), len(failedLastTestDistinct(providerIds)))
			}
			t.Logf("the backup is the exit after %s", time.Since(start))
			// as after a verdict, the listed exit is not waited for
			network.revive(fixedExit)
			client := window.unorderedClients()[0]
			time.Sleep(5 * window.settings.StickyPrimaryRecheckInterval)
			if clients := window.unorderedClients(); len(clients) != 1 || clients[0] != client {
				t.Fatal("the window left the backup")
			}
		})
	}
}

// The fixed exit a window on its backup waited for, which the platform answers
// again and which stays silent: the window left a backup that worked for it, or
// lost the backup to another outage of ours just then, so it is back on the backup
// after one evaluation, for good.
func TestFixedIpBackupFollowsAnExitThatIsBackButSilent(t *testing.T) {
	for _, backupLost := range []bool{false, true} {
		failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			backup := network.addProvider(false)
			network.setListed(backup, false)
			fixedExit := network.add(false, false)
			_, window := test.connectWithBackup(t, network, backup)
			network.listByNameOnly(fixedExit)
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
			if backupLost {
				// the platform answers the fixed exit again as the window asks
				// for the exits it lost, ahead of its next recheck
				network.cutWindowClient(window.unorderedClients()[0].ClientId())
				window.awaitLoss(t)
				network.setListed(fixedExit, true)
			} else {
				network.setListed(fixedExit, true)
				window.awaitLoss(t)
			}
			start := time.Now()
			providerIds, exit := window.awaitExit(t, window.settings.PingTimeout+5*time.Second, nil)
			if exit != backup || !slices.Equal(providerIds, []Id{fixedExit, backup}) {
				t.Fatalf("the exit after the silent one is not the backup, after %d attempts at %d providers", len(providerIds), len(failedLastTestDistinct(providerIds)))
			}
			t.Logf("backup lost %t: the backup is the exit again after %s", backupLost, time.Since(start))
			client := window.unorderedClients()[0]
			time.Sleep(5 * window.settings.StickyPrimaryRecheckInterval)
			if clients := window.unorderedClients(); len(clients) != 1 || clients[0] != client {
				t.Fatal("the window left the backup")
			}
		})
	}
}

// The two attempts are the most with no cool-off too, whose notes order nothing
// then.
func TestFixedIpExitIsAskedForTwiceWithoutACooloff(t *testing.T) {
	settings := DefaultMultiClientSettings()
	settings.EvaluationFailureCooloff = 0
	window := &multiClientWindow{log: NewNoopLogger(), settings: settings, resizeMonitor: NewMonitor()}
	window.performanceProfile = fixedIpTestProfile(WindowTypeQuality)
	args := &multiClientChannelArgs{Destination: RequireMultiHopId(NewId()), stickyRedial: true, stickyLostExit: true}
	window.failedProviders.keepLost(args.Destination.Tail())
	for attempt, again := range []bool{true, false} {
		window.noteFailedDestination(args.Destination, cooloffReasonEvaluation)
		window.noteStickyExitFailed(args, true)
		if _, _, ok := window.stickyRedial.Take(); ok != again {
			t.Fatalf("after attempt %d the exit is asked for again: %t", attempt+1, ok)
		}
	}
	listed := []enumeratedDestination{{destination: args.Destination}, {destination: RequireMultiHopId(NewId())}}
	if window.failedProviders.order(listed)[0].destination != args.Destination {
		t.Fatal("the exit lost its place with no cool-off")
	}
}

// A backup place whose providers are silent too: each is tried in its turn, as
// many as the setting allows, and then discovery finds the exit.
func TestFixedIpBackupPlaceThatIsSilentTooEndsInDiscovery(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		tryCount := DefaultMultiClientSettings().StickyBackupPlaceTryCount
		for range tryCount + 2 {
			providerId := network.addProvider(false)
			network.silence(providerId)
			network.placeIds = append(network.placeIds, providerId)
		}
		slices.SortFunc(network.placeIds, func(a Id, b Id) int { return a.Cmp(b) })
		placeId := NewId()
		fixedExit, others, window := stickySilentTestLoseExit(t, test, network, &ProviderSpec{LocationId: &placeId}, "")
		providerIds, exit := window.awaitExit(t, 10*time.Minute, func(providerIds []Id) {
			network.setListed(fixedExit, false)
		})
		tries := append([]Id{fixedExit}, network.placeIds[:tryCount]...)
		if len(providerIds) < len(tries) || !slices.Equal(providerIds[:len(tries)], tries) || !slices.Contains(others, exit) {
			t.Fatalf("an exit after %d attempts at %d providers, want the exit's, %d in the place, and discovery's", len(providerIds), len(failedLastTestDistinct(providerIds)), tryCount)
		}
	})
}

// A shuffle while the silent exit is evaluated asks for new exits, so the backup
// does not take the lost one's place.
func TestFixedIpBackupIsNotAskedForAfterAShuffle(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		backup := network.addProvider(false)
		fixedExit, others, window := stickySilentTestLoseExit(t, test, network, &ProviderSpec{ClientId: &backup}, "")
		_, exit := window.awaitExit(t, 5*time.Minute, func(providerIds []Id) {
			if len(providerIds) == 1 {
				network.setListed(fixedExit, false)
				window.multi.Shuffle()
			}
		})
		if !slices.Contains(others, exit) {
			t.Fatal("the exit after a shuffle is not one discovery lists")
		}
	})
}

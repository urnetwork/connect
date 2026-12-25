package connect

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The window records' memory (ip_remote_multi_client_window_records.go):
// what each record a window keeps for its life holds is counted in the
// window's ledger while it holds it, given back as its entries go, and given
// back in full when the window closes.

// A discovery generator whose calls wait until held closes, so a window built
// over it lists and mints nothing, and its goroutines stay parked while a
// test reads the live heap.
type windowRecordTestGenerator struct {
	testingEmptyMultiClientGenerator
	held <-chan struct{}
}

func (self *windowRecordTestGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	<-self.held
	return nil, errors.New("closed")
}

func (self *windowRecordTestGenerator) NewClientArgs() (*MultiClientGeneratorClientArgs, error) {
	<-self.held
	return nil, errors.New("closed")
}

// windowCount quality windows built by the constructor, as the multi client
// builds them, over a generator that waits until held closes, counting in
// budget. Each window's context ends with cancel. Runs in a synctest bubble, so the windows' goroutines are durably
// parked once the bubble waits.
func windowRecordTestWindows(
	windowCount int,
	budget *TransferMemoryBudget,
	held <-chan struct{},
) (windows []*multiClientWindow, cancel func()) {
	ctx, cancel := context.WithCancel(context.Background())
	for range windowCount {
		settings := DefaultMultiClientSettings()
		settings.Log = NewNoopLogger()
		settings.FlowMemoryBudget = budget
		settings.WindowGeneratorTimeout = 0
		windowCtx, windowCancel := context.WithCancel(ctx)
		windows = append(windows, newMultiClientWindow(
			windowCtx,
			windowCancel,
			&windowRecordTestGenerator{held: held},
			nil,
			nil,
			false,
			nil,
			DisableSecurityPolicy(),
			func(*multiClientChannel) {},
			nil,
			WindowTypeQuality,
			nil,
			settings,
			func() *ReliabilitySettings { return ReliabilitySettingsFrom(settings) },
			func(now time.Time) (bool, time.Time) { return false, time.Time{} },
			func() hostTime { return hostTimeOf(time.Now()) },
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
		))
	}
	return windows, cancel
}

// The windows a record's memory test reads, so a record of a few dozen bytes
// stands out of the heap's own movement.
const windowRecordTestWindowCount = 128

// For each count, fills windowRecordTestWindowCount windows' record with
// fill(window, count) and checks that what one window's record retains, its
// live heap, is no more than what its ledger counts for it. Then drain, when
// not nil, takes what the record holds away, which must give back all of its
// count, and the windows close, which must give back all of it either way.
// Reads the live heap, so it runs in a process of its own
// (allocationsInFreshProcess), and each count in synctest bubbles of its own,
// where the windows' goroutines are durably parked. Each count is filled
// twice, in two bubbles, and the lesser heap read: an allocation the
// process makes once on its own while one bubble is read, such as the
// runtime's or the test framework's, is not the record's.
func testWindowRecordCounted(
	t *testing.T,
	name string,
	counts []int,
	fill func(window *multiClientWindow, count int),
	drain func(window *multiClientWindow),
) {
	t.Helper()
	GetMessagePoolAggregateStats()
	for _, count := range counts {
		retained := int64(math.MaxInt64)
		counted := int64(0)
		for range 2 {
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(64))
				held := make(chan struct{})
				windows, cancel := windowRecordTestWindows(windowRecordTestWindowCount, budget, held)
				defer func() {
					close(held)
					cancel()
					synctest.Wait()
				}()
				synctest.Wait()
				before := readMemoryBoundIosRetained()
				for _, window := range windows {
					fill(window, count)
				}
				synctest.Wait()
				retained = min(retained, readMemoryBoundIosRetained().since(before).heapByteCount/windowRecordTestWindowCount)
				counted = int64(budget.CountedByteCount()) / windowRecordTestWindowCount
				if drain != nil {
					for _, window := range windows {
						drain(window)
					}
					if counted := budget.CountedByteCount(); counted != 0 {
						t.Errorf("%s, %d: the record emptied, and %d bytes are still counted", name, count, counted)
					}
					for _, window := range windows {
						fill(window, count)
					}
				}
				for _, window := range windows {
					window.Close()
				}
				if counted := budget.CountedByteCount(); counted != 0 {
					t.Errorf("%s, %d: the windows closed, and %d bytes are still counted", name, count, counted)
				}
				// a record changed after the close counts nothing
				for _, window := range windows {
					fill(window, count)
				}
				if counted := budget.CountedByteCount(); counted != 0 {
					t.Errorf("%s, %d: a record changed after its window closed counted %d bytes", name, count, counted)
				}
			})
		}
		t.Logf("%s, %d: a window's record retains %d bytes, counted %d", name, count, retained, counted)
		if counted < retained {
			t.Errorf("%s, %d: a window's record retains %d bytes, past the %d its ledger counts", name, count, retained, counted)
		}
	}
}

// The user's removals (ip_remote_multi_client_removed_providers.go): each
// RemoveProvider notes the provider in every window, up to
// RemovedProviderMaxCount (64) a window, for the window's life. What they
// hold is counted in the window's ledger, at every count on both sides of the
// map's doublings and past the bound, until the window closes.
func TestMemoryBoundWindowRemovalsAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"removals",
		[]int{1, 8, 9, 15, 29, 57, 64, 80},
		func(window *multiClientWindow, count int) {
			for range count {
				window.removeProvider(NewId())
			}
		},
		nil,
	)
}

// The cool-off (ip_remote_multi_client_cooloff.go): each provider a window
// found failing is kept for EvaluationFailureCooloff (5 minutes), up to 64 a
// window. What the entries hold is counted in the window's ledger at every
// count on both sides of the map's doublings and past the bound, given back
// when they expire, and given back when the window closes.
func TestMemoryBoundWindowCooloffIsCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"cool-off",
		[]int{1, 8, 9, 15, 29, 57, 64, 80},
		func(window *multiClientWindow, count int) {
			for range count {
				window.noteFailedDestination(RequireMultiHopId(NewId()), cooloffReasonEvaluation)
			}
		},
		func(window *multiClientWindow) {
			// every entry past its cool-off, as discovery reads the exclusions
			timeout := window.cooloffTimeout()
			window.cooloff.addExclusions(map[MultiHopId]bool{}, time.Now().Add(timeout), timeout)
			// each is also tried last, which outlasts the cool-off
			for clientId := range maps.Clone(window.failedProviders.clientIdFailures) {
				window.failedProviders.forget(clientId)
			}
		},
	)
}

// The providers a window tries last (ip_remote_multi_client_failed_last.go):
// each that failed is kept until it answers or the network changes, up to 64 a
// window. What they hold is counted in the window's ledger at every count on
// both sides of the map's doublings and past the bound, given back when they
// answer, and given back when the window closes.
func TestMemoryBoundWindowFailedProvidersAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"failed providers",
		[]int{1, 8, 9, 15, 29, 57, 64, 80},
		func(window *multiClientWindow, count int) {
			for range count {
				window.failedProviders.note(NewId(), window.cooloffMaxCount())
			}
		},
		func(window *multiClientWindow) {
			for clientId := range maps.Clone(window.failedProviders.clientIdFailures) {
				window.failedProviders.forget(clientId)
			}
		},
	)
}

// Discovery stats as find-providers2 decodes them, each object its own
// allocation, held by nothing but what the test hands them to.
func windowRecordTestStats() DestinationStats {
	countryLocationId := NewId()
	cityLocationId := NewId()
	return DestinationStats{
		Tier: 1,
		Location: &ProviderLocation{
			Country:           strings.Clone("Synthetic Country"),
			CountryCode:       strings.Clone("zz"),
			Region:            strings.Clone("Synthetic Region"),
			City:              strings.Clone("Synthetic City Example"),
			CountryLocationId: &countryLocationId,
			CityLocationId:    &cityLocationId,
			CityCoordinates:   &LocationCoordinates{Lat: 1, Lon: 2},
		},
		ReputationFailures: []string{strings.Clone("synthetic-label.example")},
		IpFamily:           IpFamilyDualstack,
	}
}

// The backup the sticky-backup dial record keeps (stickyBackupHeld,
// ip_remote_multi_client_sticky_backup.go): the exit it dialed with its
// discovery stats, and the spec it dialed it for, which it keeps past a new
// backup until it is forgotten. What they keep is counted in the window's
// ledger while it holds them, given back when it forgets them, and given
// back when the window closes.
func TestMemoryBoundWindowStickyBackupDialIsCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"sticky backup dial",
		[]int{1},
		func(window *multiClientWindow, count int) {
			locationId := NewId()
			window.stickyBackupHeld.Remember(
				RequireMultiHopId(NewId()),
				windowRecordTestStats(),
				&ProviderSpec{LocationId: &locationId},
			)
		},
		func(window *multiClientWindow) {
			window.stickyBackupHeld.Forget()
		},
	)
}

// The exits Fixed IP keeps due or waited for, one each (stickyRedial,
// stickyBackupLoss, stickyBackupSwitch, stickyPrimary): each with its
// discovery stats, which outlive the exit it was. What their stats keep is
// counted in the window's ledger while they are held, given back when they
// are forgotten, and given back when the window closes.
func TestMemoryBoundWindowStickyExitsDueAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"sticky exits due",
		[]int{1},
		func(window *multiClientWindow, count int) {
			for _, slot := range []*stickyRedial{&window.stickyRedial, &window.stickyBackupLoss, &window.stickyBackupSwitch} {
				window.rememberStickyNamed(slot, RequireMultiHopId(NewId()), windowRecordTestStats())
			}
			window.stickyPrimary.Remember(RequireMultiHopId(NewId()), windowRecordTestStats())
		},
		func(window *multiClientWindow) {
			window.stickyRedial.Forget()
			window.stickyBackupLoss.Forget()
			window.stickyBackupSwitch.Forget()
			window.stickyPrimary.Forget()
		},
	)
}

// The tries of a place that is Fixed IP's backup (stickyPlaceTries): the
// exit they stand in for, the exits never to try, and each provider tried,
// StickyBackupPlaceTryCount (3) of them by default. What the lists keep is
// counted in the window's ledger while they are held, given back when the
// tries end, and given back when the window closes.
func TestMemoryBoundWindowStickyPlaceTriesAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"sticky place tries",
		[]int{1, 2, 3, 5, 9},
		func(window *multiClientWindow, count int) {
			lost := RequireMultiHopId(NewId())
			window.stickyPlaceTries.Start("lost", lost, []MultiHopId{lost})
			for range count {
				window.stickyPlaceTries.Add(RequireMultiHopId(NewId()))
			}
		},
		func(window *multiClientWindow) {
			window.stickyPlaceTries.Forget()
		},
	)
}

// The recent evaluation failures (windowFailureRecorder,
// ip_remote_multi_client_outcome.go): each failure's time, up to
// WindowFailureClassMaxCount (256) of each class, trimmed to the last minute
// (WindowFailureHorizon) when the stall reason is read. What the lists hold is counted in the
// window's ledger at every count up to and past the bound, given back when
// the minute has passed, and given back when the window closes.
func TestMemoryBoundWindowFailuresAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"failures",
		[]int{1, 9, 65, 256, 257, 600},
		func(window *multiClientWindow, count int) {
			for class := range windowFailureClassCount {
				for range count {
					window.failures.record(class, time.Now(), window.windowFailureClassMaxCount())
				}
			}
		},
		func(window *multiClientWindow) {
			// the stall reason read once every failure is past the horizon
			window.failureCounts(time.Now().Add(window.windowFailureHorizon() + time.Nanosecond))
		},
	)
}

// The exits a window lost to an outage of ours (recentExitMemory,
// ip_remote_multi_client_recent_exits.go): each with its discovery stats, up
// to the window's hard max, for RecentExitMemoryTimeout. What the list and
// the stats hold is counted in the window's ledger while they are held,
// given back when they are forgotten, and given back when the window closes.
func TestMemoryBoundWindowRecentExitsAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"recent exits",
		[]int{1, 2, 5, 9, 16},
		func(window *multiClientWindow, count int) {
			for range count {
				window.recentExits.Remember(recentExit{
					destination: RequireMultiHopId(NewId()),
					stats:       windowRecordTestStats(),
					lostTime:    time.Now(),
					reason:      recentExitTransportLoss,
				}, 16, window.recentExitMemoryTimeout())
			}
		},
		func(window *multiClientWindow) {
			window.recentExits.Forget()
		},
	)
}

// A fixed window's re-dial pacing (fixedRetries,
// ip_remote_multi_client_fixed_retry.go): one entry for each fixed destination
// that failed, until it is admitted. What the map holds is counted in the
// window's ledger at every count on both sides of its doublings, given back
// when the destinations are admitted, and given back when the window closes.
func TestMemoryBoundWindowFixedRetriesAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"fixed retries",
		[]int{1, 8, 9, 15, 29, 57},
		func(window *multiClientWindow, count int) {
			for range count {
				window.noteFixedDestinationFailed(RequireMultiHopId(NewId()), false, time.Now())
			}
		},
		func(window *multiClientWindow) {
			destinations := func() []MultiHopId {
				window.stateLock.Lock()
				defer window.stateLock.Unlock()
				return slices.Collect(maps.Keys(window.fixedRetries))
			}()
			for _, destination := range destinations {
				window.noteFixedDestinationAdmitted(destination)
			}
		},
	)
}

// The storm breaker's record of verdict removals (verdictRemovalTimes): each
// removal's time, pruned to RemovalBudgetWindow (30 s). What it holds is
// counted in the window's ledger, given back once the budget window has
// passed, and given back when the window closes.
func TestMemoryBoundWindowVerdictRemovalsAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"verdict removals",
		[]int{1, 2, 3, 5, 9},
		func(window *multiClientWindow, count int) {
			for range count {
				window.noteVerdictRemoval(time.Now())
			}
		},
		func(window *multiClientWindow) {
			budgetWindow := window.reliabilitySettings().RemovalBudgetWindow
			window.stateLock.Lock()
			defer window.stateLock.Unlock()
			window.pruneVerdictRemovalTimesWithLock(time.Now().Add(budgetWindow+time.Nanosecond), budgetWindow)
		},
	)
}

// The short retries of busy registration refusals a window took
// (registrationBusyRetry, ip_remote_multi_client_registration_busy.go): each
// retry's time, up to WindowRegistrationBusyRetryMaxCount (5). What the list
// holds is counted in the window's ledger until the window closes.
func TestMemoryBoundWindowRegistrationBusyRetriesAreCountedUntilTheWindowCloses(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testWindowRecordCounted(
		t,
		"registration busy retries",
		[]int{1, 2, 3, 5},
		func(window *multiClientWindow, count int) {
			for range count {
				window.takeRegistrationBusyRetry(time.Now())
			}
		},
		nil,
	)
}

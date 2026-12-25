// The no-receive-syn verdict's destination bar is a bar on each destination's
// own time: a destination counts once its connect has been unanswered for as
// long as the verdict requires, at either connect bar. The composed tests run
// a real multi client over in-process providers (newReraceHarness) in a
// synctest bubble.
package connect

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A window of one exit that answers neither destination: the user connects to
// the first, and to the second secondAfter later. Returns how long after the
// connect to the second the exit was convicted no-receive-syn. comparative
// keeps the short bar, which the exit's acknowledgements of the second's
// retries admit.
func connectBarTestConviction(t *testing.T, comparative bool, secondAfter time.Duration) time.Duration {
	t.Helper()
	first := connectDestinationsTestFlow(0, 43301)
	second := connectDestinationsTestFlow(2, 43401)
	h := newReraceHarness(t, []reraceExitSpec{
		{name: "a", tier: 0, answer: connectDestinationsTestSilentFor(first, second)},
	}, func(settings *MultiClientSettings) {
		if !comparative {
			settings.BlackholeConnectComparativeTimeout = 0
		}
		if secondAfter < settings.StatsWindowDuration {
			// two destinations in one stats window are no-receive-ack's
			// evidence too, on its own 20 s
			settings.BlackholeReceiveTimeout = 0
		}
	})
	channel := h.channel("a")
	settings := channel.settings
	// the user's flows may still be open, which benches the exit first
	convicted := func() bool {
		return channel.IsDone() || channel.isQuarantined()
	}
	offer := func(path *IpPath) {
		t.Helper()
		h.syn(path)
		if len(h.exit("a").syns(path)) != 1 {
			t.Fatal("the user's connect did not reach the exit")
		}
	}
	const retryInterval = 2 * time.Second
	step := settings.BlackholePollInterval / 5

	offer(first)
	for firstAt := time.Now(); time.Since(firstAt) < secondAfter; {
		h.sleep(step)
		if convicted() {
			t.Fatalf("one destination convicted the exit %s after its connect", time.Since(firstAt))
		}
	}
	offer(second)
	secondAt, retryAt := time.Now(), time.Now()
	for !convicted() && time.Since(secondAt) < 2*settings.BlackholeConnectTimeout {
		h.sleep(step)
		if comparative && !convicted() && retryInterval <= time.Since(retryAt) {
			second.SourcePort += 1
			offer(second)
			retryAt = time.Now()
		}
	}
	elapsed := time.Since(secondAt)
	if !convicted() {
		t.Fatalf("the silent exit was not convicted within %s of the connect to its second destination", elapsed)
	}

	convictions := slices.DeleteFunc(append(h.log.linesWith("event=quarantine "), h.log.linesWith("event=removal ")...), func(line string) bool {
		return !strings.Contains(line, channel.ClientId().String())
	})
	if len(convictions) != 1 || !strings.Contains(convictions[0], "reason=no-receive-syn") {
		t.Fatalf("the silent exit was not convicted no-receive-syn: %v", convictions)
	}
	h.sleep(settings.StatsWindowKeepUnhealthyDuration + settings.StatsWindowDuration)
	if !channel.IsDone() {
		t.Fatal("the convicted exit was not removed")
	}
	return elapsed
}

// Root cause: the bar matured on the oldest unanswered connect alone, so a
// second destination offered a moment ago completed it at the next poll. The
// verdict now waits until the second has been unanswered for the whole bar,
// and convicts the silent exit then. At the short bar the first connect is
// past the full bar by that time, which must not put the second on it.
func TestNoReceiveSynWaitsForTheSecondDestinationsOwnConnect(t *testing.T) {
	for _, test := range []struct {
		name        string
		comparative bool
		bar         func(settings *MultiClientSettings) time.Duration
	}{
		{
			name: "full",
			bar:  func(settings *MultiClientSettings) time.Duration { return settings.BlackholeConnectTimeout },
		},
		{
			name:        "comparative",
			comparative: true,
			bar:         func(settings *MultiClientSettings) time.Duration { return settings.BlackholeConnectComparativeTimeout },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			MessagePoolReturn(MessagePoolGet(1))
			synctest.Test(t, func(t *testing.T) {
				settings := DefaultMultiClientSettings()
				bar := test.bar(settings)
				// the first connect is past the full bar and has left the
				// stats window: only the connect verdict still counts it
				elapsed := connectBarTestConviction(t, test.comparative, settings.StatsWindowDuration+5*time.Second)
				if elapsed < bar || bar+2*settings.BlackholePollInterval < elapsed {
					t.Fatalf("SECOND_DESTINATION_BAR: convicted %s after the connect to the second destination, want from %s to %s",
						elapsed, bar, bar+2*settings.BlackholePollInterval)
				}
			})
		})
	}
}

// An exit silent for two destinations offered together is convicted at the
// bar, as before.
func TestNoReceiveSynConvictsAtTheBarForDestinationsOfferedTogether(t *testing.T) {
	for _, comparative := range []bool{false, true} {
		MessagePoolReturn(MessagePoolGet(1))
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultMultiClientSettings()
			bar := settings.BlackholeConnectTimeout
			if comparative {
				bar = settings.BlackholeConnectComparativeTimeout
			}
			elapsed := connectBarTestConviction(t, comparative, 0)
			if elapsed < bar || bar+2*settings.BlackholePollInterval < elapsed {
				t.Fatalf("comparative=%t: convicted %s after the connects, want from %s to %s",
					comparative, elapsed, bar, bar+2*settings.BlackholePollInterval)
			}
		})
	}
}

// Each counted destination keeps the start of its earliest unanswered connect,
// oldest first, whatever order the evidence arrives in and past the three that
// are kept; the bar's clock is the start of the destination that completes it.
func TestSilentDestinationsKeepTheirOwnStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newConnectDestinationEvidenceFixture(t)
		require := func(step string, want ...*connectSynOffer) {
			t.Helper()
			stats, err := f.channel.WindowStats()
			if err != nil {
				t.Fatal(err)
			}
			if stats.connectSynDestinationCount != len(want) {
				t.Fatalf("%s: %d destinations, want %d", step, stats.connectSynDestinationCount, len(want))
			}
			for index, offer := range want {
				if got := stats.connectSynDestinationTimes[index]; !got.Equal(offer.started) {
					t.Fatalf("%s: destination %d unanswered since %v, want %v", step, index, got, offer.started)
				}
				if got := silentDestinationsSince(stats, index+1); !got.Equal(offer.started) {
					t.Fatalf("%s: a bar of %d destinations starts at %v, want %v", step, index+1, got, offer.started)
				}
			}
			if got := silentDestinationsSince(stats, len(want)+1); 0 < len(want) && !got.IsZero() {
				t.Fatalf("%s: a bar of %d destinations has a clock %v with %d", step, len(want)+1, got, len(want))
			}
		}
		offer := func(destinationIndex int, eligible bool) *connectSynOffer {
			time.Sleep(time.Millisecond)
			return f.admit(destinationIndex, eligible)
		}
		first := offer(0, true)
		second := offer(1, true)
		retry := offer(0, true)
		require("a retry", first, second)
		f.complete(first)
		f.complete(retry)
		f.answer(first, 3, 8)
		require("the first connect answered, its retry not", second, retry)

		third := offer(2, true)
		offer(3, true)
		require("a fourth destination", second, retry, third)
		f.channel.finishConnectSynOffer(second, false)
		stats, err := f.channel.WindowStats()
		if err != nil || stats.connectSynDestinationCount != 3 || !silentDestinationsSince(stats, 1).Equal(retry.started) {
			t.Fatalf("the oldest retracted: %d destinations since %v, want the other three since %v (%v)",
				stats.connectSynDestinationCount, silentDestinationsSince(stats, 1), retry.started, err)
		}
	})

	var destinations [verdictRemovalDestinationBucketCount]connectSynDestination
	count := 0
	at := func(seconds int) time.Time { return time.Unix(int64(seconds), 0) }
	for _, add := range []connectSynDestination{{1, at(40)}, {2, at(30)}, {3, at(20)}, {4, at(50)}, {4, at(10)}, {1, at(5)}, {0, at(1)}, {3, at(15)}} {
		addConnectSynDestination(&destinations, &count, add.key, add.started)
	}
	want := [verdictRemovalDestinationBucketCount]connectSynDestination{{1, at(5)}, {4, at(10)}, {3, at(15)}}
	if count != len(want) || destinations != want {
		t.Fatalf("evidence out of start order kept %v (%d), want the three oldest %v", destinations, count, want)
	}
}

// The locked commit re-reads each destination's time: when the second is
// answered after the pass sampled it and a new one takes its place, the count
// is unchanged but the bar is not met.
func TestNoReceiveSynCommitRechecksEachDestinationsTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newConnectDestinationEvidenceFixture(t)
		first := f.admit(0, true)
		f.complete(first)
		time.Sleep(time.Millisecond)
		second := f.admit(1, true)
		f.complete(second)
		stats, reason := f.judge()
		if reason != blackholeNoReceiveSyn {
			t.Fatalf("premise: verdict %q, want no-receive-syn", reason)
		}
		f.answer(second, 3, 8)
		f.complete(f.admit(2, true))
		if f.channel.commitBlackholeVerdict(blackholeNoReceiveSyn, stats, errors.New("Blackhole no-receive-syn")) {
			t.Fatal("SECOND_DESTINATION_BAR: the commit removed the exit on a destination offered a moment ago")
		}
	})
}

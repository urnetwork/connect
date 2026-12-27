// The removal counters of an exit the resize pass removes as unhealthy: by the
// destinations it is silent to and by whether its provider signaled. The tests
// run a real multi client over in-process providers (newReraceHarness) in a
// synctest bubble.
package connect

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// An exit that acknowledges what it is sent and answers nothing, with the
// receive verdict off so the resize pass is what removes it: one removal is
// counted, in the bucket of the destinations it was asked for.
func TestUnhealthyRemovalCountsTheSilentDestinations(t *testing.T) {
	for _, test := range []struct {
		name         string
		destinations int
		answer       reraceAnswer
		bucket       int
		signal       int
	}{
		{"one destination", 1, reraceSilent, 0, 0},
		{"two destinations", 2, reraceSilent, 1, 0},
		{"four destinations", 4, reraceSilent, 2, 0},
		{"two refused destinations", 2, reraceSignal, 1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			MessagePoolReturn(MessagePoolGet(1))
			synctest.Test(t, func(t *testing.T) {
				h := newReraceHarness(t, []reraceExitSpec{
					{name: "a", answer: reraceAlways(test.answer)},
				}, func(settings *MultiClientSettings) {
					settings.BlackholeReceiveTimeout = 0
				})
				channel := h.channel("a")
				bound := channel.settings.StatsWindowKeepUnhealthyDuration + channel.settings.StatsWindowDuration
				for start := time.Now(); !channel.IsDone() && time.Since(start) < bound; {
					for index := range test.destinations {
						h.send(ipOosUdpPacket(reraceUdpFlow(4, 1+index, 45001+index), []byte("query")))
					}
					h.sleep(2 * time.Second)
				}
				if !channel.IsDone() {
					t.Fatalf("the silent exit is still in the window after %s", bound)
				}
				want := VerdictRemovalCounts{}
				want[VerdictRemovalUnhealthy][test.bucket][test.signal] = 1
				if got := h.metrics().VerdictRemovals; got != want {
					t.Fatalf("removals %v, want one unhealthy in bucket %d, signal %d", got, test.bucket, test.signal)
				}
			})
		})
	}
}

// What an unhealthy removal counts, by the stats the resize pass judged and
// what ended the exit: an exit a verdict ended meanwhile is that verdict's
// removal, and destinations that were asked in a window something came back in
// are no silence.
func TestUnhealthyRemovalCount(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name     string
		stats    clientWindowStats
		endErr   error
		signaled time.Time
		count    uint64
		bucket   int
		signal   int
	}{
		{"unanswered sends", clientWindowStats{receiveAckDestinationCount: 3}, nil, time.Time{}, 1, 2, 0},
		{"unanswered connects", clientWindowStats{connectSynDestinationCount: 2, receiveAckDestinationCount: 1}, nil, time.Time{}, 1, 1, 0},
		{"the window delivered", clientWindowStats{receiveAckCount: 1, receiveAckDestinationCount: 3}, nil, time.Time{}, 1, 0, 0},
		{"signaled while unhealthy", clientWindowStats{}, nil, now, 1, 0, 1},
		{"signaled before", clientWindowStats{}, nil, now.Add(-2 * time.Minute), 1, 0, 0},
		{"ended by another error", clientWindowStats{}, errors.New("Done."), time.Time{}, 1, 0, 0},
		{"ended by a verdict", clientWindowStats{}, errors.New("Blackhole no-receive-ack"), time.Time{}, 0, 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			metrics := newReliabilityMetrics()
			channel := groupTestStalledChannel(1)
			channel.reliabilityMetricsFunc = func() *reliabilityMetrics { return metrics }
			channel.endErr = test.endErr
			if !test.signaled.IsZero() {
				channel.dialFailureSignalTime.Store(int64(monotonicTimeOf(test.signaled)))
			}
			test.stats.unhealthyDuration = time.Minute
			channel.countUnhealthyRemoval(&test.stats)
			want := VerdictRemovalCounts{}
			want[VerdictRemovalUnhealthy][test.bucket][test.signal] = test.count
			if got := metrics.snapshot().VerdictRemovals; got != want {
				t.Fatalf("removals %v, want %v", got, want)
			}
		})
	}
}

// The sdk reads the reason by its place after the verdicts, so that it builds
// beside a connect without it: it keeps that place.
func TestUnhealthyRemovalReasonFollowsTheVerdicts(t *testing.T) {
	if VerdictRemovalUnhealthy != VerdictRemovalNoReceiveSyn+1 {
		t.Fatalf("the unhealthy reason is %d, want %d", VerdictRemovalUnhealthy, VerdictRemovalNoReceiveSyn+1)
	}
}

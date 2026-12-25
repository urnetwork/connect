// What an exit delivers in order ends its silence: the no-receive-syn verdict
// reads only the connects offered since then. A connect the exit never
// answered -- a lost race whose cancellation its provider did not confirm --
// keeps its own clock, but must not convict the exit once it goes idle. The
// composed tests run a real multi client over in-process providers
// (newReraceHarness) in a synctest bubble.
package connect

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The user's flow on the exit, established by reraceHealthySibling, carries
// one more segment each way.
func connectDeliveryTestEcho(t *testing.T, h *reraceHarness, path *IpPath, offset uint32) {
	t.Helper()
	before := len(h.delivered(path))
	if !h.send(reraceSegment(path, offset, []byte("again"))) {
		t.Fatal("the user's segment was not admitted")
	}
	h.settle()
	if got := len(h.delivered(path)); got != before+1 {
		t.Fatalf("the user's segment delivered %d packets, want its echo", got-before)
	}
}

// Root cause of the Fast32 removals of 2026-12-22: a working exit left
// connects to two destinations unanswered, delivered for the user after them,
// and went idle. The deliveries aged out of its stats window at 30 s while the
// connects' clock, which only an answered connect ended, ran on, so the idle
// exit was convicted no-receive-syn and its provider cooled off for 5 min.
func TestNoReceiveSynSparesAnIdleExitThatDeliveredAfterItsConnects(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		first := connectDestinationsTestFlow(0, 43201)
		second := connectDestinationsTestFlow(2, 43202)
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0, answer: connectDestinationsTestSilentFor(first, second)},
			{name: "b", tier: 1},
		}, nil)
		a := h.exit("a")
		channel := h.channel("a")
		path := reraceHealthySibling(t, h, 4)
		for _, unanswered := range []*IpPath{first, second} {
			if _, _, ok := h.connect(unanswered); !ok {
				t.Fatal("the user's connect never connected")
			}
			if len(a.syns(unanswered)) == 0 || h.boundTo(unanswered) != h.channel("b") {
				t.Fatal("the connect did not try the working exit and lose it to the other")
			}
		}
		connectDeliveryTestEcho(t, h, path, 24)
		stats, err := channel.WindowStats()
		if err != nil || unansweredConnectSince(stats).IsZero() {
			t.Fatalf("premise: the exit holds no unanswered connect: %v", err)
		}

		h.sleep(3 * time.Minute)
		if removals := connectDestinationsTestRemovals(h, channel); len(removals) != 0 || channel.IsDone() {
			t.Fatalf("IDLE_EXIT_REMOVED_AFTER_DELIVERY: %s", strings.Join(removals, "; "))
		}
		if got := h.metrics().VerdictRemovals; got != (VerdictRemovalCounts{}) {
			t.Fatalf("verdict removals %v, want none", got)
		}
		channel.stateLock.Lock()
		parked := channel.blackholeWake != nil
		channel.stateLock.Unlock()
		if !parked {
			t.Fatal("connects that can convict the idle exit of nothing keep its health loop polling")
		}
	})
}

// An exit that delivered and then stops answering is still removed: the
// connects offered since its last delivery convict it, on their own clock. The
// connect it left unanswered before that delivery neither shortens their bar
// nor counts toward the two destinations. The window holds the one exit, so
// every connect goes through it.
func TestNoReceiveSynRemovesAnExitThatStopsAnsweringAfterItDelivered(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		early := connectDestinationsTestFlow(0, 43211)
		first := connectDestinationsTestFlow(2, 43212)
		second := connectDestinationsTestFlow(3, 43213)
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0, answer: connectDestinationsTestSilentFor(early, first, second)},
		}, nil)
		channel := h.channel("a")
		path := reraceHealthySibling(t, h, 4)
		offer := func(unanswered *IpPath) {
			t.Helper()
			h.syn(unanswered)
			if len(h.exit("a").syns(unanswered)) != 1 {
				t.Fatal("the user's connect did not reach the exit")
			}
		}
		// the user's flow may still be open, which benches the exit first
		convicted := func() bool {
			return channel.IsDone() || channel.isQuarantined()
		}
		offer(early)
		connectDeliveryTestEcho(t, h, path, 24)

		// idle past the stats window, with only the early connect unanswered
		h.sleep(time.Minute)
		if convicted() {
			t.Fatal("one destination's unanswered connect convicted the idle exit")
		}
		start := time.Now()
		offer(first)
		offer(second)
		h.sleep(5 * time.Second)
		if convicted() {
			t.Fatal("CONNECT_JUDGED_ON_AN_EARLIER_CLOCK: a new connect was judged on the clock of one made before the exit delivered")
		}

		settings := channel.settings
		for !convicted() && time.Since(start) < settings.BlackholeConnectTimeout+settings.BlackholePollInterval {
			h.sleep(settings.BlackholePollInterval / 5)
		}
		if elapsed := time.Since(start); !convicted() || elapsed < settings.BlackholeConnectComparativeTimeout {
			t.Fatalf("the exit that stopped answering: convicted=%t %s after its first unanswered connect, want from %s to %s",
				convicted(), elapsed, settings.BlackholeConnectComparativeTimeout, settings.BlackholeConnectTimeout)
		}
		h.sleep(settings.StatsWindowKeepUnhealthyDuration + settings.StatsWindowDuration)
		removals := connectDestinationsTestRemovals(h, channel)
		if !channel.IsDone() || len(removals) != 1 || !strings.Contains(removals[0], "reason=no-receive-syn") {
			t.Fatalf("the exit that stopped answering was not removed no-receive-syn: %v", removals)
		}
		if !strings.Contains(removals[0], "dsts=2)") {
			t.Fatalf("the removal does not log the two destinations its verdict read: %s", removals[0])
		}
	})
}

// The bookkeeping of the exit's silence: a delivery ends it for every connect
// offered before, tracked, opaque or still unresolved, each of which keeps the
// lifetime connect clock; only connects offered since set its clock and count
// their destinations, and an answer to one leaves the others'.
func TestConnectSilenceStartsOverAtADelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newConnectDestinationEvidenceFixture(t)
		require := func(step string, wantSilentSince time.Time, wantDestinations int, wantUnansweredSince time.Time) {
			t.Helper()
			stats, err := f.channel.WindowStats()
			if err != nil {
				t.Fatal(err)
			}
			if !silentConnectSince(stats).Equal(wantSilentSince) || stats.connectSynDestinationCount != wantDestinations ||
				!unansweredConnectSince(stats).Equal(wantUnansweredSince) {
				t.Fatalf("%s: silence since %v across %d destinations with the first unanswered connect at %v, want %v, %d and %v", step,
					silentConnectSince(stats), stats.connectSynDestinationCount, unansweredConnectSince(stats),
					wantSilentSince, wantDestinations, wantUnansweredSince)
			}
		}
		tracked := f.admit(0, true)
		f.complete(tracked)
		time.Sleep(time.Millisecond)
		f.complete(f.admit(1, false))
		time.Sleep(time.Millisecond)
		unresolved := f.admit(2, false)
		require("before the delivery", tracked.started, 2, tracked.started)

		f.channel.addReceiveAck(1)
		require("delivered", time.Time{}, 0, tracked.started)
		f.complete(unresolved)
		require("an older connect completed", time.Time{}, 0, tracked.started)

		time.Sleep(time.Millisecond)
		first := f.admit(3, true)
		require("one connect since", first.started, 1, tracked.started)
		f.complete(first)
		time.Sleep(time.Millisecond)
		second := f.admit(4, false)
		f.complete(second)
		require("two connects since", first.started, 2, tracked.started)
		f.answer(first, 3, 8)
		require("the first of them answered", second.started, 1, tracked.started)

		f.channel.addReceiveSyn(1)
		require("a connect answered in order", time.Time{}, 0, time.Time{})
	})
}

// Root cause: the connects an exit had left unanswered before it last delivered
// kept every slot of an individually answered connect, so the connects after it
// fell into the opaque clock, which no answer retires, and an exit that answered
// each of them was removed for its silence toward them.
func TestAnsweredConnectsAreNotSilencePastOlderUnansweredOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newConnectDestinationEvidenceFixture(t)
		older := []*connectSynOffer{}
		for index := range len(f.channel.connectSynCompleted) {
			offer := f.admit(index, true)
			f.complete(offer)
			older = append(older, offer)
			time.Sleep(time.Millisecond)
		}
		f.channel.addReceiveAck(1)
		time.Sleep(time.Millisecond)
		newer := []*connectSynOffer{}
		for index := range len(f.channel.connectSynCompleted) {
			offer := f.admit(20+index, true)
			f.complete(offer)
			newer = append(newer, offer)
			time.Sleep(time.Millisecond)
		}
		for index, offer := range newer {
			f.answer(offer, uint64(3+index), uint64(20+index))
		}
		stats, reason := f.judge()
		if reason != blackholeNone || stats.connectSynDestinationCount != 0 || !silentConnectSince(stats).IsZero() {
			t.Fatalf("ANSWERED_CONNECT_IS_SILENCE: verdict %q on %d destinations silent since %v, want none: the exit answered every connect since it delivered",
				reason, stats.connectSynDestinationCount, silentConnectSince(stats))
		}
		if got := unansweredConnectSince(stats); !got.Equal(older[0].started) {
			t.Fatalf("the first unanswered connect is at %v, want %v", got, older[0].started)
		}
	})
}

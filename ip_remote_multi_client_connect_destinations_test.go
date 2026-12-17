// The no-receive-syn verdict's destination bar: unanswered connects to one
// destination are that destination's trouble, so the verdict needs at least
// MinBlackholeDestinations distinct destinations over the connect attempt, as
// no-receive-ack does over its window. The composed tests run a real multi
// client over in-process providers (newReraceHarness) in a synctest bubble.
package connect

import (
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The removals of the exit's channel the harness logged.
func connectDestinationsTestRemovals(h *reraceHarness, channel *multiClientChannel) []string {
	removals := []string{}
	for _, line := range h.log.linesWith("event=removal") {
		if strings.Contains(line, channel.ClientId().String()) {
			removals = append(removals, line)
		}
	}
	return removals
}

// A user flow to the test destination at index, from its own source port.
func connectDestinationsTestFlow(index int, sourcePort int) *IpPath {
	path := reraceFlow(4, index, sourcePort)
	path.DestinationIp = net.IPv4(203, 0, 113, byte(10+index)).To4()
	return path
}

// The silent provider's answer: nothing for the destinations in silent,
// everything else accepted.
func connectDestinationsTestSilentFor(silent ...*IpPath) func(*IpPath) reraceAnswer {
	return func(path *IpPath) reraceAnswer {
		for _, dead := range silent {
			if path.DestinationIp.Equal(dead.DestinationIp) && path.DestinationPort == dead.DestinationPort {
				return reraceSilent
			}
		}
		return reraceAccept
	}
}

// A working exit whose one destination does not answer a connect keeps its
// place in the window, also once it is idle: the connect re-races onto another
// exit at 3 s and connects there, and one destination's unanswered connect is
// that destination's trouble. Before, once the exit's own traffic aged out of
// its stats window, it was convicted no-receive-syn from that one
// destination's SYNs (the single-destination removals of the 2026-12-08 field
// logs).
func TestNoReceiveSynSparesAWorkingExitForOneDestination(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		dead := connectDestinationsTestFlow(0, 43001)
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0, answer: connectDestinationsTestSilentFor(dead)},
			{name: "b", tier: 1},
		}, nil)
		channel := h.channel("a")
		// a works: its user's flow carries traffic
		reraceHealthySibling(t, h, 4)

		if _, _, ok := h.connect(dead); !ok {
			t.Fatal("the user's connect never connected")
		}
		if len(h.exit("a").syns(dead)) == 0 || h.boundTo(dead) != h.channel("b") {
			t.Fatal("the connect did not try the best tier and re-race onto the other exit")
		}

		// a's own traffic ages out of its window: a is idle, with the
		// unanswered connect as all its evidence
		h.sleep(3 * time.Minute)
		if removals := connectDestinationsTestRemovals(h, channel); len(removals) != 0 || channel.IsDone() {
			t.Fatalf("one destination's unanswered connect removed the working exit: %s", strings.Join(removals, "; "))
		}
		if got := h.metrics().VerdictRemovals; got != (VerdictRemovalCounts{}) {
			t.Fatalf("verdict removals %v, want none", got)
		}
	})
}

// The user's stalled connect still re-races at 3 s, which is what lets the
// verdict wait for a second destination: on the exit that ignores it, it
// connects through another exit on its third SYN.
func TestStalledConnectStillReracesAtThreeSeconds(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		dead := connectDestinationsTestFlow(0, 43002)
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0, answer: connectDestinationsTestSilentFor(dead)},
			{name: "b", tier: 1},
		}, nil)
		reraceHealthySibling(t, h, 4)
		before := h.metrics().FlowsReraced
		synCount, elapsed, ok := h.connect(dead)
		if !ok || synCount != 3 || elapsed < reraceSynSchedule[2] || reraceSynSchedule[2]+reraceSettle < elapsed {
			t.Fatalf("the stalled connect: connected=%t after %s and %d SYNs, want on its third SYN at %s", ok, elapsed, synCount, reraceSynSchedule[2])
		}
		if h.boundTo(dead) != h.channel("b") {
			t.Fatal("the re-raced connect is not bound to the exit that answered it")
		}
		if h.metrics().FlowsReraced != before+1 {
			t.Fatalf("FlowsReraced %d, want %d: the stalled connect was re-raced once", h.metrics().FlowsReraced, before+1)
		}
	})
}

// A dead exit -- it answers no connect at all -- is still removed once the
// user's connects reach two destinations through it, and the removal is
// counted as a silent no-receive-syn removal across two destinations.
func TestNoReceiveSynRemovesADeadExitForTwoDestinations(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		first := connectDestinationsTestFlow(0, 43003)
		second := connectDestinationsTestFlow(1, 43004)
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 1},
			{name: "b", tier: 0},
		}, nil)
		b := h.exit("b")
		channel := h.channel("b")
		// b dies: it answers no connect from now on
		b.answer = reraceAlways(reraceSilent)
		h.syn(first)
		h.syn(second)
		if len(b.syns(first)) != 1 || len(b.syns(second)) != 1 {
			t.Fatal("the user's connects did not race the best-tier exit")
		}

		h.sleep(3 * time.Minute)
		removals := connectDestinationsTestRemovals(h, channel)
		if !channel.IsDone() || len(removals) != 1 || !strings.Contains(removals[0], "reason=no-receive-syn") {
			t.Fatalf("the dead exit's two unanswered destinations did not remove it no-receive-syn: %v", removals)
		}
		want := VerdictRemovalCounts{}
		want[VerdictRemovalNoReceiveSyn][1][0] = 1
		if got := h.metrics().VerdictRemovals; got != want {
			t.Fatalf("verdict removals %v, want one silent no-receive-syn across two destinations", got)
		}
	})
}

// A dead exit the user reaches only one destination through is still removed
// by the verdicts that do not wait for a second destination, within their own
// bounds: here it acknowledges nothing at all, and it is gone by
// BlackholeTimeout.
func TestDeadExitForOneDestinationIsRemovedByTheOtherVerdicts(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		only := connectDestinationsTestFlow(0, 43005)
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 1},
			{name: "b", tier: 0, providerHold: hold},
		}, nil)
		channel := h.channel("b")
		// b dies: nothing it would send the client arrives, its transport
		// acknowledgements included
		hold.set(true)
		start := time.Now()
		h.syn(only)

		bound := channel.settings.BlackholeTimeout + 2*channel.settings.BlackholePollInterval
		for !channel.IsDone() && time.Since(start) < bound {
			h.sleep(channel.settings.BlackholePollInterval)
		}
		removals := connectDestinationsTestRemovals(h, channel)
		if !channel.IsDone() || len(removals) == 0 {
			t.Fatalf("the dead exit outlived %s with one destination", bound)
		}
		if strings.Contains(removals[0], "reason=no-receive-syn") {
			t.Fatalf("the dead exit was removed by the connect verdict, want another: %s", removals[0])
		}
		hold.set(false)
	})
}

// The removal counters tell a refused connect from a silent one: an exit whose
// provider refuses the user's connects to two destinations with the
// dial-failure signal is counted as a signaled removal.
func TestVerdictRemovalCountsTheSignal(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		first := connectDestinationsTestFlow(0, 43006)
		second := connectDestinationsTestFlow(1, 43007)
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 1},
			{name: "b", tier: 0},
		}, nil)
		b := h.exit("b")
		channel := h.channel("b")
		b.answer = reraceAlways(reraceSignal)
		h.syn(first)
		h.syn(second)

		h.sleep(3 * time.Minute)
		if !channel.IsDone() {
			t.Fatal("the exit that refused two destinations was not removed")
		}
		want := VerdictRemovalCounts{}
		want[VerdictRemovalNoReceiveSyn][1][1] = 1
		if got := h.metrics().VerdictRemovals; got != want {
			t.Fatalf("verdict removals %v, want one signaled no-receive-syn across two destinations", got)
		}
	})
}

// The distinct destinations of a connect attempt: one per destination address
// and port, up to three, over the attempt rather than the stats window, and
// over again once the attempt is answered.
func TestConnectSynDestinationCount(t *testing.T) {
	ctx := t.Context()
	channel := evidenceTestChannel(ctx, DefaultMultiClientSettings())
	admit := func(path *IpPath) {
		channel.stateLock.Lock()
		offer := channel.newConnectSynOfferWithLock(connectSynDestinationKey(path))
		channel.stateLock.Unlock()
		channel.observeConnectSynAdmission(offer)
	}
	count := func() int {
		channel.stateLock.Lock()
		defer channel.stateLock.Unlock()
		return channel.connectSynDestinationCount
	}
	first := connectDestinationsTestFlow(0, 43100)
	admit(first)
	retry := connectDestinationsTestFlow(0, 43101)
	admit(retry)
	if got := count(); got != 1 {
		t.Fatalf("one destination's connects from two ports counted %d destinations, want 1", got)
	}
	otherPort := connectDestinationsTestFlow(0, 43102)
	otherPort.DestinationPort = 80
	admit(otherPort)
	admit(connectDestinationsTestFlow(1, 43103))
	admit(connectDestinationsTestFlow(2, 43104))
	if got := count(); got != 3 {
		t.Fatalf("four destinations counted %d, want the cap of 3", got)
	}
	channel.addReceiveSyn(1)
	if got := count(); got != 0 {
		t.Fatalf("an answered attempt kept %d destinations, want none", got)
	}
	if connectSynDestinationKey(nil) != 0 || connectSynDestinationKey(&IpPath{}) != 0 {
		t.Fatal("a connect with no destination has a destination key")
	}
}

// The no-receive-ack verdict's destination bar is a bar on each destination's
// own time: a destination counts once what it was sent has been unanswered for
// as long as the verdict requires. The composed tests run a real multi client
// over in-process providers (newReraceHarness) in a synctest bubble; the user's
// flows are datagrams, which no other blackhole verdict reads.
package connect

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A window of one exit that acknowledges what it is sent and answers nothing.
type receiveAckBarFixture struct {
	*reraceHarness
	channel *multiClientChannel
}

func newReceiveAckBarFixture(t *testing.T) *receiveAckBarFixture {
	f := &receiveAckBarFixture{}
	f.reraceHarness = newReraceHarness(t, []reraceExitSpec{
		{name: "a", answer: reraceAlways(reraceSilent)},
	}, nil)
	f.channel = f.reraceHarness.channel("a")
	return f
}

// The user's datagram flows to one destination.
func receiveAckBarFlows(destinationIndex int, count int) []*IpPath {
	flows := []*IpPath{}
	for i := range count {
		flows = append(flows, reraceUdpFlow(4, 1+destinationIndex, 45001+100*destinationIndex+i))
	}
	return flows
}

// Sends one datagram on each flow.
func (self *receiveAckBarFixture) offer(flows ...*IpPath) {
	self.t.Helper()
	for _, flow := range flows {
		before := len(self.exit("a").received(flow))
		self.send(ipOosUdpPacket(flow, []byte("query")))
		if len(self.exit("a").received(flow)) != before+1 {
			self.t.Fatal("the user's datagram did not reach the exit")
		}
	}
}

// Whether the exit is benched, as one whose flows are open is first, or gone.
func (self *receiveAckBarFixture) convicted() bool {
	return self.channel.IsDone() || self.channel.isQuarantined()
}

// Runs for duration, sending on each flow every two seconds, until the exit is
// convicted. Returns how long that took.
func (self *receiveAckBarFixture) run(duration time.Duration, flows ...*IpPath) time.Duration {
	self.t.Helper()
	return self.runUntil(self.convicted, duration, flows...)
}

func (self *receiveAckBarFixture) runUntil(done func() bool, duration time.Duration, flows ...*IpPath) time.Duration {
	self.t.Helper()
	const interval = 2 * time.Second
	start, offeredAt := time.Now(), time.Now()
	for !done() && time.Since(start) < duration {
		self.sleep(self.channel.settings.BlackholePollInterval / 5)
		if !done() && interval <= time.Since(offeredAt) {
			self.offer(flows...)
			offeredAt = time.Now()
		}
	}
	return time.Since(start)
}

// The exit was convicted no-receive-ack, and is removed once it has been
// benched for the whole bound with its flows still asking.
func (self *receiveAckBarFixture) requireRemoval(flows ...*IpPath) {
	self.t.Helper()
	convictions := slices.DeleteFunc(append(self.log.linesWith("event=quarantine "), self.log.linesWith("event=removal ")...), func(line string) bool {
		return !strings.Contains(line, self.channel.ClientId().String())
	})
	if len(convictions) != 1 || !strings.Contains(convictions[0], "reason=no-receive-ack") {
		self.t.Fatalf("the silent exit was not convicted no-receive-ack: %v", convictions)
	}
	bench := self.channel.settings.StatsWindowKeepUnhealthyDuration + 2*self.channel.settings.BlackholePollInterval
	if elapsed := self.runUntil(self.channel.IsDone, bench, flows...); !self.channel.IsDone() {
		self.t.Fatalf("the convicted exit is still in the window %s after it was benched", elapsed)
	}
}

// Ends the flows, as the app closing them does.
func (self *receiveAckBarFixture) close(flows ...*IpPath) {
	self.t.Helper()
	for _, flow := range flows {
		self.multiClient.retireCompletedTcpFlow(self.update(flow))
	}
	self.settle()
}

// Runs until duration after start, sending nothing.
func (self *receiveAckBarFixture) idleUntil(start time.Time, duration time.Duration) {
	self.sleep(time.Until(start.Add(duration)))
}

func receiveAckBarTest(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, test)
}

// Root cause: the bar matured on the window's oldest unanswered send alone, so
// a second destination asked a moment ago completed it at the next poll. The
// verdict now waits until the second has been unanswered for the whole bar,
// and convicts the silent exit then.
func TestNoReceiveAckWaitsForTheSecondDestinationsOwnSilence(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		f := newReceiveAckBarFixture(t)
		bar, poll := f.channel.settings.BlackholeReceiveTimeout, f.channel.settings.BlackholePollInterval
		first, second := receiveAckBarFlows(0, 1)[0], receiveAckBarFlows(1, 1)[0]
		f.offer(first)
		if elapsed := f.run(bar+5*time.Second, first); f.convicted() {
			t.Fatalf("one destination convicted the exit %s after it was asked", elapsed)
		}
		f.offer(second)
		elapsed := f.run(2*bar, first, second)
		if elapsed < bar || bar+2*poll < elapsed {
			t.Fatalf("SECOND_DESTINATION_BAR: convicted=%t %s after the second destination was asked, want from %s to %s",
				f.convicted(), elapsed, bar, bar+2*poll)
		}
		f.requireRemoval(first, second)
	})
}

// An exit with 32 flows needs four silent destinations. Three are asked at
// once and the fourth 15 seconds later: the bar runs from the fourth.
func TestNoReceiveAckWaitsForEachDestinationALoadedExitNeeds(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		f := newReceiveAckBarFixture(t)
		settings := f.channel.settings
		bar, poll := settings.BlackholeReceiveTimeout, settings.BlackholePollInterval
		const destinationCount = 4
		flowCount := destinationCount * settings.BlackholeLoadCorroboration / destinationCount
		early := []*IpPath{}
		for i := range destinationCount - 1 {
			early = append(early, receiveAckBarFlows(i, flowCount)...)
		}
		last := receiveAckBarFlows(destinationCount-1, flowCount)
		f.offer(early...)
		f.run(15*time.Second, early...)
		f.offer(last...)
		if count := f.channel.flowCount(); count != destinationCount*settings.BlackholeLoadCorroboration {
			t.Fatalf("the exit carries %d flows", count)
		}
		elapsed := f.run(2*bar, append(early, last...)...)
		if elapsed < bar || bar+2*poll < elapsed {
			t.Fatalf("LOADED_BAR: convicted=%t %s after the fourth destination was asked, want from %s to %s",
				f.convicted(), elapsed, bar, bar+2*poll)
		}
		f.requireRemoval(append(early, last...)...)
	})
}

// Destinations that fall silent together convict the exit as soon as they
// ever did: the bar after the first was asked.
func TestNoReceiveAckOfDestinationsAskedTogetherIsNoLater(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		f := newReceiveAckBarFixture(t)
		bar, poll := f.channel.settings.BlackholeReceiveTimeout, f.channel.settings.BlackholePollInterval
		flows := append(receiveAckBarFlows(0, 1), receiveAckBarFlows(1, 1)...)
		f.offer(flows...)
		if elapsed := f.run(2*bar, flows...); elapsed < bar || bar+2*poll < elapsed {
			t.Fatalf("convicted=%t %s after both destinations were asked, want from %s to %s",
				f.convicted(), elapsed, bar, bar+2*poll)
		}
		f.requireRemoval(flows...)
	})
}

// Load raises the bar before it ends: two destinations are asked in the first
// seconds, and two more, with 30 flows, before the two have been silent for the
// whole bar. It then runs from the fourth.
func TestNoReceiveAckWaitsForTheDestinationsLoadAdds(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		f := newReceiveAckBarFixture(t)
		settings := f.channel.settings
		bar, poll := settings.BlackholeReceiveTimeout, settings.BlackholePollInterval
		first, second := receiveAckBarFlows(0, 1), receiveAckBarFlows(1, 1)
		f.offer(first...)
		f.run(5*time.Second, first...)
		flows := append(first, second...)
		f.offer(second...)
		f.run(bar-3*time.Second, flows...)
		if f.convicted() {
			t.Fatal("RAISED_BAR: the exit was convicted before its second destination had been silent for the bar")
		}
		added := append(receiveAckBarFlows(2, 15), receiveAckBarFlows(3, 15)...)
		f.offer(added...)
		if count := f.channel.flowCount(); count != 4*settings.BlackholeLoadCorroboration {
			t.Fatalf("premise: the exit carries %d flows", count)
		}
		flows = append(flows, added...)
		if elapsed := f.run(2*bar, flows...); elapsed < bar || bar+2*poll < elapsed {
			t.Fatalf("RAISED_BAR: convicted=%t %s after the fourth destination was asked, want from %s to %s",
				f.convicted(), elapsed, bar, bar+2*poll)
		}
		f.requireRemoval(flows...)
	})
}

// The app's acknowledgement of an answer is no question the exit left
// unanswered: a destination that has answered everything is not silent beside a
// dead one until it is asked again.
func TestNoReceiveAckDoesNotCountTheAcknowledgementOfAnAnswer(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		alive, dead := reraceFlow(4, 2, 45101), receiveAckBarFlows(2, 1)[0]
		f := &receiveAckBarFixture{}
		f.reraceHarness = newReraceHarness(t, []reraceExitSpec{
			{name: "a", answer: func(path *IpPath) reraceAnswer {
				if reraceSameFlow(path, alive) {
					return reraceAccept
				}
				return reraceSilent
			}},
		}, nil)
		f.channel = f.reraceHarness.channel("a")
		bar, poll := f.channel.settings.BlackholeReceiveTimeout, f.channel.settings.BlackholePollInterval

		start := time.Now()
		if _, _, ok := f.connect(alive); !ok {
			t.Fatal("premise: the connect was not answered")
		}
		f.sleep(time.Millisecond)
		f.send(reraceTcpPacket(alive, tcpFlagAck, alive.SequenceNumber+1, reraceServerIsn+1, nil))
		f.idleUntil(start, 9*time.Second)
		f.offer(dead)
		f.run(20*time.Second, dead)
		if f.convicted() {
			t.Fatal("premise: the exit was convicted while its last delivery was in the window")
		}
		// the same destination is asked again and is slow to answer
		f.syn(reraceFlow(4, 2, 45102))
		if elapsed := f.run(2*bar, dead); elapsed < bar || bar+2*poll < elapsed {
			t.Fatalf("ANSWERED_DESTINATION_SILENT: convicted=%t %s after the destination that had answered was asked again, want from %s to %s",
				f.convicted(), elapsed, bar, bar+2*poll)
		}
	})
}

// A benched exit whose last flow closes while its verdict is withheld is still
// the window's case: it is not given back to selection, and goes once its
// fourth destination has been silent for the whole bar.
func TestABenchedExitIsNotReleasedWhileNoReceiveAckWaits(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		f := newReceiveAckBarFixture(t)
		settings := f.channel.settings
		bar, poll := settings.BlackholeReceiveTimeout, settings.BlackholePollInterval
		flows := append(receiveAckBarFlows(0, 1), receiveAckBarFlows(1, 1)...)
		f.offer(flows...)
		if f.run(bar+2*poll, flows...); !f.channel.isQuarantined() {
			t.Fatal("premise: the silent exit was not benched")
		}
		// what benched it leaves the window, and two more destinations are
		// asked, the second 12 s after the first
		f.sleep(settings.StatsWindowDuration + 2*time.Second)
		asked := time.Now()
		third, fourth := receiveAckBarFlows(2, 1)[0], receiveAckBarFlows(3, 1)[0]
		for _, second := range []int{0, 4, 8} {
			f.idleUntil(asked, time.Duration(second)*time.Second)
			f.offer(third)
		}
		f.idleUntil(asked, 12*time.Second)
		f.offer(fourth)
		due := time.Now().Add(bar)
		// the third's bar ends, the fourth's does not
		f.idleUntil(asked, bar+2*poll)
		if !f.channel.isQuarantined() || f.channel.IsDone() {
			t.Fatal("premise: the exit is not benched while the verdict waits")
		}
		f.close(append(flows, third, fourth)...)
		if f.channel.flowCount() != 0 {
			t.Fatal("premise: the exit still has flows")
		}
		for time.Now().Before(due.Add(2 * poll)) {
			if !f.channel.isQuarantined() && !f.channel.IsDone() {
				t.Fatalf("WAITING_EXIT_RELEASED: the silent exit is selectable again %s before its fourth destination's bar ends", time.Until(due))
			}
			// the resize pass may remove the flowless exit as unhealthy first
			verdicts := slices.DeleteFunc(f.log.linesWith("event=removal "), func(line string) bool {
				return !strings.Contains(line, "reason=no-receive-ack")
			})
			if len(verdicts) != 0 && time.Now().Before(due) {
				t.Fatalf("the verdict removed the exit %s before its fourth destination's bar ended", time.Until(due))
			}
			f.sleep(poll / 5)
		}
		if !f.channel.IsDone() {
			t.Fatal("the silent exit is still in the window after its fourth destination's bar ended")
		}
	})
}

// Six exits that fall silent together are one fact about the shared path: the
// shared-fate rule holds the verdicts of those not yet removed when it sees the
// others, and once the window has dropped the evidence nothing is left of it.
// The user is idle afterwards, and the exits deliver again much later.
func TestNoReceiveAckOfExitsSilentTogetherEndsWithItsEvidence(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		names, specs := []string{"a", "b", "c", "d", "e", "f"}, []reraceExitSpec{}
		for _, name := range names {
			specs = append(specs, reraceExitSpec{name: name, answer: reraceAlways(reraceSilent)})
		}
		h := newReraceHarness(t, specs, nil)
		settings := h.multiClient.settings
		live := func() []string {
			return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return h.channel(name) == nil || h.channel(name).IsDone() })
		}
		flows := []*IpPath{}
		for i := range 90 {
			flows = append(flows, reraceUdpFlow(4, 1+i%6, 45001+i))
		}
		for start := time.Now(); time.Since(start) < 15*time.Second; h.sleep(3 * time.Second) {
			for _, flow := range flows {
				h.send(ipOosUdpPacket(flow, []byte("query")))
			}
		}
		for _, flow := range flows {
			if update := h.update(flow); update != nil {
				h.multiClient.retireCompletedTcpFlow(update)
			}
		}
		h.sleep(settings.StatsWindowDuration)
		held := live()
		if len(held) < settings.SharedFateMinExits || len(h.log.linesWith("cause=shared_fate")) == 0 {
			t.Fatalf("premise: the shared-fate rule held no verdict: live=%v", held)
		}
		h.sleep(settings.SharedFateWindow)
		if peers := h.channel(held[0]).metrics().sharedFatePeers(NewId(), time.Now(), settings.SharedFateWindow); peers != 0 {
			t.Errorf("STALE_SHARED_FATE: %d exits are evidence of shared fate %s after the last send", peers, settings.StatsWindowDuration+settings.SharedFateWindow)
		}
		h.sleep(20 * time.Minute)
		for _, name := range held {
			h.inject(name, reraceSynAck(reraceFlow(4, 1, 42001)))
			h.sleep(15 * time.Second)
		}
		if after := live(); !slices.Equal(after, held) {
			t.Fatalf("STALE_CONVICTION: %v are left of %v, long after what they were asked", after, held)
		}
	})
}

// An exit whose verdict is withheld is evidence of shared fate all the same, as
// it is while the window convicts it.
func TestAWithheldNoReceiveAckIsSharedFateEvidence(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		f := newReceiveAckBarFixture(t)
		settings := f.channel.settings
		bar, poll := settings.BlackholeReceiveTimeout, settings.BlackholePollInterval
		first, second := receiveAckBarFlows(0, 1)[0], receiveAckBarFlows(1, 1)[0]
		f.offer(first)
		f.run(bar-2*time.Second, first)
		f.offer(second)
		peers := func() int {
			return f.channel.metrics().sharedFatePeers(NewId(), time.Now(), settings.SharedFateWindow)
		}
		if peers() != 0 {
			t.Fatal("premise: the exit is evidence before the window convicts it")
		}
		f.run(2*time.Second+2*poll, first, second)
		if f.convicted() || peers() != 1 {
			t.Fatalf("convicted=%t with %d exits as evidence, want the verdict withheld and the exit counted", f.convicted(), peers())
		}
	})
}

// Root cause: every segment counted as a question. An older provider answers
// no empty keepalive, so an exit that carried two idle connections, each with
// a keepalive every 10 s, was convicted for what such a provider never sends.
// TestIdleConnectionsWithKeepAlivesKeepTheirExit has the ones that answer.
func TestNoReceiveAckDoesNotCountEmptyKeepalives(t *testing.T) {
	receiveAckBarTest(t, func(t *testing.T) {
		f := &receiveAckBarFixture{}
		f.reraceHarness = newReraceHarness(t, []reraceExitSpec{{name: "a"}}, nil)
		f.channel = f.reraceHarness.channel("a")
		flows := []*IpPath{reraceFlow(4, 1, 43001), reraceFlow(4, 2, 43002)}
		for _, flow := range flows {
			if _, _, ok := f.connect(flow); !ok {
				t.Fatal("premise: the connect was not answered")
			}
		}
		for start := time.Now(); time.Since(start) < 5*time.Minute; f.sleep(10 * time.Second) {
			if f.convicted() {
				t.Fatalf("KEEPALIVE_COUNTED: the exit was convicted after %s of keepalives alone", time.Since(start))
			}
			for _, flow := range flows {
				f.send(reraceTcpPacket(flow, tcpFlagAck, flow.SequenceNumber, reraceServerIsn+1, nil))
			}
		}
	})
}

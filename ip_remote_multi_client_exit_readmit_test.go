package connect

// ip_remote_multi_client_exit_readmit_test.go -- an exit whose failure began
// before a network change and outlived it (ip_remote_multi_client_cooloff.go),
// against the Pixel trace of 2026-12-16: after a Wi-Fi off and on, a quality
// exit whose return stream had frozen on the old path was evicted 18 s after
// the change while no other exit was receiving yet, so the cool-off did not
// hold it, and the window drew the same provider again at once; the change had
// also dropped the cool-off of three providers convicted seconds earlier.
// Every id and address is synthetic.

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A bare speed window holding a profile, whose receiving siblings and tunnel
// ingress the test sets, and its log.
func exitReadmitTestWindow(receiving *int, lastIngress *time.Time) (*multiClientWindow, *recordingLogger) {
	window := recentExitBareWindow(&recentExitTestGenerator{}, unfixedTestProfile(WindowTypeSpeed))
	log := newRecordingLogger()
	window.log = log
	window.receivingSiblingsFunc = func(*multiClientChannel) int { return *receiving }
	window.uplinkLastIngressFunc = func() hostTime { return hostTimeOf(*lastIngress) }
	return window, log
}

// An exit a verdict with evidence from evidenceSince ended now.
func exitReadmitTestChannel(err error, evidenceSince time.Time) *multiClientChannel {
	client := stickyTestPastLifetimeChannel()
	client.firstEventTime = time.Now()
	client.addVerdictError(err, evidenceSince)
	return client
}

// Removes an ended exit as the resize pass does: classified while the window
// holds it, finished after it left.
func exitReadmitTestRemove(window *multiClientWindow, client *multiClientChannel) {
	client.stateLock.Lock()
	err := client.endErr
	client.stateLock.Unlock()
	window.clients[client.ClientId()] = client
	removal := window.classifyErrorRemoval(client, err, &clientWindowStats{}, recentExitTestWindowSize(), false)
	delete(window.clients, client.ClientId())
	removal.finish()
}

// The verdicts the cool-off holds against a provider, one of each producer's.
func exitReadmitTestVerdicts() []error {
	return []error{
		fmt.Errorf("%w: the return stream from %s stayed frozen for %s", errReceiveGapTimeout, NewId(), 15*time.Second),
		errors.New("send stalled: no ack progress for 3s"),
		errors.New("Blackhole no-send-ack (send 0/0B recv 0/0B syn 0/0 nackAge 31s synAge - dsts=2)"),
	}
}

// Whether a discovery round of a window that holds a provider leaves
// destination out.
func exitReadmitTestExcluded(window *multiClientWindow, destination MultiHopId) bool {
	excluded := map[MultiHopId]bool{}
	window.addCooloffExclusions(excluded, 1, true)
	return excluded[destination]
}

// The rule. A verdict whose evidence began before the window's last network
// change, reached after it while the tunnel receives on the new path, is the
// provider's with no receiving sibling: its failure began on the old path and
// outlived the move. Discovery leaves the provider out, and a later change
// keeps the entry. Before, with no exit receiving right after the change, the
// verdict was not held and the provider was drawn again at once.
func TestCooloffVerdictSpanningANetworkChangeIsHeldWithoutAReceivingSibling(t *testing.T) {
	for _, verdict := range exitReadmitTestVerdicts() {
		synctest.Test(t, func(t *testing.T) {
			receiving := 0
			lastIngress := time.Now()
			window, log := exitReadmitTestWindow(&receiving, &lastIngress)

			// the exit's failure begins on the old path
			evidenceSince := time.Now()
			time.Sleep(40 * time.Second)
			window.notifyNetworkChanged()
			time.Sleep(time.Second)
			// the new path delivers, from no exit with flows
			lastIngress = time.Now()
			time.Sleep(17 * time.Second)
			client := exitReadmitTestChannel(verdict, evidenceSince)
			exitReadmitTestRemove(window, client)

			if !cooloffTestNoted(window, client.Destination()) {
				t.Fatalf("%q: a verdict whose evidence began before the change was not held with no receiving sibling", verdict)
			}
			if lines := log.linesWith("action=note reason=verdict"); len(lines) != 1 || !strings.Contains(lines[0], "across_change=1") {
				t.Errorf("%q: want one note line marked across_change, got %v", verdict, lines)
			}
			if !exitReadmitTestExcluded(window, client.Destination()) {
				t.Errorf("%q: discovery did not leave the provider out", verdict)
			}

			// a later change keeps it: the failure already outlived one
			time.Sleep(5 * time.Second)
			window.notifyNetworkChanged()
			if !cooloffTestNoted(window, client.Destination()) {
				t.Errorf("%q: a later network change dropped a verdict that spanned an earlier one", verdict)
			}
			if lines := log.linesWith("action=clear reason=network_change"); len(lines) != 1 || !strings.Contains(lines[0], "count=0 kept=1") {
				t.Errorf("%q: want one clear line keeping the entry, got %v", verdict, lines)
			}
		})
	}
}

// The rule's other conditions. With no receiving sibling a verdict is not held
// when nothing has arrived since the change (the new path has not shown it
// delivers), when its evidence began after the change, when the channel
// recorded no evidence, or when the verdict came before the change.
func TestCooloffVerdictWithoutAReceivingSiblingIsNotHeldUnlessItSpansTheChange(t *testing.T) {
	verdict := exitReadmitTestVerdicts()[0]
	type exitReadmitCase struct {
		name string
		run  func(window *multiClientWindow, lastIngress *time.Time) *multiClientChannel
	}
	cases := []exitReadmitCase{
		{
			name: "no ingress since the change",
			run: func(window *multiClientWindow, lastIngress *time.Time) *multiClientChannel {
				evidenceSince := time.Now()
				time.Sleep(40 * time.Second)
				*lastIngress = time.Now()
				time.Sleep(time.Second)
				window.notifyNetworkChanged()
				time.Sleep(time.Second)
				return exitReadmitTestChannel(verdict, evidenceSince)
			},
		},
		{
			name: "evidence after the change",
			run: func(window *multiClientWindow, lastIngress *time.Time) *multiClientChannel {
				window.notifyNetworkChanged()
				time.Sleep(time.Second)
				*lastIngress = time.Now()
				evidenceSince := time.Now()
				time.Sleep(15 * time.Second)
				return exitReadmitTestChannel(verdict, evidenceSince)
			},
		},
		{
			name: "no recorded evidence",
			run: func(window *multiClientWindow, lastIngress *time.Time) *multiClientChannel {
				time.Sleep(40 * time.Second)
				window.notifyNetworkChanged()
				time.Sleep(time.Second)
				*lastIngress = time.Now()
				time.Sleep(time.Second)
				return stickyTestLostChannel(verdict)
			},
		},
		{
			name: "verdict before the change",
			run: func(window *multiClientWindow, lastIngress *time.Time) *multiClientChannel {
				evidenceSince := time.Now()
				time.Sleep(40 * time.Second)
				client := exitReadmitTestChannel(verdict, evidenceSince)
				time.Sleep(time.Second)
				window.notifyNetworkChanged()
				time.Sleep(time.Second)
				*lastIngress = time.Now()
				return client
			},
		},
	}
	for _, c := range cases {
		synctest.Test(t, func(t *testing.T) {
			receiving := 0
			lastIngress := time.Now()
			window, _ := exitReadmitTestWindow(&receiving, &lastIngress)
			client := c.run(window, &lastIngress)
			exitReadmitTestRemove(window, client)
			if cooloffTestNoted(window, client.Destination()) {
				t.Errorf("%s: a verdict with no receiving sibling was held", c.name)
			}
		})
	}
}

// A verdict on evidence from after the change keeps the rule it had: held only
// while another exit receives, and dropped by the next change, as is a
// judgment made on one path before a change. Only a verdict that spans a
// change survives one.
func TestCooloffVerdictOnEvidenceFromAfterANetworkChangeKeepsItsRule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		receiving := 0
		lastIngress := time.Now()
		window, log := exitReadmitTestWindow(&receiving, &lastIngress)

		// a judgment made before the first change
		oldPath := exitReadmitTestVerdicts()[1]
		receiving = 1
		before := exitReadmitTestChannel(oldPath, time.Now().Add(-3*time.Second))
		exitReadmitTestRemove(window, before)
		AssertEqual(t, cooloffTestNoted(window, before.Destination()), true)

		window.notifyNetworkChanged()
		AssertEqual(t, cooloffTestNoted(window, before.Destination()), false)
		time.Sleep(time.Second)
		lastIngress = time.Now()

		for _, verdict := range exitReadmitTestVerdicts() {
			// the failure begins on the new path
			evidenceSince := time.Now()
			time.Sleep(15 * time.Second)

			receiving = 0
			unjudged := exitReadmitTestChannel(verdict, evidenceSince)
			exitReadmitTestRemove(window, unjudged)
			if cooloffTestNoted(window, unjudged.Destination()) {
				t.Errorf("%q: a verdict on post-change evidence was held with no receiving sibling", verdict)
			}

			receiving = 1
			judged := exitReadmitTestChannel(verdict, evidenceSince)
			exitReadmitTestRemove(window, judged)
			if !cooloffTestNoted(window, judged.Destination()) {
				t.Errorf("%q: a verdict on post-change evidence was not held while a sibling receives", verdict)
			}
		}
		for _, line := range log.linesWith("action=note") {
			if strings.Contains(line, "across_change") {
				t.Errorf("a verdict that spans no change was marked: %s", line)
			}
		}

		// the next change drops them all
		time.Sleep(time.Second)
		window.notifyNetworkChanged()
		window.cooloff.stateLock.Lock()
		held := len(window.cooloff.entries)
		window.cooloff.stateLock.Unlock()
		AssertEqual(t, held, 0)
		lines := log.linesWith("action=clear reason=network_change")
		AssertEqual(t, len(lines), 2)
		if !strings.HasSuffix(strings.TrimSpace(lines[1]), "count=3") {
			t.Errorf("the second change's clear line is %q, want count=3 and nothing kept", lines[1])
		}
	})
}

// Each verdict records when its evidence began, with the verdict: the hole of
// a receive gap eviction (the oldest open gap, else its timer ago), the
// unacked run of a send stall, and the earliest clock of a blackhole verdict.
func TestVerdictsRecordWhenTheirEvidenceBegan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// a receive gap eviction, the hole open since holeSince
		gapped := stickyTestPastLifetimeChannel()
		gapped.client = &Client{}
		holeSince := time.Now()
		gapped.client.receiveGaps.set(&ReceiveSequence{}, TransferPath{SourceId: NewId()}, holeSince)
		gapped.uplinkLastIngressFunc = func() hostTime { return hostTimeOf(time.Now()) }
		time.Sleep(15 * time.Second)
		gapped.receiveGapTimedOut(TransferPath{SourceId: NewId()}, 15*time.Second)
		evidenceSince, verdictTime := gapped.verdictEvidence()
		if !evidenceSince.Equal(holeSince) || !verdictTime.Equal(time.Now()) {
			t.Errorf("receive gap: evidence since %s at %s, want the hole %s at now %s", evidenceSince, verdictTime, holeSince, time.Now())
		}

		// with no gap left open, the timer that fired before the eviction, which
		// the verdict names
		expired := stickyTestPastLifetimeChannel()
		expired.client = &Client{settings: &ClientSettings{ReceiveBufferSettings: &ReceiveBufferSettings{GapTimeout: time.Minute, WarmGapTimeout: 15 * time.Second}}}
		expired.uplinkLastIngressFunc = func() hostTime { return hostTimeOf(time.Now()) }
		expired.receiveGapTimedOut(TransferPath{SourceId: NewId()}, 15*time.Second)
		if evidenceSince, _ := expired.verdictEvidence(); !evidenceSince.Equal(time.Now().Add(-15 * time.Second)) {
			t.Errorf("receive gap with no open gap: evidence since %s, want the timer ago", evidenceSince)
		}
		if expired.endErr == nil || !strings.HasSuffix(expired.endErr.Error(), "stayed frozen for 15s") {
			t.Errorf("receive gap: verdict %v, want the timer that fired named", expired.endErr)
		}

		// a send stall, from its unacked run
		stalled := stallTestChannel()
		stalled.ctx, stalled.cancel = t.Context(), func() {}
		stalled.addSend(1440, udpTestPath(4))
		stalled.stateLock.Lock()
		runSince := stalled.pendingSendTime
		stalled.stateLock.Unlock()
		time.Sleep(time.Second)
		window := watchdogTestWindow(stalled, receivingSibling())
		AssertEqual(t, window.convictSendStalls(20*time.Millisecond), true)
		if evidenceSince, verdictTime := stalled.verdictEvidence(); !evidenceSince.Equal(runSince) || !verdictTime.Equal(time.Now()) {
			t.Errorf("send stall: evidence since %s at %s, want the run %s at now", evidenceSince, verdictTime, runSince)
		}

		// a blackhole verdict, from the earliest clock of its evidence
		blackholed := stallTestChannel()
		blackholed.ctx = t.Context()
		nackSince := time.Now().Add(-31 * time.Second)
		stats := &clientWindowStats{firstSendNackTime: nackSince}
		AssertEqual(t, blackholed.commitBlackholeVerdict(blackholeNoSendAck, stats, errors.New("Blackhole no-send-ack (synthetic)")), true)
		if evidenceSince, _ := blackholed.verdictEvidence(); !evidenceSince.Equal(nackSince) {
			t.Errorf("blackhole verdict: evidence since %s, want %s", evidenceSince, nackSince)
		}

		// only the end error records it
		blackholed.addVerdictError(errors.New("send stalled: later"), time.Now())
		if evidenceSince, _ := blackholed.verdictEvidence(); !evidenceSince.Equal(nackSince) {
			t.Errorf("a later verdict on an ended channel moved its evidence to %s", evidenceSince)
		}
	})
}

// The test providers, with discovery held, once armed, until the window has
// retired the frozen exit's channel. The platform offers a provider again as
// soon as the window no longer holds it; the test generator reads that from
// its own minted args, which only the channel's asynchronous retirement
// releases, so without the hold a round could run before it and find the
// provider still held.
type exitReadmitTestGenerator struct {
	*reraceGenerator

	stateLock sync.Mutex
	// the frozen exit's channel, whose retirement closes retired
	retiring Id
	retired  chan struct{}
}

// Holds discovery until the channel of clientId is retired.
func (self *exitReadmitTestGenerator) holdUntilRetired(clientId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.retiring = clientId
	self.retired = make(chan struct{})
}

func (self *exitReadmitTestGenerator) wait() {
	self.stateLock.Lock()
	retired := self.retired
	self.stateLock.Unlock()
	if retired != nil {
		<-retired
	}
}

func (self *exitReadmitTestGenerator) release(args *MultiClientGeneratorClientArgs) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.retired != nil && args != nil && args.ClientId == self.retiring {
		close(self.retired)
		self.retired = nil
	}
}

func (self *exitReadmitTestGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	self.wait()
	return self.reraceGenerator.NextDestinations(count, excludeDestinations, rankMode)
}

func (self *exitReadmitTestGenerator) NextDestinationsWithIpFamily(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	self.wait()
	return self.reraceGenerator.NextDestinationsWithIpFamily(count, excludeDestinations, rankMode, ipFamily)
}

func (self *exitReadmitTestGenerator) RemoveClientArgs(args *MultiClientGeneratorClientArgs) {
	self.reraceGenerator.RemoveClientArgs(args)
	self.release(args)
}

func (self *exitReadmitTestGenerator) RemoveClientWithArgs(client *Client, args *MultiClientGeneratorClientArgs) {
	self.reraceGenerator.RemoveClientWithArgs(client, args)
	self.release(args)
}

// The trace, on a real multi client over in-process providers in synctest
// time. The quality exit that carries the app's https flow loses one return
// item for good, so its return stream freezes; the network changes three
// seconds later; the tunnel keeps receiving, but from an exit that carries no
// flow, so no sibling is receiving when the frozen exit is evicted at its gap
// timeout after the change. The provider is not drawn again: the window fills
// from the spare provider instead, and the app's next https flow goes to the
// receiving sibling. Before, the window evaluated the frozen provider again at
// once and the next flow went to it. Discovery lists one provider a call, the
// best first, and answers only once the frozen exit's channel is retired, as
// the platform offers a provider the window no longer holds.
func TestExitFrozenBeforeANetworkChangeIsNotReadmittedAfterItsEviction(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		gap := newExitStallGapRelay()
		var generator *exitReadmitTestGenerator
		harness := newReraceHarnessWithGenerator(t, []reraceExitSpec{
			{
				name:          "frozen",
				tier:          0,
				providerRelay: gap,
				clientSettings: func(settings *ClientSettings) {
					settings.ReceiveBufferSettings.GapTimeout = exitStallTestAppGapTimeout
				},
			},
			{name: "sibling", tier: 1},
		}, exitStallWindowSettings(2, func(settings *MultiClientSettings) {
			// discovery lists one provider a call, the platform's best
			// first, so the frozen provider is the one a round draws unless
			// it is left out
			settings.WindowExpandBlockCount = 1
		}), func(inner *reraceGenerator) MultiClientGenerator {
			generator = &exitReadmitTestGenerator{reraceGenerator: inner}
			return generator
		})
		frozen := harness.channel("frozen")
		sibling := harness.channel("sibling")
		// a provider the window can draw once the frozen exit leaves, so the
		// cool-off does not leave discovery empty (the starvation escape)
		harness.addExit(reraceExitSpec{name: "spare", tier: 2})

		tcp := exitStallFlow(1, 43001, 443)
		if _, _, ok := harness.connect(tcp); !ok {
			t.Fatal("the https flow never connected")
		}
		if harness.boundTo(tcp) != frozen {
			t.Fatal("the https flow did not start on the exit that freezes")
		}

		// a late probe answer from the sibling, which carries no flow, as the
		// trace's prober drew after the change: the tunnel receives, and no
		// exit with flows does
		probeAnswer := &IpPath{
			Version:         4,
			Protocol:        IpProtocolUdp,
			SourceIp:        net.IPv4(192, 0, 2, 53).To4(),
			SourcePort:      53,
			DestinationIp:   probeSourceIp4,
			DestinationPort: probeSourcePortMin,
		}
		warm := func() {
			harness.inject("sibling", ipOosUdpPacket(probeAnswer, []byte("late probe answer")))
		}

		// the first return item after this is lost for good
		gap.arm()
		harness.send(reraceSegment(tcp, 0, []byte("first")))
		if !gap.holeOpen() {
			t.Fatal("the provider's first return item was not dropped")
		}
		harness.send(reraceSegment(tcp, uint32(len("first")), []byte("second")))
		holeStart := time.Now()
		for time.Since(holeStart) < 3*time.Second {
			warm()
			harness.sleep(500 * time.Millisecond)
		}

		harness.multiClient.NotifyNetworkChanged()
		changeTime := time.Now()
		generator.holdUntilRetired(frozen.ClientId())
		evaluations := harness.exit("frozen").evaluations.Load()
		for exitStallChannel(harness, "frozen") == frozen && time.Since(changeTime) < 2*exitStallTestAppGapTimeout {
			warm()
			harness.sleep(500 * time.Millisecond)
		}
		if exitStallChannel(harness, "frozen") == frozen {
			t.Fatalf("the frozen exit was still in its window %s after the change", time.Since(changeTime))
		}
		evictTime := time.Now()

		// the window fills again, and keeps filling, without the frozen provider
		harness.waitForExits(2)
		for time.Since(evictTime) < 10*time.Second {
			warm()
			harness.sleep(500 * time.Millisecond)
		}
		if again := harness.exit("frozen").evaluations.Load() - evaluations; again != 0 {
			t.Errorf("the window evaluated the frozen provider %d time(s) within %s of its eviction", again, time.Since(evictTime))
		}
		if readmitted := exitStallChannel(harness, "frozen"); readmitted != nil {
			t.Errorf("the frozen provider was admitted again %s after its eviction", time.Since(evictTime))
		}
		if exitStallChannel(harness, "spare") == nil {
			t.Error("the window did not fill from the spare provider")
		}

		// the app's next https flow goes to the sibling, which receives
		reconnect := exitStallFlow(1, 43002, 443)
		synCount, _, ok := harness.connect(reconnect)
		if !ok || synCount != 1 || harness.boundTo(reconnect) != sibling {
			t.Errorf("the next https flow took %d SYNs (ok %t) to %s, want one SYN to the sibling", synCount, ok, exitStallName(harness, harness.boundTo(reconnect)))
		}
		if !sibling.hasRecentReceive(time.Second) {
			t.Error("the sibling did not receive the flow's answer")
		}
	})
}

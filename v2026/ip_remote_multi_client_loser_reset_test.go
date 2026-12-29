// A losing exit whose send queue is full refuses the reset its race's commit
// offers. The reset is offered again until the exit takes it or nothing is
// left there to close. The tests run a real multi client over in-process
// providers (newReraceHarness) in a synctest bubble.
package connect

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Two exits: "winner" answers every connect once its hold lifts, and "loser"
// carries the user's download and answers no other connect.
type loserResetFixture struct {
	*reraceHarness
	download *IpPath
	// holds the winner's answers
	answers *reraceProviderHold
	// holds what the device sends to the loser
	uplink *reraceProviderHold
	// holds the loser's send source at the group it took from its queue
	sender *reraceProviderHold
	acks   uint32
	// the raced connects arrive in a native batch, as a phone's do, so the race
	// keeps each losing exit's opening
	native bool
}

func newLoserResetFixture(t *testing.T, configure func(*MultiClientSettings)) *loserResetFixture {
	f := &loserResetFixture{
		download: reraceFlow(4, 1, 44001),
		answers:  newReraceProviderHold(),
		uplink:   newReraceProviderHold(),
		sender:   newReraceProviderHold(),
	}
	f.reraceHarness = newReraceHarness(t, []reraceExitSpec{
		{name: "winner", providerHold: f.answers, answer: connectDestinationsTestSilentFor(f.download)},
		{name: "loser", sourceRelay: f.uplink, answer: func(path *IpPath) reraceAnswer {
			if reraceSameFlow(path, f.download) {
				return reraceAccept
			}
			return reraceSilent
		}, clientSettings: func(settings *ClientSettings) {
			settings.SendBufferSettings.SequenceBufferSize = 4
			settings.SendBufferSettings.beforeGroupRetainForTest = func() {
				for held, changed := f.sender.snapshot(); held; held, changed = f.sender.snapshot() {
					<-changed
				}
			}
		}},
	}, configure)
	if _, _, ok := f.connect(f.download); !ok {
		t.Fatal("the user's download did not connect")
	}
	return f
}

// Sends the next acknowledgement of the user's download, which the loser
// carries. Whether its send queue took it.
func (self *loserResetFixture) ackDownload() bool {
	self.acks += 1
	return self.send(reraceTcpPacket(self.download, tcpFlagAck, self.download.SequenceNumber+1, reraceServerIsn+1+self.acks*2800, nil))
}

// Races each new flow on both exits, fills the loser's send queue with the
// download's acknowledgements, and lets the winner's answers in.
func (self *loserResetFixture) raceWithLoserFull(flows ...*IpPath) {
	self.t.Helper()
	self.answers.set(true)
	for _, flow := range flows {
		if self.native {
			self.nativeSyn(flow)
		} else {
			self.syn(flow)
		}
		if len(self.exit("loser").syns(flow)) == 0 || len(self.exit("winner").syns(flow)) == 0 {
			self.t.Fatal("the user's connect did not race both exits")
		}
	}
	self.uplink.set(true)
	for full := false; !full; {
		if 64 <= self.acks {
			self.t.Fatal("the loser's send queue does not fill")
		}
		full = !self.ackDownload()
	}
	self.answers.set(false)
	self.settle()
	for _, flow := range flows {
		if self.boundTo(flow) != self.channel("winner") {
			self.t.Fatal("the user's connect did not commit to the exit that answered")
		}
	}
}

func (self *loserResetFixture) nativeSyn(flow *IpPath) {
	self.t.Helper()
	packet, accepted := reraceTcpPacket(flow, tcpFlagSyn, flow.SequenceNumber, 0, nil), [1]bool{}
	if count := self.multiClient.SendNativePacketBatchWithResults(
		self.source, protocol.ProvideMode_Network, [][]byte{packet}, reraceSendTimeout, accepted[:],
	); count != 1 || !accepted[0] {
		self.t.Fatal("the multi client refused the user's connect")
	}
	self.settle()
}

func loserResetCount(loser *reraceExit, flow *IpPath) (count int) {
	for _, packet := range loser.received(flow) {
		if packet.path.Rst {
			count += 1
		}
	}
	return
}

func loserResetTest(t *testing.T, test func(t *testing.T)) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, test)
}

// Root cause: the commit offered the reset once, without waiting, and ignored
// the refusal, so a losing exit whose send queue was full never got one and
// its provider kept the connection it dialed until its idle timeout.
func TestRefusedLoserResetReachesTheProvider(t *testing.T) {
	loserResetTest(t, func(t *testing.T) {
		f := newLoserResetFixture(t, nil)
		flow := reraceFlow(4, 2, 44002)
		f.raceWithLoserFull(flow)
		f.sleep(3 * time.Second)
		if loserResetCount(f.exit("loser"), flow) != 0 {
			t.Fatal("premise: a reset passed the held uplink")
		}
		f.uplink.set(false)
		f.sleep(5 * time.Second)
		if got := loserResetCount(f.exit("loser"), flow); got != 1 {
			t.Fatalf("LOSER_NOT_RESET: the losing provider got %d resets for the connection it dialed, want 1", got)
		}
		if f.boundTo(flow) != f.channel("winner") || len(f.exit("winner").received(flow)) != 1 {
			t.Fatal("the reset touched the winner's connection")
		}
	})
}

// The app closes the connection while the losing exit still refuses its reset:
// the provider's connection is no less open, and the reset still reaches it.
func TestRefusedLoserResetOutlivesItsFlow(t *testing.T) {
	loserResetTest(t, func(t *testing.T) {
		f := newLoserResetFixture(t, nil)
		flow := reraceFlow(4, 2, 44002)
		f.raceWithLoserFull(flow)
		update := f.update(flow)
		f.multiClient.retireCompletedTcpFlow(update)
		f.settle()
		if f.update(flow) != nil || !update.IsDone() {
			t.Fatal("premise: the flow is still open")
		}
		f.uplink.set(false)
		f.sleep(5 * time.Second)
		if got := loserResetCount(f.exit("loser"), flow); got != 1 {
			t.Fatalf("the losing provider got %d resets for the connection it dialed, want 1", got)
		}
		if got, want := f.multiClient.LoserResetCounts(), (LoserResetCounts{Refused: 1, Taken: 1}); got != want {
			t.Fatalf("counts %+v, want %+v", got, want)
		}
	})
}

// A reset the losing exit took is reliable: one lost on the way is resent and
// needs no other offer.
func TestTakenLoserResetSurvivesLoss(t *testing.T) {
	loserResetTest(t, func(t *testing.T) {
		answers := newReraceProviderHold()
		loss := &linkOutageTestDropRelay{}
		h := newReraceHarness(t, []reraceExitSpec{
			{name: "winner", providerHold: answers},
			{name: "loser", sourceRelay: loss, answer: reraceAlways(reraceSilent)},
		}, nil)
		flow := reraceFlow(4, 2, 44002)
		answers.set(true)
		h.syn(flow)
		loss.set(true)
		answers.set(false)
		h.sleep(2 * time.Second)
		if len(h.exit("loser").syns(flow)) != 1 || h.boundTo(flow) != h.channel("winner") ||
			loserResetCount(h.exit("loser"), flow) != 0 || h.multiClient.LoserResetCounts() != (LoserResetCounts{}) {
			t.Fatal("premise: the losing exit did not take a reset that was then lost")
		}
		loss.set(false)
		h.sleep(5 * time.Second)
		if got := loserResetCount(h.exit("loser"), flow); got != 1 {
			t.Fatalf("the losing provider got %d resets for the connection it dialed, want 1", got)
		}
	})
}

// Held resets are bounded and counted in the ledger, and nothing of them is
// left once their exit ends, nor once the multi client closes.
func TestHeldLoserResetsAreBoundedAndReleased(t *testing.T) {
	for _, end := range []string{"exit", "close"} {
		t.Run(end, func(t *testing.T) {
			loserResetTest(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(4))
				f := newLoserResetFixture(t, func(settings *MultiClientSettings) {
					settings.FlowMemoryBudget = budget
					settings.LoserResetRetryMaxCount = 2
				})
				f.raceWithLoserFull(reraceFlow(4, 2, 44002), reraceFlow(4, 3, 44003), reraceFlow(4, 4, 44004))
				f.sleep(3 * time.Second)
				if got, want := f.multiClient.LoserResetCounts(), (LoserResetCounts{Refused: 3, Dropped: 1, Held: 2}); got != want {
					t.Fatalf("held: counts %+v, want %+v", got, want)
				}
				if len(f.log.linesWith("event=loser_reset_refused")) != 2 {
					t.Fatal("the refusals are not logged at powers of two")
				}
				if end == "exit" {
					counted := budget.CountedByteCount()
					f.channel("loser").Cancel()
					f.sleep(3 * time.Second)
					if freed := counted - budget.CountedByteCount(); freed < 2*loserResetByteCount() {
						t.Fatalf("the ended exit freed %d bytes of the ledger, fewer than its two held resets", freed)
					}
				} else {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					if err := f.multiClient.CloseAndWait(ctx); err != nil {
						t.Fatal(err)
					}
					if got := budget.HeldByteCount(); got != 0 {
						t.Fatalf("the closed multi client left %d bytes in the ledger", got)
					}
				}
				if got, want := f.multiClient.LoserResetCounts(), (LoserResetCounts{Refused: 3, Dropped: 3}); got != want {
					t.Fatalf("ended: counts %+v, want %+v", got, want)
				}
				f.multiClient.loserResets.stateLock.Lock()
				defer f.multiClient.loserResets.stateLock.Unlock()
				if f.multiClient.loserResets.running {
					t.Fatal("the worker outlived the last held reset")
				}
			})
		})
	}
}

// A held reset is given up once nothing is left at the exit for it to close,
// and in particular once the exit carries the 5-tuple again: it would reset
// the live connection there.
func TestLoserResetIsOverWhenItsExitCarriesTheFlowAgain(t *testing.T) {
	loserResetTest(t, func(t *testing.T) {
		f := newLoserResetFixture(t, nil)
		flow := reraceFlow(4, 2, 44002)
		f.syn(flow)
		update, winner, loser := f.update(flow), f.channel("winner"), f.channel("loser")
		if f.boundTo(flow) != winner {
			t.Fatal("premise: the flow is not bound to the winner")
		}
		now := time.Now()
		reset := func(client *multiClientChannel, update *multiClientChannelUpdate) *loserReset {
			return &loserReset{parent: f.multiClient, client: client, ipPath: flow, update: weak.Make(update), refusedTime: now}
		}
		timeout := f.multiClient.settings.LoserResetRetryTimeout
		for _, test := range []struct {
			name  string
			reset *loserReset
			now   time.Time
			want  bool
		}{
			{"committed to another exit", reset(loser, update), now, false},
			{"just inside the provider's idle timeout", reset(loser, update), now.Add(timeout - 1), false},
			{"past the provider's idle timeout", reset(loser, update), now.Add(timeout), true},
			{"bound to the exit again", reset(winner, update), now, true},
			{"a newer flow on the 5-tuple", reset(loser, &multiClientChannelUpdate{}), now, true},
		} {
			if _, got := f.multiClient.loserResetOver(test.reset, test.now); got != test.want {
				t.Errorf("%s: over=%t, want %t", test.name, got, test.want)
			}
		}
		held := reset(loser, update)
		f.multiClient.retireCompletedTcpFlow(update)
		if ended, over := f.multiClient.loserResetOver(held, now); over || ended != nil {
			t.Error("the flow ended: over, want held")
		}
		loser.Cancel()
		if _, over := f.multiClient.loserResetOver(held, now); !over {
			t.Error("the exit ended: held, want over")
		}
	})
}

// A reset the exit took is withdrawn from its queue once it is over, counted,
// and books nothing against the exit; one that is not over is written.
func TestTakenLoserResetIsWithdrawnOnceItIsOver(t *testing.T) {
	for _, over := range []bool{false, true} {
		t.Run(fmt.Sprintf("over=%t", over), func(t *testing.T) {
			loserResetTest(t, func(t *testing.T) {
				f := newLoserResetFixture(t, nil)
				flow := reraceFlow(4, 2, 44002)
				f.syn(flow)
				update, loser := f.update(flow), f.channel("loser")
				if f.boundTo(flow) != f.channel("winner") || loserResetCount(f.exit("loser"), flow) != 1 {
					t.Fatal("premise: the losing exit was not reset")
				}
				reset := &loserReset{
					parent: f.multiClient, client: loser, ipPath: flow, update: weak.Make(update), refusedTime: time.Now(),
				}
				if over {
					f.answers.set(true)
					f.multiClient.retireCompletedTcpFlow(update)
					f.syn(flow)
					update = nil
				}
				if !f.multiClient.offerLoserReset(reset, update) {
					t.Fatal("the exit did not take the reset")
				}
				f.sleep(5 * time.Second)
				want, wantCounts := 2, LoserResetCounts{}
				if over {
					want, wantCounts = 1, LoserResetCounts{Withdrawn: 1}
				}
				if got := loserResetCount(f.exit("loser"), flow); got != want {
					t.Fatalf("the losing provider got %d resets, want %d", got, want)
				}
				if got := f.multiClient.LoserResetCounts(); got != wantCounts {
					t.Fatalf("counts %+v, want %+v", got, wantCounts)
				}
				if stats, err := loser.WindowStats(); err != nil || stats.sendNackCount != 0 {
					t.Fatalf("the exit is left with %d outstanding sends, err=%v", stats.sendNackCount, err)
				}
			})
		})
	}
}

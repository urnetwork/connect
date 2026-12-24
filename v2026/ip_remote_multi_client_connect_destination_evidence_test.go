// The no-receive-syn destination bar reads the destinations of the attempt's
// remaining unanswered evidence. A connect the exit answered individually (its
// exact connected-race reset) or one proven unwritten is not silence through
// the exit, so its destination must not hold the bar for the others.
package connect

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type connectDestinationEvidenceFixture struct {
	t        *testing.T
	settings *MultiClientSettings
	channel  *multiClientChannel
	source   *SendSequence
}

func newConnectDestinationEvidenceFixture(t *testing.T) *connectDestinationEvidenceFixture {
	settings := DefaultMultiClientSettings()
	if settings.MinBlackholeDestinations != 2 {
		t.Fatalf("the default connect destination bar is %d, want 2", settings.MinBlackholeDestinations)
	}
	return &connectDestinationEvidenceFixture{
		t: t, settings: settings,
		channel: evidenceTestChannel(t.Context(), settings),
		source:  &SendSequence{ctx: t.Context()},
	}
}

// One admitted SYN offer to the test destination at index, through the same
// admission entry as a send. eligible marks a native opening that keeps an
// exact completed slot; an ineligible completed offer folds into the opaque
// clock, which no individual answer can retire.
func (self *connectDestinationEvidenceFixture) admit(index int, eligible bool) *connectSynOffer {
	path := connectDestinationsTestFlow(index, 44100+index)
	self.channel.stateLock.Lock()
	offer := self.channel.newConnectSynOfferWithLock(connectSynDestinationKey(path))
	self.channel.stateLock.Unlock()
	offer.orderedReturnEligible = eligible
	self.channel.resolveConnectSynAdmission(offer, true)
	return offer
}

// The successful terminal of a materialized SYN retains its evidence.
func (self *connectDestinationEvidenceFixture) complete(offer *connectSynOffer) {
	offer.materialized.Store(true)
	self.channel.finishConnectSynOffer(offer, true)
}

// The provider's exact connected-race reset for the losing opening, through
// the production sender path (applyConnectedRaceReset): the provider's dial
// returned before the reset canceled it, so the exit connected this offer.
func (self *connectDestinationEvidenceFixture) answer(offer *connectSynOffer, original, reset uint64) {
	self.t.Helper()
	group := &parsedPacketGroup{completionClient: self.channel, nativeRaceReset: &nativeRaceOpening{
		source: self.source.ctx.Done(), ordinal: original, resetOrdinal: reset, offer: offer,
	}}
	item := &sendItem{transferItem: transferItem{sequenceNumber: reset}}
	item.acks.add(sendAckRecord{target: group})
	head := reset + 1
	self.source.applyConnectedRaceReset(item, sequenceAck{
		sequenceNumber: head, connectedRaceReset: uint32(head-reset)<<16 | uint32(reset-original),
	}, head)
	if !offer.orderedAnswer.Load() || !self.channel.connectSynAnswersPending.Load() {
		self.t.Fatal("the exact connected-race reset did not answer its offer")
	}
}

// Idles the exit past the stats window and the ordinary connect bar, so its
// unanswered connects are all the evidence left, and judges it with the
// production destination bar.
func (self *connectDestinationEvidenceFixture) judge() (*clientWindowStats, blackholeReason) {
	self.t.Helper()
	time.Sleep(max(self.settings.BlackholeConnectTimeout, self.settings.StatsWindowDuration) + 2*self.settings.StatsWindowBucketDuration)
	stats, err := self.channel.WindowStats()
	if err != nil {
		self.t.Fatal(err)
	}
	if stats.receiveSynCount != 0 || stats.receiveAckCount != 0 || stats.sendSynCount != 0 {
		self.t.Fatal("the exit's connects still occupy its recent window")
	}
	reason, held := blackholeReasonFromStats(time.Now(), stats, 0, 0, self.settings.BlackholeConnectTimeout, blackholeGates{
		minConnectDestinations: self.settings.MinBlackholeDestinations,
	})
	if held != blackholeNone {
		self.t.Fatalf("open gates held %q", held)
	}
	return stats, reason
}

func TestNoReceiveSynBarCountsOnlyUnansweredDestinations(t *testing.T) {
	for _, test := range []struct {
		name string
		// arrange returns the offer that must own the clock
		arrange          func(f *connectDestinationEvidenceFixture) *connectSynOffer
		wantDestinations int
		wantReason       blackholeReason
	}{
		{
			// The retained Fast32 shape: a completed losing opening kept its
			// clock while a sibling opening on the same exit, to another
			// destination, was reset connected by its provider.
			name: "answered-sibling",
			arrange: func(f *connectDestinationEvidenceFixture) *connectSynOffer {
				stuck := f.admit(0, true)
				f.complete(stuck)
				time.Sleep(time.Millisecond)
				sibling := f.admit(1, true)
				f.complete(sibling)
				f.answer(sibling, 3, 8)
				return stuck
			},
			wantDestinations: 1,
			wantReason:       blackholeNone,
		},
		{
			// A sibling admitted and then proven unwritten was never provider
			// silence (packetGroupTransferUnwritten).
			name: "unwritten-sibling",
			arrange: func(f *connectDestinationEvidenceFixture) *connectSynOffer {
				stuck := f.admit(0, true)
				f.complete(stuck)
				time.Sleep(time.Millisecond)
				sibling := f.admit(1, true)
				f.channel.finishConnectSynOffer(sibling, false)
				return stuck
			},
			wantDestinations: 1,
			wantReason:       blackholeNone,
		},
		{
			// Control: two destinations both silent through the exit still
			// convict it, as TestNoReceiveSynRemovesADeadExitForTwoDestinations.
			name: "both-silent",
			arrange: func(f *connectDestinationEvidenceFixture) *connectSynOffer {
				stuck := f.admit(0, true)
				f.complete(stuck)
				time.Sleep(time.Millisecond)
				f.complete(f.admit(1, true))
				return stuck
			},
			wantDestinations: 2,
			wantReason:       blackholeNoReceiveSyn,
		},
		{
			// Control: opaque completed evidence cannot be retired one by one,
			// so its destination stays with the attempt when another offer's
			// answer rebuilds the count.
			name: "opaque-destination-kept",
			arrange: func(f *connectDestinationEvidenceFixture) *connectSynOffer {
				opaque := f.admit(1, false)
				f.complete(opaque)
				time.Sleep(time.Millisecond)
				answered := f.admit(0, true)
				f.complete(answered)
				time.Sleep(time.Millisecond)
				f.complete(f.admit(2, true))
				f.answer(answered, 3, 8)
				return opaque
			},
			wantDestinations: 2,
			wantReason:       blackholeNoReceiveSyn,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newConnectDestinationEvidenceFixture(t)
				owner := test.arrange(f)
				stats, reason := f.judge()
				if got := unansweredConnectSince(stats); !got.Equal(owner.started) {
					t.Fatalf("unanswered clock %v, want the remaining offer's %v", got, owner.started)
				}
				if stats.connectSynDestinationCount != test.wantDestinations || reason != test.wantReason {
					t.Fatalf("NO_RECEIVE_SYN_DESTINATIONS: unanswered destinations=%d verdict=%q, want %d and %q",
						stats.connectSynDestinationCount, reason, test.wantDestinations, test.wantReason)
				}
			})
		})
	}
}

// The locked commit re-reads connect evidence after the verdict pass sampled
// it. An exact answer landing in between can leave the oldest clock unchanged
// while removing the second destination: the bar no longer holds, so the
// stale verdict must not remove the exit.
func TestNoReceiveSynCommitRechecksTheDestinationBar(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newConnectDestinationEvidenceFixture(t)
		stuck := f.admit(0, true)
		f.complete(stuck)
		time.Sleep(time.Millisecond)
		sibling := f.admit(1, true)
		f.complete(sibling)
		stats, reason := f.judge()
		if reason != blackholeNoReceiveSyn || stats.connectSynDestinationCount != 2 {
			t.Fatalf("premise: verdict=%q destinations=%d, want no-receive-syn across 2", reason, stats.connectSynDestinationCount)
		}
		f.answer(sibling, 3, 8)
		if f.channel.commitBlackholeVerdict(blackholeNoReceiveSyn, stats, errors.New("Blackhole no-receive-syn")) {
			t.Fatal("NO_RECEIVE_SYN_STALE_COMMIT: the commit removed the exit after the second destination was answered")
		}
		f.channel.stateLock.Lock()
		endErr := f.channel.endErr
		f.channel.stateLock.Unlock()
		if endErr != nil {
			t.Fatalf("the refused commit ended the channel: %v", endErr)
		}
		// The remaining single-destination evidence is still judged normally.
		stats, reason = f.judge()
		if reason != blackholeNone || stats.connectSynDestinationCount != 1 || !unansweredConnectSince(stats).Equal(stuck.started) {
			t.Fatalf("after the answer: verdict=%q destinations=%d clock=%v", reason, stats.connectSynDestinationCount, unansweredConnectSince(stats))
		}
	})
}

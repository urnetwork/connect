// The provider's pre-dial evidence for a losing native opening has two
// halves on separate streams: ownership of the queued TCP generation, a
// reverse frame published when the SYN enters its queue, and the
// cancellation of that same generation, carried by the solicited reset's ACK.
// A loser whose SYN reaches a congested provider late publishes ownership
// after this client chose the race winner, and the cumulative ACK carrying
// the cancellation can overtake the ownership frame. Neither order changes
// what the provider proved, so either must retire the offer's deadline.
package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

const (
	queuedJoinIsn      uint32 = 0x5eed0001
	queuedJoinOrder    uint64 = 9
	queuedJoinOriginal uint64 = 7
	queuedJoinReset    uint64 = 11
)

type queuedOpeningJoinFixture struct {
	t        *testing.T
	update   *multiClientChannelUpdate
	channel  *multiClientChannel
	sequence *SendSequence
	provider Id
	offer    *connectSynOffer
	opening  *nativeRaceOpening
	reset    *sendItem
}

// One materialized native opening of a raced flow on a losing exit, recorded
// at its original ordinal by the production hook, with its original still
// unacknowledged in the source sequence.
func newQueuedOpeningJoinFixture(t *testing.T) *queuedOpeningJoinFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	provider := NewId()
	channel := evidenceTestChannel(ctx, DefaultMultiClientSettings())
	channel.args = &multiClientChannelArgs{Destination: RequireMultiHopId(provider)}
	sequence := &SendSequence{ctx: ctx, sequenceId: NewId(), destination: provider, resendQueue: newResendQueue(nil, 0)}
	channel.client.sendBuffer = &SendBuffer{sendSequencesBySequenceId: map[Id]*SendSequence{sequence.sequenceId: sequence}}

	path := reraceFlow(4, 0, 51600)
	packet := reraceTcpPacket(path, tcpFlagSyn, queuedJoinIsn, 0, nil)
	parsed, payload, err := ParseIpPathWithPayload(packet)
	if err != nil {
		t.Fatal(err)
	}
	channel.stateLock.Lock()
	offer := channel.newConnectSynOfferWithLock(connectSynDestinationKey(parsed))
	channel.stateLock.Unlock()
	offer.orderedReturnEligible = true
	channel.resolveConnectSynAdmission(offer, true)
	offer.materialized.Store(true)

	update := &multiClientChannelUpdate{
		parentCtx: ctx, sequenceAdmissionEpoch: 7, synOpeningSerial: 1,
		dialFailedSynSeen: true, dialFailedSyn: queuedJoinIsn,
	}
	original := &parsedPacketGroup{
		ipPath: parsed, completionClient: channel, connectSynOffer: offer,
		synRetry: &tcpSynRetryRequest{update: update, openingSerial: 1},
		packets:  []parsedPacket{{packet: packet, ipPath: parsed, payload: payload}},
	}
	original.completionFlags.Store(groupCompletionCandidate | groupCompletionDequeued | queuedJoinOrder<<16)
	update.race = &multiClientChannelUpdateRace{clientStates: map[*multiClientChannel]*multiClientChannelRaceClientState{
		channel: {collapseControl: tcpCandidateControlState{
			sourceId: sequence.sequenceId, synOrder: queuedJoinOrder, synNumber: queuedJoinIsn, synSeen: true,
		}},
	}}
	update.stateLock.Lock()
	noted := original.noteConnectedRaceOpeningWithLock(sequence, queuedJoinOriginal)
	opening := update.race.clientStates[channel].connectedOpening
	update.stateLock.Unlock()
	if !noted || opening == nil || opening.offer != offer {
		t.Fatal("the losing native opening was not recorded at its original ordinal")
	}
	item := &sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: queuedJoinOriginal}}
	item.acks.add(sendAckRecord{target: original})
	sequence.resendQueue.Add(item)
	return &queuedOpeningJoinFixture{
		t: t, update: update, channel: channel, sequence: sequence, provider: provider, offer: offer, opening: opening,
	}
}

// The provider's ownership frame for the opening at ordinal.
func (self *queuedOpeningJoinFixture) own(ordinal uint64, generation Id) {
	self.t.Helper()
	payload, err := proto.Marshal(&protocol.QueuedOpeningOwned{
		SequenceId: self.sequence.sequenceId.Bytes(), OpeningOrdinal: ordinal, GenerationId: generation.Bytes(),
	})
	if err != nil {
		self.t.Fatal(err)
	}
	self.channel.observeQueuedOpeningOwned(SourceId(self.provider), &protocol.Frame{
		MessageType: protocol.MessageType_TransferQueuedOpeningOwned, MessageBytes: payload,
	}, Peer{})
}

// Another exit wins: as commitRaceClientWithLock, the abandoned opening is
// handed to its solicited reset and the race is removed; as
// solicitConnectedRaceReset, the reset takes its own ordinal.
func (self *queuedOpeningJoinFixture) loseRace() {
	self.update.stateLock.Lock()
	self.opening.epoch = self.update.sequenceAdmissionEpoch
	self.update.race = nil
	self.opening.resetOrdinal = queuedJoinReset
	self.update.stateLock.Unlock()
	self.reset = &sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: queuedJoinReset}}
	self.reset.acks.add(sendAckRecord{target: &parsedPacketGroup{completionClient: self.channel, nativeRaceReset: self.opening}})
	self.sequence.resendQueue.Add(self.reset)
}

// The reset's cumulative ACK carrying the provider's pre-dial cancellation,
// through the production ACK hook.
func (self *queuedOpeningJoinFixture) cancelled(generation Id) {
	head := queuedJoinReset + 1
	ack := sequenceAck{sequenceNumber: head, messageId: NewId()}
	ack.setQueuedOpeningCancellation(&queuedOpeningCancellation{
		openingOrdinal: queuedJoinOriginal, resetOrdinal: queuedJoinReset, generation: generation,
	})
	self.sequence.applyQueuedOpeningCancellation(self.reset, ack, head)
}

// The same cumulative ACK then retires both items; the original's terminal
// retains its unanswered offer, as the transfer completion does.
func (self *queuedOpeningJoinFixture) acknowledged() {
	self.sequence.resendQueue.RemoveBySequenceNumber(queuedJoinOriginal)
	self.sequence.resendQueue.RemoveBySequenceNumber(queuedJoinReset)
	self.channel.finishConnectSynOffer(self.offer, true)
}

func (self *queuedOpeningJoinFixture) unansweredSince() time.Time {
	self.t.Helper()
	stats, err := self.channel.WindowStats()
	if err != nil {
		self.t.Fatal(err)
	}
	return unansweredConnectSince(stats)
}

func TestQueuedOpeningCancellationJoinsOwnershipInEitherOrder(t *testing.T) {
	for _, test := range []struct {
		name     string
		arrange  func(f *queuedOpeningJoinFixture, generation Id)
		answered bool
	}{
		{
			// The order the existing protocol expects.
			name: "ownership-before-winner",
			arrange: func(f *queuedOpeningJoinFixture, generation Id) {
				f.own(queuedJoinOriginal, generation)
				f.loseRace()
				f.cancelled(generation)
			},
			answered: true,
		},
		{
			// The late loser: its SYN reached the provider after this client
			// already chose the winner, so ownership arrives with the race closed.
			name: "ownership-after-winner",
			arrange: func(f *queuedOpeningJoinFixture, generation Id) {
				f.loseRace()
				f.own(queuedJoinOriginal, generation)
				f.cancelled(generation)
			},
			answered: true,
		},
		{
			// The cumulative ACK overtakes the ownership frame: the original is
			// already acknowledged and its offer retained when ownership arrives.
			name: "cancellation-before-ownership",
			arrange: func(f *queuedOpeningJoinFixture, generation Id) {
				f.loseRace()
				f.cancelled(generation)
				f.acknowledged()
				f.own(queuedJoinOriginal, generation)
			},
			answered: true,
		},
		{
			name: "control-generation-mismatch",
			arrange: func(f *queuedOpeningJoinFixture, generation Id) {
				f.loseRace()
				f.own(queuedJoinOriginal, NewId())
				f.cancelled(generation)
				f.acknowledged()
			},
		},
		{
			name: "control-cancellation-without-ownership",
			arrange: func(f *queuedOpeningJoinFixture, generation Id) {
				f.loseRace()
				f.cancelled(generation)
				f.acknowledged()
			},
		},
		{
			name: "control-ownership-of-another-opening",
			arrange: func(f *queuedOpeningJoinFixture, generation Id) {
				f.loseRace()
				f.cancelled(generation)
				f.acknowledged()
				f.own(queuedJoinOriginal+1, generation)
			},
		},
		{
			// Two generations for one opening are inconsistent whenever the
			// second arrives: neither may answer it.
			name: "control-conflicting-ownership",
			arrange: func(f *queuedOpeningJoinFixture, generation Id) {
				f.own(queuedJoinOriginal, generation)
				f.loseRace()
				f.own(queuedJoinOriginal, NewId())
				f.cancelled(generation)
				f.acknowledged()
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newQueuedOpeningJoinFixture(t)
			started := f.unansweredSince()
			if started.IsZero() || !started.Equal(f.offer.started) {
				t.Fatalf("premise: the admitted opening does not own the connect clock: %v", started)
			}
			test.arrange(f, NewId())
			clock := f.unansweredSince()
			if test.answered {
				if !f.offer.orderedAnswer.Load() || !clock.IsZero() {
					t.Fatalf("QUEUED_OPENING_JOIN_LOST: the provider's matching ownership and pre-dial cancellation did not retire the offer: answered=%t clock=%v",
						f.offer.orderedAnswer.Load(), clock)
				}
				return
			}
			if f.offer.orderedAnswer.Load() || !clock.Equal(started) {
				t.Fatalf("an unmatched result released the offer's deadline: answered=%t clock=%v want %v",
					f.offer.orderedAnswer.Load(), clock, started)
			}
		})
	}
}

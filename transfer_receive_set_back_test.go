package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// Hands the buffer sequenceId's Pack number, under the same message id each time as a resend is, and answers what the
// lane delivered for it.
func (self *replacementFixture) offered(sequenceId Id, number uint64, payload string) []string {
	self.t.Helper()
	return self.resent(offeredMessageId(sequenceId, number), sequenceId, number, false, payload)
}

// The message id that a Pack keeps however often it is sent.
func offeredMessageId(sequenceId Id, number uint64) Id {
	messageId := sequenceId
	messageId[0] ^= 0xff
	messageId[15] ^= byte(number)
	return messageId
}

// Fails unless the buffer delivers want for sequenceId's Pack number, nothing where want is empty.
func (self *replacementFixture) requireOffered(what string, sequenceId Id, number uint64, payload string, want ...string) {
	self.t.Helper()
	if got := self.offered(sequenceId, number, payload); !slices.Equal(got, want) {
		self.t.Fatalf("%s delivered %q, want %q", what, got, want)
	}
}

// A sequence that reads older than its lane's head takes the lane once the same Pack of it came twice,
// SetBackSequenceTimeout apart, with no word of the head between: the head is a dead process's. From then on the lane
// is ordered by the restarted client's ids, and the dead process's sequence never comes back.
func TestReceiveBufferGivesTheLaneToARestartedClientsOlderId(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		timeout := DefaultClientSettings().ReceiveBufferSettings.SetBackSequenceTimeout
		restarted, next, dead := NewId(), NewId(), NewId()
		f.requireOffered("the first process", dead, 0, "dead-0", "dead-0")

		f.requireOffered("the restarted client's first copy", restarted, 0, "restarted-0")
		time.Sleep(timeout - time.Millisecond)
		f.requireOffered("a copy too soon after it", restarted, 0, "restarted-0")
		time.Sleep(time.Millisecond)
		f.requireOffered("another Pack of it", restarted, 1, "restarted-1")
		f.requireOffered("the same Pack again", restarted, 0, "restarted-0", "restarted-0")
		if sequence := f.sequence(restarted); sequence == nil || !sequence.carrier.replacedLive || sequence.carrier.setBackTime.IsZero() {
			t.Fatalf("the sequence that took the lane does not say so: %+v", sequence)
		}
		f.requireOffered("its next Pack", restarted, 1, "restarted-1", "restarted-1")

		for range 3 {
			f.requireOffered("the dead process's sequence", dead, 1, "dead-1")
			time.Sleep(timeout)
		}
		f.requireOffered("the restarted client's next sequence", next, 0, "next-0", "next-0")
	})
}

// While the head still speaks, an older sequence is a straggler or a second live sender, and never takes the lane.
func TestReceiveBufferKeepsTheLaneWhileItsHeadSpeaks(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		timeout := DefaultClientSettings().ReceiveBufferSettings.SetBackSequenceTimeout
		older, head := NewId(), NewId()
		f.requireOffered("the head", head, 0, "head", "head")
		for number := range uint64(4) {
			f.requireOffered("the older sequence", older, 0, "older")
			time.Sleep(timeout)
			f.requireOffered("the head", head, number+1, "head", "head")
		}
		f.requireOffered("the older sequence's last copy", older, 0, "older")
	})
}

// A sequence another replaced on its lane never takes it back, however often its Packs come: a replay stays refused.
func TestReceiveBufferRefusesAReplacedSequenceForGood(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		timeout := DefaultClientSettings().ReceiveBufferSettings.SetBackSequenceTimeout
		first, second := NewId(), NewId()
		f.requireOffered("the first sequence", first, 0, "first", "first")
		f.requireOffered("the second", second, 0, "second", "second")
		for range 4 {
			time.Sleep(timeout)
			f.requireOffered("a replay of the first", first, 0, "first")
		}
	})
}

// Hands the buffer sequenceId's Pack number as the head that it was when it was first sent, and fails unless it delivers want.
func (self *replacementFixture) requireHead(what string, sequenceId Id, number uint64, payload string, want ...string) {
	self.t.Helper()
	if got := self.sent(offeredMessageId(sequenceId, number), sequenceId, number, true, false, payload); !slices.Equal(got, want) {
		self.t.Fatalf("%s delivered %q, want %q", what, got, want)
	}
}

// A sequence of a peer that need not seal begins at a late copy of an old head and goes on at its sender's present one, as at
// a receiver that restarted: the receiver before it delivered what lies between. The worker that takes the sequence up again
// delivers none of that, also of what the workers after the restart never saw, and goes on with what is new.
func TestLaterWorkerDeliversNothingOfAGapInPlaintext(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		sequenceId := NewId()
		f.requireHead("a late copy of the old head", sequenceId, 0, "pack-0", "pack-0")
		f.requireHead("the present head", sequenceId, 5, "pack-5", "pack-5")
		time.Sleep(f.client.receiveBuffer.receiveBufferSettings.IdleTimeout + time.Second)
		synctest.Wait()
		if f.sequence(sequenceId) != nil {
			t.Fatal("the silent sequence did not end")
		}
		f.requireHead("a late copy of a head between the two", sequenceId, 3, "pack-3")
		f.requireHead("the next Pack", sequenceId, 6, "pack-6", "pack-6")
	})
}

// As above for the rules of which sequence has its lane. A copy of what lies between is no word of the head's process, so a
// client that restarted with its clock put back has the lane, and it takes no lane that another sequence has.
func TestLaneTakesNothingOfAGapInPlaintextForNew(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		restarted, head := NewId(), NewId()
		f.requireHead("a late copy of the old head", head, 0, "head-0", "head-0")
		f.requireHead("the present head", head, 5, "head-5", "head-5")
		f.requireHead("the restarted client's first copy", restarted, 0, "restarted-0")
		time.Sleep(f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout)
		f.requireHead("a late copy of a head between the two", head, 3, "head-3")
		f.requireHead("the restarted client's Pack again", restarted, 0, "restarted-0", "restarted-0")
	})
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		other, ended := NewId(), NewId()
		f.requireHead("a late copy of the old head", ended, 0, "ended-0", "ended-0")
		f.requireHead("the present head", ended, 5, "ended-5", "ended-5")
		time.Sleep(f.client.receiveBuffer.receiveBufferSettings.IdleTimeout + time.Second)
		synctest.Wait()
		f.requireHead("another sequence on the empty lane", other, 0, "other-0", "other-0")
		f.requireHead("a late copy of a head between the two", ended, 3, "ended-3")
		f.requireHead("the next Pack of the lane's sequence", other, 1, "other-1", "other-1")
	})
}

// What the lanes keep of their past stays within its bounds, the oldest lane and the lowest id forgotten first. What a
// lane can no longer tell from something it heard counts as heard, so it never takes the lane from a head it does not follow.
func TestLaneSequencesForgetWithinTheirBounds(t *testing.T) {
	settings := DefaultReceiveBufferSettings()
	settings.SupersededSequenceLaneCount = 2
	settings.SupersededSequenceCount = 3
	buffer := &ReceiveBuffer{receiveBufferSettings: settings}
	lane := func(logicalLane uint32) receiveSequenceHeadKey {
		return receiveSequenceHeadKey{LogicalLane: logicalLane}
	}
	require := func(what string, logicalLane uint32, sequenceId Id, want bool) {
		t.Helper()
		if heard := buffer.laneSequences[lane(logicalLane)].mayHaveOpened(sequenceId); heard != want {
			t.Errorf("%s: lane %d may have heard it: %t, want %t", what, logicalLane, heard, want)
		}
	}
	before := NewId()
	firstIds := []Id{NewId(), NewId(), NewId()}
	for i, sequenceId := range firstIds {
		buffer.openLaneSequenceWithLock(lane(uint32(i)), sequenceId, nil, false, false)
	}
	require("anything on a lane forgotten", 0, before, true)
	require("an id never opened on a lane kept", 1, before, false)

	unheard, latest := NewId(), NewId()
	buffer.openLaneSequenceWithLock(lane(0), latest, nil, false, false)
	require("the sequence of before the lane was forgotten", 0, firstIds[0], true)
	require("an id below what was forgotten", 0, before, true)
	require("an id above it, never opened", 0, unheard, false)

	laterIds := []Id{}
	for range 5 {
		laterIds = append(laterIds, NewId())
		buffer.openLaneSequenceWithLock(lane(0), laterIds[len(laterIds)-1], nil, false, false)
	}
	for _, sequenceId := range append(laterIds, firstIds[0], unheard, latest) {
		require("an id opened, or below one the lane forgot", 0, sequenceId, true)
	}
	if past := len(buffer.laneSequences[lane(0)].past); past != 3 || len(buffer.laneSequences) != 2 || len(buffer.laneSequenceOrder) != 2 {
		t.Errorf("%d past sequences, %d lanes in %d places", past, len(buffer.laneSequences), len(buffer.laneSequenceOrder))
	}

	// a lane that takes up a sequence again is at it, and has the one that came between in its past
	buffer.openLaneSequenceWithLock(lane(0), laterIds[3], nil, false, false)
	if kept := buffer.laneSequences[lane(0)]; kept.last.sequenceId != laterIds[3] || !slices.IsSortedFunc(kept.past, func(a *laneSequence, b *laneSequence) int {
		return a.sequenceId.Cmp(b.sequenceId)
	}) || len(kept.past) != 3 || kept.past[2].sequenceId != laterIds[4] {
		t.Errorf("a sequence taken up again left the lane at %+v", kept)
	}
}

// The restarted client's sequences order the lane from the one that took it on, however many follow: the dead process's,
// whose ids read newer, stays refused, also once the lane is empty, and also where the lane's immediate receipts are
// still of it.
func TestReceiveBufferOrdersALaneByTheRestartedClientsSequences(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		buffer := f.client.receiveBuffer
		settings := DefaultClientSettings().ReceiveBufferSettings
		restarted := []Id{}
		for range 2*settings.SupersededSequenceCount + 1 {
			restarted = append(restarted, NewId())
		}
		dead := NewId()
		f.requireOffered("the first process", dead, 0, "dead-0", "dead-0")
		headKey := receiveSequenceHeadKey{Source: f.source, EncryptionRole: sequenceTlsRoleServer}
		func() {
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			buffer.immediateHistories = map[receiveSequenceHeadKey]*receiveImmediateHistory{headKey: {sequenceId: dead, maxRanges: 1}}
		}()

		f.requireOffered("the restarted client's first copy", restarted[0], 0, "restarted")
		time.Sleep(settings.SetBackSequenceTimeout)
		f.requireOffered("the same Pack again", restarted[0], 0, "restarted", "restarted")
		for _, sequenceId := range restarted[1:] {
			time.Sleep(settings.IdleTimeout + time.Second)
			f.requireReplayRefused("the dead process's sequence on an empty lane", dead, "dead-0")
			f.requireOffered("the restarted client's next sequence", sequenceId, 0, "restarted", "restarted")
			f.requireReplayRefused("the dead process's sequence", dead, "dead-0")
		}
		last := restarted[len(restarted)-1]
		if history := f.sequence(last).ensureImmediateHistory(); history == nil || history.sequenceId != last {
			t.Errorf("the lane's immediate receipts are not the restarted client's: %+v", history)
		}
	})
}

// A responder whose attempt is in flight takes a ClientHello that reads older only from a receive sequence that followed
// that attempt's: one that took its lane from the dead process, or the next on the same lane.
func TestResponderTakesARestartedClientsOlderAttempt(t *testing.T) {
	now := time.Now()
	lane := receiveSequenceHeadKey{EncryptionRole: sequenceTlsRoleClient}
	otherLane := receiveSequenceHeadKey{EncryptionRole: sequenceTlsRoleClient, LogicalLane: 1}
	heard := handshakeCarrier{lane: lane, openOrder: 4}
	for _, c := range []struct {
		name    string
		current handshakeCarrier
		carrier handshakeCarrier
		want    bool
	}{
		{name: "an early copy", current: heard, carrier: handshakeCarrier{}, want: false},
		{name: "the same sequence", current: heard, carrier: heard, want: false},
		{name: "the sequence before", current: heard, carrier: handshakeCarrier{lane: lane, openOrder: 3}, want: false},
		{name: "the sequence after", current: heard, carrier: handshakeCarrier{lane: lane, openOrder: 5}, want: true},
		{name: "another lane's", current: heard, carrier: handshakeCarrier{lane: otherLane, openOrder: 5}, want: false},
		{name: "one after an attempt only heard early", current: handshakeCarrier{}, carrier: handshakeCarrier{lane: lane, openOrder: 5}, want: false},
		{name: "one that took its lane", current: handshakeCarrier{}, carrier: handshakeCarrier{lane: lane, openOrder: 5, setBackTime: now.Add(time.Second)}, want: true},
		{name: "one that took its lane before the attempt", current: handshakeCarrier{}, carrier: handshakeCarrier{lane: lane, openOrder: 5, setBackTime: now.Add(-time.Second)}, want: false},
	} {
		epoch := &tlsHandshakeEpoch{helloCarrier: c.current, startTime: now}
		if follows := c.carrier.followsEpochWithLock(epoch); follows != c.want {
			t.Errorf("%s: follows %t, want %t", c.name, follows, c.want)
		}
	}
}

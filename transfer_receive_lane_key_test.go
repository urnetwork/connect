package connect

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A lane is ordered by the ids of its sequences, and before them by the keys their Packs came under
// (ReceiveBuffer.keyFollowsHeadWithLock).

// Hands the buffer sequenceId's Pack number under key, and fails unless it delivers want.
func (self *replacementFixture) requireOfferedUnder(key *sealedLanes, what string, sequenceId Id, number uint64, payload string, want ...string) {
	self.t.Helper()
	self.sealedUnder = key
	defer func() { self.sealedUnder = nil }()
	self.requireOffered(what, sequenceId, number, payload, want...)
}

// The sequence of the latest key has its lane back from one that reads newer and came in plaintext or under a key of before, as
// a Pack of another lane's sequence, one that was long on its way or a datagram is. It takes the lane once its next Pack came
// twice, SetBackSequenceTimeout apart, and nothing is delivered twice.
func TestReceiveBufferGivesTheLaneBackToTheLatestKeysSequence(t *testing.T) {
	assertMessagePoolOwnership(t)
	earlier, latest := &sealedLanes{keyOrder: 1}, &sealedLanes{keyOrder: 2}
	for _, other := range []struct {
		name   string
		key    *sealedLanes
		number uint64
		head   bool
		nack   bool
	}{
		{"a Pack of another lane", nil, 4, false, false},
		{"a head of another lane", nil, 4, true, false},
		{"a late opening", nil, 0, true, false},
		{"a late sealed opening", earlier, 0, true, false},
		{"a late sealed Pack", earlier, 4, false, false},
		{"a late datagram", earlier, 0, false, true},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t)
			timeout := f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout
			live, late := NewId(), NewId()
			f.requireOfferedUnder(latest, "the live sequence", live, 0, "live-0", "live-0")
			opened := f.sequence(live).carrier.openOrder
			f.sealedUnder = other.key
			f.sent(NewId(), late, other.number, other.head, other.nack, "late")
			f.sealedUnder = nil
			if f.sequence(late) == nil {
				t.Fatalf("%s did not take the lane", other.name)
			}

			f.requireOfferedUnder(latest, "the live sequence's next Pack after "+other.name, live, 1, "live-1")
			f.requireOfferedUnder(latest, "a Pack that the lane has had", live, 0, "live-0")
			time.Sleep(timeout)
			f.requireOfferedUnder(latest, "a Pack that the lane has had", live, 0, "live-0")
			f.sealedUnder = latest
			got := f.sent(offeredMessageId(live, 1), live, 1, true, false, "live-1")
			f.sealedUnder = nil
			if len(got) != 1 || got[0] != "live-1" {
				t.Fatalf("after %s the live sequence's Pack delivered %q", other.name, got)
			}
			if carrier := f.sequence(live).carrier; carrier.openOrder != opened || carrier.replacedLive || !carrier.setBackTime.IsZero() {
				t.Fatalf("the live sequence reads as one that followed %s: %+v", other.name, carrier)
			}
			f.requireOfferedUnder(latest, "its Pack after that", live, 2, "live-2", "live-2")
			f.requireOfferedUnder(latest, "a copy of its first", live, 0, "live-0")
		})
	}
}

// What a key of before sealed takes no lane from the latest key's sequence once that took it back, however often it comes.
func TestReceiveBufferKeepsTheLatestKeysSequenceThroughOlderKeys(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		timeout := f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout
		earlier, latest := &sealedLanes{keyOrder: 1}, &sealedLanes{keyOrder: 2}
		live, before := NewId(), NewId()
		f.requireOfferedUnder(latest, "the live process", live, 0, "live-0", "live-0")
		f.requireOfferedUnder(earlier, "the process before", before, 0, "before-0", "before-0")
		f.requireOfferedUnder(latest, "the live process's next Pack", live, 1, "live-1")
		time.Sleep(timeout)
		f.sealedUnder = latest
		if got := f.sent(offeredMessageId(live, 1), live, 1, true, false, "live-1"); len(got) != 1 {
			t.Fatalf("the live process's Pack delivered %q as it came again", got)
		}
		for number := range uint64(4) {
			f.requireOfferedUnder(earlier, "the process before", before, 1, "before-1")
			f.requireOfferedUnder(latest, "the live process's next", live, number+2, "live", "live")
			time.Sleep(timeout)
		}
	})
}

// A sequence takes nothing back from one that came under the same key or a later one, nor from one in plaintext where it
// came in plaintext itself: the ids order them.
func TestReceiveBufferOrdersALaneByIdsWhereNoKeyIsLater(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, keys := range [][2]*sealedLanes{
		{nil, nil},
		{nil, {keyOrder: 1}},
		{{keyOrder: 1}, {keyOrder: 1}},
		{{keyOrder: 1}, {keyOrder: 2}},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t)
			first, second := NewId(), NewId()
			f.requireOfferedUnder(keys[0], "the first sequence", first, 0, "first-0", "first-0")
			f.requireOfferedUnder(keys[1], "the second", second, 0, "second-0", "second-0")
			for range 4 {
				f.requireOfferedUnder(keys[0], "the first sequence's next Pack", first, 1, "first-1")
				time.Sleep(f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout)
			}
			f.requireOfferedUnder(keys[1], "the second's next Pack", second, 1, "second-1", "second-1")
		})
	}
}

// A client restarted, and its handshake is still in plaintext as Packs of the process before come twice. Those take the lane,
// and the client's next Pack takes it again at once.
func TestReceiveBufferHearsARestartedClientsHandshakeThroughLatePacks(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		timeout := f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout
		before, latest := &sealedLanes{keyOrder: 1}, &sealedLanes{keyOrder: 2}
		dead, restarted := NewId(), NewId()
		f.requireOfferedUnder(before, "the process before", dead, 0, "dead-0", "dead-0")
		f.requireOffered("the restarted client", restarted, 0, "hello", "hello")
		f.requireOfferedUnder(before, "a late Pack", dead, 1, "dead-1")
		time.Sleep(timeout)
		f.sealedUnder = before
		f.sent(offeredMessageId(dead, 1), dead, 1, true, false, "dead-1")
		f.sealedUnder = nil
		if got := f.sent(offeredMessageId(restarted, 1), restarted, 1, true, false, "finished"); len(got) != 1 || got[0] != "finished" {
			t.Fatalf("the restarted client's next Pack delivered %q", got)
		}
		f.requireOfferedUnder(latest, "its first sealed Pack", restarted, 2, "sealed", "sealed")
		for range 4 {
			time.Sleep(timeout)
			f.requireOfferedUnder(before, "another late Pack", dead, 2, "dead-2")
		}
	})
}

// A lane whose record was forgotten while it had a head keeps that head's in the next one: what the head delivered comes no
// second time after a sequence under a later key took the lane from it.
func TestReceiveBufferKeepsAForgottenLanesHead(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		timeout := f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout
		live, late := NewId(), NewId()
		latest := &sealedLanes{keyOrder: 2}
		f.requireOffered("the head", late, 0, "late-0", "late-0")
		f.forgetLane()
		f.requireOfferedUnder(latest, "a sequence under a key", live, 0, "live-0")
		time.Sleep(timeout)
		f.requireOfferedUnder(latest, "the same Pack again", live, 0, "live-0", "live-0")
		f.requireOffered("a copy of what the head delivered", late, 0, "late-0")
		f.requireOfferedUnder(latest, "its next Pack", live, 1, "live-1", "live-1")
	})
}

// As above, the lane's receipts being of the sequence before the head. A client that restarted with its clock put back takes the
// lane from all of them: what it sends for delivery ahead of its order is heard, and nothing of theirs comes again.
func TestReceiveBufferKeepsAForgottenLanesReceipts(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		timeout := f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout
		before, head, next := newIdAhead(2*time.Hour), newIdAhead(3*time.Hour), newIdAhead(4*time.Hour)
		f.requireOffered("the sequence of the receipts", before, 0, "before-0", "before-0")
		if got := f.offeredImmediately(before, 2, "before-2"); len(got) != 1 {
			t.Fatalf("its Pack ahead of its order delivered %q", got)
		}
		f.requireOffered("the head", head, 0, "head-0", "head-0")
		f.forgetLane()
		f.requireOffered("the one after it", next, 0, "next-0", "next-0")
		restarted := NewId()
		f.requireOffered("the restarted client", restarted, 0, "restarted-0")
		time.Sleep(timeout)
		f.requireOffered("the same Pack again", restarted, 0, "restarted-0", "restarted-0")
		if got := f.offeredImmediately(restarted, 2, "restarted-2"); len(got) != 1 {
			t.Fatalf("the restarted client's Pack ahead of its order delivered %q", got)
		}
		f.requireOffered("a copy of the first sequence's", before, 0, "before-0")
		f.requireOffered("a copy of the head's", head, 0, "head-0")
	})
}

// The messages of a peer go on after a Pack in plaintext under the id of its other sequence: the next one is heard within its
// first resends, with a peer of either version.
func TestLaneGoesOnAfterAPackOfThePeersOtherSequence(t *testing.T) {
	for _, sealReceipts := range [][2]bool{{true, true}, {true, false}, {false, true}, {false, false}} {
		for _, head := range []bool{false, true} {
			ownedTestWireSynctest(t, func(t *testing.T) {
				p := newSealedReceiptsPair(t, sealReceipts, nil)
				defer p.close()
				// the latest sequences of the second client, by the role it has on them
				sequenceIds := map[protocol.SequenceRole]Id{}
				p.setWirePolicy(func(side int, wire []byte) bool {
					frame, _ := p.open(wire)
					envelope := &protocol.TransferFrame{}
					if err := ProtoUnmarshal(wire, envelope); err != nil {
						t.Error(err)
					}
					if side == 1 && frame.Pack != nil && envelope.SessionRole != nil {
						sequenceIds[*envelope.SessionRole] = RequireIdFromBytes(frame.Pack.SequenceId)
					}
					return true
				})
				p.requireReaches(1, "first")
				p.requireReaches(0, "answer")
				synctest.Wait()
				p.wireLock.Lock()
				messages, answers := sequenceIds[protocol.SequenceRole_SequenceRoleClient], sequenceIds[protocol.SequenceRole_SequenceRoleServer]
				p.wireLock.Unlock()
				if messages == (Id{}) || !messages.LessThan(answers) {
					t.Fatalf("the second client's sequences are %v", sequenceIds)
				}
				p.writePack(0, answers, 40, head)
				synctest.Wait()
				p.requireReaches(1, "second")
				p.requireReaches(1, "third")
			})
		}
	}
}

// A sealed message for delivery ahead of its order is lost, and the receiver is past its number as the lane is given back to its
// sequence. It comes again before the one ahead of it, and is not acknowledged: its sender hears that it did not arrive, and of
// the others that they did.
func TestLostMessageIsNotAcknowledgedAfterTheLaneIsGivenBack(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
		defer p.close()
		log := newSealedReceiptsLog(p)
		// what the wire loses of the first client's messages, and whether it loses all that the second one writes
		losing, silent := []string{}, false
		lostSeen, answers := false, Id{}
		p.setWirePolicy(func(side int, wire []byte) bool {
			frame, _ := log.note(side, wire)
			if side == 1 {
				return !silent
			}
			envelope := &protocol.TransferFrame{}
			if err := ProtoUnmarshal(wire, envelope); err != nil {
				t.Error(err)
			}
			if frame.Pack != nil && envelope.SessionRole != nil && *envelope.SessionRole == protocol.SequenceRole_SequenceRoleServer {
				answers = RequireIdFromBytes(frame.Pack.SequenceId)
			}
			labels := tlsWireApplicationLabels(t, frame.GetPack().GetFrames())
			lostSeen = lostSeen || slices.Contains(labels, "lost")
			return !slices.ContainsFunc(labels, func(label string) bool { return slices.Contains(losing, label) })
		})
		setWire := func(silentNow bool, losingNow ...string) {
			p.wireLock.Lock()
			defer p.wireLock.Unlock()
			silent, losing = silentNow, losingNow
		}
		p.requireReaches(0, "first")
		p.requireReaches(1, "answer")
		p.requireReaches(0, "second")
		synctest.Wait()
		if answers == (Id{}) || !log.sequenceId.LessThan(answers) {
			t.Fatalf("the first client's sequences are %v and %v", log.sequenceId, answers)
		}

		setWire(true, "lost")
		before := p.sendFrom(0, "before")
		p.await("the message before the lost one", func() bool { return slices.Contains(p.deliveries(1), "before") })
		lost := p.sendFrom(0, "lost", DeliverImmediately())
		p.await("the message that is lost", func() bool { return lostSeen })
		p.writePack(1, log.sequenceId, log.number, true)
		synctest.Wait()
		after := p.sendFrom(0, "after")
		p.await("the message after it", func() bool { return slices.Contains(p.deliveries(1), "after") })
		p.writePack(1, answers, 40, true)
		synctest.Wait()

		setWire(false, "before")
		next := p.sendFrom(0, "next")
		time.Sleep(2 * time.Second)
		requireNoResult(t, "the message that was lost", lost)
		setWire(false)
		if err := p.waitResult("the end of the message that was lost", lost); !errors.Is(err, errSendNotDelivered) {
			t.Fatalf("the message that was lost ended with %v, delivered %q", err, p.deliveries(1))
		}
		for _, delivered := range []<-chan error{before, after, next} {
			if err := p.waitResult("the end of a message beside it", delivered); err != nil {
				t.Fatalf("a message that was delivered ended with %v", err)
			}
		}
		if got := p.deliveries(1); !slices.Equal(got, []string{"first", "second", "before", "after", "next"}) {
			t.Fatalf("delivered %q", got)
		}
	})
}

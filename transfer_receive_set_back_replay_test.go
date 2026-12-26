package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// What the rule that gives a lane to a sequence that reads older (transfer_receive_set_back.go) does with Packs and
// ClientHellos of the past, which may come again at any time.

// Hands the buffer one Pack of sequenceId under messageId, as a resend of it is, and answers what the lane delivered.
func (self *replacementFixture) resent(messageId Id, sequenceId Id, number uint64, nack bool, payload string) []string {
	self.t.Helper()
	return self.sent(messageId, sequenceId, number, number == 0 && !nack, nack, payload)
}

// As resent, for a Pack that says whether it is the head: its sender has everything before it acknowledged.
func (self *replacementFixture) sent(messageId Id, sequenceId Id, number uint64, head bool, nack bool, payload string) []string {
	self.t.Helper()
	self.handOff(&protocol.Pack{
		MessageId:      messageId.Bytes(),
		SequenceId:     sequenceId.Bytes(),
		SequenceNumber: number,
		Head:           head,
		Nack:           nack,
		Frames: []*protocol.Frame{{
			MessageType:  protocol.MessageType_IpIpPacketToProvider,
			MessageBytes: MessagePoolCopy([]byte(payload)),
		}},
	}, ByteCount(len(payload)), "\""+payload+"\"")
	synctest.Wait()
	return self.takeDelivered()
}

// Fails where any of three copies of sequenceId's first Pack, each longer than the set-back time after the one before,
// delivers anything.
func (self *replacementFixture) requireReplayRefused(what string, sequenceId Id, payload string) {
	self.t.Helper()
	messageId := NewId()
	for range 3 {
		if got := self.resent(messageId, sequenceId, 0, false, payload); len(got) != 0 {
			self.t.Fatalf("a replay of %s delivered %q", what, got)
		}
		time.Sleep(DefaultClientSettings().ReceiveBufferSettings.SetBackSequenceTimeout)
	}
}

// A sequence that was once its lane's head never takes the lane back from a silent one, whether another replaced it or it
// ended by itself, and however many came after it: what it delivered is delivered once, and the lane's own sequence goes on.
func TestReceiveBufferRefusesEveryPastSequenceOfALane(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		idleTimeout := DefaultClientSettings().ReceiveBufferSettings.IdleTimeout
		past := []Id{}
		for i := range 24 {
			sequenceId := NewId()
			past = append(past, sequenceId)
			f.requireOffered("a past sequence", sequenceId, 0, "past", "past")
			if i%2 == 0 {
				time.Sleep(idleTimeout + time.Second)
				synctest.Wait()
				if f.sequence(sequenceId) != nil {
					t.Fatal("a silent sequence did not end by its idle timeout")
				}
			}
		}
		head := NewId()
		f.requireOffered("the head", head, 0, "head-0", "head-0")
		for i, sequenceId := range slices.Backward(past) {
			f.requireReplayRefused("past sequence "+string(rune('a'+i)), sequenceId, "past")
		}
		f.requireOffered("the head's next Pack", head, 1, "head-1", "head-1")
	})
}

// A Pack sent without acknowledgement is never sent again, and all of them carry number 0: two of them, however far
// apart, are no sign of a live sequence whose Pack nobody took.
func TestReceiveBufferTakesNoTwoUnacknowledgedPacksForOne(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		older, head := NewId(), NewId()
		f.requireOffered("the head", head, 0, "head-0", "head-0")
		for range 3 {
			if got := f.resent(NewId(), older, 0, true, "datagram"); len(got) != 0 {
				t.Fatalf("unacknowledged Packs of an older sequence took the lane and delivered %q", got)
			}
			time.Sleep(DefaultClientSettings().ReceiveBufferSettings.SetBackSequenceTimeout)
		}
		f.requireOffered("the head's next Pack", head, 1, "head-1", "head-1")
	})
}

// A ClientHello is taken early, ahead of the order of its sequence. One of the dead process's, whose attempt reads newer than
// the restarted client's that replaced it, does not take the session's handshake back.
func TestEarlyClientHelloOfTheDeadProcessLeavesTheRestartedClientsAttempt(t *testing.T) {
	sess, cleanup := newEarlyHelloSession(t, earlyHelloClientSettings(newEarlyHelloClock(), 8, time.Hour))
	defer cleanup()

	lane := receiveSequenceHeadKey{EncryptionRole: sequenceTlsRoleServer}
	restartedId, betweenId, deadId := NewId(), NewId(), NewId()
	deadClientHello := testAttemptClientHello(1)
	sess.optimisticallyDeliverClientHelloForEpoch(deadClientHello, deadId, controlPlace{})
	sess.deliverHandshakeFromCarrier(testAttemptClientHello(2), restartedId,
		handshakeCarrier{replacedLive: true, setBackTime: time.Now(), lane: lane, openOrder: 2})
	if _, currentId, answered := testCurrentAttempt(sess); currentId != restartedId || !answered {
		t.Fatalf("the restarted client's ClientHello opened %s (answered=%t), want %s", currentId, answered, restartedId)
	}
	for _, attemptId := range []Id{deadId, betweenId} {
		sess.optimisticallyDeliverClientHelloForEpoch(deadClientHello, attemptId, controlPlace{})
		if _, currentId, _ := testCurrentAttempt(sess); currentId != restartedId {
			t.Fatalf("an early copy opened %s over the restarted client's attempt %s", currentId, restartedId)
		}
	}
	// what reads newer than the dead process's attempt is the client's own next one
	if nextId, taken := earlyHelloSend(sess, 3); !taken {
		t.Fatalf("the client's next attempt %s was refused", nextId)
	}
}

// Two live processes of one client, one of them on a clock behind the other's, open sequences on the same lane. Each
// sequence holds the lane once: the later process's at its first Pack, the other's when the lane is silent, and whichever
// lost it is refused from then on. So the lane changes hands no more often than the two open sequences.
func TestReceiveBufferGivesALaneToEachOfTwoLiveProcessesSequencesOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		behind, ahead := []Id{NewId(), NewId(), NewId()}, []Id{NewId(), NewId(), NewId()}
		for i := range ahead {
			f.requireOffered("the process ahead", ahead[i], 0, "ahead", "ahead")
			for _, lost := range behind[:i] {
				f.requireReplayRefused("a sequence of the process behind that lost the lane", lost, "behind")
			}
			f.requireOffered("the process behind", behind[i], 0, "behind")
			time.Sleep(DefaultClientSettings().ReceiveBufferSettings.SetBackSequenceTimeout)
			f.requireOffered("the process behind again", behind[i], 0, "behind", "behind")
			for _, lost := range ahead[:i+1] {
				f.requireReplayRefused("a sequence of the process ahead that lost the lane", lost, "ahead")
			}
		}
	})
}

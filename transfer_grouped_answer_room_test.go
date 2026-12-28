// What an answer names when it has no room for all that is held.
package connect

import (
	"math/rand"
	"slices"
	"testing"
)

// A receiver holds every second message. They came in a random order.
func newScatteredAckWindow(count int) (window *sequenceAckWindow, arrived []sequenceAck) {
	window = newSequenceAckWindow()
	window.groupAcks()
	window.Update(sequenceAck{messageId: NewId(), sequenceNumber: 0})
	random := rand.New(rand.NewSource(1))
	for _, place := range random.Perm(count) {
		ack := sequenceAck{messageId: NewId(), sequenceNumber: uint64(2 + 2*place), selective: true}
		window.Update(ack)
		arrived = append(arrived, ack)
	}
	return
}

// The next answer, as its sender reads it.
func nextAnswer(t *testing.T, window *sequenceAckWindow) *readHeldMessages {
	t.Helper()
	acks, _ := window.takeResponseKeepingBurstCredit(nil, ackResponseMaxCount, false)
	if len(acks) == 0 || !acks[0].grouped {
		t.Fatalf("premise: %d answers, and none names all", len(acks))
	}
	written := window.heldMessages(acks[0])
	if size := len(written.ranges); heldRangesMaxByteCount < size {
		t.Errorf("the ranges take %d bytes, more than %d", size, heldRangesMaxByteCount)
	}
	return readHeld(t, written)
}

// The messages that came last are named, whatever their numbers are.
func TestAnswerWithoutRoomForAllNamesTheNewest(t *testing.T) {
	window, arrived := newScatteredAckWindow(2000)
	answer := nextAnswer(t, window)
	if !answer.more || len(answer.ranges) < 200 {
		t.Fatalf("premise: %d ranges, and more %t", len(answer.ranges), answer.more)
	}
	for _, ack := range arrived[len(arrived)-200:] {
		if !answer.ranges.contains(ack.sequenceNumber) {
			t.Fatalf("message %d is one of the last 200 that came, and is not named", ack.sequenceNumber)
		}
	}
}

// The sender writes a message again that is held. The next answer names it,
// also if it came long ago.
func TestAnswerNamesAHeldMessageThatCameAgain(t *testing.T) {
	window, arrived := newScatteredAckWindow(2000)
	answer := nextAnswer(t, window)
	left := slices.IndexFunc(arrived, func(ack sequenceAck) bool { return !answer.ranges.contains(ack.sequenceNumber) })
	if left < 0 {
		t.Fatal("premise: the answer names all")
	}
	window.Update(arrived[left])
	if answer = nextAnswer(t, window); !answer.ranges.contains(arrived[left].sequenceNumber) {
		t.Errorf("message %d came again, and is not named", arrived[left].sequenceNumber)
	}
	// with room for all again, the answer says so
	window.Update(sequenceAck{messageId: NewId(), sequenceNumber: 3900})
	if answer = nextAnswer(t, window); answer.more || len(answer.ranges) != 50 {
		t.Errorf("%d ranges are named, not 50, and more %t", len(answer.ranges), answer.more)
	}
}

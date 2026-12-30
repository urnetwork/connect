package connect

import (
	"slices"
	"testing"
	"testing/synctest"
)

// Grouped acknowledgements (transfer_ack_grouped.go) beside sealed receipts
// (transfer_sealed_receipts.go) and Ack.nothing_delivered.

// Once the receipts go sealed a held message that came in plaintext has one of its own, in
// plaintext, for a sender that has lost the key since. The grouped one names it as well, or
// its sender would take it for gone. A copy that came sealed is answered by the group alone.
func TestGroupedAckBesideTheReceiptOfAPlaintextMessage(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	ids := make([]Id, 8)
	for number := range ids {
		ids[number] = NewId()
	}
	came := func(number uint64, selective bool, unwrapped bool) {
		window.Update(sequenceAck{sequenceNumber: number, messageId: ids[number], selective: selective, unwrapped: unwrapped})
	}
	want := func(step string, head uint64, arrival uint64, held []uint64, plaintext ...uint64) {
		t.Helper()
		var scratch [ackResponseMaxCount]sequenceAck
		acks, _ := window.takeResponse(scratch[:0], ackResponseMaxCount)
		var own []uint64
		grouped := 0
		for _, ack := range acks {
			if !ack.grouped {
				if !ack.unwrapped || !ack.selective {
					t.Errorf("%s: message %d has a receipt of its own: %+v", step, ack.sequenceNumber, ack)
				}
				own = append(own, ack.sequenceNumber)
				continue
			}
			grouped++
			names := readHeld(t, window.heldMessages(ack))
			if ack.sequenceNumber != head || ack.arrival != arrival || !slices.Equal(names.numbers(), held) {
				t.Errorf("%s: the group answers %d after %d and names %v, want %d after %d and %v",
					step, ack.arrival, ack.sequenceNumber, names.numbers(), arrival, head, held)
			}
		}
		if (grouped == 1) != (held != nil) || !slices.Equal(own, plaintext) {
			t.Errorf("%s: %d grouped ones and plaintext ones of %v, want those of %v", step, grouped, own, plaintext)
		}
	}

	// before that the group has all of them, whatever they came in
	came(0, false, true)
	came(3, true, true)
	want("all in plaintext", 0, 0, []uint64{3})

	window.sealReceipts()
	came(1, false, false)
	want("a sealed head", 1, 0, []uint64{3})
	came(5, true, true)
	want("a held message in plaintext", 0, 0, nil, 5)
	came(7, true, false)
	want("a sealed one after it", 1, 7, []uint64{3, 5, 7})
	came(7, true, true)
	want("its copy in plaintext", 0, 0, nil, 7)
	came(5, true, false)
	want("a sealed copy of the other", 1, 5, []uint64{3, 5, 7})
}

// A message held in plaintext before the receipts went sealed, whose answer still waits, has
// its own receipt too.
func TestGroupedAckThatWaitsWhileTheReceiptsGoSealed(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	window.Update(sequenceAck{sequenceNumber: 0, messageId: NewId(), unwrapped: true})
	window.Update(sequenceAck{sequenceNumber: 2, messageId: NewId(), selective: true, unwrapped: true})
	window.sealReceipts()
	ack, held, others, ok := takeGroupedResponse(t, window)
	if !ok || !ack.selective || !slices.Equal(held.numbers(), []uint64{2}) || !slices.Equal(others, []uint64{2}) {
		t.Errorf("the group is %+v with %v, and %v have a receipt of their own", ack, held.numbers(), others)
	}
	if head, ok := window.takePlaintextHead(); !ok || head.sequenceNumber != 0 || head.grouped {
		t.Errorf("the plaintext head is %+v, %t", head, ok)
	}
}

// That nothing was delivered goes out with the group, also with a new head and after a
// response that no connection took, and once.
func TestGroupedAckSaysThatNothingWasDelivered(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	holds := func(number uint64, nothingDelivered bool) {
		window.Update(sequenceAck{sequenceNumber: number, messageId: NewId(), selective: true, nothingDelivered: nothingDelivered})
	}
	want := func(step string, nothingDelivered bool) sequenceAck {
		t.Helper()
		ack, _, _, ok := takeGroupedResponse(t, window)
		if !ok || ack.nothingDelivered != nothingDelivered {
			t.Errorf("%s: the group is %+v, %t, want it to say %t", step, ack, ok, nothingDelivered)
		}
		return ack
	}
	holds(4, true)
	holds(6, false)
	want("a later message in the same response", true)
	holds(8, false)
	want("the next response", false)
	holds(10, true)
	window.Update(sequenceAck{sequenceNumber: 0, messageId: NewId()})
	withHead := want("a new head", true)
	window.Restore([]sequenceAck{withHead})
	want("the one that was not written", true)
	window.Update(sequenceAck{sequenceNumber: 1, messageId: NewId()})
	want("the next head", false)
}

// The sender reads it with a group, and each message that is news there carries it on.
func TestGroupedAckTellsTheSenderThatNothingWasDelivered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 8, 1)
		for _, nothingDelivered := range []bool{true, false} {
			told := f.ack(0, 3, 5)
			told.NothingDelivered = nothingDelivered
			ack, err := receiveAckMessageFromProtocol(told)
			if err != nil {
				t.Fatal(err)
			}
			window := newSequenceAckWindow()
			f.sequence().acceptHeld(window, ack, false, false)
			news := window.Snapshot(true).selectiveAcks
			for _, number := range []int{3, 5} {
				one, ok := news[Id(f.packs[number].pack.MessageId)]
				if !ok || one.nothingDelivered != nothingDelivered {
					t.Errorf("message %d is %+v, %t, want it to say %t", number, one, ok, nothingDelivered)
				}
			}
			if len(news) != 2 {
				t.Errorf("%d messages are news, want 2", len(news))
			}
		}
	})
}

// Of a grouped acknowledgement in plaintext, where receipts come sealed, only the messages
// that were written in plaintext count. Its own message then has an ordinary receipt, without
// the time of the message that the group answers.
func TestGroupedAckInPlaintextCountsForPlaintextMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 8, 1)
		sequence := f.sequence()
		func() {
			sequence.resendQueue.stateLock.Lock()
			defer sequence.resendQueue.stateLock.Unlock()
			for _, number := range []uint64{3, 5} {
				sequence.resendQueue.sequenceNumberItems[number].readable = true
			}
		}()
		for _, readable := range []bool{true, false} {
			window, numbers := newSequenceAckWindow(), []uint64{}
			news := sequenceRange{first: 2, last: 6}
			for one, ok := sequence.holdNext(window, news, readable); ok; one, ok = sequence.holdNext(window, news, readable) {
				news.first = one.sequenceNumber + 1
				numbers = append(numbers, one.sequenceNumber)
			}
			want := []uint64{2, 3, 4, 5, 6}
			if readable {
				want = []uint64{3, 5}
			}
			if !slices.Equal(numbers, want) {
				t.Errorf("only those in plaintext %t: %v count, want %v", readable, numbers, want)
			}
		}

		arrival := uint64(6)
		for _, number := range []uint64{3, 4} {
			told := f.ack(number, 6)
			told.Held.Arrival = &arrival
			ack, err := receiveAckMessageFromProtocol(told)
			if err != nil {
				t.Fatal(err)
			}
			ack.tag, ack.receiverAckDelaySet = sequenceTag{sendTime: 9, set: true}, true
			own, counts := sequence.plaintextReceipt(newSequenceAckWindow(), ack)
			if counts != (number == 3) {
				t.Errorf("the receipt of message %d counts: %t", number, counts)
			}
			if counts && (own.held != nil || own.tag.set || own.receiverAckDelaySet || !own.selective) {
				t.Errorf("the receipt of message %d is %+v", number, own)
			}
		}
	})
}

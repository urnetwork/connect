package connect

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A stream whose receiver went past a number by a Pack in plaintext, ended the stream for its silence, and opens it again with
// what the sender goes on with. The two callbacks agree on each message: the send callback hears no error and the receive
// callback had the message once, or it hears that the message was not delivered and the receive callback never has it.
type reopenedStream struct {
	*tlsWirePair
	log *sealedReceiptsLog
	// All under the pair's wireLock. What the wire loses: the Packs with these messages, everything to the receiver, and
	// what comes sealed from it.
	lost           []string
	deaf, silent   bool
	copies         map[string][][]byte
	sealedReceipts [][]byte

	// the messages sent whose ends are to come, in order, and the ones that the receive callback is to have had
	sent []string
	ends map[string]<-chan error
	want []string
}

func newReopenedStream(t *testing.T, sealReceipts [2]bool, configure func(int, *ClientSettings)) *reopenedStream {
	t.Helper()
	self := &reopenedStream{copies: map[string][][]byte{}, ends: map[string]<-chan error{}}
	self.tlsWirePair = newSealedReceiptsPair(t, sealReceipts, func(side int, s *ClientSettings) {
		// the sender still has its stream and what it sent once the receiver has ended the stream
		s.SendBufferSettings.IdleTimeout = time.Hour
		s.SendBufferSettings.AckTimeout = time.Hour
		if configure != nil {
			configure(side, s)
		}
	})
	self.log = newSealedReceiptsLog(self.tlsWirePair)
	self.setWirePolicy(func(side int, wire []byte) bool {
		frame, sealed := self.log.note(side, wire)
		if side == 1 {
			if sealed && frame.Ack != nil {
				self.sealedReceipts = append(self.sealedReceipts, bytes.Clone(wire))
			}
			return !self.silent || !sealed
		}
		isLost := self.deaf
		for _, label := range tlsWireApplicationLabels(t, frame.GetPack().GetFrames()) {
			self.copies[label] = append(self.copies[label], bytes.Clone(wire))
			isLost = isLost || slices.Contains(self.lost, label)
		}
		return !isLost
	})
	return self
}

// Has the wire lose what set says, from now on.
func (self *reopenedStream) wire(set func()) {
	self.wireLock.Lock()
	defer self.wireLock.Unlock()
	set()
}

func (self *reopenedStream) lose(labels ...string) {
	self.wire(func() { self.lost = labels })
}

func (self *reopenedStream) takeCopies(labels ...string) (copies [][]byte) {
	self.wire(func() {
		for _, label := range labels {
			copies = append(copies, self.copies[label]...)
		}
	})
	return copies
}

// Sends messages, each in a Pack of its own.
func (self *reopenedStream) sendEach(opts []any, labels ...string) {
	for _, label := range labels {
		self.sent = append(self.sent, label)
		self.ends[label] = self.sendFrom(0, label, opts...)
		synctest.Wait()
	}
}

// The last number that the sender wrote.
func (self *reopenedStream) lastNumber() (number uint64) {
	synctest.Wait()
	self.wire(func() { number = self.log.number })
	return number
}

// The receiver goes past everything up to number by an empty Pack in plaintext.
func (self *reopenedStream) pass(number uint64) {
	self.writePack(1, self.log.sequenceId, number, true)
	synctest.Wait()
}

// Waits for the ends of what was sent, and fails unless the receive callback had every message, but the ones of notDelivered,
// whose senders hear so.
func (self *reopenedStream) requireEnds(notDelivered ...string) {
	self.t.Helper()
	for _, label := range self.sent {
		err := self.requireTrueReceipt(label, self.ends[label])
		if slices.Contains(notDelivered, label) {
			if !errors.Is(err, errSendNotDelivered) {
				self.t.Fatalf("%q, which the receiver went past, ended with %v", label, err)
			}
			continue
		}
		if err != nil {
			self.t.Fatalf("%q ended with %v, and the receive callback had %q", label, err, self.deliveries(1))
		}
		self.want = append(self.want, label)
	}
	self.sent = nil
	self.requireDeliveries()
}

func (self *reopenedStream) requireDeliveries() {
	self.t.Helper()
	synctest.Wait()
	if got := self.deliveries(1); !slices.Equal(got, self.want) {
		self.t.Fatalf("the receive callback had %q, and by the send callbacks %q was delivered", got, self.want)
	}
}

// Nothing more is delivered, whatever comes again, to the worker that lives and to the next one. The stream then goes on.
func (self *reopenedStream) requireSettled(copies [][]byte) {
	self.t.Helper()
	self.carryAgain(copies)
	self.requireDeliveries()
	self.awaitSilence()
	self.carryAgain(copies)
	time.Sleep(10 * time.Second)
	self.requireDeliveries()
	self.sendEach(nil, "a message after", "and another")
	self.requireEnds()
}

// The receiver forgets what it keeps of its lanes, as one does that has more of them than it keeps.
func (self *reopenedStream) forgetLanes() {
	buffer := self.clients[1].receiveBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for headKey := range buffer.laneSequences {
		buffer.forgetLaneSequencesWithLock(headKey)
	}
	clear(buffer.immediateHistories)
}

// The orders of a message under a number that the receiver went past: also one that is delivered ahead of its order, and also
// where the receiver forgot the lane in between.
func reopenedStreamOrders(run func(opts []any, forget func(*reopenedStream))) {
	for _, opts := range [][]any{nil, {DeliverImmediately()}} {
		for _, forget := range []func(*reopenedStream){func(*reopenedStream) {}, (*reopenedStream).forgetLanes} {
			run(opts, forget)
		}
	}
}

// No receipt said yet that the receiver went past a number, and the message of that number opens the stream again. It is
// delivered once, whatever comes twice, and its send callback hears so. With peers of either version.
func TestMessageUnderAPassedNumberOfAReopenedStreamIsDelivered(t *testing.T) {
	for _, sealReceipts := range [][2]bool{{true, true}, {true, false}, {false, true}, {false, false}} {
		for _, ahead := range []uint64{1, 2, 1000} {
			reopenedStreamOrders(func(opts []any, forget func(*reopenedStream)) {
				ownedTestWireSynctest(t, func(t *testing.T) {
					s := newReopenedStream(t, sealReceipts, nil)
					defer s.close()
					s.sendEach(nil, "first")
					s.requireEnds()
					s.pass(s.lastNumber() + ahead)
					s.awaitSilence()
					forget(s)
					s.sendEach(opts, "second", "third", "fourth")
					s.requireEnds()
					s.requireSettled(s.takeCopies("first", "second", "third", "fourth"))
				})
			})
		}
	}
}

// Messages are on their way under numbers that the receiver went past before it ended the stream. The receipt of the first one
// that opens the stream again says nothing of the others, which are delivered after it.
func TestReceiptOfAReopenedStreamListsNothingThatIsStillToCome(t *testing.T) {
	reopenedStreamOrders(func(opts []any, forget func(*reopenedStream)) {
		ownedTestWireSynctest(t, func(t *testing.T) {
			s := newReopenedStream(t, [2]bool{true, true}, nil)
			defer s.close()
			s.sendEach(nil, "first")
			s.requireEnds()
			s.pass(s.lastNumber() + 1000)
			s.awaitSilence()
			forget(s)
			s.lose("third", "fourth")
			s.sendEach(opts, "second", "third", "fourth")
			s.await("the receipt of the second message", func() bool { return 0 < len(s.ends["second"]) })
			s.lose()
			s.requireEnds()
			s.requireSettled(s.takeCopies("second", "third", "fourth"))
		})
	})
}

// The receipt of the message before reaches the sender while the application is being handed the next one, under a number that
// the receiver went past before. The next one's send callback hears nothing before the application has it, and then that it was
// delivered.
func TestReceiptWhileAReopenedStreamDelivers(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		s := newReopenedStream(t, [2]bool{true, true}, nil)
		defer s.close()
		handed, release := make(chan struct{}, 1), make(chan struct{})
		s.clients[1].AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			if slices.Contains(tlsWireApplicationLabels(t, frames), "third") {
				handed <- struct{}{}
				<-release
			}
		})
		s.sendEach(nil, "first")
		s.requireEnds()
		s.pass(s.lastNumber() + 1000)
		s.awaitSilence()

		s.wire(func() { s.silent, s.sealedReceipts = true, nil })
		s.sendEach(nil, "second")
		time.Sleep(time.Second)
		s.sendEach(nil, "third")
		select {
		case <-handed:
		case <-time.After(time.Minute):
			t.Fatal("the application was not handed the third message")
		}
		receipts := [][]byte{}
		s.wire(func() { receipts, s.silent = s.sealedReceipts, false })
		if len(receipts) == 0 {
			t.Fatal("the second message has no receipt")
		}
		for _, wire := range receipts {
			s.carry(0, MessagePoolCopy(wire))
		}
		s.await("the receipt of the second message", func() bool { return 0 < len(s.ends["second"]) })
		requireNoResult(t, "the message in the application's hands", s.ends["third"])
		close(release)
		s.requireEnds()
		s.requireSettled(s.takeCopies("second", "third"))
	})
}

func listsNumber(list []uint64, number uint64) bool {
	for r := range slices.Chunk(list, 2) {
		if r[0] <= number && number-r[0] < r[1] {
			return true
		}
	}
	return false
}

// A receipt listed the number of a message that is still on its way, and the receiver ended the stream. The sender may have heard
// that the message was not delivered, or hears so late, or never: so the message is not delivered when it comes, and its send
// callback hears that.
func TestNumberThatAReceiptListedStaysRefusedInAReopenedStream(t *testing.T) {
	for _, receipt := range []string{"heard", "late", "lost"} {
		reopenedStreamOrders(func(opts []any, forget func(*reopenedStream)) {
			ownedTestWireSynctest(t, func(t *testing.T) {
				s := newReopenedStream(t, [2]bool{true, true}, nil)
				defer s.close()
				s.sendEach(nil, "first")
				s.requireEnds()
				s.lose("message")
				s.sendEach(opts, "message")
				number := s.lastNumber()
				s.pass(number)
				s.wire(func() { s.silent, s.sealedReceipts = receipt != "heard", nil })
				s.carryAgain(s.takeCopies("first"))
				time.Sleep(time.Second)
				late := [][]byte{}
				s.wire(func() {
					if list := s.log.lists[len(s.log.lists)-1]; !listsNumber(list, number) {
						t.Fatalf("the last receipt lists %v, and the receiver went past %d", list, number)
					}
					late = s.sealedReceipts
				})
				requireNoResult(t, "the message that is on its way", s.ends["message"])
				s.awaitSilence()
				forget(s)
				s.lose()
				s.carryAgain(s.takeCopies("message"))
				if s.receiveSequence() == nil {
					t.Fatal("the message did not open the stream again")
				}
				if receipt == "late" {
					for _, wire := range late {
						s.carry(0, MessagePoolCopy(wire))
					}
				}
				s.wire(func() { s.silent = false })
				s.requireEnds("message")
				s.requireSettled(s.takeCopies("first", "message"))
			})
		})
	}
}

// What the receiver has of the stream while it is open, else nil.
func (self *reopenedStream) receiveSequence() *ReceiveSequence {
	buffer := self.clients[1].receiveBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for _, sequence := range buffer.receiveSequences {
		if sequence.sequenceId == self.log.sequenceId {
			return sequence
		}
	}
	return nil
}

// The send callback of a message heard that it was not delivered, for the receiver was past its number when it came. A copy of
// it that was longer on its way opens the stream again, and is not delivered.
func TestLateCopyOfARefusedMessageIsNotDelivered(t *testing.T) {
	reopenedStreamOrders(func(opts []any, forget func(*reopenedStream)) {
		ownedTestWireSynctest(t, func(t *testing.T) {
			s := newReopenedStream(t, [2]bool{true, true}, nil)
			defer s.close()
			s.sendEach(nil, "first")
			s.requireEnds()
			s.lose("message")
			s.sendEach(opts, "message")
			s.pass(s.lastNumber())
			s.lose()
			s.requireEnds("message")
			s.awaitSilence()
			forget(s)
			s.requireSettled(s.takeCopies("message"))
		})
	})
}

// The next message was delivered after the receiver went past the number of one before it, and all receipts are lost. In the
// stream that is opened again that one stays refused, and each send callback hears what became of its message.
func TestMessageBeforeADeliveredOneStaysRefusedInAReopenedStream(t *testing.T) {
	reopenedStreamOrders(func(opts []any, forget func(*reopenedStream)) {
		ownedTestWireSynctest(t, func(t *testing.T) {
			s := newReopenedStream(t, [2]bool{true, true}, nil)
			defer s.close()
			s.sendEach(nil, "first")
			s.requireEnds()
			s.wire(func() { s.silent, s.lost = true, []string{"refused"} })
			s.sendEach(opts, "refused")
			s.pass(s.lastNumber())
			s.sendEach(nil, "after")
			s.await("the message after", func() bool { return slices.Contains(s.deliveries(1), "after") })
			s.wire(func() { s.deaf = true })
			s.awaitSilence()
			forget(s)
			s.wire(func() { s.silent, s.deaf, s.lost = false, false, nil })
			s.requireEnds("refused")
			s.requireSettled(s.takeCopies("refused", "after"))
		})
	})
}

// The receiver has as many runs of numbers to tell of as it may when it ends the stream. The message under a number of the last
// one opens the stream again and is delivered, and no receipt lists more runs than the bound.
func TestReopenedStreamDeliversBesideAFullList(t *testing.T) {
	const bound = 2
	ownedTestWireSynctest(t, func(t *testing.T) {
		s := newReopenedStream(t, [2]bool{true, true}, func(_ int, settings *ClientSettings) {
			settings.ReceiveBufferSettings.PlaintextNumberRangeCount = bound
		})
		defer s.close()
		s.wire(func() { s.silent = true })
		s.sendEach(nil, "first")
		s.await("the first message", func() bool { return slices.Contains(s.deliveries(1), "first") })
		s.wire(func() { s.deaf = true })
		// the receipts of the first message are written
		time.Sleep(time.Second)
		number := s.lastNumber()
		s.pass(number + 1)
		if sequence := s.receiveSequence(); sequence == nil || sequence.plaintextNumberFits(number+3) {
			t.Fatal("the receiver has room for one more run of numbers")
		}
		s.awaitSilence()
		s.sendEach(nil, "message")
		s.wire(func() { s.silent, s.deaf = false, false })
		s.requireEnds()
		for _, list := range s.log.lists {
			if bound < len(list)/2 {
				t.Fatalf("a receipt lists %v, for a bound of %d runs", list, bound)
			}
		}
		s.requireSettled(s.takeCopies("first", "message"))
	})
}

// Of a peer that need not seal, a Pack in plaintext says that its number was delivered. A sealed Pack that comes under the number
// once the sequence was opened again is not delivered, and its receipt says so.
func TestReopenedSequenceListsTheSealedPackThatItDoesNotDeliver(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t, func(s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeOpportunistic
			s.EncryptionSettings.StickyRequired = false
		})
		key := newReplacementSession(f).renew()
		key.receivedLanes.receiptsSealed = true
		sequenceId := NewId()
		f.requireOfferedUnder(key.receivedLanes, "a sealed Pack", sequenceId, 0, "zero", "zero")
		f.handOff(&protocol.Pack{MessageId: NewId().Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: 1, Head: true}, 0, "a Pack in plaintext")
		time.Sleep(f.client.receiveBuffer.receiveBufferSettings.IdleTimeout + time.Second)
		synctest.Wait()
		if f.sequence(sequenceId) != nil {
			t.Fatal("the silent sequence did not end")
		}
		f.takeAcks()
		messageId := NewId()
		f.sealedUnder = key.receivedLanes
		got := f.sent(messageId, sequenceId, 1, true, false, "one")
		f.sealedUnder = nil
		if len(got) != 0 {
			t.Fatalf("delivered %q under a number that a Pack in plaintext had", got)
		}
		acks := f.takeAcks()
		if !slices.ContainsFunc(acks, func(ack replacementFixtureAck) bool {
			return ack.messageId == messageId && !ack.selective && slices.Equal(ack.plaintextNumbers, []uint64{1, 1})
		}) {
			t.Fatalf("no receipt says that the sealed Pack was not delivered: %+v", acks)
		}
	})
}

// What the next worker of a sequence has on the list and refuses: what a receipt listed, also once the sender has answered, and
// neither what none listed nor a sealed Pack between two runs.
func TestNextWorkerRefusesWhatAReceiptListed(t *testing.T) {
	lane := &laneSequence{}
	lane.receiptsSealed.Store(true)
	worker := func(nextSequenceNumber uint64) *ReceiveSequence {
		sequence := &ReceiveSequence{
			receiveBufferSettings: &ReceiveBufferSettings{PlaintextNumberRangeCount: 8},
			laneSequence:          lane,
			ackWindow:             newSequenceAckWindow(),
			nextSequenceNumber:    nextSequenceNumber,
			deliveredBefore:       lane.deliveredFloor.Load(),
			sealedBefore:          lane.sealedFloor.Load(),
		}
		sequence.adoptSealedReceipts()
		return sequence
	}
	writeReceipt := func(sequence *ReceiveSequence) {
		sequence.noteListedNumbers(sequence.plaintextSequenceRanges(sequenceAck{}))
	}
	require := func(sequence *ReceiveSequence, list []uint64, refused ...uint64) {
		t.Helper()
		if got := sequence.plaintextSequenceRanges(sequenceAck{}); !slices.Equal(got, list) {
			t.Fatalf("the list is %v and not %v", got, list)
		}
		for number := range uint64(30) {
			item := &receiveItem{transferItem: transferItem{sequenceNumber: number}, ack: true}
			if got := sequence.listedBefore.has(number); got != slices.Contains(refused, number) || got && !sequence.deliveredEarlier(item) {
				t.Fatalf("refuses %d for a receipt before: %t", number, got)
			}
		}
	}

	first := worker(3)
	writeReceipt(first)
	lane.sealedFloor.Store(4)
	first.notePlaintextNumbers(4, 6)
	writeReceipt(first)
	// 6 came sealed, and the application has yet to take it
	first.notePlaintextNumbers(7, 9)
	writeReceipt(first)
	first.plaintextNumbersHeard(20, 20-6+1)
	writeReceipt(first)
	first.notePlaintextNumbers(9, 20)
	require(first, []uint64{7, 13})

	second := worker(0)
	require(second, []uint64{7, 2}, 4, 5, 7, 8)
	second.notePlaintextNumbers(9, 10)
	require(second, []uint64{7, 3}, 4, 5, 7, 8)
	writeReceipt(second)
	second.notePlaintextNumbers(10, 12)
	second.plaintextNumbersHeard(20, 20-10+1)

	third := worker(0)
	require(third, nil, 4, 5, 7, 8, 9)
	lane.sealedFloor.Store(9)
	third.notePlaintextNumbers(12, 13)
	writeReceipt(third)
	require(worker(0), []uint64{12, 1}, 9, 12)
}

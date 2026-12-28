// A receiver without room refuses the rest of a flight and says nothing about
// it. The sender learns of it from the first message it writes again on the same
// connection, and brings the rest back in rounds of 1, 2, 4 ... messages. A real
// sender and receiver over a link of a fixed round trip in simulated time; the
// test carries every frame.
package connect

import (
	"bytes"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const fifoRepairRoundTrip = 200 * time.Millisecond

type fifoRepairRoundFixture struct {
	*windowRoundFixture
	rx *TransferMemoryBudget
	// what another owner holds of the receiver's memory, so that it refuses
	filled ByteCount
	// the number of the flight's first message, and an acknowledgement under way
	first uint64
	late  *windowRoundFrame
}

// The warm rounds leave a round trip sample and an acknowledged contract.
func newFifoRepairRoundFixture(t *testing.T, configure ...func(receiver bool, settings *ClientSettings)) *fifoRepairRoundFixture {
	t.Helper()
	self := newUnusedFifoRepairRoundFixture(t, configure...)
	for range 3 {
		self.send(1, 1)
		if numbers := self.carry(nil); len(numbers) == 0 {
			t.Fatal("a warm message was not written")
		}
	}
	if self.deliveredCount != 3 || self.ackedCount != 3 {
		t.Fatalf("the warm rounds delivered %d and acknowledged %d of 3 messages", self.deliveredCount, self.ackedCount)
	}
	return self
}

// The same before its first message.
func newUnusedFifoRepairRoundFixture(t *testing.T, configure ...func(receiver bool, settings *ClientSettings)) *fifoRepairRoundFixture {
	t.Helper()
	root := NewTransferMemoryBudget(mib(8))
	self := &fifoRepairRoundFixture{rx: NewTransferMemoryBudgetWithParent(mib(4), root)}
	layout := consumerPaidPackByteLayout{label: "fifo-repair-round", leafBytes: mib(4), rootBytes: mib(8), countLimit: 256, byteLimit: mib(4)}
	self.windowRoundFixture, _, _, _ = newConsumerPaidPackByteFixture(t, layout, self.rx,
		NewTransferMemoryBudgetWithParent(mib(1), root), NewTransferMemoryBudgetWithParent(mib(4), root), nil,
		func(receiver bool, settings *ClientSettings) {
			send := settings.SendBufferSettings
			send.WindowSizing = WindowSizingFromDelivery
			send.ApplyWindowSizing()
			send.ResendQueueBudget = NewTransferMemoryBudget(mib(8))
			for _, change := range configure {
				change(receiver, settings)
			}
		})
	self.everyAnswer = true
	return self
}

// Each message is one Pack of packetCount full packets.
func (self *fifoRepairRoundFixture) send(count int, packetCount int) {
	self.t.Helper()
	for range count {
		frames := make([]*protocol.Frame, packetCount)
		for index := range frames {
			packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(1000+index), bytes.Repeat([]byte{0x58}, 1240))
			frames[index] = &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider, Raw: true, MessageBytes: MessagePoolCopy(packet)}
		}
		if !self.sender.SendMultiWithTimeout(frames, self.receiver.ClientId(), func(err error) {
			if err == nil {
				self.ackedCount++
			}
		}, time.Second) {
			for _, frame := range frames {
				MessagePoolReturn(frame.MessageBytes)
			}
			self.t.Fatal("the sender refused a message inside its window")
		}
	}
}

// Carries one round trip. All that the sender writes in its first half reaches
// the receiver at once, except the messages that lost names, and the answers
// reach the sender at the end. Returns the numbers of the messages written.
func (self *fifoRepairRoundFixture) carry(lost func(number uint64) bool) []uint64 {
	self.t.Helper()
	numbers := self.carryToReceiver(lost)
	time.Sleep(fifoRepairRoundTrip / 2)
	self.carryAnswers(nil)
	return numbers
}

func (self *fifoRepairRoundFixture) carryToReceiver(lost func(number uint64) bool) []uint64 {
	self.t.Helper()
	var written []*windowRoundFrame
	collect := func() {
		synctest.Wait()
		for len(self.senderOut) != 0 {
			written = append(written, self.take(self.senderOut))
			synctest.Wait()
		}
	}
	collect()
	// the sender paces what it writes
	for range 10 {
		time.Sleep(fifoRepairRoundTrip / 20)
		collect()
	}
	numbers := []uint64{}
	for _, frame := range written {
		if frame.pack == nil {
			self.t.Fatal("the sender wrote something other than a Pack")
		}
		if len(frame.pack.Frames) != 0 {
			numbers = append(numbers, frame.pack.SequenceNumber)
			if lost != nil && lost(frame.pack.SequenceNumber) {
				self.drop(frame)
				continue
			}
		}
		self.forward(frame, self.receiverIn)
	}
	return numbers
}

func (self *fifoRepairRoundFixture) carryAnswers(lost func(ack *protocol.Ack) bool) {
	self.t.Helper()
	synctest.Wait()
	for len(self.receiverOut) != 0 {
		answer := self.take(self.receiverOut)
		if lost != nil && answer.ack != nil && lost(answer.ack) {
			if self.late == nil {
				self.late = answer
			} else {
				self.drop(answer)
			}
			continue
		}
		self.forward(answer, self.senderIn)
	}
	synctest.Wait()
}

// Another owner takes all the memory of the receiver, or gives it back.
func (self *fifoRepairRoundFixture) fill() {
	self.t.Helper()
	root := self.rx.Parent()
	self.filled = root.Available()
	if !root.TryReserve(self.filled) {
		self.t.Fatal("the receiver's memory was not filled")
	}
}

func (self *fifoRepairRoundFixture) release() {
	self.rx.Parent().Release(self.filled)
	self.filled = 0
}

// The sender writes two messages, which are delivered, and count more, which
// lost names. The second acknowledgement is two round trips late, between the
// first and the second time that the timers of the rest are due. So the sender
// sees progress each time and trusts that the rest is on its way, as it does
// while a hold drains, and writes only the first of it again.
func (self *fifoRepairRoundFixture) flightBehindProgress(count int, lost func(index int) bool) {
	self.t.Helper()
	self.flight(2+count, func(index int) bool { return 2 <= index && lost(index-2) })
	acknowledged := 0
	self.carryAnswers(func(ack *protocol.Ack) bool {
		acknowledged += 1
		// a grouped one that follows names what the selective ones name
		return acknowledged == 2 || ack.Selective || 2 < acknowledged && ack.Held != nil
	})
	self.first += 2
	if self.late == nil || self.late.ack.Selective || self.ackedCount != 3+1 {
		self.t.Fatalf("premise: %d messages of the flight are acknowledged, not the first alone", self.ackedCount-3)
	}
	for range 2 {
		if written := self.carryToReceiver(nil); len(written) != 0 {
			self.t.Fatalf("premise: the sender wrote %v before the second acknowledgement", written)
		}
		time.Sleep(fifoRepairRoundTrip / 2)
	}
	self.forward(self.late, self.senderIn)
	if first := self.nextRound(); !slices.Equal(first, self.numbers(0, 1)) {
		self.t.Fatalf("premise: the timer wrote %v, not the first missing message %d", first, self.first)
	}
}

// The sender writes count messages. Those that lost names, counted from 0, do
// not reach the receiver.
func (self *fifoRepairRoundFixture) flight(count int, lost func(index int) bool) {
	self.t.Helper()
	self.send(count, 8)
	self.first = self.sequence().sendItems[0].sequenceNumber
	numbers := self.carryToReceiver(func(number uint64) bool { return lost != nil && lost(int(number-self.first)) })
	if !slices.Equal(numbers, self.numbers(0, count)) {
		self.t.Fatalf("premise: the sender wrote the messages %v", numbers)
	}
	if self.filled != 0 {
		self.release()
	}
	time.Sleep(fifoRepairRoundTrip / 2)
}

// Carries round trips until the sender has written something again.
func (self *fifoRepairRoundFixture) nextRound() []uint64 {
	self.t.Helper()
	for range 100 {
		if numbers := self.carry(nil); len(numbers) != 0 {
			return numbers
		}
	}
	self.t.Fatal("the sender wrote nothing in 100 round trips")
	return nil
}

func (self *fifoRepairRoundFixture) numbers(from int, count int) []uint64 {
	numbers := make([]uint64, count)
	for index := range numbers {
		numbers[index] = self.first + uint64(from+index)
	}
	return numbers
}

// The flight behind the progress is refused by the receiver for want of memory,
// which it has again when the first of it comes back.
func (self *fifoRepairRoundFixture) refusedFlightBehindProgress(count int) {
	self.t.Helper()
	before := self.receiver.receivePackDecodeOwnerRefusalCount.Load()
	self.flightBehindProgress(count, func(index int) bool {
		if index == 0 {
			self.fill()
		}
		return false
	})
	if refused := self.receiver.receivePackDecodeOwnerRefusalCount.Load() - before; refused != uint64(count) {
		self.t.Fatalf("premise: the receiver refused %d of %d messages", refused, count)
	}
}

// Checks what each of the next round trips brings.
func (self *fifoRepairRoundFixture) requireRounds(rounds ...[]uint64) {
	self.t.Helper()
	for index, want := range rounds {
		if written := self.carry(nil); !slices.Equal(written, want) {
			self.t.Fatalf("round trip %d brought the messages %v again; want %v (the flight starts at %d)", index+1, written, want, self.first)
		}
	}
}

func (self *fifoRepairRoundFixture) requireComplete(count int) {
	self.t.Helper()
	if self.ackedCount != 3+count || self.deliveredCount != 3+8*count {
		self.t.Fatalf("%d of %d messages acknowledged, %d of %d packets delivered", self.ackedCount-3, count, self.deliveredCount-3, 8*count)
	}
}

// A receiver short of memory refuses the last sixteen messages of a flight and
// has room again when the first of them comes back. Its acknowledgement proves
// that the other fifteen had passed on the same connection. Before the fix the
// sender still wrote one of them a round trip, each at the acknowledgement of
// the one before it, so the last arrived fifteen round trips later with the
// receiver's memory empty all the while: a page whose link had one short loss
// took seconds to complete. Each round that is acknowledged whole now lets the
// next be twice as large, so four round trips bring all of them.
func TestFifoRepairBringsARefusedFlightBackInGrowingRounds(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newFifoRepairRoundFixture(t)
		f.refusedFlightBehindProgress(16)
		f.requireRounds(f.numbers(1, 1), f.numbers(2, 2), f.numbers(4, 4), f.numbers(8, 8))
		f.requireComplete(2 + 16)
	})
}

// Carries the rest of a flight of count refused messages. The first copy that
// the sender writes again of each of the last lostCount messages is lost, and
// nothing follows them. The sender has then written the message twice, so it is
// to write it once more within two of its intervals.
func (self *fifoRepairRoundFixture) loseCopiesOfTheLast(count int, lostCount int, writes *fifoRepairWrites) {
	self.t.Helper()
	self.refusedFlightBehindProgress(count)
	from := self.first + uint64(count-lostCount)
	intervals := map[uint64]time.Duration{}
	for trips := 0; self.ackedCount != 3+2+count; trips++ {
		if trips == 100 {
			self.t.Fatalf("%d of %d messages acknowledged after 100 round trips", self.ackedCount-3, 2+count)
		}
		self.carry(func(number uint64) bool {
			if _, lost := intervals[number]; lost || number < from {
				return false
			}
			intervals[number] = self.sequence().rttWindow.ScaledRtt()
			if postponed := self.sender.timeoutResendDeferCount.Load(); postponed < uint64(2*(count-1)) {
				self.t.Fatalf("premise: the timers of the %d messages that waited were postponed %d times, less than twice each", count-1, postponed)
			}
			return true
		})
		if lost := len(intervals); lost != 0 && lost != lostCount {
			self.t.Fatalf("premise: the round brought %d of the last %d messages", lost, lostCount)
		}
	}
	self.requireComplete(2 + count)
	for index := range lostCount {
		number := from + uint64(index)
		at := writes.of(number)
		if len(at) != 3 {
			self.t.Fatalf("message %d was written %d times; want the original, the lost copy and one more", number, len(at))
		}
		if waited := at[2].Sub(at[1]); 2*intervals[number] < waited {
			self.t.Errorf("the sender wrote lost message %d of %d again after %s; two intervals are %s", index+1, lostCount, waited, 2*intervals[number])
		}
	}
}

// When the sender wrote each message, by its number.
type fifoRepairWrites struct {
	stateLock sync.Mutex
	times     map[uint64][]time.Time
}

func (self *fifoRepairWrites) observe(receiver bool, settings *ClientSettings) {
	if receiver {
		return
	}
	settings.SendBufferSettings.TransferWireMessageObserver = func(event TransferWireMessageObservation) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.times == nil {
			self.times = map[uint64][]time.Time{}
		}
		self.times[event.SequenceNumber] = append(self.times[event.SequenceNumber], time.Now())
	}
}

func (self *fifoRepairWrites) of(number uint64) []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.times[number])
}

// The rest of a refused flight comes back, and the copy of its last message is
// lost. While that message waited for its turn, its timer was due again and
// again. The sender saw progress each time, took the message to be on its way,
// and waited twice as long as before. It wrote the copy at the last
// acknowledgement there is, which says nothing about the copy. Before the fix
// the sender took that acknowledgement for progress once more and wrote the
// message again only after the doubled wait, up to eight seconds: a download or
// a page stood still for that long on a connection that worked.
func TestFifoRepairWritesALostCopyAgainAfterItsOrdinaryInterval(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		writes := &fifoRepairWrites{}
		f := newFifoRepairRoundFixture(t, writes.observe)
		f.loseCopiesOfTheLast(5, 1, writes)
	})
}

// Two messages of one round are lost, and nothing follows them. No
// acknowledgement came since either was written, so both are written again
// after their own interval: the second doesn't wait for the first.
func TestFifoRepairWritesEveryLostCopyOfARoundAgainAfterItsOrdinaryInterval(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		writes := &fifoRepairWrites{}
		f := newFifoRepairRoundFixture(t, writes.observe)
		f.loseCopiesOfTheLast(6, 2, writes)
	})
}

// The receiver takes three messages of a round of four and refuses the last
// again: it is still short of memory. The repair starts over with one message.
func TestFifoRepairStartsOverAtOneMessageWhenARoundIsRefused(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newFifoRepairRoundFixture(t)
		f.refusedFlightBehindProgress(16)
		f.requireRounds(f.numbers(1, 1), f.numbers(2, 2))
		before := f.receiver.receivePackDecodeOwnerRefusalCount.Load()
		written := f.carry(func(number uint64) bool {
			if number == f.first+7 {
				f.fill()
			}
			return false
		})
		f.release()
		if refused := f.receiver.receivePackDecodeOwnerRefusalCount.Load() - before; !slices.Equal(written, f.numbers(4, 4)) || refused != 1 {
			t.Fatalf("premise: the round of the messages %v had %d refused", written, refused)
		}
		if again := f.nextRound(); !slices.Equal(again, f.numbers(7, 1)) {
			t.Fatalf("the sender wrote %v after a round whose last message was refused; want %d alone", again, f.first+7)
		}
		f.requireRounds(f.numbers(8, 1), f.numbers(9, 2), f.numbers(11, 4), f.numbers(15, 1))
		f.requireComplete(2 + 16)
	})
}

// The receiver holds two messages of the flight, and their acknowledgements
// were lost. The one that covers them shows that it held more than the sender
// knew, so the next round is one message: what a receiver holds is not to be
// written twice.
//
// One that names all that it holds says so with its next answer. So neither is
// written twice, the three before them are known to be missing at once, and the
// rounds go on growing.
func TestFifoRepairStartsOverAtOneMessageWhenTheReceiverHeldMore(t *testing.T) {
	withBothAckForms(t, testFifoRepairStartsOverAtOneMessageWhenTheReceiverHeldMore)
}

func testFifoRepairStartsOverAtOneMessageWhenTheReceiverHeldMore(t *testing.T, grouped bool) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newFifoRepairRoundFixture(t, func(receiver bool, settings *ClientSettings) {
			settings.ReceiveBufferSettings.SuppressGroupedAck = !grouped
		})
		f.flightBehindProgress(16, func(index int) bool { return index != 4 && index != 5 })
		if grouped {
			f.requireRounds(f.numbers(1, 3), f.numbers(6, 2), f.numbers(8, 4), f.numbers(12, 4))
		} else {
			f.requireRounds(f.numbers(1, 1), f.numbers(2, 2), f.numbers(6, 1), f.numbers(7, 2), f.numbers(9, 4), f.numbers(13, 3))
		}
		f.requireComplete(2 + 16)
	})
}

// The receiver's last offer has room for three messages past its delivered
// point, so no round is larger.
func TestFifoRepairKeepsARoundWithinTheAdvertisedWindow(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newFifoRepairRoundFixture(t)
		f.refusedFlightBehindProgress(16)
		sequence := f.sequence()
		sequence.observeReceiveWindowAdvertisement(receiveAckMessage{receiveWindowSet: true,
			receiveWindowByteCount: uint32(3 * sequence.sendItems[0].MessageByteCount())})
		f.requireRounds(f.numbers(1, 1), f.numbers(2, 2), f.numbers(4, 3), f.numbers(7, 3), f.numbers(10, 3), f.numbers(13, 3))
		f.requireComplete(2 + 16)
	})
}

// Carries each frame half a round trip after it was written, until count
// refused messages are acknowledged. The receiver has room for one message a
// round trip and refuses every other. Returns how long it took and how many
// copies were refused.
func (self *fifoRepairRoundFixture) carryToRoomForOne(count int) (time.Duration, int) {
	self.t.Helper()
	type crossing struct {
		frame *windowRoundFrame
		due   time.Time
	}
	var packs, answers []crossing
	started, full, refused := time.Now(), time.Time{}, 0
	for self.ackedCount != 3+2+count {
		if time.Minute < time.Since(started) {
			self.t.Fatalf("%d of %d messages acknowledged after a minute", self.ackedCount-3, 2+count)
		}
		synctest.Wait()
		now := time.Now()
		due := now.Add(fifoRepairRoundTrip / 2)
		for len(self.senderOut) != 0 {
			packs = append(packs, crossing{self.take(self.senderOut), due})
		}
		for len(self.receiverOut) != 0 {
			answers = append(answers, crossing{self.take(self.receiverOut), due})
		}
		for len(packs) != 0 && !now.Before(packs[0].due) {
			frame := packs[0].frame
			packs = packs[1:]
			if frame.pack != nil && len(frame.pack.Frames) != 0 {
				if now.Before(full) {
					refused++
					self.drop(frame)
					continue
				}
				full = now.Add(fifoRepairRoundTrip * 9 / 10)
			}
			self.forward(frame, self.receiverIn)
		}
		for len(answers) != 0 && !now.Before(answers[0].due) {
			self.forward(answers[0].frame, self.senderIn)
			answers = answers[1:]
		}
		time.Sleep(time.Millisecond)
	}
	self.requireComplete(2 + count)
	return time.Since(started), refused
}

// A receiver whose memory is nearly full takes one message a round trip. One
// message at a time brings the other fifteen of a refused flight in fifteen
// round trips. Before the fix the sender tried two after each one, and needed
// two more round trips each time to find that the second was refused: the
// flight took ten round trips longer.
func TestFifoRepairFillsAReceiverWithRoomForOneMessageEachRoundTrip(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newFifoRepairRoundFixture(t)
		f.refusedFlightBehindProgress(16)
		took, refused := f.carryToRoomForOne(16)
		if refused == 0 {
			t.Fatal("premise: the sender never tried two messages")
		}
		if limit := 15 * fifoRepairRoundTrip * 11 / 10; limit < took {
			t.Fatalf("the sender needed %s for 15 messages; one a round trip takes %s", took, 15*fifoRepairRoundTrip)
		}
	})
}

// Each attempt at two messages costs such a receiver a copy that it refuses.
// Before the fix every third message was refused and written once more.
func TestFifoRepairSeldomWritesTwoToAReceiverWithRoomForOneMessage(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newFifoRepairRoundFixture(t)
		f.refusedFlightBehindProgress(16)
		if _, refused := f.carryToRoomForOne(16); refused == 0 || 16/8 < refused {
			t.Fatalf("the receiver refused %d copies of 16 messages; want at least one attempt and at most one in eight", refused)
		}
	})
}

// The receiver refuses one message of two and then has room again. The sender
// tries two after four more single messages. They are delivered, so the rounds
// grow as they did before, also after a larger one of them failed.
func TestFifoRepairRoundsGrowAgainAfterAFailedPair(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newFifoRepairRoundFixture(t)
		f.refusedFlightBehindProgress(18)
		f.requireRounds(f.numbers(1, 1))
		if pair := f.carry(func(number uint64) bool { return number == f.first+3 }); !slices.Equal(pair, f.numbers(2, 2)) {
			t.Fatalf("premise: the second round brought %v", pair)
		}
		f.requireRounds(f.numbers(3, 1), f.numbers(4, 1), f.numbers(5, 1), f.numbers(6, 1), f.numbers(7, 1), f.numbers(8, 2))
		if four := f.carry(func(number uint64) bool { return number == f.first+13 }); !slices.Equal(four, f.numbers(10, 4)) {
			t.Fatalf("premise: the round after two delivered messages brought %v", four)
		}
		f.requireRounds(f.numbers(13, 1), f.numbers(14, 1), f.numbers(15, 2), f.numbers(17, 1))
		f.requireComplete(2 + 18)
	})
}

// On a slow connection the answers of a round follow each other at a distance.
// The second is most of a round trip behind the first here. Its message was
// delivered, so the sender does not write it once more.
func TestFifoRepairWaitsForTheNextAnswerOfASlowConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		writes := &fifoRepairWrites{}
		f := newFifoRepairRoundFixture(t, writes.observe)
		f.refusedFlightBehindProgress(4)
		f.requireRounds(f.numbers(1, 1))
		// how long the connection needs for a message
		message := fifoRepairRoundTrip * 7 / 10
		pair := []*windowRoundFrame{f.takePack(f.first + 2), f.takePack(f.first + 3)}
		time.Sleep(fifoRepairRoundTrip)
		for index, frame := range pair {
			time.Sleep(message)
			f.forward(frame, f.receiverIn)
			f.carryAnswers(nil)
			if at := writes.of(f.first + 2 + uint64(index)); len(at) != 2 {
				t.Fatalf("message %d of the round was written %d times; want the original and one copy", index+1, len(at))
			}
		}
	})
}

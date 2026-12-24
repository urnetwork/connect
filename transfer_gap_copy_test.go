package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// Loses a flight of count messages. laterCount messages follow before the lost
// ones are due, and the timers are postponed. The answer to the first later
// message shows that the flight was lost, and the sender writes all of it
// again. Returns what is under way then: the other later messages, and the
// copies behind them.
func (self *fifoRepairRoundFixture) copiesBehindLaterMessages(count int, laterCount int) (later []*windowRoundFrame, copies []*windowRoundFrame) {
	self.t.Helper()
	self.flight(count, func(int) bool { return true })
	self.send(laterCount, 8)
	collect := func(span time.Duration) (frames []*windowRoundFrame) {
		for range 20 {
			synctest.Wait()
			for len(self.senderOut) != 0 {
				frames = append(frames, self.take(self.senderOut))
				synctest.Wait()
			}
			time.Sleep(span / 20)
		}
		return frames
	}
	before := self.sender.timeoutResendDeferCount.Load()
	later = collect(fifoRepairRoundTrip * 5 / 4)
	if postponed := self.sender.timeoutResendDeferCount.Load() - before; len(later) != laterCount || postponed < uint64(count) {
		self.t.Fatalf("premise: the sender wrote %d messages behind the lost flight and postponed %d timers", len(later), postponed)
	}
	self.forward(later[0], self.receiverIn)
	time.Sleep(fifoRepairRoundTrip / 20)
	self.carryAnswers(nil)
	copies = collect(fifoRepairRoundTrip / 5)
	numbers := []uint64{}
	for _, frame := range copies {
		numbers = append(numbers, frame.pack.SequenceNumber)
	}
	if !slices.Equal(numbers, self.numbers(0, count)) {
		self.t.Fatalf("premise: the first answer brought %v again, not the lost messages %v", numbers, self.numbers(0, count))
	}
	return later[1:], copies
}

// The answers to messages that left before a copy say nothing about the copy.
// Before the fix the sender took them as proof that the copy was lost too, and
// wrote every message of a lost flight a third time while its copy was on its
// way: the receiver got each of them twice.
func TestSelectiveGapDoesNotRepeatACopyWrittenAfterTheAnsweredMessages(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		writes := &fifoRepairWrites{}
		f := newFifoRepairRoundFixture(t, writes.observe)
		later, copies := f.copiesBehindLaterMessages(4, 6)
		for _, frame := range slices.Concat(later, copies) {
			f.forward(frame, f.receiverIn)
			f.carryAnswers(nil)
			time.Sleep(time.Millisecond)
		}
		time.Sleep(fifoRepairRoundTrip)
		f.carryAnswers(nil)
		for index := range 4 {
			if at := writes.of(f.first + uint64(index)); len(at) != 2 {
				t.Errorf("lost message %d was written %d times; want the original and one copy", index+1, len(at))
			}
		}
		if f.ackedCount != 3+4+6 || f.deliveredCount != 3+8*(4+6) {
			t.Fatalf("%d of 10 messages acknowledged, %d of 80 packets delivered", f.ackedCount-3, f.deliveredCount-3)
		}
	})
}

// The copies are lost as well. The answers to messages that left after them
// prove it, and the sender writes the lost messages again at once, not only
// when their timers are due.
func TestSelectiveGapRepeatsALostCopyAtTheAnswersOfMessagesWrittenAfterIt(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		writes := &fifoRepairWrites{}
		f := newFifoRepairRoundFixture(t, writes.observe)
		later, copies := f.copiesBehindLaterMessages(4, 6)
		for _, frame := range later {
			f.forward(frame, f.receiverIn)
		}
		time.Sleep(20 * time.Millisecond)
		f.carryAnswers(nil)
		for _, frame := range copies {
			f.drop(frame)
		}
		f.send(3, 8)
		synctest.Wait()
		for len(f.senderOut) != 0 {
			if frame := f.take(f.senderOut); frame.pack.SequenceNumber < f.first+4+6 {
				t.Fatalf("premise: message %d was written again before its copy was proven lost", frame.pack.SequenceNumber-f.first+1)
			} else {
				f.forward(frame, f.receiverIn)
			}
			synctest.Wait()
		}
		time.Sleep(20 * time.Millisecond)
		f.carryAnswers(nil)
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		for index := range 4 {
			if at := writes.of(f.first + uint64(index)); len(at) != 3 {
				t.Errorf("message %d was written %d times after its copy was proven lost; want 3", index+1, len(at))
			}
		}
		f.carry(nil)
		f.carry(nil)
		if f.ackedCount != 3+4+6+3 || f.deliveredCount != 3+8*(4+6+3) {
			t.Fatalf("%d of 13 messages acknowledged, %d of 104 packets delivered", f.ackedCount-3, f.deliveredCount-3)
		}
	})
}

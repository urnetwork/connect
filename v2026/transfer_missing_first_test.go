// After a silence the first answer names the next message that is missing. What
// the application goes on sending fills the connection at once, so a copy that
// is written behind it arrives long after it. A real sender and receiver in
// simulated time; the test carries every frame.
package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

type missingFirstFixture struct {
	*fifoRepairRoundFixture
	// all that the sender wrote in the silence, in order
	held []*windowRoundFrame
}

// One message, and eight more a second later, so that their timers don't fall
// together. Nothing arrives, and each is written again some times. The silence
// ends just after a copy of the first message, long before the others are due.
func newMissingFirstFixture(t *testing.T) *missingFirstFixture {
	t.Helper()
	self := &missingFirstFixture{fifoRepairRoundFixture: newFifoRepairRoundFixture(t)}
	// no acknowledgement is recent enough to put a timer off
	time.Sleep(10 * time.Second)
	self.send(1, 8)
	othersSent := false
	writes := map[uint64][]time.Time{}
	for begun := time.Now(); time.Since(begun) < time.Minute; time.Sleep(10 * time.Millisecond) {
		numbers := self.written()
		for _, number := range numbers {
			if len(writes) == 0 {
				self.first = number
			}
			writes[number] = append(writes[number], time.Now())
		}
		if !othersSent && time.Second <= time.Since(begun) {
			self.send(8, 8)
			othersSent = true
		}
		// each wait for the next copy is at least as long as the one before
		last := writes[self.first+8]
		if 1 < len(last) && slices.Contains(numbers, self.first) &&
			time.Since(last[len(last)-1])+time.Second <= last[len(last)-1].Sub(last[len(last)-2]) {
			return self
		}
	}
	t.Fatal("premise: no copy of the first message was far enough from the others")
	return nil
}

// The newest frame of the message that is still on its way.
func (self *missingFirstFixture) newest(number uint64) *windowRoundFrame {
	self.t.Helper()
	for _, frame := range slices.Backward(self.held) {
		if frame.bytes != nil && frame.pack != nil && len(frame.pack.Frames) != 0 && frame.pack.SequenceNumber == number {
			return frame
		}
	}
	self.t.Fatalf("premise: message %d is not on its way", number)
	return nil
}

// The numbers of the messages that the sender has written by now, in order. They
// join what is on its way.
func (self *missingFirstFixture) written() []uint64 {
	self.t.Helper()
	numbers := []uint64{}
	for synctest.Wait(); len(self.senderOut) != 0; synctest.Wait() {
		frame := self.take(self.senderOut)
		if frame.pack != nil && len(frame.pack.Frames) != 0 {
			numbers = append(numbers, frame.pack.SequenceNumber)
		}
		self.held = append(self.held, frame)
	}
	return numbers
}

func (self *missingFirstFixture) end() {
	for _, frame := range self.held {
		if frame.bytes != nil {
			self.drop(frame)
		}
	}
}

// The receiver has the second to the fourth message and now gets the first. Its
// answer shows that the fifth is missing, whose last copy went out before that
// of the first. It is written again ahead of what the application sends next.
func TestMissingMessageGoesAheadOfNewData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newMissingFirstFixture(t)
		for number := fixture.first + 1; number <= fixture.first+3; number++ {
			fixture.forward(fixture.newest(number), fixture.receiverIn)
		}
		time.Sleep(fifoRepairRoundTrip / 2)
		synctest.Wait()
		for len(fixture.receiverOut) != 0 {
			// these answers are lost as well
			fixture.drop(fixture.take(fixture.receiverOut))
		}
		fixture.forward(fixture.newest(fixture.first), fixture.receiverIn)
		time.Sleep(fifoRepairRoundTrip / 2)
		fixture.carryAnswers(nil)
		if fixture.ackedCount != 3+4 {
			t.Fatalf("premise: %d messages are acknowledged, not the first four", fixture.ackedCount-3)
		}
		fixture.send(2, 1)
		missing := fixture.first + 4
		if written := fixture.written(); len(written) == 0 || written[0] != missing {
			t.Errorf("the sender wrote the messages %v; want %d first, which the receiver waits for", written, missing)
		}
		fixture.end()
	})
}

// Everything arrives, only late, in the order in which it was written. Each
// answer makes the next message look missing, and no more than one is written
// again for it.
func TestLateMessagesAreNotWrittenAgainOneByOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newMissingFirstFixture(t)
		time.Sleep(fifoRepairRoundTrip)
		again := []uint64{}
		for index := 0; index < len(fixture.held) && fixture.ackedCount < 3+9; index++ {
			fixture.forward(fixture.held[index], fixture.receiverIn)
			time.Sleep(5 * time.Millisecond)
			fixture.carryAnswers(nil)
			again = append(again, fixture.written()...)
		}
		if 1 < len(again) {
			t.Errorf("the messages %v were written again while the ones that were late came in", again)
		}
		if fixture.ackedCount != 3+9 || fixture.deliveredCount != 3+9*8 {
			t.Errorf("%d of 9 messages acknowledged, %d of 72 packets delivered", fixture.ackedCount-3, fixture.deliveredCount-3)
		}
		fixture.end()
	})
}

// The missing message is written again at once only if a copy of it is under way
// already, which is older than what the answer confirms, and nothing was answered
// since. The count of milliseconds wraps half a second before the answer.
func TestMissingMessageIsWrittenAtOnceOnlyIfItsCopyIsLost(t *testing.T) {
	at := time.UnixMilli(1<<40 + 500)
	before := func(age time.Duration) *sendItem {
		return &sendItem{lastWriteMillis: uint32(at.Add(-age).UnixMilli())}
	}
	for _, row := range []struct {
		name                       string
		sendCount                  int
		age, confirmed, lastAnswer time.Duration
		want                       bool
	}{
		{"its copy is lost", 2, 5 * time.Second, time.Second, 10 * time.Second, true},
		{"its copy is lost, all within the last count", 2, 400 * time.Millisecond, 100 * time.Millisecond, time.Second, true},
		{"it was never written again", 1, 5 * time.Second, time.Second, 10 * time.Second, false},
		{"its copy is newer than what is confirmed", 2, time.Second, 5 * time.Second, 10 * time.Second, false},
		{"its copy is as old as what is confirmed", 2, time.Second, time.Second, 10 * time.Second, false},
		{"an answer came after its copy", 2, 5 * time.Second, time.Second, 4 * time.Second, false},
		{"an answer came with its copy", 2, 5 * time.Second, time.Second, 5 * time.Second, false},
	} {
		item := before(row.age)
		item.sendCount = row.sendCount
		if got := item.lostInSilence(before(row.confirmed).sinceWrite(at), at.Add(-row.lastAnswer), at); got != row.want {
			t.Errorf("%s: %v; want %v", row.name, got, row.want)
		}
	}
}

// What a sender makes of answers that each name all that a receiver holds, when
// they meet a message that is just being written again, a mark that runs out, or
// an answer that says less than the one before. The test writes the answers.
package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A sender with messages on the way. The first has arrived.
type groupedAnswerSender struct {
	*windowRoundFixture
	packs []*protocol.Pack
	order uint64
}

func newGroupedAnswerSender(t *testing.T, count int, configureSend func(*SendBufferSettings)) *groupedAnswerSender {
	t.Helper()
	sender := &groupedAnswerSender{windowRoundFixture: newWindowRoundFixture(t, configureSend, nil, TransportTypeH1)}
	sender.everyAnswer = true
	for range count {
		frame := sender.write(1024)
		sender.packs = append(sender.packs, frame.pack)
		sender.drop(frame)
	}
	sender.tell(sender.answer())
	return sender
}

// The next answer of the receiver: the first message has arrived, and the
// numbers given are held.
func (self *groupedAnswerSender) answer(held ...uint64) *protocol.Ack {
	self.order++
	ack := &protocol.Ack{
		MessageId:  self.packs[0].MessageId,
		SequenceId: self.packs[0].SequenceId,
		Held:       &protocol.HeldMessages{Receiver: 7, Order: self.order},
	}
	ranges, next := []uint64{}, uint64(0)
	for _, number := range held {
		if last := len(ranges) - 1; 0 < last && number == next {
			ranges[last]++
		} else {
			ranges = append(ranges, number-next, 1)
		}
		next = number + 1
	}
	ack.Held.Ranges = varints(ranges...)
	return ack
}

func (self *groupedAnswerSender) tell(ack *protocol.Ack) {
	self.t.Helper()
	frame := &windowRoundFrame{ack: ack, bytes: MessagePoolGet(1)}
	self.rewrite(frame)
	self.forward(frame, self.senderIn)
}

// The numbers written since the last look. All are lost.
func (self *groupedAnswerSender) written() (numbers []uint64) {
	self.t.Helper()
	for synctest.Wait(); len(self.senderOut) != 0; synctest.Wait() {
		frame := self.take(self.senderOut)
		numbers = append(numbers, frame.pack.SequenceNumber)
		self.drop(frame)
	}
	return
}

func (self *groupedAnswerSender) requireHeld(when string, want ...uint64) {
	self.t.Helper()
	if held := self.marked(); !slices.Equal(held, want) {
		self.t.Fatalf("%s: the sender takes %d for held, not %d", when, held, want)
	}
}

// How often the number is written in the time given, while the receiver goes on
// to say the same.
func (self *groupedAnswerSender) copiesWhile(duration time.Duration, number uint64, held ...uint64) (copies int) {
	self.t.Helper()
	for end := time.Now().Add(duration); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		self.tell(self.answer(held...))
		for _, one := range self.written() {
			if one == number {
				copies++
			}
		}
	}
	return
}

// No connection takes the copy of a message for a while. The answer that names
// the message comes at that time.
func TestMessageNamedWhileItsCopyWaits(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		sender := newGroupedAnswerSender(t, 6, nil)
		sender.written()
		// the copy of the first open message still finds room, that of the next
		// one doesn't
		filled := cap(sender.senderOut) - 1
		for range filled {
			sender.senderOut <- MessagePoolGet(1)
		}
		for start := time.Now(); len(sender.senderOut) < cap(sender.senderOut) && time.Since(start) < 10*time.Second; {
			time.Sleep(10 * time.Millisecond)
			synctest.Wait()
		}
		sender.tell(sender.answer(2, 3, 4, 5))
		for range filled {
			MessagePoolReturn(<-sender.senderOut)
		}
		if written := sender.written(); !slices.Contains(written, 1) || !slices.Contains(written, 2) {
			t.Fatalf("premise: messages %d were written, and the copy of 2 waited", written)
		}
		sender.tell(sender.answer(2, 3, 4, 5))
		sender.written()
		sender.requireHeld("after the next answer", 2, 3, 4, 5)
		if copies := sender.copiesWhile(5*time.Second, 2, 2, 3, 4, 5); copies != 0 {
			t.Errorf("a message that every answer names was written again %d times", copies)
		}
	})
}

// The receiver lets go of messages. An answer that has no room for all says
// nothing about them, wherever they are, and only one that says all does.
func TestMessageGoneAfterAnAnswerThatSaysLess(t *testing.T) {
	for _, row := range []struct {
		name string
		less []uint64
		all  []uint64
		gone []uint64
	}{
		{"above what it names", []uint64{2, 3, 4}, []uint64{2, 3, 4, 6}, []uint64{7, 9}},
		{"between what it names", []uint64{2, 9}, []uint64{2, 3, 7, 9}, []uint64{4, 6}},
		{"below what it names", []uint64{7, 9}, []uint64{4, 6, 7, 9}, []uint64{2, 3}},
		{"it names none", nil, []uint64{2, 3, 4, 9}, []uint64{6, 7}},
	} {
		t.Run(row.name, func(t *testing.T) {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				sender := newGroupedAnswerSender(t, 10, nil)
				sender.tell(sender.answer(2, 3, 4, 6, 7, 9))
				sender.requireHeld("after the first", 2, 3, 4, 6, 7, 9)
				for range 3 {
					less := sender.answer(row.less...)
					less.Held.More = true
					sender.tell(less)
				}
				sender.requireHeld("after some that say less", 2, 3, 4, 6, 7, 9)
				sender.written()
				sender.tell(sender.answer(row.all...))
				sender.requireHeld("after one that says all", row.all...)
				written := sender.written()
				for _, number := range row.gone {
					if !slices.Contains(written, number) {
						t.Errorf("messages %d were written, without %d that is gone", written, number)
					}
				}
			})
		})
	}
}

// The notice that a message is gone comes after a newer answer that has no room
// for all. Nothing else says it.
func TestLateNoticeOfALossBesideAnAnswerThatSaysLess(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		sender := newGroupedAnswerSender(t, 10, nil)
		sender.tell(sender.answer(2, 3, 4, 6, 7, 9))
		sender.requireHeld("after the first", 2, 3, 4, 6, 7, 9)
		late := sender.answer(2, 3, 4, 6, 7)
		late.EvictedSequenceNumbers = []uint64{9}
		less := sender.answer(2, 3, 4)
		less.Held.More = true
		sender.tell(less)
		sender.written()
		sender.tell(late)
		if written := sender.written(); !slices.Contains(written, 9) {
			t.Errorf("messages %d were written, without 9 that is gone", written)
		}
		sender.requireHeld("after the notice", 2, 3, 4, 6, 7)
	})
}

// Answers that never say all, and name numbers of no message.
func TestSenderKeepsNoNumbersOfUnknownMessages(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const count = 6
		sender := newGroupedAnswerSender(t, count, nil)
		for turn := range uint64(100) {
			numbers := []uint64{2, 3}
			for place := range uint64(100) {
				numbers = append(numbers, 1000+2*(100*turn+place))
			}
			less := sender.answer(numbers...)
			less.Held.More = true
			sender.tell(less)
		}
		sender.requireHeld("after all", 2, 3)
		window := sender.sequence().ackWindow
		window.ackLock.Lock()
		defer window.ackLock.Unlock()
		if kept := len(window.group.held); count < kept {
			t.Errorf("the sender of %d messages keeps %d ranges of numbers", count, kept)
		}
	})
}

// A mark counts for a limited time. Then the message is written again, and the
// receiver says as before that it holds it.
func TestMessageNamedAgainAfterItsMarkRanOut(t *testing.T) {
	GetMessagePoolAggregateStats()
	const lasts = 5 * time.Second
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		sender := newGroupedAnswerSender(t, 4, func(settings *SendBufferSettings) {
			settings.SelectiveAckTimeout = lasts
		})
		sender.tell(sender.answer(2, 3))
		sender.requireHeld("at first", 2, 3)
		sender.written()
		if copies := sender.copiesWhile(lasts-time.Second, 3, 2, 3); copies != 0 {
			t.Fatalf("premise: a held message was written %d times", copies)
		}
		if copies := sender.copiesWhile(lasts-time.Second, 3, 2, 3); 1 < copies {
			t.Errorf("a message whose mark ran out was written %d times", copies)
		}
		sender.requireHeld("after its copy", 2, 3)
	})
}

// An answer that comes late says that a message is gone. The newest one names it
// again.
func TestMessageNamedAgainBeforeALateNoticeOfItsLoss(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		sender := newGroupedAnswerSender(t, 5, nil)
		sender.tell(sender.answer(2, 3, 4))
		late := sender.answer(2, 4)
		late.EvictedSequenceNumbers = []uint64{3}
		sender.tell(sender.answer(2, 3, 4))
		sender.requireHeld("after the newest", 2, 3, 4)
		sender.written()
		sender.tell(late)
		if copies := sender.copiesWhile(5*time.Second, 3, 2, 3, 4); 1 < copies {
			t.Errorf("a message that the newest answer names was written %d times", copies)
		}
		sender.requireHeld("after the late one", 2, 3, 4)
	})
}

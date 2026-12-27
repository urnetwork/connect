// A receiver whose worker is busy for a moment asks for the messages that the full
// queue in front of it refused. The signed sender and receiver of the refused message
// tests; the test forwards every frame itself, so it sees what is on the wire first:
// the receiver's ask, or a copy that the sender's own timer writes.
package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

type receiveRefusedQueueFixture struct {
	*receiveRefusedFixture
	// what the application takes next waits for it
	busy chan struct{}
	// one packet each, in order
	taken   []*windowRoundFrame
	refused []*windowRoundFrame
	// delivered before the worker was busy
	before int
}

// The worker is busy delivering a message, so what arrives now stays in the queue.
func testReceiveRefusedAtQueue(t *testing.T, test func(*receiveRefusedQueueFixture)) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := &receiveRefusedQueueFixture{receiveRefusedFixture: newReceiveRefusedFixture(t, true)}
		f.receiver.AddReceiveCallback(func(TransferPath, []*protocol.Frame, Peer) {
			if busy := f.busy; busy != nil {
				<-busy
			}
		})
		first := f.send(1, 1)
		f.busy, f.before = make(chan struct{}), f.deliveredCount
		defer f.goOn()
		f.forward(first, f.receiverIn)
		if count := f.receiveSequence().packQueueCount.Load(); count != 0 {
			t.Fatalf("premise: %d messages wait for the worker", count)
		}
		test(f)
	})
}

// The next message in order arrives. Reports whether the queue took it.
func (self *receiveRefusedQueueFixture) arrive() bool {
	self.t.Helper()
	message := self.send(2+len(self.taken)+len(self.refused), 1)
	if self.offer(message) {
		self.taken = append(self.taken, message)
		return true
	}
	self.refused = append(self.refused, message)
	return false
}

func (self *receiveRefusedQueueFixture) offer(message *windowRoundFrame) bool {
	self.t.Helper()
	queue, refusals := &self.receiveSequence().packQueueCount, self.receiver.receivePackFinalRefusalCount.Load()
	count := queue.Load()
	self.forward(message, self.receiverIn)
	taken, refused := queue.Load()-count, self.receiver.receivePackFinalRefusalCount.Load()-refusals
	if taken+int64(refused) != 1 {
		self.t.Fatalf("premise: %d taken and %d refused of one message", taken, refused)
	}
	return taken == 1
}

// The queue is full, and three messages after those in it are refused.
func (self *receiveRefusedQueueFixture) overflow() {
	self.t.Helper()
	for len(self.refused) < 3 {
		if self.arrive() && len(self.refused) != 0 {
			self.t.Fatal("premise: the full queue took a message behind a refused one")
		}
	}
	if len(self.taken) < 8 {
		self.t.Fatalf("premise: the queue was full with %d messages", len(self.taken))
	}
}

// The worker goes on, and nothing keeps it busy again.
func (self *receiveRefusedQueueFixture) goOn() {
	if busy := self.busy; busy != nil {
		self.busy = nil
		close(busy)
	}
	synctest.Wait()
}

// The copies would only be refused again.
func (self *receiveRefusedQueueFixture) requireNoneAskedFor(duration time.Duration) {
	self.t.Helper()
	for range duration / refusedAskLookInterval {
		self.pass(refusedAskLookInterval)
		if numbers, _ := self.asks(self.refused); len(numbers) != 0 {
			self.t.Fatalf("asked for %d, which would be refused again", numbers)
		}
	}
}

// Nothing follows the refused messages. All are asked for before the sender's timer
// writes the first of them again, and its answers complete the download at once.
func (self *receiveRefusedQueueFixture) requireAskedFirst() {
	self.t.Helper()
	var numbers []uint64
	var asks []*windowRoundFrame
	for len(asks) == 0 {
		if numbers, asks = self.asks(self.refused); len(asks) == 0 {
			if self.writtenRetry(self.refused[0]) != nil {
				self.t.Fatal("the download waited for its sender's timer")
			}
			time.Sleep(time.Millisecond)
		}
	}
	if want := self.numbers(self.refused); !slices.Equal(numbers, want) {
		self.t.Fatalf("asked for %d, want %d", numbers, want)
	}
	asked := time.Now()
	for index, ask := range asks {
		self.forward(ask, self.senderIn)
		copied := self.writtenRetry(self.refused[index])
		if copied == nil {
			self.t.Fatalf("the sender did not answer the ask for %d", numbers[index])
		}
		self.forward(copied, self.receiverIn)
	}
	if delivered, want := self.deliveredCount-self.before, 1+len(self.taken)+len(self.refused); delivered != want || time.Since(asked) != 0 {
		self.t.Fatalf("%d of %d messages delivered %v after the asks", delivered, want, time.Since(asked))
	}
	self.pump()
	self.pass(refusedAskLookInterval)
	self.requireForgotten()
}

// The app is busy for a moment, and the queue refuses three messages.
func TestReceiveAsksForWhatTheFullQueueRefused(t *testing.T) {
	testReceiveRefusedAtQueue(t, func(f *receiveRefusedQueueFixture) {
		f.overflow()
		f.goOn()
		f.requireAskedFirst()
	})
}

// The queue has places, but other connections use up what all queues share. While they
// do, the copies would be refused again, so none is asked for.
func TestReceiveAsksForWhatTheSharedQueueBudgetRefused(t *testing.T) {
	testReceiveRefusedAtQueue(t, func(f *receiveRefusedQueueFixture) {
		if !f.arrive() || !f.arrive() {
			t.Fatal("premise: the empty queue refused a message")
		}
		others := f.pack.TotalByteCount() - f.pack.UsedByteCount() - f.pack.quotaByteCount.Load()
		if !f.pack.TryReserve(others) {
			t.Fatal("premise: the shared budget is not free")
		}
		for range 3 {
			if f.arrive() {
				t.Fatal("premise: the queue took a message without its share of the budget")
			}
		}
		// less than the sender's timer takes
		f.requireNoneAskedFor(time.Second)
		f.pack.Release(others)
		f.goOn()
		f.requireAskedFirst()
	})
}

// While the worker stays busy, the copies would be refused again. None is asked for,
// however long that takes.
func TestReceiveAsksForNothingWhileTheQueueIsFull(t *testing.T) {
	testReceiveRefusedAtQueue(t, func(f *receiveRefusedQueueFixture) {
		f.overflow()
		f.requireNoneAskedFor(5 * time.Second)
	})
}

// A copy of a message that waits in the full queue is refused too. The first one is
// there, so nothing is remembered, and nothing asked for.
func TestReceiveDoesNotAskForACopyThatTheFullQueueRefused(t *testing.T) {
	testReceiveRefusedAtQueue(t, func(f *receiveRefusedQueueFixture) {
		waiting := f.send(2, 1)
		again := &windowRoundFrame{bytes: MessagePoolCopy(waiting.bytes), pack: waiting.pack}
		if !f.offer(waiting) {
			t.Fatal("premise: the empty queue refused a message")
		}
		f.taken = append(f.taken, waiting)
		for f.receiveSequence().packQueueCount.Load() < f.receiveSequence().packQueueH1Limit {
			if !f.arrive() {
				t.Fatal("premise: the queue refused a message below its limit")
			}
		}
		if f.offer(again) {
			t.Fatal("premise: the full queue took a second copy")
		}
		if f.receiveSequence().refused.Load() != nil {
			t.Fatal("the receiver remembers a message as missing that it has")
		}
	})
}

// The copies that were asked for come, and the app is busy again. They wait in the queue
// for longer than a lost copy is waited for, and are not asked for again.
func TestReceiveDoesNotAskAgainForWhatWaitsInTheQueue(t *testing.T) {
	testReceiveRefusedAtQueue(t, func(f *receiveRefusedQueueFixture) {
		f.overflow()
		f.goOn()
		numbers, asks := f.asks(f.refused)
		for ; len(asks) == 0; numbers, asks = f.asks(f.refused) {
			time.Sleep(time.Millisecond)
		}
		if want := f.numbers(f.refused); !slices.Equal(numbers, want) {
			t.Fatalf("premise: asked for %d, want %d", numbers, want)
		}
		f.busy = make(chan struct{})
		for index, ask := range asks {
			f.forward(ask, f.senderIn)
			f.forward(f.writtenRetry(f.refused[index]), f.receiverIn)
		}
		if count := f.receiveSequence().packQueueCount.Load(); count != 2 {
			t.Fatalf("premise: %d of the 3 copies wait for the worker, one keeps it busy", count)
		}
		f.requireNoneAskedFor(10 * time.Second)
		f.goOn()
		f.acknowledge()
		if delivered, want := f.deliveredCount-f.before, 1+len(f.taken)+len(f.refused); delivered != want {
			t.Fatalf("%d of %d messages delivered", delivered, want)
		}
		f.pass(refusedAskLookInterval)
		f.requireForgotten()
	})
}

// The copies that were asked for meet a full queue again and again. Free memory was
// never short, so the wait for the next ask doesn't grow: each comes after a round trip
// and one look at the list.
func TestReceiveAsksAgainARoundTripAfterTheQueueRefusedTheCopies(t *testing.T) {
	testReceiveRefusedAtQueue(t, func(f *receiveRefusedQueueFixture) {
		f.overflow()
		f.goOn()
		sequence, queued := f.receiveSequence(), &ReceivePack{TransportType: TransportTypeH1}
		for round := range 6 {
			start := time.Now()
			numbers, _ := f.asks(f.refused)
			for ; len(numbers) == 0 && time.Since(start) < 10*time.Second; numbers, _ = f.asks(f.refused) {
				time.Sleep(time.Millisecond)
			}
			if most := f.wait() + refusedAskLookInterval; len(numbers) == 0 || most < time.Since(start) {
				t.Fatalf("round %d: asked for %d after %v, want at most %v", round, numbers, time.Since(start), most)
			}
			for _, message := range f.refused {
				if slices.Contains(numbers, message.pack.SequenceNumber) {
					sequence.noteRefusedBy(RequireIdFromBytes(message.pack.MessageId), message.pack.SequenceNumber, receiveRefusedCost, true, queued)
				}
			}
		}
	})
}

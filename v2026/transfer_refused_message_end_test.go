// A receiver whose application stands still has no place for more messages. It
// refuses them, and its answer says what has arrived. This goes on until the
// receiver ends, and the next one of the same messages takes over. Real
// clients in simulated time; the test carries every frame.
package connect

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Messages come in while the receiver ends. None of its answers says that a
// message arrived which didn't, none comes after its end, and the next receiver
// gets every message to the application. What the first one just handed on may
// come twice.
func TestRefusedMessagesWhileTheReceiverEnds(t *testing.T) {
	GetMessagePoolAggregateStats()
	const before, count = 3, 60
	refused := uint64(0)
	for round := range 40 {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			model := newArrivedModel(t, uint64(round), func(settings *ReceiveBufferSettings) {
				settings.SequenceBufferSize, settings.H1SequenceBufferSize = 2, 2
				settings.H1SequenceBufferAdaptiveMaxSize = 0
				// half of the rounds with the memory of each message counted
				if round%2 == 0 {
					settings.ReceiveQueueBudget = NewTransferMemoryBudget(mib(8))
				}
			}, TransportTypeH1)
			stands, goOn := atomic.Bool{}, make(chan struct{})
			model.receiver.AddReceiveCallback(func(TransferPath, []*protocol.Frame, Peer) {
				if stands.Load() {
					<-goOn
				}
			})
			for range before {
				model.forward(model.write(1024), model.receiverIn)
				model.acknowledge()
			}
			stands.Store(true)
			frames := []*windowRoundFrame{}
			for range count - before {
				frames = append(frames, model.write(1024))
				model.noteForwarded(frames[len(frames)-1].pack)
			}
			arrive := func(frame *windowRoundFrame) {
				model.receiverIn <- MessagePoolCopy(frame.bytes)
			}
			half := len(frames) / 2
			for _, frame := range frames[:half] {
				arrive(frame)
			}
			synctest.Wait()
			sequence := model.receiveSequence()

			// all at once: messages, the end, and the application that goes on
			sent := make(chan struct{})
			go func() {
				defer close(sent)
				for _, frame := range frames[half:] {
					arrive(frame)
				}
			}()
			go sequence.cancel()
			go func() {
				stands.Store(false)
				close(goOn)
			}()
			<-sent
			<-sequence.exit
			synctest.Wait()
			refused += model.receiver.receivePackFinalRefusalCount.Load()

			for len(model.receiverOut) != 0 {
				answer := model.take(model.receiverOut)
				if answer.ack == nil {
					t.Fatal("the receiver wrote a message")
				}
				number := uint64(count)
				for _, frame := range model.heldFrames {
					if frame.pack != nil && string(frame.pack.MessageId) == string(answer.ack.MessageId) {
						number = frame.pack.SequenceNumber
					}
				}
				if number == count {
					t.Fatalf("round %d: an answer names an unknown message", round)
				}
				if !answer.ack.Selective && uint64(model.deliveredCount) <= number {
					t.Fatalf("round %d: an answer says that all through %d have arrived; %d were delivered", round, number, model.deliveredCount)
				}
				model.forward(answer, model.senderIn)
			}

			// nothing asks the one that ended for an answer any more
			sequence.ackWindow.turnedAway(count, false, TransportTypeH1)
			time.Sleep(time.Second)
			synctest.Wait()
			for len(model.receiverOut) != 0 {
				answer := model.take(model.receiverOut)
				if held := answer.ack.GetHeld(); held != nil && held.Receiver == sequence.ackWindow.group.receiver {
					t.Fatalf("round %d: an answer of a receiver that has ended", round)
				}
				model.forward(answer, model.senderIn)
			}

			for start := time.Now(); model.ackedCount < count; time.Sleep(5 * time.Millisecond) {
				if 2*time.Minute < time.Since(start) {
					t.Fatalf("round %d: %d of %d messages are acknowledged and %d delivered", round, model.ackedCount, count, model.deliveredCount)
				}
				for synctest.Wait(); len(model.senderOut) != 0; synctest.Wait() {
					model.forward(model.take(model.senderOut), model.receiverIn)
				}
				model.acknowledge()
			}
			if model.deliveredCount < count {
				t.Fatalf("round %d: %d of %d messages were delivered", round, model.deliveredCount, count)
			}
		})
	}
	t.Logf("[refused-end] %d messages were refused", refused)
	if refused == 0 {
		t.Fatal("premise: no message was refused")
	}
}

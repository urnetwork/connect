// A receiver whose memory is full refuses what it cannot hold. A message that it
// has handed on already needs no room: only its answer was lost. A signed public
// H1 sender meets an iOS-shaped receiver; every transition is a synctest wait
// boundary, and the sender's own timer supplies the copies.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// Delivers the message and loses the answer.
func (self *receiveRootCutFixture) loseAnswer(message *windowRoundFrame) {
	self.t.Helper()
	deliveredCount := self.deliveredCount
	self.forward(message, self.receiverIn)
	for _, answer := range self.takeAcknowledgements() {
		self.drop(answer)
	}
	if self.deliveredCount != deliveredCount+1 {
		self.t.Fatal("premise: the message was not handed on")
	}
}

// Another owner keeps held bytes of the root, which has no room for a message.
// The receiver has handed first on, and its answer is lost. The next message is
// lost, and the one after it arrives: nothing says that it was handed on, so it
// gets no answer. Then first comes again, which gets its own.
func (self *receiveRootCutFixture) requireLostAnswerRepeated(first *windowRoundFrame, held ByteCount) {
	self.t.Helper()
	missing, later := self.send(2, 1), self.send(3, 1)
	self.drop(missing)
	refusals, handedOn := self.refusals(), self.deliveredCount
	self.forward(later, self.receiverIn)
	synctest.Wait()
	if self.refusals() != refusals+1 || len(self.receiverOut) != 0 || self.root.UsedByteCount() != held {
		self.t.Fatalf("a message behind a missing one: refused %d times, %d answers, root %d with %d held",
			self.refusals()-refusals, len(self.receiverOut), self.root.UsedByteCount(), held)
	}

	self.forward(self.naturalRetry(first), self.receiverIn)
	synctest.Wait()
	if len(self.receiverOut) == 0 {
		self.t.Fatalf("a copy of a message that was handed on got no answer: refused %d times", self.refusals()-refusals-1)
	}
	self.acknowledge()
	if self.ackedCount != 2 || self.deliveredCount != handedOn || self.refusals() != refusals+1 || self.root.UsedByteCount() != held {
		self.t.Fatalf("after the repeated answer: %d of 2 acknowledged, handed on %d times more, refused %d times more, root %d with %d held",
			self.ackedCount, self.deliveredCount-handedOn, self.refusals()-refusals-1, self.root.UsedByteCount(), held)
	}
}

// The memory brake cuts the root below what another owner keeps in it. Before
// the fix each copy of the message was refused for as long as that lasted, and
// all that waited for its answer stood still.
func TestReceiveRootCutRepeatsALostAnswer(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)
		first := f.send(1, 1)
		f.loseAnswer(first)
		f.requireLostAnswerRepeated(first, f.cutBelowForeignOwner())
	})
}

// The same where another owner fills the root to its nominal total, past which
// nothing is let in.
func TestFullReceiveRootRepeatsALostAnswer(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)
		first := f.send(1, 1)
		f.loseAnswer(first)
		foreign := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, f.root)
		if !foreign.TryReserve(receiveRootCutByteCount) {
			t.Fatal("premise: the root was not filled")
		}
		defer foreign.Release(receiveRootCutByteCount)
		f.requireLostAnswerRepeated(first, receiveRootCutByteCount)
	})
}

// A session that requires encryption takes no plaintext message. A full receiver
// refuses the copy of one and answers nothing.
func TestFullReceiveRootRefusesAPlaintextCopy(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const rxByteCount = ByteCount(6 * 1024)
		minimum := DefaultClientSettingsWithBufferSize(64).MinimumMessageLenLimit()
		root := NewTransferMemoryBudget(rxByteCount + 2*receiveMemoryScanCopyRoot(int(minimum)) + 2048)
		rx := NewTransferMemoryBudgetWithParent(rxByteCount, root)
		fixture, _ := newPressureContractFixture(t, rx, true, time.Now().Add(time.Hour))
		message := pressureContractData(t, fixture)
		fixture.forward(message, fixture.receiverIn)
		for _, answer := range fixture.takeAcknowledgements() {
			fixture.drop(answer)
		}
		if session := fixture.receiveSequence().session; session == nil || !session.RequireEncryption() {
			t.Fatal("premise: the session does not require encryption")
		}
		held := rx.Available()
		if !rx.TryReserve(held) {
			t.Fatal("premise: the receiver was not filled")
		}
		defer rx.Release(held)

		refusals := fixture.receiver.receivePackDecodeOwnerRefusalCount.Load()
		fixture.forward(pressureContractNaturalRetry(t, fixture, message.pack), fixture.receiverIn)
		synctest.Wait()
		if refused := fixture.receiver.receivePackDecodeOwnerRefusalCount.Load() - refusals; refused != 1 || len(fixture.receiverOut) != 0 {
			t.Fatalf("a plaintext copy was refused %d times and got %d answers", refused, len(fixture.receiverOut))
		}
	})
}

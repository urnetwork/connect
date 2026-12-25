// A receiver whose memory is full refuses what it cannot hold. A message that it
// has handed on already needs no room: only its answer was lost. A signed public
// H1 sender meets an iOS-shaped receiver; every transition is a synctest wait
// boundary, and the sender's own timer supplies the copies.
package connect

import (
	"slices"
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

// The everyday case: two clients with a real handshake, where every message is
// encrypted. The receiver keeps the room to decrypt from the message itself, so
// a copy is opened below the cut as well. The answer that was lost is encrypted,
// and so is the repeated one. The lane opens after the handshake: the answers of
// one that saw the handshake's own messages stay in the clear.
func TestReceiveRootCutRepeatsALostAnswerWhenEncrypted(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		const rootByteCount = ByteCount(4 * 1024 * 1024)
		root := NewTransferMemoryBudget(rootByteCount)
		foreign := NewTransferMemoryBudgetWithParent(rootByteCount, root)
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			if side == 1 {
				receive := settings.ReceiveBufferSettings
				receive.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(rootByteCount/4, root)
				receive.ReceiveHeadRecoveryBudget = NewTransferMemoryBudgetWithParent(rootByteCount/4, root)
				receive.ReceiveQueueRetainedByteAccounting = true
			}
		})
		held := ByteCount(0)
		defer func() {
			foreign.Release(held)
			p.close()
			if used := root.UsedByteCount(); used != 0 {
				t.Errorf("the closed receiver keeps %d bytes", used)
			}
		}()
		lane := TransferKey{LogicalLane: 1}
		if err := p.waitResult("the handshake", p.send("first")); err != nil {
			t.Fatal(err)
		}
		if err := p.waitResult("the lane's first message", p.send("second", lane)); err != nil {
			t.Fatal(err)
		}

		// every answer is lost until the root is cut and a copy is on its way
		cut, lostAnswerCount, copyCount, clearCopyCount, clearAnswerCount := false, 0, 0, 0, 0
		p.setWirePolicy(func(side int, wire []byte) bool {
			_, sealed := tlsWireContents(wire)
			switch {
			case side == 0 && sealed == nil:
				clearCopyCount++
			case side == 0 && cut:
				copyCount++
			case side == 1 && sealed == nil && 0 < copyCount:
				clearAnswerCount++
			case side == 1 && sealed != nil && copyCount == 0 && slices.Contains(p.deliveries(1), "third"):
				lostAnswerCount++
			}
			return side == 0 || 0 < copyCount
		})
		done := p.send("third", lane)
		p.await("the lost answer", func() bool { return 0 < lostAnswerCount })
		if len(done) != 0 {
			t.Fatal("premise: the answer was not lost")
		}
		receiver := p.clients[1]
		if receiver.receiveDecodeReservedByteCount.Load() == 0 {
			t.Fatal("premise: the receiver keeps no room to decrypt")
		}
		if !foreign.TryReserve(rootByteCount / 2) {
			t.Fatal("premise: the root refused the other owner")
		}
		held = rootByteCount / 2
		root.SetTotalByteCount(held - 1)
		used, refusals := root.UsedByteCount(), receiver.receivePackDecodeOwnerRefusalCount.Load()
		p.wireLock.Lock()
		cut = true
		p.wireLock.Unlock()

		if err := p.waitResult("the answer to a copy", done); err != nil {
			t.Fatal(err)
		}
		p.wireLock.Lock()
		copies, clearCopies, clearAnswers := copyCount, clearCopyCount, clearAnswerCount
		p.wireLock.Unlock()
		if copies == 0 || clearCopies != 0 {
			t.Fatalf("premise: %d encrypted copies, %d in the clear", copies, clearCopies)
		}
		if clearAnswers != 0 {
			t.Fatalf("an encrypted copy got %d answers in the clear", clearAnswers)
		}
		if refused := receiver.receivePackDecodeOwnerRefusalCount.Load() - refusals; refused != 0 ||
			!slices.Equal(p.deliveries(1), []string{"first", "second", "third"}) || root.UsedByteCount() != used {
			t.Fatalf("after the repeated answer: refused %d times, handed on %v, root %d with %d held",
				refused, p.deliveries(1), root.UsedByteCount(), used)
		}
	})
}

// A sender announces its next contract in the stream. These tests let a Pack
// before the announcement go missing and check what arrives behind it.
package connect

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The root cause: one Pack is missing, the announcement stands behind it, and
// an upload's acknowledgements follow on the new contract. Each of them is
// delivered as it arrives. Without the early reading they are held, and past
// the hold's room they are dropped without a word.
func TestAnnouncedContractBehindAGapDeliversItsAcknowledgements(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		count := uint64(2 * cap(self.sequence.protocolPacks))
		last := 2 + count
		self.admit(self.announcement(2, next))
		for number := uint64(3); number <= last; number++ {
			self.admit(self.pack(number, next, true, false))
			if self.delivered[number] != 1 {
				t.Fatalf("acknowledgement %d of %d waits for the missing Pack: %d held, %d dropped", number-2, count,
					self.sequence.receiveQueue.Len(), self.client.ReceiveStats().ReceiveQueueDropCount)
			}
		}
		// copies of both change nothing
		self.admit(self.announcement(2, next), self.pack(3, next, true, false), self.pack(last, next, true, false))
		if held, dropped := self.sequence.receiveQueue.Len(), self.client.ReceiveStats().ReceiveQueueDropCount; held != 1 || dropped != 0 {
			t.Errorf("%d Packs held and %d dropped, want the announcement and none", held, dropped)
		}
		if self.sequence.receiveContract.contractId != current || self.sequence.nextSequenceNumber != 1 {
			t.Error("the announcement changed the current contract or the place in the stream")
		}
		// the missing Pack, then the first data on the new contract
		self.admit(self.pack(1, current, false, false), self.pack(last+1, next, false, true))
		self.requireDeliveredOnce(3, last+1)
		self.requireDeliveredOnce(1, 1)
		if self.sequence.receiveContract.contractId != next || self.sequence.nextSequenceNumber != last+2 || self.sequence.receiveQueue.Len() != 0 {
			t.Errorf("next is %d with %d held, want %d and none, on the new contract", self.sequence.nextSequenceNumber, self.sequence.receiveQueue.Len(), last+2)
		}
		// each on the contract it names; the missing Pack and the announcement,
		// which counts as the smallest message, on the first
		contract, first := self.sequence.openReceiveContracts[next], self.sequence.openReceiveContracts[current]
		if want := ByteCount(count+1) * announcedContractPackByteCount; contract.ackedByteCount != want || contract.unackedByteCount != 0 {
			t.Errorf("the new contract was charged %d and %d bytes, want %d and 0", contract.ackedByteCount, contract.unackedByteCount, want)
		}
		if want := announcedContractPackByteCount + self.sequence.receiveBufferSettings.MinMessageByteCount; first.ackedByteCount != want || first.unackedByteCount != 0 {
			t.Errorf("the first contract was charged %d and %d bytes, want %d and 0", first.ackedByteCount, first.unackedByteCount, want)
		}
		self.stop()
		if messages := self.log.messages(); len(messages) != 0 {
			t.Errorf("unexpected messages: %v", messages)
		}
	})
}

// The Pack that brings the announced contract can itself be one for early
// delivery, and arrive while the announcement waits. The contract changes at
// its turn, and the data behind it counts on the new contract.
func TestAnnouncedContractBroughtByAnEarlyPackChangesAtItsTurn(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(2, next), self.pack(3, next, true, true), self.pack(4, next, true, false),
			self.pack(5, next, false, false))
		if want := []uint64{4}; !slices.Equal(self.order, want) {
			t.Errorf("delivered %v behind the gap, want %v", self.order, want)
		}
		self.admit(self.pack(1, current, false, false), self.pack(6, next, false, false))
		self.requireDeliveredOnce(3, 6)
		if self.sequence.receiveContract.contractId != next || self.sequence.nextSequenceNumber != 7 {
			t.Errorf("next is %d with the contract changed=%t, want 7 and changed", self.sequence.nextSequenceNumber, self.sequence.receiveContract.contractId == next)
		}
		if charged := self.sequence.openReceiveContracts[next].ackedByteCount; charged != 4*announcedContractPackByteCount {
			t.Errorf("the new contract was charged %d bytes, want %d for four Packs", charged, 4*announcedContractPackByteCount)
		}
		self.stop()
	})
}

// An announcement is read early only while its turn is to come. A late copy of
// one that had its turn does not open a finished contract again.
func TestAnnouncedContractIsNotReadFromALateCopy(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next, later := self.ids[0], self.keep(self.newFrame()), self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(1, next), self.pack(2, current, false, false))
		if !self.sequence.requestCloseContract(next) {
			t.Fatal("the running sequence refused the close request")
		}
		synctest.Wait()
		if self.sequence.openReceiveContracts[next] != nil || self.post(next).count != 1 {
			t.Fatal("the contract was not closed on request")
		}
		self.admit(self.announcement(3, later), self.announcement(1, next))
		if self.sequence.openReceiveContracts[next] != nil || self.sequence.nextSequenceNumber != 4 {
			t.Errorf("next is %d with the finished contract open=%t, want 4 and closed", self.sequence.nextSequenceNumber, self.sequence.openReceiveContracts[next] != nil)
		}
		self.stop()
	})
}

// A stream begins with the contract its first Pack brings. An announcement that
// passes that Pack is not read before it: contracts are kept in the order in
// which they are read, and the older ones are closed first.
func TestAnnouncedContractIsNotReadBeforeTheFirstContract(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		opening, next := self.keep(self.newFrame()), self.keep(self.newFrame())
		settings := self.sequence.receiveBufferSettings
		settings.MaxOpenReceiveContract = 1
		self.run()
		self.stop()
		self.runNext()
		self.admit(self.announcement(1, next))
		if len(self.sequence.openReceiveContracts) != 0 {
			t.Error("a contract was read before the stream had one")
		}
		head := self.pack(0, opening, false, true)
		head.Pack.Head = true
		self.admit(head, self.pack(2, next, true, false))
		if self.sequence.nextSequenceNumber != 3 || self.sequence.receiveContract.contractId != opening || self.sequence.openReceiveContracts[next] == nil {
			t.Errorf("next is %d with the announced contract open=%t, want 3 and open beside the first", self.sequence.nextSequenceNumber, self.sequence.openReceiveContracts[next] != nil)
		}
		self.requireDeliveredOnce(2, 2)
		self.stop()
	})
}

// Data keeps its order, and the contract changes where the stream says so.
func TestAnnouncedContractReadEarlyLeavesDataInOrder(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(2, next),
			self.pack(3, current, false, false), // the last data on the first contract
			self.pack(4, next, false, true),     // the first on the next
			self.pack(5, next, false, false),
			self.pack(6, next, true, false)) // an acknowledgement
		if len(self.order) != 1 || self.order[0] != 6 {
			t.Fatalf("delivered %v behind the gap, want the acknowledgement alone", self.order)
		}
		if self.sequence.receiveContract.contractId != current || self.sequence.nextSequenceNumber != 1 || self.sequence.receiveQueue.Len() != 4 {
			t.Fatalf("next is %d with %d held, want 1 and 4, on the first contract", self.sequence.nextSequenceNumber, self.sequence.receiveQueue.Len())
		}
		self.admit(self.pack(1, current, false, false))
		if want := []uint64{6, 1, 3, 4, 5}; !slices.Equal(self.order, want) {
			t.Fatalf("delivered %v, want %v", self.order, want)
		}
		want := 2*announcedContractPackByteCount + self.sequence.receiveBufferSettings.MinMessageByteCount
		if charged := self.sequence.openReceiveContracts[current].ackedByteCount; charged != want {
			t.Errorf("the first contract was charged %d bytes, want %d for two Packs and the announcement", charged, want)
		}
		if charged := self.sequence.openReceiveContracts[next].ackedByteCount; charged != 3*announcedContractPackByteCount {
			t.Errorf("the next contract was charged %d bytes, want %d for three Packs", charged, 3*announcedContractPackByteCount)
		}
		self.stop()
	})
}

// A sequence can end before the missing Pack comes. What was delivered on the
// new contract is reported once, as a checkpoint, because the sender goes on
// with that contract in the next sequence. That one reports only what is new.
func TestAnnouncedContractIsReportedWhenTheSequenceEndsBeforeItsTurn(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current := self.keep(self.newFrame())
		self.register(self.frames[current], false)
		next := self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(2, next))
		for number := uint64(3); number <= 5; number++ {
			self.admit(self.pack(number, next, true, false))
		}
		holders := self.client.receiveBuffer.contractHolders
		if holders.find(next) != self.sequence {
			t.Error("the new contract has no holder while the sequence runs")
		}
		self.stop()
		if got, want := self.post(next), (receiveContractBoundClose{count: 1, acked: 3 * announcedContractPackByteCount, checkpoint: true}); got != want {
			t.Errorf("the new contract was reported as %+v, want %+v", got, want)
		}
		if got := self.post(current); got.count != 1 || !got.checkpoint {
			t.Errorf("the current contract was reported as %+v, want one checkpoint", got)
		}
		if holders.find(next) != nil || !self.statsClosed(next) {
			t.Error("the ended sequence left the new contract open")
		}

		self.runNext()
		head := self.pack(1, current, false, true)
		head.Pack.Head = true
		self.admit(head, self.announcement(2, next))
		for number := uint64(3); number <= 6; number++ {
			self.admit(self.pack(number, next, true, false))
		}
		self.admit(self.pack(7, next, false, true))
		if self.sequence.nextSequenceNumber != 8 {
			t.Errorf("next is %d, want 8", self.sequence.nextSequenceNumber)
		}
		self.requireDeliveredOnce(3, 7)
		self.requireDeliveredOnce(1, 1)
		self.stop()
		// the two new Packs, and none of the three reported before
		if got, want := self.post(next), (receiveContractBoundClose{count: 2, acked: 2 * announcedContractPackByteCount, checkpoint: true}); got != want {
			t.Errorf("the next sequence reported the new contract as %+v, want %+v", got, want)
		}
	})
}

// Nothing was delivered on the new contract: there is nothing to report.
func TestAnnouncedContractWithoutUseIsNotReported(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		next := self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(2, next))
		if self.sequence.openReceiveContracts[next] == nil {
			t.Fatal("the announcement was not read")
		}
		self.stop()
		if got := self.post(next); got.count != 0 {
			t.Errorf("the unused contract was reported as %+v", got)
		}
		if self.client.receiveBuffer.contractHolders.find(next) != nil || !self.statsClosed(next) {
			t.Error("the ended sequence left the unused contract open")
		}
	})
}

// The platform can say that the sender has finished with the new contract
// before its announcement has its turn. It gets one final, and the turn does
// not open it again.
func TestAnnouncedContractFinishedBeforeItsTurnGetsOneFinal(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(2, next), self.pack(3, next, true, false))
		if !self.sequence.requestCloseContract(next) {
			t.Fatal("the running sequence refused the close request")
		}
		want := receiveContractBoundClose{count: 1, acked: announcedContractPackByteCount}
		if got := self.post(next); got != want {
			t.Errorf("the finished contract was reported as %+v, want %+v", got, want)
		}
		self.admit(self.announcement(2, next), self.pack(1, current, false, false))
		if self.sequence.nextSequenceNumber != 4 || self.sequence.openReceiveContracts[next] != nil {
			t.Errorf("next is %d with the finished contract open=%t, want 4 and closed", self.sequence.nextSequenceNumber, self.sequence.openReceiveContracts[next] != nil)
		}
		self.stop()
		if got := self.post(next); got != want {
			t.Errorf("after the exit the finished contract was reported as %+v, want %+v", got, want)
		}
	})
}

// An announcement whose contract fails a check has no effect ahead of its turn.
// Its turn then gives the verdict.
func TestAnnouncedContractThatFailsACheckWaitsForItsTurn(t *testing.T) {
	for name, change := range map[string]func(self *announcedContractFixture) *protocol.Frame{
		"not a contract": func(self *announcedContractFixture) *protocol.Frame {
			frame := self.newFrame()
			MessagePoolReturn(frame.MessageBytes)
			frame.MessageBytes = MessagePoolCopy([]byte{0xff})
			return frame
		},
		"signature": func(self *announcedContractFixture) *protocol.Frame {
			original := self.newFrame()
			defer MessagePoolReturn(original.MessageBytes)
			contract := &protocol.Contract{}
			if err := ProtoUnmarshal(original.MessageBytes, contract); err != nil {
				self.t.Fatal(err)
			}
			contract.StoredContractHmac[0] ^= 1
			frame, err := ToFrame(contract, DefaultProtocolVersion)
			if err != nil {
				self.t.Fatal(err)
			}
			return frame
		},
		"another source": func(self *announcedContractFixture) *protocol.Frame {
			source := self.source
			defer func() { self.source = source }()
			self.source = NewId()
			return self.newFrame()
		},
		"expired": func(self *announcedContractFixture) *protocol.Frame {
			return self.newFrame(time.Now().Add(-time.Hour).UnixMilli())
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			self := newAnnouncedContractFixture(t)
			current, next := self.ids[0], self.keep(change(self))
			self.run()
			self.admit(self.announcement(2, next), self.pack(3, next, true, false))
			if len(self.sequence.openReceiveContracts) != 1 || len(self.order) != 0 || self.sequence.receiveQueue.Len() != 2 ||
				self.sequence.rejectRetransmits || len(self.log.messages()) != 0 {
				t.Errorf("%s: %d contracts open, delivered %v, %d held, rejected=%t, messages %v; want the announcement to wait", name,
					len(self.sequence.openReceiveContracts), self.order, self.sequence.receiveQueue.Len(), self.sequence.rejectRetransmits, self.log.messages())
			}
			self.admit(self.pack(1, current, false, false))
			select {
			case <-self.sequence.exit:
			default:
				t.Errorf("%s: the sequence goes on without a contract", name)
			}
			if rejected := name != "expired"; self.sequence.rejectRetransmits != rejected {
				t.Errorf("%s: rejected=%t at its turn, want %t", name, self.sequence.rejectRetransmits, rejected)
			}
			self.stop()
			if got := self.post(next); got.count != 0 {
				t.Errorf("%s: the contract was reported as %+v", name, got)
			}
		})
	}
}

// At most one contract waits for its announcement's turn, whatever a peer
// sends, so a sequence keeps one contract more than it keeps in order.
func TestAnnouncedContractsAreReadEarlyOneAtATime(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		limit := self.sequence.receiveBufferSettings.MaxOpenReceiveContract
		self.rotate(limit, true)
		current := self.sequence.receiveContract.contractId
		nexts := []Id{}
		for range 8 {
			nexts = append(nexts, self.keep(self.newFrame()))
		}
		self.run()
		for index, next := range nexts {
			self.admit(self.announcement(uint64(2+index), next))
			if open := len(self.sequence.openReceiveContracts); open != limit+1 || self.sequence.openReceiveContracts[nexts[0]] == nil {
				t.Fatalf("%d contracts open after %d announcements, want %d with the first", open, index+1, limit+1)
			}
		}
		// the next contract that needs it can be read once the first had its turn
		self.admit(self.pack(1, current, false, false))
		if self.sequence.nextSequenceNumber != 10 || self.sequence.earlyContractWaits() {
			t.Errorf("next is %d, want 10 and no contract waiting", self.sequence.nextSequenceNumber)
		}
		later := self.keep(self.newFrame())
		self.admit(self.announcement(12, later), self.pack(13, later, true, false))
		self.requireDeliveredOnce(13, 13)
		self.stop()
	})
}

// The announcement is read early only where the session would take the Packs
// that follow it: not outside a required encryption, and not before the peer's
// identity is accepted.
func TestAnnouncedContractIsReadEarlyOnlyWhenTheSessionAdmitsIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, test := range []struct {
		mode      EncryptionMode
		state     clientKeyHistoryState
		unwrapped bool
		read      bool
	}{
		{EncryptionModeRequired, clientKeyHistoryPending, false, false},
		{EncryptionModeRequired, clientKeyHistoryRejected, false, false},
		{EncryptionModeRequired, clientKeyHistoryStoreUnavailable, false, false},
		{EncryptionModeRequired, clientKeyHistoryVerified, true, false},
		{EncryptionModeRequired, clientKeyHistoryVerified, false, true},
	} {
		self := newAnnouncedContractFixture(t)
		next := self.keep(self.newFrame())
		self.sequence.session = &peerEncryptionSession{
			settings: &EncryptionSettings{Mode: test.mode}, keyHistoryState: test.state,
		}
		announcement := self.announcement(2, next)
		announcement.Unwrapped = test.unwrapped
		if received, err := self.sequence.receive(announcement); !received || err != nil {
			t.Fatalf("%+v: the announcement was not held: %v", test, err)
		}
		if read := self.sequence.openReceiveContracts[next] != nil; read != test.read {
			t.Errorf("%+v: read early=%t", test, read)
		}
		self.sequence.session = nil
		self.finishSequence()
	}
}

// The announcement had its turn, and the first data on the new contract is
// missing. Acknowledgements on the new contract are delivered meanwhile. The
// sequence ends when the gap times out, and the sender goes on with the new
// contract in the next one, so its use is a checkpoint and not a final.
func TestAnnouncedContractInUseIsCheckpointedWhenTheGapTimesOut(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		next := self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(1, next), self.pack(3, next, true, false))
		self.requireDeliveredOnce(3, 3)
		start := time.Now()
		<-self.sequence.exit
		if elapsed, want := time.Since(start), self.sequence.receiveBufferSettings.GapTimeout; elapsed != want {
			t.Errorf("the sequence ended after %s, want the gap timeout of %s", elapsed, want)
		}
		self.stop()
		if got, want := self.post(next), (receiveContractBoundClose{count: 1, acked: announcedContractPackByteCount, checkpoint: true}); got != want {
			t.Errorf("the contract the sender goes on with was reported as %+v, want %+v", got, want)
		}

		self.runNext()
		head := self.pack(2, next, false, true)
		head.Pack.Head = true
		self.admit(head, self.pack(3, next, true, false), self.pack(4, next, true, false))
		self.requireDeliveredOnce(2, 4)
		self.stop()
		if got, want := self.post(next), (receiveContractBoundClose{count: 2, acked: 2 * announcedContractPackByteCount, checkpoint: true}); got != want {
			t.Errorf("the next sequence reported the contract as %+v, want %+v", got, want)
		}
	})
}

// A peer that was removed goes on with nothing, so each of its contracts gets a
// final: the current one, and one that is announced, whether its announcement
// still waits or had its turn.
func TestAnnouncedContractOfARemovedPeerGetsAFinal(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, number := range []uint64{1, 2} {
		synctest.Test(t, func(t *testing.T) {
			self := newAnnouncedContractFixture(t)
			current, next := self.ids[0], self.keep(self.newFrame())
			self.run()
			self.admit(self.announcement(number, next), self.pack(4, next, true, false))
			self.sequence.closeContractsAndCancel()
			<-self.sequence.exit
			self.sequence.Close()
			if got, want := self.post(next), (receiveContractBoundClose{count: 1, acked: announcedContractPackByteCount}); got != want {
				t.Errorf("announcement %d: the announced contract was reported as %+v, want %+v", number, got, want)
			}
			if got := self.post(current); got.count == 0 || got.checkpoint {
				t.Errorf("announcement %d: the current contract was reported as %+v, want a final", number, got)
			}
		})
	}
}

// The peer is removed when the sequence has just reported its contracts as
// unfinished. Each of them still gets a final, after its count.
func TestAnnouncedContractOfAPeerRemovedAtTheExitGetsAFinal(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(1, next), self.pack(3, next, true, false))
		self.stop()
		if got, want := self.post(next), (receiveContractBoundClose{count: 1, acked: announcedContractPackByteCount, checkpoint: true}); got != want {
			t.Fatalf("the exit reported the announced contract as %+v, want %+v", got, want)
		}
		self.sequence.closeContractsAndCancel()
		if got, want := self.post(next), (receiveContractBoundClose{count: 2}); got != want {
			t.Errorf("after its count the announced contract was reported as %+v, want an empty final %+v", got, want)
		}
		if got := self.post(current); got.count != 2 || got.checkpoint {
			t.Errorf("the current contract was reported as %+v, want a final after its checkpoint", got)
		}
	})
}

// The peer is removed while the sequence reports its contracts: the exit has
// taken the close requests and has not finished its reports. Each contract it
// reports as unfinished still gets a final, after its count.
func TestAnnouncedContractOfAPeerRemovedDuringTheReportsGetsAFinal(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(1, next), self.pack(3, next, true, false))
		// each report has its own worker
		reports := atomic.Int64{}
		self.client.ContractManager().beforeOriginalCloseFrameForTest = func(*protocol.CloseContract) {
			if reports.Add(1) != 1 {
				return
			}
			taken := func() bool {
				self.sequence.closeStateLock.Lock()
				defer self.sequence.closeStateLock.Unlock()
				return self.sequence.closeRequestsTaken
			}()
			if taken {
				t.Error("the exit has already finished its reports")
			}
			self.sequence.closeContractsAndCancel()
		}
		self.stop()
		want := receiveContractBoundClose{count: 2}
		if got := self.post(next); got != want {
			t.Errorf("after its count the announced contract was reported as %+v, want an empty final %+v", got, want)
		}
		if got := self.post(current); got != want {
			t.Errorf("after its count the current contract was reported as %+v, want an empty final %+v", got, want)
		}
	})
}

// The sender has finished with the last contract and goes on with the announced
// one. The sequence ends with a final for the last contract alone.
func TestAnnouncedContractStaysOpenWhenTheLastOneIsFinished(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(1, next), self.pack(3, next, true, false))
		if !self.sequence.requestCloseContract(current) {
			t.Fatal("the running sequence refused the close request")
		}
		<-self.sequence.exit
		self.stop()
		if got := self.post(current); got.count == 0 || got.checkpoint {
			t.Errorf("the finished contract was reported as %+v, want a final", got)
		}
		if got, want := self.post(next), (receiveContractBoundClose{count: 1, acked: announcedContractPackByteCount, checkpoint: true}); got != want {
			t.Errorf("the contract the sender goes on with was reported as %+v, want %+v", got, want)
		}
	})
}

// A request to close the announced contract can arrive as the sequence ends. The
// exit takes it and reports a final.
func TestAnnouncedContractFinishedAtTheExitGetsAFinal(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		next := self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(1, next), self.pack(3, next, true, false))
		func() {
			// the request without its wake, so that the exit finds it
			self.sequence.closeStateLock.Lock()
			defer self.sequence.closeStateLock.Unlock()
			self.sequence.closeContractIds = map[Id]bool{next: true}
		}()
		self.stop()
		if got, want := self.post(next), (receiveContractBoundClose{count: 1, acked: announcedContractPackByteCount}); got != want {
			t.Errorf("the finished contract was reported as %+v, want %+v", got, want)
		}
	})
}

// The sender announces a contract, and the connection pauses before its first
// use. The receiver's sequence ends in the pause and the sender's does not, so
// the sender goes on with the contract. Its use is all that is reported of it.
func TestAnnouncedContractLeftUnusedThroughAPauseIsNotClosed(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newExpirationLifecycleFixture(t, true)
		defer f.close()
		f.authority.initialDeadline = time.Now().Add(time.Hour)
		send := func(count int, until func() bool) {
			for index := 0; index < count && !until(); index++ {
				f.finishSend(f.startSend(strings.Repeat("x", 4096)))
			}
			if !until() {
				t.Fatalf("not reached after %d messages", count)
			}
		}
		var sender *SendSequence
		var receiver *ReceiveSequence
		send(16, func() bool {
			if f.sender.sendBuffer.lookupSendSequence(sendSequenceId{Destination: f.receiver.ClientId()}, nil) == nil {
				return false
			}
			sender, receiver = f.sequences()
			return sender.aheadSendContract != nil && sender.aheadSendContract.acknowledgedAhead
		})
		ahead := sender.aheadSendContract

		receiveIdle, sendIdle := receiver.receiveBufferSettings.IdleTimeout, sender.sendBufferSettings.IdleTimeout
		if sendIdle <= receiveIdle {
			t.Fatalf("the sender's sequence ends after %s, want later than the receiver's after %s", sendIdle, receiveIdle)
		}
		time.Sleep((receiveIdle + sendIdle) / 2)
		synctest.Wait()
		select {
		case <-receiver.exit:
		default:
			t.Fatal("the receiver's sequence goes on through the pause")
		}
		send(32, func() bool { return sender.sendContract == ahead && 0 < ahead.ackedByteCount })
		if current, _ := f.sequences(); current != sender {
			t.Fatal("the sender's sequence ended in the pause")
		}
		used := uint64(ahead.ackedByteCount)
		f.close()

		f.reverseAuthority.stateLock.Lock()
		defer f.reverseAuthority.stateLock.Unlock()
		reports := []string{}
		for _, report := range f.reverseAuthority.reports {
			if RequireIdFromBytes(report.ContractId) == ahead.contractId {
				reports = append(reports, fmt.Sprintf("%d bytes, checkpoint %t", report.AckedByteCount, report.Checkpoint))
			}
		}
		if want := []string{fmt.Sprintf("%d bytes, checkpoint true", used)}; !slices.Equal(reports, want) {
			t.Errorf("the contract the sender went on with was reported as %q, want %q", reports, want)
		}
	})
}

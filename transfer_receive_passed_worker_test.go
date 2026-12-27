package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// The handshake Packs of a peer that must seal, at the workers of its sequence that come after the one that went past their
// numbers (transfer_receive_passed.go). What none of them read is read, once. A Pack that one of them read has its receipt
// again and nothing more, at the worker that read it as at each one after it.

// Lets the worker end for the peer's silence, so that the next Pack opens another one for the same sequence.
func (self *passedControlsFixture) endWorker() {
	self.t.Helper()
	time.Sleep(self.client.receiveBuffer.receiveBufferSettings.IdleTimeout + time.Second)
	synctest.Wait()
	if self.sequence(self.sequenceId) != nil {
		self.t.Fatal("the silent sequence did not end")
	}
}

// Offers copies of the sender's Packs under numbers, and fails where one is read again or has no receipt.
func (self *passedControlsFixture) requireSettled(what string, numbers ...uint64) {
	self.t.Helper()
	for _, number := range numbers {
		self.takeReceipts()
		self.requireControl(what, number, true, false)
		if count, _ := self.takeReceipts(); count == 0 {
			self.t.Fatalf("%s, Pack %d, has no receipt", what, number)
		}
	}
}

// A later worker knows the numbers that the handshake goes on with for delivered. It reads the handshake Packs that none before
// it read all the same: the message id says that a Pack was read, not its number.
func TestLaterWorkerReadsControlsThatNoneBeforeRead(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t)
		f.requireControl("the first", 0, true, true)
		f.requireRead("another Pack under the next number", NewId(), 1, true, nil)
		f.requireRead("another Pack under the one after", NewId(), 2, true, nil)
		f.endWorker()
		f.requireControl("one under a number that the worker before passed", 1, true, true)
		f.requireSettled("a copy at the worker that read it", 1)
		f.requireSettled("a copy at the worker after the one that read it", 0)
		f.endWorker()
		f.requireSettled("a copy at a later worker", 0, 1)
		f.requireControl("one under the last number that was passed", 2, true, true)
		f.requireControl("the next in order", 3, true, true)
		f.endWorker()
		f.requireSettled("a copy at the last worker", 0, 1, 2, 3)
	})
}

// A Pack far ahead leaves a gap before it. A later worker reads what never came of the gap, and nothing that was read before
// it, though the numbers delivered last do not reach back there.
func TestLaterWorkerReadsNoControlsAgainBeforeAGap(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t)
		f.requireControl("the first", 0, true, true)
		f.requireControl("one further on", 5, true, true)
		f.requireRead("the Pack far ahead", NewId(), 100, true, nil)
		f.endWorker()
		f.requireSettled("a copy in its order", 5)
		f.requireControl("one of the gap", 50, true, true)
		f.requireSettled("a late copy", 0, 5, 50)
		f.requireControl("one under the very number that the Pack far ahead had", 100, true, true)
		f.endWorker()
		f.requireSettled("a copy at the last worker", 0, 5, 50, 100)
	})
}

// As above, where the sequence has no room left for some of the Packs that it read after the gap. Under a number of the gap no
// worker took a Pack, so what comes there is read and not taken for one that was forgotten.
func TestLaterWorkerReadsControlsOfAGapBeforeForgottenOnes(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t, func(s *ClientSettings) {
			s.ReceiveBufferSettings.ReadControlPackCount = 2
		})
		f.requireControl("the first", 0, true, true)
		for number := range uint64(4) {
			f.requireControl("one after the gap", 100+number, true, true)
		}
		f.endWorker()
		f.requireSettled("a copy of one that was forgotten", 100, 101)
		f.requireControl("one of the gap", 50, true, true)
	})
}

// A sealed Pack says that the sender has nothing left before it where it is the head, and else not. That holds for a later
// worker as for the one that delivered it, and a copy of a sealed head takes back nothing of what was read since.
func TestSealedHeadEndsPassedControlsForLaterWorkers(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t)
		key := &sealedLanes{}
		requireSealed := func(number uint64, head bool, want ...string) {
			t.Helper()
			f.sealedUnder = key
			got := f.sent(offeredMessageId(f.sequenceId, number), f.sequenceId, number, head, false, "sealed")
			f.sealedUnder = nil
			if !slices.Equal(got, want) {
				t.Fatalf("the sealed Pack %d delivered %q, want %q", number, got, want)
			}
		}
		f.requireControl("the first", 0, true, true)
		f.requireRead("the Pack ahead", NewId(), 3, true, nil)
		requireSealed(4, false, "sealed")
		f.endWorker()
		f.requireControl("one before a sealed Pack that is no head", 1, true, true)
		f.requireSettled("a copy", 0, 1)
		requireSealed(5, true, "sealed")
		f.requireControl("the next in order", 6, true, true)
		f.endWorker()
		requireSealed(5, true)
		f.requireSettled("a copy of one after the sealed head", 6)
		f.requireSettled("one before the sealed head", 2, 3)
	})
}

// The sequence has room for fewer Packs than were read. What it no longer knows by its id counts as read for a later worker
// where a worker before took a Pack under the number. With no room at all a later worker reads none under such a number.
func TestLaterWorkerTakesForgottenControlsForRead(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, bound := range []int{0, 2} {
		synctest.Test(t, func(t *testing.T) {
			f := newPassedControlsFixture(t, func(s *ClientSettings) {
				s.ReceiveBufferSettings.ReadControlPackCount = bound
			})
			for number := range uint64(3) {
				f.requireControl("one in its order", number, true, true)
			}
			for number := range uint64(2) {
				f.requireRead("another Pack under the next number", NewId(), 3+number, true, nil)
			}
			f.endWorker()
			f.requireSettled("a copy", 0, 1, 2)
			f.requireControl("one under a number that was passed", 3, true, 0 < bound)
			f.requireSettled("a copy after that", 0, 1, 2, 3)
			f.endWorker()
			f.requireControl("one under the last number that was passed", 4, true, 0 < bound)
			f.requireSettled("a copy at the last worker", 0, 1, 2, 3, 4)
		})
	}
}

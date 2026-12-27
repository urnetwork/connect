package connect

import (
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A message of a download is refused while the receiver's worker is busy with those
// before it. Once they are delivered, the room of a full message is free beside its
// own: nothing stays kept for it, and its next copy takes what is free. With one byte
// less its room is kept: the copy is taken although others took the rest before it came.
func TestReceiveKeepsRoomForARefusedMessageOnlyWhileMemoryIsShort(t *testing.T) {
	for _, packetCount := range []int{1, 8} {
		for _, lacking := range []ByteCount{0, 1} {
			t.Run(fmt.Sprintf("%d packets and %d bytes less than plenty", packetCount, lacking), func(t *testing.T) {
				GetMessagePoolAggregateStats()
				synctest.Test(t, func(t *testing.T) {
					assertMessagePoolOwnership(t)
					busy, goOn := false, make(chan struct{})
					f := newReceiveRootCutFixture(t, func(receive *ReceiveBufferSettings) {
						receive.receiveOwnerStageForTest = func(_ *ReceiveSequence, _ *decodedPackOwner, stage string) {
							if stage == "pack_released" && busy {
								<-goOn
							}
						}
					})
					sequence := f.receiveSequence()
					others := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, f.root)
					// leaves byteCount bytes to the receiver
					leave := func(byteCount ByteCount) {
						others.Release(others.UsedByteCount())
						if !others.TryReserve(f.root.Available() - byteCount) {
							t.Fatal("premise: the memory could not be taken")
						}
					}
					defer func() { others.Release(others.UsedByteCount()) }()

					before, last, next := f.send(1, 1), f.send(2, 1), f.send(3, packetCount)
					cost := f.cost(next)
					busy = true
					f.forward(before, f.receiverIn)
					f.forward(last, f.receiverIn)
					leave(cost - 1)
					f.forward(next, f.receiverIn)
					if f.refusals() != 1 || !sequence.receiveMemoryPressurePending() {
						t.Fatalf("premise: %d refused, and the message asked for its room %t", f.refusals(), sequence.receiveMemoryPressurePending())
					}
					plenty := cost + sequence.packetsByteCount(receiveFullMessagePacketCount) +
						sequence.receiveBufferSettings.ReceiveHeadContractRepairByteCount
					// what the messages before it hold is free once they are delivered
					leave(plenty - lacking - f.rx.UsedByteCount())
					busy = false
					close(goOn)
					f.acknowledge()
					if f.deliveredCount != 3 || sequence.receiveQueue.Len() != 0 {
						t.Fatalf("premise: %d of 3 delivered, %d held", f.deliveredCount, sequence.receiveQueue.Len())
					}

					want := ByteCount(0)
					if lacking != 0 {
						want = cost
					}
					if kept := f.rx.UsedByteCount(); kept != want {
						t.Fatalf("%d bytes are kept for the refused message, want %d", kept, want)
					}
					if lacking != 0 {
						leave(0)
					}
					f.forward(f.naturalRetry(next), f.receiverIn)
					f.acknowledge()
					if f.refusals() != 1 || f.deliveredCount != 3+packetCount || f.rx.UsedByteCount() != 0 {
						t.Fatalf("the next copy: %d refused, %d of %d delivered, %d bytes in use",
							f.refusals()-1, f.deliveredCount, 3+packetCount, f.rx.UsedByteCount())
					}
				})
			})
		}
	}
}

// The receiver of a download started over and holds a late copy. The sender's next
// message is refused while the worker is busy, and then its room is free, but not what
// messages that wait behind a gap leave the other lanes. The next one doesn't have to
// leave that: its room is kept, and its next copy is taken although others took the
// rest before it came.
func TestReceiveKeepsRoomForTheNextMessageFromTheRoomLeftFree(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		busy, goOn := false, make(chan struct{})
		root := NewTransferMemoryBudget(receiveGapFreeTestRootByteCount)
		f := newReceiveRootCutFixtureUnder(t, root, root, func(receive *ReceiveBufferSettings) {
			receive.receiveOwnerStageForTest = func(_ *ReceiveSequence, _ *decodedPackOwner, stage string) {
				if stage == "pack_released" && busy {
					<-goOn
				}
			}
		})
		first, second := f.send(1, 1), f.send(2, 1)
		late := f.naturalRetry(second)
		lateAgain := freshConsumerOpeningClone(f.windowRoundFixture, late)
		f.forward(first, f.receiverIn)
		f.forward(second, f.receiverIn)
		f.acknowledge()
		f.receiveSequence().Cancel()
		synctest.Wait()

		next := f.send(3, 8)
		f.forward(late, f.receiverIn)
		// without the contract the first copy only asks for it
		f.forward(next, f.receiverIn)
		f.acknowledge()
		copied := f.naturalRetry(next)
		sequence := f.receiveSequence()
		if sequence.receiveQueue.Len() != 1 || f.deliveredCount != 3 || !copied.pack.Head || copied.pack.ContractFrame == nil {
			t.Fatalf("premise: held=%d of 1 delivered=%d of 3, the copy is the next message %t and has the contract %t",
				sequence.receiveQueue.Len(), f.deliveredCount, copied.pack.Head, copied.pack.ContractFrame != nil)
		}

		others := NewTransferMemoryBudgetWithParent(receiveGapFreeTestRootByteCount, f.root)
		// leaves byteCount bytes to the receiver
		leave := func(byteCount ByteCount) {
			others.Release(others.UsedByteCount())
			if !others.TryReserve(f.root.Available() - byteCount) {
				t.Fatal("premise: the memory could not be taken")
			}
		}
		defer func() { others.Release(others.UsedByteCount()) }()
		held, cost := f.rx.UsedByteCount(), f.cost(copied)
		busy = true
		f.forward(lateAgain, f.receiverIn)
		synctest.Wait()
		leave(cost - 1)
		refusals := f.refusals()
		f.forward(copied, f.receiverIn)
		synctest.Wait()
		if f.refusals() != refusals+1 || !sequence.receiveMemoryPressurePending() {
			t.Fatalf("premise: %d refused, and the message asked for its room %t", f.refusals()-refusals, sequence.receiveMemoryPressurePending())
		}
		leave(cost)
		busy = false
		close(goOn)
		synctest.Wait()
		if kept := f.rx.UsedByteCount() - held; kept != cost || sequence.receiveQueue.Len() != 1 {
			t.Fatalf("%d bytes are kept for the next message, want %d, and %d are held", kept, cost, sequence.receiveQueue.Len())
		}

		leave(0)
		f.forward(f.naturalRetry(copied), f.receiverIn)
		f.acknowledge()
		if f.refusals() != refusals+1 || f.deliveredCount != 11 || f.rx.UsedByteCount() != 0 {
			t.Fatalf("the next copy: %d refused, %d of 11 delivered, %d bytes in use", f.refusals()-refusals-1, f.deliveredCount, f.rx.UsedByteCount())
		}
	})
}

// The room of a refused message is kept, nothing is held, and the receiver's worker
// sleeps. Once others give memory back, the room goes back too, with no message to wake
// the worker, and not only when a gap would have ended. For as long as memory stays
// short the room is kept, and the worker looks after it a few times a minute.
func TestReceiveReturnsTheRoomOfARefusedMessageOnceOthersFreeMemory(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		busy, goOn := false, make(chan struct{})
		looks := atomic.Int64{}
		f := newReceiveRootCutFixture(t, func(receive *ReceiveBufferSettings) {
			receive.receiveOwnerStageForTest = func(_ *ReceiveSequence, _ *decodedPackOwner, stage string) {
				if stage == "pack_released" && busy {
					<-goOn
				}
			}
			receive.afterDeadlineTimerArmForTest = func(receiveSequenceId) { looks.Add(1) }
		})
		sequence := f.receiveSequence()
		others := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, f.root)
		// leaves byteCount bytes to the receiver
		leave := func(byteCount ByteCount) {
			others.Release(others.UsedByteCount())
			if !others.TryReserve(f.root.Available() - byteCount) {
				t.Fatal("premise: the memory could not be taken")
			}
		}
		defer func() { others.Release(others.UsedByteCount()) }()

		before, next := f.send(1, 1), f.send(2, 8)
		cost := f.cost(next)
		busy = true
		f.forward(before, f.receiverIn)
		leave(cost - 1)
		f.forward(next, f.receiverIn)
		leave(cost)
		busy = false
		close(goOn)
		f.acknowledge()
		// the worker looks once more when what it delivered is released
		synctest.Wait()
		if f.refusals() != 1 || f.deliveredCount != 2 || sequence.receiveQueue.Len() != 0 || f.rx.UsedByteCount() != cost {
			t.Fatalf("premise: %d refused, %d of 2 delivered, %d held, %d bytes kept of %d",
				f.refusals(), f.deliveredCount, sequence.receiveQueue.Len(), f.rx.UsedByteCount(), cost)
		}

		leave(0)
		looks.Store(0)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if f.rx.UsedByteCount() != cost || 7 < looks.Load() {
			t.Fatalf("while memory is short %d bytes of %d are kept, and the worker looked %d times in 30 s", f.rx.UsedByteCount(), cost, looks.Load())
		}
		others.Release(others.UsedByteCount())
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if kept := f.rx.UsedByteCount(); kept != 0 {
			t.Fatalf("%d bytes are kept 6 s after others gave their memory back", kept)
		}
	})
}

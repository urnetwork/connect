package connect

import (
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
)

// A device that provides nothing, with a download whose message is missing. Others
// share its memory.
type contractRoomDevice struct {
	*receiveRootCutFixture
	others *TransferMemoryBudget
}

func newContractRoomDevice(t *testing.T) *contractRoomDevice {
	t.Helper()
	self := &contractRoomDevice{receiveRootCutFixture: newReceiveRootCutFixture(t)}
	self.others = NewTransferMemoryBudgetWithParent(self.root.TotalByteCount(), self.root)
	return self
}

// Leaves the device byteCount bytes until giveBack.
func (self *contractRoomDevice) leave(byteCount ByteCount) (giveBack func()) {
	self.t.Helper()
	taken := self.root.Available() - byteCount
	if !self.others.TryReserve(taken) {
		self.t.Fatal("the memory could not be taken")
	}
	giveBack = sync.OnceFunc(func() { self.others.Release(taken) })
	self.t.Cleanup(giveBack)
	return
}

// Loses a large message, and carries the small one behind it. Returns the lost one, and
// whether the small one was acknowledged.
func (self *contractRoomDevice) lose(slot int, byteCount ByteCount) (lost *windowRoundFrame, giveBack func(), acknowledged bool) {
	self.t.Helper()
	lost, later := self.send(slot, 8), self.send(slot+1, 1)
	self.drop(lost)
	giveBack = self.leave(byteCount)
	self.forward(later, self.receiverIn)
	self.acknowledge()
	held := self.receiveSequence().receiveQueue.GetByMessageId(RequireIdFromBytes(later.pack.MessageId))
	return lost, giveBack, held != nil && held.committed
}

// Whether the sender's next copy of the lost message is refused.
func (self *contractRoomDevice) refuses(lost *windowRoundFrame) bool {
	self.t.Helper()
	refusals := self.refusals()
	self.forward(self.naturalRetry(lost), self.receiverIn)
	self.acknowledge()
	return self.refusals() != refusals
}

func (self *contractRoomDevice) contractRoom() ByteCount {
	return self.receiveSequence().heldHeadRepair.reservedByteCount
}

// A message of a download is missing, and there is too little memory for it. Its first
// copy that is refused leaves the room for a contract sent again where it is, the next
// one takes what it lacks from there, and the one after that gets through. A later
// message that is refused in between changes nothing.
func TestReceiveDeviceTakesTheContractsRoomForItsMissingMessage(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, between := range []bool{false, true} {
		borrowedCount := 0
		for free := ByteCount(0); free <= kib(64); free += 2048 {
			t.Run(fmt.Sprintf("a later one between %t, %d free", between, free), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					assertMessagePoolOwnership(t)
					f := newContractRoomDevice(t)
					lost, _, acknowledged := f.lose(1, free)
					if !acknowledged {
						return
					}
					room := f.contractRoom()
					if !f.refuses(lost) {
						return
					}
					if left := f.contractRoom(); left != room {
						t.Errorf("the first refused copy left %d bytes for a contract sent again, want %d", left, room)
					}
					if between {
						refusals, later := f.refusals(), f.send(3, 8)
						f.forward(later, f.receiverIn)
						f.acknowledge()
						if f.refusals() == refusals {
							return
						}
					}
					if !f.refuses(lost) || f.contractRoom() == room {
						return
					}
					borrowedCount++
					if f.refuses(lost) || f.deliveredCount != 1+8+1 {
						t.Errorf("the missing message didn't get through with the contract's room, %d packets were delivered", f.deliveredCount)
					}
					if used := f.root.UsedByteCount(); f.root.TotalByteCount() < used {
						t.Errorf("%d bytes are in use of %d", used, f.root.TotalByteCount())
					}
				})
			})
		}
		if borrowedCount == 0 {
			t.Errorf("a later one between %t: the missing message never took the contract's room", between)
		}
	}
}

// The first refused copy of another message is a first one too: an earlier message that
// was refused and got through later doesn't count for it.
func TestReceiveDeviceKeepsTheContractsRoomAtEachMessagesFirstRefusal(t *testing.T) {
	GetMessagePoolAggregateStats()
	refusedCount := 0
	for free := ByteCount(0); free <= kib(64); free += 2048 {
		t.Run(fmt.Sprintf("%d free", free), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				f := newContractRoomDevice(t)
				lost, giveBack, acknowledged := f.lose(1, free)
				if !acknowledged || !f.refuses(lost) {
					return
				}
				giveBack()
				if f.refuses(lost) || f.deliveredCount != 1+8+1 {
					t.Fatalf("premise: the first message didn't get through with its memory back, %d packets were delivered", f.deliveredCount)
				}
				lost, _, acknowledged = f.lose(3, free)
				room := f.contractRoom()
				if !acknowledged || !f.refuses(lost) {
					return
				}
				refusedCount++
				if left := f.contractRoom(); left != room {
					t.Errorf("the first refused copy left %d bytes for a contract sent again, want %d", left, room)
				}
			})
		})
	}
	if refusedCount == 0 {
		t.Error("the second message was never refused")
	}
}

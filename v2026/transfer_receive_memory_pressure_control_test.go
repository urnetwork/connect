package connect

import (
	"slices"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A full root whose other owner gives back only what a test asks for, and a
// message the receiver misses. The announcement of a contract, or a TCP
// acknowledgement, takes no memory of the root while it is held.
type receiveControlFixture struct {
	*receiveRootCutFixture
	other *TransferMemoryBudget
}

func testReceiveControl(t *testing.T, run func(*receiveControlFixture)) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := &receiveControlFixture{receiveRootCutFixture: newReceiveRootCutFixture(t)}
		f.other = NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, f.root)
		if !f.other.TryReserve(receiveRootCutByteCount) {
			t.Fatal("premise: the root refused the other owner")
		}
		t.Cleanup(func() { f.other.Release(f.other.UsedByteCount()) })
		run(f)
	})
}

// So many packets were delivered in all, and nothing is held.
func (self *receiveControlFixture) requireDelivered(packetCount int) {
	self.t.Helper()
	if self.deliveredCount != packetCount || len(self.heldNumbers()) != 0 || self.root.UsedByteCount() != self.other.UsedByteCount() {
		self.t.Fatalf("%d of %d packets delivered, %v held, %d bytes of the root in use", self.deliveredCount, packetCount,
			self.heldNumbers(), self.root.UsedByteCount()-self.other.UsedByteCount())
	}
}

// The other owner gives byteCount back, and the message arrives and is held.
func (self *receiveControlFixture) hold(message *windowRoundFrame, byteCount ByteCount) {
	self.t.Helper()
	self.other.Release(byteCount)
	self.forward(message, self.receiverIn)
	if self.held(message) == nil {
		self.t.Fatalf("premise: message %d is not held", message.pack.SequenceNumber)
	}
}

func (self *receiveControlFixture) sendTcpAcknowledgement(slot int) *windowRoundFrame {
	self.t.Helper()
	packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(1000+8*slot), nil)
	return self.sendFrames(&protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider, Raw: true, MessageBytes: MessagePoolCopy(packet)})
}

func (self *receiveControlFixture) held(message *windowRoundFrame) *receiveItem {
	return self.receiveSequence().receiveQueue.GetBySequenceNumber(message.pack.SequenceNumber)
}

func (self *receiveControlFixture) heldNumbers() (numbers []uint64) {
	for _, item := range self.receiveSequence().receiveQueue.AscendingItems(nil) {
		numbers = append(numbers, item.sequenceNumber)
	}
	return numbers
}

// A download is about to change its contract while the memory is full. The receiver
// holds two of its messages, and above them the announcement of the next contract,
// which takes none of that memory. The next message arrives and finds no room. The
// later of the two gives way to it, so its next copy is delivered. Before the fix
// none below the announcement gave way: each copy was refused, and the download
// stood still until other owners gave memory back.
func TestReceiveNextMessageGetsRoomBelowAHeldContractAnnouncement(t *testing.T) {
	testReceiveControl(t, func(f *receiveControlFixture) {
		f.keepAnnouncement = true
		// the last four messages before the announcement, and those behind it
		messages, behind := []*windowRoundFrame{}, []*windowRoundFrame{}
		f.other.Release(receiveRootCutByteCount)
		for slot := 1; f.announcement == nil; slot++ {
			if slot == 1000 {
				t.Fatal("premise: the sender announced no contract")
			}
			messages = append(messages, f.send(slot, 8))
			if 5 < len(messages) {
				f.forward(messages[0], f.receiverIn)
				f.acknowledge()
				messages = messages[1:]
			}
		}
		for f.announcement.pack.SequenceNumber < messages[len(messages)-1].pack.SequenceNumber {
			behind = append(behind, messages[len(messages)-1])
			messages = messages[:len(messages)-1]
		}
		for 4 < len(messages) {
			f.forward(messages[0], f.receiverIn)
			f.acknowledge()
			messages = messages[1:]
		}
		next, missing, held, later := messages[0], messages[1], messages[2], messages[3]
		if f.root.UsedByteCount() != 0 || !f.other.TryReserve(receiveRootCutByteCount) {
			t.Fatalf("premise: %d bytes used before the other owner fills the root", f.root.UsedByteCount())
		}
		f.hold(held, f.cost(held))
		f.hold(later, f.cost(later))
		f.hold(f.announcement, 0)
		deliveredCount, refusals := f.deliveredCount, f.refusals()
		f.forward(next, f.receiverIn)
		if f.refusals() != refusals+1 || f.root.Available() != 0 {
			t.Fatalf("premise: the full root took the next message, %d bytes free", f.root.Available())
		}
		f.forward(f.naturalRetry(next), f.receiverIn)
		if delivered := f.deliveredCount - deliveredCount; delivered != 8 {
			t.Fatalf("the next message was refused %d times: %d of 8 packets delivered, %v held", f.refusals()-refusals, delivered, f.heldNumbers())
		}
		// the announcement came once, and still counts in its place
		f.forward(missing, f.receiverIn)
		f.acknowledge()
		f.forward(f.naturalRetry(later), f.receiverIn)
		f.acknowledge()
		for _, message := range behind {
			f.forward(message, f.receiverIn)
			f.acknowledge()
		}
		f.requireDelivered(deliveredCount + (4+len(behind))*8)
	})
}

// Which held messages give way to the next one, by their place: the latest first,
// as many as it needs. A TCP acknowledgement among them stays, and so does each one
// the sender was told of, with all below it. Where the others are too few, none
// gives way.
func TestReceiveHeldMessagesGiveWayAroundATcpAcknowledgement(t *testing.T) {
	type place struct {
		// 0: a TCP acknowledgement
		packetCount int
		// its sender is told of it when it arrives
		acknowledged bool
		missingBelow int
	}
	for _, test := range []struct {
		name   string
		places []place
		stay   []uint64
	}{
		{"it is the latest", []place{{8, false, 1}, {8, false, 0}, {0, false, 0}}, []uint64{4, 6}},
		{"it is between them", []place{{5, false, 1}, {0, false, 0}, {5, false, 0}}, []uint64{5}},
		{"one below was acknowledged", []place{{2, true, 1}, {2, false, 1}, {0, false, 0}}, []uint64{4, 6, 7}},
		{"they are too few", []place{{1, false, 1}, {1, false, 0}, {0, false, 0}}, []uint64{4, 5, 6}},
	} {
		testReceiveControl(t, func(f *receiveControlFixture) {
			next, slot := f.send(1, 8), 2
			for _, place := range test.places {
				for range place.missingBelow {
					f.drop(f.send(slot, 1))
					slot++
				}
				var message *windowRoundFrame
				byteCount := ByteCount(0)
				if place.packetCount == 0 {
					message = f.sendTcpAcknowledgement(slot)
				} else {
					message = f.send(slot, place.packetCount)
					byteCount = f.cost(message)
				}
				slot++
				if place.acknowledged {
					// also for the ones missing below it, and to repair the first
					byteCount = kib(64)
				}
				f.hold(message, byteCount)
				if room := f.root.Available(); room != 0 && !f.other.TryReserve(room) {
					t.Fatal("premise: the root refused the other owner")
				}
				if held := f.held(message); held.committed != place.acknowledged || held.noBudget != (place.packetCount == 0) {
					t.Fatalf("premise: %s: message %d: acknowledged %t, takes no memory %t", test.name, message.pack.SequenceNumber, held.committed, held.noBudget)
				}
			}
			refusals, usedByteCount := f.refusals(), f.root.UsedByteCount()
			f.forward(next, f.receiverIn)
			if f.refusals() != refusals+1 || usedByteCount < f.root.UsedByteCount() {
				t.Errorf("%s: %d refused, the use of the root rose by %d bytes", test.name, f.refusals()-refusals, f.root.UsedByteCount()-usedByteCount)
			}
			if stay := f.heldNumbers(); !slices.Equal(stay, test.stay) {
				t.Errorf("%s: messages %v are still held, not %v", test.name, stay, test.stay)
			}
		})
	}
}

// A message is held behind a missing one, and there is no room to promise that one
// its own, so the sender is not told of what is held. Two later messages arrive and
// pay for the promise, though a TCP acknowledgement is held above them. Before the
// fix they did not, and the missing message was refused when it came.
func TestReceiveHeldMessageIsAcknowledgedBelowATcpAcknowledgement(t *testing.T) {
	testReceiveControl(t, func(f *receiveControlFixture) {
		next, held := f.send(1, 8), f.send(2, 8)
		later := []*windowRoundFrame{f.send(3, 8), f.send(4, 8)}
		acknowledgement := f.sendTcpAcknowledgement(5)
		f.hold(held, f.cost(held))
		f.hold(acknowledgement, 0)
		f.hold(later[0], f.cost(later[0]))
		if f.held(held).committed {
			t.Fatal("premise: the full root promised the missing message its room")
		}
		f.other.Release(f.cost(later[1]))
		f.forward(later[1], f.receiverIn)
		if numbers := f.heldNumbers(); !slices.Equal(numbers, []uint64{held.pack.SequenceNumber, acknowledgement.pack.SequenceNumber}) || !f.held(held).committed {
			t.Fatalf("the sender was not told of the held message: %v held", numbers)
		}
		deliveredCount := f.deliveredCount
		f.forward(next, f.receiverIn)
		f.acknowledge()
		if delivered := f.deliveredCount - deliveredCount; delivered != 2*8 {
			t.Fatalf("the missing message was refused: %d of 16 packets delivered", delivered)
		}
		for _, message := range later {
			f.forward(f.naturalRetry(message), f.receiverIn)
			f.acknowledge()
		}
		f.requireDelivered(deliveredCount + 4*8 + 1)
	})
}

// Every arrangement of three held messages: data or a TCP acknowledgement, each told
// to the sender or not. Which ones go, by the pressure of the next message and by
// the promise to a missing one, against the rule written down once more: from the
// latest on, a control message not told of stays and is passed. Anything told of is
// passed for the next message, and ends the search for the promise. Where the data
// found is too little, all stay.
func TestReceiveWhichHeldMessagesGiveWay(t *testing.T) {
	const placeCount = 3
	dropped, none := 0, 0
	for _, nextPackets := range []int{2, 4, 7} {
		for code := range 1 << (2 * placeCount) {
			for _, promise := range []bool{false, true} {
				testReceiveControl(t, func(f *receiveControlFixture) {
					next := f.send(1, nextPackets)
					type place struct {
						number        uint64
						control, told bool
						cost          ByteCount
					}
					places := []place{}
					for index := range placeCount {
						kind := code >> (2 * index) & 3
						at := place{control: kind&1 != 0, told: kind&2 != 0}
						var message *windowRoundFrame
						if at.control {
							message = f.sendTcpAcknowledgement(2 + index)
						} else {
							message = f.send(2+index, 2)
							at.cost = f.cost(message)
						}
						f.hold(message, at.cost)
						at.number = message.pack.SequenceNumber
						if held := f.held(message); held.committed || held.noBudget != at.control || held.QueueByteCount() != at.cost {
							t.Fatalf("premise: message %d: told of %t, takes no memory %t, %d bytes", at.number, held.committed, held.noBudget, held.QueueByteCount())
						}
						places = append(places, at)
					}
					sequence := f.receiveSequence()
					items := sequence.receiveQueue.AscendingItems(nil)
					for index, at := range places {
						items[index].committed = at.told
					}
					if f.root.Available() != 0 || len(items) != placeCount {
						t.Fatalf("premise: %d bytes free, %d held", f.root.Available(), len(items))
					}
					first, need, credit := 0, f.cost(next), ByteCount(0)
					if promise {
						// the first is the one to be told of, the others may pay
						first = 1
						if limit, ok := sequence.receiveHeldHeadRepairLimit(items[0]); ok {
							need = addReceiveQueueByteCount(need, limit)
						}
					}
					stay, going, freed := []uint64{}, []uint64{}, ByteCount(0)
					for index := placeCount - 1; first <= index && freed < need; index-- {
						at := places[index]
						if at.told && promise {
							break
						}
						if !at.told && !at.control {
							going, freed = append(going, at.number), freed+at.cost
						}
					}
					if freed < need {
						going = nil
						none++
					}
					for _, at := range places {
						if !slices.Contains(going, at.number) {
							stay = append(stay, at.number)
						}
					}
					used := f.root.UsedByteCount()
					if promise {
						tail := items[1:]
						count := sequence.reclaimHeldTail(tail, items[0], f.cost(next), &credit)
						left := []uint64{places[0].number}
						for _, item := range tail[:len(tail)-count] {
							left = append(left, item.sequenceNumber)
						}
						if !slices.Equal(left, stay) || credit != freed && count != 0 {
							t.Errorf("promise, places %v: the list keeps %v, not %v; %d bytes freed, not %d", places, left, stay, credit, freed)
						}
						sequence.releaseHoldCredit(credit)
					} else {
						f.forward(next, f.receiverIn)
					}
					if used < f.root.UsedByteCount() {
						t.Errorf("places %v: the use of the root rose from %d to %d", places, used, f.root.UsedByteCount())
					}
					if held := f.heldNumbers(); !slices.Equal(held, stay) {
						t.Errorf("promise %t, next of %d packets, places %v: %v are held, not %v", promise, nextPackets, places, held, stay)
					}
					dropped += len(going)
				})
			}
		}
	}
	if dropped == 0 || none == 0 {
		t.Error("premise: nothing gave way, or always enough")
	}
}

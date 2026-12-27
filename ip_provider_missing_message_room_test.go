package connect

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A provider with limited receive memory. Its client, contracts, receive path
// and NAT are the real ones; the test carries every message to it and so chooses
// the order. The connection's own worker is parked and its queue holds the packets
// of one message, which is where they arrive.
type missingRoomFixture struct {
	*windowRoundFixture
	missingRoomConnection
	root       *TransferMemoryBudget
	others     *TransferMemoryBudget
	nat        *LocalUserNat
	opened     chan *TcpSequence
	frontRoom  ByteCount
	behindRoom ByteCount
	// the messages that were sent, and those of them without a packet
	sentCount  int
	smallCount int
}

// One TCP connection of the client, on a lane of its own.
type missingRoomConnection struct {
	path     *IpPath
	lane     uint32
	tcp      *TcpSequence
	payloads [][]byte
	front    *windowRoundFrame
	behind   *windowRoundFrame
}

// A message with packetCount of the connection's packets is lost on its way, and a
// small message follows it.
func newMissingRoomFixture(t *testing.T, packetCount int) *missingRoomFixture {
	t.Helper()
	return newMissingRoomFixtureUnder(t, packetCount, NewTransferMemoryBudget(mib(4)))
}

// The same with the limit root, which others can share.
func newMissingRoomFixtureUnder(t *testing.T, packetCount int, root *TransferMemoryBudget) *missingRoomFixture {
	t.Helper()
	self := openMissingRoomFixture(t, packetCount, root)
	self.lose(packetCount)
	return self
}

// The same before anything is lost: the connection is open.
func openMissingRoomFixture(t *testing.T, packetCount int, root *TransferMemoryBudget) *missingRoomFixture {
	t.Helper()
	self := &missingRoomFixture{
		root:   root,
		others: NewTransferMemoryBudgetWithParent(root.TotalByteCount(), root),
		opened: make(chan *TcpSequence, 1),
	}
	self.windowRoundFixture, _ = newPressureContractFixture(t, NewTransferMemoryBudgetWithParent(mib(1), root), false, time.Now().Add(time.Hour))
	self.receiver.settings.ReceiveBufferSettings.ReceiveQueueMaxByteCount = mib(1)

	natBudget := NewTransferMemoryBudgetWithParent(root.TotalByteCount()/2, root)
	natSettings := DefaultLocalUserNatSettingsWithBufferSize(packetCount)
	natSettings.Log, natSettings.MemoryBudget = NewNoopLogger(), natBudget
	natSettings.TcpBufferSettings.beforeSequenceRunWithStateForTest = func(sequence *TcpSequence) {
		self.opened <- sequence
		<-sequence.ctx.Done()
	}
	natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, context.Canceled },
	}
	self.nat = NewLocalUserNat(self.ctx, "room for the missing message", natSettings)
	providerSettings := DefaultRemoteUserNatProviderSettings()
	providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	provider := NewRemoteUserNatProvider(self.receiver, self.nat, providerSettings)
	t.Cleanup(func() {
		self.cancel()
		provider.Close()
		if err := self.nat.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})

	self.connect(0)
	if contract := self.receiveSequence().receiveContract; contract == nil || !contract.verifiedReceiveProofSet {
		t.Fatal("the provider has no signed contract")
	}
	return self
}

// Opens a connection on the lane and carries its first message, and makes it the
// one that the other calls are about.
func (self *missingRoomFixture) connect(lane uint32) {
	self.t.Helper()
	path := reliableDeliveryTestPath(4)
	path.SourcePort += int(lane)
	self.missingRoomConnection = missingRoomConnection{path: path, lane: lane}
	syn := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagSyn, 100, nil))
	if !self.nat.SendPacket(SourceId(self.sender.ClientId()), protocol.ProvideMode_Public, syn, 0) {
		MessagePoolReturn(syn)
		self.t.Fatal("the connection was not opened")
	}
	self.tcp = <-self.opened
	(<-self.tcp.sendItems).release()
	self.forward(self.offered(), self.receiverIn)
	self.answer()
}

// Sends a message with packetCount of the connection's packets, which is lost, and
// a small one behind it.
func (self *missingRoomFixture) lose(packetCount int) {
	self.t.Helper()
	self.loseBefore(packetCount)
}

// The same with behind as what the message behind it holds.
func (self *missingRoomFixture) loseBefore(packetCount int, behind ...*protocol.Frame) {
	self.t.Helper()
	self.loseAlone(packetCount)
	self.behind = self.offered(behind...)
	self.behindRoom = self.room(self.behind)
}

// The same with nothing behind it.
func (self *missingRoomFixture) loseAlone(packetCount int) {
	self.t.Helper()
	frames := []*protocol.Frame{}
	for i := range packetCount {
		payload := bytes.Repeat([]byte{byte(7 + i)}, 1240)
		self.payloads = append(self.payloads, payload)
		frames = append(frames, self.packet(101+uint32(i*len(payload)), payload))
	}
	self.front = self.offered(frames...)
	self.frontRoom = self.room(self.front)
	self.drop(self.front)
}

// A packet of the connection.
func (self *missingRoomFixture) packet(number uint32, payload []byte) *protocol.Frame {
	self.t.Helper()
	frame, err := ipPacketToProviderFrame(MessagePoolCopy(ipOosTcpPacketSequence(self.path, tcpFlagAck, number, payload)), DefaultProtocolVersion)
	if err != nil {
		self.t.Fatal(err)
	}
	return frame
}

// Sends one message, a small one without frames, and takes it from the wire. What
// opens the contract before it is carried over.
func (self *missingRoomFixture) offered(frames ...*protocol.Frame) *windowRoundFrame {
	self.t.Helper()
	if len(frames) == 0 {
		self.smallCount++
		frames = append(frames, RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "\x00"}))
	}
	if !self.sender.SendMultiWithTimeout(frames, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedCount++
		}
	}, time.Second, TransferKey{LogicalLane: self.lane}) {
		self.t.Fatal("the message was not sent")
	}
	self.sentCount++
	for {
		frame := self.take(self.senderOut)
		if frame.pack == nil {
			self.t.Fatal("the sender sent no message")
		}
		for _, content := range frame.pack.Frames {
			switch content.MessageType {
			case protocol.MessageType_TestSimpleMessage, protocol.MessageType_IpIpPacketToProvider:
				return frame
			}
		}
		self.forward(frame, self.receiverIn)
		self.answer()
	}
}

// What the provider knows of a message before it has room for it.
func (self *missingRoomFixture) scanned(frame *windowRoundFrame) receiveMemoryPackScan {
	self.t.Helper()
	scan, status := scanReceiveMemoryPack(frame.bytes,
		TransferPath{SourceId: self.sender.ClientId(), DestinationId: self.receiver.ClientId()})
	if status != receiveMemoryPackScanReady {
		self.t.Fatal("the receive memory doesn't admit such a message")
	}
	return scan
}

// The room a message takes at the provider, with what a packet's way on costs.
func (self *missingRoomFixture) room(frame *windowRoundFrame) ByteCount {
	self.t.Helper()
	item := &receiveItem{transferItem: transferItem{queueByteCount: self.scanned(frame).retainedByteCount}, ack: true}
	for _, content := range frame.pack.Frames {
		// a buffer of its own, as the provider has: this one may lie in the message's
		packet := MessagePoolCopy(content.MessageBytes)
		defer MessagePoolReturn(packet)
		item.frames = append(item.frames, &protocol.Frame{MessageType: content.MessageType, Raw: content.Raw, MessageBytes: packet})
	}
	if !self.receiveSequence().prepareReceiveDeliveryCredit(item) {
		self.t.Fatal("the message's room is not known")
	}
	return item.QueueByteCount()
}

// Leaves the receive path byteCount bytes, as others that share the memory do, until
// giveBack.
func (self *missingRoomFixture) leave(byteCount ByteCount) (giveBack func()) {
	self.t.Helper()
	taken := self.root.Available() - byteCount
	if !self.others.TryReserve(taken) {
		self.t.Fatal("the memory could not be taken")
	}
	giveBack = sync.OnceFunc(func() { self.others.Release(taken) })
	self.t.Cleanup(giveBack)
	return
}

// Gives the message a sequence expects next a budget of its own, as a device that
// provides has. The memory of all together stays the limit.
func (self *missingRoomFixture) withHeadRecovery() {
	receive := self.receiver.settings.ReceiveBufferSettings
	receive.ReceiveHeadRecoveryBudget = NewTransferMemoryBudgetWithParent(receive.ReceiveQueueBudget.TotalByteCount(), self.root)
}

// Lowers the memory's limit to byteCount bytes above what is used, as a device that
// comes near its own limit does.
func (self *missingRoomFixture) lower(byteCount ByteCount) {
	self.root.SetTotalByteCount(self.root.UsedByteCount() + byteCount)
}

// The provider forgets what it keeps of its lanes, which would answer for a message that was delivered before it started
// over.
func (self *missingRoomFixture) forgetLanes() {
	buffer := self.receiver.receiveBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for headKey := range buffer.laneSequences {
		buffer.forgetLaneSequencesWithLock(headKey)
	}
	clear(buffer.immediateHistories)
}

// Carries the provider's acknowledgements back. What it sends of its own stays.
func (self *missingRoomFixture) answer() {
	self.t.Helper()
	synctest.Wait()
	for len(self.receiverOut) != 0 {
		if frame := self.take(self.receiverOut); frame.ack != nil {
			self.forward(frame, self.senderIn)
		} else {
			self.drop(frame)
		}
	}
}

// Carries the sender's next copy of original, sent on its own timer.
func (self *missingRoomFixture) again(original *windowRoundFrame) {
	self.t.Helper()
	self.forward(self.naturalRetry(original), self.receiverIn)
	self.answer()
}

// Carries two copies of the missing message: the second one that is refused may borrow.
// Returns whether both were refused.
func (self *missingRoomFixture) refusedTwice() bool {
	self.t.Helper()
	for range 2 {
		self.again(self.front)
		if self.arrived() {
			return false
		}
	}
	return true
}

// Whether the connection has the message's packets.
func (self *missingRoomFixture) arrived() bool {
	self.t.Helper()
	for i, payload := range self.payloads {
		select {
		case item := <-self.tcp.sendItems:
			if !bytes.Equal(item.tcp.payload, payload) {
				self.t.Fatal("the connection got other bytes")
			}
			item.release()
			// with little memory the next one follows once this one went on
			synctest.Wait()
		default:
			if 0 < i {
				self.t.Fatalf("the connection got %d of %d packets", i, len(self.payloads))
			}
			return false
		}
	}
	return true
}

// Whether the message behind the packet is held and acknowledged.
func (self *missingRoomFixture) acknowledged() bool {
	item := self.receiveSequence().receiveQueue.GetByMessageId(RequireIdFromBytes(self.behind.pack.MessageId))
	return item != nil && item.committed
}

// The small message comes first and then the sender's copies of the packet, with
// more bytes free than the packet takes alone. Returns whether the small one was
// acknowledged before the packet came.
func testProviderTakesTheMissingPacket(t *testing.T, startOver bool, more func(*missingRoomFixture) ByteCount) (acknowledged bool) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newMissingRoomFixture(t, 1)
		if startOver {
			f.receiveSequence().Cancel()
			synctest.Wait()
		}
		f.leave(f.frontRoom + more(f))
		f.forward(f.behind, f.receiverIn)
		f.answer()
		acknowledged = f.acknowledged()
		f.complete(4)
	})
	return
}

// Carries copies of the missing message, at most maxCount, until the connection has
// it, and then what is still missing behind it.
func (self *missingRoomFixture) complete(maxCount int) {
	self.t.Helper()
	count := 1
	for self.again(self.front); !self.arrived(); self.again(self.front) {
		if count == maxCount {
			self.t.Fatalf("the packet was refused at %d copies, the message behind it acknowledged: %t", count, self.acknowledged())
		}
		count++
	}
	// the message behind it follows, from the hold or as another copy
	count = 0
	for self.answer(); self.ackedCount < 3; count++ {
		if count == max(2, maxCount) {
			self.t.Fatalf("the message behind the packet was refused at %d copies", count)
		}
		self.again(self.behind)
	}
	if self.deliveredCount != self.smallCount {
		self.t.Fatalf("%d messages were delivered beside the packets, want %d", self.deliveredCount, self.smallCount)
	}
}

// What a provider acknowledges ahead of a missing packet leaves the packet its
// room, whatever the memory has free: it takes the packet when it comes. The same
// holds for a sequence that started over, where the packet's number isn't the one
// it expects.
func TestProviderKeepsRoomForTheMissingPacket(t *testing.T) {
	for _, startOver := range []bool{false, true} {
		acknowledgedCount := 0
		for more := ByteCount(0); more <= kib(24); more += 512 {
			t.Run(fmt.Sprintf("started over %t with room for both and %d more", startOver, more), func(t *testing.T) {
				if testProviderTakesTheMissingPacket(t, startOver, func(f *missingRoomFixture) ByteCount { return f.behindRoom + more }) {
					acknowledgedCount++
				}
			})
		}
		if acknowledgedCount == 0 {
			t.Errorf("started over %t: the message behind the packet was never acknowledged first", startOver)
		}
	}
}

// A message with several packets is missing, and the small one behind it was
// acknowledged. With room for both the missing one is taken: the room that is kept for
// a contract sent again doesn't stay beside it. The same holds for a sequence that
// started over.
func TestProviderTakesALargeMissingMessageBeforeAnAcknowledgedOne(t *testing.T) {
	for _, startOver := range []bool{false, true} {
		for _, packetCount := range []int{3, 8} {
			acknowledgedCount := 0
			for more := ByteCount(2048); more <= kib(24); more += 1024 {
				t.Run(fmt.Sprintf("started over %t, %d packets with room for both and %d more", startOver, packetCount, more), func(t *testing.T) {
					assertMessagePoolOwnership(t)
					synctest.Test(t, func(t *testing.T) {
						f := newMissingRoomFixture(t, packetCount)
						f.withHeadRecovery()
						if startOver {
							f.receiveSequence().Cancel()
							synctest.Wait()
						}
						f.leave(f.frontRoom + f.behindRoom + more)
						f.forward(f.behind, f.receiverIn)
						f.answer()
						if f.acknowledged() {
							acknowledgedCount++
							f.complete(4)
						}
						if used, limit := f.root.UsedByteCount(), f.root.TotalByteCount(); limit < used {
							t.Errorf("%d bytes are in use, the limit is %d", used, limit)
						}
					})
				})
			}
			if acknowledgedCount == 0 {
				t.Errorf("started over %t, %d packets: the message behind was never acknowledged first", startOver, packetCount)
			}
		}
	}
}

// A message with eight packets is missing, the small one behind it was acknowledged,
// and one with three packets after that is only held. The missing one doesn't fit with
// both, and the held one gives way as far as the room kept for a contract sent again
// isn't enough. It comes again, and all are delivered.
func TestProviderTakesALargeMissingMessageBeforeAnAcknowledgedOneAndAHeldOne(t *testing.T) {
	for _, startOver := range []bool{false, true} {
		heldCount := 0
		for more := ByteCount(2048); more <= kib(24); more += 1024 {
			t.Run(fmt.Sprintf("started over %t with room for the missing and the small one and %d more", startOver, more), func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					f := newMissingRoomFixture(t, 8)
					f.withHeadRecovery()
					frames, payloads := []*protocol.Frame{}, [][]byte{}
					for i := range 3 {
						payloads = append(payloads, bytes.Repeat([]byte{byte(107 + i)}, 1240))
						frames = append(frames, f.packet(101+uint32((8+i)*1240), payloads[i]))
					}
					last := f.offered(frames...)
					if startOver {
						f.receiveSequence().Cancel()
						synctest.Wait()
					}
					f.leave(f.frontRoom + f.behindRoom + more)
					f.forward(f.behind, f.receiverIn)
					f.answer()
					f.forward(last, f.receiverIn)
					f.answer()
					held := f.receiveSequence().receiveQueue.GetByMessageId(RequireIdFromBytes(last.pack.MessageId))
					if !f.acknowledged() || held == nil || held.committed {
						return
					}
					heldCount++
					for count := 0; !f.arrived(); count++ {
						if count == 4 {
							t.Fatalf("the missing message was refused at %d copies", count)
						}
						f.again(f.front)
					}
					f.payloads = payloads
					for count := 0; !f.arrived(); count++ {
						if count == 4 {
							t.Fatalf("the message that gave way was refused at %d copies", count)
						}
						f.again(last)
					}
				})
			})
		}
		if heldCount == 0 {
			t.Errorf("started over %t: the last message was never only held", startOver)
		}
	}
}

// A large message was delivered, and the provider started over before its answer reached
// the client. The small one behind it is held and acknowledged, and a copy of the large
// one took the room that is kept for a contract sent again. Then the late answer comes,
// and the client sends the held one again with its contract: that is taken at once, also
// where the large one was delivered twice and a second one is what was answered late.
func TestProviderTakesARepeatedContractAfterALateAnswer(t *testing.T) {
	for _, twice := range []bool{false, true} {
		borrowedCount := 0
		for more := ByteCount(0); more <= kib(24); more += 512 {
			t.Run(fmt.Sprintf("delivered twice %t, with room for both and %d more", twice, more), func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					f := openMissingRoomFixture(t, 8, NewTransferMemoryBudget(mib(4)))
					f.withHeadRecovery()
					f.loseAlone(8)
					first := []*windowRoundFrame{f.naturalRetry(f.front)}
					if twice {
						first = append(first, f.offered())
					}
					f.behind = f.offered()
					f.behindRoom = f.room(f.behind)
					for _, frame := range first {
						f.forward(frame, f.receiverIn)
						synctest.Wait()
					}
					if !f.arrived() {
						t.Fatal("premise: the large message was not delivered")
					}
					f.receiveSequence().Cancel()
					synctest.Wait()
					f.forgetLanes()
					late := []*windowRoundFrame{}
					for len(f.receiverOut) != 0 {
						late = append(late, f.take(f.receiverOut))
					}

					giveBack := f.leave(f.frontRoom + f.behindRoom + more)
					f.forward(f.behind, f.receiverIn)
					f.answer()
					if !f.acknowledged() {
						return
					}
					if !f.refusedTwice() {
						return
					}
					room := f.receiver.settings.ReceiveBufferSettings.ReceiveHeadContractRepairByteCount
					borrowed := f.acknowledged() && f.receiveSequence().heldHeadRepair.reservedByteCount < room
					if twice {
						for count := 0; !f.arrived(); count++ {
							if count == 4 {
								t.Fatalf("the large message was refused at %d copies", count)
							}
							f.again(f.front)
						}
					}
					if !borrowed {
						return
					}
					borrowedCount++
					giveBack()
					f.leave(0)

					for _, frame := range late {
						if frame.ack != nil {
							f.forward(frame, f.senderIn)
						} else {
							f.drop(frame)
						}
					}
					synctest.Wait()
					for count := 0; f.ackedCount < f.sentCount; {
						retry := f.naturalRetry(f.behind)
						if !f.scanned(retry).head {
							// sent before the answer came
							f.drop(retry)
							continue
						}
						if count == 1 {
							t.Fatalf("the held message was refused with its contract at %d copies", count)
						}
						count++
						f.forward(retry, f.receiverIn)
						f.answer()
					}
					if used, limit := f.root.UsedByteCount(), f.root.TotalByteCount(); limit < used {
						t.Errorf("%d bytes are in use, the limit is %d", used, limit)
					}
				})
			})
		}
		if borrowedCount == 0 {
			t.Errorf("delivered twice %t: the large message never took the contract's room", twice)
		}
	}
}

// A large message is missing, and it is refused only for the moment, while others pass
// their messages on. It leaves the room for a contract sent again where it is, and takes
// no room that the others could use. Its next copy gets through once they are done.
func TestProviderKeepsTheContractsRoomWhileOthersPassTheirMessagesOn(t *testing.T) {
	refusedCount := 0
	for more := ByteCount(2048); more <= kib(24); more += 1024 {
		t.Run(fmt.Sprintf("with room for both and %d more", more), func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				f := newMissingRoomFixture(t, 8)
				f.withHeadRecovery()
				giveBack := f.leave(f.frontRoom + f.behindRoom + more)
				f.forward(f.behind, f.receiverIn)
				f.answer()
				if !f.acknowledged() {
					return
				}
				room := f.receiveSequence().heldHeadRepair.reservedByteCount
				f.again(f.front)
				if f.arrived() {
					return
				}
				refusedCount++
				if left := f.receiveSequence().heldHeadRepair.reservedByteCount; left != room {
					t.Errorf("%d bytes are left for a contract sent again, want %d", left, room)
				}
				giveBack()
				f.complete(1)
			})
		})
	}
	if refusedCount == 0 {
		t.Error("the large message was never refused")
	}
}

// A large message and a small one after it are missing, and what is behind both was
// acknowledged by a provider that started over. The large one was refused, and room is
// kept for it together with what is kept for the missing ones. The small one, which comes
// first then, leaves it that room.
func TestProviderKeepsTheRoomOfALargeMissingMessageFromAnotherMissingOne(t *testing.T) {
	keptCount := 0
	for more := ByteCount(0); more <= kib(24); more += 1024 {
		t.Run(fmt.Sprintf("with room for the large and the last one and %d more", more), func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				f := openMissingRoomFixture(t, 8, NewTransferMemoryBudget(mib(4)))
				f.withHeadRecovery()
				f.loseAlone(8)
				second := f.offered(f.packet(101+8*1240, bytes.Repeat([]byte{99}, 1240)))
				f.drop(second)
				f.behind = f.offered()
				f.behindRoom = f.room(f.behind)
				f.receiveSequence().Cancel()
				synctest.Wait()
				f.leave(f.frontRoom + f.behindRoom + more)
				f.forward(f.behind, f.receiverIn)
				f.answer()
				acknowledged := f.acknowledged()
				if !f.refusedTwice() || !acknowledged {
					return
				}
				keptCount++
				f.again(second)
				for count := 0; !f.arrived(); count++ {
					if count == 4 {
						t.Fatalf("the large message was refused at %d copies after the small one came", count)
					}
					f.again(f.front)
				}
			})
		})
	}
	if keptCount == 0 {
		t.Error("no room was ever kept for the large message")
	}
}

// What a provider holds and hasn't acknowledged gives way to the missing packet
// when the packet lacks a part of its room, also in a sequence that started over.
func TestProviderMakesRoomForTheMissingPacket(t *testing.T) {
	for _, startOver := range []bool{false, true} {
		for _, lacking := range []ByteCount{1, 512, 1024} {
			t.Run(fmt.Sprintf("started over %t and lacking %d", startOver, lacking), func(t *testing.T) {
				if testProviderTakesTheMissingPacket(t, startOver, func(f *missingRoomFixture) ByteCount { return f.behindRoom - lacking }) {
					t.Error("premise: the message behind the packet was acknowledged first")
				}
			})
		}
	}
}

// The message that everything held waits for passes a lowered limit, whether what
// is held was acknowledged or not: there it takes no room of the missing one, and it
// goes on once that came. The same holds for a sequence that started over, which
// doesn't expect the message's number.
func TestProviderTakesTheMissingMessagePastALoweredLimit(t *testing.T) {
	for _, startOver := range []bool{false, true} {
		for _, packetCount := range []int{1, 3, 8} {
			acknowledgedCount := map[bool]int{}
			for more := ByteCount(0); more <= kib(48); more += 1024 {
				t.Run(fmt.Sprintf("started over %t, %d packets with room for the small message and %d more", startOver, packetCount, more), func(t *testing.T) {
					assertMessagePoolOwnership(t)
					synctest.Test(t, func(t *testing.T) {
						f := newMissingRoomFixture(t, packetCount)
						f.withHeadRecovery()
						if startOver {
							f.receiveSequence().Cancel()
							synctest.Wait()
						}
						f.lower(f.behindRoom + more)
						f.forward(f.behind, f.receiverIn)
						f.answer()
						acknowledgedCount[f.acknowledged()]++
						f.complete(1)
					})
				})
			}
			if acknowledgedCount[true] == 0 || acknowledgedCount[false] == 0 {
				t.Errorf("started over %t, %d packets: the message behind was acknowledged %d times and only held %d times, want both", startOver, packetCount, acknowledgedCount[true], acknowledgedCount[false])
			}
		}
	}
}

// With its room kept there may be nothing else free. When the limit falls then, the
// missing message takes that room: it is what the room was kept for.
func TestProviderTakesTheMissingMessageFromItsKeptRoomPastALoweredLimit(t *testing.T) {
	for _, packetCount := range []int{1, 3, 8} {
		acknowledgedCount := 0
		for more := ByteCount(0); more <= kib(32); more += 1024 {
			t.Run(fmt.Sprintf("%d packets with room for both and %d more", packetCount, more), func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					f := newMissingRoomFixture(t, packetCount)
					f.withHeadRecovery()
					// the message behind also keeps what a repeated contract takes
					f.leave(f.frontRoom + f.behindRoom + f.receiver.settings.ReceiveBufferSettings.ReceiveHeadContractRepairByteCount + more)
					f.forward(f.behind, f.receiverIn)
					f.answer()
					if !f.acknowledged() {
						return
					}
					acknowledgedCount++
					f.lower(-f.root.UsedByteCount() / 2)
					f.complete(1)
				})
			})
		}
		if acknowledgedCount == 0 {
			t.Errorf("%d packets: the message behind was never acknowledged first", packetCount)
		}
	}
}

// The second connection acknowledges what it holds behind a missing message when a full
// message still fits beside the room it keeps, a repeated contract's included. With one
// byte less it doesn't. A limit that falls then refuses neither missing message.
func TestProviderKeepsRoomBesideAFullMessage(t *testing.T) {
	for _, packetCount := range []int{1, 3} {
		for _, startOver := range []bool{false, true} {
			for _, lacking := range []ByteCount{0, 1} {
				t.Run(fmt.Sprintf("%d packets, started over %t and lacking %d", packetCount, startOver, lacking), func(t *testing.T) {
					testProviderKeepsRoomBesideAFullMessage(t, packetCount, startOver, lacking)
				})
			}
		}
	}
}

func testProviderKeepsRoomBesideAFullMessage(t *testing.T, packetCount int, startOver bool, lacking ByteCount) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		root := NewTransferMemoryBudget(mib(8))
		first, second := newMissingRoomFixtureUnder(t, packetCount, root), newMissingRoomFixtureUnder(t, packetCount, root)
		fixtures := []*missingRoomFixture{first, second}
		for _, f := range fixtures {
			f.withHeadRecovery()
			if startOver {
				f.receiveSequence().Cancel()
				synctest.Wait()
			}
		}
		first.forward(first.behind, first.receiverIn)
		first.answer()
		// a sequence that started over takes all before it for missing
		missingCount := second.behind.pack.SequenceNumber - second.front.pack.SequenceNumber
		if startOver {
			missingCount = second.behind.pack.SequenceNumber
		}
		sequence := first.receiveSequence()
		room := second.behindRoom + sequence.wholePacketByteCount() + ByteCount(missingCount-1)*second.behindRoom +
			second.receiver.settings.ReceiveBufferSettings.ReceiveHeadContractRepairByteCount +
			sequence.packetsByteCount(receiveFullMessagePacketCount)
		giveBack := second.leave(room - lacking)
		second.forward(second.behind, second.receiverIn)
		second.answer()
		if !first.acknowledged() || second.acknowledged() != (lacking == 0) {
			t.Fatalf("the first connection's message was acknowledged %t and the second one's %t", first.acknowledged(), second.acknowledged())
		}
		if lacking == 0 {
			second.lower(-root.UsedByteCount() / 2)
		} else {
			giveBack()
		}
		passMissingMessages(t, fixtures, []missingRoomConnection{first.missingRoomConnection, second.missingRoomConnection})
	})
}

// Several connections each miss a message, which takes more than what is kept for it
// where it has many packets. With room for the largest of them beside what is held,
// all get theirs: while memory is short only one connection keeps room. The same holds
// for the connections of several clients, whose receive memory has a budget of its own
// each and one limit, where that budget is short and not the limit, and where the
// connections' small messages come at the same time.
func TestProviderKeepsRoomForOneMissingMessageAtATime(t *testing.T) {
	small := []int{1}
	for _, test := range []struct {
		// for each client the packets of its connections' missing messages
		clients [][]int
		// the first client's own budget is short
		own bool
		// each connection has the room for its missing message before any of them
		// has the room for a repeated contract
		together bool
		// the most room beside that for one missing message and those behind, or 24 KiB
		most ByteCount
	}{
		{clients: [][]int{{8, 8}}},
		{clients: [][]int{{8, 8}}, own: true},
		{clients: [][]int{{8}, {8}}},
		{clients: [][]int{{8}, {8}}, together: true},
		{clients: [][]int{{8}, {8}, {8}, {8}}, most: kib(64)},
		{clients: [][]int{{8}, {8}, {8}, {8}}, together: true, most: kib(64)},
		{clients: [][]int{{8}, {8}, {8}, {8}, {8}, {8}, {8}, {8}}},
		{clients: [][]int{{8}, small, small, small, small, small, small, small}},
		{clients: [][]int{slices.Repeat(small, 24), small, small, small, small, small, small, small}},
	} {
		for more := ByteCount(0); more <= max(test.most, kib(24)); more += 4096 {
			t.Run(fmt.Sprintf("%v own %t together %t with room for one and %d more", test.clients, test.own, test.together, more), func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					// each client's NAT also stands in the root
					root := NewTransferMemoryBudget(ByteCount(len(test.clients)) * mib(4))
					// the client of each connection
					fixtures, connections := []*missingRoomFixture{}, []missingRoomConnection{}
					for _, packetCounts := range test.clients {
						f := newMissingRoomFixtureUnder(t, packetCounts[0], root)
						for lane, packetCount := range packetCounts {
							if 0 < lane {
								f.connect(uint32(lane))
								f.lose(packetCount)
							}
							fixtures, connections = append(fixtures, f), append(connections, f.missingRoomConnection)
						}
					}
					first := fixtures[0]
					receive := first.receiver.settings.ReceiveBufferSettings
					room := first.frontRoom + ByteCount(len(connections))*first.behindRoom + receive.ReceiveHeadContractRepairByteCount + more
					if test.own {
						taken := receive.ReceiveQueueBudget.Available() - room
						if !receive.ReceiveQueueBudget.TryReserve(taken) {
							t.Fatal("the memory could not be taken")
						}
						defer receive.ReceiveQueueBudget.Release(taken)
					} else {
						first.leave(room)
					}
					goOn := make(chan struct{})
					if test.together {
						for _, f := range fixtures {
							f.receiver.settings.ReceiveBufferSettings.receiveOwnerStageForTest = func(_ *ReceiveSequence, _ *decodedPackOwner, stage string) {
								if stage == "held_promised" {
									<-goOn
								}
							}
						}
					}
					for i, f := range fixtures {
						f.forward(connections[i].behind, f.receiverIn)
						synctest.Wait()
					}
					close(goOn)
					for _, f := range fixtures {
						f.answer()
					}
					passMissingMessages(t, fixtures, connections)
				})
			})
		}
	}
}

// All sides go on by themselves until each message is delivered and acknowledged,
// with a few copies of each and before a gap ends by its time. Each connection has its
// client's fixture at its place.
func passMissingMessages(t *testing.T, fixtures []*missingRoomFixture, connections []missingRoomConnection) {
	t.Helper()
	arrived, copies := make([]bool, len(connections)), map[string]int{}
	done := func() bool {
		for _, f := range fixtures {
			if f.deliveredCount != f.smallCount || f.ackedCount != f.sentCount {
				return false
			}
		}
		return !slices.Contains(arrived, false)
	}
	gapTimeout := fixtures[0].receiver.settings.ReceiveBufferSettings.GapTimeout
	for start := time.Now(); !done(); {
		if gapTimeout <= time.Since(start) {
			t.Fatalf("the missing messages arrived %t in %v", arrived, gapTimeout)
		}
		for i, f := range fixtures {
			for synctest.Wait(); len(f.senderOut) != 0; {
				frame := f.take(f.senderOut)
				if frame.pack != nil {
					id := string(frame.pack.MessageId)
					if copies[id]++; 2+len(connections) < copies[id] {
						t.Fatalf("the missing messages arrived %t, and one was sent %d times", arrived, copies[id])
					}
				}
				f.forward(frame, f.receiverIn)
			}
			f.answer()
			f.missingRoomConnection = connections[i]
			arrived[i] = f.arrived() || arrived[i]
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A message is refused while no other connection keeps room, and asks only for what
// it takes decoded. Its worker is busy, and before that one looks at the request
// another client's connection comes to keep room. Both get their messages, with room
// for one beside what is held.
func TestProviderKeepsRoomForOneMissingMessageThatWasRefusedBefore(t *testing.T) {
	for _, packetCount := range []int{1, 3, 8} {
		for more := ByteCount(0); more <= kib(16); more += 4096 {
			t.Run(fmt.Sprintf("%d packets with room for one and %d more", packetCount, more), func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					root := NewTransferMemoryBudget(mib(8))
					first, second := newMissingRoomFixtureUnder(t, packetCount, root), newMissingRoomFixtureUnder(t, packetCount, root)
					receive := first.receiver.settings.ReceiveBufferSettings
					busy, goOn := true, make(chan struct{})
					receive.receiveOwnerStageForTest = func(_ *ReceiveSequence, _ *decodedPackOwner, stage string) {
						if stage == "pack_released" && busy {
							<-goOn
						}
					}
					// far less than the message takes decoded
					giveBack := first.leave(first.behindRoom + first.frontRoom/8)
					first.forward(first.behind, first.receiverIn)
					synctest.Wait()
					first.forward(first.naturalRetry(first.front), first.receiverIn)
					synctest.Wait()
					if !first.receiveSequence().receiveMemoryPressurePending() {
						t.Fatal("the missing message didn't ask for its room")
					}
					giveBack()
					first.leave(first.frontRoom + second.behindRoom + receive.ReceiveHeadContractRepairByteCount + more)
					second.forward(second.behind, second.receiverIn)
					second.answer()
					busy = false
					close(goOn)
					first.answer()
					passMissingMessages(t, []*missingRoomFixture{first, second},
						[]missingRoomConnection{first.missingRoomConnection, second.missingRoomConnection})
				})
			})
		}
	}
}

// Two clients' missing messages arrive at the same time, and both are decoded before
// either one has the room for its way on. Nothing comes behind them, so only what the
// first one keeps of its room shows the other that somebody waits. Both get theirs, with
// room for one of them.
func TestProviderKeepsRoomForOneOfTwoMissingMessages(t *testing.T) {
	for _, packetCount := range []int{3, 8} {
		for more := ByteCount(0); more <= kib(16); more += 4096 {
			t.Run(fmt.Sprintf("%d packets with room for one and %d more", packetCount, more), func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					root := NewTransferMemoryBudget(mib(8))
					first, second := openMissingRoomFixture(t, packetCount, root), openMissingRoomFixture(t, packetCount, root)
					fixtures := []*missingRoomFixture{first, second}
					for _, f := range fixtures {
						f.loseAlone(packetCount)
					}
					first.leave(first.frontRoom + more)
					goOn := make(chan struct{})
					for _, f := range fixtures {
						f.receiver.settings.ReceiveBufferSettings.receiveOwnerStageForTest = func(_ *ReceiveSequence, _ *decodedPackOwner, stage string) {
							if stage == "pack_released" {
								<-goOn
							}
						}
						f.forward(f.naturalRetry(f.front), f.receiverIn)
						synctest.Wait()
					}
					close(goOn)
					for _, f := range fixtures {
						f.answer()
					}
					passMissingMessages(t, fixtures, []missingRoomConnection{first.missingRoomConnection, second.missingRoomConnection})
				})
			})
		}
	}
}

// A provider that started over holds what comes behind a missing message without
// acknowledging it. With many connections that do so all get their messages, with room
// for one of them beside a held one.
func TestProviderHoldsOnlyWhatLeavesRoomForAMissingMessage(t *testing.T) {
	// The connections of each client. Their copies all come at the same time and each
	// round serves at least one, so more than these can take longer than a gap may last.
	for _, laneCounts := range [][]int{{1, 1, 1}, {3}, slices.Repeat([]int{1}, 6), {6}, {3, 3}} {
		for _, packetCount := range []int{1, 3} {
			connectionCount := 0
			for _, laneCount := range laneCounts {
				connectionCount += laneCount
			}
			for heldCount := 1; heldCount < connectionCount-1; heldCount++ {
				t.Run(fmt.Sprintf("%v connections, %d packets with room for one and %d held ones", laneCounts, packetCount, heldCount), func(t *testing.T) {
					assertMessagePoolOwnership(t)
					synctest.Test(t, func(t *testing.T) {
						root := NewTransferMemoryBudget(mib(4) * ByteCount(len(laneCounts)))
						fixtures, connections := []*missingRoomFixture{}, []missingRoomConnection{}
						for _, laneCount := range laneCounts {
							f := newMissingRoomFixtureUnder(t, packetCount, root)
							for lane := range laneCount {
								if 0 < lane {
									f.connect(uint32(lane))
									f.lose(packetCount)
								}
								fixtures, connections = append(fixtures, f), append(connections, f.missingRoomConnection)
							}
							for range laneCount {
								f.receiveSequence().Cancel()
								synctest.Wait()
							}
						}
						// the sender's next copy also has a contract
						first := fixtures[0]
						first.leave(first.frontRoom + 1024 + ByteCount(heldCount)*first.behindRoom)
						for i, f := range fixtures {
							f.forward(connections[i].behind, f.receiverIn)
							f.answer()
						}
						passMissingMessages(t, fixtures, connections)
					})
				})
			}
		}
	}
}

// A connection that holds something counts as one that waits for room, but not once its
// messages were delivered or it closed. The next one then holds what it likes again.
func TestProviderCountsOnlyWhatIsHeld(t *testing.T) {
	for _, closes := range []bool{false, true} {
		t.Run(fmt.Sprintf("closes %t", closes), func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				root := NewTransferMemoryBudget(mib(8))
				first, second := newMissingRoomFixtureUnder(t, 1, root), newMissingRoomFixtureUnder(t, 1, root)
				for i, f := range []*missingRoomFixture{first, second} {
					giveBack := f.leave(f.behindRoom)
					f.forward(f.behind, f.receiverIn)
					f.answer()
					if f.receiveSequence().receiveQueue.Len() != 1 || f.acknowledged() {
						t.Fatalf("connection %d doesn't hold the message, or it was acknowledged", i)
					}
					giveBack()
					if closes {
						f.receiveSequence().Cancel()
						synctest.Wait()
					} else {
						f.complete(1)
					}
				}
			})
		})
	}
}

// The second connection that holds something behind a missing message keeps it for as
// long as a full message still fits beside it, although it can't acknowledge it. With
// one byte less it goes, and comes again. The first one keeps its own in any case. A
// limit that falls then refuses none of their messages.
func TestProviderHoldsWhatLeavesRoomForAFullMessage(t *testing.T) {
	for _, startOver := range []bool{false, true} {
		for row := range 4 {
			lacking, falls := ByteCount(row%2), 2 <= row
			t.Run(fmt.Sprintf("started over %t and lacking %d, the limit falls %t", startOver, lacking, falls), func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					root := NewTransferMemoryBudget(mib(8))
					first, second := newMissingRoomFixtureUnder(t, 1, root), newMissingRoomFixtureUnder(t, 1, root)
					first.withHeadRecovery()
					second.withHeadRecovery()
					fixtures := []*missingRoomFixture{first, second}
					full := first.receiveSequence().packetsByteCount(receiveFullMessagePacketCount) +
						first.receiver.settings.ReceiveBufferSettings.ReceiveHeadContractRepairByteCount
					for i, f := range fixtures {
						if startOver {
							f.receiveSequence().Cancel()
							synctest.Wait()
						}
						room := f.behindRoom
						if 0 < i {
							room += full - lacking
						}
						giveBack := f.leave(room)
						f.forward(f.behind, f.receiverIn)
						f.answer()
						giveBack()
						if f.acknowledged() {
							t.Fatalf("premise: the message of connection %d was acknowledged", i)
						}
						stays, goes := f.receiveSequence().receiveQueue.Len(), f.receiver.receiveQueueTentativeEvictionCount.Load()
						if want := i == 0 || lacking == 0; (stays == 1) != want || (goes == 0) != want {
							t.Errorf("connection %d holds %d messages, and %d gave way", i, stays, goes)
						}
					}
					if falls {
						second.lower(-root.UsedByteCount() / 2)
					}
					passMissingMessages(t, fixtures, []missingRoomConnection{first.missingRoomConnection, second.missingRoomConnection})
				})
			})
		}
	}
}

// The memory's limit falls only after what was held gave way to the missing message.
// Nothing is held then, and both have to come: the message, and what gave way, which
// can be the connection's next packet. That holds as well when others go on using
// more than the limit.
func TestProviderTakesTheMissingMessageWhenTheLimitFallsLater(t *testing.T) {
	// with more packets missing, there is enough free to acknowledge the message behind
	for _, packetCount := range []int{1, 3} {
		for _, packetBehind := range []bool{false, true} {
			for _, othersStay := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d packets, a packet behind %t, others stay %t", packetCount, packetBehind, othersStay), func(t *testing.T) {
					assertMessagePoolOwnership(t)
					synctest.Test(t, func(t *testing.T) {
						f := openMissingRoomFixture(t, packetCount, NewTransferMemoryBudget(mib(4)))
						last := []byte("the next packet")
						if packetBehind {
							f.loseBefore(packetCount, f.packet(101+uint32(packetCount*1240), last))
						} else {
							f.lose(packetCount)
						}
						f.withHeadRecovery()
						giveBack := f.leave(f.frontRoom + f.behindRoom - 512)
						f.forward(f.behind, f.receiverIn)
						f.again(f.front)
						if f.arrived() || f.receiveSequence().receiveQueue.Len() != 0 {
							t.Fatal("the message behind didn't give way for the missing one's room")
						}
						if !othersStay {
							giveBack()
						}
						f.lower(-f.root.UsedByteCount() / 2)
						f.complete(1)
						if packetBehind {
							if f.payloads = [][]byte{last}; !f.arrived() {
								t.Error("the packet behind the message is missing")
							}
						}
					})
				})
			}
		}
	}
}

// The room that is kept for a missing message goes back after as long as a gap may
// last, also with nothing held behind it.
func TestProviderReturnsTheRoomOfAMissingMessage(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newMissingRoomFixture(t, 1)
		receive := f.receiver.settings.ReceiveBufferSettings
		used := receive.ReceiveQueueBudget.UsedByteCount()
		f.leave(f.frontRoom + f.behindRoom - 512)
		f.forward(f.behind, f.receiverIn)
		since := time.Now()
		f.again(f.front)
		if f.arrived() || f.receiveSequence().receiveQueue.Len() != 0 || receive.ReceiveQueueBudget.UsedByteCount() <= used {
			t.Fatal("the message behind didn't give way for the missing one's room")
		}
		time.Sleep(time.Until(since.Add(receive.GapTimeout - time.Millisecond)))
		synctest.Wait()
		if receive.ReceiveQueueBudget.UsedByteCount() <= used {
			t.Error("the room went back before the gap's time was over")
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if kept := receive.ReceiveQueueBudget.UsedByteCount() - used; kept != 0 {
			t.Errorf("%d bytes are kept past the gap's time", kept)
		}
	})
}

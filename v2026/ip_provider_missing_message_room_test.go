package connect

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A provider with limited receive memory. Its client, contracts, receive path
// and NAT are the real ones; the test carries every message to it and so chooses
// the order. The connection's own worker is parked and its queue holds the packets
// of one message, which is where they arrive.
type missingRoomFixture struct {
	*windowRoundFixture
	root       *TransferMemoryBudget
	tcp        *TcpSequence
	payloads   [][]byte
	front      *windowRoundFrame
	behind     *windowRoundFrame
	frontRoom  ByteCount
	behindRoom ByteCount
}

// A message with packetCount of the connection's packets is lost on its way, and a
// small message follows it.
func newMissingRoomFixture(t *testing.T, packetCount int) *missingRoomFixture {
	t.Helper()
	root := NewTransferMemoryBudget(mib(4))
	self := &missingRoomFixture{root: root}
	for i := range packetCount {
		self.payloads = append(self.payloads, bytes.Repeat([]byte{byte(7 + i)}, 1240))
	}
	self.windowRoundFixture, _ = newPressureContractFixture(t, NewTransferMemoryBudgetWithParent(mib(1), root), false, time.Now().Add(time.Hour))
	self.receiver.settings.ReceiveBufferSettings.ReceiveQueueMaxByteCount = mib(1)

	natBudget := NewTransferMemoryBudgetWithParent(mib(2), root)
	natSettings := DefaultLocalUserNatSettingsWithBufferSize(packetCount)
	natSettings.Log, natSettings.MemoryBudget = NewNoopLogger(), natBudget
	opened := make(chan *TcpSequence, 1)
	natSettings.TcpBufferSettings.beforeSequenceRunWithStateForTest = func(sequence *TcpSequence) {
		opened <- sequence
		<-sequence.ctx.Done()
	}
	natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, context.Canceled },
	}
	nat := NewLocalUserNat(self.ctx, "room for the missing message", natSettings)
	providerSettings := DefaultRemoteUserNatProviderSettings()
	providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	provider := NewRemoteUserNatProvider(self.receiver, nat, providerSettings)
	t.Cleanup(func() {
		self.cancel()
		provider.Close()
		if err := nat.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})

	path := reliableDeliveryTestPath(4)
	syn := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagSyn, 100, nil))
	if !nat.SendPacket(SourceId(self.sender.ClientId()), protocol.ProvideMode_Public, syn, 0) {
		MessagePoolReturn(syn)
		t.Fatal("the connection was not opened")
	}
	self.tcp = <-opened
	(<-self.tcp.sendItems).release()

	self.forward(self.offered(), self.receiverIn)
	self.answer()
	if contract := self.receiveSequence().receiveContract; contract == nil || !contract.verifiedReceiveProofSet {
		t.Fatal("the provider has no signed contract")
	}
	frames, number := []*protocol.Frame{}, uint32(101)
	for _, payload := range self.payloads {
		frame, err := ipPacketToProviderFrame(MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, number, payload)), DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		frames, number = append(frames, frame), number+uint32(len(payload))
	}
	self.front = self.offered(frames...)
	self.behind = self.offered()
	self.frontRoom, self.behindRoom = self.room(self.front), self.room(self.behind)
	self.drop(self.front)
	return self
}

// Sends one message, a small one without frames, and takes it from the wire. What
// opens the contract before it is carried over.
func (self *missingRoomFixture) offered(frames ...*protocol.Frame) *windowRoundFrame {
	self.t.Helper()
	if len(frames) == 0 {
		if admitted, err := self.send(1); !admitted {
			self.t.Fatal(err)
		}
	} else if !self.sender.SendMultiWithTimeout(frames, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedCount++
		}
	}, time.Second) {
		self.t.Fatal("the message was not sent")
	}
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
	item := &receiveItem{transferItem: transferItem{queueByteCount: self.scanned(frame).retainedByteCount}, ack: true, frames: frame.pack.Frames}
	if !self.receiveSequence().prepareReceiveDeliveryCredit(item) {
		self.t.Fatal("the message's room is not known")
	}
	return item.QueueByteCount()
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
	for self.answer(); self.ackedCount < 3; {
		self.again(self.behind)
	}
	if self.deliveredCount != 2 {
		self.t.Fatalf("%d messages were delivered beside the packet, want 2", self.deliveredCount)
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

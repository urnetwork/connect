// A worker that replaces one that ended goes on at the delivered floor its
// immediate receipts kept, but it holds no contract. The Pack at that floor is
// often one the sender wrote as no head: an immediate one names its contract, any
// other names none, and neither brings it. The replacement must ask for the proof, never deliver without it, and
// never end over it.
package connect

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// One signed stream whose provider can refuse a TCP packet, as a provider that
// cannot take a flow's packet does: the refusal ends the receive worker, so the
// sender's retry meets a replacement.
type replacementContractFixture struct {
	*windowRoundFixture
	log       *receiveGapTestLogger
	refuseTcp bool
	// Claims the provider has taken and not settled, while keepClaims is set.
	keepClaims bool
	claims     []*receiveDeliveryClaim
	// Messages and packets the provider has taken, and packets acknowledged.
	messageCount int
	tcpCount     int
	tcpAcked     int
	nextTcp      uint32
}

func newReplacementContractFixture(t *testing.T) *replacementContractFixture {
	t.Helper()
	fixture, log := newHeldHeadContractFixture(t, nil)
	self := &replacementContractFixture{windowRoundFixture: fixture, log: log, nextTcp: 500000}
	fixture.receiver.reliableProviderIngress.Store(true)
	fixture.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
		for _, frame := range frames {
			if frame.MessageType == protocol.MessageType_TestSimpleMessage {
				self.messageCount++
				continue
			}
			if frame.MessageType != protocol.MessageType_IpIpPacketToProvider || self.refuseTcp {
				continue
			}
			// An immediate Pack's receipt is taken only for a provider's own packets.
			receipt := peer.deliveryReceipt()
			if receipt == nil {
				t.Error("an admitted TCP packet offered no receipt")
				continue
			}
			claim := receipt.hold()
			self.tcpCount++
			if self.keepClaims {
				self.claims = append(self.claims, claim)
			} else {
				claim.complete(true)
			}
		}
	})
	return self
}

// Sends one TCP packet as the apps' tunnels do, a pure acknowledgement as an
// immediate Pack, which is delivered ahead of a gap.
func (self *replacementContractFixture) writeTcp(immediate bool) *windowRoundFrame {
	self.t.Helper()
	packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, self.nextTcp, nil))
	self.nextTcp++
	frame, err := ipPacketToProviderFrame(packet, 2)
	if err != nil {
		MessagePoolReturn(packet)
		self.t.Fatal(err)
	}
	options := []any{NoBudget()}
	if immediate {
		options = append(options, DeliverImmediately())
	}
	accepted, err := self.sender.SendWithTimeoutDetailed(frame, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.tcpAcked++
		}
	}, time.Second, options...)
	if !accepted || err != nil {
		MessagePoolReturn(packet)
		self.t.Fatalf("packet send: accepted=%t error=%v", accepted, err)
	}
	wire := self.take(self.senderOut)
	if wire.pack == nil || wire.pack.DeliverImmediately != immediate {
		self.t.Fatal("the packet did not go out as the Pack it was sent as")
	}
	return wire
}

// A further copy of a captured write, as a second route or a resend brings it.
func (self *replacementContractFixture) copyOf(frame *windowRoundFrame) *windowRoundFrame {
	self.t.Helper()
	if frame.bytes == nil {
		self.t.Fatal("the write to copy was already handed on")
	}
	copied := &windowRoundFrame{bytes: MessagePoolCopy(frame.bytes), pack: frame.pack}
	self.heldFrames = append(self.heldFrames, copied)
	return copied
}

// The opening: the contract, one message and one immediate packet are delivered
// and acknowledged, so the immediate history of the sequence exists.
func (self *replacementContractFixture) open() {
	self.t.Helper()
	self.forward(writeHeldHeadContractData(self.t, self.windowRoundFixture), self.receiverIn)
	self.acknowledge()
	self.forward(self.writeTcp(true), self.receiverIn)
	self.acknowledge()
	if self.receiveSequence().immediateHistory == nil || self.tcpCount != 1 || self.tcpAcked != 1 {
		self.t.Fatal("the opening left no immediate history")
	}
}

// Hands the sender every acknowledgement and the receiver every Pack until both
// are quiet, with no time passed: a recovery that needs the resend timer fails.
func (self *replacementContractFixture) settle() {
	self.t.Helper()
	for range 32 {
		self.acknowledge()
		if len(self.senderOut) == 0 {
			return
		}
		for len(self.senderOut) != 0 {
			self.forward(self.take(self.senderOut), self.receiverIn)
		}
	}
	self.t.Fatal("sender and receiver did not come to rest")
}

func (self *replacementContractFixture) requireNoContractError() {
	self.t.Helper()
	for _, message := range self.log.messages() {
		if strings.Contains(message, "no contract") || strings.Contains(message, "No contract") {
			self.t.Fatalf("the replacement ended over its predecessor's contract: %s", message)
		}
	}
}

func TestReplacementAtItsFloorAsksForTheContractItsPredecessorHeld(t *testing.T) {
	// the pool's own worker starts outside the bubble
	GetMessagePoolAggregateStats()
	for _, immediate := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newReplacementContractFixture(t)
			fixture.open()
			// The sender has written both before it hears of either, so the
			// second is no head and brings no contract.
			predecessor := writeHeldHeadContractData(t, fixture.windowRoundFixture)
			refused := fixture.writeTcp(immediate)
			if refused.pack.Head || refused.pack.ContractFrame != nil || (refused.pack.ContractId != nil) != immediate {
				t.Fatalf("immediate=%t: the second write is not the non-head this test is about", immediate)
			}
			again := fixture.copyOf(refused)
			fixture.forward(predecessor, fixture.receiverIn)
			old := fixture.receiveSequence()
			fixture.refuseTcp = true
			fixture.forward(refused, fixture.receiverIn)
			<-old.done
			fixture.refuseTcp = false

			fixture.forward(again, fixture.receiverIn)
			fixture.requireNoContractError()
			replacement := fixture.receiveSequence()
			if replacement == old || replacement.nextSequenceNumber != refused.pack.SequenceNumber {
				t.Fatalf("immediate=%t: no replacement took over at the delivered floor", immediate)
			}
			if replacement.receiveContract != nil || fixture.tcpCount != 1 {
				t.Fatalf("immediate=%t: the Pack was delivered with no contract verified", immediate)
			}
			fixture.settle()
			if fixture.receiveSequence() != replacement || replacement.receiveContract == nil {
				t.Fatalf("immediate=%t: the replacement did not get its contract", immediate)
			}
			fixture.requireSettled()
		})
	}
}

// The floor can also reach a Pack the replacement already holds: an immediate
// packet its predecessor handed on is settled only after that predecessor ended,
// and the message behind it waits in the replacement's queue.
func TestReplacementAsksForTheContractOfAPackItHolds(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		fixture := newReplacementContractFixture(t)
		fixture.open()
		fixture.keepClaims = true
		pending := fixture.writeTcp(true)
		message := writeHeldHeadContractData(t, fixture.windowRoundFixture)
		again := fixture.copyOf(message)
		if message.pack.Head || message.pack.ContractFrame != nil || message.pack.ContractId != nil {
			t.Fatal("the message carries contract authority")
		}
		fixture.forward(pending, fixture.receiverIn)
		old := fixture.receiveSequence()
		old.Cancel()
		<-old.done
		fixture.forward(message, fixture.receiverIn)
		replacement := fixture.receiveSequence()
		if replacement == old || len(fixture.claims) != 1 ||
			replacement.receiveQueue.GetBySequenceNumber(message.pack.SequenceNumber) == nil {
			t.Fatal("the replacement does not hold the message behind the unsettled packet")
		}
		fixture.claims[0].complete(true)
		fixture.keepClaims = false
		// any arrival has the replacement look at its queue again
		fixture.forward(again, fixture.receiverIn)
		fixture.requireNoContractError()
		if fixture.messageCount != 1 {
			t.Fatal("the held message was delivered with no contract verified")
		}
		fixture.settle()
		if fixture.receiveSequence() != replacement || replacement.receiveContract == nil {
			t.Fatal("the replacement did not get its contract")
		}
		fixture.requireSettled()
	})
}

// Each fixture sends two messages and two packets: all are delivered once, and
// the sender has heard so.
func (self *replacementContractFixture) requireSettled() {
	self.t.Helper()
	if self.messageCount != 2 || self.tcpCount != 2 || self.tcpAcked != 2 {
		self.t.Fatalf("delivered %d messages and %d packets, %d of them acknowledged",
			self.messageCount, self.tcpCount, self.tcpAcked)
	}
	if sequence := self.sequence(); len(sequence.sendItems) != 0 {
		self.t.Fatalf("%d writes are still unacknowledged", len(sequence.sendItems))
	}
	self.requireNoContractError()
}

// What a receiver delivers early, while an older message is still open, is
// confirmed all the same, each message by itself, and a confirmation the wire
// lost is given again.
package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const openMessageAckInterval = 10 * time.Millisecond

// The fixture's receiver has one message open, ahead of everything the test
// sends next, and gathers its confirmations for an interval as by default.
func newOpenMessageFixture(t *testing.T) *immediateFullFixture {
	t.Helper()
	fixture := newImmediateFullFixture(t, func(receive *ReceiveBufferSettings) {
		receive.AckCompressTimeout = openMessageAckInterval
	})
	fixture.toProvider = true
	t.Cleanup(func() {
		// a test that failed leaves its message open
		for _, claim := range fixture.claims {
			claim.complete(false)
		}
	})
	fixture.sendOpenMessage()
	return fixture
}

// Sends a connect, whose delivery stays open: the test holds its claim.
func (self *immediateFullFixture) sendOpenMessage() {
	self.t.Helper()
	index := self.controls
	self.controls++
	self.keepOpen[index] = true
	packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagSyn, uint32(immediateFullFirstTcpSequence+index), nil))
	frame, err := ipPacketToProviderFrame(packet, 2)
	if err != nil || immediateIpAckFrames([]*protocol.Frame{frame}) {
		self.t.Fatalf("the connect is not an ordinary message: %v", err)
	}
	accepted, err := self.sender.SendWithTimeoutDetailed(frame, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.completions[index]++
		} else {
			self.failures[index] = err
		}
	}, time.Second, NoBudget())
	if !accepted || err != nil {
		MessagePoolReturn(packet)
		self.t.Fatalf("the connect was not accepted: %v", err)
	}
	wire := self.takePack(self.nextNumber)
	self.nextNumber++
	self.forward(wire, self.receiverIn)
	if len(self.claims) != 1 || self.receiveSequence().nextSequenceNumber != self.nextNumber || len(self.receiverOut) != 0 {
		self.t.Fatalf("the connect is not open at the receiver: %d claims, next %d of %d, %d confirmations", len(self.claims),
			self.receiveSequence().nextSequenceNumber, self.nextNumber, len(self.receiverOut))
	}
}

// Lets the receiver's interval end, and carries what it confirms to the sender.
func (self *immediateFullFixture) confirmAfterInterval() {
	self.t.Helper()
	time.Sleep(openMessageAckInterval)
	self.forwardAcks()
}

// Ends the open delivery, and checks that everything was delivered and
// confirmed once.
func (self *immediateFullFixture) closeOpenMessage() {
	self.t.Helper()
	self.claims[0].complete(true)
	self.claims = nil
	self.confirmAfterInterval()
	self.assertAllOnce()
	if self.receiver.ReceiveStats().ReceiveImmediateInOrderCount != 0 {
		self.t.Error("a control was not delivered early")
	}
}

// Two acknowledgements of a download reach the exit within one interval of its
// confirmations. Both are confirmed, so the sender has its place for the next
// one back while the message ahead of them is open. Before, the second one took
// the first one's confirmation away.
func TestImmediateMessagesOfOneIntervalAreEachConfirmedBehindAnOpenMessage(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newOpenMessageFixture(t)
		sequence := fixture.sequence()
		for round := range 2 * sequence.immediateSendLimit {
			fixture.forward(fixture.control(), fixture.receiverIn)
			fixture.forward(fixture.control(), fixture.receiverIn)
			fixture.confirmAfterInterval()
			if sequence.immediateSendCount != 0 {
				t.Fatalf("%d of %d acknowledgements are without an answer after round %d, want none", sequence.immediateSendCount, fixture.controls-1, round+1)
			}
		}
		fixture.closeOpenMessage()
	})
}

// The wire loses the confirmation of an acknowledgement behind an open message.
// The sender's copy of it is answered with that confirmation, not with the
// cumulative one of long ago.
func TestImmediateMessageBehindAnOpenMessageIsConfirmedAgain(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newOpenMessageFixture(t)
		sequence := fixture.sequence()
		lost := fixture.control()
		fixture.forwardCopy(lost)
		time.Sleep(openMessageAckInterval)
		for _, ack := range fixture.takeAcknowledgements() {
			fixture.drop(ack)
		}
		// others follow it, so it is in the middle of what was delivered early
		for range 3 {
			fixture.forward(fixture.control(), fixture.receiverIn)
			fixture.confirmAfterInterval()
		}
		if sequence.immediateSendCount != 1 {
			t.Fatalf("%d acknowledgements are without an answer, want the one whose confirmation was lost", sequence.immediateSendCount)
		}
		fixture.forwardCopy(lost)
		fixture.confirmAfterInterval()
		if sequence.immediateSendCount != 0 {
			t.Fatal("the copy of a delivered acknowledgement got no confirmation of its own")
		}
		fixture.closeOpenMessage()
	})
}

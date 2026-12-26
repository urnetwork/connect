package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// A kind of message that this version doesn't know.
const receiveRootCutUnknownKind = protocol.MessageType(999)

// A sender without a contract, the platform or a client, and what the receiver's
// application gets from it, by kind.
type receiveRootCutPlatformFixture struct {
	*receiveRootCutFixture
	kinds []protocol.MessageType
}

func newReceiveRootCutPlatformFixture(t *testing.T, platform bool) *receiveRootCutPlatformFixture {
	t.Helper()
	self := &receiveRootCutPlatformFixture{receiveRootCutFixture: &receiveRootCutFixture{root: NewTransferMemoryBudget(receiveRootCutByteCount)}}
	self.head = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, self.root)
	configure := func(receive *ReceiveBufferSettings) {
		receive.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, self.root)
		receive.ReceiveHeadRecoveryBudget = self.head
		receive.ReceiveQueueRetainedByteAccounting = true
	}
	if platform {
		self.windowRoundFixture = newWindowRoundFixtureFromPlatform(t, configure)
	} else {
		self.windowRoundFixture = newWindowRoundFixture(t, nil, configure)
	}
	if (self.sender.ClientId() == ControlId) != platform {
		t.Fatal("premise: the sender is not the one asked for")
	}
	self.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			self.kinds = append(self.kinds, frame.MessageType)
		}
	})
	return self
}

func (self *receiveRootCutPlatformFixture) sendFrame(frame *protocol.Frame) *windowRoundFrame {
	self.t.Helper()
	if !self.sender.SendWithTimeout(frame, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedCount++
		}
	}, time.Second) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatal("the sender refused a message")
	}
	return self.take(self.senderOut)
}

func (self *receiveRootCutPlatformFixture) sendMessage(message proto.Message) *windowRoundFrame {
	self.t.Helper()
	return self.sendFrame(RequireToFrameWithDefaultProtocolVersion(message))
}

func (self *receiveRootCutPlatformFixture) sendUnknown() *windowRoundFrame {
	self.t.Helper()
	return self.sendFrame(&protocol.Frame{MessageType: receiveRootCutUnknownKind, MessageBytes: MessagePoolCopy([]byte{0xff})})
}

// The platform sends a kind of message that this version doesn't know, and then a
// peer list and a close, on a lane in use and on a new one. The lane has no
// contract. While other owners kept a cut root full, the unknown message was
// refused each time it was sent, and the news behind it waited for as long as the
// cut lasted. It now passes, paid in full, and gives its bytes back at once.
func TestReceiveRootCutAdmitsThePlatformsNextMessage(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, used := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newReceiveRootCutPlatformFixture(t, true)
			peers := &protocol.NetworkPeersUpdate{Peers: []*protocol.NetworkPeer{{ClientId: NewId().Bytes()}}}
			if used {
				f.forward(f.sendMessage(peers), f.receiverIn)
				f.acknowledge()
				if len(f.kinds) != 1 || f.ackedCount != 1 {
					t.Fatal("the warm round was not delivered")
				}
				f.kinds, f.ackedCount = nil, 0
			}
			held := f.cutBelowForeignOwner()

			unknown := f.sendUnknown()
			cost := f.cost(unknown)
			f.forward(unknown, f.receiverIn)
			paid, _ := f.head.Counts()
			f.forward(f.sendMessage(peers), f.receiverIn)
			f.forward(f.sendMessage(&protocol.CloseSequences{PeerIds: [][]byte{NewId().Bytes()}}), f.receiverIn)
			f.acknowledge()
			if f.refusals() != 0 || f.ackedCount != 3 || !slices.Equal(f.kinds, []protocol.MessageType{receiveRootCutUnknownKind,
				protocol.MessageType_TransferNetworkPeersUpdate, protocol.MessageType_TransferCloseSequences}) {
				t.Fatalf("lane in use %t: the platform's news waited behind an unknown message: refusals=%d received=%v acknowledged=%d root=%d of %d",
					used, f.refusals(), f.kinds, f.ackedCount, f.root.UsedByteCount(), f.root.TotalByteCount())
			}
			if paid != cost || f.root.UsedByteCount() != held {
				t.Fatalf("lane in use %t: the unknown message paid %d of %d, and the root holds %d, want %d",
					used, paid, cost, f.root.UsedByteCount(), held)
			}
		})
	}
}

// The same messages from a client without a contract: the unknown one is refused
// as before, on a lane in use and on a new one.
func TestReceiveRootCutRefusesAClientWithoutAContract(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, used := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newReceiveRootCutPlatformFixture(t, false)
			if used {
				f.forward(f.sendUnknown(), f.receiverIn)
				f.acknowledge()
				if len(f.kinds) != 1 || f.ackedCount != 1 {
					t.Fatal("the warm round was not delivered")
				}
				f.kinds, f.ackedCount = nil, 0
			}
			held := f.cutBelowForeignOwner()

			f.forward(f.sendUnknown(), f.receiverIn)
			f.acknowledge()
			if paid, _ := f.head.Counts(); f.refusals() != 1 || len(f.kinds) != 0 || f.ackedCount != 0 || paid != 0 || f.root.UsedByteCount() != held {
				t.Fatalf("lane in use %t: a client without a contract passed the cut: refusals=%d received=%v acknowledged=%d paid=%d",
					used, f.refusals(), f.kinds, f.ackedCount, paid)
			}
		})
	}
}

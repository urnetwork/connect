package connect

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
	"google.golang.org/protobuf/proto"
)

// Fills the root past a cut with bytes that no receive sequence holds, as the
// envelopes of open send sequences do.
func (self *receiveRootCutFixture) cutBelowForeignOwner() ByteCount {
	self.t.Helper()
	foreign := NewTransferMemoryBudgetWithParent(receiveRootCutByteCount, self.root)
	held := receiveRootCutByteCount / 2
	if !foreign.TryReserve(held) {
		self.t.Fatal("premise: the root refused the foreign owner")
	}
	self.t.Cleanup(func() { foreign.Release(held) })
	self.root.SetTotalByteCount(held - 1)
	return held
}

// A sequence holds nothing when the root is cut below what other owners keep in
// it. Its next message is delivered as it arrives, yet it was refused on every
// retransmission for as long as they kept it: only the head of a sequence that
// held later data passed the cut. The next message now passes and gives its
// bytes back at once. The one after it, whose predecessor is missing, is still
// refused and not acknowledged.
func TestReceiveRootCutAdmitsNextMessageOfQuietSequence(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)
		held := f.cutBelowForeignOwner()

		next, after := f.send(1, 1), f.send(2, 1)
		f.forward(after, f.receiverIn)
		if f.refusals() != 1 || f.root.UsedByteCount() != held || len(f.receiverOut) != 0 {
			t.Fatalf("a message past the next one was not refused: refusals=%d root=%d answers=%d",
				f.refusals(), f.root.UsedByteCount(), len(f.receiverOut))
		}
		f.forward(next, f.receiverIn)
		f.acknowledge()
		if f.refusals() != 1 || f.deliveredCount != 2 || f.ackedCount != 2 || f.root.UsedByteCount() != held {
			t.Fatalf("the next message was not delivered under the cut: refusals=%d delivered=%d acknowledged=%d root=%d of %d",
				f.refusals(), f.deliveredCount, f.ackedCount, f.root.UsedByteCount(), f.root.TotalByteCount())
		}
		after = f.naturalRetry(after)
		f.forward(after, f.receiverIn)
		f.acknowledge()
		if f.deliveredCount != 3 || f.ackedCount != 3 || f.root.UsedByteCount() != held {
			t.Fatalf("the refused message was not delivered in its turn: delivered=%d acknowledged=%d root=%d",
				f.deliveredCount, f.ackedCount, f.root.UsedByteCount())
		}
	})
}

// What an exit reports once it has taken a connection's opening packet
// (publishQueuedOpeningOwned).
func (self *receiveRootCutFixture) openingOwnedFrame() *protocol.Frame {
	self.t.Helper()
	messageBytes, err := ProtoMarshal(&protocol.QueuedOpeningOwned{
		SequenceId: NewId().Bytes(), OpeningOrdinal: 7, GenerationId: NewId().Bytes()})
	if err != nil {
		self.t.Fatal(err)
	}
	return &protocol.Frame{MessageType: protocol.MessageType_TransferQueuedOpeningOwned, MessageBytes: messageBytes}
}

// Counts the messages of a kind that the receiver's application gets.
func (self *receiveRootCutFixture) countReceived(kind protocol.MessageType) *int {
	count := new(int)
	self.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if frame.MessageType == kind {
				*count += 1
			}
		}
	})
	return count
}

// An exit reports that it took a connection's opening packet, and the
// connection's answer follows on the same lane. While other owners kept a cut
// root full, the 38-byte report was refused each time it was sent, because its
// kind was not among those that need no room (protocolOnlyFrame), and
// the answer waited behind it for as long as the cut lasted.
func TestReceiveRootCutAdmitsAnOpeningsReport(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)
		reportCount := f.countReceived(protocol.MessageType_TransferQueuedOpeningOwned)
		held := f.cutBelowForeignOwner()

		report, answer := f.sendFrames(f.openingOwnedFrame()), f.send(2, 1)
		f.forward(report, f.receiverIn)
		f.forward(answer, f.receiverIn)
		f.acknowledge()
		if f.refusals() != 0 || *reportCount != 1 || f.deliveredCount != 2 || f.ackedCount != 3 || f.root.UsedByteCount() != held {
			t.Fatalf("a connection's answer waited behind the exit's report: refusals=%d reports=%d delivered=%d acknowledged=%d root=%d of %d",
				f.refusals(), *reportCount, f.deliveredCount, f.ackedCount, f.root.UsedByteCount(), f.root.TotalByteCount())
		}
	})
}

// A protocol message takes no admission, but the memory it holds is counted once,
// from its arrival, also while it waits behind a missing message, until it is
// delivered.
func TestReceivedProtocolIsCountedOnce(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutFixture(t)
		// besides the messages, the reader's space and the queue's index are counted
		counted := func() ByteCount {
			return f.root.CountedByteCount() - f.receiver.receiveDecodeCountedByteCount -
				f.receiveSequence().receiveQueue.indexByteCount
		}
		before := counted()
		missing, report := f.send(1, 1), f.sendFrames(f.openingOwnedFrame())
		cost := f.cost(report)
		f.forward(report, f.receiverIn)
		if held := counted() - before; held != cost || f.root.UsedByteCount() != 0 {
			t.Fatalf("a held report counts %d bytes and is admitted %d, want %d and none", held, f.root.UsedByteCount(), cost)
		}
		f.forward(missing, f.receiverIn)
		f.acknowledge()
		if after := counted(); f.deliveredCount != 2 || f.ackedCount != 3 || after != before {
			t.Fatalf("delivered=%d acknowledged=%d counted=%d, want 2, 3 and %d", f.deliveredCount, f.ackedCount, after, before)
		}

		// one that asks for no acknowledgement is taken in on a path of its own
		reportCount := f.countReceived(protocol.MessageType_TransferQueuedOpeningOwned)
		if !f.sender.SendMultiWithTimeout([]*protocol.Frame{f.openingOwnedFrame()}, f.receiver.ClientId(), func(error) {},
			time.Second, NoAck(), TransferKey{LogicalLane: 1}) {
			t.Fatal("the report was refused")
		}
		unacknowledged := f.take(f.senderOut)
		if unacknowledged.pack == nil || !unacknowledged.pack.Nack {
			t.Fatal("the report asks for an acknowledgement")
		}
		f.forward(unacknowledged, f.receiverIn)
		if after := counted(); *reportCount != 1 || after != before {
			t.Fatalf("%d reports without acknowledgement delivered and %d bytes counted, want 1 and %d", *reportCount, after, before)
		}
	})
}

// The platform tells a client the public addresses it is seen at on the same lane
// as its other news. While other owners kept a cut root full, that message of a
// few bytes was refused each time it was sent, because its kind was not among
// those that need no room, and the peer list, a move and a close behind it
// waited for as long as the cut lasted.
func TestReceiveRootCutAdmitsThePublicAddresses(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := &receiveRootCutFixture{root: NewTransferMemoryBudget(receiveRootCutByteCount)}
		f.windowRoundFixture = newWindowRoundFixtureWithIds(t, ControlId, Id{}, nil, func(receive *ReceiveBufferSettings) {
			receive.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, f.root)
			receive.ReceiveHeadRecoveryBudget = NewTransferMemoryBudgetWithParent(receiveRootCutLeafByteCount, f.root)
			receive.ReceiveQueueRetainedByteAccounting = true
		})
		networks, _ := newTestProviderLocalNetworks(t, newTestProviderLocalRead(t))
		f.receiver.settings.providerLocalNetworksForTest = networks
		kinds := []protocol.MessageType{}
		f.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			for _, frame := range frames {
				kinds = append(kinds, frame.MessageType)
			}
		})
		send := func(message proto.Message) *windowRoundFrame {
			frame := RequireToFrameWithDefaultProtocolVersion(message)
			if !f.sender.SendWithTimeout(frame, f.receiver.ClientId(), func(err error) {
				if err == nil {
					f.ackedCount++
				}
			}, time.Second) {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatal("the platform's message was refused")
			}
			return f.take(f.senderOut)
		}
		peers := &protocol.NetworkPeersUpdate{Peers: []*protocol.NetworkPeer{{ClientId: NewId().Bytes()}}}
		f.forward(send(peers), f.receiverIn)
		f.acknowledge()
		if len(kinds) != 1 || f.ackedCount != 1 || f.root.UsedByteCount() != 0 {
			t.Fatal("the warm round was not delivered and released")
		}
		held := f.cutBelowForeignOwner()

		for _, wire := range []*windowRoundFrame{
			send(&protocol.ObservedAddresses{Addresses: [][]byte{{192, 0, 2, 1}}}),
			send(peers),
			send(&protocol.ResidentMigrate{MoveId: NewId().Bytes()}),
			send(&protocol.CloseSequences{PeerIds: [][]byte{NewId().Bytes()}}),
		} {
			f.forward(wire, f.receiverIn)
		}
		f.acknowledge()
		if f.refusals() != 0 || f.ackedCount != 5 || f.root.UsedByteCount() != held || !slices.Equal(kinds[1:], []protocol.MessageType{
			protocol.MessageType_TransferObservedAddresses, protocol.MessageType_TransferNetworkPeersUpdate,
			protocol.MessageType_TransferResidentMigrate, protocol.MessageType_TransferCloseSequences}) {
			t.Fatalf("the platform's news waited behind the public addresses: refusals=%d received=%v acknowledged=%d root=%d of %d",
				f.refusals(), kinds[1:], f.ackedCount, f.root.UsedByteCount(), f.root.TotalByteCount())
		}
	})
}

// An exit's sender joins its small messages with packets that are ready at the
// same time, and tells a client that its network changed. Such a message was
// refused under a cut although it was the lane's next one: only packets alone
// passed. It is counted in full, and gives its bytes back at once.
func TestReceiveRootCutAdmitsAnExitsOtherMessages(t *testing.T) {
	packet := func(f *receiveRootCutFixture) *protocol.Frame { return f.packetFrame(8) }
	report := func(f *receiveRootCutFixture) *protocol.Frame { return f.openingOwnedFrame() }
	hint := func(f *receiveRootCutFixture) *protocol.Frame {
		messageBytes := encodeNetworkQualityMessage(NewId(), 1)
		defer MessagePoolReturn(messageBytes)
		return f.sender.buildSubprotocolFrame(networkQualitySubprotocolId,
			wrapSubprotocolBytes(networkQualitySubprotocolId, messageBytes))
	}
	for _, c := range []struct {
		name        string
		newFrames   []func(*receiveRootCutFixture) *protocol.Frame
		packetCount int
	}{
		{"report first", []func(*receiveRootCutFixture) *protocol.Frame{report, packet}, 1},
		{"packet first", []func(*receiveRootCutFixture) *protocol.Frame{packet, report}, 1},
		{"network hint", []func(*receiveRootCutFixture) *protocol.Frame{hint}, 0},
		{"network hint and packet", []func(*receiveRootCutFixture) *protocol.Frame{hint, packet}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				f := newReceiveRootCutFixture(t)
				held := f.cutBelowForeignOwner()

				frames := []*protocol.Frame{}
				for _, newFrame := range c.newFrames {
					frames = append(frames, newFrame(f))
				}
				before, _ := f.head.Counts()
				next, after := f.sendFrames(frames...), f.send(2, 1)
				cost := f.cost(next)
				f.forward(next, f.receiverIn)
				if paid, _ := f.head.Counts(); f.refusals() != 0 || paid-before != cost {
					t.Fatalf("the exit's message was refused %d times and paid %d bytes, want %d", f.refusals(), paid-before, cost)
				}
				f.forward(after, f.receiverIn)
				f.acknowledge()
				if f.refusals() != 0 || f.deliveredCount != 2+c.packetCount || f.ackedCount != 3 || f.root.UsedByteCount() != held {
					t.Fatalf("the lane waited behind the exit's message: refusals=%d delivered=%d of %d acknowledged=%d root=%d of %d",
						f.refusals(), f.deliveredCount, 2+c.packetCount, f.ackedCount, f.root.UsedByteCount(), f.root.TotalByteCount())
				}
			})
		})
	}
}

// No kind of message, also none added later, is refused as a lane's next one
// while the root is cut, alone or joined with a packet. Two kinds stay outside:
// a packet to the provider, which has its own way, and the encryption's control
// joined with data.
func TestReceiveRootCutAdmitsEveryKindOfNextMessage(t *testing.T) {
	kinds := map[protocol.MessageType]string{protocol.MessageType(999): "unknown"}
	for number, name := range protocol.MessageType_name {
		kinds[protocol.MessageType(number)] = name
	}
	for kind, name := range kinds {
		for _, joined := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s joined=%t", name, joined), func(t *testing.T) {
				GetMessagePoolAggregateStats()
				synctest.Test(t, func(t *testing.T) {
					assertMessagePoolOwnership(t)
					f := newReceiveRootCutFixture(t)
					held := f.cutBelowForeignOwner()
					frame := f.packetFrame(8)
					frame.MessageType = kind
					if kind != protocol.MessageType_IpIpPacketToProvider && kind != protocol.MessageType_IpIpPacketFromProvider {
						// no message of any kind, so nothing acts on it
						MessagePoolReturn(frame.MessageBytes)
						frame.Raw, frame.MessageBytes = false, MessagePoolCopy([]byte{0xff})
					}
					frames := []*protocol.Frame{frame}
					if joined {
						frames = append(frames, f.packetFrame(9))
					}
					refusalCount := uint64(0)
					if kind == protocol.MessageType_IpIpPacketToProvider || joined && kind == protocol.MessageType_TransferEncryptedControl {
						refusalCount = 1
					}
					f.forward(f.sendFrames(frames...), f.receiverIn)
					if f.refusals() != refusalCount || f.root.UsedByteCount() != held {
						t.Fatalf("the lane's next message was refused %d times, want %d; root=%d of %d",
							f.refusals(), refusalCount, f.root.UsedByteCount(), f.root.TotalByteCount())
					}
				})
			})
		}
	}
}

// The first message of a new sequence is its next one too: an exit whose first
// message brought data and its contract, while other owners kept a cut root
// full, had it refused, and sent it again after its cold resend floor, two
// seconds, for as long as the cut lasted.
func TestReceiveRootCutAdmitsFirstMessageOfNewSequence(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const cost = ByteCount(3072)
		root := NewTransferMemoryBudget(8 * cost)
		client := NewTransferMemoryBudgetWithParent(8*cost, root)
		rx := NewTransferMemoryBudgetWithParent(4*cost, client)
		head := NewTransferMemoryBudgetWithParent(4*cost, client)
		pack := NewTransferMemoryBudgetWithParent(4*cost, client)
		foreign := NewTransferMemoryBudgetWithParent(4*cost, client)
		t.Cleanup(func() {
			for _, budget := range []*TransferMemoryBudget{foreign, pack, head, rx, client, root} {
				assertRetainedBudgetBalance(t, budget)
			}
		})
		f, _ := newConsumerFinalHandoffFixture(t, rx, head, pack, nil, nil)
		_, data := freshConsumerDataOpeningCapture(t, f)
		opening := freshConsumerOpeningFullDataHead(t, f, data)
		id := RequireIdFromBytes(opening.pack.SequenceId)
		if !foreign.TryReserve(4 * cost) {
			t.Fatal("premise: the root refused the foreign owner")
		}
		defer foreign.Release(4 * cost)
		root.SetTotalByteCount(4*cost - 1)

		f.forward(opening, f.receiverIn)
		f.acknowledge()
		target := freshConsumerOpeningSequence(f, id)
		if target == nil || target.receiveContract == nil || !target.receiveContract.verifiedReceiveProofSet {
			t.Fatalf("the first message opened no verified sequence under the cut: %d refused", f.receiver.receivePackDecodeOwnerRefusalCount.Load())
		}
		if f.deliveredCount != 1 || f.ackedCount != 1 || root.UsedByteCount() != 4*cost {
			t.Fatalf("the first message was not delivered under the cut: delivered=%d acknowledged=%d root=%d of %d",
				f.deliveredCount, f.ackedCount, root.UsedByteCount(), root.TotalByteCount())
		}
	})
}

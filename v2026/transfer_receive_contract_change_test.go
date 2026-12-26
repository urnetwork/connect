// A sender announces its next contract in the stream, and the first Pack on it
// brings it again. These tests check where the contract changes.
package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const announcedContractPackByteCount = 16

// A receive sequence whose next Pack is number 1, on the contract ids[0].
type announcedContractFixture struct {
	*receiveContractBoundHarness
	log *receiveGapTestLogger
	// the packets each Pack delivered, and the order of the Packs
	delivered map[uint64]int
	order     []uint64
	frames    map[Id]*protocol.Frame
}

func newAnnouncedContractFixture(t *testing.T) *announcedContractFixture {
	t.Helper()
	h, log := newImmediateContractHarness(t)
	self := &announcedContractFixture{receiveContractBoundHarness: h, log: log,
		delivered: map[uint64]int{}, frames: map[Id]*protocol.Frame{}}
	h.sequence.contractHolders = h.client.receiveBuffer.contractHolders
	h.client.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if frame.MessageType == protocol.MessageType_IpIpPacketFromProvider {
				number := uint64(binary.BigEndian.Uint32(protocolClassTcpPacket(frame.MessageBytes)[4:8]))
				self.delivered[number]++
				self.order = append(self.order, number)
			}
		}
	})
	t.Cleanup(func() {
		for _, frame := range self.frames {
			MessagePoolReturn(frame.MessageBytes)
		}
	})
	return self
}

// Keeps a contract's frame, so that several Packs can carry it.
func (self *announcedContractFixture) keep(frame *protocol.Frame) Id {
	id := self.ids[len(self.ids)-1]
	self.frames[id] = frame
	return id
}

func (self *announcedContractFixture) run() {
	self.t.Helper()
	self.closed = true
	go self.sequence.Run()
	synctest.Wait()
}

func (self *announcedContractFixture) stop() {
	self.t.Helper()
	self.sequence.Cancel()
	<-self.sequence.exit
	self.sequence.Close()
	synctest.Wait()
}

// Runs the next worker of the same stream, as the receive buffer does when the
// sender goes on after the last one ended.
func (self *announcedContractFixture) runNext() {
	self.t.Helper()
	last := self.sequence
	self.sequence = NewReceiveSequence(self.t.Context(), self.client, SourceId(self.source), last.sequenceId,
		sequenceTlsRoleClient, false, last.receiveBufferSettings)
	self.sequence.peerAudit = NewSequencePeerAudit(self.client, SourceId(self.source), 0)
	self.sequence.log, self.sequence.contractHolders = self.log, last.contractHolders
	if history := last.immediateHistory; history != nil {
		self.sequence.immediateHistory = history
		self.sequence.immediateDeliveryHistory.Store(history)
	}
	self.run()
}

// One Pack on the contract: an acknowledgement for early delivery, or data. The
// contract's frame rides on the first data Pack of a contract.
func (self *announcedContractFixture) pack(number uint64, contractId Id, early bool, withFrame bool) *ReceivePack {
	self.t.Helper()
	var payload []byte
	if !early {
		payload = bytes.Repeat([]byte{1}, 100)
	}
	packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(number), payload))
	frame, err := ipPacketFromProviderFrame(packet, 2)
	if err != nil {
		self.t.Fatal(err)
	}
	pack := &ReceivePack{
		Pack: &protocol.Pack{
			MessageId:          immediateMessageId(self.source, self.sequence.sequenceId, number).Bytes(),
			SequenceNumber:     number,
			Frames:             []*protocol.Frame{frame},
			DeliverImmediately: early,
		},
		MessageByteCount:   announcedContractPackByteCount,
		TransferFrameBytes: MessagePoolGet(announcedContractPackByteCount),
		ReceiveCallback:    self.client.receiveCallback,
	}
	if early {
		pack.Pack.ContractId = contractId.Bytes()
	}
	if withFrame {
		pack.Pack.ContractFrame = self.frame(contractId)
	}
	return pack
}

func (self *announcedContractFixture) frame(contractId Id) *protocol.Frame {
	frame := self.frames[contractId]
	return &protocol.Frame{MessageType: frame.MessageType, MessageBytes: MessagePoolCopy(frame.MessageBytes)}
}

func (self *announcedContractFixture) announcement(number uint64, contractId Id) *ReceivePack {
	return &ReceivePack{
		Pack: &protocol.Pack{
			MessageId:      immediateMessageId(self.source, self.sequence.sequenceId, number).Bytes(),
			SequenceNumber: number, ContractFrame: self.frame(contractId), ContractAhead: true,
		},
		TransferFrameBytes: MessagePoolGet(announcedContractPackByteCount),
		ReceiveCallback:    self.client.receiveCallback,
	}
}

func (self *announcedContractFixture) admit(packs ...*ReceivePack) {
	self.t.Helper()
	for _, pack := range packs {
		number := pack.Pack.SequenceNumber
		if accepted, err := self.sequence.Pack(pack, 0); !accepted || err != nil {
			self.t.Fatalf("Pack %d was not admitted: %v", number, err)
		}
		synctest.Wait()
	}
}

func (self *announcedContractFixture) requireDeliveredOnce(first uint64, last uint64) {
	self.t.Helper()
	for number := first; number <= last; number++ {
		if self.delivered[number] != 1 {
			self.t.Fatalf("Pack %d was delivered %d times, want once", number, self.delivered[number])
		}
	}
}

func (self *announcedContractFixture) post(contractId Id) receiveContractBoundClose {
	synctest.Wait()
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.posts[contractId]
}

func (self *announcedContractFixture) statsClosed(contractId Id) bool {
	manager := self.client.ContractManager()
	manager.contractStatsLock.Lock()
	defer manager.contractStatsLock.Unlock()
	entry := manager.contractStatsEntries[contractStatsKey{contractId: contractId, receive: true}]
	return entry == nil || entry.closed.Load()
}

// The root cause: the first Pack on an announced contract is an acknowledgement
// for early delivery. It is delivered, and the contract changes with it, so the
// data behind it counts on the new contract. When the contract does not change,
// that data counts on the last one, and once that is full the stream ends.
func TestContractBroughtByAnEarlyPackBecomesCurrent(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		first := self.sequence.receiveContract
		announced := self.sequence.receiveBufferSettings.MinMessageByteCount
		self.debit(first, false, first.effectiveTransferByteCount-3*announcedContractPackByteCount-announced, 0)
		used := first.ackedByteCount
		self.run()
		self.admit(self.announcement(1, next), self.pack(2, next, true, true))
		self.requireDeliveredOnce(2, 2)
		if self.sequence.receiveContract.contractId != next {
			t.Error("the first Pack on the new contract did not make it current")
		}
		const last = 12
		for number := uint64(3); number <= last; number++ {
			self.admit(self.pack(number, next, false, false))
			select {
			case <-self.sequence.exit:
				t.Fatalf("the stream ended at Pack %d with room for %d more on the new contract: %v", number,
					(self.sequence.openReceiveContracts[next].effectiveTransferByteCount-self.sequence.openReceiveContracts[next].ackedByteCount)/announcedContractPackByteCount, self.log.messages())
			default:
			}
		}
		self.requireDeliveredOnce(2, last)
		if charged, want := self.sequence.openReceiveContracts[next].ackedByteCount, ByteCount((last-1)*announcedContractPackByteCount); charged != want {
			t.Errorf("the new contract was charged %d bytes, want %d", charged, want)
		}
		if charged := self.sequence.openReceiveContracts[current].ackedByteCount - used; charged != announced {
			t.Errorf("the last contract was charged %d bytes, want %d for the announcement", charged, announced)
		}
		self.stop()
		if messages := self.log.messages(); len(messages) != 0 {
			t.Errorf("unexpected messages: %v", messages)
		}
	})
}

// The same with the last data on the old contract missing. The Pack that brings
// the new contract waits for its turn, and the ones behind it do not.
func TestContractBroughtByAnEarlyPackBecomesCurrentBehindAGap(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		self := newAnnouncedContractFixture(t)
		current, next := self.ids[0], self.keep(self.newFrame())
		self.run()
		self.admit(self.announcement(1, next), self.pack(3, next, true, true), self.pack(4, next, true, false),
			self.pack(5, next, false, false))
		if want := []uint64{4}; !slices.Equal(self.order, want) || self.sequence.receiveContract.contractId != current {
			t.Errorf("delivered %v behind the gap with the contract changed=%t, want %v and no change", self.order, self.sequence.receiveContract.contractId != current, want)
		}
		// a copy of the held one changes nothing
		self.admit(self.pack(3, next, true, true), self.pack(2, current, false, false), self.pack(6, next, false, false))
		self.requireDeliveredOnce(2, 6)
		if self.sequence.receiveContract.contractId != next || self.sequence.nextSequenceNumber != 7 || self.sequence.receiveQueue.Len() != 0 {
			t.Errorf("next is %d with %d held and the contract changed=%t, want 7, none and changed", self.sequence.nextSequenceNumber, self.sequence.receiveQueue.Len(), self.sequence.receiveContract.contractId == next)
		}
		if charged := self.sequence.openReceiveContracts[next].ackedByteCount; charged != 4*announcedContractPackByteCount {
			t.Errorf("the new contract was charged %d bytes, want %d for four Packs", charged, 4*announcedContractPackByteCount)
		}
		if charged, want := self.sequence.openReceiveContracts[current].ackedByteCount, announcedContractPackByteCount+self.sequence.receiveBufferSettings.MinMessageByteCount; charged != want {
			t.Errorf("the last contract was charged %d bytes, want %d for the missing Pack and the announcement", charged, want)
		}
		self.stop()
	})
}

// The first Pack a sender puts on an announced contract brings it to the
// receiver. It keeps its place in the stream, also when it is an acknowledgement
// that would be delivered early, and the ones after it are delivered early.
func TestFirstPackOnAContractKeepsItsPlaceInTheStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, sequence, destinationId, _ := newSendNoContractHarness(t, ctx)
	sequence.sendBuffer = client.sendBuffer
	route := make(chan []byte, 4)
	client.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(destinationId)), []Route{route})
	ahead := newContractAheadTestContract(t, client, destinationId)
	ahead.acknowledgedAhead = true
	sequence.openSendContracts[ahead.contractId] = ahead
	sequence.aheadSendContract = ahead
	sequence.aheadSendContractMetadataGeneration = sequence.contractMetadata().generation
	// a Pack is under way, so the next one does not head the stream
	sequence.sendItems = append(sequence.sendItems, newContractSendItem(nil, 0, 16))
	sequence.nextSequenceNumber = 1
	if !sequence.setAheadContract(64) {
		t.Fatal("the sender did not change to the announced contract")
	}
	for index := range 2 {
		packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(index), nil))
		frame, err := ipPacketFromProviderFrame(packet, 2)
		if err != nil {
			t.Fatal(err)
		}
		var acks sendAckSet
		acks.add(sendAckRecord{noBudget: true, deliverImmediately: true, callback: func(error) {}})
		sequence.sendWithSetContractRecords([]*protocol.Frame{frame}, acks, noAckSendSet{}, true, false, false, sendSchedulingKey{}, nil)
		select {
		case wire := <-route:
			pack := decodeCompactContractTestPack(t, wire)
			MessagePoolReturn(wire)
			if pack.GetHead() {
				t.Fatalf("Pack %d heads the stream", index)
			}
			if brings, early := pack.GetContractFrame() != nil, pack.GetDeliverImmediately(); brings != (index == 0) || early != (index != 0) {
				t.Errorf("Pack %d on the new contract brings it=%t and is delivered early=%t, want %t and %t", index, brings, early, index == 0, index != 0)
			}
		case <-ctx.Done():
			t.Fatalf("Pack %d was never written", index)
		}
	}
	sequence.sendItems = sequence.sendItems[1:]
}

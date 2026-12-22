// A Pack sent for early delivery whose contract is not known yet has the outcome
// of an ordinary Pack.
package connect

import (
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/protocol"
)

// A receive sequence past its first Pack, on a real contract.
func newImmediateContractHarness(t *testing.T) (*receiveContractBoundHarness, *receiveGapTestLogger) {
	t.Helper()
	h := newReceiveContractBoundHarness(t)
	func() {
		manager := h.client.ContractManager()
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		manager.receiveNoContractClientIds[h.source] = false
	}()
	log := &receiveGapTestLogger{Logger: NewNoopLogger()}
	h.sequence.log = log
	frame := h.newFrame()
	h.register(frame, false)
	MessagePoolReturn(frame.MessageBytes)
	h.sequence.nextSequenceNumber = 1
	return h, log
}

// One pure TCP acknowledgement on the sequence's contract.
func immediateContractPack(t *testing.T, h *receiveContractBoundHarness, number uint64, early bool) *ReceivePack {
	t.Helper()
	packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(number), nil))
	frame, err := ipPacketFromProviderFrame(packet, 2)
	if err != nil {
		t.Fatal(err)
	}
	return &ReceivePack{
		Pack: &protocol.Pack{
			MessageId:          immediateMessageId(h.source, h.sequence.sequenceId, number).Bytes(),
			SequenceNumber:     number,
			ContractId:         h.sequence.receiveContract.contractId.Bytes(),
			Frames:             []*protocol.Frame{frame},
			DeliverImmediately: early,
		},
		MessageByteCount:   16,
		TransferFrameBytes: MessagePoolGet(16),
		ReceiveCallback:    h.client.receiveCallback,
	}
}

// A Pack can pass the one that brings its contract, on a faster route. It is
// held, and delivered when its contract is known, without another copy.
func TestImmediateHoldsAPackAheadOfItsContract(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		h, log := newImmediateContractHarness(t)
		h.closed = true
		frame := h.newFrame()
		go h.sequence.Run()
		synctest.Wait()
		admit := func(pack *ReceivePack) {
			if accepted, err := h.sequence.Pack(pack, 0); !accepted || err != nil {
				t.Fatalf("the Pack was not admitted: %v", err)
			}
			synctest.Wait()
		}
		early := immediateContractPack(t, h, 2, true)
		early.Pack.ContractId = h.ids[1].Bytes()
		admit(early)
		if held := h.sequence.receiveQueue.Len(); held != 1 || h.sequence.nextSequenceNumber != 1 {
			t.Errorf("%d Packs held at %d, want the early one at 1", held, h.sequence.nextSequenceNumber)
		}
		first := immediateContractPack(t, h, 1, false)
		first.Pack.ContractId = h.ids[1].Bytes()
		first.Pack.ContractFrame = frame
		admit(first)
		if h.sequence.nextSequenceNumber != 3 || h.sequence.receiveQueue.Len() != 0 || len(log.messages()) != 0 {
			t.Errorf("next is %d with %d held, want 3 and none; messages %v", h.sequence.nextSequenceNumber, h.sequence.receiveQueue.Len(), log.messages())
		}
		h.sequence.Cancel()
		<-h.sequence.exit
		h.sequence.Close()
	})
}

// A Pack sent for early delivery whose contract is not known yet, or cannot pay
// for it, has the outcome of an ordinary Pack, whichever path it takes.
package connect

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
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

// The same, with no byte left in the contract.
func newImmediateContractFullHarness(t *testing.T) (*receiveContractBoundHarness, *receiveGapTestLogger) {
	t.Helper()
	h, log := newImmediateContractHarness(t)
	contract := h.sequence.receiveContract
	h.debit(contract, false, contract.effectiveTransferByteCount, 0)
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

func TestImmediateContractFullHasAnOrdinaryPacksOutcome(t *testing.T) {
	assertMessagePoolOwnership(t)
	type outcome struct {
		received bool
		err      string
		next     uint64
		held     int
		errors   []string
	}
	for _, number := range []uint64{1, 3} {
		outcomes := map[bool]outcome{}
		for _, early := range []bool{false, true} {
			h, log := newImmediateContractFullHarness(t)
			pack := immediateContractPack(t, h, number, early)
			received, err := h.sequence.receive(pack)
			if !received {
				// as the worker does
				pack.messagePoolReturn()
			}
			message := ""
			if err != nil {
				message = err.Error()
			}
			errors := log.messages()
			for i := range errors {
				// so that the two runs' lines compare
				errors[i] = strings.ReplaceAll(errors[i], h.source.String(), "source")
			}
			outcomes[early] = outcome{
				received: received, err: message, next: h.sequence.nextSequenceNumber,
				held: h.sequence.receiveQueue.Len(), errors: errors,
			}
			if history := h.sequence.immediateHistory; history != nil && (history.pendingCount != 0 || history.everSecured) {
				t.Errorf("number=%d: the Pack left a receipt in the history", number)
			}
			h.finishSequence()
		}
		ordinary, early := outcomes[false], outcomes[true]
		if early.received != ordinary.received || early.err != ordinary.err || early.next != ordinary.next ||
			early.held != ordinary.held || !slices.Equal(early.errors, ordinary.errors) {
			t.Errorf("number=%d: early delivery ended as %+v, an ordinary Pack as %+v", number, early, ordinary)
		}
		// and that outcome is not silence
		if number == 1 && (ordinary.err != "No contract" || len(ordinary.errors) != 1) {
			t.Errorf("the next Pack in order ended as %+v, want No contract and one line", ordinary)
		}
		if number != 1 && (!ordinary.received || ordinary.held != 1) {
			t.Errorf("a later Pack ended as %+v, want it held", ordinary)
		}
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

// A Pack held ahead of its contract can arrive again once the contract is known,
// while another hole still precedes it. The held copy stays the only one: were
// this one delivered early beside it, and the application not done with it when
// the hole closed, the Pack would be delivered, and charged, again from the hold.
func TestImmediateHeldAheadOfItsContractIsDeliveredOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		h, log := newImmediateContractHarness(t)
		h.closed = true
		deliveries := map[uint32]int{}
		claims := []*receiveDeliveryClaim{}
		h.client.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
			for _, frame := range frames {
				if frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
					continue
				}
				number := binary.BigEndian.Uint32(protocolClassTcpPacket(frame.MessageBytes)[4:8])
				deliveries[number]++
				if number == 3 {
					// the application keeps it until the test is done
					claims = append(claims, peer.deliveryReceipt().hold())
				}
			}
		})
		frame := h.newFrame()
		go h.sequence.Run()
		synctest.Wait()
		admit := func(number uint64, early bool, contractFrame *protocol.Frame) {
			pack := immediateContractPack(t, h, number, early)
			// toward a provider, whose callback can keep a delivery open
			pack.Pack.Frames[0].MessageType = protocol.MessageType_IpIpPacketToProvider
			pack.Pack.ContractId = h.ids[1].Bytes()
			pack.Pack.ContractFrame = contractFrame
			if accepted, err := h.sequence.Pack(pack, 0); !accepted || err != nil {
				t.Fatalf("Pack %d was not admitted: %v", number, err)
			}
			synctest.Wait()
		}
		admit(3, true, nil)
		admit(1, false, frame)
		if held := h.sequence.receiveQueue.Len(); held != 1 || h.sequence.nextSequenceNumber != 2 {
			t.Fatalf("%d Packs held at %d, want the early one at 2", held, h.sequence.nextSequenceNumber)
		}
		admit(3, true, nil)
		admit(2, false, nil)
		if h.sequence.nextSequenceNumber != 4 || h.sequence.receiveQueue.Len() != 0 {
			t.Errorf("next is %d with %d held, want 4 and none", h.sequence.nextSequenceNumber, h.sequence.receiveQueue.Len())
		}
		for number := uint32(1); number <= 3; number++ {
			if deliveries[number] != 1 {
				t.Errorf("Pack %d was delivered %d times, want once", number, deliveries[number])
			}
		}
		contract := h.sequence.openReceiveContracts[h.ids[1]]
		if charged := contract.ackedByteCount + contract.unackedByteCount; charged != 3*16 {
			t.Errorf("the contract was charged %d bytes, want %d for three Packs", charged, 3*16)
		}
		for _, claim := range claims {
			claim.complete(true)
		}
		synctest.Wait()
		if messages := log.messages(); len(messages) != 0 {
			t.Errorf("unexpected messages: %v", messages)
		}
		h.sequence.Cancel()
		<-h.sequence.exit
		h.sequence.Close()
	})
}

// The next Pack in order ends the sequence at once, so that the sender's resend
// opens the next one instead of being refused until the gap timeout.
func TestImmediateContractFullEndsTheSequenceAtOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		h, _ := newImmediateContractFullHarness(t)
		h.closed = true
		startTime := time.Now()
		go h.sequence.Run()
		synctest.Wait()
		if accepted, err := h.sequence.Pack(immediateContractPack(t, h, 1, true), 0); !accepted || err != nil {
			t.Fatalf("the Pack was not admitted: %v", err)
		}
		synctest.Wait()
		select {
		case <-h.sequence.exit:
		default:
			t.Error("the sequence still runs")
			h.sequence.Cancel()
			<-h.sequence.exit
		}
		if elapsed := time.Since(startTime); elapsed != 0 {
			t.Errorf("the sequence ended after %s, want at once", elapsed)
		}
		h.sequence.Close()
	})
}

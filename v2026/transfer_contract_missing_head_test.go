// A receiver's request for a lost contract rebuilds only the send sequence's
// head (owner 2026-12-21). A request naming a Pack behind the head is
// ignored: rebuilt, that Pack would be a second head holding a second
// rewrite. It still reaches the receiver, in order, through its normal
// resend.
package connect

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// Under a budget with room to spare, requests for the Packs behind the head
// change none of them: no Pack is rebuilt as a head, none takes more of the
// budget or of the head's rewrite reserve, and each keeps its wire. A request
// for the head still rebuilds it with the full contract.
func TestSendSequenceIgnoresAContractRequestForAPackBehindTheHead(t *testing.T) {
	assertMessagePoolOwnership(t)
	budget := NewTransferMemoryBudget(mib(1))
	settings := DefaultSendBufferSettings()
	settings.ResendQueueBudget = budget
	settings.ResendQueueRetainedByteAccounting = true
	sequence := NewSendSequence(context.Background(), &Client{log: NewNoopLogger()}, nil,
		NewId(), MultiHopId{}, false, false, false, sequenceTlsRoleClient, false, settings)
	defer sequence.Close()
	contractId := NewId()
	contract := &sequenceContract{contractId: contractId,
		contract: &protocol.Contract{StoredContractBytes: make([]byte, 1024)}}
	sequence.sendContract = contract
	sequence.openSendContracts[contractId] = contract

	for index := range 4 {
		frames := []*protocol.Frame{retainedHeldTestFrame()}
		item := takeSendItem()
		*item = sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: uint64(index + 1)}, contractId: &contractId, expectsAck: true}
		if !item.reserveMemory(budget, item.retainedMemoryByteCount(
			sequence.retainedSendFrameByteCount(MessageByteCount(frames), len(frames)), len(frames), false)) {
			t.Fatal("a Pack's admission was refused")
		}
		wire, err := ProtoMarshal(&protocol.TransferFrame{Pack: &protocol.Pack{
			MessageId: item.messageId.Bytes(), SequenceId: sequence.sequenceId.Bytes(), SequenceNumber: item.sequenceNumber, Frames: frames,
		}})
		MessagePoolReturn(frames[0].MessageBytes)
		if err != nil {
			t.Fatal(err)
		}
		item.transferFrameBytes = wire
		sequence.settleRetainedSendItem(item, len(frames))
		sequence.sendItems = append(sequence.sendItems, item)
		sequence.addResendItem(item)
	}
	reserve := sequence.rewriteReserve.Load()
	reserved := reserve.ReservedByteCount()
	used := budget.UsedByteCount()

	for _, item := range sequence.sendItems[1:] {
		wire := slices.Clone(item.transferFrameBytes)
		queueByteCount := item.QueueByteCount()
		if sequence.receiveContractMissing(item.messageId, contractId) {
			t.Errorf("the request for Pack %d behind the head was answered", item.sequenceNumber)
		}
		if item.head || item.hasContractFrame || item.recoveryKind == sendRecoveryContractMissing ||
			!bytes.Equal(item.transferFrameBytes, wire) || item.QueueByteCount() != queueByteCount {
			t.Errorf("Pack %d behind the head was rebuilt as a second head", item.sequenceNumber)
		}
	}
	if after := budget.UsedByteCount(); after != used {
		t.Errorf("requests behind the head took %d more of the budget", after-used)
	}
	if after := reserve.ReservedByteCount(); after != reserved {
		t.Errorf("requests behind the head took %d of the %d rewrite reserve", reserved-after, reserved)
	}
	head := sequence.sendItems[0]
	if !sequence.receiveContractMissing(head.messageId, contractId) || !head.head || !head.hasContractFrame {
		t.Error("the request for the head was not answered with the full contract")
	}
	sequence.releaseRetainedSendItems(context.Canceled)
	assertRetainedBudgetBalance(t, budget)
}

// The contents of the test messages in a Pack.
func contractMissingHeadTestContents(pack *protocol.Pack) []string {
	var contents []string
	for _, frame := range pack.GetFrames() {
		if frame.MessageType != protocol.MessageType_TestSimpleMessage {
			continue
		}
		if message, err := FromFrame(frame); err == nil {
			if simple, ok := message.(*protocol.SimpleMessage); ok {
				contents = append(contents, simple.Content)
			}
		}
	}
	return contents
}

// The contract a head names, by its compact id or its full frame.
func contractMissingHeadTestContractId(pack *protocol.Pack) (Id, bool) {
	if contractId, err := IdFromBytes(pack.GetContractId()); err == nil {
		return contractId, true
	}
	if pack.GetContractFrame() == nil {
		return Id{}, false
	}
	var contract protocol.Contract
	if proto.Unmarshal(pack.GetContractFrame().MessageBytes, &contract) != nil {
		return Id{}, false
	}
	var storedContract protocol.StoredContract
	if proto.Unmarshal(contract.StoredContractBytes, &storedContract) != nil {
		return Id{}, false
	}
	contractId, err := IdFromBytes(storedContract.ContractId)
	return contractId, err == nil
}

// A peer asks for the contract of a Pack behind the head, a Pack it lost on
// the way, as was the Pack before it, while the head is not yet
// acknowledged. The sender writes no second head for it, and once the
// acknowledgements arrive both lost Packs go out again through their normal
// resends, so the receiver delivers every message once, in order. A second
// head would have moved the receiver past the earlier lost Pack, which it
// then takes for a retransmit and acknowledges without delivering it.
// Production clients, signed contracts and wire codecs; fake time.
func TestSendSequenceDeliversAPackBehindTheHeadWhoseContractRequestItIgnores(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		settings := func() *ClientSettings {
			value := DefaultClientSettingsWithBufferSize(64)
			value.Log = NewNoopLogger()
			value.EncryptionSettings.Mode = EncryptionModeOff
			value.EncryptionSettings.EncryptionControlUseCompanion = false
			// Synctest starts before the production activation date. Require
			// real contracts at that synthetic time instead of exercising legacy.
			value.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Unix(1, 0)
			value.ContractManagerSettings.NetworkEventTimeChangeHmac = time.Unix(1, 0)
			value.ContractManagerSettings.LegacyCreateContract = false
			value.ReceiveBufferSettings.AckCompressTimeout = 0
			value.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
			return value
		}
		senderId, receiverId := NewId(), NewId()
		var sender, receiver *Client
		sender = NewClient(ctx, senderId, &idleContractTestOob{sourceId: senderId, peer: func() *Client { return receiver }}, settings())
		receiver = NewClient(ctx, receiverId, &idleContractTestOob{sourceId: receiverId, peer: func() *Client { return sender }}, settings())

		senderOut, forward := make(chan []byte, 64), make(chan []byte, 64)
		reverse, reverseDelivered := make(chan []byte, 64), make(chan []byte, 64)
		const lostContent = "lost"
		var mutex sync.Mutex
		var lostPack *protocol.Pack
		// the first copy of each is lost on the way
		lostOnce := map[string]bool{"b": true, lostContent: true}
		var lostCopies int
		var headContractId Id
		var headContractIdSet bool
		var requests int
		var coalesced bool
		forwardDone := make(chan struct{})
		go func() {
			defer close(forwardDone)
			for {
				select {
				case <-ctx.Done():
					return
				case wire := <-senderOut:
					var transferFrame protocol.TransferFrame
					drop := false
					if proto.Unmarshal(wire, &transferFrame) == nil && transferFrame.GetPack() != nil {
						pack := transferFrame.GetPack()
						contents := contractMissingHeadTestContents(pack)
						content := ""
						if len(contents) == 1 {
							content = contents[0]
						}
						mutex.Lock()
						if 1 < len(contents) {
							coalesced = true
						}
						switch {
						case lostOnce[content]:
							delete(lostOnce, content)
							drop = true
							if content == lostContent {
								lostPack = pack
							}
						case content == lostContent:
							lostCopies += 1
						case content == "a" && pack.GetHead():
							headContractId, headContractIdSet = contractMissingHeadTestContractId(pack)
						}
						mutex.Unlock()
					}
					if drop {
						MessagePoolReturn(wire)
						continue
					}
					select {
					case forward <- wire:
					case <-ctx.Done():
						MessagePoolReturn(wire)
						return
					}
				}
			}
		}()
		// true holds the receiver's acknowledgements, false lets them and
		// those held go. A contract request always goes.
		holdAcks := make(chan bool)
		reverseDone := make(chan struct{})
		go func() {
			defer close(reverseDone)
			var held [][]byte
			holding := false
			deliver := func(wire []byte) bool {
				select {
				case reverseDelivered <- wire:
					return true
				case <-ctx.Done():
					MessagePoolReturn(wire)
					return false
				}
			}
			defer func() {
				for _, wire := range held {
					MessagePoolReturn(wire)
				}
			}()
			for {
				select {
				case <-ctx.Done():
					return
				case holding = <-holdAcks:
					if !holding {
						for len(held) != 0 {
							wire := held[0]
							held = held[1:]
							if !deliver(wire) {
								return
							}
						}
					}
				case wire := <-reverse:
					var transferFrame protocol.TransferFrame
					if proto.Unmarshal(wire, &transferFrame) == nil && len(transferFrame.GetAck().GetMissingContractId()) != 0 {
						mutex.Lock()
						requests += 1
						mutex.Unlock()
					} else if holding {
						held = append(held, wire)
						continue
					}
					if !deliver(wire) {
						return
					}
				}
			}
		}()
		defer func() {
			cancel()
			<-forwardDone
			<-reverseDone
			owner, release := context.WithTimeout(context.Background(), 5*time.Second)
			defer release()
			for _, client := range []*Client{sender, receiver} {
				if err := client.CloseAndWait(owner); err != nil {
					t.Error(err)
				}
			}
			for _, route := range []chan []byte{senderOut, forward, reverse, reverseDelivered} {
				for len(route) != 0 {
					MessagePoolReturn(<-route)
				}
			}
		}()
		sender.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{senderOut})
		receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{forward})
		receiver.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{reverse})
		sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{reverseDelivered})
		for _, client := range []*Client{sender, receiver} {
			client.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
		}
		var delivered []string
		receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			for _, frame := range frames {
				if frame.MessageType != protocol.MessageType_TestSimpleMessage {
					continue
				}
				if message, err := FromFrame(frame); err == nil {
					mutex.Lock()
					delivered = append(delivered, message.(*protocol.SimpleMessage).Content)
					mutex.Unlock()
				}
			}
		})
		startSend := func(content string) chan error {
			ack := make(chan error, 1)
			frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content})
			if !sender.SendWithTimeout(frame, receiverId, func(err error) { ack <- err }, 5*time.Second) {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatal("send was not admitted")
			}
			return ack
		}
		finishSend := func(content string, ack chan error) {
			select {
			case err := <-ack:
				if err != nil {
					t.Fatalf("%q failed: %v", content, err)
				}
			case <-time.After(70 * time.Second):
				t.Fatalf("%q has no acknowledgement", content)
			}
		}
		// a prefix acknowledged in full opens the contract, so a head names
		// it by id
		expected := []string{}
		for number := range 3 {
			content := fmt.Sprintf("prefix-%d", number)
			finishSend(content, startSend(content))
			expected = append(expected, content)
		}
		synctest.Wait()

		holdAcks <- true
		contents := []string{"a", "b", lostContent, "d"}
		acks := []chan error{}
		for _, content := range contents {
			// each its own Pack
			acks = append(acks, startSend(content))
			synctest.Wait()
		}
		mutex.Lock()
		pack, contractId, contractIdSet, packed, unlost := lostPack, headContractId, headContractIdSet, coalesced, len(lostOnce)
		mutex.Unlock()
		if packed {
			t.Fatal("the fixture's messages shared a Pack")
		}
		if pack == nil || unlost != 0 || !contractIdSet {
			t.Fatalf("the fixture lost no two Packs behind a head naming its contract: lost=%v unlost=%d head contract=%v", pack != nil, unlost, contractIdSet)
		}
		if pack.GetHead() {
			t.Fatal("the lost Pack was sent as a head")
		}
		receiveSequence := func() *ReceiveSequence {
			receiver.receiveBuffer.mutex.Lock()
			defer receiver.receiveBuffer.mutex.Unlock()
			for id, sequence := range receiver.receiveBuffer.receiveSequences {
				if id.SequenceId == RequireIdFromBytes(pack.SequenceId) {
					return sequence
				}
			}
			return nil
		}()
		if receiveSequence == nil {
			t.Fatal("the fixture has no receive sequence")
		}

		// the peer asks for the lost Pack's contract while its head waits
		// for an acknowledgement
		receiveSequence.sendContractMissing(pack.SequenceNumber, RequireIdFromBytes(pack.MessageId), contractId, false, TransportTypeUnknown)
		synctest.Wait()
		mutex.Lock()
		requestCount, copies := requests, lostCopies
		mutex.Unlock()
		if requestCount != 1 {
			t.Fatalf("%d contract requests reached the sender, want 1", requestCount)
		}
		if writes := sender.missingContractWriteCount.Load(); writes != 0 || copies != 0 {
			// what the receiver then delivers is checked below
			t.Errorf("the sender rebuilt the Pack behind the head: %d contract rewrites written, %d copies sent", writes, copies)
		}

		holdAcks <- false
		for index, content := range contents {
			finishSend(content, acks[index])
		}
		synctest.Wait()
		expected = append(expected, contents...)
		mutex.Lock()
		defer mutex.Unlock()
		if !slices.Equal(delivered, expected) {
			t.Fatalf("delivered %v, want each once in order %v", delivered, expected)
		}
		if lostCopies == 0 {
			t.Fatal("the lost Pack was delivered without being sent again")
		}
	})
}

package connect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// Two clients that require encryption, and a wire between them on which the test loses, keeps, repeats and adds frames.

func newSealedReceiptsPair(t *testing.T, sealReceipts [2]bool, configure func(int, *ClientSettings)) *tlsWirePair {
	t.Helper()
	return newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, s *ClientSettings) {
		s.EncryptionSettings.SealReceipts = sealReceipts[side]
		if configure != nil {
			configure(side, s)
		}
	})
}

// The frame that wire carries, opened where one of the pair's keys opens it, and whether it was sealed.
func (self *tlsWirePair) open(wire []byte) (*protocol.TransferFrame, bool) {
	frame := &protocol.TransferFrame{}
	if err := proto.Unmarshal(wire, frame); err != nil {
		self.t.Error(err)
		return frame, false
	}
	if len(frame.EncryptedTransferFrame) == 0 {
		return frame, false
	}
	for side, client := range self.clients {
		for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
			session := client.EncryptionSessionManager().Lookup(self.ids[1-side], role, false)
			if session == nil {
				continue
			}
			cipher := session.Cipher()
			if cipher == nil {
				continue
			}
			if opened, err := cipher.Open(frame.EncryptedTransferFrame); err == nil {
				inner := &protocol.TransferFrame{}
				err = proto.Unmarshal(opened, inner)
				MessagePoolReturn(opened)
				if err != nil {
					self.t.Error(err)
				}
				return inner, true
			}
		}
	}
	return frame, true
}

// Notes what goes over the wire between two clients whose receipts are sealed.
type sealedReceiptsLog struct {
	pair *tlsWirePair
	// the sequence that the first client sends its messages on, and the last number it wrote on it
	sequenceId Id
	number     uint64
	// the ids and numbers of the Packs that came in plaintext, and the ids of the sealed ones
	plaintextIds     map[Id]bool
	plaintextNumbers map[uint64]bool
	sealedIds        map[Id]bool
	// receipts to the first client: sealed cumulative ones with their lists, and the ids that ones in plaintext name
	lists    [][]uint64
	readable []Id
	// the highest number before which the first client heard of plaintext ones
	heard uint64
	// what the wire carried, for a test that fails
	lines     []string
	startTime time.Time
}

func newSealedReceiptsLog(pair *tlsWirePair) *sealedReceiptsLog {
	log := &sealedReceiptsLog{pair: pair, plaintextIds: map[Id]bool{}, plaintextNumbers: map[uint64]bool{}, sealedIds: map[Id]bool{}, startTime: time.Now()}
	pair.t.Cleanup(func() {
		if pair.t.Failed() {
			for _, line := range log.lines[max(0, len(log.lines)-100):] {
				pair.t.Log(line)
			}
		}
	})
	return log
}

// Called under the pair's wireLock.
func (self *sealedReceiptsLog) note(side int, wire []byte) (*protocol.TransferFrame, bool) {
	frame, sealed := self.pair.open(wire)
	if wrapped := frame.Frame; frame.Pack == nil && wrapped != nil && wrapped.MessageType == protocol.MessageType_TransferPack {
		// a client of protocol version 1 writes its Pack in a frame
		frame.Pack = &protocol.Pack{}
		if err := proto.Unmarshal(wrapped.MessageBytes, frame.Pack); err != nil {
			self.pair.t.Error(err)
		}
	}
	if pack := frame.Pack; pack != nil && !pack.Nack {
		messageId, sequenceId := RequireIdFromBytes(pack.MessageId), RequireIdFromBytes(pack.SequenceId)
		if sealed {
			self.sealedIds[messageId] = true
		} else {
			self.plaintextIds[messageId] = true
		}
		if side == 0 {
			if 0 < len(tlsWireApplicationLabels(self.pair.t, pack.Frames)) {
				self.sequenceId = sequenceId
			}
			if sequenceId == self.sequenceId {
				self.number = max(self.number, pack.SequenceNumber)
				if pack.PlaintextHeard != 0 {
					self.heard = max(self.heard, pack.SequenceNumber+1-uint64(pack.PlaintextHeard))
				}
			}
			if !sealed {
				self.plaintextNumbers[pack.SequenceNumber] = true
			}
		}
		self.lines = append(self.lines, fmt.Sprintf("%s from %d: Pack %s number %d of %s sealed %t head %t heard %d", time.Since(self.startTime), side, messageId, pack.SequenceNumber, sequenceId, sealed, pack.Head, pack.PlaintextHeard))
	}
	if ack := frame.Ack; ack != nil {
		messageId := RequireIdFromBytes(ack.MessageId)
		if side == 1 {
			if !sealed {
				self.readable = append(self.readable, messageId)
			} else if !ack.Selective && RequireIdFromBytes(ack.SequenceId) == self.sequenceId {
				self.lists = append(self.lists, ack.PlaintextSequenceRanges.GetNumbers())
			}
		}
		self.lines = append(self.lines, fmt.Sprintf("%s from %d: receipt of %s sealed %t selective %t for sealed %t lists %v held %v nothing %t", time.Since(self.startTime), side, messageId, sealed, ack.Selective, self.sealedIds[messageId], ack.PlaintextSequenceRanges.GetNumbers(), ack.Held, ack.NothingDelivered))
	}
	return frame, sealed
}

// Puts a frame of the test's own on the wire to the client of side.
func (self *tlsWirePair) write(side int, frame *protocol.TransferFrame) {
	self.t.Helper()
	wire, err := ProtoMarshal(frame)
	if err != nil {
		self.t.Fatal(err)
	}
	self.carry(side, wire)
}

func (self *tlsWirePair) carry(side int, wire []byte) {
	select {
	case self.in[side] <- wire:
	case <-self.ctx.Done():
		MessagePoolReturn(wire)
	}
}

// Puts an empty Pack of the test's own on the wire to the client of side.
func (self *tlsWirePair) writePack(side int, sequenceId Id, number uint64, head bool) Id {
	self.t.Helper()
	messageId := NewId()
	self.write(side, &protocol.TransferFrame{
		TransferPath: sendTransferPath(self.ids[1-side], DestinationId(self.ids[side])).ToProtobuf(),
		Pack:         &protocol.Pack{MessageId: messageId.Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: number, Head: head},
	})
	return messageId
}

// Puts a receipt of the test's own on the wire to the client of side.
func (self *tlsWirePair) writeReceipt(side int, messageId Id, sequenceId Id, selective bool) {
	self.t.Helper()
	self.write(side, &protocol.TransferFrame{
		TransferPath: sendTransferPath(self.ids[1-side], DestinationId(self.ids[side])).ToProtobuf(),
		Ack:          &protocol.Ack{MessageId: messageId.Bytes(), SequenceId: sequenceId.Bytes(), Selective: selective},
	})
}

// Sends label from the client of side and answers what its callback hears.
func (self *tlsWirePair) sendFrom(side int, label string, opts ...any) <-chan error {
	frame := requiredGateFrame(self.t, label)
	receipt := make(chan error, 2)
	client := self.clients[side]
	go func() {
		ok, err := client.SendWithTimeoutDetailed(frame, self.ids[1-side], func(err error) { receipt <- err; self.signal() }, -1, opts...)
		if !ok || err != nil {
			MessagePoolReturn(frame.MessageBytes)
			receipt <- fmt.Errorf("send %q was refused: %v", label, err)
			self.signal()
		}
	}()
	return receipt
}

// Sends label from the client of side and fails unless it is delivered and acknowledged. What the wire then still carries
// has come to rest.
func (self *tlsWirePair) requireReaches(side int, label string) {
	self.t.Helper()
	select {
	case err := <-self.sendFrom(side, label):
		if err != nil {
			self.t.Fatalf("%q ended with %v", label, err)
		}
	case <-time.After(10 * time.Second):
		self.t.Fatalf("%q was not acknowledged", label)
	}
	if !slices.Contains(self.deliveries(1-side), label) {
		self.t.Fatalf("%q was acknowledged and not delivered", label)
	}
	synctest.Wait()
}

func requireNoResult(t *testing.T, what string, receipt <-chan error) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-receipt:
		t.Fatalf("%s ended with %v", what, err)
	default:
	}
}

// A sealed message that its receiver never had is not acknowledged by a receipt in plaintext, whatever it names, and its
// sender hears from the first sealed one that it was not delivered. With a message after it and with none.
func TestSealedMessageIsAcknowledgedBySealedReceiptsOnly(t *testing.T) {
	for _, followed := range []bool{true, false} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
			defer p.close()
			p.requireReaches(0, "first")
			messageIds, sequenceId, number := map[string]Id{}, Id{}, uint64(0)
			p.setWirePolicy(func(side int, wire []byte) bool {
				if side == 1 {
					return false
				}
				frame, _ := p.open(wire)
				for _, label := range tlsWireApplicationLabels(t, frame.GetPack().GetFrames()) {
					messageIds[label] = RequireIdFromBytes(frame.Pack.MessageId)
					if label == "lost" {
						sequenceId, number = RequireIdFromBytes(frame.Pack.SequenceId), frame.Pack.SequenceNumber
						return false
					}
				}
				return true
			})
			lost := p.sendFrom(0, "lost")
			p.await("the message on the wire", func() bool { return 0 < number })
			p.writePack(1, sequenceId, number, true)
			synctest.Wait()
			ends := map[string]<-chan error{"lost": lost}
			if followed {
				ends["after"] = p.sendFrom(0, "after")
				p.await("the message after", func() bool { return slices.Contains(p.deliveries(1), "after") })
			}
			for label, end := range ends {
				for _, selective := range []bool{true, false} {
					p.writeReceipt(0, messageIds[label], sequenceId, selective)
					requireNoResult(t, label, end)
				}
			}
			p.setWirePolicy(nil)
			if err := p.waitResult("the end of the lost message", lost); !errors.Is(err, errSendNotDelivered) {
				t.Fatalf("the lost message ended with %v", err)
			}
			if followed {
				if err := p.waitResult("the receipt of the message after", ends["after"]); err != nil {
					t.Fatal(err)
				}
			}
			p.requireReaches(0, "next")
			if slices.Contains(p.deliveries(1), "lost") {
				t.Fatal("the lost message was delivered")
			}
		})
	}
}

// A receipt in plaintext that says a sealed message is held there marks nothing. The message is written again as if there had
// been none, and arrives.
func TestGroupedReceiptInPlaintextHoldsNoSealedMessage(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
		defer p.close()
		p.requireReaches(0, "first")
		receipt, messageId, sequenceId, number := p.sendLost("waits")
		ranges := varints(0, number+2)
		for order, named := range []Id{NewId(), messageId} {
			p.write(0, &protocol.TransferFrame{
				TransferPath: sendTransferPath(p.ids[1], DestinationId(p.ids[0])).ToProtobuf(),
				Ack: &protocol.Ack{MessageId: named.Bytes(), SequenceId: sequenceId.Bytes(), Selective: order == 1,
					Held: &protocol.HeldMessages{Receiver: 7, Order: uint64(order + 1), Ranges: ranges}},
			})
			requireNoResult(t, "waits", receipt)
			sequences := p.clients[0].sendBuffer
			unmarked := false
			sequences.mutex.Lock()
			for _, sequence := range sequences.sendSequences {
				sequence.resendQueue.stateLock.Lock()
				item := sequence.resendQueue.messageIdItems[messageId]
				unmarked = unmarked || item != nil && !item.selectiveAcked
				sequence.resendQueue.stateLock.Unlock()
			}
			sequences.mutex.Unlock()
			if !unmarked {
				t.Fatal("the sealed message is marked as held there")
			}
		}
		p.setWirePolicy(nil)
		if err := p.waitResult("the receipt of the message that waited", receipt); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(p.deliveries(1), "waits") {
			t.Fatal("the message was not delivered")
		}
	})
}

// Every receipt that follows the first sealed Pack of a sequence is sealed. A Pack in plaintext beside it has one of its own,
// in plaintext, that names it.
func TestReceiptsOfSealedPacksAreSealed(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
		defer p.close()
		log := newSealedReceiptsLog(p)
		p.setWirePolicy(func(side int, wire []byte) bool {
			log.note(side, wire)
			return true
		})
		for i := range 20 {
			p.requireReaches(0, fmt.Sprintf("message %d", i))
		}
		if len(log.lists) == 0 {
			t.Fatalf("no receipt of 20 sealed messages is sealed")
		}
		own := p.writePack(1, log.sequenceId, log.number, true)
		p.await("the receipt of the Pack in plaintext", func() bool { return slices.Contains(log.readable, own) })
		p.requireReaches(0, "after")
		for _, messageId := range log.readable {
			if messageId != own && !log.plaintextIds[messageId] {
				t.Fatalf("a receipt in plaintext names a sealed Pack")
			}
		}
	})
}

// Two clients whose first one has sent a sealed message and, after it on the same sequence, Packs of its own in plaintext. The
// test holds the receipts of it all and gives them to the first client in one go: it takes both before it applies either.
type receiptsTogether struct {
	*tlsWirePair
	log *sealedReceiptsLog
	// what the wire carried of the sequence since: its Packs, and the last cumulative receipt of either kind, which the wire
	// did not give to the first client
	packs            []*protocol.Pack
	sealedReceipt    []byte
	plaintextReceipt []byte
	// labels whose Packs the wire loses
	lost []string
	// the send loop of the first client stops here once armed
	armed   atomic.Bool
	barrier *ackHandoffLifetimeBarrier
}

func newReceiptsTogether(t *testing.T) *receiptsTogether {
	t.Helper()
	together := &receiptsTogether{barrier: newAckHandoffLifetimeBarrier()}
	together.tlsWirePair = newSealedReceiptsPair(t, [2]bool{true, true}, func(side int, s *ClientSettings) {
		if side == 0 {
			s.SendBufferSettings.afterTakePendingEvictionsForTest = func(sendSequenceId) {
				if together.armed.Load() {
					together.barrier.wait()
				}
			}
		}
	})
	together.log = newSealedReceiptsLog(together.tlsWirePair)
	together.setWirePolicy(func(side int, wire []byte) bool {
		together.log.note(side, wire)
		return true
	})
	together.requireReaches(0, "first")
	// its answer to the list of the first receipt
	together.requireReaches(0, "second")
	together.setWirePolicy(func(side int, wire []byte) bool {
		frame, sealed := together.log.note(side, wire)
		if pack := frame.Pack; side == 0 && pack != nil && RequireIdFromBytes(pack.SequenceId) == together.log.sequenceId {
			together.packs = append(together.packs, pack)
			return !slices.ContainsFunc(tlsWireApplicationLabels(t, pack.Frames), func(label string) bool {
				return slices.Contains(together.lost, label)
			})
		}
		if ack := frame.Ack; side == 1 && ack != nil && RequireIdFromBytes(ack.SequenceId) == together.log.sequenceId {
			if ack.Selective {
				return false
			}
			if sealed {
				together.sealedReceipt = bytes.Clone(wire)
			} else {
				together.plaintextReceipt = bytes.Clone(wire)
			}
			return false
		}
		return true
	})
	return together
}

// The Pack that carried label, nil for none so far. Called under the pair's wireLock.
func (self *receiptsTogether) packOf(label string) *protocol.Pack {
	for _, pack := range self.packs {
		if slices.Contains(tlsWireApplicationLabels(self.t, pack.Frames), label) {
			return pack
		}
	}
	return nil
}

// Whether receipt is there and names pack. Called under the pair's wireLock.
func (self *receiptsTogether) names(receipt []byte, pack *protocol.Pack) bool {
	if receipt == nil || pack == nil {
		return false
	}
	frame, _ := self.open(receipt)
	return bytes.Equal(frame.GetAck().GetMessageId(), pack.MessageId)
}

func (self *receiptsTogether) closeAll() {
	self.barrier.close()
	self.close()
}

// Sends a control in plaintext after what the first client sent before, and answers its Pack.
func (self *receiptsTogether) sendControl() *protocol.Pack {
	self.t.Helper()
	self.wireLock.Lock()
	before := self.log.number
	self.wireLock.Unlock()
	if !self.clients[0].sendBuffer.SendEncryptedControl(self.ctx, self.ids[1], sequenceTlsRoleClient, &protocol.EncryptedControl{}, false, false, false, false) {
		self.t.Fatal("the control was refused")
	}
	var control *protocol.Pack
	self.await("the control on the wire", func() bool {
		for _, pack := range self.packs {
			if pack.SequenceNumber == before+1 && self.log.plaintextIds[RequireIdFromBytes(pack.MessageId)] {
				control = pack
			}
		}
		return control != nil
	})
	return control
}

// Gives both receipts to the first client. Its send loop applies nothing before it has taken them.
func (self *receiptsTogether) giveReceipts(sealed []byte, plaintext []byte) {
	self.t.Helper()
	synctest.Wait()
	self.armed.Store(true)
	self.carry(0, MessagePoolCopy(sealed))
	self.barrier.requireReached(self.t)
	self.carry(0, MessagePoolCopy(plaintext))
	synctest.Wait()
	self.wireLock.Lock()
	self.packs = nil
	self.wireLock.Unlock()
	self.barrier.close()
	synctest.Wait()
}

// A receiver writes the receipt of a sealed message first and then the one of the Packs in plaintext that follow it. Where the
// sender takes both before it applies either they leave nothing outstanding: it writes none of it again, and its next message
// is the head of what it has out.
func TestReceiptsThatComeTogetherLeaveNothingOutstanding(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newReceiptsTogether(t)
		defer p.closeAll()
		sealed := p.sendFrom(0, "sealed")
		p.await("the sealed message", func() bool { return slices.Contains(p.deliveries(1), "sealed") })
		p.sendControl()
		last := p.sendControl()
		p.await("both receipts", func() bool {
			return p.names(p.sealedReceipt, p.packOf("sealed")) && p.names(p.plaintextReceipt, last)
		})
		p.giveReceipts(p.sealedReceipt, p.plaintextReceipt)
		if err := p.waitResult("the end of the sealed message", sealed); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		p.wireLock.Lock()
		again := slices.Clone(p.packs)
		p.wireLock.Unlock()
		for _, pack := range again {
			t.Errorf("Pack %d was acknowledged and written again", pack.SequenceNumber)
		}
		p.sendFrom(0, "next")
		p.await("the next message", func() bool { return slices.Contains(p.deliveries(1), "next") })
		p.wireLock.Lock()
		next := p.packs[len(again)]
		p.wireLock.Unlock()
		if next.SequenceNumber != last.SequenceNumber+1 || !next.Head {
			t.Fatalf("the message after Pack %d has the number %d, head %t", last.SequenceNumber, next.SequenceNumber, next.Head)
		}
	})
}

// Of a sealed message after the one that the sealed receipt names, a receipt in plaintext that comes together with it says
// nothing. The message stays outstanding until it is delivered.
func TestReceiptsThatComeTogetherLeaveALaterSealedMessageOutstanding(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newReceiptsTogether(t)
		defer p.closeAll()
		sealed := p.sendFrom(0, "sealed")
		p.await("the receipt of the sealed message", func() bool { return p.names(p.sealedReceipt, p.packOf("sealed")) })
		p.wireLock.Lock()
		p.lost = []string{"later"}
		p.wireLock.Unlock()
		later := p.sendFrom(0, "later")
		p.await("the later message on the wire", func() bool { return p.packOf("later") != nil })
		control := p.sendControl()
		plaintext, err := proto.Marshal(&protocol.TransferFrame{
			TransferPath: sendTransferPath(p.ids[1], DestinationId(p.ids[0])).ToProtobuf(),
			Ack:          &protocol.Ack{MessageId: control.MessageId, SequenceId: control.SequenceId},
		})
		if err != nil {
			t.Fatal(err)
		}
		p.giveReceipts(p.sealedReceipt, plaintext)
		if err := p.waitResult("the end of the sealed message", sealed); err != nil {
			t.Fatal(err)
		}
		requireNoResult(t, "the later message", later)
		p.setWirePolicy(nil)
		if err := p.waitResult("the end of the later message", later); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(p.deliveries(1), "later") {
			t.Fatal("the later message was acknowledged and not delivered")
		}
	})
}

// The receiver lists the numbers it went past without a sealed Pack in each sealed cumulative receipt until its sender
// answers, and in none after that.
func TestSealedReceiptsListPlaintextNumbersUntilHeard(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
		defer p.close()
		log := newSealedReceiptsLog(p)
		p.setWirePolicy(func(side int, wire []byte) bool {
			_, sealed := log.note(side, wire)
			return side == 0 || !sealed || 3 < len(log.lists)
		})
		p.requireReaches(0, "first")
		if len(log.lists) != 4 || log.heard != 0 {
			t.Fatalf("%d receipts before the first that was heard", len(log.lists))
		}
		before := uint64(0)
		for _, list := range log.lists {
			for r := range slices.Chunk(list, 2) {
				for number := r[0]; number < r[0]+r[1]; number += 1 {
					if !log.plaintextNumbers[number] {
						t.Fatalf("a receipt lists %d, which came sealed", number)
					}
				}
				before = r[0] + r[1]
			}
			if len(list) == 0 || list[0] != 0 {
				t.Fatalf("a receipt lists %v before its sender answered", list)
			}
		}
		p.requireReaches(0, "second")
		p.requireReaches(0, "third")
		if log.heard < before {
			t.Fatalf("the sender answered numbers before %d and not before %d", log.heard, before)
		}
		if last := log.lists[len(log.lists)-1]; len(last) != 0 {
			t.Fatalf("a receipt lists %v after its sender answered", last)
		}
	})
}

// A Pack that asks for no receipt has no number to answer the list by, and carries no answer, in either way a Pack is
// written. Its two frames go through the sequence, since a single one is written on the caller's goroutine
// (writeNoAckFastPath), which has no list to answer.
func TestUnacknowledgedPackAnswersNoList(t *testing.T) {
	for _, version := range []int{1, DefaultSendBufferSettings().ProtocolVersion} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			p := newSealedReceiptsPair(t, [2]bool{true, true}, func(_ int, s *ClientSettings) {
				s.SendBufferSettings.ProtocolVersion = version
			})
			defer p.close()
			log := newSealedReceiptsLog(p)
			sentCount, answerCount := 0, 0
			p.setWirePolicy(func(side int, wire []byte) bool {
				if frame, _ := log.note(side, wire); side == 0 && frame.GetPack().GetNack() {
					sentCount += 1
					if frame.Pack.PlaintextHeard != 0 {
						answerCount += 1
					}
				}
				return true
			})
			p.requireReaches(0, "first")
			if len(log.lists) == 0 || len(log.lists[len(log.lists)-1]) == 0 {
				t.Fatalf("version %d: the receipts of the first message list %v", version, log.lists)
			}
			written := make(chan error, 2)
			frames := []*protocol.Frame{requiredGateFrame(t, "no receipt"), requiredGateFrame(t, "nor this")}
			go func() {
				if !p.clients[0].SendMultiWithTimeout(frames, p.ids[1], func(err error) { written <- err }, -1, NoAck()) {
					for _, frame := range frames {
						MessagePoolReturn(frame.MessageBytes)
					}
					written <- errors.New("the send was refused")
				}
			}()
			if err := p.waitResult("the write of the messages without a receipt", written); err != nil {
				t.Fatal(err)
			}
			p.await("the messages without a receipt", func() bool { return slices.Contains(p.deliveries(1), "nor this") })
			if p.clients[0].ReceiveStats().SendNoAckFastPathWriteCount != 0 {
				t.Fatal("the messages without a receipt did not go through their sequence")
			}
			if sentCount == 0 || answerCount != 0 {
				t.Fatalf("version %d: %d of %d Packs without a receipt answer the list", version, answerCount, sentCount)
			}
			p.requireReaches(0, "second")
			if log.heard == 0 {
				t.Fatalf("version %d: no Pack answers the list", version)
			}
		})
	}
}

// The receiver lists no more runs of plaintext numbers than its bound, and what is sealed goes on beside any number of them.
func TestPlaintextNumbersStayWithinTheirBound(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		const bound = 3
		p := newSealedReceiptsPair(t, [2]bool{true, true}, func(_ int, s *ClientSettings) {
			s.ReceiveBufferSettings.PlaintextNumberRangeCount = bound
		})
		defer p.close()
		log := newSealedReceiptsLog(p)
		silent := false
		p.setWirePolicy(func(side int, wire []byte) bool {
			log.note(side, wire)
			return side == 0 || !silent
		})
		p.requireReaches(0, "first")
		p.requireReaches(0, "second")
		p.wireLock.Lock()
		silent = true
		p.wireLock.Unlock()
		sent := []<-chan error{}
		for i := range 3 * bound {
			// one after the other, for two that wait together can go in one Pack
			for _, label := range []string{"message %d", "message %d too"} {
				sent = append(sent, p.sendFrom(0, fmt.Sprintf(label, i)))
				synctest.Wait()
			}
			// it takes the number of the next message, and the one after that is delivered
			p.writePack(1, log.sequenceId, log.number+1, false)
			// past the time that receipts are put together for
			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
		}
		longest := 0
		for _, list := range log.lists {
			longest = max(longest, len(list)/2)
		}
		if longest != bound {
			t.Fatalf("a receipt lists %d runs of numbers, for a bound of %d", longest, bound)
		}
		p.wireLock.Lock()
		silent = false
		p.wireLock.Unlock()
		for i, receipt := range sent {
			label := fmt.Sprintf("message %d", i/2)
			if i%2 == 1 {
				label += " too"
			}
			err := p.waitResult("the end of "+label, receipt)
			if delivered := slices.Contains(p.deliveries(1), label); delivered != (err == nil) {
				t.Fatalf("%s: delivered %t and ended with %v", label, delivered, err)
			}
		}
		p.requireReaches(0, "after")
	})
}

// A sender goes on after whatever numbers its receiver went past: of what it sends then nothing is lost.
func TestSenderGoesOnAfterPlaintextNumbers(t *testing.T) {
	for _, ahead := range []uint64{1, 1000, 1 << 40} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
			defer p.close()
			log := newSealedReceiptsLog(p)
			p.setWirePolicy(func(side int, wire []byte) bool {
				log.note(side, wire)
				return true
			})
			p.requireReaches(0, "first")
			p.writePack(1, log.sequenceId, log.number+ahead, true)
			synctest.Wait()
			if err := p.waitResult("the end of the next message", p.sendFrom(0, "next")); !errors.Is(err, errSendNotDelivered) {
				t.Fatalf("the message under a number that the receiver went past ended with %v", err)
			}
			for i := range 5 {
				p.requireReaches(0, fmt.Sprintf("message %d", i))
			}
		})
	}
}

// What the list becomes as numbers are passed and answered.
func TestPlaintextNumbers(t *testing.T) {
	type step struct {
		first, end uint64
		heard      uint64
		fits       bool
		want       []uint64
	}
	sequence := &ReceiveSequence{
		receiveBufferSettings: &ReceiveBufferSettings{PlaintextNumberRangeCount: 2},
		laneSequence:          &laneSequence{},
		ackWindow:             newSequenceAckWindow(),
		nextSequenceNumber:    3,
	}
	sequence.laneSequence.receiptsSealed.Store(true)
	sequence.adoptSealedReceipts()
	for i, s := range []step{
		{want: []uint64{0, 3}, fits: true},
		{first: 3, end: 4, want: []uint64{0, 4}, fits: true},
		{first: 6, end: 9, want: []uint64{0, 4, 6, 3}, fits: false},
		{first: 9, end: 10, want: []uint64{0, 4, 6, 4}, fits: false},
		{heard: 2, want: []uint64{2, 2, 6, 4}, fits: false},
		{heard: 4, want: []uint64{6, 4}, fits: true},
		{heard: 3, want: []uint64{6, 4}, fits: true},
		{heard: 10, want: nil, fits: true},
		{first: 12, end: 13, want: []uint64{12, 1}, fits: true},
	} {
		sequence.notePlaintextNumbers(s.first, s.end)
		if s.heard != 0 {
			// from a Pack a little after them, and from the one right after
			sender := &SendSequence{}
			sender.plaintextHeardBefore.Store(s.heard)
			for _, number := range []uint64{s.heard + 5, s.heard} {
				sequence.plaintextNumbersHeard(number, sender.plaintextHeard(number))
			}
		}
		if got := sequence.plaintextSequenceRanges(sequenceAck{}); !slices.Equal(got, s.want) {
			t.Fatalf("step %d: the list is %v and not %v", i, got, s.want)
		}
		if fits := sequence.plaintextNumberFits(20); fits != s.fits {
			t.Fatalf("step %d: another run fits %t", i, fits)
		}
	}
	sender := &SendSequence{}
	for _, answer := range []struct {
		before, number uint64
		heard          uint32
	}{{0, 7, 0}, {7, 7, 1}, {7, 9, 3}, {9, 7, 1}, {1, math.MaxUint32, math.MaxUint32}, {1, math.MaxUint32 + 1, 0}, {1, math.MaxUint64, 0}} {
		sender.plaintextHeardBefore.Store(answer.before)
		if heard := sender.plaintextHeard(answer.number); heard != answer.heard {
			t.Fatalf("Pack %d answers numbers before %d by %d and not %d", answer.number, answer.before, heard, answer.heard)
		}
	}
	for _, ack := range []sequenceAck{{unwrapped: true}, {selective: true}, {contractMissing: true}} {
		if got := sequence.plaintextSequenceRanges(ack); got != nil {
			t.Fatalf("the receipt %+v lists %v", ack, got)
		}
	}
}

// A sealed Pack that was handed over ahead of its order is no number that the receiver went past without one: not where a Pack
// in plaintext goes past it, and not where one comes with its number.
func TestPlaintextNumbersLeaveOutWhatWasDeliveredAhead(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, c := range []struct {
		number uint64
		want   []uint64
	}{{number: 2, want: []uint64{1, 1}}, {number: 3, want: []uint64{1, 1, 3, 1}}, {number: 5, want: []uint64{1, 1, 3, 3}}} {
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t, func(s *ClientSettings) {
				s.EncryptionSettings.Mode = EncryptionModeRequired
			})
			key := newReplacementSession(f).renew()
			key.receivedLanes.receiptsSealed = true
			sequenceId := NewId()
			f.sealedUnder = key.receivedLanes
			f.offer(sequenceId, 0, "zero")
			if got := f.offeredImmediately(sequenceId, 2, "two"); !slices.Equal(got, []string{"zero", "two"}) {
				t.Fatalf("delivered %q", got)
			}
			f.sealedUnder = nil
			f.handOff(&protocol.Pack{MessageId: NewId().Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: c.number, Head: true}, 0, "a Pack in plaintext")
			synctest.Wait()
			if got := f.sequence(sequenceId).plaintextSequenceRanges(sequenceAck{}); !slices.Equal(got, c.want) {
				t.Fatalf("after Pack %d in plaintext the list is %v and not %v", c.number, got, c.want)
			}
		})
	}
}

// A sealed Pack for delivery ahead of its order comes only once the worker went past its number and ended. The next worker, which
// an empty lane or the sequence's key opened, does not deliver it, says of it at no time that it arrived, and lists its number as
// one that no sealed Pack came under.
func TestPackThatAWorkerBeforeWentPastIsNotCalledDelivered(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, replaced := range []bool{false, true} {
		for number := range uint64(3) {
			for _, head := range []bool{false, true} {
				synctest.Test(t, func(t *testing.T) {
					f := newReplacementFixture(t, func(s *ClientSettings) {
						s.EncryptionSettings.Mode = EncryptionModeRequired
					})
					settings := f.client.receiveBuffer.receiveBufferSettings
					key := newReplacementSession(f).renew()
					key.receivedLanes.receiptsSealed = true
					sequenceId := NewId()
					offerPassed := func() {
						t.Helper()
						messageId := immediateMessageId(f.source.SourceId, sequenceId, number)
						f.sealedUnder = key.receivedLanes
						f.handOff(&protocol.Pack{MessageId: messageId.Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: number,
							Head: head, DeliverImmediately: true, Frames: []*protocol.Frame{{
								MessageType:  protocol.MessageType_IpIpPacketToProvider,
								MessageBytes: MessagePoolCopy([]byte("passed")),
							}}}, 0, "the Pack that the receiver went past")
						f.sealedUnder = nil
						synctest.Wait()
						if got := f.takeDelivered(); len(got) != 0 {
							t.Fatalf("Pack %d delivered %q after the receiver went past it", number, got)
						}
					}

					f.sealedUnder = key.receivedLanes
					for before := range number {
						f.requireOffered("a sealed Pack", sequenceId, before, "before", "before")
					}
					f.sealedUnder = nil
					f.handOff(&protocol.Pack{MessageId: NewId().Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: number, Head: true}, 0, "a Pack in plaintext")
					f.requireOfferedUnder(key.receivedLanes, "the sealed Pack after it", sequenceId, number+1, "after", "after")
					if replaced {
						f.handOff(&protocol.Pack{MessageId: NewId().Bytes(), SequenceId: NewId().Bytes(), SequenceNumber: 0, Head: true}, 0, "another sequence")
					} else {
						time.Sleep(settings.GapTimeout + settings.IdleTimeout)
					}
					synctest.Wait()
					if f.sequence(sequenceId) != nil {
						t.Fatal("the worker did not end")
					}
					f.takeAcks()

					newId := NewId()
					offerNew := func(head bool, want ...string) {
						t.Helper()
						f.sealedUnder = key.receivedLanes
						got := f.sent(newId, sequenceId, number+2, head, false, "new")
						f.sealedUnder = nil
						if !slices.Equal(got, want) {
							t.Fatalf("a new Pack of the sequence delivered %q and not %q", got, want)
						}
					}
					offerNew(false)
					time.Sleep(settings.SetBackSequenceTimeout)
					offerNew(false)
					if f.sequence(sequenceId) == nil {
						t.Fatal("the sequence was not taken up again")
					}
					offerPassed()
					offerPassed()
					// the sender has all before it acknowledged
					offerNew(true, "new")
					listed := false
					for _, ack := range f.takeAcks() {
						if ack.deliveredImmediately {
							t.Fatalf("a receipt says that Pack %d was delivered", number)
						}
						if ack.selective {
							continue
						}
						if !slices.Equal(ack.plaintextNumbers, []uint64{number, 1}) {
							t.Fatalf("a receipt past Pack %d lists %v", number, ack.plaintextNumbers)
						}
						listed = true
					}
					if !listed {
						t.Fatalf("no receipt says that the receiver went past Pack %d", number)
					}
				})
			}
		}
	}
}

// The receipts of a message that was delivered ahead of its order are lost, and the receiver goes past its number. Its sender
// hears that it arrived, and of the one before it, which was lost, that it did not.
func TestMessageDeliveredAheadIsNotCalledUndelivered(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
		defer p.close()
		log := newSealedReceiptsLog(p)
		silent, lostSeen := false, false
		p.setWirePolicy(func(side int, wire []byte) bool {
			frame, _ := log.note(side, wire)
			if side == 1 {
				return !silent
			}
			if silent && slices.Contains(tlsWireApplicationLabels(t, frame.GetPack().GetFrames()), "lost") {
				lostSeen = true
				return false
			}
			return true
		})
		p.requireReaches(0, "first")
		p.requireReaches(0, "second")
		setSilent := func(value bool) {
			p.wireLock.Lock()
			defer p.wireLock.Unlock()
			silent = value
		}
		setSilent(true)
		lost := p.sendFrom(0, "lost")
		p.await("the message that is lost", func() bool { return lostSeen })
		ahead := p.sendFrom(0, "ahead", DeliverImmediately())
		p.await("the message after it", func() bool { return slices.Contains(p.deliveries(1), "ahead") })
		p.writePack(1, log.sequenceId, log.number+1, true)
		synctest.Wait()
		setSilent(false)
		if err := p.waitResult("the end of the message that was delivered", ahead); err != nil {
			t.Fatalf("the message that was delivered ended with %v", err)
		}
		if err := p.waitResult("the end of the message that was lost", lost); !errors.Is(err, errSendNotDelivered) {
			t.Fatalf("the message that was lost ended with %v", err)
		}
		p.requireReaches(0, "next")
	})
}

// A sealed Pack that waits for the ones before it stays when one in plaintext comes with its number.
func TestHeldSealedPackStaysBesideAPlaintextOne(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, head := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t, func(s *ClientSettings) {
				s.EncryptionSettings.Mode = EncryptionModeRequired
			})
			session := newReplacementSession(f)
			key := session.renew()
			key.receivedLanes.receiptsSealed = true
			sequenceId := NewId()
			f.sealedUnder = key.receivedLanes
			f.offer(sequenceId, 0, "zero")
			held := f.offer(sequenceId, 2, "two")
			synctest.Wait()
			f.takeAcks()
			f.sealedUnder = nil
			f.handOff(&protocol.Pack{MessageId: NewId().Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: 2, Head: head}, 0, "a Pack in plaintext")
			synctest.Wait()
			for _, ack := range f.takeAcks() {
				if ack.messageId != held || !ack.selective {
					t.Fatalf("the receipt %+v is not the held Pack's", ack)
				}
			}
			f.sealedUnder = key.receivedLanes
			f.offer(sequenceId, 1, "one")
			synctest.Wait()
			if got := f.takeDelivered(); !slices.Equal(got, []string{"zero", "one", "two"}) {
				t.Fatalf("delivered %q", got)
			}
		})
	}
}

// A Pack that was acknowledged and then given up is told of in a sealed receipt once receipts go sealed, also where all that
// was delivered in order by then came in plaintext, as a handshake does.
func TestEvictionIsToldInASealedReceipt(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t, func(s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeRequired
		})
		key := newReplacementSession(f).renew()
		key.receivedLanes.receiptsSealed = true
		sequenceId := NewId()
		f.handOff(&protocol.Pack{MessageId: NewId().Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: 0, Head: true}, 0, "a Pack in plaintext")
		synctest.Wait()
		f.sealedUnder = key.receivedLanes
		f.offer(sequenceId, 2, "two")
		synctest.Wait()
		if acks := f.takeAcks(); len(acks) == 0 || acks[0].selective {
			t.Fatalf("the receipts before the notice are %+v", acks)
		}
		f.sequence(sequenceId).noteEviction(2)
		synctest.Wait()
		if told := f.takeSealedNotices(); !slices.Equal(told, []uint64{2}) {
			t.Fatalf("the receipts tell of %v, want the Pack that was given up", told)
		}
	})
}

// The numbers of the given-up Packs that the receipts written so far tell of. Fails for a receipt in plaintext.
func (self *replacementFixture) takeSealedNotices() (told []uint64) {
	self.t.Helper()
	for 0 < len(self.output) {
		wire := <-self.output
		frame, opened := &protocol.TransferFrame{}, &protocol.TransferFrame{}
		if err := proto.Unmarshal(wire, frame); err != nil {
			self.t.Fatal(err)
		}
		MessagePoolReturn(wire)
		if frame.Ack != nil {
			self.t.Fatalf("a receipt that tells of %v came in plaintext", frame.Ack.EvictedSequenceNumbers)
		}
		if len(frame.EncryptedTransferFrame) == 0 {
			continue
		}
		plaintext, err := self.openAck(frame.EncryptedTransferFrame)
		if err != nil {
			self.t.Fatal(err)
		}
		err = proto.Unmarshal(plaintext, opened)
		MessagePoolReturn(plaintext)
		if err != nil {
			self.t.Fatal(err)
		}
		told = append(told, opened.GetAck().GetEvictedSequenceNumbers()...)
	}
	return told
}

// The receiver holds no key when it gives a Pack up that it acknowledged, as a client between two epochs. The sender takes
// the Pack for held and writes nothing, so the receiver itself tells of it, once, as soon as there is a key again.
func TestEvictionWithoutAKeyIsToldUnderTheNextOne(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t, func(s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeRequired
		})
		session := newReplacementSession(f)
		key := session.renew()
		key.receivedLanes.receiptsSealed = true
		f.sealedUnder = key.receivedLanes
		sequenceId := NewId()
		f.offer(sequenceId, 0, "zero")
		f.offer(sequenceId, 2, "two")
		synctest.Wait()
		f.takeSealedNotices()
		func() {
			session.session.stateLock.Lock()
			defer session.session.stateLock.Unlock()
			session.session.establishedEpoch, session.session.priorEstablishedEpoch = nil, nil
			session.session.notifyRequiredCipherChangedWithLock()
		}()
		f.sequence(sequenceId).noteEviction(2)
		time.Sleep(time.Second)
		synctest.Wait()
		if told := f.takeSealedNotices(); len(told) != 0 {
			t.Fatalf("the receipts tell of %v without a key", told)
		}
		session.renew()
		func() {
			session.session.stateLock.Lock()
			defer session.session.stateLock.Unlock()
			session.session.notifyRequiredCipherChangedWithLock()
		}()
		time.Sleep(time.Second)
		synctest.Wait()
		if told := f.takeSealedNotices(); !slices.Equal(told, []uint64{2}) {
			t.Fatalf("under the next key the receipts tell of %v, want the Pack that was given up", told)
		}
	})
}

// The last receipts of a sequence are lost and nothing follows: the sender writes its message again and has another, sealed.
func TestLostLastSealedReceiptComesAgain(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
		defer p.close()
		p.requireReaches(0, "first")
		log := newSealedReceiptsLog(p)
		p.setWirePolicy(func(side int, wire []byte) bool {
			log.note(side, wire)
			return side == 0 || 3 < len(log.lists)
		})
		p.requireReaches(0, "last")
		if len(log.lists) != 4 || !slices.Equal(p.deliveries(1), []string{"first", "last"}) {
			t.Fatalf("delivered %q after %d sealed receipts", p.deliveries(1), len(log.lists))
		}
	})
}

// A peer of either version with one of either version, both ways, through a renewal of the key that each side begins and a
// restart of each side: everything is delivered and acknowledged, no later than between two of the first version, and the
// receipts are sealed between two of the second alone.
func TestSealedReceiptsBetweenVersions(t *testing.T) {
	baseline := map[string]time.Duration{}
	for _, sealReceipts := range [][2]bool{{false, false}, {false, true}, {true, false}, {true, true}} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			p := newSealedReceiptsPair(t, sealReceipts, nil)
			defer p.close()
			sealed := sealReceipts[0] && sealReceipts[1]
			messageCount, readableCount := 0, 0
			sealedIds := map[Id]bool{}
			log := newSealedReceiptsLog(p)
			p.setWirePolicy(func(side int, wire []byte) bool {
				frame, wrapped := log.note(side, wire)
				if wrapped && frame.Pack != nil {
					sealedIds[RequireIdFromBytes(frame.Pack.MessageId)] = true
				}
				if !wrapped && frame.Ack != nil && sealedIds[RequireIdFromBytes(frame.Ack.MessageId)] {
					readableCount += 1
				}
				return true
			})
			exchange := func(step string) {
				t.Helper()
				for side := range 2 {
					startTime := time.Now()
					for range 5 {
						messageCount += 1
						p.requireReaches(side, fmt.Sprintf("message %d", messageCount))
					}
					elapsed, name := time.Since(startTime), fmt.Sprintf("%s from %d", step, side)
					if !sealReceipts[0] && !sealReceipts[1] {
						baseline[name] = elapsed
					} else if limit := baseline[name] + 500*time.Millisecond; limit < elapsed {
						t.Fatalf("%v: %s took %s, and %s between two of the first version", sealReceipts, name, elapsed, baseline[name])
					}
				}
			}
			exchange("the start")
			for side := range 2 {
				session := p.clients[side].EncryptionSessionManager().Lookup(p.ids[1-side], sequenceTlsRoleClient, false)
				before := session.currentEpoch()
				session.restartHandshake()
				during := p.sendFrom(side, fmt.Sprintf("during the renewal of %d", side))
				p.await("the renewed key", func() bool {
					session.stateLock.Lock()
					defer session.stateLock.Unlock()
					return session.establishedEpoch != nil && session.establishedEpoch != before
				})
				if err := p.waitResult("the message during the renewal", during); err != nil {
					t.Fatal(err)
				}
				exchange(fmt.Sprintf("the renewal of %d", side))
			}
			for side := range 2 {
				if err := p.clients[side].CloseAndWait(context.Background()); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				p.start(side)
				exchange(fmt.Sprintf("the restart of %d", side))
			}
			p.wireLock.Lock()
			defer p.wireLock.Unlock()
			if sealed != (readableCount == 0) {
				t.Fatalf("%v: %d receipts of sealed messages came in plaintext", sealReceipts, readableCount)
			}
		})
	}
}

// A handshake whose names were changed on the way makes no session, and nothing goes on it. The next one does.
func TestChangedReceiptWordMakesNoSession(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newSealedReceiptsPair(t, [2]bool{true, true}, nil)
		changedCount := 0
		p.setWirePolicy(func(_ int, wire []byte) bool {
			// another name of the same length, which no peer knows, so that the first version is left
			if at := bytes.Index(wire, []byte(sequenceTlsProtocolSealedReceipts)); 0 <= at {
				wire[at+len(sequenceTlsProtocolSealedReceipts)-1] = '0'
				changedCount += 1
			}
			return true
		})
		defer p.close()
		receipt := p.sendFrom(0, "first")
		time.Sleep(20 * time.Second)
		requireNoResult(t, "the message", receipt)
		p.wireLock.Lock()
		changed := changedCount
		p.wireLock.Unlock()
		if changed == 0 {
			t.Fatal("no handshake named sealed receipts")
		}
		for side, client := range p.clients {
			for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
				if session := client.EncryptionSessionManager().Lookup(p.ids[1-side], role, false); session != nil && session.Cipher() != nil {
					t.Fatalf("the client of side %d has a session", side)
				}
			}
		}
		p.setWirePolicy(nil)
		select {
		case err := <-receipt:
			if err != nil {
				// the message may end with the handshake that failed
				t.Logf("the message ended with %v", err)
			}
		case <-time.After(2 * time.Minute):
			t.Fatal("the message did not end")
		}
		p.requireReaches(0, "second")
		if session := p.clients[0].EncryptionSessionManager().Lookup(p.ids[1], sequenceTlsRoleClient, false); !session.receiptsComeSealed() {
			t.Fatal("the session does not seal its receipts")
		}
	})
}

// Any order of messages, losses, copies, delays, renewals and restarts, with stray Packs and receipts in plaintext between them.
// With a peer of either version no message is delivered twice to one process, each ends, and what is sent once the wire carries
// everything again is heard. Between two peers whose receipts are sealed an acknowledged message was delivered, and one that ends
// as not delivered never is. That is asked of a receiver that never started again: a receipt of the process before can reach the
// sender later, and says nothing of what the next one delivers.
func TestSealedReceiptsUnderAnyOrder(t *testing.T) {
	failedCount := 0
	for _, versions := range []struct {
		sealReceipts [2]bool
		seedCount    uint64
		// further ones, past the count
		seeds []uint64
	}{
		{[2]bool{true, true}, 150, []uint64{687, 3293, 28460}}, {[2]bool{true, false}, 30, nil}, {[2]bool{false, true}, 30, nil}, {[2]bool{false, false}, 30, nil},
	} {
		seeds := slices.Clone(versions.seeds)
		for seed := range versions.seedCount {
			seeds = append(seeds, seed)
		}
		for _, seed := range seeds {
			if !t.Run(fmt.Sprintf("%v seed %d", versions.sealReceipts, seed), func(t *testing.T) {
				runSealedReceiptsUnderAnyOrder(t, seed, versions.sealReceipts, 0)
			}) {
				failedCount += 1
			}
			if failedCount == 5 {
				return
			}
		}
	}
}

// The same between two peers whose receipts are sealed, where a receiver ends a silent stream before its sender does, so that
// most streams are opened again.
func TestSealedReceiptsOfReopenedStreamsUnderAnyOrder(t *testing.T) {
	for seed := range uint64(100) {
		if !t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			runSealedReceiptsUnderAnyOrder(t, seed, [2]bool{true, true}, 900*time.Millisecond)
		}) {
			return
		}
	}
}

// Whether the clients hold one key for what the client of side sends.
func (self *tlsWirePair) sharesKey(side int) bool {
	epochs := [2]Id{}
	for i, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
		holder := (side + i) % 2
		session := self.clients[holder].EncryptionSessionManager().Lookup(self.ids[1-holder], role, false)
		if session == nil {
			return false
		}
		session.stateLock.Lock()
		if session.establishedEpoch != nil {
			epochs[i] = session.establishedEpoch.epochId
		}
		session.stateLock.Unlock()
	}
	return epochs[0] != (Id{}) && epochs[0] == epochs[1]
}

// With a receiveIdleTimeout a client ends the other's stream after that much silence.
func runSealedReceiptsUnderAnyOrder(t *testing.T, seed uint64, sealReceipts [2]bool, receiveIdleTimeout time.Duration) {
	t.Helper()
	ownedTestWireSynctest(t, func(t *testing.T) {
		// the wire's own source is read under the pair's wireLock
		random, wireRandom := rand.New(rand.NewPCG(seed, 118)), rand.New(rand.NewPCG(seed, 119))
		sealed := sealReceipts[0] && sealReceipts[1]
		p := newSealedReceiptsPair(t, sealReceipts, func(_ int, s *ClientSettings) {
			s.EncryptionSettings.IdentityProofResendInterval = 200 * time.Millisecond
			if 0 < receiveIdleTimeout {
				s.ReceiveBufferSettings.IdleTimeout = receiveIdleTimeout
			}
		})
		defer p.close()
		type sentMessage struct {
			label string
			side  int
			end   <-chan error
			ended bool
			err   error
		}
		trace := []string{}
		note := func(format string, args ...any) { trace = append(trace, fmt.Sprintf(format, args...)) }
		// what the wire carried toward each side, and the ids and numbers in it, also of what is sealed
		kept, delayed := [2][][]byte{}, [2][][]byte{}
		type carriedPack struct {
			messageId, sequenceId Id
			number                uint64
		}
		carried := [2][]carriedPack{}
		faulty := true
		log := newSealedReceiptsLog(p)
		policy := func(side int, wire []byte) bool {
			if frame, _ := log.note(side, wire); frame.Pack != nil && !frame.Pack.Nack {
				carried[1-side] = append(carried[1-side], carriedPack{RequireIdFromBytes(frame.Pack.MessageId), RequireIdFromBytes(frame.Pack.SequenceId), frame.Pack.SequenceNumber})
			}
			if !faulty {
				return true
			}
			kept[1-side] = append(kept[1-side], bytes.Clone(wire))
			switch action := wireRandom.IntN(20); {
			case action < 3:
				return false
			case action < 6:
				delayed[1-side] = append(delayed[1-side], bytes.Clone(wire))
				return false
			}
			return true
		}
		p.setWirePolicy(policy)
		messages := []*sentMessage{}
		delivered := map[string]int{}
		seen, processStart, startedAgain := [2]int{}, [2]int{}, [2]bool{}
		check := func() {
			t.Helper()
			synctest.Wait()
			for side := range 2 {
				all := p.deliveries(side)
				for i, label := range all[seen[side]:] {
					if slices.Contains(all[processStart[side]:seen[side]+i], label) {
						t.Fatalf("seed %d: %q was delivered twice: %q", seed, label, trace)
					}
					delivered[label] += 1
					note("delivered %s", label)
				}
				seen[side] = len(all)
			}
			for _, message := range messages {
				if message.ended {
					side := 1 - message.side
					if sealed && errors.Is(message.err, errSendNotDelivered) && !startedAgain[side] && slices.Contains(p.deliveries(side), message.label) {
						t.Fatalf("seed %d: %s was delivered, and its sender heard that it was not: %q", seed, message.label, trace)
					}
					continue
				}
				select {
				case message.err = <-message.end:
					message.ended = true
					note("%s ended with %v", message.label, message.err)
					if message.err == nil && delivered[message.label] == 0 && sealed {
						t.Fatalf("seed %d: %s was acknowledged and not delivered: %q", seed, message.label, trace)
					}
				default:
				}
			}
		}
		send := func(side int) *sentMessage {
			opts := []any{}
			if random.IntN(4) == 0 {
				opts = append(opts, DeliverImmediately())
			}
			message := &sentMessage{label: fmt.Sprintf("message %d from %d", len(messages), side), side: side}
			message.end = p.sendFrom(side, message.label, opts...)
			messages = append(messages, message)
			note("send %s", message.label)
			return message
		}
		send(0)
		for range 120 {
			check()
			side := random.IntN(2)
			p.wireLock.Lock()
			known, keptWires := slices.Clone(carried[side]), slices.Clone(kept[side])
			waiting := delayed[side]
			p.wireLock.Unlock()
			switch action := random.IntN(40); {
			case action < 12:
				send(min(random.IntN(3), 1) ^ 1)
			case action < 17 && 0 < len(keptWires):
				note("repeat to %d", side)
				p.carry(side, MessagePoolCopy(keptWires[random.IntN(len(keptWires))]))
			case action < 22 && 0 < len(waiting):
				p.wireLock.Lock()
				delayed[side] = nil
				p.wireLock.Unlock()
				random.Shuffle(len(waiting), func(i, j int) { waiting[i], waiting[j] = waiting[j], waiting[i] })
				note("%d late to %d", len(waiting), side)
				for _, wire := range waiting {
					p.carry(side, MessagePoolCopy(wire))
				}
			case action < 27 && 0 < len(known):
				pack := known[random.IntN(len(known))]
				number, head := pack.number, random.IntN(2) == 0
				if random.IntN(2) == 0 {
					number = known[len(known)-1].number + uint64(random.IntN(4))
				}
				note("Pack %d head %t to %d", number, head, side)
				p.writePack(side, pack.sequenceId, number, head)
			case action < 33:
				// receipts to side of what it sent, which the wire carried the other way
				p.wireLock.Lock()
				known = slices.Clone(carried[1-side])
				p.wireLock.Unlock()
				if 0 < len(known) {
					pack := known[len(known)-1-random.IntN(min(len(known), 6))]
					selective := random.IntN(2) == 0
					note("receipt of %d selective %t to %d", pack.number, selective, side)
					p.writeReceipt(side, pack.messageId, pack.sequenceId, selective)
				}
			case action < 34:
				if session := p.clients[side].EncryptionSessionManager().Lookup(p.ids[1-side], sequenceTlsRoleClient, false); session != nil {
					note("renew %d", side)
					session.restartHandshake()
				}
			case action < 35 && random.IntN(3) == 0:
				note("restart %d", side)
				if err := p.clients[side].CloseAndWait(context.Background()); err != nil {
					t.Fatal(err)
				}
				check()
				processStart[side] = seen[side]
				startedAgain[side] = true
				p.start(side)
			default:
				wait := []time.Duration{10 * time.Millisecond, 150 * time.Millisecond, time.Second, 5 * time.Second}[random.IntN(4)]
				note("wait %s", wait)
				time.Sleep(wait)
			}
		}
		check()
		p.wireLock.Lock()
		faulty = false
		p.wireLock.Unlock()
		note("the wire carries everything")
		for range 60 {
			time.Sleep(5 * time.Second)
			check()
			if !slices.ContainsFunc(messages, func(message *sentMessage) bool { return !message.ended }) {
				break
			}
		}
		for _, message := range messages {
			if !message.ended {
				t.Fatalf("seed %d %v: %s did not end: %q", seed, sealReceipts, message.label, trace)
			}
		}
		for side := range 2 {
			// a sequence from before may yet have to end
			for try := range 3 {
				message := send(side)
				for range 30 {
					time.Sleep(4 * time.Second)
					check()
					if message.ended {
						break
					}
				}
				if message.ended && message.err == nil && 0 < delivered[message.label] {
					break
				}
				if try == 2 {
					t.Fatalf("seed %d %v: %s was not heard, ended %t with %v: %q", seed, sealReceipts, message.label, message.ended, message.err, trace)
				}
			}
		}
	})
}

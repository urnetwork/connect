package connect

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// A receive buffer whose peer sends in plaintext until goesOnSealed, and must seal from then on.
type plaintextFirstFixture struct {
	*replacementFixture
	session    *replacementSession
	sequenceId Id
}

func newPlaintextFirstFixture(t *testing.T, mutate ...func(*ClientSettings)) *plaintextFirstFixture {
	t.Helper()
	f := newReplacementFixture(t, append([]func(*ClientSettings){func(s *ClientSettings) {
		s.EncryptionSettings.Mode = EncryptionModeOpportunistic
		s.EncryptionSettings.StickyRequired = true
	}}, mutate...)...)
	return &plaintextFirstFixture{replacementFixture: f, session: newReplacementSession(f), sequenceId: NewId()}
}

func (self *plaintextFirstFixture) payload(number uint64) string {
	return fmt.Sprintf("message-%d", number)
}

// Delivers the first count messages in plaintext.
func (self *plaintextFirstFixture) deliverInPlaintext(count uint64) {
	self.t.Helper()
	if self.session.session.RequireEncryption() {
		self.t.Fatal("the peer must seal before any handshake")
	}
	for number := range count {
		self.requireOffered("a Pack in plaintext", self.sequenceId, number, self.payload(number), self.payload(number))
	}
}

// The two seal, and the sequence ends for its silence.
func (self *plaintextFirstFixture) goesOnSealed() {
	self.t.Helper()
	self.sealedUnder = self.session.renew().receivedLanes
	self.session.session.stickyRequired.seal()
	time.Sleep(self.client.receiveBuffer.receiveBufferSettings.IdleTimeout + time.Second)
	synctest.Wait()
	if self.sequence(self.sequenceId) != nil {
		self.t.Fatal("the silent sequence did not end")
	}
	if !self.session.session.RequireEncryption() {
		self.t.Fatal("the peer need not seal after its handshake")
	}
	self.takeAcks()
}

// Fails unless the Pack of number was acknowledged since the acknowledgements were last taken.
func (self *plaintextFirstFixture) requireAcknowledged(what string, messageId Id) {
	self.t.Helper()
	acks := self.takeAcks()
	if !slices.ContainsFunc(acks, func(ack replacementFixtureAck) bool {
		return ack.messageId == messageId && !ack.selective && !ack.contractMissing && !ack.nothingDelivered
	}) {
		self.t.Fatalf("%s was not acknowledged: %+v", what, acks)
	}
}

// Messages arrive in plaintext, and their sender seals them again for want of a receipt. The sealed copies come once the
// sequence has ended for its silence: each is acknowledged and none is delivered again. What the sender goes on with is
// delivered.
func TestSealedCopyOfWhatArrivedInPlaintextIsNotDeliveredAgain(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const count = uint64(3)
		f := newPlaintextFirstFixture(t)
		f.deliverInPlaintext(count)
		f.goesOnSealed()
		for number := range count {
			f.requireOffered("the sealed copy", f.sequenceId, number, f.payload(number))
			f.requireAcknowledged("the sealed copy", offeredMessageId(f.sequenceId, number))
		}
		for number := range count {
			f.requireOffered("a further sealed copy", f.sequenceId, number, f.payload(number))
		}
		f.requireOffered("the next message", f.sequenceId, count, f.payload(count), f.payload(count))
		f.requireAcknowledged("the next message", offeredMessageId(f.sequenceId, count))
	})
}

// A sealed Pack is withheld only where the application has its message. One with another message id is delivered, and so is
// one with other frames, each before it is acknowledged.
func TestSealedMessageThatTheApplicationHasNotIsDelivered(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, c := range []struct {
		what      string
		messageId func(sequenceId Id) Id
		payload   string
	}{
		{"another message id", func(Id) Id { return NewId() }, "message-0"},
		{"other frames", func(sequenceId Id) Id { return offeredMessageId(sequenceId, 0) }, "another message"},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newPlaintextFirstFixture(t)
			f.deliverInPlaintext(1)
			f.goesOnSealed()
			messageId := c.messageId(f.sequenceId)
			if got := f.sent(messageId, f.sequenceId, 0, true, false, c.payload); !slices.Equal(got, []string{c.payload}) {
				t.Fatalf("a sealed Pack with %s delivered %q, want %q", c.what, got, c.payload)
			}
			f.requireAcknowledged("a sealed Pack with "+c.what, messageId)
		})
	}
}

// What a sequence remembers stays within its bounds: the last PlaintextDeliveredPackCount messages, each for
// PlaintextDeliveredTimeout.
func TestPlaintextDeliveriesStayWithinTheirBounds(t *testing.T) {
	assertMessagePoolOwnership(t)
	const count = uint64(3)
	idleTimeout := DefaultReceiveBufferSettings().IdleTimeout
	for _, c := range []struct {
		packCount int
		timeout   time.Duration
		// the first message whose sealed copy is withheld
		remembered uint64
	}{
		{3, 2 * idleTimeout, 0},
		{2, 2 * idleTimeout, 1},
		{0, 2 * idleTimeout, count},
		{3, idleTimeout / 2, count},
		{3, 0, count},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newPlaintextFirstFixture(t, func(s *ClientSettings) {
				s.ReceiveBufferSettings.PlaintextDeliveredPackCount = c.packCount
				s.ReceiveBufferSettings.PlaintextDeliveredTimeout = c.timeout
			})
			f.deliverInPlaintext(count)
			f.goesOnSealed()
			for number := range count {
				want := []string{f.payload(number)}
				if c.remembered <= number {
					want = nil
				}
				f.requireOffered(fmt.Sprintf("bounds %d and %s: the sealed copy", c.packCount, c.timeout), f.sequenceId, number, f.payload(number), want...)
				f.requireAcknowledged("the sealed copy", offeredMessageId(f.sequenceId, number))
			}
		})
	}
}

// Messages stand in for one another by number and by id, and what is taken is the messages of the numbers asked for.
func TestPlaintextDeliveriesAreTakenByNumber(t *testing.T) {
	deliveries := &plaintextDeliveries{}
	first := plaintextDelivery{messageId: NewId(), sequenceNumber: 4, offerTime: time.Now()}
	second := plaintextDelivery{messageId: NewId(), sequenceNumber: 4, offerTime: time.Now()}
	third := plaintextDelivery{messageId: NewId(), sequenceNumber: 6, offerTime: time.Now()}
	for _, delivery := range []plaintextDelivery{first, third, second} {
		deliveries.add(delivery, 8, time.Hour)
	}
	if taken := deliveries.take(7, 9); len(taken) != 0 {
		t.Fatalf("numbers that nothing came under hold %+v", taken)
	}
	if taken := deliveries.take(3, 5); !slices.Equal(taken, []plaintextDelivery{second}) {
		t.Fatalf("numbers 3 to 5 hold %+v, want the message that came last under 4", taken)
	}
	if _, ok := deliveries.find(second.sequenceNumber, second.messageId, time.Hour); ok {
		t.Fatal("a message that was taken is still there")
	}
	if _, ok := deliveries.find(third.sequenceNumber, third.messageId, time.Hour); !ok {
		t.Fatal("a message of another number is gone")
	}
}

// The application refuses a message that came in plaintext, and the worker ends. Once the two seal, a copy in plaintext has
// its receipt from a later worker, which delivers nothing of it. That says nothing of the message: its sealed copy is
// delivered before it is acknowledged, and only then a further one is withheld.
func TestSealedCopyOfARefusedPlaintextMessageIsDelivered(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		packet := serviceModeTcpPacket()
		message, err := proto.Marshal(&protocol.IpPacketToProvider{IpPacket: &protocol.IpPacket{PacketBytes: packet}})
		MessagePoolReturn(packet)
		if err != nil {
			t.Fatal(err)
		}
		payload := string(message)
		f := newPlaintextFirstFixture(t)
		var refuse atomic.Bool
		f.client.AddReceiveCallback(func(_ TransferPath, _ []*protocol.Frame, peer Peer) {
			claim := peer.deliveryReceipt().hold()
			if claim == nil {
				t.Error("a TCP packet came without a receipt to hold")
				return
			}
			claim.complete(!refuse.Load())
		})
		f.client.reliableProviderIngress.Store(true)
		pause := func() {
			time.Sleep(f.client.receiveBuffer.receiveBufferSettings.IdleTimeout + time.Second)
			synctest.Wait()
			if f.sequence(f.sequenceId) != nil {
				t.Fatal("the silent sequence did not end")
			}
		}

		refuse.Store(true)
		f.requireOffered("the message that is refused", f.sequenceId, 0, payload, payload)
		refuse.Store(false)
		f.goesOnSealed()

		sealedUnder := f.sealedUnder
		f.sealedUnder = nil
		f.requireOffered("the copy in plaintext", f.sequenceId, 0, payload)
		f.requireAcknowledged("the copy in plaintext", offeredMessageId(f.sequenceId, 0))
		pause()

		f.sealedUnder = sealedUnder
		f.requireOffered("the sealed copy", f.sequenceId, 0, payload, payload)
		f.requireAcknowledged("the sealed copy", offeredMessageId(f.sequenceId, 0))
		pause()
		f.requireOffered("a further sealed copy", f.sequenceId, 0, payload)
	})
}

// Two clients that seal once they can. The first message arrives in plaintext, no receipt of it reaches its sender, and the
// sender seals it and sends it again. One such copy stays on the way until the receive sequence has ended for its silence. It
// is acknowledged, and the message arrived once.
func TestLateSealedCopyOfAPlaintextMessageIsNotDeliveredAgain(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
			settings.EncryptionSettings.StickyRequired = true
			// the sessions outlast the receive sequences
			settings.SendBufferSettings.IdleTimeout = 5 * time.Minute
			settings.ReceiveBufferSettings.IdleTimeout = time.Minute
		})
		defer pair.close()
		// both under the pair's wire lock
		var sealedCopy []byte
		sealedReceipts := 0
		pair.setWirePolicy(func(side int, wire []byte) bool {
			pack, sealed := tlsWireContents(wire)
			if side == 1 {
				if sealed != nil {
					sealedReceipts++
				}
				return pack != nil || sealedCopy != nil
			}
			if sealed != nil && sealedCopy == nil {
				// the one message is all that this side has to seal
				sealedCopy = slices.Clone(wire)
				return false
			}
			return true
		})
		receipt := pair.sendFrom(0, "message")
		pair.await("the message in plaintext", func() bool { return slices.Equal(pair.deliveries(1), []string{"message"}) })
		pair.await("the sealed copy", func() bool { return sealedCopy != nil })
		if err := pair.waitResult("the receipt of the message", receipt); err != nil {
			t.Fatalf("the message ended with %v", err)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		buffer := pair.clients[1].receiveBuffer
		buffer.mutex.Lock()
		open := len(buffer.receiveSequences)
		buffer.mutex.Unlock()
		if open != 0 {
			t.Fatalf("%d silent receive sequences did not end", open)
		}
		pair.wireLock.Lock()
		sealedReceipts = 0
		pair.wireLock.Unlock()
		pair.carry(1, MessagePoolCopy(sealedCopy))
		pair.await("the receipt of the late copy", func() bool { return 0 < sealedReceipts })
		if got := pair.deliveries(1); !slices.Equal(got, []string{"message"}) {
			t.Fatalf("the application was delivered %q", got)
		}
	})
}

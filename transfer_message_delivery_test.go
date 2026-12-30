package connect

import (
	"bytes"
	"crypto/ed25519"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// What the two ends of a stream see of a message: the sender by its send callback, the receiver by its receive callback.
//
//	acknowledged  a send callback that hears no error means that the receive callback had the message
//	once          the receive callback has a message once, whatever the wire carries again and however late
//	heard         a message that came before its receiver provides the message's mode arrives once the receiver does
//
// The clients run on a clock of the test's own, and the wire between them carries, holds and repeats what the test says.
// Each step begins where the one before has come to rest.

// The deliveries of the client of side 1 and the end of a message that side 0 sent it. Fails where the send callback says
// that the message arrived and it did not, also in the time that the wire then has to carry everything.
func (self *tlsWirePair) requireTrueReceipt(label string, receipt <-chan error) error {
	self.t.Helper()
	select {
	case err := <-receipt:
		synctest.Wait()
		if err != nil || slices.Contains(self.deliveries(1), label) {
			return err
		}
	case <-time.After(5 * time.Minute):
		self.t.Fatalf("the send callback of %q heard nothing in 5 minutes, and the receiver had %q", label, self.deliveries(1))
	}
	self.setWirePolicy(nil)
	time.Sleep(10 * time.Minute)
	synctest.Wait()
	self.t.Fatalf("the send callback says that %q was delivered, and 10 minutes later the receive callback had %q", label, self.deliveries(1))
	return nil
}

// Sends label from side 0 while the wire loses each copy of it, and answers its ids and number once it was on the wire.
func (self *tlsWirePair) sendLost(label string) (receipt <-chan error, messageId Id, sequenceId Id, number uint64) {
	self.t.Helper()
	sent := false
	self.setWirePolicy(func(side int, wire []byte) bool {
		frame, _ := self.open(wire)
		if side == 1 || !slices.Contains(tlsWireApplicationLabels(self.t, frame.GetPack().GetFrames()), label) {
			return true
		}
		messageId, sequenceId = RequireIdFromBytes(frame.Pack.MessageId), RequireIdFromBytes(frame.Pack.SequenceId)
		number = frame.Pack.SequenceNumber
		sent = true
		return false
	})
	receipt = self.sendFrom(0, label)
	self.await("the message on the wire", func() bool { return sent })
	return receipt, messageId, sequenceId, number
}

// Keeps what the wire carries to side 1 from now on. The answer ends that and gives it.
func (self *tlsWirePair) keepCarried() (take func() [][]byte) {
	var carried [][]byte
	self.setWirePolicy(func(side int, wire []byte) bool {
		if side == 0 {
			carried = append(carried, bytes.Clone(wire))
		}
		return true
	})
	return func() [][]byte {
		self.setWirePolicy(nil)
		return carried
	}
}

// Has the wire carry it to side 1 once more, and waits until that was heard.
func (self *tlsWirePair) carryAgain(carried [][]byte) {
	for _, wire := range carried {
		self.carry(1, MessagePoolCopy(wire))
	}
	synctest.Wait()
}

// Sleeps until each receive sequence of the client of side 1 has ended for its silence.
func (self *tlsWirePair) awaitSilence() {
	self.t.Helper()
	buffer := self.clients[1].receiveBuffer
	time.Sleep(buffer.receiveBufferSettings.IdleTimeout + time.Second)
	synctest.Wait()
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	if 0 < len(buffer.receiveSequences) {
		self.t.Fatalf("%d silent receive sequences did not end", len(buffer.receiveSequences))
	}
}

// A sealed message is still on its way when a receipt in plaintext that names it reaches its sender. The send callback
// hears nothing from it. The next copy of the message arrives, and then the callback hears so.
func TestSealedMessageIsAcknowledgedOnceItArrived(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, nil)
		defer p.close()
		p.requireReaches(0, "first")
		receipt, messageId, sequenceId, _ := p.sendLost("message")
		p.writeReceipt(0, messageId, sequenceId, false)
		synctest.Wait()
		p.setWirePolicy(nil)
		if err := p.requireTrueReceipt("message", receipt); err != nil {
			t.Fatalf("the message ended with %v", err)
		}
		p.requireReaches(0, "next")
		if got := p.deliveries(1); !slices.Equal(got, []string{"first", "message", "next"}) {
			t.Fatalf("the receive callback had %q", got)
		}
	})
}

// A sealed message is still on its way when an empty Pack in plaintext arrives under its number, and the next message arrives
// and is acknowledged. The send callback of the first one does not say that it arrived.
func TestSealedMessageWhoseNumberCameInPlaintextHasATrueReceipt(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, nil)
		defer p.close()
		p.requireReaches(0, "first")
		receipt, _, sequenceId, number := p.sendLost("message")
		p.writePack(1, sequenceId, number, true)
		synctest.Wait()
		p.setWirePolicy(nil)
		p.requireReaches(0, "next")
		p.requireTrueReceipt("message", receipt)
		p.requireReaches(0, "last")
	})
}

// Everything that carried a stream's messages comes once more after the receiver has ended the silent stream. The receive
// callback has each message once, and what is sent then arrives.
func TestMessagesOfAnEndedStreamArriveOnce(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, s *ClientSettings) {
			// the sessions outlast the receive sequences
			s.SendBufferSettings.IdleTimeout = time.Hour
			s.ReceiveBufferSettings.IdleTimeout = time.Minute
		})
		defer p.close()
		take := p.keepCarried()
		messages := []string{"first", "second", "third"}
		for _, message := range messages {
			p.requireReaches(0, message)
		}
		carried := take()
		for range 2 {
			p.awaitSilence()
			p.carryAgain(carried)
			if got := p.deliveries(1); !slices.Equal(got, messages) {
				t.Fatalf("the receive callback had %q, and %q was sent", got, messages)
			}
		}
		p.requireReaches(0, "next")
		if got := p.deliveries(1); !slices.Equal(got, append(messages, "next")) {
			t.Fatalf("the receive callback had %q", got)
		}
	})
}

// A message arrives in plaintext before the two clients seal. Its receipt is lost, so its sender seals it and sends it
// again, and one such copy stays on the way until the receiver has ended the silent stream. The receive callback has the
// message once.
func TestMessageThatComesAgainSealedArrivesOnce(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeOpportunistic
			s.SendBufferSettings.IdleTimeout = time.Hour
			s.ReceiveBufferSettings.IdleTimeout = time.Minute
		})
		defer p.close()
		var sealedCopy []byte
		p.setWirePolicy(func(side int, wire []byte) bool {
			pack, sealed := tlsWireContents(wire)
			if side == 1 {
				// what the handshake needs, and no receipt until the message was sealed
				return pack != nil || sealedCopy != nil
			}
			if sealed != nil && sealedCopy == nil {
				// the one message is all that this side has to seal
				sealedCopy = bytes.Clone(wire)
				return false
			}
			return true
		})
		receipt := p.sendFrom(0, "message")
		p.await("the message in plaintext", func() bool { return slices.Equal(p.deliveries(1), []string{"message"}) })
		p.await("the sealed copy", func() bool { return sealedCopy != nil })
		if err := p.requireTrueReceipt("message", receipt); err != nil {
			t.Fatalf("the message ended with %v", err)
		}
		p.awaitSilence()
		p.carry(1, MessagePoolCopy(sealedCopy))
		synctest.Wait()
		p.requireReaches(0, "next")
		if got := p.deliveries(1); !slices.Equal(got, []string{"message", "next"}) {
			t.Fatalf("the receive callback had %q", got)
		}
	})
}

// A client that has just started receives before it provides a mode that it has the key of, and refuses a stream whose
// contract names that mode, and each copy that comes while it does not provide it. Once it provides the mode, the message
// arrives by the next copy, once, and is acknowledged.
func TestStreamIsHeardOnceItsModeIsProvided(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		ids := [2]Id{NewId(), NewId()}
		provideKey := func(side int) []byte { return bytes.Repeat([]byte{byte(61 + side)}, 32) }
		// contracts as they are now, on the test's clock, which begins before them
		contractsNow := func(s *ContractManagerSettings) {
			s.NetworkEventTimeEnableContracts, s.NetworkEventTimeChangeHmac = time.Unix(1, 0), time.Unix(1, 0)
		}
		signSettings := DefaultContractManagerSettings()
		contractsNow(signSettings)
		oob := [2]OutOfBandControl{}
		for side := range 2 {
			oob[side] = &grantingClientOob{
				sourceId:      ids[side],
				settings:      signSettings,
				destSecretKey: func(Id) ([]byte, bool) { return provideKey(1 - side), true },
				destClientPublicKey: func(Id) []byte {
					return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(31 + 1 - side)}, ed25519.SeedSize)).Public().(ed25519.PublicKey)
				},
			}
		}
		refused := make(chan struct{}, 1)
		p := newKeptBacklogWirePair(t, ids, oob, func(side int, s *ClientSettings) {
			contractsNow(s.ContractManagerSettings)
			if side == 1 {
				s.ReceiveBufferSettings.afterRunReceiveSequenceForTest = func(receiveSequenceId) {
					select {
					case refused <- struct{}{}:
					default:
					}
				}
			}
		})
		defer p.close()
		network := map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true}
		for side, client := range p.clients {
			client.ContractManager().LoadProvideSecretKeys(map[protocol.ProvideMode][]byte{protocol.ProvideMode_Network: provideKey(side)})
		}
		p.clients[0].ContractManager().SetProvideModes(network)

		copyCount := 0
		sequenceIds := map[Id]bool{}
		p.setWirePolicy(func(side int, wire []byte) bool {
			if pack, _ := tlsWireContents(wire); side == 0 && pack != nil {
				copyCount += 1
				sequenceIds[RequireIdFromBytes(pack.SequenceId)] = true
			}
			return true
		})
		receipt := p.sendFrom(0, "message")
		select {
		case <-refused:
		case <-time.After(10 * time.Second):
			t.Fatal("the client refused no stream before it provided the mode")
		}
		p.wireLock.Lock()
		refusedCount := copyCount
		p.wireLock.Unlock()
		p.await("a further copy", func() bool { return refusedCount < copyCount })
		requireNoResult(t, "the message to a client that does not provide its mode", receipt)
		if got := p.deliveries(1); len(got) != 0 {
			t.Fatalf("the receive callback had %q under a mode that its client does not provide", got)
		}

		provideTime := time.Now()
		p.clients[1].ContractManager().SetProvideModes(network)
		if err := p.requireTrueReceipt("message", receipt); err != nil {
			t.Fatalf("the message ended with %v, and the receive callback had %q", err, p.deliveries(1))
		}
		// its sender leaves no longer between two copies, and a stream that stays refused only ends with its send timeout
		if elapsed := time.Since(provideTime); p.clients[0].sendBuffer.sendBufferSettings.MaxResendInterval+time.Second < elapsed {
			t.Fatalf("the message arrived %s after its receiver provided the mode", elapsed)
		}
		if got := p.deliveries(1); !slices.Equal(got, []string{"message"}) {
			t.Fatalf("the receive callback had %q", got)
		}
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		if len(sequenceIds) != 1 {
			t.Fatalf("the message went on %d streams", len(sequenceIds))
		}
	})
}

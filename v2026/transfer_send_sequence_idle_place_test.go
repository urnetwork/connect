package connect

// A sender waits for a place while every counted sequence is busy. The first
// one that goes idle gives its place up at once, with nothing else happening.

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Acknowledges everything written so far to destination.
func (self *sequenceAdmissionFixture) acknowledge(destination Id) {
	self.t.Helper()
	sequence := self.sequence(destination)
	if sequence == nil {
		self.t.Fatal("no live sequence to acknowledge")
	}
	kept := [][]byte{}
	for len(self.out) != 0 {
		wire := <-self.out
		pack, _ := tlsWireContents(wire)
		if pack == nil || Id(pack.SequenceId) != sequence.sequenceId {
			kept = append(kept, wire)
			continue
		}
		result, err := sequence.ackMessageDetailed(receiveAckMessage{
			sequenceId: sequence.sequenceId,
			messageId:  Id(pack.MessageId),
		}, 0)
		if result != receiveAckHandoffAccepted || err != nil {
			self.t.Fatalf("acknowledgement not taken: %d %v", result, err)
		}
		MessagePoolReturn(wire)
	}
	for _, wire := range kept {
		self.out <- wire
	}
	synctest.Wait()
}

// Two places, both held by sequences with an unacknowledged message, and two
// senders of app data that wait. Each place passes on the moment its message
// is acknowledged, and never before.
func TestSendSequenceAdmissionTakesThePlaceOfASequenceThatGoesIdle(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		// half of 512 KiB pays for two 96-KiB envelopes
		fixture := newSequenceAdmissionFixture(t, kib(512), func(send *SendBufferSettings) {
			send.AckTimeout = time.Hour
		})
		busy := []Id{fixture.newDestination(), fixture.newDestination()}
		for _, destination := range busy {
			fixture.requireSend(destination)
		}
		waiting := map[Id]*sequenceAdmissionSend{}
		for range 2 {
			destination := fixture.newDestination()
			waiting[destination] = fixture.startSend(destination, -1)
		}
		synctest.Wait()

		start := time.Now()
		for i, destination := range busy {
			for _, held := range busy[i:] {
				if fixture.sequence(held) == nil {
					t.Fatal("a sequence with an unacknowledged message gave its place up")
				}
			}
			fixture.acknowledge(destination)
			if fixture.sequence(destination) != nil {
				t.Fatal("the sequence that went idle kept its place")
			}
			placed := 0
			for destination, send := range waiting {
				if !send.returned() {
					continue
				}
				placed++
				if !send.success || send.err != nil || fixture.sequence(destination) == nil {
					t.Fatalf("the waiting send was not admitted: %t %v %s", send.success, send.err, send.boundary)
				}
			}
			if placed != i+1 {
				t.Fatalf("%d waiting senders have a place, want %d", placed, i+1)
			}
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("the places passed on after %s, want at once", waited)
		}
	})
}

// A sequence that goes idle between the messages of its handshake keeps its
// place until the handshake is done, though a sender waits for it: closed, the
// rest would open another sequence, with another handshake.
func TestSendSequenceAdmissionWaitsForAHandshakeToEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, s *ClientSettings) {
			d := DefaultClientSettings()
			s.EncryptionSettings.Mode = EncryptionModeOpportunistic
			s.EncryptionSettings.TlsTimeout = d.EncryptionSettings.TlsTimeout
			s.EncryptionSettings.IdleTimeout = d.EncryptionSettings.IdleTimeout
			s.SendBufferSettings = d.SendBufferSettings
			s.ReceiveBufferSettings = d.ReceiveBufferSettings
			if side == 0 {
				s.SendBufferSettings.MaxSequenceCount = 1
			}
		})
		defer p.close()
		release := p.holdReceiver()
		defer release()
		answer := false
		epochs := map[string]bool{}
		p.setWirePolicy(func(side int, wire []byte) bool {
			ec := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
			if side == 0 {
				if ec != nil && !ec.GetCompanion() && isClientHelloRecord(ec.Payload) {
					epochs[string(ec.EpochId)] = true
				}
				return true
			}
			return ec == nil || answer
		})
		// unacknowledged until the receiver is released
		first := p.send("held")
		synctest.Wait()
		sendBuffer := p.clients[0].sendBuffer
		sequence := func() *SendSequence {
			sendBuffer.mutex.Lock()
			defer sendBuffer.mutex.Unlock()
			for sequence := range sendBuffer.activeSendSequences {
				if sequence.destination == p.ids[1] {
					return sequence
				}
			}
			return nil
		}()
		companion := p.send("companion", CompanionContract())
		synctest.Wait()
		if sequence == nil || sequence.reclaimIdleSince.Load() != 0 {
			t.Fatal("the first sequence is not busy while the companion message waits")
		}

		release()
		p.await("the first sequence to go idle", func() bool {
			return sequence.reclaimIdleSince.Load() != 0
		})
		if open := func() bool {
			sendBuffer.mutex.Lock()
			defer sendBuffer.mutex.Unlock()
			return sendBuffer.activeSendSequences[sequence]
		}(); !open {
			t.Fatal("the first sequence gave its place up during its handshake")
		}
		if err := p.waitResult("the first message", first); err != nil {
			t.Fatal(err)
		}
		session := p.clients[0].EncryptionSessionManager().Lookup(p.ids[1], sequenceTlsRoleClient, false)
		if session == nil {
			t.Fatal("no session")
		}
		if established, _ := session.handshakeEnd(); established == nil {
			t.Fatal("the handshake is not waiting for its answer")
		}

		func() {
			p.wireLock.Lock()
			defer p.wireLock.Unlock()
			answer = true
		}()
		if err := p.waitResult("the companion message", companion); err != nil {
			t.Fatal(err)
		}
		if sessionEstablishedEpochId(session) == (Id{}) {
			t.Fatal("the handshake did not end")
		}
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		if len(epochs) != 1 {
			t.Fatalf("%d handshakes in the first session, want 1", len(epochs))
		}
	})
}

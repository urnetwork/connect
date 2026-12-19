package connect

// An established epoch's outbox loop has shipped the handshake's last flight
// and has nothing left to ship, so it ends (the 2026-12-16 idle goroutine
// inventory: one parked per session, 7 on the phone at idle).

import (
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	encryptOutboxTakeFrame = "github.com/urnetwork/connect/v2026.(*sequenceTlsTransport).TakeOutbox"
	encryptOutboxLoopFrame = "github.com/urnetwork/connect/v2026.(*peerEncryptionSession).outboxLoop"
)

// The sending and receiving sessions of a wire pair, established by one
// application receipt.
func establishTlsWirePairSessionsForTest(t *testing.T, p *tlsWirePair) (sender *peerEncryptionSession, receiver *peerEncryptionSession) {
	t.Helper()
	if err := p.waitResult("first application receipt", p.send("first")); err != nil || !slices.Equal(p.deliveries(1), []string{"first"}) {
		t.Fatalf("first application ack=%v deliveries=%v", err, p.deliveries(1))
	}
	sender = p.clients[0].EncryptionSessionManager().Lookup(p.ids[1], sequenceTlsRoleClient, false)
	receiver = p.clients[1].EncryptionSessionManager().Lookup(p.ids[0], sequenceTlsRoleServer, false)
	if sender == nil || receiver == nil || sender.Cipher() == nil || receiver.Cipher() == nil {
		t.Fatal("the pair's sessions did not establish")
	}
	return sender, receiver
}

// Both established sessions run no outbox loop, and they still carry
// application data.
func TestEstablishedSessionsRunNoOutboxLoop(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, nil)
		defer p.close()
		establishTlsWirePairSessionsForTest(t, p)
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn(encryptOutboxTakeFrame, encryptOutboxLoopFrame); count != 0 {
			t.Errorf("%d outbox loops of established sessions, want none: %v", count, idleBubbleGoroutineWaitFrames())
		}
		if err := p.waitResult("second application receipt", p.send("second")); err != nil || !slices.Equal(p.deliveries(1), []string{"first", "second"}) {
			t.Fatalf("second application ack=%v deliveries=%v", err, p.deliveries(1))
		}
	})
}

// A TLS close of an established session after its outbox loop ended ships
// nothing and blocks nothing, and the pair still closes and joins (p.close).
func TestEstablishedSessionLateTlsCloseShipsNothing(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, nil)
		defer p.close()
		sender, receiver := establishTlsWirePairSessionsForTest(t, p)
		synctest.Wait()

		var handshakeControls atomic.Int64
		p.setWirePolicy(func(side int, wire []byte) bool {
			if tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake) != nil {
				handshakeControls.Add(1)
			}
			return true
		})
		sender.closeTls()
		receiver.closeTls()
		synctest.Wait()
		if count := handshakeControls.Load(); count != 0 {
			t.Fatalf("%d handshake controls shipped after the TLS close, want none", count)
		}
		if count := idleBubbleGoroutinesWaitingIn(encryptOutboxTakeFrame, encryptOutboxLoopFrame); count != 0 {
			t.Errorf("%d outbox loops after the TLS close, want none: %v", count, idleBubbleGoroutineWaitFrames())
		}
	})
}

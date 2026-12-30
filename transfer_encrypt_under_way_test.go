package connect

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// An attempt that a responder took ahead of its order meets the ClientHellos before it once its TLS is complete
// (tlsHandshakeEpoch.underWayWithLock).

// An older attempt's ClientHello, read in its order, opens nothing while the current attempt is under way, and that is until
// the peer's identity proof is verified and this side's has gone, or its time is up. Once the attempt ended, or where
// TlsTimeout bounds none, it opens.
func TestOlderClientHelloLeavesAnAttemptThatAwaitsTheProof(t *testing.T) {
	const tlsTimeout = time.Hour
	lane := receiveSequenceHeadKey{EncryptionRole: sequenceTlsRoleServer}
	for _, c := range []struct {
		name string
		// the current attempt's TLS is done, with handshakeErr
		completed    bool
		handshakeErr error
		// nothing is awaited any more, and whether for want of a proof
		ended          bool
		identityFailed bool
		// this side's own proof has yet to go, and how long ago the attempt began
		awaitsHandOff bool
		age           time.Duration
		// what is offered, and the place of its sequence, where the current attempt's is 1
		newer     bool
		openOrder uint64
		unbounded bool
		opens     bool
	}{
		{name: "TLS runs", openOrder: 1},
		{name: "awaits the proof", completed: true, openOrder: 1},
		{name: "awaits the proof, a newer one", completed: true, newer: true, openOrder: 1, opens: true},
		{name: "awaits the proof, a restarted client", completed: true, openOrder: 2, opens: true},
		{name: "awaits the proof, no timeout", completed: true, openOrder: 1, unbounded: true, opens: true},
		{name: "came about", completed: true, ended: true, openOrder: 1, opens: true},
		{name: "verified, its own proof to go", completed: true, ended: true, awaitsHandOff: true, openOrder: 1},
		{name: "verified, its own proof to go, a restarted client", completed: true, ended: true, awaitsHandOff: true, openOrder: 2, opens: true},
		{name: "verified, its own proof never went", completed: true, ended: true, awaitsHandOff: true, age: tlsTimeout, openOrder: 1, opens: true},
		{name: "no proof in its time", completed: true, ended: true, identityFailed: true, openOrder: 1, opens: true},
		{name: "TLS failed", completed: true, handshakeErr: errors.New("failed"), ended: true, openOrder: 1, opens: true},
	} {
		sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
		sess.settings.TlsTimeout = tlsTimeout
		if c.unbounded {
			sess.settings.TlsTimeout = 0
		}
		olderId, currentId, newerId := NewId(), NewId(), NewId()
		e := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), c.completed, c.handshakeErr)
		sess.stateLock.Lock()
		e.helloCarrier = handshakeCarrier{lane: lane, openOrder: 1}
		e.establishmentDone = make(chan struct{})
		if c.ended {
			close(e.establishmentDone)
		}
		e.identityFailed = c.identityFailed
		e.awaitingProofHandOff = c.awaitsHandOff
		e.startTime = time.Now().Add(-c.age)
		sess.stateLock.Unlock()
		offeredId := olderId
		if c.newer {
			offeredId = newerId
		}
		sess.deliverHandshakeFromCarrier(testAttemptClientHello(2), offeredId, handshakeCarrier{lane: lane, openOrder: c.openOrder})
		want := currentId
		if c.opens {
			want = offeredId
		}
		if _, gotId, _ := testCurrentAttempt(sess); gotId != want {
			t.Errorf("%s: the session is at %s, want %s", c.name, gotId, want)
		}
		cleanup()
	}
}

// A client's first ClientHello is still on its way when the client gives that attempt up and begins the next one on the same
// sequence. The peer takes the second attempt early and completes its TLS, and reads the first ClientHello while the attempt
// is under way still: before it knows the key that the client's proof is verified with, or before its own proof goes. The
// second attempt comes about, and no third one is needed.
func TestAttemptTakenEarlyOutlivesTheClientHelloBeforeIt(t *testing.T) {
	for _, ownProof := range []bool{false, true} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			// what the peer waits for, and whether its own proof does
			goOn := make(chan struct{})
			var ownProofWaits atomic.Bool
			pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
				// one sequence carries both attempts, and the second follows the first at once
				settings.SendBufferSettings.AckTimeout = 10 * time.Minute
				settings.SendBufferSettings.IdleTimeout = 10 * time.Minute
				settings.EncryptionSettings.TlsInitialRetryInterval = time.Second
				settings.EncryptionSettings.TlsInitialRetryStagger = 0
				if side != 1 {
					return
				}
				if ownProof {
					settings.EncryptionSettings.beforeIdentityProofSentForTest = func(_ Id, role sequenceTlsRole) {
						if role == sequenceTlsRoleServer {
							ownProofWaits.Store(true)
							<-goOn
						}
					}
					return
				}
				newFetcher := settings.EncryptionSettings.NewPeerClientPublicKeyFetcher
				settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peer Id) func(context.Context) ([]byte, error) {
					fetch := newFetcher(peer)
					return func(ctx context.Context) ([]byte, error) {
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-goOn:
							return fetch(ctx)
						}
					}
				}
			})
			defer pair.close()
			goesOn := sync.OnceFunc(func() { close(goOn) })
			defer goesOn()
			// the client's attempts in their order, the Pack with the first ClientHello, and whether the peer read it
			attemptIds := []Id{}
			var first []byte
			arrives, read := false, false
			pair.setWirePolicy(func(side int, wire []byte) bool {
				if side == 1 {
					envelope := &protocol.TransferFrame{}
					if err := ProtoUnmarshal(wire, envelope); err != nil {
						t.Error(err)
					}
					read = read || arrives && envelope.GetAck() != nil && !envelope.GetAck().GetSelective()
					return true
				}
				hello := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
				if ownProof && !ownProofWaits.Load() && hello == nil &&
					tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) != nil {
					// one that comes before the peer's TLS is complete is verified after the peer's own proof went
					return false
				}
				if hello == nil || !isClientHelloRecord(hello.Payload) {
					return true
				}
				attemptId := RequireIdFromBytes(hello.EpochId)
				if !slices.Contains(attemptIds, attemptId) {
					attemptIds = append(attemptIds, attemptId)
				}
				if attemptId != attemptIds[0] {
					return true
				}
				first = slices.Clone(wire)
				return arrives
			})
			pair.send("on the second attempt")
			waits := func() bool {
				session := pair.clients[1].EncryptionSessionManager().Lookup(pair.ids[0], sequenceTlsRoleServer, false)
				if session == nil {
					return false
				}
				session.stateLock.Lock()
				defer session.stateLock.Unlock()
				e := session.epoch
				if e == nil || !isClosed(e.handshakeDone) || !e.awaitingProofHandOff && ownProof {
					return false
				}
				return e.peerIdentityVerified == ownProof && (ownProof || len(e.pendingPeerIdentityProof) != 0)
			}
			for start := time.Now(); !waits(); synctest.Wait() {
				if time.Minute < time.Since(start) {
					t.Fatalf("own proof %t: the peer did not take the second attempt early", ownProof)
				}
				time.Sleep(100 * time.Millisecond)
			}
			pair.wireLock.Lock()
			arrives = true
			late := MessagePoolCopy(first)
			pair.wireLock.Unlock()
			pair.in[1] <- late
			pair.await("the receipt of the first ClientHello", func() bool { return read })
			goesOn()
			pair.awaitWithin("the message", retryWaitReachBound, func() bool {
				return slices.Equal(pair.deliveries(1), []string{"on the second attempt"})
			})
			pair.wireLock.Lock()
			defer pair.wireLock.Unlock()
			if len(attemptIds) != 2 {
				t.Fatalf("own proof %t: the client began %d attempts, want 2", ownProof, len(attemptIds))
			}
		})
	}
}

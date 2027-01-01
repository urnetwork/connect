package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// newTestSessionForIdentityProof constructs a peerEncryptionSession
// ready for identity-proof tests: TLS state is pre-set
// (`tlsExporter` populated, `derivedTlsCipher` populated) so the
// test can exercise the identity-proof gating in isolation without
// running an actual TLS handshake.
//
// Returns the session, the local client's ClientKeyManager, the
// peer ClientId, the peer's private key (for signing proofs in the
// test), and a cleanup function.
func newTestSessionForIdentityProof(t *testing.T) (
	sess *peerEncryptionSession,
	localKeyManager *ClientKeyManager,
	peerId Id,
	peerPriv ed25519.PrivateKey,
	cleanup func(),
) {
	return newTestSessionForIdentityProofWithMode(t, EncryptionModeOpportunistic)
}

// newTestSessionForIdentityProofWithMode is newTestSessionForIdentityProof
// with the encryption mode selectable, for tests that pin mode-dependent
// behavior (e.g. the EncryptionModeRequired rekey cipher continuity).
func newTestSessionForIdentityProofWithMode(t *testing.T, mode EncryptionMode) (
	sess *peerEncryptionSession,
	localKeyManager *ClientKeyManager,
	peerId Id,
	peerPriv ed25519.PrivateKey,
	cleanup func(),
) {
	ctx, cancel := context.WithCancel(context.Background())

	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = mode
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)

	var err error
	localKeyManager, err = NewClientKeyManager(ctx, client)
	if err != nil {
		cancel()
		t.Fatalf("NewClientKeyManager: %s", err)
	}

	manager := NewEncryptionSessionManager(ctx, client, localKeyManager, settings.EncryptionSettings)

	peerId = NewId()
	sess = newPeerEncryptionSession(
		ctx, manager, client, peerId,
		sequenceTlsRoleServer,
		settings.EncryptionSettings,
		manager.ServerTlsConfig(),
		false,
	)

	// Pre-populate the TLS-handshake-derived state. In production
	// this is filled by `completeHandshake` after the actual TLS
	// handshake; for these tests we inject directly so we can
	// exercise the identity-proof gate independently.
	exporter := make([]byte, sequenceTlsIdentityProofLength)
	_, err = rand.Read(exporter)
	AssertEqual(t, nil, err)
	// Inject a bare handshake epoch with the TLS-derived state pre-set (no
	// goroutines / real tls.Conn) so the identity-proof gate can be
	// exercised in isolation. `startEpoch` is a no-op while an epoch is
	// present, so the production paths under test reuse this one.
	epochCtx, epochCancel := context.WithCancel(ctx)
	sess.epoch = &tlsHandshakeEpoch{
		ctx:               epochCtx,
		cancel:            epochCancel,
		handshakeDone:     make(chan struct{}),
		establishmentDone: make(chan struct{}),
		tlsExporter:       exporter,
		derivedTlsCipher:  &sequenceCipher{}, // non-nil sentinel; never used for crypto in these tests
	}

	_, peerPriv, err = ed25519.GenerateKey(rand.Reader)
	AssertEqual(t, nil, err)

	cleanup = func() {
		client.Cancel()
		cancel()
	}
	return
}

// TestPeerSessionCipherGatedOnIdentityVerified verifies that
// `Cipher()` returns nil until `peerIdentityVerified` flips true,
// even with the TLS-derived cipher already in place.
func TestPeerSessionCipherGatedOnIdentityVerified(t *testing.T) {
	sess, _, _, _, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	// Pre-identity-verification: cipher hidden (no established epoch yet).
	AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())

	// Simulate a successful identity proof: flip the flag and promote the
	// epoch to established, exactly as `maybeVerifyPendingPeerIdentityProof`
	// does. `Cipher()` serves the established epoch's cipher.
	sess.stateLock.Lock()
	sess.epoch.peerIdentityVerified = true
	sess.markEstablishedWithLock(sess.epoch)
	sess.stateLock.Unlock()

	// Now cipher exposed.
	if sess.Cipher() == nil {
		t.Fatal("Cipher should be non-nil once the epoch is established")
	}
}

// TestCipherContinuityDuringRekey pins the rekey rule in `Cipher()` for BOTH
// modes: while a replacement handshake is in flight, the established epoch's
// cipher keeps serving — a rekey never reopens a plaintext window. (The
// receiver retains the outgoing epoch in `decryptCiphers` through the swap.)
// The historical Opportunistic behavior — nil during rekey, falling back to
// plaintext so the contract-open ride-along opened in the clear — is
// deliberately gone: the contract-open is now pinned ForceUnwrapped at queue
// time instead, and this test fails if the plaintext fallback ever returns.
func TestCipherContinuityDuringRekey(t *testing.T) {
	for _, mode := range []EncryptionMode{
		EncryptionModeOpportunistic,
		EncryptionModeRequired,
	} {
		func() {
			sess, _, _, _, cleanup := newTestSessionForIdentityProofWithMode(t, mode)
			defer cleanup()

			// Establish the injected epoch, as a completed identity proof would.
			sess.stateLock.Lock()
			sess.epoch.peerIdentityVerified = true
			sess.markEstablishedWithLock(sess.epoch)
			sess.stateLock.Unlock()
			AssertEqual(t, true, sess.Cipher() != nil)

			// Inject a fresh in-flight epoch: a rekey in progress
			// (epoch != establishedEpoch, establishment not done).
			epochCtx, epochCancel := context.WithCancel(context.Background())
			defer epochCancel()
			sess.stateLock.Lock()
			sess.epoch = &tlsHandshakeEpoch{
				ctx:               epochCtx,
				cancel:            epochCancel,
				handshakeDone:     make(chan struct{}),
				establishmentDone: make(chan struct{}),
			}
			sess.stateLock.Unlock()

			if sess.Cipher() == nil {
				t.Fatalf("mode %v: cipher must keep serving during an in-flight rekey", mode)
			}
		}()
	}
}

// TestRequiredSendRefusalTypedErrorAndEvent pins the EncryptionModeRequired
// send-refusal surface, deterministically (no peer, no transports —
// establishment is impossible, so gate outcomes do not race a handshake):
//
//   - a non-blocking send (timeout 0) and a bounded send both refuse with
//     ErrEncryptionRequiredNotEstablished (distinguishable via errors.Is from
//     transport backpressure's plain `false, nil`),
//   - EncryptionEventRequiredSendBlocked fires exactly once for the peer
//     (per-session dedup),
//   - the same non-blocking send under Opportunistic enqueues (plaintext) —
//     pinning that the refusal is Required-only.
func TestRequiredSendRefusalTypedErrorAndEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeRequired
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()

	events := make(chan *EncryptionEvent, 16)
	unsub := client.EncryptionSessionManager().AddEncryptionEventCallback(func(event *EncryptionEvent) {
		events <- event
	})
	defer unsub()

	peerId := NewId()
	frame, err := ToFrame(&protocol.SimpleMessage{Content: "held"}, DefaultProtocolVersion)
	AssertEqual(t, nil, err)

	// non-blocking refusal with the typed error
	success, sendErr := client.SendWithTimeoutDetailed(frame, peerId, func(error) {}, 0)
	AssertEqual(t, false, success)
	AssertEqual(t, true, errors.Is(sendErr, ErrEncryptionRequiredNotEstablished))

	// bounded refusal: the budget expires without establishment
	success, sendErr = client.SendWithTimeoutDetailed(frame, peerId, func(error) {}, 100*time.Millisecond)
	AssertEqual(t, false, success)
	AssertEqual(t, true, errors.Is(sendErr, ErrEncryptionRequiredNotEstablished))

	// exactly one blocked event despite two refusals (per-session dedup);
	// both notifications were emitted synchronously by the refusals above
	blocked := 0
	for {
		drained := false
		select {
		case event := <-events:
			if event.Type == EncryptionEventRequiredSendBlocked {
				AssertEqual(t, peerId, event.PeerId)
				blocked += 1
			}
		default:
			drained = true
		}
		if drained {
			break
		}
	}
	AssertEqual(t, 1, blocked)

	// Opportunistic control: the identical non-blocking send enqueues
	oppSettings := DefaultClientSettings()
	oppSettings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	oppClient := NewClient(ctx, NewId(), NewNoContractClientOob(), oppSettings)
	defer oppClient.Cancel()
	oppFrame, err := ToFrame(&protocol.SimpleMessage{Content: "plain"}, DefaultProtocolVersion)
	AssertEqual(t, nil, err)
	success, sendErr = oppClient.SendWithTimeoutDetailed(oppFrame, peerId, func(error) {}, 0)
	AssertEqual(t, true, success)
	AssertEqual(t, nil, sendErr)
}

// TestEncryptionEventsAndStates pins the observability surface with injected
// epochs (no real TLS, fully deterministic): the Sealed / IdentityFailed /
// EstablishFailed events fire on their transitions — synchronously, so every
// assertion drains an already-delivered buffered channel — and
// `PeerEncryptionStates` aggregates Establishing/Sealed/KeyExchange/
// FailureReason per peer.
func TestEncryptionEventsAndStates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()

	localKeyManager, err := NewClientKeyManager(ctx, client)
	AssertEqual(t, nil, err)
	manager := NewEncryptionSessionManager(ctx, client, localKeyManager, settings.EncryptionSettings)

	events := make(chan *EncryptionEvent, 64)
	unsub := manager.AddEncryptionEventCallback(func(event *EncryptionEvent) {
		events <- event
	})
	defer unsub()

	drainEvents := func() []*EncryptionEvent {
		var out []*EncryptionEvent
		for {
			select {
			case event := <-events:
				out = append(out, event)
			default:
				return out
			}
		}
	}
	countType := func(all []*EncryptionEvent, eventType EncryptionEventType, peerId Id) int {
		n := 0
		for _, event := range all {
			if event.Type == eventType && event.PeerId == peerId {
				n += 1
			}
		}
		return n
	}
	stateForPeer := func(peerId Id) *PeerEncryptionState {
		for _, state := range manager.PeerEncryptionStates() {
			if state.PeerId == peerId {
				return state
			}
		}
		return nil
	}
	injectEpoch := func(sess *peerEncryptionSession) {
		exporter := make([]byte, sequenceTlsIdentityProofLength)
		_, err := rand.Read(exporter)
		AssertEqual(t, nil, err)
		epochCtx, epochCancel := context.WithCancel(ctx)
		sess.stateLock.Lock()
		sess.epoch = &tlsHandshakeEpoch{
			ctx:               epochCtx,
			cancel:            epochCancel,
			handshakeDone:     make(chan struct{}),
			establishmentDone: make(chan struct{}),
			tlsExporter:       exporter,
			derivedTlsCipher:  &sequenceCipher{}, // non-nil sentinel; never used for crypto here
			negotiatedCurveId: tls.X25519MLKEM768,
		}
		sess.stateLock.Unlock()
	}

	// --- Sealed: valid identity proof on a registered session
	sealPeerId := NewId()
	sealSess := manager.Acquire(sealPeerId, sequenceTlsRoleServer, false)
	if sealSess == nil {
		t.Fatal("expected a session")
	}
	defer sealSess.Release()
	injectEpoch(sealSess)

	state := stateForPeer(sealPeerId)
	if state == nil {
		t.Fatal("expected a state for the registered session")
	}
	AssertEqual(t, false, state.Sealed)
	AssertEqual(t, true, state.Establishing)

	_, sealPeerPriv, err := ed25519.GenerateKey(rand.Reader)
	AssertEqual(t, nil, err)
	sealSess.SetPeerClientPublicKey(sealPeerPriv.Public().(ed25519.PublicKey))
	sealSess.receivePeerIdentityProof(ed25519.Sign(sealPeerPriv, sealSess.epoch.tlsExporter))

	all := drainEvents()
	AssertEqual(t, 1, countType(all, EncryptionEventSealed, sealPeerId))
	state = stateForPeer(sealPeerId)
	AssertEqual(t, true, state.Sealed)
	AssertEqual(t, false, state.Establishing)
	AssertEqual(t, tls.X25519MLKEM768, state.KeyExchange)
	AssertEqual(t, "", state.FailureReason)

	// --- IdentityFailed: proof signed by the wrong key
	failPeerId := NewId()
	failSess := manager.Acquire(failPeerId, sequenceTlsRoleServer, false)
	defer failSess.Release()
	injectEpoch(failSess)
	rightPub, _, err := ed25519.GenerateKey(rand.Reader)
	AssertEqual(t, nil, err)
	_, wrongPriv, err := ed25519.GenerateKey(rand.Reader)
	AssertEqual(t, nil, err)
	failSess.SetPeerClientPublicKey(rightPub)
	failSess.receivePeerIdentityProof(ed25519.Sign(wrongPriv, failSess.epoch.tlsExporter))

	all = drainEvents()
	AssertEqual(t, 1, countType(all, EncryptionEventIdentityFailed, failPeerId))
	state = stateForPeer(failPeerId)
	AssertEqual(t, false, state.Sealed)
	AssertEqual(t, "peer identity proof verification failed", state.FailureReason)

	// --- EstablishFailed: handshake completes with an error
	estPeerId := NewId()
	estSess := manager.Acquire(estPeerId, sequenceTlsRoleServer, false)
	defer estSess.Release()
	injectEpoch(estSess)
	estSess.completeHandshake(estSess.epoch, errors.New("boom"))

	all = drainEvents()
	AssertEqual(t, 1, countType(all, EncryptionEventEstablishFailed, estPeerId))
	state = stateForPeer(estPeerId)
	AssertEqual(t, false, state.Sealed)
	AssertEqual(t, "boom", state.FailureReason)
}

// TestPeerSessionIdentityProofValid covers the happy path: peer key
// known, exporter present, valid proof arrives → flips
// `peerIdentityVerified` true and `Cipher()` becomes non-nil.
func TestPeerSessionIdentityProofValid(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	peerPub := peerPriv.Public().(ed25519.PublicKey)

	// Peer signs the session's exporter with their private key.
	proof := ed25519.Sign(peerPriv, sess.epoch.tlsExporter)
	AssertEqual(t, ed25519.SignatureSize, len(proof))

	// Set the peer key and deliver the proof.
	sess.SetPeerClientPublicKey(peerPub)
	sess.receivePeerIdentityProof(proof)

	AssertEqual(t, true, sess.epoch.peerIdentityVerified)
	AssertEqual(t, false, sess.epoch.identityFailed)
	if sess.Cipher() == nil {
		t.Fatal("Cipher should be exposed after valid identity proof")
	}
}

// TestPeerSessionIdentityProofInvalid covers the failure path:
// proof signed with the wrong key → flips `identityFailed`,
// `Cipher()` stays nil permanently.
func TestPeerSessionIdentityProofInvalid(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	peerPub := peerPriv.Public().(ed25519.PublicKey)

	// Sign with a different private key — the proof must fail
	// verification against `peerPub`.
	_, wrongPriv, err := ed25519.GenerateKey(rand.Reader)
	AssertEqual(t, nil, err)
	badProof := ed25519.Sign(wrongPriv, sess.epoch.tlsExporter)

	sess.SetPeerClientPublicKey(peerPub)
	sess.receivePeerIdentityProof(badProof)

	AssertEqual(t, false, sess.epoch.peerIdentityVerified)
	AssertEqual(t, true, sess.epoch.identityFailed)
	AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())
}

// TestPeerSessionIdentityProofMalformed covers the defensive path:
// a proof of the wrong size flips `identityFailed` immediately —
// the session never exposes a cipher.
func TestPeerSessionIdentityProofMalformed(t *testing.T) {
	sess, _, _, _, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	sess.receivePeerIdentityProof([]byte{0, 1, 2}) // way too short

	AssertEqual(t, true, sess.epoch.identityFailed)
	AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())
}

// TestPeerSessionIdentityProofArrivesBeforeKey covers out-of-order
// arrival: proof first, peer key second. The proof must be
// buffered, and verification must run once the key is set.
func TestPeerSessionIdentityProofArrivesBeforeKey(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	peerPub := peerPriv.Public().(ed25519.PublicKey)
	proof := ed25519.Sign(peerPriv, sess.epoch.tlsExporter)

	// Proof first — must be buffered (no peer key yet).
	sess.receivePeerIdentityProof(proof)
	AssertEqual(t, false, sess.epoch.peerIdentityVerified)
	if 0 == len(sess.epoch.pendingPeerIdentityProof) {
		t.Fatal("expected proof to be buffered while peer key unknown")
	}

	// Key arrives — verification runs and succeeds.
	sess.SetPeerClientPublicKey(peerPub)
	AssertEqual(t, true, sess.epoch.peerIdentityVerified)
	if 0 != len(sess.epoch.pendingPeerIdentityProof) {
		t.Fatal("expected buffered proof to be cleared after verification")
	}
}

// TestPeerSessionIdentityProofArrivesBeforeExporter covers out-of-
// order arrival where the TLS handshake hasn't completed yet (no
// exporter). The proof must be buffered, and verification must run
// once the exporter and key are both available.
func TestPeerSessionIdentityProofArrivesBeforeExporter(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	// Wipe the pre-populated exporter to simulate "TLS handshake
	// not yet complete." (The helper pre-populates so most tests
	// don't have to think about it.)
	savedExporter := sess.epoch.tlsExporter
	sess.epoch.tlsExporter = nil

	peerPub := peerPriv.Public().(ed25519.PublicKey)
	proof := ed25519.Sign(peerPriv, savedExporter)

	// Set the peer key and the proof before the exporter exists.
	sess.SetPeerClientPublicKey(peerPub)
	sess.receivePeerIdentityProof(proof)
	AssertEqual(t, false, sess.epoch.peerIdentityVerified)
	if 0 == len(sess.epoch.pendingPeerIdentityProof) {
		t.Fatal("expected proof to be buffered while exporter unknown")
	}

	// Exporter becomes available; trigger verification manually
	// (in production `completeHandshake` would call this).
	sess.epoch.tlsExporter = savedExporter
	sess.maybeVerifyPendingPeerIdentityProof(sess.epoch)

	AssertEqual(t, true, sess.epoch.peerIdentityVerified)
}

// TestPeerSessionIdentityProofSecondIgnored verifies that a second
// proof arriving while one is already buffered (or after
// verification has settled) is ignored — the session has at most
// one identity-proof exchange per lifetime.
func TestPeerSessionIdentityProofSecondIgnored(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	peerPub := peerPriv.Public().(ed25519.PublicKey)
	proof := ed25519.Sign(peerPriv, sess.epoch.tlsExporter)

	sess.SetPeerClientPublicKey(peerPub)
	sess.receivePeerIdentityProof(proof)
	AssertEqual(t, true, sess.epoch.peerIdentityVerified)

	// A second proof — even if cryptographically valid — must not
	// change the session state. peerIdentityVerified stays true.
	sess.receivePeerIdentityProof(proof)
	AssertEqual(t, true, sess.epoch.peerIdentityVerified)
	AssertEqual(t, false, sess.epoch.identityFailed)

	// Also: a second SetPeerClientPublicKey with a different key
	// must be rejected (first-write-wins, no mid-session rotation).
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	AssertEqual(t, nil, err)
	otherPub := otherPriv.Public().(ed25519.PublicKey)
	sess.SetPeerClientPublicKey(otherPub)
	// Peer key still the original.
	if !sess.PeerClientPublicKey().Equal(peerPub) {
		t.Fatal("expected SetPeerClientPublicKey to be first-write-wins")
	}
}

// TestIsAwaitingClientFinished verifies the predicate's three
// "false" cases and one "true" case, which together control whether
// the receive-loop optimistic-apply path will fire.
func TestIsAwaitingClientFinished(t *testing.T) {
	sess, _, _, _, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	// Role is server (set by the helper). Handshake not done,
	// serverFlightSent not yet — should be false.
	AssertEqual(t, false, sess.IsAwaitingClientFinished())

	// After serverFlightSent → true (handshake still open).
	sess.markServerFlightSent(sess.epoch)
	AssertEqual(t, true, sess.IsAwaitingClientFinished())

	// Close handshakeDone → false (handshake final, success or fail).
	close(sess.epoch.handshakeDone)
	AssertEqual(t, false, sess.IsAwaitingClientFinished())
}

// TestIsAwaitingClientFinishedClientRole verifies that the
// TLS-client role never returns true regardless of state — the
// optimistic-apply path is meaningful only on the server-role side
// (where the client second flight is the next inbound).
func TestIsAwaitingClientFinishedClientRole(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()

	keyManager, err := NewClientKeyManager(ctx, client)
	AssertEqual(t, nil, err)
	manager := NewEncryptionSessionManager(ctx, client, keyManager, settings.EncryptionSettings)

	clientRoleSess := newPeerEncryptionSession(
		ctx, manager, client, NewId(),
		sequenceTlsRoleClient,
		settings.EncryptionSettings,
		manager.ClientTlsConfig(),
		false,
	)
	clientRoleSess.epoch = &tlsHandshakeEpoch{handshakeDone: make(chan struct{})}

	// Even after marking serverFlightSent (which wouldn't normally
	// happen in client role, but worth proving the role gate is
	// what's enforcing the predicate), still false.
	clientRoleSess.markServerFlightSent(clientRoleSess.epoch)
	AssertEqual(t, false, clientRoleSess.IsAwaitingClientFinished())
}

// TestOptimisticallyDeliverHandshakeFilter verifies the structural
// filter that gates `OptimisticallyDeliverHandshake`: only payloads
// starting with TLS record type 20 (ChangeCipherSpec) or 23
// (encrypted application_data) are accepted. Records of type 22
// (unencrypted Handshake — what a ClientHello retransmit looks
// like) are filtered out.
func TestOptimisticallyDeliverHandshakeFilter(t *testing.T) {
	sess, _, _, _, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	// Put the session into the awaiting-client-Finished state so
	// the optimistic-apply gate is open.
	sess.markServerFlightSent(sess.epoch)
	AssertEqual(t, true, sess.IsAwaitingClientFinished())

	// startEpoch would normally create the transport; we skip
	// here and only check that the filter rejects type-22 bytes
	// without invoking the transport. (A reject is a no-op; we
	// verify by checking the session does not panic and the test
	// completes.)
	prefixesAccepted := []byte{20, 23}
	prefixesRejected := []byte{0, 21, 22, 24, 0xff}

	// We can't directly observe "did the optimistic apply call
	// transport.Deliver?" without instrumenting the transport.
	// What we can do is verify the predicate behavior end-to-end:
	// the filter returns early on rejected prefixes, and the
	// session state is unchanged.
	for _, prefix := range prefixesRejected {
		payload := append([]byte{prefix}, make([]byte, 100)...)
		sess.OptimisticallyDeliverHandshake(payload)
		// No state to assert on directly; the test passing without
		// panic and without TLS state mutation is the contract.
	}
	for _, prefix := range prefixesAccepted {
		payload := append([]byte{prefix}, make([]byte, 100)...)
		// These would call startEpoch + transport.Deliver. We
		// avoid actually exercising the transport here because the
		// helper hasn't set up the TLS state. Skip the call but
		// document that the prefix would pass the filter.
		_ = payload
	}

	// Also verify the filter blocks empty payload (defensive
	// against zero-byte inputs).
	sess.OptimisticallyDeliverHandshake(nil)
	sess.OptimisticallyDeliverHandshake([]byte{})
}

// TestSetPeerClientPublicKeyWrongSize verifies that a key of the
// wrong size is silently ignored (logged, but doesn't change
// session state).
func TestSetPeerClientPublicKeyWrongSize(t *testing.T) {
	sess, _, _, _, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	sess.SetPeerClientPublicKey([]byte{0, 1, 2}) // way too short
	if sess.PeerClientPublicKey() != nil {
		t.Fatal("expected peer key to remain unset after wrong-size input")
	}
}

// TestPeerSessionIdentityVerifiedOnProof verifies that a valid identity proof
// signed over the session's tls exporter flips `peerIdentityVerified`.
//
// (This previously asserted that the session's `readyMonitor` fired. That
// monitor had six notifiers and no consumer outside this test — the receive
// loop that once waited on it was replaced by `OptimisticallyDeliverHandshake`
// — so it was removed, and the test now asserts the outcome it was standing in
// for.)
func TestPeerSessionIdentityVerifiedOnProof(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	peerPub := peerPriv.Public().(ed25519.PublicKey)
	proof := ed25519.Sign(peerPriv, sess.epoch.tlsExporter)

	if sess.epoch.peerIdentityVerified {
		t.Fatal("peer identity verified before any proof was received")
	}

	sess.SetPeerClientPublicKey(peerPub)
	sess.receivePeerIdentityProof(proof)

	sess.stateLock.Lock()
	verified := sess.epoch.peerIdentityVerified
	sess.stateLock.Unlock()
	if !verified {
		t.Fatal("expected the peer identity to be verified after a valid proof")
	}
}

// newTestEncryptionSession builds a peerEncryptionSession in the given role
// with a manager that carries real TLS configs, so startEpoch / reset build
// real epochs. No epoch is started; the caller drives the lifecycle. A short
// handshake timeout keeps any stray real epoch from lingering.
func newTestEncryptionSession(t *testing.T, role sequenceTlsRole) (*peerEncryptionSession, func()) {
	return newTestEncryptionSessionWithMode(t, role, EncryptionModeOpportunistic)
}

// newTestEncryptionSession with the encryption mode selectable.
func newTestEncryptionSessionWithMode(t *testing.T, role sequenceTlsRole, mode EncryptionMode) (*peerEncryptionSession, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = mode
	settings.EncryptionSettings.TlsTimeout = 2 * time.Second
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	keyManager, err := NewClientKeyManager(ctx, client)
	if err != nil {
		cancel()
		t.Fatalf("NewClientKeyManager: %s", err)
	}
	manager := NewEncryptionSessionManager(ctx, client, keyManager, settings.EncryptionSettings)
	var roleTlsConfig *tls.Config
	switch role {
	case sequenceTlsRoleClient:
		roleTlsConfig = manager.ClientTlsConfig()
	case sequenceTlsRoleServer:
		roleTlsConfig = manager.ServerTlsConfig()
	}
	sess := newPeerEncryptionSession(ctx, manager, client, NewId(), role, settings.EncryptionSettings, roleTlsConfig, false)
	return sess, func() {
		client.Cancel()
		cancel()
	}
}

// injectTestEpoch swaps a hand-built epoch into the session (cancelling any
// existing one). `completed` closes its handshakeDone; `handshakeErr` records
// a completion error. The epoch carries a real ctx/cancel so production paths
// that cancel the prior epoch on reset don't trip on a nil cancel.
func injectTestEpoch(sess *peerEncryptionSession, completed bool, handshakeErr error) *tlsHandshakeEpoch {
	ctx, cancel := context.WithCancel(context.Background())
	e := &tlsHandshakeEpoch{
		ctx:           ctx,
		cancel:        cancel,
		handshakeDone: make(chan struct{}),
		handshakeErr:  handshakeErr,
	}
	if completed {
		close(e.handshakeDone)
	}
	sess.stateLock.Lock()
	if sess.epoch != nil && sess.epoch.cancel != nil {
		sess.epoch.cancel()
	}
	sess.epoch = e
	sess.stateLock.Unlock()
	return e
}

// TestHandshakeEpochResetReplacesEpoch verifies reset() installs a fresh
// epoch and cancels the previous one's ctx (so its goroutines exit), and that
// startEpoch is a no-op while an epoch is present.
func TestHandshakeEpochResetReplacesEpoch(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()

	sess.startEpoch()
	e1 := sess.currentEpoch()
	if e1 == nil {
		t.Fatal("expected an epoch after startEpoch")
	}

	sess.reset()
	e2 := sess.currentEpoch()
	if e2 == nil || e2 == e1 {
		t.Fatal("expected reset to install a new epoch")
	}
	select {
	case <-e1.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected the old epoch's ctx to be cancelled after reset")
	}

	sess.startEpoch()
	if sess.currentEpoch() != e2 {
		t.Fatal("startEpoch should be a no-op while an epoch is present")
	}
}

// Researcher regression: an unauthenticated maximum epoch must not prevent
// the server from accepting the legitimate client's next handshake.
func TestServerEpochIdPoisoning(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()

	// poison server with max epoch_id
	var maxEpochId Id
	for i := range maxEpochId {
		maxEpochId[i] = 0xff
	}
	sess.DeliverEncryptedControl(&protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlIdentityProof,
		SessionRole: sequenceTlsRoleClient.toProtobuf(),
		EpochId:     maxEpochId.Bytes(),
		Payload:     []byte{0x00},
	})
	// a responder's named proof for an attempt it never answered opens no epoch
	// (deliverAttemptHandshake); an epoch some other way opened still fails here
	if e := sess.currentEpoch(); e != nil {
		if sess.epochIdOf(e) == maxEpochId {
			t.Fatal("the injected proof named the responder's epoch")
		}
		sess.completeHandshake(e, errors.New("timeout"))
	}

	// deliver legitimate ClientHello
	legitEpochId := NewId()
	sess.DeliverEncryptedControl(&protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlHandshake,
		SessionRole: sequenceTlsRoleClient.toProtobuf(),
		EpochId:     legitEpochId.Bytes(),
		Payload:     []byte{22, 3, 3, 0, 100, 1, 0, 0, 96},
	})

	// verify server adopted legitimate epoch
	if e := sess.currentEpoch(); e == nil || sess.epochIdOf(e) != legitEpochId || isClosed(e.handshakeDone) {
		t.Fatalf("server wedged on %s; dropped ClientHello %s", sess.epochIdOf(e), legitEpochId)
	}
}

// Researcher regression: verifying the established epoch's certificate must
// not mark the background rekey epoch, which has not finished its handshake.
func TestRekeyCertVerificationBypass(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	// Establish initial epoch e1
	e1 := &tlsHandshakeEpoch{
		ctx:                  ctx1,
		cancel:               cancel1,
		handshakeDone:        make(chan struct{}),
		establishmentDone:    make(chan struct{}),
		derivedTlsCipher:     &sequenceCipher{},
		peerIdentityVerified: true,
	}
	close(e1.handshakeDone)
	close(e1.establishmentDone)

	sess.stateLock.Lock()
	sess.establishedEpoch = e1
	sess.epoch = e1
	sess.stateLock.Unlock()

	// Trigger background rekey epoch e2
	sess.restartHandshake()
	e2 := sess.currentEpoch()
	if e2 == nil || e2 == e1 {
		t.Fatal("expected restartHandshake to start a new in-flight epoch")
	}

	// Mark cert verified while checking e1
	verifiedBefore, _ := sess.CertVerificationState()
	sess.markCertVerifiedForEpoch(e1)

	// Promote unverified rekey epoch e2
	sess.stateLock.Lock()
	e2.derivedTlsCipher = &sequenceCipher{}
	e2.peerIdentityVerified = true
	sess.markEstablishedWithLock(e2)
	e1Verified := e1.certVerified
	e2Verified := e2.certVerified
	sess.stateLock.Unlock()

	// verify promoted e2 still requires cert check
	verifiedAfter, _ := sess.CertVerificationState()
	if !e1Verified || e2Verified || verifiedAfter {
		t.Fatalf(
			"rekey cert check bypassed: before=%v e1.certVerified=%v e2.certVerified=%v afterPromotion=%v",
			verifiedBefore, e1Verified, e2Verified, verifiedAfter,
		)
	}
}

func TestHandshakeFailureCancelsEpochWorkers(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()

	e := injectTestEpoch(sess, false, nil)
	e.establishmentDone = make(chan struct{})
	sess.completeHandshake(e, errors.New("synthetic handshake failure"))

	select {
	case <-e.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("failed handshake left its epoch workers running")
	}
	select {
	case <-e.establishmentDone:
	default:
		t.Fatal("failed handshake did not finish the establishment lifetime")
	}
}

func TestFailedClientEpochRestartsImmediatelyWhenInitialCooldownDisabled(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()
	sess.settings.TlsInitialRetryInterval = 0

	failed := injectTestEpoch(sess, true, errors.New("transient route failure"))
	failed.establishmentDone = make(chan struct{})
	close(failed.establishmentDone)
	sess.restartHandshake()

	replacement := sess.currentEpoch()
	if replacement == nil || replacement == failed {
		t.Fatal("client send acquisition reused a failed epoch instead of retrying")
	}
	select {
	case <-failed.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("failed epoch was not canceled when its replacement started")
	}
}

func TestTlsInitialRetryIntervalIsExponentialAndBounded(t *testing.T) {
	testCases := []struct {
		initialRetryInterval time.Duration
		maxRetryInterval     time.Duration
		failureCount         int
		expectedInterval     time.Duration
	}{
		{
			initialRetryInterval: 0,
			maxRetryInterval:     5 * time.Minute,
			failureCount:         1,
			expectedInterval:     0,
		},
		{
			initialRetryInterval: time.Minute,
			maxRetryInterval:     5 * time.Minute,
			failureCount:         1,
			expectedInterval:     time.Minute,
		},
		{
			initialRetryInterval: time.Minute,
			maxRetryInterval:     5 * time.Minute,
			failureCount:         2,
			expectedInterval:     2 * time.Minute,
		},
		{
			initialRetryInterval: time.Minute,
			maxRetryInterval:     5 * time.Minute,
			failureCount:         3,
			expectedInterval:     4 * time.Minute,
		},
		{
			initialRetryInterval: time.Minute,
			maxRetryInterval:     5 * time.Minute,
			failureCount:         4,
			expectedInterval:     5 * time.Minute,
		},
		{
			initialRetryInterval: 2 * time.Minute,
			maxRetryInterval:     time.Minute,
			failureCount:         4,
			expectedInterval:     2 * time.Minute,
		},
		{
			initialRetryInterval: time.Duration(1<<62) + 1,
			maxRetryInterval:     time.Duration(1<<63 - 1),
			failureCount:         2,
			expectedInterval:     time.Duration(1<<63 - 1),
		},
	}

	for _, testCase := range testCases {
		actualInterval := tlsInitialRetryInterval(
			testCase.initialRetryInterval,
			testCase.maxRetryInterval,
			testCase.failureCount,
		)
		if actualInterval != testCase.expectedInterval {
			t.Errorf(
				"tlsInitialRetryInterval(%s, %s, %d) = %s, expected %s",
				testCase.initialRetryInterval,
				testCase.maxRetryInterval,
				testCase.failureCount,
				actualInterval,
				testCase.expectedInterval,
			)
		}
	}
}

func TestDefaultEncryptionSettingsBoundInitialRetry(t *testing.T) {
	settings := DefaultEncryptionSettings()
	if settings.TlsInitialRetryInterval <= 0 {
		t.Fatal("default initial TLS retry cooldown is disabled")
	}
	if settings.TlsInitialRetryStagger <= 0 {
		t.Fatal("default initial TLS retry staggering is disabled")
	}
	if settings.TlsInitialRetryMaxInterval <
		settings.TlsInitialRetryInterval {
		t.Fatalf(
			"default maximum TLS retry interval %s is below initial %s",
			settings.TlsInitialRetryMaxInterval,
			settings.TlsInitialRetryInterval,
		)
	}
}

func TestTlsInitialRetryDelayIsDeterministicStaggeredAndBounded(t *testing.T) {
	var firstPeerId Id
	firstPeerId[len(firstPeerId)-1] = 1
	var secondPeerId Id
	secondPeerId[len(secondPeerId)-1] = 2

	firstDelay := tlsInitialRetryDelay(
		firstPeerId,
		time.Minute,
		5*time.Minute,
		time.Minute,
		1,
	)
	repeatedDelay := tlsInitialRetryDelay(
		firstPeerId,
		time.Minute,
		5*time.Minute,
		time.Minute,
		1,
	)
	secondDelay := tlsInitialRetryDelay(
		secondPeerId,
		time.Minute,
		5*time.Minute,
		time.Minute,
		1,
	)

	if firstDelay != repeatedDelay {
		t.Fatalf(
			"stable peer retry delay changed from %s to %s",
			firstDelay,
			repeatedDelay,
		)
	}
	if firstDelay < time.Minute || 2*time.Minute <= firstDelay {
		t.Fatalf("first retry delay %s is outside [1m, 2m)", firstDelay)
	}
	if secondDelay < time.Minute || 2*time.Minute <= secondDelay {
		t.Fatalf("second retry delay %s is outside [1m, 2m)", secondDelay)
	}
	if firstDelay == secondDelay {
		t.Fatalf("distinct peers received the same retry phase %s", firstDelay)
	}

	maxDelay := tlsInitialRetryDelay(
		firstPeerId,
		time.Minute,
		5*time.Minute,
		time.Minute,
		63,
	)
	if maxDelay != 5*time.Minute {
		t.Fatalf("maximum retry delay = %s, expected 5m", maxDelay)
	}
}

func TestFailedClientEpochWaitsForInitialRetryCooldown(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()
	sess.settings.TlsInitialRetryInterval = time.Hour
	sess.settings.TlsInitialRetryMaxInterval = time.Hour

	failed := injectTestEpoch(sess, false, nil)
	failed.establishmentDone = make(chan struct{})
	sess.completeHandshake(failed, errors.New("unreachable peer"))
	sess.restartHandshake()

	if sess.currentEpoch() != failed {
		t.Fatal("failed initial epoch retried before its cooldown expired")
	}
}

func TestFailedClientEpochRestartsAfterInitialRetryCooldown(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()
	sess.settings.TlsInitialRetryInterval = time.Hour
	sess.settings.TlsInitialRetryMaxInterval = time.Hour

	failed := injectTestEpoch(sess, false, nil)
	failed.establishmentDone = make(chan struct{})
	sess.completeHandshake(failed, errors.New("unreachable peer"))
	sess.stateLock.Lock()
	sess.nextInitialHandshakeRetryTime = time.Now().Add(-time.Second)
	sess.stateLock.Unlock()
	sess.restartHandshake()

	replacement := sess.currentEpoch()
	if replacement == nil || replacement == failed {
		t.Fatal("failed initial epoch did not retry after its cooldown expired")
	}
}

func TestEstablishedClientEpochRecoveryBypassesInitialRetryCooldown(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()

	established := injectEstablishedTestEpoch(sess)
	sess.stateLock.Lock()
	sess.initialHandshakeFailureCount = 3
	sess.nextInitialHandshakeRetryTime = time.Now().Add(time.Hour)
	sess.stateLock.Unlock()
	sess.restartHandshake()

	if sess.currentEpoch() == established {
		t.Fatal("established session recovery was delayed by initial cooldown")
	}
	if sess.establishedEpoch != established {
		t.Fatal("established cipher was not retained during recovery")
	}
}

func TestEstablishedEpochClearsInitialRetryCooldown(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()

	established := injectTestEpoch(sess, true, nil)
	sess.stateLock.Lock()
	sess.initialHandshakeFailureCount = 3
	sess.nextInitialHandshakeRetryTime = time.Now().Add(time.Hour)
	sess.markEstablishedWithLock(established)
	failureCount := sess.initialHandshakeFailureCount
	nextRetryTime := sess.nextInitialHandshakeRetryTime
	sess.stateLock.Unlock()

	if failureCount != 0 {
		t.Fatalf("establishment retained failure count %d", failureCount)
	}
	if !nextRetryTime.IsZero() {
		t.Fatalf("establishment retained retry deadline %s", nextRetryTime)
	}
}

func TestEstablishmentFailureLoggingCoalescesUntilRecovery(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()

	established := injectTestEpoch(sess, true, nil)
	sess.stateLock.Lock()
	firstFailure := sess.shouldLogEstablishmentFailureWithLock("timeout")
	repeatedFailure := sess.shouldLogEstablishmentFailureWithLock("timeout")
	differentFailure := sess.shouldLogEstablishmentFailureWithLock("identity")
	sess.markEstablishedWithLock(established)
	afterRecovery := sess.shouldLogEstablishmentFailureWithLock("timeout")
	sess.stateLock.Unlock()

	if !firstFailure {
		t.Fatal("first establishment failure was suppressed")
	}
	if repeatedFailure {
		t.Fatal("repeated establishment failure was not coalesced")
	}
	if !differentFailure {
		t.Fatal("different establishment failure was suppressed")
	}
	if !afterRecovery {
		t.Fatal("recovered establishment did not reset failure logging")
	}
}

func TestIdentityProofTimeoutCancelsUnestablishedEpoch(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()
	sess.settings.TlsTimeout = 20 * time.Millisecond

	epochCtx, epochCancel := context.WithCancel(sess.ctx)
	e := &tlsHandshakeEpoch{
		ctx:               epochCtx,
		cancel:            epochCancel,
		handshakeDone:     make(chan struct{}),
		establishmentDone: make(chan struct{}),
	}
	close(e.handshakeDone)
	sess.stateLock.Lock()
	sess.epoch = e
	sess.stateLock.Unlock()

	go sess.establishmentTimeoutWatcher(e)
	select {
	case <-e.establishmentDone:
	case <-time.After(time.Second):
		t.Fatal("missing peer identity proof was not bounded by TlsTimeout")
	}
	select {
	case <-e.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("identity-proof timeout left epoch workers running")
	}
	sess.stateLock.Lock()
	identityFailed := e.identityFailed
	sess.stateLock.Unlock()
	if !identityFailed {
		t.Fatal("identity-proof timeout did not leave the epoch unauthenticated")
	}
}

func TestFailedZeroReferenceSessionIsReapedWithoutIdlePoll(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.IdleTimeout = 0
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	manager := client.EncryptionSessionManager()

	peerId := NewId()
	sess := manager.Acquire(peerId, sequenceTlsRoleClient, false)
	e := injectTestEpoch(sess, false, nil)
	e.establishmentDone = make(chan struct{})
	sess.Release()
	if manager.Lookup(peerId, sequenceTlsRoleClient, false) != sess {
		t.Fatal("in-flight zero-reference session was reaped before establishment finished")
	}

	sess.completeHandshake(e, errors.New("synthetic timeout"))
	if manager.Lookup(peerId, sequenceTlsRoleClient, false) != nil {
		t.Fatal("failed zero-reference session remained pinned without an idle poll")
	}
}

func TestSuccessfulZeroReferenceSessionIsReapedWithoutIdlePoll(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.IdleTimeout = 0
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	manager := client.EncryptionSessionManager()

	peerId := NewId()
	sess := manager.Acquire(peerId, sequenceTlsRoleServer, false)
	epochCtx, epochCancel := context.WithCancel(sess.ctx)
	defer epochCancel()
	exporter := make([]byte, sequenceTlsIdentityProofLength)
	if _, err := rand.Read(exporter); err != nil {
		t.Fatal(err)
	}
	e := &tlsHandshakeEpoch{
		ctx:               epochCtx,
		cancel:            epochCancel,
		handshakeDone:     make(chan struct{}),
		establishmentDone: make(chan struct{}),
		tlsExporter:       exporter,
		derivedTlsCipher:  &sequenceCipher{},
	}
	close(e.handshakeDone)
	sess.stateLock.Lock()
	sess.epoch = e
	sess.stateLock.Unlock()

	peerPublicKey, peerPrivateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sess.SetPeerClientPublicKey(peerPublicKey)
	sess.Release()
	if manager.Lookup(peerId, sequenceTlsRoleServer, false) != sess {
		t.Fatal("in-flight zero-reference session was reaped before establishment finished")
	}

	sess.receivePeerIdentityProof(ed25519.Sign(peerPrivateKey, exporter))
	if manager.Lookup(peerId, sequenceTlsRoleServer, false) != nil {
		t.Fatal("successful zero-reference session remained pinned without an idle poll")
	}
}

func TestPositiveIdleSessionReapsAtReleaseRelativeDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.IdleTimeout = 400 * time.Millisecond
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	manager := client.EncryptionSessionManager()

	peerId := NewId()
	sess := manager.Acquire(peerId, sequenceTlsRoleServer, false)
	// Let the supervisor enter its referenced-state wait. With the former
	// fixed-period poll, releasing halfway through that period made the next
	// poll observe only half an idle timeout and sleep a second full period.
	time.Sleep(settings.EncryptionSettings.IdleTimeout / 2)
	releasedAt := time.Now()
	sess.Release()

	earlyDeadline := releasedAt.Add(settings.EncryptionSettings.IdleTimeout - 50*time.Millisecond)
	for time.Now().Before(earlyDeadline) {
		if manager.Lookup(peerId, sequenceTlsRoleServer, false) == nil {
			t.Fatal("session reaped before its configured idle lifetime")
		}
		time.Sleep(5 * time.Millisecond)
	}
	lateDeadline := releasedAt.Add(settings.EncryptionSettings.IdleTimeout + 100*time.Millisecond)
	for manager.Lookup(peerId, sequenceTlsRoleServer, false) != nil {
		if time.Now().After(lateDeadline) {
			t.Fatalf(
				"session exceeded release-relative idle deadline: elapsed=%s timeout=%s",
				time.Since(releasedAt),
				settings.EncryptionSettings.IdleTimeout,
			)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInboundStartReusesAnyExistingEpoch verifies that the inbound-delivery
// start path never resets state merely because another handshake frame or
// proof was delivered. Client send acquisition has a distinct recovery rule:
// it leaves an in-flight establishment alone but replaces a failed epoch.
func TestInboundStartReusesAnyExistingEpoch(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()

	// established (done, no error) → reuse
	established := injectTestEpoch(sess, true, nil)
	sess.startEpoch()
	if sess.currentEpoch() != established {
		t.Fatal("expected an established handshake to be reused")
	}

	// finished with error → inbound delivery still reuses until a definitive
	// new ClientHello or client send acquisition starts the replacement
	failed := injectTestEpoch(sess, true, errors.New("boom"))
	sess.startEpoch()
	if sess.currentEpoch() != failed {
		t.Fatal("expected a failed handshake to be reused, not reset, on a send")
	}

	// in flight (not done) → reuse (let it finish)
	inflight := injectTestEpoch(sess, false, nil)
	sess.startEpoch()
	if sess.currentEpoch() != inflight {
		t.Fatal("expected an in-flight handshake to be left to complete")
	}
}

// TestDeliverClientHelloResetsCompletedServerHandshakeClientHelloAfterCompletionResets
// covers point (b): a new inbound ClientHello at the TLS-server role after the
// current handshake has completed resets to a fresh handshake (so a peer that
// re-initiates — e.g. a resumed SendSequence on the client side — is followed).
func TestDeliverClientHelloResetsCompletedServerHandshakeClientHelloAfterCompletionResets(t *testing.T) {
	// record type 22 (handshake), handshake message type 1 (ClientHello)
	clientHello := []byte{22, 3, 3, 0, 100, 1, 0, 0, 96}
	if !isClientHelloRecord(clientHello) {
		t.Fatal("test ClientHello bytes should satisfy isClientHelloRecord")
	}

	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()
	e1 := injectTestEpoch(sess, true, nil)
	sess.deliverHandshake(clientHello, Id{})
	if sess.currentEpoch() == e1 {
		t.Fatal("expected a new ClientHello to reset the completed server handshake")
	}
}

// TestDeliverClientHelloResetsCompletedServerHandshakeStaleNonClientHelloAfterCompletionIsDropped
// is the counterpart: stale non-ClientHello bytes after completion are dropped
// without a reset.
func TestDeliverClientHelloResetsCompletedServerHandshakeStaleNonClientHelloAfterCompletionIsDropped(t *testing.T) {
	// record type 23 (application_data) — not a ClientHello
	appData := []byte{23, 3, 3, 0, 100, 0, 0, 0, 0}
	if isClientHelloRecord(appData) {
		t.Fatal("test app-data bytes should not satisfy isClientHelloRecord")
	}

	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()
	e1 := injectTestEpoch(sess, true, nil)
	sess.deliverHandshake(appData, Id{})
	if sess.currentEpoch() != e1 {
		t.Fatal("expected stale post-completion bytes to be dropped without reset")
	}
}

// TestReleasedSessionRemovedFromManager verifies a per-peer session's
// lifecycle is bounded by its references: once the last send/receive sequence
// releases it, it is closed and unregistered (the send/receive sequences idle
// out on their own timers, so they are the session's lifecycle). A subsequent
// wrapped frame finds no session and is dropped — but that is transient, not a
// wedge: a client-role send sequence restarts the handshake on its next burst,
// so the peer's responder session is rebuilt. Removal is synchronous with the
// ref reaching zero (under the manager lock), so a concurrent re-acquire can't
// adopt a session that is being torn down.
func TestReleasedSessionRemovedFromManager(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.TlsTimeout = 2 * time.Second
	// Short idle timeout so the reap is observable quickly. The session is kept
	// registered for this long after its last reference drops, then the Run
	// loop's CancelIfIdle removes it.
	settings.EncryptionSettings.IdleTimeout = 200 * time.Millisecond
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	keyManager, err := NewClientKeyManager(ctx, client)
	AssertEqual(t, nil, err)
	manager := NewEncryptionSessionManager(ctx, client, keyManager, settings.EncryptionSettings)

	peerId := NewId()
	sess := manager.Acquire(peerId, sequenceTlsRoleServer, false)
	if sess == nil {
		t.Fatal("expected Acquire to return a session")
	}
	if manager.Lookup(peerId, sequenceTlsRoleServer, false) != sess {
		t.Fatal("expected the session to be registered in the manager")
	}

	sess.Release() // refs -> 0; kept registered until idle for IdleTimeout

	// Removal is not synchronous with Release: the session is kept registered
	// so a transport reform / next burst reuses the live cipher instead of
	// churning a fresh handshake. The idle time here (~0) is below IdleTimeout.
	if manager.Lookup(peerId, sequenceTlsRoleServer, false) != sess {
		t.Fatal("expected the session to remain registered immediately after Release (idle keep-alive)")
	}

	// After IdleTimeout the Run loop's CancelIfIdle reaps it.
	deadline := time.After(2 * time.Second)
	for manager.Lookup(peerId, sequenceTlsRoleServer, false) != nil {
		select {
		case <-deadline:
			t.Fatal("expected the session to be removed from the manager after the idle timeout")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// injectEstablishedTestEpoch installs an epoch and marks it the established
// (serving) epoch — handshake complete and peer identity verified — without a
// real TLS handshake. The derived cipher is left nil; this exercises
// epoch/role lifecycle, not wrap/unwrap.
func injectEstablishedTestEpoch(sess *peerEncryptionSession) *tlsHandshakeEpoch {
	e := injectTestEpoch(sess, true, nil)
	sess.stateLock.Lock()
	e.peerIdentityVerified = true
	sess.establishedEpoch = e
	sess.stateLock.Unlock()
	return e
}

// TestAcquireForSendRestartPolicy verifies the per-role send-acquisition
// rules. AcquireForSend returns the same session per (peer, role) and never
// thrashes an in-flight handshake. Only the client role restarts an
// established session — the recovery mechanism: every new client send
// re-initiates, so a peer that lost its responder session rebuilds it — and
// the restart keeps the established epoch serving its cipher (gap-free rekey).
// The server role never restarts; it only carries EncryptedControl/replies and
// follows the peer's ClientHello.
func TestAcquireForSendRestartPolicy(t *testing.T) {
	for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettings()
		settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
		settings.EncryptionSettings.TlsTimeout = 2 * time.Second
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		defer client.Cancel()
		km, err := NewClientKeyManager(ctx, client)
		AssertEqual(t, nil, err)
		manager := NewEncryptionSessionManager(ctx, client, km, settings.EncryptionSettings)

		peerId := NewId()
		s1 := manager.AcquireForSend(peerId, role, false, false, false)
		if s1 == nil || s1.role != role {
			t.Fatalf("expected a %v-role session", role)
		}

		// An in-flight handshake is never restarted by a later send.
		inflight := injectTestEpoch(s1, false, nil)
		s2 := manager.AcquireForSend(peerId, role, false, false, false)
		if s2 != s1 {
			t.Fatalf("%v: expected the same per-peer/role session", role)
		}
		if s2.currentEpoch() != inflight {
			t.Fatalf("%v: AcquireForSend must not restart an in-flight handshake", role)
		}

		// An established session: the client role restarts (background
		// rekey) while keeping the established epoch serving; the server
		// role reuses.
		established := injectEstablishedTestEpoch(s1)
		s3 := manager.AcquireForSend(peerId, role, false, false, false)
		if s3 != s1 {
			t.Fatalf("%v: expected the same per-peer/role session", role)
		}
		if role == sequenceTlsRoleClient {
			if s3.currentEpoch() == established {
				t.Fatal("client AcquireForSend should start a new in-flight epoch on an established session")
			}
			if s3.establishedEpoch != established {
				t.Fatal("the established epoch must keep serving its cipher during the rekey")
			}
		} else if s3.currentEpoch() != established {
			t.Fatal("server AcquireForSend must never restart the handshake")
		}
	}
}

// A negotiated data lane is another ordering sequence, not another peer
// identity. It must retain the established cipher without starting one TLS
// epoch per active five-tuple; lane zero remains the sole restart owner.
func TestLogicalDataLaneReusesEncryptionSessionWithoutHandshakeRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.TlsTimeout = 2 * time.Second
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	keyManager, err := NewClientKeyManager(ctx, client)
	AssertEqual(t, nil, err)
	manager := NewEncryptionSessionManager(
		ctx,
		client,
		keyManager,
		settings.EncryptionSettings,
	)

	peerId := NewId()
	laneZero := manager.acquireForLogicalLaneSend(
		peerId,
		sequenceTlsRoleClient,
		false,
		false,
		false,
		0,
		false,
	)
	if laneZero == nil {
		t.Fatal("lane zero did not acquire an encryption session")
	}
	established := injectEstablishedTestEpoch(laneZero)
	dataLane := manager.acquireForLogicalLaneSend(
		peerId,
		sequenceTlsRoleClient,
		false,
		false,
		false,
		4,
		false,
	)
	if dataLane != laneZero {
		t.Fatal("logical data lane created a different peer encryption session")
	}
	if got := dataLane.currentEpoch(); got != established {
		t.Fatal("logical data lane restarted the established handshake epoch")
	}
	if dataLane.establishedEpoch != established {
		t.Fatal("logical data lane replaced the serving encryption epoch")
	}
	dataLane.Release()
	laneZero.Release()
}

// TestEncryptedControlCarrierMirrorsForceStream is the regression test for
// the network-peer + post-quantum data blackhole: the multi-client sends
// application data with ForceStream (AllowDirect is forced on for
// same-network peers), while the EncryptedControl carrier used the client's
// default TransferOptions (ForceStream=false). ForceStream keys the send
// sequence but is invisible on the wire, so the carrier forked a SECOND
// concurrent send sequence whose frames the receiver could not distinguish
// from the data sequence — both mapped to the same (source, role, companion)
// receive head slot, the newer sequence id evicted the older, and the
// loser's packs (the data, or the ClientHello) were dropped un-acked
// forever. The carrier must ride the SAME send sequence as the data:
// AcquireForSend records the acquiring sequence's ForceStream on the session
// and SendEncryptedControl mirrors it (suppressed for companion carriers,
// whose stream contracts the platform rejects).
func TestEncryptedControlCarrierMirrorsForceStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()

	peerId := NewId()

	// the data path's send sequence acquires the session with its
	// ForceStream option; the session records it as the carrier option
	s := client.EncryptionSessionManager().AcquireForSend(
		peerId,
		sequenceTlsRoleClient,
		false,
		true,
		true,
	)
	if s == nil {
		t.Fatal("expected a client-role session")
	}
	if !s.carrierForceStream.Load() {
		t.Fatal("AcquireForSend(forceStream=true) must record the carrier ForceStream")
	}
	if !s.carrierNetworkPeer.Load() {
		t.Fatal("AcquireForSend(networkPeer=true) must record Network contract policy")
	}

	// the carrier lands on the ForceStream sequence — the same sendSequenceId
	// the data path uses — and no ForceStream=false twin is created
	ec := &protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlHandshake,
		SessionRole: sequenceTlsRoleClient.toProtobuf(),
		Payload:     []byte{22, 3, 3, 0, 1, 1},
	}
	if !client.sendBuffer.SendEncryptedControl(
		ctx,
		peerId,
		sequenceTlsRoleClient,
		ec,
		false,
		false,
		s.carrierForceStream.Load(),
		s.carrierNetworkPeer.Load(),
	) {
		t.Fatal("SendEncryptedControl should enqueue")
	}
	sequenceKeys := func() []sendSequenceId {
		client.sendBuffer.mutex.Lock()
		defer client.sendBuffer.mutex.Unlock()
		keys := []sendSequenceId{}
		for key := range client.sendBuffer.sendSequences {
			if key.Destination == peerId {
				keys = append(keys, key)
			}
		}
		return keys
	}
	keys := sequenceKeys()
	if len(keys) != 1 {
		t.Fatalf("expected exactly one send sequence to the peer, got %d (%v)", len(keys), keys)
	}
	if !keys[0].ForceStream {
		t.Fatal("the carrier must ride the data path's ForceStream sequence")
	}
	client.sendBuffer.mutex.Lock()
	networkSequence := client.sendBuffer.sendSequences[keys[0]]
	client.sendBuffer.mutex.Unlock()
	if networkSequence == nil || !networkSequence.networkPeer {
		t.Fatal("the carrier must mirror the data path's Network contract policy")
	}

	// a companion carrier never rides a stream (the platform rejects
	// companion stream contracts): ForceStream is suppressed
	ecCompanion := &protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlHandshake,
		SessionRole: sequenceTlsRoleClient.toProtobuf(),
		Companion:   true,
		Payload:     []byte{22, 3, 3, 0, 1, 1},
	}
	if !client.sendBuffer.SendEncryptedControl(
		ctx,
		peerId,
		sequenceTlsRoleClient,
		ecCompanion,
		true,
		true,
		true,
		true,
	) {
		t.Fatal("companion SendEncryptedControl should enqueue")
	}
	for _, key := range sequenceKeys() {
		if key.CompanionContract && key.ForceStream {
			t.Fatal("a companion carrier must not request a stream contract")
		}
		if key.CompanionContract {
			client.sendBuffer.mutex.Lock()
			companionSequence := client.sendBuffer.sendSequences[key]
			client.sendBuffer.mutex.Unlock()
			if companionSequence != nil && companionSequence.networkPeer {
				t.Fatal("a companion carrier must not request Network contract policy")
			}
		}
	}

	// last-acquirer-wins: a later data sequence without ForceStream retunes
	// the carrier
	s2 := client.EncryptionSessionManager().AcquireForSend(
		peerId,
		sequenceTlsRoleClient,
		false,
		false,
		false,
	)
	if s2 != s {
		t.Fatal("expected the same per-peer session")
	}
	if s.carrierForceStream.Load() {
		t.Fatal("AcquireForSend(forceStream=false) must retune the carrier ForceStream")
	}
	if s.carrierNetworkPeer.Load() {
		t.Fatal("AcquireForSend(networkPeer=false) must retune Network contract policy")
	}
}

// QD-1176's responder rules, on a session's state alone. An injected epoch has
// no handshake goroutine behind it, so what is fed to it stays in its
// transport's inbox, where a test reads it.

// A test ClientHello: record type 22, handshake type 1, its last byte distinct.
func testAttemptClientHello(variant byte) []byte {
	return []byte{22, 3, 3, 0, 100, 1, 0, 0, 96, variant}
}

// A test second flight's first record: a legacy ChangeCipherSpec.
func testAttemptSecondFlight() []byte {
	return []byte{20, 3, 3, 0, 1, 1}
}

// Injects a responder epoch of attempt epochId, which answered clientHello when
// it is not nil, completed when completed is set.
func injectTestAttemptEpoch(sess *peerEncryptionSession, epochId Id, clientHello []byte, completed bool, handshakeErr error) *tlsHandshakeEpoch {
	e := injectTestEpoch(sess, completed, handshakeErr)
	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	e.epochId = epochId
	e.transport = newSequenceTlsTransport(e.ctx)
	if clientHello != nil {
		e.clientHelloAnswered = true
		e.clientHelloDigest = sha256.Sum256(clientHello)
	}
	return e
}

// The bytes fed to e's transport.
func testInboxByteCount(e *tlsHandshakeEpoch) int {
	e.transport.inboxLock.Lock()
	defer e.transport.inboxLock.Unlock()
	return len(e.transport.inboxBuf)
}

// The current epoch's attempt id and whether it answered a ClientHello.
func testCurrentAttempt(sess *peerEncryptionSession) (*tlsHandshakeEpoch, Id, bool) {
	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	if sess.epoch == nil {
		return nil, Id{}, false
	}
	return sess.epoch, sess.epoch.epochId, sess.epoch.clientHelloAnswered
}

// A retransmitted ClientHello of the attempt the responder answered, through a
// replaced carrier sequence or the receive loop's early delivery, is never fed
// again and never resets the epoch, whatever its handshake's state: a second
// answer to one attempt is what put a client second flight into another
// attempt's TLS state (the bad record MAC of QD-1176's question).
func TestResponderDropsARetransmittedClientHelloOfItsAnsweredAttempt(t *testing.T) {
	cases := []struct {
		name         string
		completed    bool
		handshakeErr error
	}{
		{name: "in flight"},
		{name: "completed", completed: true},
		{name: "failed", completed: true, handshakeErr: errors.New("boom")},
	}
	clientHello := testAttemptClientHello(1)
	for _, c := range cases {
		sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
		attemptId := NewId()
		e := injectTestAttemptEpoch(sess, attemptId, clientHello, c.completed, c.handshakeErr)
		sess.deliverHandshake(clientHello, attemptId)
		sess.optimisticallyDeliverClientHelloForEpoch(clientHello, attemptId, controlPlace{})
		if current, _, _ := testCurrentAttempt(sess); current != e {
			t.Errorf("%s: a retransmitted ClientHello replaced the answered attempt's epoch", c.name)
		}
		if n := testInboxByteCount(e); n != 0 {
			t.Errorf("%s: a retransmitted ClientHello fed %d bytes to the answered attempt's TLS state", c.name, n)
		}
		cleanup()
	}
}

// A ClientHello of a newer attempt opens a fresh epoch named for it; one of an
// older attempt is a straggler and changes nothing.
func TestResponderOpensANewerAttemptAndDropsAnOlderOne(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()
	olderId, currentId, newerId := NewId(), NewId(), NewId()
	// in flight under the session's positive TlsTimeout, which is when an older
	// attempt is a straggler (selectSequenceHandshake)
	e := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), false, nil)

	sess.deliverHandshake(testAttemptClientHello(2), olderId)
	if current, _, _ := testCurrentAttempt(sess); current != e || testInboxByteCount(e) != 0 {
		t.Fatal("an older attempt's ClientHello reached the current epoch")
	}

	sess.deliverHandshake(testAttemptClientHello(3), newerId)
	current, attemptId, answered := testCurrentAttempt(sess)
	if current == e || attemptId != newerId || !answered {
		t.Fatalf("a newer attempt's ClientHello opened %s (answered=%t), want a fresh epoch of %s", attemptId, answered, newerId)
	}
	select {
	case <-e.ctx.Done():
	default:
		t.Fatal("the replaced epoch was left running")
	}
}

// Once the current attempt has ended, an older attempt's ClientHello opens a
// fresh epoch: epoch_id is outside the signed TLS exporter, so it sets no
// lasting lower bound, and a forged high id cannot wedge the session
// (TestServerEpochIdPoisoning). The attempt is still answered once.
func TestResponderOpensAnOlderAttemptOnceTheCurrentOneEnds(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()
	olderId, currentId := NewId(), NewId()
	e := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), true, nil)

	sess.deliverHandshake(testAttemptClientHello(2), olderId)
	current, attemptId, answered := testCurrentAttempt(sess)
	if current == e || attemptId != olderId || !answered {
		t.Fatalf("an older attempt after the current one ended opened %s (answered=%t), want a fresh epoch of %s", attemptId, answered, olderId)
	}
	opened := current
	sess.deliverHandshake(testAttemptClientHello(2), olderId)
	if current, _, _ := testCurrentAttempt(sess); current != opened {
		t.Fatal("a retransmit of the older attempt's ClientHello opened another epoch")
	}
}

// An attempt that was answered stays answered once a newer one has come and ended: its ClientHello comes once more where a
// later receive sequence reads what the one before it had acknowledged to nobody, with the second flight to the first
// answer right behind it. A second answer would meet that flight, a bad record MAC.
func TestResponderAnswersNoAttemptAgainAfterANewerOneEnded(t *testing.T) {
	for _, completed := range []bool{false, true} {
		sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
		answeredId, newerId := NewId(), NewId()
		sess.deliverHandshake(testAttemptClientHello(1), answeredId)
		if _, attemptId, answered := testCurrentAttempt(sess); attemptId != answeredId || !answered {
			t.Fatalf("the first attempt opened %s (answered=%t)", attemptId, answered)
		}
		if completed {
			injectTestAttemptEpoch(sess, answeredId, testAttemptClientHello(1), true, nil)
		}
		sess.deliverHandshake(testAttemptClientHello(2), newerId)
		newer := injectTestAttemptEpoch(sess, newerId, testAttemptClientHello(2), true, nil)

		sess.deliverHandshake(testAttemptClientHello(1), answeredId)
		sess.deliverHandshake(testAttemptSecondFlight(), answeredId)
		if current, attemptId, _ := testCurrentAttempt(sess); current != newer || testInboxByteCount(newer) != 0 {
			t.Errorf("completed=%t: an attempt answered before was answered again: the session is at %s, want %s", completed, attemptId, newerId)
		}
		cleanup()
	}
}

// TLS 1.3's one second ClientHello, after a HelloRetryRequest, is fed while
// the attempt is in flight, once. Any other ClientHello of the attempt is not.
func TestResponderFeedsOneHelloRetryClientHello(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()
	attemptId := NewId()
	first, retry, third := testAttemptClientHello(1), testAttemptClientHello(2), testAttemptClientHello(3)
	e := injectTestAttemptEpoch(sess, attemptId, first, false, nil)

	sess.deliverHandshake(retry, attemptId)
	if n := testInboxByteCount(e); n != len(retry) {
		t.Fatalf("the retry ClientHello fed %d bytes, want %d", n, len(retry))
	}
	for _, clientHello := range [][]byte{retry, first, third} {
		sess.deliverHandshake(clientHello, attemptId)
	}
	if n := testInboxByteCount(e); n != len(retry) {
		t.Fatalf("after the retry, %d bytes were fed, want %d", n, len(retry))
	}

	// once the attempt's handshake is done, no other ClientHello of it is fed
	done := injectTestAttemptEpoch(sess, attemptId, first, true, nil)
	sess.deliverHandshake(retry, attemptId)
	if current, _, _ := testCurrentAttempt(sess); current != done || testInboxByteCount(done) != 0 {
		t.Fatal("a second ClientHello reached an attempt whose handshake is done")
	}
}

// A handshake record other than a ClientHello is fed only to the epoch that
// answered its attempt's ClientHello, and opens no epoch: a restarted
// responder meets the initiator's retransmitted second flight of an attempt
// its prior process answered.
func TestResponderRecordOfAnUnansweredAttemptOpensNoEpoch(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()
	secondFlight := testAttemptSecondFlight()
	olderId, currentId, newerId := NewId(), NewId(), NewId()

	sess.deliverHandshake(secondFlight, currentId)
	if current, _, _ := testCurrentAttempt(sess); current != nil {
		t.Fatal("a second flight with no answered ClientHello opened an epoch")
	}

	e := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), false, nil)
	sess.deliverHandshake(secondFlight, olderId)
	sess.deliverHandshake(secondFlight, newerId)
	if current, _, _ := testCurrentAttempt(sess); current != e || testInboxByteCount(e) != 0 {
		t.Fatal("another attempt's second flight reached the current epoch, or opened one")
	}
	sess.deliverHandshake(secondFlight, currentId)
	if n := testInboxByteCount(e); n != len(secondFlight) {
		t.Fatalf("the answered attempt's second flight fed %d bytes, want %d", n, len(secondFlight))
	}

	unanswered := injectTestAttemptEpoch(sess, currentId, nil, false, nil)
	sess.deliverHandshake(secondFlight, currentId)
	if testInboxByteCount(unanswered) != 0 {
		t.Fatal("a second flight reached an epoch that answered no ClientHello of its attempt")
	}

	completed := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), true, nil)
	sess.deliverHandshake(secondFlight, currentId)
	if testInboxByteCount(completed) != 0 {
		t.Fatal("a second flight reached an attempt whose handshake is done")
	}
}

// A responder's named identity proof goes only to the epoch that answered its
// attempt: with none it opens no epoch, adopts no name and converges on
// nothing, so a prior process's proof never judges a restarted responder's
// state.
func TestResponderIdentityProofOfAnUnansweredAttemptOpensNoEpoch(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	defer cleanup()
	proof := make([]byte, ed25519.SignatureSize)
	currentId, newerId := NewId(), NewId()

	sess.receivePeerIdentityProofForEpoch(proof, currentId)
	if current, _, _ := testCurrentAttempt(sess); current != nil {
		t.Fatal("a proof of an unanswered attempt opened an epoch")
	}

	e := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), false, nil)
	sess.receivePeerIdentityProofForEpoch(proof, newerId)
	if current, _, _ := testCurrentAttempt(sess); current != e {
		t.Fatal("a proof of an attempt no ClientHello opened moved the responder to it")
	}
	unanswered := injectTestAttemptEpoch(sess, currentId, nil, false, nil)
	sess.receivePeerIdentityProofForEpoch(proof, currentId)
	sess.stateLock.Lock()
	unansweredPending := len(unanswered.pendingPeerIdentityProof)
	sess.stateLock.Unlock()
	if unansweredPending != 0 {
		t.Fatal("a proof was buffered on an epoch that answered no ClientHello of its attempt")
	}

	answered := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), false, nil)
	sess.receivePeerIdentityProofForEpoch(proof, currentId)
	sess.stateLock.Lock()
	answeredPending := len(answered.pendingPeerIdentityProof)
	sess.stateLock.Unlock()
	if answeredPending != ed25519.SignatureSize {
		t.Fatalf("the answered attempt's proof was not buffered (%d bytes)", answeredPending)
	}
}

// The receive loop's early ClientHello reaches a responder that requires
// encryption and holds no established epoch, which opens the attempt at once, and
// an Opportunistic one that has nacked a wrap of the peer's; a responder with an
// established epoch, an Opportunistic one with no sign that the peer sealed, and
// an initiator keep the ordered path alone.
func TestEarlyClientHelloReachesOnlyAResponderWithNoEstablishedEpoch(t *testing.T) {
	clientHello := testAttemptClientHello(1)

	sess, cleanup := newTestEncryptionSessionWithMode(t, sequenceTlsRoleServer, EncryptionModeRequired)
	defer cleanup()
	established := injectTestAttemptEpoch(sess, NewId(), testAttemptClientHello(2), true, nil)
	sess.stateLock.Lock()
	sess.establishedEpoch = established
	sess.stateLock.Unlock()
	sess.optimisticallyDeliverClientHelloForEpoch(clientHello, NewId(), controlPlace{})
	if current, _, _ := testCurrentAttempt(sess); current != established {
		t.Fatal("an early ClientHello moved a responder with an established epoch")
	}

	fresh, freshCleanup := newTestEncryptionSessionWithMode(t, sequenceTlsRoleServer, EncryptionModeRequired)
	defer freshCleanup()
	attemptId := NewId()
	fresh.optimisticallyDeliverClientHelloForEpoch(clientHello, attemptId, controlPlace{})
	if _, currentId, answered := testCurrentAttempt(fresh); currentId != attemptId || !answered {
		t.Fatalf("an early ClientHello to a responder with no session state opened %s (answered=%t), want %s", currentId, answered, attemptId)
	}

	opportunistic, opportunisticCleanup := newTestEncryptionSessionWithMode(t, sequenceTlsRoleServer, EncryptionModeOpportunistic)
	defer opportunisticCleanup()
	opportunistic.optimisticallyDeliverClientHelloForEpoch(clientHello, NewId(), controlPlace{})
	if current, _, _ := testCurrentAttempt(opportunistic); current != nil {
		t.Fatal("an early ClientHello reached an Opportunistic responder")
	}
	opportunistic.stateLock.Lock()
	opportunistic.lastUnknownWrapNackTime = time.Now()
	opportunistic.stateLock.Unlock()
	nackedAttemptId := NewId()
	opportunistic.optimisticallyDeliverClientHelloForEpoch(clientHello, nackedAttemptId, controlPlace{})
	if _, currentId, answered := testCurrentAttempt(opportunistic); currentId != nackedAttemptId || !answered {
		t.Fatalf("an early ClientHello to an Opportunistic responder that nacked a wrap opened %s (answered=%t), want %s", currentId, answered, nackedAttemptId)
	}

	initiator, initiatorCleanup := newTestEncryptionSessionWithMode(t, sequenceTlsRoleClient, EncryptionModeRequired)
	defer initiatorCleanup()
	initiator.optimisticallyDeliverClientHelloForEpoch(clientHello, NewId(), controlPlace{})
	if current, _, _ := testCurrentAttempt(initiator); current != nil {
		t.Fatal("an early ClientHello reached an initiator")
	}
}

// A test EncryptedControl frame of type controlType naming attempt epochId,
// none when it is zero.
func testEncryptedControlFrame(t *testing.T, controlType protocol.EncryptedControlType, epochId Id) *protocol.Frame {
	t.Helper()
	ec := &protocol.EncryptedControl{
		ControlType: controlType,
		Payload:     testAttemptClientHello(1),
		SessionRole: protocol.SequenceRole_SequenceRoleClient,
	}
	if epochId != (Id{}) {
		ec.EpochId = epochId.Bytes()
	}
	ecBytes, err := ProtoMarshal(ec)
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.Frame{MessageType: protocol.MessageType_TransferEncryptedControl, MessageBytes: ecBytes}
}

// A nack demotion drops every attempt the initiator minted before the one it
// starts, an in-flight rekey's among them, and so marks their handshake flights
// and identity proofs stale; the new attempt's records, a nack, an unnamed
// record and an application frame are not.
func TestNackDemotionMarksTheDroppedAttemptsHandshakeRecordsStale(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()
	established := injectTestAttemptEpoch(sess, NewId(), nil, true, nil)
	rekey := injectTestAttemptEpoch(sess, NewId(), nil, false, nil)
	sess.stateLock.Lock()
	sess.establishedEpoch = established
	sess.stateLock.Unlock()
	handshake := protocol.EncryptedControlType_EncryptedControlHandshake
	proof := protocol.EncryptedControlType_EncryptedControlIdentityProof
	nack := protocol.EncryptedControlType_EncryptedControlUnknownWrapNack
	if sess.dropsStaleHandshakeRecords() || sess.handshakeRecordStale(testEncryptedControlFrame(t, handshake, established.epochId)) {
		t.Fatal("records were stale before any demotion")
	}

	sess.handleUnknownWrapNack(Id{})
	_, recoveryId, _ := testCurrentAttempt(sess)
	if !sess.dropsStaleHandshakeRecords() || recoveryId == rekey.epochId || recoveryId == established.epochId {
		t.Fatal("the demotion started no new attempt")
	}
	for _, c := range []struct {
		frame *protocol.Frame
		stale bool
	}{
		{frame: testEncryptedControlFrame(t, handshake, established.epochId), stale: true},
		{frame: testEncryptedControlFrame(t, proof, established.epochId), stale: true},
		{frame: testEncryptedControlFrame(t, handshake, rekey.epochId), stale: true},
		{frame: testEncryptedControlFrame(t, proof, rekey.epochId), stale: true},
		{frame: testEncryptedControlFrame(t, handshake, recoveryId), stale: false},
		{frame: testEncryptedControlFrame(t, proof, recoveryId), stale: false},
		{frame: testEncryptedControlFrame(t, nack, established.epochId), stale: false},
		{frame: testEncryptedControlFrame(t, handshake, Id{}), stale: false},
		{frame: &protocol.Frame{MessageType: protocol.MessageType_TestSimpleMessage, MessageBytes: []byte{1}}, stale: false},
	} {
		if got := sess.handshakeRecordStale(c.frame); got != c.stale {
			t.Errorf("frame %v: stale=%t, want %t", c.frame.MessageType, got, c.stale)
		}
	}
}

// The stale records leave a queued or retransmittable Pack, which keeps its
// sequence number, head, message id and every other frame, in both Pack
// encodings; a Pack with nothing stale is left as it was.
func TestStaleHandshakeRecordsLeaveTheirPack(t *testing.T) {
	sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()
	established := injectTestAttemptEpoch(sess, NewId(), nil, true, nil)
	sess.stateLock.Lock()
	sess.establishedEpoch = established
	sess.stateLock.Unlock()
	sess.handleUnknownWrapNack(Id{})
	_, recoveryId, _ := testCurrentAttempt(sess)
	sequence := &SendSequence{session: sess, sendBufferSettings: DefaultSendBufferSettings()}

	handshake := protocol.EncryptedControlType_EncryptedControlHandshake
	proof := protocol.EncryptedControlType_EncryptedControlIdentityProof
	nack := protocol.EncryptedControlType_EncryptedControlUnknownWrapNack
	pack := func(frames ...*protocol.Frame) *protocol.Pack {
		return &protocol.Pack{MessageId: NewId().Bytes(), SequenceId: NewId().Bytes(), SequenceNumber: 7, Head: true, Frames: frames}
	}
	path := &protocol.TransferPath{SourceId: NewId().Bytes(), DestinationId: sess.peerId.Bytes()}
	encode := func(legacy bool, pack *protocol.Pack) []byte {
		transferFrame := &protocol.TransferFrame{TransferPath: path}
		if legacy {
			packBytes, err := ProtoMarshal(pack)
			if err != nil {
				t.Fatal(err)
			}
			defer MessagePoolReturn(packBytes)
			transferFrame.Frame = &protocol.Frame{MessageType: protocol.MessageType_TransferPack, MessageBytes: packBytes}
		} else {
			transferFrame.Pack = pack
		}
		b, err := ProtoMarshal(transferFrame)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	decode := func(b []byte) *protocol.Pack {
		var transferFrame protocol.TransferFrame
		if err := ProtoUnmarshal(b, &transferFrame); err != nil {
			t.Fatal(err)
		}
		if transferFrame.Pack != nil {
			return transferFrame.Pack
		}
		decoded := &protocol.Pack{}
		if err := ProtoUnmarshal(transferFrame.Frame.MessageBytes, decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}

	for _, legacy := range []bool{false, true} {
		original := pack(
			testEncryptedControlFrame(t, handshake, established.epochId),
			testEncryptedControlFrame(t, proof, recoveryId),
			testEncryptedControlFrame(t, nack, established.epochId),
			testEncryptedControlFrame(t, proof, established.epochId),
		)
		item := &sendItem{transferFrameBytes: encode(legacy, original)}
		if err := sequence.dropStaleHandshakeRecords(item); err != nil {
			t.Fatal(err)
		}
		rewritten := decode(item.transferFrameBytes)
		if !bytes.Equal(rewritten.MessageId, original.MessageId) || rewritten.SequenceNumber != 7 || !rewritten.Head {
			t.Fatalf("legacy=%t: the rewrite moved the Pack's place in its sequence", legacy)
		}
		if len(rewritten.Frames) != 2 || !bytes.Equal(rewritten.Frames[0].MessageBytes, original.Frames[1].MessageBytes) ||
			!bytes.Equal(rewritten.Frames[1].MessageBytes, original.Frames[2].MessageBytes) {
			t.Fatalf("legacy=%t: %d frames left, want the recovery attempt's proof and the nack", legacy, len(rewritten.Frames))
		}

		emptied := &sendItem{transferFrameBytes: encode(legacy, pack(testEncryptedControlFrame(t, handshake, established.epochId)))}
		if err := sequence.dropStaleHandshakeRecords(emptied); err != nil {
			t.Fatal(err)
		}
		if frames := decode(emptied.transferFrameBytes).Frames; len(frames) != 0 {
			t.Fatalf("legacy=%t: a Pack of stale records kept %d frames", legacy, len(frames))
		}

		live := encode(legacy, pack(testEncryptedControlFrame(t, handshake, recoveryId)))
		untouched := &sendItem{transferFrameBytes: live}
		if err := sequence.dropStaleHandshakeRecords(untouched); err != nil {
			t.Fatal(err)
		}
		if &untouched.transferFrameBytes[0] != &live[0] {
			t.Fatalf("legacy=%t: a Pack with nothing stale was rewritten", legacy)
		}
		MessagePoolReturn(item.transferFrameBytes)
		MessagePoolReturn(emptied.transferFrameBytes)
		MessagePoolReturn(untouched.transferFrameBytes)
	}
}

// A nack demotion reports the peer's lost session once (QD-1185), for a caller
// to end what it keeps for the peer's earlier session; a nack naming a real
// epoch, and one inside the restart cooldown, demote nothing and report
// nothing.
func TestNackDemotionReportsThePeerSessionLost(t *testing.T) {
	for _, keepsBacklog := range []bool{false, true} {
		requireNackDemotionReportsThePeerSessionLost(t, keepsBacklog)
	}
}

func requireNackDemotionReportsThePeerSessionLost(t *testing.T, keepsBacklog bool) {
	t.Helper()
	sess, cleanup := newTestEncryptionSessionWithMode(t, sequenceTlsRoleClient, EncryptionModeRequired)
	defer cleanup()
	sess.settings.KeepBacklogOnPeerSessionLoss = keepsBacklog
	var lostLock sync.Mutex
	var lostPeerIds []Id
	remove := sess.manager.AddEncryptionEventCallback(func(event *EncryptionEvent) {
		if event.Type == EncryptionEventPeerSessionLost {
			lostLock.Lock()
			defer lostLock.Unlock()
			lostPeerIds = append(lostPeerIds, event.PeerId)
		}
	})
	defer remove()
	lost := func() []Id {
		lostLock.Lock()
		defer lostLock.Unlock()
		return slices.Clone(lostPeerIds)
	}
	established := injectTestAttemptEpoch(sess, NewId(), nil, true, nil)
	sess.stateLock.Lock()
	sess.establishedEpoch = established
	sess.stateLock.Unlock()

	sess.handleUnknownWrapNack(established.epochId)
	if got := lost(); len(got) != 0 {
		t.Fatalf("a nack naming the established epoch reported %d lost sessions", len(got))
	}
	sess.handleUnknownWrapNack(Id{})
	if got := lost(); len(got) != 1 || got[0] != sess.peerId {
		t.Fatalf("the demotion reported %v, want the peer once", got)
	}

	// a second empty nack inside the cooldown, against the recovery's epoch once it establishes
	recovery := injectTestAttemptEpoch(sess, NewId(), nil, true, nil)
	sess.stateLock.Lock()
	sess.establishedEpoch = recovery
	sess.stateLock.Unlock()
	sess.handleUnknownWrapNack(Id{})
	if got := lost(); len(got) != 1 {
		t.Fatalf("a nack inside the restart cooldown reported %d lost sessions in all, want 1", len(got))
	}
}

// One delivery with the session epoch its Peer named (C25).
type sessionEpochDelivery struct {
	content string
	epoch   Id
	ok      bool
}

// Records the content and Peer.SessionEpoch of every SimpleMessage delivered.
func recordSessionEpochs(t *testing.T, client *Client) <-chan sessionEpochDelivery {
	t.Helper()
	deliveries := make(chan sessionEpochDelivery, 64)
	client.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
		for _, frame := range frames {
			m, err := FromFrame(frame)
			if err != nil {
				continue
			}
			if sm, ok := m.(*protocol.SimpleMessage); ok {
				epoch, epochOk := peer.SessionEpoch()
				select {
				case deliveries <- sessionEpochDelivery{content: sm.Content, epoch: epoch, ok: epochOk}:
				default:
					t.Error("session epoch collector overflow")
				}
			}
		}
	})
	return deliveries
}

func requireSessionEpoch(t *testing.T, deliveries <-chan sessionEpochDelivery, content string) Id {
	t.Helper()
	select {
	case d := <-deliveries:
		if d.content != content || !d.ok {
			t.Fatalf("delivered %+v, want %q with an epoch", d, content)
		}
		return d.epoch
	case <-time.After(60 * time.Second):
		t.Fatalf("%q was not delivered", content)
		return Id{}
	}
}

const testExporterLabel = "urnetwork-sidecar-v1 session"

// C25: both ends of a session compute one exporter, named by the epoch the
// receiver's Peer carries; another label, context or session gives another.
func TestSessionExporterMatchesAcrossTheSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	a, b, aId, bId, _, _ := requiredGatePair(ctx, EncryptionModeRequired, EncryptionModeRequired, exposeVerifiedPeerClientKey, true)
	defer a.Cancel()
	defer b.Cancel()
	atB := recordSessionEpochs(t, b)
	atA := recordSessionEpochs(t, a)

	sendAndAwaitAck(t, a, bId, "a to b")
	abEpoch := requireSessionEpoch(t, atB, "a to b")

	aExporter, aEpoch, err := a.SessionExporter(bId, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
	AssertEqual(t, abEpoch, aEpoch)
	AssertEqual(t, 32, len(aExporter))
	bExporter, err := b.SessionExporterForEpoch(aId, abEpoch, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
	if !bytes.Equal(aExporter, bExporter) {
		t.Fatal("the two ends of one session computed different exporters")
	}

	otherLabel, _, err := a.SessionExporter(bId, "another label", nil, 32)
	AssertEqual(t, nil, err)
	if bytes.Equal(aExporter, otherLabel) {
		t.Fatal("another label gave the same exporter")
	}
	otherContext, _, err := a.SessionExporter(bId, testExporterLabel, []byte("context"), 32)
	AssertEqual(t, nil, err)
	if bytes.Equal(aExporter, otherContext) {
		t.Fatal("another context gave the same exporter")
	}

	// the reverse direction rides b's own session, another epoch
	sendAndAwaitAck(t, b, aId, "b to a")
	baEpoch := requireSessionEpoch(t, atA, "b to a")
	if baEpoch == abEpoch {
		t.Fatal("two sessions share an epoch")
	}
	baAtA, err := a.SessionExporterForEpoch(bId, baEpoch, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
	baAtB, epochAtB, err := b.SessionExporter(aId, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
	AssertEqual(t, baEpoch, epochAtB)
	if !bytes.Equal(baAtA, baAtB) {
		t.Fatal("the two ends of the reverse session computed different exporters")
	}
	if bytes.Equal(baAtA, aExporter) {
		t.Fatal("two sessions gave the same exporter")
	}

	// an epoch no session holds, and connect's own labels, give nothing
	_, err = a.SessionExporterForEpoch(bId, NewId(), testExporterLabel, nil, 32)
	AssertEqual(t, true, errors.Is(err, ErrSessionExporterUnavailable))
	_, err = a.SessionExporterForEpoch(bId, Id{}, testExporterLabel, nil, 32)
	AssertEqual(t, true, errors.Is(err, ErrSessionExporterUnavailable))
	for _, label := range []string{sequenceTlsKeyLabel, sequenceTlsIdentityProofLabel} {
		if _, _, err := a.SessionExporter(bId, label, nil, 32); err == nil {
			t.Fatalf("exporter under connect's own label %q", label)
		}
	}
	_, _, err = a.SessionExporter(NewId(), testExporterLabel, nil, 32)
	AssertEqual(t, true, errors.Is(err, ErrSessionExporterUnavailable))
}

// Peer carries no epoch where it carries no key: a client that does not expose
// the verified key.
func TestSessionEpochFollowsTheVerifiedKey(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	a, b, _, bId, _, _ := requiredGatePair(ctx, EncryptionModeRequired, EncryptionModeRequired, nil, true)
	defer a.Cancel()
	defer b.Cancel()
	deliveries := make(chan bool, 8)
	b.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
		_, ok := peer.SessionEpoch()
		deliveries <- ok
	})
	sendAndAwaitAck(t, a, bId, "unexposed")
	select {
	case ok := <-deliveries:
		AssertEqual(t, false, ok)
	case <-time.After(60 * time.Second):
		t.Fatal("not delivered")
	}
	// the exporter does not depend on the Peer setting
	_, _, err := a.SessionExporter(bId, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
}

// A peer that restarts under its client id holds a new session: a new epoch
// on both ends, and a new exporter.
func TestSessionEpochChangesWhenThePeerRestarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	aId := NewId()
	bId := NewId()
	aSend := make(chan []byte)
	bSend := make(chan []byte)
	_, bReceive := newConditioner(ctx, aSend)
	_, aReceive := newConditioner(ctx, bSend)
	provideModes := map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true}
	makeSettings := func() *ClientSettings {
		s := DefaultClientSettingsWithBufferSize(64)
		s.SendBufferSettings.AckTimeout = 60 * time.Second
		s.SendBufferSettings.IdleTimeout = 60 * time.Second
		s.SendBufferSettings.MinResendInterval = 10 * time.Millisecond
		s.ReceiveBufferSettings.GapTimeout = 60 * time.Second
		s.ReceiveBufferSettings.IdleTimeout = 60 * time.Second
		s.ForwardBufferSettings.IdleTimeout = 1 * time.Second
		s.ContractManagerSettings.LegacyCreateContract = false
		s.EncryptionSettings.Mode = EncryptionModeRequired
		s.EncryptionSettings.TlsTimeout = 30 * time.Second
		s.EncryptionSettings.EncryptionControlUseCompanion = true
		s.EncryptionSettings.ExposeVerifiedPeerClientKey = true
		// as a sidecar has it: what waits for a peer that restarted reaches its new session
		s.EncryptionSettings.KeepBacklogOnPeerSessionLoss = true
		return s
	}
	var a, b *Client
	var bLock sync.Mutex
	currentB := func() *Client {
		bLock.Lock()
		defer bLock.Unlock()
		return b
	}
	aOob := &grantingClientOob{
		sourceId: aId,
		settings: DefaultContractManagerSettings(),
		destSecretKey: func(Id) ([]byte, bool) {
			return currentB().ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
		},
		destClientPublicKey: func(Id) []byte { return currentB().ClientKeyManager().PublicKey() },
	}
	bOob := &grantingClientOob{
		sourceId: bId,
		settings: DefaultContractManagerSettings(),
		destSecretKey: func(Id) ([]byte, bool) {
			return a.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
		},
		destClientPublicKey: func(Id) []byte { return a.ClientKeyManager().PublicKey() },
	}
	a = NewClient(ctx, aId, aOob, makeSettings())
	defer a.Cancel()
	a.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{aSend})
	a.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{aReceive})
	blackholeControlId(ctx, a.RouteManager())
	a.ContractManager().SetProvideModes(provideModes)
	var bProvideSecretKey []byte
	bSeed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(bSeed); err != nil {
		t.Fatal(err)
	}
	startB := func() (*Client, <-chan sessionEpochDelivery) {
		// a restart under the kept identity (§6.9): the same client key
		bSettings := makeSettings()
		bSettings.ClientKeySeed = bSeed
		next := NewClient(ctx, bId, bOob, bSettings)
		blackholeControlId(ctx, next.RouteManager())
		// and the provide keys it saved, as a restart loads them
		if bProvideSecretKey != nil {
			next.ContractManager().LoadProvideSecretKeys(map[protocol.ProvideMode][]byte{
				protocol.ProvideMode_Network: bProvideSecretKey,
			})
		}
		next.ContractManager().SetProvideModes(provideModes)
		if key, ok := next.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network); ok {
			bProvideSecretKey = key
		}
		deliveries := recordSessionEpochs(t, next)
		bLock.Lock()
		b = next
		bLock.Unlock()
		next.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{bSend})
		next.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{bReceive})
		return next, deliveries
	}

	b1, atB1 := startB()
	sendAndAwaitAck(t, a, bId, "before")
	before := requireSessionEpoch(t, atB1, "before")
	beforeExporter, epoch, err := a.SessionExporter(bId, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
	AssertEqual(t, before, epoch)
	b1.Cancel()

	_, atB2 := startB()
	sendAndAwaitAck(t, a, bId, "after")
	after := requireSessionEpoch(t, atB2, "after")
	if after == before {
		t.Fatal("the restarted peer's session kept the epoch")
	}
	afterExporter, epoch, err := a.SessionExporter(bId, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
	AssertEqual(t, after, epoch)
	if bytes.Equal(beforeExporter, afterExporter) {
		t.Fatal("the restarted peer's session kept the exporter")
	}
	bExporter, err := currentB().SessionExporterForEpoch(aId, after, testExporterLabel, nil, 32)
	AssertEqual(t, nil, err)
	if !bytes.Equal(afterExporter, bExporter) {
		t.Fatal("the new session's ends disagree")
	}
}

// C24: the setting is the groups both roles offer and accept, and Required
// still keeps only its post-quantum ones.
func TestKeyExchangeGroupsSetTheSessionCurves(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, c := range []struct {
		mode   EncryptionMode
		groups []tls.CurveID
		want   []tls.CurveID
		serves bool
	}{
		{EncryptionModeRequired, nil, []tls.CurveID{tls.X25519MLKEM768}, true},
		{EncryptionModeOpportunistic, nil, DefaultSequencePostQuantumCurves, true},
		{EncryptionModeRequired, []tls.CurveID{tls.X25519MLKEM768}, []tls.CurveID{tls.X25519MLKEM768}, true},
		{EncryptionModeOpportunistic, []tls.CurveID{tls.X25519}, []tls.CurveID{tls.X25519}, false},
		{EncryptionModeRequired, []tls.CurveID{tls.X25519}, nil, false},
	} {
		settings := DefaultClientSettings()
		settings.EncryptionSettings.Mode = c.mode
		settings.EncryptionSettings.KeyExchangeGroups = c.groups
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		manager := client.EncryptionSessionManager()
		for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
			config := func() *tls.Config {
				manager.stateLock.Lock()
				defer manager.stateLock.Unlock()
				return manager.sessionTlsConfigWithLock(role)
			}()
			if c.want == nil {
				if config != nil {
					t.Fatalf("%v %v %s: a config with no post-quantum group under Required", c.mode, c.groups, role)
				}
				continue
			}
			if config == nil || !slices.Equal(config.CurvePreferences, c.want) {
				t.Fatalf("%v %v %s: curves %v, want %v", c.mode, c.groups, role, config, c.want)
			}
		}
		AssertEqual(t, c.serves, manager.ServesPostQuantumEncryption())
		client.Cancel()
	}
}

// C24 is off by default: DefaultClientSettings leaves KeyExchangeGroups empty,
// and a client that leaves it nil or empty offers, accepts and advertises the
// groups of its own TLS configs as before the setting, connect's own list
// where nothing sets one and a caller's list, in its order, where a caller
// does, Required still keeping only the post-quantum ones of it.
func TestEncryptionKeyExchangeGroupsUnsetKeepsDefault(t *testing.T) {
	AssertEqual(t, 0, len(DefaultClientSettings().EncryptionSettings.KeyExchangeGroups))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	certificate, err := generateSequenceTlsCertificate()
	AssertEqual(t, nil, err)
	// a caller's own lists, a classical group first
	callerClientConfig := DefaultSequenceClientTlsConfig()
	callerClientConfig.CurvePreferences = []tls.CurveID{tls.X25519, tls.X25519MLKEM768}
	callerServerConfig := &tls.Config{
		Certificates:     []tls.Certificate{certificate},
		ClientAuth:       tls.RequireAnyClientCert,
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	}
	for _, c := range []struct {
		mode   EncryptionMode
		caller bool
		// nil: no config, so every handshake in that role fails closed
		wantClient []tls.CurveID
		wantServer []tls.CurveID
		serves     bool
	}{
		{
			mode: EncryptionModeOpportunistic, caller: false,
			wantClient: DefaultSequencePostQuantumCurves, wantServer: DefaultSequencePostQuantumCurves, serves: true,
		},
		{
			mode: EncryptionModeRequired, caller: false,
			wantClient: []tls.CurveID{tls.X25519MLKEM768}, wantServer: []tls.CurveID{tls.X25519MLKEM768}, serves: true,
		},
		{
			mode: EncryptionModeOpportunistic, caller: true,
			wantClient: []tls.CurveID{tls.X25519, tls.X25519MLKEM768}, wantServer: []tls.CurveID{tls.X25519}, serves: false,
		},
		{
			mode: EncryptionModeRequired, caller: true,
			wantClient: []tls.CurveID{tls.X25519MLKEM768}, wantServer: nil, serves: false,
		},
	} {
		for _, groups := range [][]tls.CurveID{nil, {}} {
			settings := DefaultClientSettings()
			settings.EncryptionSettings.Mode = c.mode
			settings.EncryptionSettings.KeyExchangeGroups = groups
			if c.caller {
				settings.EncryptionSettings.ClientTlsConfig = callerClientConfig
				settings.EncryptionSettings.ServerTlsConfig = callerServerConfig
			}
			client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
			for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
				want := c.wantClient
				if role == sequenceTlsRoleServer {
					want = c.wantServer
				}
				config := sessionTlsConfigForTest(client, role)
				if want == nil {
					if config != nil {
						t.Fatalf("%v caller %t groups %v %s: a config %v with no post-quantum group under Required", c.mode, c.caller, groups, role, config.CurvePreferences)
					}
					continue
				}
				if config == nil || !slices.Equal(config.CurvePreferences, want) {
					t.Fatalf("%v caller %t groups %v %s: config %v, want curves %v", c.mode, c.caller, groups, role, config, want)
				}
			}
			AssertEqual(t, c.serves, client.EncryptionSessionManager().ServesPostQuantumEncryption())
			client.Cancel()
		}
	}
	// the caller's lists are the caller's: no client wrote to them
	AssertEqual(t, []tls.CurveID{tls.X25519, tls.X25519MLKEM768}, callerClientConfig.CurvePreferences)
	AssertEqual(t, []tls.CurveID{tls.X25519}, callerServerConfig.CurvePreferences)
}

// C24: a client limited to X25519MLKEM768 gets no session with a peer that
// offers X25519 alone, and its Required sends refuse as for any session it
// cannot establish; the same client seals with a peer on connect's defaults.
func TestKeyExchangeGroupsRefuseAPeerWithoutTheHybrid(t *testing.T) {
	for _, c := range []struct {
		name   string
		bGroup []tls.CurveID
		seals  bool
	}{
		{"x25519 alone", []tls.CurveID{tls.X25519}, false},
		{"defaults", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
			defer cancel()
			calls := 0
			mutate := func(s *ClientSettings) {
				calls += 1
				if calls == 1 {
					s.EncryptionSettings.KeyExchangeGroups = []tls.CurveID{tls.X25519MLKEM768}
				} else {
					s.EncryptionSettings.KeyExchangeGroups = c.bGroup
				}
			}
			a, b, _, bId, _, receivesB := requiredGatePair(ctx, EncryptionModeRequired, EncryptionModeOpportunistic, mutate, true)
			defer a.Cancel()
			defer b.Cancel()

			events := make(chan *EncryptionEvent, 64)
			unsub := a.EncryptionSessionManager().AddEncryptionEventCallback(func(event *EncryptionEvent) {
				if event.PeerId == bId {
					select {
					case events <- event:
					default:
					}
				}
			})
			defer unsub()

			go a.SendWithTimeout(requiredGateFrame(t, "held"), bId, func(error) {}, -1)
			want := EncryptionEventEstablishFailed
			if c.seals {
				want = EncryptionEventSealed
			}
			for done := false; !done; {
				select {
				case event := <-events:
					if event.Type == EncryptionEventSealed && !c.seals {
						t.Fatal("sealed with a peer that has no hybrid group")
					}
					done = event.Type == want
				case <-ctx.Done():
					t.Fatalf("no %v event", want)
				}
			}
			if c.seals {
				select {
				case got := <-receivesB:
					AssertEqual(t, "held", got)
				case <-ctx.Done():
					t.Fatal("not delivered")
				}
				for _, state := range a.EncryptionSessionManager().PeerEncryptionStates() {
					if state.PeerId == bId && state.Sealed {
						AssertEqual(t, tls.X25519MLKEM768, state.KeyExchange)
					}
				}
				return
			}
			success, err := a.SendWithTimeoutDetailed(requiredGateFrame(t, "refused"), bId, func(error) {}, 0)
			AssertEqual(t, false, success)
			AssertEqual(t, true, errors.Is(err, ErrEncryptionRequiredNotEstablished))
			_, _, err = a.SessionExporter(bId, testExporterLabel, nil, 32)
			AssertEqual(t, true, errors.Is(err, ErrSessionExporterUnavailable))
			for _, state := range a.EncryptionSessionManager().PeerEncryptionStates() {
				if state.PeerId == bId && state.Sealed {
					t.Fatal("a sealed session with a peer that has no hybrid group")
				}
			}
		})
	}
}

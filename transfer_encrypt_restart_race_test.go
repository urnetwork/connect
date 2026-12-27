package connect

// Races in the encryption layer cost a client restarted in place, under its
// kept identity, one resend interval on its first stream to a listener that held
// its old session: about one first stream in a hundred, measured by sidecar's
// TestEdgeClientPoolRestartedInPlaceReachesItsListenerAgain after QD-1232's
// fixes. Each is a side sealing under an epoch before its peer can open it, or
// leaving to a timer what its peer could not open.
//
//   - The listener, the responder of the restarted client's new handshake, sends
//     its identity proof before it verifies the client's, which reached it before
//     its handshake completed. The client verifies the listener's proof and seals
//     its first open at once, and the open reached the listener before its own
//     verification did: no cipher opened it, and it waited for the client's
//     resend. The unwrap path now verifies the proof the epoch holds and opens
//     the wrap (`peerEncryptionSession.verifyHeldPeerIdentityProofForUnwrap`).
//   - The listener seals under the old epoch until the new one establishes
//     there. The restarted client, which holds none of its previous process's
//     epochs, drops such a write and nacks; the listener, which cannot
//     re-handshake as the responder, ignored the nack, and the write waited for
//     its own timer, backed off or deferred through the restart. The nack now
//     owes the client a reseal: once the client seals under the established
//     epoch, the listener writes again at once what it last sealed under another
//     (`peerEncryptionSession.oweResealForNack`, `SendSequence.resealUnreadable`).
//   - The restarted client's own proof reaches its send path from a worker, and
//     under load its first open, sealed as its session established from the
//     listener's proof, went out ahead of it on the same sequence: the listener
//     had no proof to verify and dropped the open. An epoch now seals only once
//     this side's proof for it is on the send path.
//   - The listener sealed under the new epoch as soon as it established it, and
//     its writes, on another sequence than its proof, could reach the restarted
//     client ahead of the proof, which dropped them. A responder that holds a
//     prior epoch now keeps sealing under it until the peer seals under the new
//     one, and the reseal brings what the restarted client could not open
//     (`peerEncryptionSession.sealingEpochWithLock`).
//
// The restart tests run real clients on conditioned loopback routes
// (transfer_restart_first_stream_test.go's pair) with barriers on the identity
// exchange, so each drives its race's ordering every run; their bounds are real
// time, each a broken run's, and the timers a broken run waits for are set past
// them. The session tests drive the same decisions directly.
//
// A responder holding on its prior epoch until the peer sealed under the new
// one left a deadlock behind it: a restarted client whose first seal the
// listener dropped, racing the listener's own establishment, waited to see the
// listener seal under the new epoch before it resealed, and the listener waited
// to see that seal, so the open waited for the client's own timer. A responder
// that owes a reseal, from a peer that cannot open what it seals, now seals
// under the new epoch at once, and each epoch's second seal generation lets the
// reseal write again what went out under it before the peer held it
// (`sequenceCipher.writeGeneration`).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// Hooks on the listener's identity exchange with one peer, armed once the pair
// reaches its restart, so the first session's handshake runs free.
type restartRaceHooks struct {
	armed  atomic.Bool
	peerId atomic.Pointer[Id]
}

// Whether a hook call is the listener's responder session with the armed peer.
func (self *restartRaceHooks) matches(peerId Id, role sequenceTlsRole) bool {
	if !self.armed.Load() || role != sequenceTlsRoleServer {
		return false
	}
	armedPeerId := self.peerId.Load()
	return armedPeerId != nil && *armedPeerId == peerId
}

func (self *restartRaceHooks) arm(peerId Id) {
	self.peerId.Store(&peerId)
	self.armed.Store(true)
}

// Signals edge without blocking; one pending signal is enough to wake its
// waiter.
func restartRaceSignal(edge chan struct{}) {
	select {
	case edge <- struct{}{}:
	default:
	}
}

// Waits for edge until timeout, and fails the test with what otherwise.
func restartRaceAwait(t *testing.T, edge chan struct{}, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-edge:
	case <-time.After(timeout):
		t.Fatalf("%s did not happen within %s", what, timeout)
	}
}

// The restarted edge seals its first open under its new session as soon as it
// has verified the listener's identity proof, while the listener, which sent
// that proof, has not yet verified the edge's: the edge's proof reached the
// listener before its handshake completed (a barrier holds the completion until
// it has), and a barrier holds the completion between sending the listener's
// proof and verifying the edge's. The open reaches the listener within
// ReachTimeout all the same: the unwrap path verifies the edge's proof and opens
// it. The edge's resend is set past the bound, so a run that drops the open, as
// connect did, fails.
func TestRestartedClientsFirstSealedOpenReachesTheListenerBeforeItsVerification(t *testing.T) {
	settings := defaultRestartFirstStreamTestSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 3*settings.StepTimeout)
	defer cancel()

	hooks := &restartRaceHooks{}
	proofBuffered := make(chan struct{}, 1)
	completionHeld := make(chan struct{}, 1)
	release := make(chan struct{})
	pair := newRestartFirstStreamPair(t, ctx, settings, func(s *ClientSettings) {
		s.EncryptionSettings.peerIdentityProofBufferedForTest = func(peerId Id, role sequenceTlsRole) {
			if hooks.matches(peerId, role) {
				restartRaceSignal(proofBuffered)
			}
		}
		s.EncryptionSettings.beforeHandshakeCompletionForTest = func(peerId Id, role sequenceTlsRole) {
			if !hooks.matches(peerId, role) {
				return
			}
			// the edge's proof is here before the handshake completes
			select {
			case <-proofBuffered:
			case <-ctx.Done():
			}
		}
		s.EncryptionSettings.afterIdentityProofSentForTest = func(peerId Id, role sequenceTlsRole) {
			if !hooks.matches(peerId, role) {
				return
			}
			restartRaceSignal(completionHeld)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}, func(s *ClientSettings) {
		s.SendBufferSettings.MinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.RttMinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.MaxResendInterval = settings.ColdResendInterval
	})
	defer pair.close()
	var releaseOnce sync.Once
	releaseCompletion := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer releaseCompletion()

	kept, _ := pair.runToRestart()
	hooks.arm(pair.edgeId)
	startTime := time.Now()
	pair.startEdge(kept)
	// The Required gate holds the send until the restarted edge's session
	// seals, which takes the listener's proof, so the send runs beside the
	// barriers.
	restarted := pair.currentEdge()
	sent := make(chan bool, 1)
	go func() {
		sent <- restarted.SendWithTimeout(requiredGateFrame(t, "open after the restart"), pair.listenerId, func(error) {}, settings.StepTimeout)
	}()

	restartRaceAwait(t, completionHeld, settings.StepTimeout, "the listener's completion of the restarted edge's handshake")
	if _, ok := restartFirstStreamWait(pair.listenerGot, "open after the restart", startTime.Add(settings.ReachTimeout)); !ok {
		t.Fatalf("the restarted edge's first sealed open did not reach the listener within %s while the listener's verification of the edge's proof was held",
			settings.ReachTimeout)
	}
	releaseCompletion()
	select {
	case ok := <-sent:
		if !ok {
			t.Fatal("the restarted edge's send was refused")
		}
	case <-time.After(settings.StepTimeout):
		t.Fatal("the restarted edge's send did not return")
	}
	t.Logf("the restarted edge's first sealed open reached the listener %s after the restart", time.Since(startTime))
}

// The listener writes to the restarted edge while its new session with the edge
// is still handshaking (a barrier holds the completion), so it seals the write
// under the old session, which the restarted edge never had: the edge drops it
// and nacks. Once the new session establishes and the edge seals under it, the
// listener writes the old write again at once, sealed under the new session, and
// it reaches the edge within ReachTimeout of the barrier's release. The
// listener's resend timers are set past the bound, and the listener writes
// nothing after it that the edge could acknowledge, so a run that leaves the
// write to its timer, as connect did, fails.
func TestListenerResealsAtOnceWhatTheRestartedClientCouldNotOpen(t *testing.T) {
	settings := defaultRestartFirstStreamTestSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 3*settings.StepTimeout)
	defer cancel()

	hooks := &restartRaceHooks{}
	completionHeld := make(chan struct{}, 1)
	nackHandled := make(chan struct{}, 1)
	release := make(chan struct{})
	pair := newRestartFirstStreamPair(t, ctx, settings, func(s *ClientSettings) {
		s.SendBufferSettings.MinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.RttMinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.MaxResendInterval = settings.ColdResendInterval
		s.EncryptionSettings.beforeHandshakeCompletionForTest = func(peerId Id, role sequenceTlsRole) {
			if !hooks.matches(peerId, role) {
				return
			}
			restartRaceSignal(completionHeld)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		s.EncryptionSettings.unknownWrapNackHandledForTest = func(peerId Id, role sequenceTlsRole, nackEpochId Id) {
			if hooks.matches(peerId, role) {
				restartRaceSignal(nackHandled)
			}
		}
	}, nil)
	defer pair.close()
	var releaseOnce sync.Once
	releaseCompletion := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer releaseCompletion()

	kept, key := pair.runToRestart()
	hooks.arm(pair.edgeId)
	pair.startEdge(kept)
	restarted := pair.currentEdge()
	sent := make(chan bool, 1)
	go func() {
		sent <- restarted.SendWithTimeout(requiredGateFrame(t, "open after the restart"), pair.listenerId, func(error) {}, settings.StepTimeout)
	}()

	restartRaceAwait(t, completionHeld, settings.StepTimeout, "the listener's completion of the restarted edge's handshake")
	// sealed under the old session, the only one the listener has established
	pair.listenerSends("held", key)
	restartRaceAwait(t, nackHandled, settings.StepTimeout, "the restarted edge's nack of the write it could not open")
	releaseTime := time.Now()
	releaseCompletion()

	if _, ok := restartFirstStreamWait(pair.listenerGot, "open after the restart", time.Now().Add(settings.StepTimeout)); !ok {
		t.Fatal("the restarted edge's open did not reach the listener")
	}
	if _, ok := restartFirstStreamWait(pair.edgeGot, "held", releaseTime.Add(settings.ReachTimeout)); !ok {
		t.Fatalf("the listener's write sealed under the old session did not reach the restarted edge within %s (reseal writes %d)",
			settings.ReachTimeout, pair.listener.SendRecoveryStats().ResealWriteCount)
	}
	if writes := pair.listener.SendRecoveryStats().ResealWriteCount; writes == 0 {
		t.Fatal("the write arrived without a reseal: the scenario did not happen")
	}
	select {
	case ok := <-sent:
		if !ok {
			t.Fatal("the restarted edge's send was refused")
		}
	case <-time.After(settings.StepTimeout):
		t.Fatal("the restarted edge's send did not return")
	}
	t.Logf("the write sealed under the old session reached the restarted edge %s after the new session's completion was released", time.Since(releaseTime))
}

// Whether a wire message is a TransferFrame wrapped under a session's cipher.
func restartRaceWrapped(message []byte) bool {
	var frame protocol.TransferFrame
	return proto.Unmarshal(message, &frame) == nil && 0 < len(frame.EncryptedTransferFrame)
}

// The restarted edge nacks the listener's write sealed under the old session,
// so the listener owes it a reseal, and from there every wrap the edge writes
// toward the listener is lost, as the edge's first open was when it reached the
// listener as the listener's own establishment raced it: the listener never
// sees the edge seal under the new session. Once both have established the new
// session, the listener's next write reaches the edge sealed under it, and the
// edge opens it within ReachTimeout: a responder owing a reseal seals under the
// new epoch at once. Before, it sealed under the old epoch, which the edge
// cannot open, until it saw the edge seal under the new one, which it never
// did, so the edge never read the listener again within the bound, and the
// listener never wrote the old write again; in the restart this left the
// edge's open to its own resend timer. Both sides' timers are set past the
// bound.
func TestListenerOwingAResealReachesTheRestartedClientUnderTheNewSessionAtOnce(t *testing.T) {
	settings := defaultRestartFirstStreamTestSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 3*settings.StepTimeout)
	defer cancel()

	hooks := &restartRaceHooks{}
	completionHeld := make(chan struct{}, 1)
	nackHandled := make(chan struct{}, 1)
	listenerEstablished := make(chan struct{}, 1)
	var listenerId atomic.Pointer[Id]
	var edgeWatching atomic.Bool
	edgeEstablished := make(chan struct{}, 1)
	edgeOpened := make(chan struct{}, 1)
	release := make(chan struct{})
	coldTimers := func(s *ClientSettings) {
		s.SendBufferSettings.MinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.RttMinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.MaxResendInterval = settings.ColdResendInterval
	}
	// the restarted edge's session with the listener
	edgeMatches := func(peerId Id, role sequenceTlsRole) bool {
		watched := listenerId.Load()
		return edgeWatching.Load() && role == sequenceTlsRoleClient && watched != nil && *watched == peerId
	}
	pair := newRestartFirstStreamPair(t, ctx, settings, func(s *ClientSettings) {
		coldTimers(s)
		s.EncryptionSettings.beforeHandshakeCompletionForTest = func(peerId Id, role sequenceTlsRole) {
			if !hooks.matches(peerId, role) {
				return
			}
			restartRaceSignal(completionHeld)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		s.EncryptionSettings.unknownWrapNackHandledForTest = func(peerId Id, role sequenceTlsRole, nackEpochId Id) {
			if hooks.matches(peerId, role) {
				restartRaceSignal(nackHandled)
			}
		}
		s.EncryptionSettings.afterEpochEstablishedForTest = func(peerId Id, role sequenceTlsRole) {
			if hooks.matches(peerId, role) {
				restartRaceSignal(listenerEstablished)
			}
		}
	}, func(s *ClientSettings) {
		coldTimers(s)
		s.EncryptionSettings.afterEpochEstablishedForTest = func(peerId Id, role sequenceTlsRole) {
			if edgeMatches(peerId, role) {
				restartRaceSignal(edgeEstablished)
			}
		}
		s.EncryptionSettings.peerSealedEstablishedForTest = func(peerId Id, role sequenceTlsRole) {
			if edgeMatches(peerId, role) {
				restartRaceSignal(edgeOpened)
			}
		}
	})
	defer pair.close()
	listenerId.Store(&pair.listenerId)
	var releaseOnce sync.Once
	releaseCompletion := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer releaseCompletion()

	kept, key := pair.runToRestart()
	hooks.arm(pair.edgeId)
	edgeWatching.Store(true)
	// the edge's seals never reach the listener; its handshake and nacks,
	// written in plaintext, do
	pair.setDropTowardListener(restartRaceWrapped)
	pair.startEdge(kept)
	restarted := pair.currentEdge()
	go func() {
		restarted.SendWithTimeout(requiredGateFrame(t, "open after the restart"), pair.listenerId, func(error) {}, settings.StepTimeout)
	}()

	restartRaceAwait(t, completionHeld, settings.StepTimeout, "the listener's completion of the restarted edge's handshake")
	// sealed under the old session, the only one the listener has established
	pair.listenerSends("held", key)
	restartRaceAwait(t, nackHandled, settings.StepTimeout, "the restarted edge's nack of the write it could not open")
	releaseCompletion()
	restartRaceAwait(t, listenerEstablished, settings.StepTimeout, "the listener's establishment of the new session")
	restartRaceAwait(t, edgeEstablished, settings.StepTimeout, "the restarted edge's establishment of the new session")

	writeTime := time.Now()
	pair.listenerSends("after the new session", key)
	restartRaceAwait(t, edgeOpened, settings.ReachTimeout, "the restarted edge's opening of the listener's seal under the new session")
	t.Logf("the restarted edge opened the listener's write under the new session %s after it was written", time.Since(writeTime))
}

// A responder's session with a peer, on a real client, whose newest epoch has
// completed its handshake and holds the peer's identity proof unverified, as it
// does between sending its own proof and verifying the peer's: the epoch's
// cipher opens what the peer seals under the epoch.
type heldProofSession struct {
	client  *Client
	session *peerEncryptionSession
	peerId  Id
	epoch   *tlsHandshakeEpoch
}

// signer signs the held proof, the peer's own key when nil.
func newHeldProofSession(t *testing.T, settings *ClientSettings, signer ed25519.PrivateKey) *heldProofSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	settings.EncryptionSettings.Mode = EncryptionModeRequired
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(client.Cancel)
	peerId := NewId()
	session := client.encryptionSessionManager.Acquire(peerId, sequenceTlsRoleServer, false)
	if session == nil {
		t.Fatal("no responder session")
	}
	t.Cleanup(session.Release)
	peerPub, peerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if signer == nil {
		signer = peerPriv
	}
	exporter := make([]byte, sequenceTlsIdentityProofLength)
	if _, err := rand.Read(exporter); err != nil {
		t.Fatal(err)
	}
	epochCtx, epochCancel := context.WithCancel(ctx)
	handshakeDone := make(chan struct{})
	close(handshakeDone)
	epoch := &tlsHandshakeEpoch{
		ctx:                      epochCtx,
		cancel:                   epochCancel,
		epochId:                  NewId(),
		handshakeDone:            handshakeDone,
		establishmentDone:        make(chan struct{}),
		tlsExporter:              exporter,
		derivedTlsCipher:         newFrameCodecTestSequenceCipher(t),
		identityProofSent:        true,
		clientHelloAnswered:      true,
		pendingPeerIdentityProof: ed25519.Sign(signer, exporter),
	}
	func() {
		session.stateLock.Lock()
		defer session.stateLock.Unlock()
		session.peerClientPublicKey = peerPub
		session.epoch = epoch
	}()
	return &heldProofSession{client: client, session: session, peerId: peerId, epoch: epoch}
}

// Seals content under the held epoch, as the peer's initiator session does
// once it has verified this side's proof.
func (self *heldProofSession) sealUnderTheEpoch(t *testing.T, content string) []byte {
	t.Helper()
	wrapped, err := self.epoch.derivedTlsCipher.Seal([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	return wrapped
}

func (self *heldProofSession) established() *tlsHandshakeEpoch {
	self.session.stateLock.Lock()
	defer self.session.stateLock.Unlock()
	return self.session.establishedEpoch
}

// The peer's first wrap under the newest epoch reaches the unwrap path while
// the epoch holds the peer's proof unverified. The unwrap path verifies it,
// which establishes the epoch, and opens the wrap. Before, no cipher opened it
// and it was dropped.
func TestUnwrapVerifiesTheProofTheEpochHoldsAndOpensWhatWasSealedUnderIt(t *testing.T) {
	held := newHeldProofSession(t, DefaultClientSettings(), nil)
	companion := false
	plaintext, role, openedCompanion, _, _, err := held.client.unwrapFrame(
		held.peerId, sequenceTlsRoleClient.toProtobuf(), &companion, held.sealUnderTheEpoch(t, "first under the new epoch"))
	if err != nil {
		t.Fatalf("the wrap sealed under the epoch whose proof the session held was not opened: %v", err)
	}
	defer MessagePoolReturn(plaintext)
	if string(plaintext) != "first under the new epoch" || role != sequenceTlsRoleServer || openedCompanion {
		t.Fatalf("opened %q as %s companion=%t", plaintext, role, openedCompanion)
	}
	if held.established() != held.epoch {
		t.Fatal("the epoch whose proof verified is not the established one")
	}
}

// A held proof that does not verify, signed by another key than the peer's,
// opens nothing: the unwrap path's verification fails the epoch, as the
// completion's would, and the wrap is refused.
func TestUnwrapOpensNothingUnderAnEpochWhoseHeldProofFails(t *testing.T) {
	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	held := newHeldProofSession(t, DefaultClientSettings(), otherKey)
	companion := false
	plaintext, _, _, _, _, err := held.client.unwrapFrame(
		held.peerId, sequenceTlsRoleClient.toProtobuf(), &companion, held.sealUnderTheEpoch(t, "under an unproven epoch"))
	if err == nil {
		MessagePoolReturn(plaintext)
		t.Fatal("a wrap was opened under an epoch whose proof did not verify")
	}
	if held.established() != nil {
		t.Fatal("an epoch whose proof did not verify was established")
	}
	failed := func() bool {
		held.session.stateLock.Lock()
		defer held.session.stateLock.Unlock()
		return held.epoch.identityFailedTerminal && !held.epoch.peerIdentityVerified
	}()
	if !failed {
		t.Fatal("the epoch whose proof did not verify was not failed")
	}
	if ciphers, _ := held.session.decryptCiphers(); len(ciphers) != 0 {
		t.Fatalf("%d receive ciphers after a failed proof", len(ciphers))
	}
}

// The completion and the unwrap path verify one held proof at once: the
// completion checks the signature first and is held before it records the
// verdict, while the unwrap path checks it and records it. The session seals
// once, and the completion, released, does nothing more.
func TestTwoVerificationsOfOneHeldProofSealTheSessionOnce(t *testing.T) {
	settings := DefaultClientSettings()
	checked := make(chan struct{}, 1)
	release := make(chan struct{})
	var checks atomic.Int32
	settings.EncryptionSettings.peerIdentityProofCheckedForTest = func(peerId Id, role sequenceTlsRole) {
		if checks.Add(1) == 1 {
			restartRaceSignal(checked)
			<-release
		}
	}
	held := newHeldProofSession(t, settings, nil)
	var sealedCount atomic.Int32
	held.client.encryptionSessionManager.AddEncryptionEventCallback(func(event *EncryptionEvent) {
		if event.PeerId == held.peerId && event.Type == EncryptionEventSealed {
			sealedCount.Add(1)
		}
	})

	completion := make(chan struct{})
	go func() {
		defer close(completion)
		held.session.maybeVerifyPendingPeerIdentityProof(held.epoch)
	}()
	restartRaceAwait(t, checked, 10*time.Second, "the completion's signature check")
	if !held.session.verifyHeldPeerIdentityProofForUnwrap() {
		close(release)
		t.Fatal("the unwrap path did not establish the epoch")
	}
	close(release)
	select {
	case <-completion:
	case <-time.After(10 * time.Second):
		t.Fatal("the completion's verification did not return")
	}
	if got := sealedCount.Load(); got != 1 {
		t.Fatalf("the session sealed %d times", got)
	}
	if held.established() != held.epoch {
		t.Fatal("the verified epoch is not the established one")
	}
}

// A responder session, alone, whose reseal decisions tests drive through its nack
// and unwrap entries, recording each reseal it asks for, and each rewrite for a
// peer that lost its session.
type resealTestSession struct {
	session                 *peerEncryptionSession
	requestedGenerations    []uint8
	lostPeerRewriteRequests int
}

func newResealTestSession() *resealTestSession {
	r := &resealTestSession{}
	settings := DefaultEncryptionSettings()
	settings.resealRequestedForTest = func(peerId Id, role sequenceTlsRole, sealGeneration uint8) {
		r.requestedGenerations = append(r.requestedGenerations, sealGeneration)
	}
	settings.lostPeerRewriteRequestedForTest = func(peerId Id, role sequenceTlsRole) {
		r.lostPeerRewriteRequests += 1
	}
	r.session = &peerEncryptionSession{
		peerId:   NewId(),
		role:     sequenceTlsRoleServer,
		settings: settings,
	}
	return r
}

// Establishes a new epoch, as a verified handshake does, and answers it.
func (self *resealTestSession) establish() *tlsHandshakeEpoch {
	return establishTestEpoch(self.session, false)
}

// Establishes a new epoch on session, as a verified handshake does, and answers
// it. awaitingProofHandOff leaves this side's identity proof for the epoch off
// the send path, as it is until a worker hands it over.
func establishTestEpoch(session *peerEncryptionSession, awaitingProofHandOff bool) *tlsHandshakeEpoch {
	_, cancel := context.WithCancel(context.Background())
	e := &tlsHandshakeEpoch{
		epochId:              NewId(),
		cancel:               cancel,
		derivedTlsCipher:     &sequenceCipher{},
		peerIdentityVerified: true,
		awaitingProofHandOff: awaitingProofHandOff,
	}
	session.stateLock.Lock()
	defer session.stateLock.Unlock()
	session.epoch = e
	session.markEstablishedWithLock(e)
	return e
}

// Takes the reseals asked for since the last take.
func (self *resealTestSession) takeRequests() []uint8 {
	requests := self.requestedGenerations
	self.requestedGenerations = nil
	return requests
}

// A client restarted in place, or one that lost its session and so names no
// epoch, nacks a wrap sealed under the epoch its previous process held. The
// reseal waits until the client seals under an epoch established since: a wrap
// under the old epoch, a straggler from the previous process, shows nothing.
// Under the new epoch the reseal is asked for once, and neither later wraps nor
// a late copy of the nack ask for it again.
func TestResealWaitsForThePeerToSealUnderAnEpochItHolds(t *testing.T) {
	for _, named := range []bool{true, false} {
		r := newResealTestSession()
		old := r.establish()
		// the previous process sealed under the old epoch
		r.session.observePeerSealed(old.derivedTlsCipher)

		// the restarted peer names the attempt it is making, newer than the old
		// epoch, or, holding no session at all, nothing
		var nackEpochId Id
		if named {
			nackEpochId = NewId()
		}
		r.session.handleUnknownWrapNack(nackEpochId)
		r.session.observePeerSealed(old.derivedTlsCipher)
		if requests := r.takeRequests(); len(requests) != 0 {
			t.Fatalf("nack %s: a reseal was asked for under the epoch the peer does not hold: %v", nackEpochId, requests)
		}

		renewed := r.establish()
		r.session.observePeerSealed(renewed.derivedTlsCipher)
		if requests := r.takeRequests(); len(requests) != 1 || requests[0] != renewed.derivedTlsCipher.sealGeneration {
			t.Fatalf("nack %s: once the peer sealed under the new epoch, reseals %v, want one under generation %d",
				nackEpochId, requests, renewed.derivedTlsCipher.sealGeneration)
		}
		r.session.observePeerSealed(renewed.derivedTlsCipher)
		r.session.handleUnknownWrapNack(renewed.epochId)
		if requests := r.takeRequests(); len(requests) != 0 {
			t.Fatalf("nack %s: the new epoch was resealed under again: %v", nackEpochId, requests)
		}
	}
}

// The nack reaches the listener after the restarted client has sealed under the
// established epoch: its wrap under the old epoch was still in flight when the
// listener established. The reseal is asked for at once.
func TestLateNackFromAPeerSealingUnderTheEstablishedEpochResealsAtOnce(t *testing.T) {
	r := newResealTestSession()
	r.establish()
	established := r.establish()
	r.session.observePeerSealed(established.derivedTlsCipher)
	if requests := r.takeRequests(); len(requests) != 0 {
		t.Fatalf("reseals %v with no nack", requests)
	}
	r.session.handleUnknownWrapNack(established.epochId)
	if requests := r.takeRequests(); len(requests) != 1 || requests[0] != established.derivedTlsCipher.sealGeneration {
		t.Fatalf("reseals %v, want one under generation %d", requests, established.derivedTlsCipher.sealGeneration)
	}
}

// A nack naming the prior epoch, or an epoch older than the established one, is
// from a peer that lags behind the established epoch and is converging onto it:
// it reads what went out under the epoch it holds, and what it dropped went out
// under the established epoch, which a reseal leaves alone. Nothing is owed,
// and the peer's seals under the established epoch still show that it holds it.
func TestNackFromAPeerOnThePriorEpochOwesNoReseal(t *testing.T) {
	for _, lagging := range []string{"prior", "older"} {
		older := NewId()
		r := newResealTestSession()
		prior := r.establish()
		established := r.establish()
		nackEpochId := prior.epochId
		if lagging == "older" {
			nackEpochId = older
		}
		r.session.handleUnknownWrapNack(nackEpochId)
		r.session.observePeerSealed(prior.derivedTlsCipher)
		r.session.observePeerSealed(established.derivedTlsCipher)
		if requests := r.takeRequests(); len(requests) != 0 {
			t.Fatalf("%s: reseals %v for a peer that reads the epoch it names", lagging, requests)
		}
		if r.session.resealOwed.Load() {
			t.Fatalf("%s: a reseal is owed to a peer that lags", lagging)
		}
		if !r.session.peerSealsEstablished.Load() {
			t.Fatalf("%s: the peer's seal under the established epoch did not show it holds it", lagging)
		}
	}
}

// A reseal makes due at once each unacknowledged Pack the sequence last sealed
// before the peer was seen sealing under the established epoch, under another
// epoch or under that one, as receiver-state recovery, and leaves alone a Pack
// sealed under the established epoch since the peer was seen sealing under it,
// one written in plaintext, which the peer reads, and one the peer acknowledged
// selectively, which it holds. A second reseal before the write changes
// nothing. A Pack sealed under the established epoch before the peer held it
// can have reached the peer ahead of this side's identity proof and been
// dropped; before each epoch took two generations, it was left to its timer.
func TestResealMakesDueOnlyWhatWentOutBeforeThePeerHeldTheEstablishedEpoch(t *testing.T) {
	r := newResealTestSession()
	old := r.establish()
	r.session.observePeerSealed(old.derivedTlsCipher)
	established := r.establish()
	// the peer seals under the established epoch, which seals from here
	r.session.observePeerSealed(established.derivedTlsCipher)
	cases := []struct {
		sealGeneration uint8
		selectiveAcked bool
		resealed       bool
	}{
		{sealGeneration: old.derivedTlsCipher.sealGeneration, resealed: true},
		{sealGeneration: old.derivedTlsCipher.peerSealedGeneration, resealed: true},
		{sealGeneration: established.derivedTlsCipher.sealGeneration, resealed: true},
		{sealGeneration: established.derivedTlsCipher.peerSealedGeneration},
		{sealGeneration: 0},
		{sealGeneration: old.derivedTlsCipher.sealGeneration, selectiveAcked: true},
	}
	for _, c := range cases {
		backlog := newCompactHeadBacklog(t)
		backlog.sequence.session = r.session
		item := backlog.one
		due := item.resendTime
		item.sealGeneration = c.sealGeneration
		item.selectiveAcked = c.selectiveAcked
		at := time.Now()
		backlog.sequence.resealUnreadable(at)
		if c.resealed {
			if item.recoveryKind != sendRecoveryResealed || item.resendTime.After(at) ||
				backlog.sequence.resendQueue.GetByMessageId(item.messageId) != item {
				t.Fatalf("%+v: the Pack is not due at once as a reseal: kind %d", c, item.recoveryKind)
			}
			backlog.sequence.resealUnreadable(time.Now())
			if item.recoveryKind != sendRecoveryResealed || item.resendTime.After(at) {
				t.Fatalf("%+v: a second reseal changed the Pack", c)
			}
		} else if item.recoveryKind != sendRecoveryNone || item.resendTime != due {
			t.Fatalf("%+v: the Pack was made due: kind %d", c, item.recoveryKind)
		}
		for _, other := range []*sendItem{backlog.head, backlog.two} {
			if other.recoveryKind != sendRecoveryNone {
				t.Fatalf("%+v: Pack %d, written in plaintext, was made due", c, other.sequenceNumber)
			}
		}
	}
}

// An epoch establishes once the peer's identity proof verifies, which can come
// before the send path has taken this side's own proof for it: a worker hands
// that over. Until it has, the epoch seals nothing, the prior epoch sealing if
// there is one; once it has, the epoch seals and the senders waiting for a
// cipher are woken. Before, the epoch sealed from its establishment, and an
// initiator's first seal could go out ahead of its proof.
func TestEpochSealsOnlyOnceItsOwnIdentityProofIsHandedOff(t *testing.T) {
	for _, withPrior := range []bool{false, true} {
		session := &peerEncryptionSession{
			peerId:   NewId(),
			role:     sequenceTlsRoleClient,
			settings: DefaultEncryptionSettings(),
		}
		var want *sequenceCipher
		if withPrior {
			want = establishTestEpoch(session, false).derivedTlsCipher
		}
		e := establishTestEpoch(session, true)
		_, changed, _, _ := session.requiredCipherState()
		if got := session.Cipher(); got != want {
			t.Fatalf("prior %t: the epoch seals before its proof is handed off", withPrior)
		}
		if !session.contractControlNeedsPlaintext() {
			t.Fatalf("prior %t: a contract-only control would be sealed under an epoch that does not seal", withPrior)
		}

		session.markIdentityProofHandedOff(e)
		select {
		case <-changed:
		default:
			t.Fatalf("prior %t: the senders waiting for a cipher were not woken", withPrior)
		}
		if session.Cipher() != e.derivedTlsCipher {
			t.Fatalf("prior %t: the epoch does not seal once its proof is handed off", withPrior)
		}
	}
}

// A newer epoch can establish while the one before it still waits for its own
// proof's hand-off. The peer opens neither, so neither seals, until one of the
// two proofs is handed off, which wakes the senders waiting for a cipher. A
// responder whose newer proof is handed off does not wait for the peer's seal
// on a prior that cannot seal. Before, the prior sealed without its proof, and
// the peer dropped what it sealed.
func TestPriorEpochSealsOnlyOnceItsOwnIdentityProofIsHandedOff(t *testing.T) {
	for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
		for _, priorFirst := range []bool{false, true} {
			session := &peerEncryptionSession{
				peerId:   NewId(),
				role:     role,
				settings: DefaultEncryptionSettings(),
			}
			prior := establishTestEpoch(session, true)
			e := establishTestEpoch(session, true)
			if session.Cipher() != nil {
				t.Fatalf("role %s: an epoch seals before its proof is handed off", role)
			}
			_, changed, _, _ := session.requiredCipherState()
			first := e
			if priorFirst {
				first = prior
			}
			session.markIdentityProofHandedOff(first)
			select {
			case <-changed:
			default:
				t.Fatalf("role %s, prior first %t: the senders waiting for a cipher were not woken", role, priorFirst)
			}
			if session.Cipher() != first.derivedTlsCipher {
				t.Fatalf("role %s, prior first %t: the epoch whose proof is handed off does not seal", role, priorFirst)
			}
		}
	}
}

// The peer can verify this side's identity proof, establish, and seal under the
// new epoch before this side's worker has recorded that the send path took that
// proof, and until it has, this side seals under its prior epoch. A reseal taken
// then compared what went out against the prior's cipher, and so wrote nothing
// again, and an epoch is resealed under at most once: what went out under the
// prior waited for its timers and the lane's deferrals, 1.2 s for a restarted
// client's open in sidecar's restart test. So a reseal owed when the peer is
// first seen sealing under the epoch, whether a nack that named no epoch or the
// peer's re-handshake on a carrier that replaced a live one owed it, or owed by
// a nack naming the epoch from a peer already sealing under it, waits for the
// hand-off, which takes it, once, with the epoch sealing.
func TestResealWaitsForThisSidesIdentityProofHandOff(t *testing.T) {
	for _, owedBy := range []string{"nack naming no epoch", "replaced carrier", "nack naming the epoch"} {
		r := newResealTestSession()
		old := r.establish()
		// the peer's previous process sealed under the old epoch
		r.session.observePeerSealed(old.derivedTlsCipher)
		switch owedBy {
		case "nack naming no epoch":
			r.session.handleUnknownWrapNack(Id{})
		case "replaced carrier":
			r.session.oweResealForLostPeer()
		}
		e := establishTestEpoch(r.session, true)
		// the peer's first seal under the new epoch, ahead of the hand-off here
		r.session.observePeerSealed(e.derivedTlsCipher)
		if owedBy == "nack naming the epoch" {
			r.session.handleUnknownWrapNack(e.epochId)
		}
		if requests := r.takeRequests(); len(requests) != 0 {
			t.Fatalf("%s: a reseal was asked for before this side's proof was handed off: %v", owedBy, requests)
		}
		if !r.session.resealOwed.Load() {
			t.Fatalf("%s: the reseal is no longer owed", owedBy)
		}
		var sealing *sequenceCipher
		r.session.settings.resealRequestedForTest = func(_ Id, _ sequenceTlsRole, sealGeneration uint8) {
			sealing = r.session.Cipher()
			r.requestedGenerations = append(r.requestedGenerations, sealGeneration)
		}
		r.session.markIdentityProofHandedOff(e)
		if requests := r.takeRequests(); len(requests) != 1 || requests[0] != e.derivedTlsCipher.sealGeneration {
			t.Fatalf("%s: reseals %v at the hand-off, want one under generation %d", owedBy, requests, e.derivedTlsCipher.sealGeneration)
		}
		if sealing != e.derivedTlsCipher {
			t.Fatalf("%s: the reseal was asked for while the new epoch did not seal", owedBy)
		}
		// a later seal, a copy of the nack and a repeated hand-off ask for nothing more
		r.session.observePeerSealed(e.derivedTlsCipher)
		r.session.handleUnknownWrapNack(e.epochId)
		r.session.markIdentityProofHandedOff(e)
		if requests := r.takeRequests(); len(requests) != 0 {
			t.Fatalf("%s: the new epoch was resealed under again: %v", owedBy, requests)
		}
	}
}

// A responder that holds a prior epoch keeps sealing under it when a new epoch
// establishes, until the peer is seen sealing under the new one, which it does
// only once it has verified the responder's proof: a wrap under the prior
// epoch shows nothing, and the peer's first wrap under the new one switches
// the sealing and wakes the senders waiting for a cipher. Before, the responder
// sealed under the new epoch from its establishment, and its replies could
// reach the peer ahead of its proof, which rides another sequence. A responder
// with no prior epoch, and an initiator, seal under a new epoch at once.
func TestResponderSealsUnderItsPriorEpochUntilThePeerSealsUnderTheNewOne(t *testing.T) {
	r := newResealTestSession()
	first := r.establish()
	if r.session.Cipher() != first.derivedTlsCipher {
		t.Fatal("a responder with no prior epoch does not seal under its first")
	}
	second := r.establish()
	if r.session.Cipher() != first.derivedTlsCipher {
		t.Fatal("the responder sealed under the new epoch before the peer did")
	}
	r.session.observePeerSealed(first.derivedTlsCipher)
	if r.session.Cipher() != first.derivedTlsCipher {
		t.Fatal("a wrap under the prior epoch switched the responder's sealing")
	}
	_, changed, _, _ := r.session.requiredCipherState()
	r.session.observePeerSealed(second.derivedTlsCipher)
	select {
	case <-changed:
	default:
		t.Fatal("the senders waiting for a cipher were not woken")
	}
	if r.session.Cipher() != second.derivedTlsCipher {
		t.Fatal("the responder does not seal under the new epoch once the peer does")
	}

	initiator := &peerEncryptionSession{
		peerId:   NewId(),
		role:     sequenceTlsRoleClient,
		settings: DefaultEncryptionSettings(),
	}
	establishTestEpoch(initiator, false)
	renewed := establishTestEpoch(initiator, false)
	if initiator.Cipher() != renewed.derivedTlsCipher {
		t.Fatal("an initiator does not seal under a new epoch at once")
	}
}

// What a cipher seals records one of its epoch's two generations: the first,
// which names the epoch, until the peer is seen sealing under the epoch, and the
// second once it has been, whichever epoch the wrap opened under, the
// established or the prior. Each epoch's two are its own and neither is zero.
// With one generation an epoch could not say what went out before the peer held
// it, which can have reached the peer ahead of this side's identity proof.
func TestSealGenerationSaysWhetherThePeerWasSeenSealingUnderTheEpoch(t *testing.T) {
	r := newResealTestSession()
	prior := r.establish()
	established := r.establish()
	seen := map[uint8]bool{}
	for _, e := range []*tlsHandshakeEpoch{prior, established} {
		c := e.derivedTlsCipher
		if c.sealGeneration == 0 || c.peerSealedGeneration == 0 || c.sealGeneration == c.peerSealedGeneration {
			t.Fatalf("epoch %s took generations %d and %d", e.epochId, c.sealGeneration, c.peerSealedGeneration)
		}
		for _, generation := range []uint8{c.sealGeneration, c.peerSealedGeneration} {
			if seen[generation] {
				t.Fatalf("generation %d went to two epochs", generation)
			}
			seen[generation] = true
		}
		if c.writeGeneration() != c.sealGeneration {
			t.Fatalf("before the peer sealed under epoch %s a write records %d, want %d", e.epochId, c.writeGeneration(), c.sealGeneration)
		}
	}
	for _, e := range []*tlsHandshakeEpoch{prior, established} {
		r.session.observePeerSealed(e.derivedTlsCipher)
		if c := e.derivedTlsCipher; c.writeGeneration() != c.peerSealedGeneration {
			t.Fatalf("once the peer sealed under epoch %s a write records %d, want %d", e.epochId, c.writeGeneration(), c.peerSealedGeneration)
		}
	}
}

// A responder that owes the peer a reseal seals under a new epoch as soon as it
// establishes, rather than under its prior until the peer seals under the new
// one: the nack that left the reseal owed came from a peer that cannot open
// what this side seals, as a client restarted in place cannot open the epoch
// its previous process held. Whether the nack comes before the new epoch
// establishes or while the responder holds on its prior, the responder seals
// under the new epoch from then, waking the senders waiting for a cipher, and
// what it seals records the generation of before the peer held the epoch, which
// the reseal the peer's first seal under it brings writes again. Before, the
// responder held on its prior, which such a peer never reads, until that seal,
// and a peer whose first seal the responder dropped waited for its own resend.
func TestResponderOwingAResealSealsUnderTheNewEpochAtOnce(t *testing.T) {
	for _, nackFirst := range []bool{true, false} {
		r := newResealTestSession()
		old := r.establish()
		r.session.observePeerSealed(old.derivedTlsCipher)
		if nackFirst {
			// the restarted client names the attempt it is making
			r.session.handleUnknownWrapNack(NewId())
		}
		renewed := r.establish()
		if !nackFirst {
			if r.session.Cipher() != old.derivedTlsCipher {
				t.Fatal("with no reseal owed the responder does not hold on its prior")
			}
			_, changed, _, _ := r.session.requiredCipherState()
			// the client, establishing the new epoch, could not open a wrap
			// under the prior
			r.session.handleUnknownWrapNack(renewed.epochId)
			select {
			case <-changed:
			default:
				t.Fatal("the senders waiting for a cipher were not woken")
			}
		}
		if r.session.Cipher() != renewed.derivedTlsCipher {
			t.Fatalf("nack first %t: a responder owing a reseal seals under its prior", nackFirst)
		}
		if generation := r.session.Cipher().writeGeneration(); generation != renewed.derivedTlsCipher.sealGeneration {
			t.Fatalf("nack first %t: before the peer seals under the new epoch a write records %d, want %d",
				nackFirst, generation, renewed.derivedTlsCipher.sealGeneration)
		}
		if requests := r.takeRequests(); len(requests) != 0 {
			t.Fatalf("nack first %t: reseals %v before the peer sealed under the new epoch", nackFirst, requests)
		}
		r.session.observePeerSealed(renewed.derivedTlsCipher)
		if requests := r.takeRequests(); len(requests) != 1 || requests[0] != renewed.derivedTlsCipher.sealGeneration {
			t.Fatalf("nack first %t: once the peer sealed under the new epoch, reseals %v, want one under generation %d",
				nackFirst, requests, renewed.derivedTlsCipher.sealGeneration)
		}
		if generation := r.session.Cipher().writeGeneration(); generation != renewed.derivedTlsCipher.peerSealedGeneration {
			t.Fatalf("nack first %t: once the peer sealed under the new epoch a write records %d, want %d",
				nackFirst, generation, renewed.derivedTlsCipher.peerSealedGeneration)
		}
	}
}

// A nack that says the peer lost its session with this side, naming an epoch
// newer than the established one, as a client restarted in place names the
// attempt it is making, or none, asks the session's send sequences to write
// again at once what the peer reads without that session; a nack from a peer
// that lags behind the established epoch, or that names it, asks for nothing,
// since that peer holds its session.
func TestNackFromAPeerThatLostItsSessionAsksForWhatWentOutInPlaintext(t *testing.T) {
	cases := []struct {
		name string
		nack func(prior *tlsHandshakeEpoch, established *tlsHandshakeEpoch) Id
		lost bool
	}{
		{name: "newer", nack: func(*tlsHandshakeEpoch, *tlsHandshakeEpoch) Id { return NewId() }, lost: true},
		{name: "none", nack: func(*tlsHandshakeEpoch, *tlsHandshakeEpoch) Id { return Id{} }, lost: true},
		{name: "prior", nack: func(prior *tlsHandshakeEpoch, _ *tlsHandshakeEpoch) Id { return prior.epochId }},
		{name: "established", nack: func(_ *tlsHandshakeEpoch, established *tlsHandshakeEpoch) Id { return established.epochId }},
	}
	for _, c := range cases {
		r := newResealTestSession()
		prior := r.establish()
		established := r.establish()
		r.session.handleUnknownWrapNack(c.nack(prior, established))
		if want := map[bool]int{true: 1, false: 0}[c.lost]; r.lostPeerRewriteRequests != want {
			t.Fatalf("%s: %d rewrites for a lost peer asked for, want %d", c.name, r.lostPeerRewriteRequests, want)
		}
	}
}

// Establishes epoch e on sess, as a verified handshake does: a hand-built
// cipher, the peer's proof verified.
func establishTestAttemptEpoch(sess *peerEncryptionSession, e *tlsHandshakeEpoch) {
	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	e.derivedTlsCipher = &sequenceCipher{}
	e.peerIdentityVerified = true
	sess.markEstablishedWithLock(e)
}

// A ClientHello that opens a new attempt over the responder's established epoch,
// on a carrier that replaced a send sequence of the peer's this side still held
// live, comes from a peer that lost its session with this side, as a client
// restarted in place did, though no nack says so: such a peer abandons its live
// send sequence and handshakes on the next. The session asks its send sequences
// to write again at once what went out in plaintext, and owes the reseal of what
// went out under the established epoch, which it asks for once the peer seals
// under an epoch established after it, not before. A re-handshake on the
// carrier the peer had, a ClientHello on a replacing carrier to a session with
// no epoch established, and a retransmit of an attempt already answered owe
// nothing. Before, only a nack said so, and a restarted client that nacked
// nothing read the listener's old backlog when each Pack's own timer brought it.
func TestRehandshakeOnACarrierThatReplacedALiveOneIsAPeerThatLostItsSession(t *testing.T) {
	cases := []struct {
		name         string
		replacedLive bool
		established  bool
		retransmit   bool
		lost         bool
	}{
		{name: "replacing carrier", replacedLive: true, established: true, lost: true},
		{name: "the carrier it had", established: true},
		{name: "no session yet", replacedLive: true},
		{name: "retransmit", replacedLive: true, established: true, retransmit: true},
	}
	for _, c := range cases {
		sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
		losses, rewrites := 0, 0
		var reseals []uint8
		sess.settings.lostPeerReplacedCarrierForTest = func(Id, sequenceTlsRole) { losses += 1 }
		sess.settings.lostPeerRewriteRequestedForTest = func(Id, sequenceTlsRole) { rewrites += 1 }
		sess.settings.resealRequestedForTest = func(_ Id, _ sequenceTlsRole, sealGeneration uint8) {
			reseals = append(reseals, sealGeneration)
		}
		var old *tlsHandshakeEpoch
		if c.established {
			old = injectTestAttemptEpoch(sess, NewId(), testAttemptClientHello(1), true, nil)
			establishTestAttemptEpoch(sess, old)
			// the peer's previous process sealed under it
			sess.observePeerSealed(old.derivedTlsCipher)
		}
		attemptId := NewId()
		clientHello := testAttemptClientHello(2)
		if c.retransmit {
			injectTestAttemptEpoch(sess, attemptId, clientHello, false, nil)
		}
		sess.deliverEncryptedControl(&protocol.EncryptedControl{
			ControlType: protocol.EncryptedControlType_EncryptedControlHandshake,
			Payload:     clientHello,
			SessionRole: protocol.SequenceRole_SequenceRoleClient,
			EpochId:     attemptId.Bytes(),
		}, handshakeCarrier{replacedLive: c.replacedLive})
		want := 0
		if c.lost {
			want = 1
		}
		if losses != want || rewrites != want || sess.resealOwed.Load() != c.lost {
			cleanup()
			t.Fatalf("%s: %d losses and %d plaintext rewrites asked for, reseal owed %t; want %d, %d and %t",
				c.name, losses, rewrites, sess.resealOwed.Load(), want, want, c.lost)
		}
		if c.lost {
			// a straggler's wrap under the epoch the peer lost shows nothing
			sess.observePeerSealed(old.derivedTlsCipher)
			if len(reseals) != 0 {
				cleanup()
				t.Fatalf("a reseal was asked for under the epoch the peer lost: %v", reseals)
			}
			renewed := injectTestAttemptEpoch(sess, attemptId, clientHello, true, nil)
			establishTestAttemptEpoch(sess, renewed)
			sess.observePeerSealed(renewed.derivedTlsCipher)
			if len(reseals) != 1 || reseals[0] != renewed.derivedTlsCipher.sealGeneration {
				cleanup()
				t.Fatalf("once the peer sealed under the new epoch, reseals %v, want one under generation %d",
					reseals, renewed.derivedTlsCipher.sealGeneration)
			}
		}
		cleanup()
	}
}

// The restarted edge establishes its new session from the listener's identity
// proof while its own proof is still off its send path (a barrier holds the
// worker's hand-off): the session seals nothing, so the edge's first open waits
// at the Required gate, and once the hand-off is released it goes out behind the
// proof and reaches the listener within ReachTimeout. The edge's resend is set
// past the bound. Before, the open was sealed as the session established, went
// out ahead of the proof on the same sequence, and the listener, with no proof
// to verify, dropped it, so it waited for that resend.
func TestRestartedClientsFirstSealedOpenFollowsItsIdentityProof(t *testing.T) {
	settings := defaultRestartFirstStreamTestSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 3*settings.StepTimeout)
	defer cancel()

	var armed atomic.Bool
	var listenerId atomic.Pointer[Id]
	edgeMatches := func(peerId Id, role sequenceTlsRole) bool {
		armedListenerId := listenerId.Load()
		return armed.Load() && role == sequenceTlsRoleClient && armedListenerId != nil && *armedListenerId == peerId
	}
	handOffHeld := make(chan struct{}, 1)
	established := make(chan struct{}, 1)
	release := make(chan struct{})
	pair := newRestartFirstStreamPair(t, ctx, settings, nil, func(s *ClientSettings) {
		s.SendBufferSettings.MinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.RttMinResendInterval = settings.ColdResendInterval
		s.SendBufferSettings.MaxResendInterval = settings.ColdResendInterval
		s.EncryptionSettings.beforeIdentityProofHandOffForTest = func(peerId Id, role sequenceTlsRole) {
			if !edgeMatches(peerId, role) {
				return
			}
			restartRaceSignal(handOffHeld)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		s.EncryptionSettings.afterEpochEstablishedForTest = func(peerId Id, role sequenceTlsRole) {
			if edgeMatches(peerId, role) {
				restartRaceSignal(established)
			}
		}
	})
	defer pair.close()
	var releaseOnce sync.Once
	releaseHandOff := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer releaseHandOff()

	kept, _ := pair.runToRestart()
	pairListenerId := pair.listenerId
	listenerId.Store(&pairListenerId)
	armed.Store(true)
	startTime := time.Now()
	pair.startEdge(kept)
	restarted := pair.currentEdge()
	sent := make(chan bool, 1)
	go func() {
		sent <- restarted.SendWithTimeout(requiredGateFrame(t, "open after the restart"), pair.listenerId, func(error) {}, settings.StepTimeout)
	}()

	restartRaceAwait(t, handOffHeld, settings.StepTimeout, "the hand-off of the restarted edge's identity proof")
	restartRaceAwait(t, established, settings.StepTimeout, "the restarted edge's establishment from the listener's proof")
	session := restarted.EncryptionSessionManager().Lookup(pair.listenerId, sequenceTlsRoleClient, false)
	if session == nil {
		t.Fatal("the restarted edge has no session with the listener")
	}
	if session.Cipher() != nil {
		t.Fatal("the restarted edge's session seals before its identity proof is on its send path")
	}
	releaseHandOff()
	if _, ok := restartFirstStreamWait(pair.listenerGot, "open after the restart", startTime.Add(settings.ReachTimeout)); !ok {
		t.Fatalf("the restarted edge's first sealed open did not reach the listener within %s", settings.ReachTimeout)
	}
	select {
	case ok := <-sent:
		if !ok {
			t.Fatal("the restarted edge's send was refused")
		}
	case <-time.After(settings.StepTimeout):
		t.Fatal("the restarted edge's send did not return")
	}
	t.Logf("the restarted edge's first sealed open reached the listener %s after the restart", time.Since(startTime))
}

// A new outbound epoch may establish while the send worker still holds its
// proof. A Hello must wait for that epoch to seal, even when a prior epoch
// or a reverse session can carry traffic. An inbound frame names its own epoch.
func TestSessionExporterWaitsForOutboundProofHandOff(t *testing.T) {
	for _, withPrior := range []bool{false, true} {
		peerId := NewId()
		settings := DefaultEncryptionSettings()
		settings.Mode = EncryptionModeRequired
		manager := &EncryptionSessionManager{
			settings:                    settings,
			sessions:                    map[sessionKey]*peerEncryptionSession{},
			peerIdentityChangeCallbacks: NewCallbackList[func()](),
		}
		client := &Client{encryptionSessionManager: manager}
		session := &peerEncryptionSession{peerId: peerId, role: sequenceTlsRoleClient, settings: settings, manager: manager}
		reverse := &peerEncryptionSession{peerId: peerId, role: sequenceTlsRoleServer, settings: settings, manager: manager}
		manager.sessions[sessionKey{peerId: peerId, role: session.role}] = session
		manager.sessions[sessionKey{peerId: peerId, role: reverse.role}] = reverse
		export := func(label string, context []byte, length int) ([]byte, error) {
			return make([]byte, length), nil
		}
		establishTestEpoch(reverse, false).exportKeyingMaterial = export
		if withPrior {
			establishTestEpoch(session, false).exportKeyingMaterial = export
		}
		e := establishTestEpoch(session, true)
		e.exportKeyingMaterial = export
		if _, epochId, err := client.SessionExporter(peerId, testExporterLabel, nil, 32); err != ErrSessionExporterUnavailable || epochId != (Id{}) {
			t.Errorf("prior %t: advertised outbound epoch %v before handoff, error %v", withPrior, epochId, err)
		}
		if _, err := client.SessionExporterForEpoch(peerId, e.epochId, testExporterLabel, nil, 32); err != nil {
			t.Fatalf("prior %t: received frame's established epoch unavailable: %v", withPrior, err)
		}
		changes := 0
		remove := manager.AddPeerIdentityChangeCallback(func() {
			changes++
			_, epochId, err := client.SessionExporter(peerId, testExporterLabel, nil, 32)
			if err != nil || epochId != e.epochId || session.Cipher() != e.derivedTlsCipher {
				t.Errorf("prior %t: handoff reported epoch %v, error %v, want the sealing epoch %v", withPrior, epochId, err, e.epochId)
			}
		})
		session.markIdentityProofHandedOff(e)
		session.markIdentityProofHandedOff(e)
		remove()
		if changes != 1 {
			t.Errorf("prior %t: got %d handoff notifications, want one", withPrior, changes)
		}
	}
}

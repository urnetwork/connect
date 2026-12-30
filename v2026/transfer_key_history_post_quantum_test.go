package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The attestation of the golden history's head, as the platform makes it: its
// domain, client, head generation and the SHA-256 of the head's bytes.
func goldenClientKeyHistoryAttestation(t *testing.T) *protocol.KeyHistoryAttestation {
	t.Helper()
	head, err := decodeClientKeyRegistration([]byte(goldenClientKeyG2))
	if err != nil {
		t.Fatal(err)
	}
	domainDigest, err := head.Domain.Digest()
	if err != nil {
		t.Fatal(err)
	}
	headHash, err := head.ContentHash()
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.KeyHistoryAttestation{
		DomainDigest: domainDigest,
		ClientId:     head.ClientID,
		Generation:   head.Generation,
		HeadHash:     headHash,
	}
}

// A Required session for the golden peer whose settings check the history's
// post-quantum attestation with policy.
func newTestKeyHistoryPostQuantumSession(t *testing.T, store PeerClientKeyPinStore, policy *PlatformAuthPolicy) (*peerEncryptionSession, func()) {
	t.Helper()
	return newTestKeyHistorySession(t, store, nil, func(settings *EncryptionSettings) {
		settings.PlatformAuthPolicy = policy
	})
}

// A PQ-on session verifies the classical chain and the head's attestation by
// a certified key-history signer: the gate opens and the attestation is
// counted verified.
func TestSignedIdentityPostQuantumAttestationVerified(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	store := newTestPeerClientKeyPinStore()
	sess, done := newTestKeyHistoryPostQuantumSession(t, store, policy)
	defer done()

	armKeyHistoryGate(sess)
	sess.applyPeerClientKeyHistoryResult(goldenHeadPublicKey(t), &GetClientKeyHistoryResult{
		History:     goldenClientKeyHistory(),
		PostQuantum: signer.attest(t, goldenClientKeyHistoryAttestation(t), true),
	})

	if got := keyHistoryState(sess); got != clientKeyHistoryVerified {
		t.Fatalf("state = %s, want verified", got)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, PlatformAuthOutcomeVerified); count != 1 {
		t.Fatalf("history_verified = %d (%v)", count, policy.Stats().Outcomes)
	}
}

// In log mode a missing attestation, one over another head, and one by a
// signer no pinned root certified are each counted, and the session opens its
// gate on the classical chain as before.
func TestSignedIdentityPostQuantumAttestationCountedInLogMode(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	unpinned := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x11), 0x52, protocol.PlatformKeyPurposeKeyHistory)
	otherHead := goldenClientKeyHistoryAttestation(t)
	otherHead.HeadHash[0] ^= 0x01
	// the head of a chain one generation shorter
	shorter := goldenClientKeyHistoryAttestation(t)
	shorter.Generation = 1

	for _, c := range []struct {
		postQuantum *ClientKeyHistoryPostQuantum
		outcome     string
	}{
		{postQuantum: nil, outcome: PlatformAuthOutcomeUnavailable},
		{postQuantum: signer.attest(t, otherHead, true), outcome: protocol.PlatformAuthReasonSignature},
		{postQuantum: signer.attest(t, shorter, true), outcome: protocol.PlatformAuthReasonSignature},
		{postQuantum: unpinned.attest(t, goldenClientKeyHistoryAttestation(t), true), outcome: protocol.PlatformAuthReasonUnpinnedRoot},
	} {
		policy := newPlatformAuthTestPolicy(t, root, nil)
		store := newTestPeerClientKeyPinStore()
		sess, done := newTestKeyHistoryPostQuantumSession(t, store, policy)

		armKeyHistoryGate(sess)
		sess.applyPeerClientKeyHistoryResult(goldenHeadPublicKey(t), &GetClientKeyHistoryResult{
			History:     goldenClientKeyHistory(),
			PostQuantum: c.postQuantum,
		})

		if got := keyHistoryState(sess); got != clientKeyHistoryVerified {
			t.Errorf("%s: state = %s, want verified (log mode)", c.outcome, got)
		}
		if count := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, c.outcome); count != 1 {
			t.Errorf("history_%s = %d (%v)", c.outcome, count, policy.Stats().Outcomes)
		}
		if store.setPinCalls != 1 {
			t.Errorf("%s: pin writes = %d, want 1", c.outcome, store.setPinCalls)
		}
		done()
	}
}

// With the history's release gate set, a PQ-on session rejects a peer whose
// history's head has no verified attestation, and still verifies one whose
// head has.
func TestSignedIdentityPostQuantumRefusesFromRelease(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	settings := DefaultPlatformAuthSettings()
	settings.KeyHistoryRefuseFromRelease = "2026.12.9"
	policy := newPlatformAuthTestPolicy(t, root, settings)

	store := newTestPeerClientKeyPinStore()
	sess, done := newTestKeyHistoryPostQuantumSession(t, store, policy)
	defer done()
	armKeyHistoryGate(sess)
	sess.applyPeerClientKeyHistoryResult(goldenHeadPublicKey(t), &GetClientKeyHistoryResult{
		History: goldenClientKeyHistory(),
	})
	if got := keyHistoryState(sess); got != clientKeyHistoryRejected {
		t.Fatalf("state = %s, want rejected", got)
	}
	if store.setPinCalls != 0 {
		t.Fatal("a refused resolution wrote a pin")
	}

	next, doneNext := newTestKeyHistoryPostQuantumSession(t, store, policy)
	defer doneNext()
	armKeyHistoryGate(next)
	next.applyPeerClientKeyHistoryResult(goldenHeadPublicKey(t), &GetClientKeyHistoryResult{
		History:     goldenClientKeyHistory(),
		PostQuantum: signer.attest(t, goldenClientKeyHistoryAttestation(t), true),
	})
	if got := keyHistoryState(next); got != clientKeyHistoryVerified {
		t.Fatalf("state = %s, want verified", got)
	}
}

// A PQ-off client checks no attestation: its policy counts nothing, even with
// the gate set, and the session goes on as before.
func TestSignedIdentityPostQuantumOffChecksNothing(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	settings := DefaultPlatformAuthSettings()
	settings.KeyHistoryRefuseFromRelease = "2026.12.9"
	policy := newPlatformAuthTestPolicy(t, root, settings)
	policy.SetPostQuantum(false)

	store := newTestPeerClientKeyPinStore()
	sess, done := newTestKeyHistoryPostQuantumSession(t, store, policy)
	defer done()
	armKeyHistoryGate(sess)
	sess.applyPeerClientKeyHistoryResult(goldenHeadPublicKey(t), &GetClientKeyHistoryResult{
		History: goldenClientKeyHistory(),
	})
	if got := keyHistoryState(sess); got != clientKeyHistoryVerified {
		t.Fatalf("state = %s, want verified", got)
	}
	if outcomes := policy.Stats().Outcomes; len(outcomes) != 0 {
		t.Fatalf("a PQ-off client counted %v", outcomes)
	}
}

// A session that is not Required (post quantum off) never resolves a history,
// so it neither fetches nor checks one, whichever fetcher it was given.
func TestSignedIdentityResultFetcherNotGatedUnderOpportunistic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.NewPeerClientKeyHistoryResultFetcher = func(peerId Id) func(context.Context) (*GetClientKeyHistoryResult, error) {
		return func(ctx context.Context) (*GetClientKeyHistoryResult, error) {
			t.Error("an opportunistic session fetched a history")
			return nil, nil
		}
	}
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	keyManager, err := NewClientKeyManager(ctx, client)
	if err != nil {
		t.Fatalf("NewClientKeyManager: %s", err)
	}
	manager := NewEncryptionSessionManager(ctx, client, keyManager, settings.EncryptionSettings)
	sess := newPeerEncryptionSession(
		ctx, manager, client, NewId(), sequenceTlsRoleClient,
		settings.EncryptionSettings, manager.ClientTlsConfig(), false,
	)
	sess.stateLock.Lock()
	required := sess.keyHistoryRequiredWithLock()
	sess.stateLock.Unlock()
	if required {
		t.Fatal("signed-identity gate armed under Opportunistic")
	}
	sess.resolvePeerClientKeyHistory(goldenHeadPublicKey(t))
}

// A pin store whose first admission loses to another resolver, which moves
// the snapshot, so the resolution verifies the history a second time.
type conflictOncePeerClientKeyPinStore struct {
	*testPeerClientKeyPinStore
	conflicted bool
}

func (self *conflictOncePeerClientKeyPinStore) CompareAndSwapPeerClientKeyPin(peerId Id, previous ClientKeyPinSnapshot, next *ClientKeyPin) (bool, error) {
	if !self.conflicted {
		self.conflicted = true
		self.SetSignedHistorySeen()
		return false, nil
	}
	return self.testPeerClientKeyPinStore.CompareAndSwapPeerClientKeyPin(peerId, previous, next)
}

// The attestation is checked and counted once per resolution, however many
// admission attempts the resolution takes.
func TestSignedIdentityPostQuantumCountedOncePerResolution(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	store := &conflictOncePeerClientKeyPinStore{testPeerClientKeyPinStore: newTestPeerClientKeyPinStore()}
	sess, done := newTestKeyHistoryPostQuantumSession(t, store, policy)
	defer done()

	armKeyHistoryGate(sess)
	sess.applyPeerClientKeyHistoryResult(goldenHeadPublicKey(t), &GetClientKeyHistoryResult{
		History:     goldenClientKeyHistory(),
		PostQuantum: signer.attest(t, goldenClientKeyHistoryAttestation(t), true),
	})
	if !store.conflicted {
		t.Fatal("the admission never conflicted")
	}
	if got := keyHistoryState(sess); got != clientKeyHistoryVerified {
		t.Fatalf("state = %s, want verified", got)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, PlatformAuthOutcomeVerified); count != 1 {
		t.Fatalf("history_verified = %d, want 1 (%v)", count, policy.Stats().Outcomes)
	}
}

// Through the session's worker: the result fetcher's answer is resolved with
// its attestation, which is counted.
func TestSignedIdentityResultFetcherAttestationIsChecked(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	attestation := signer.attest(t, goldenClientKeyHistoryAttestation(t), true)
	store := newTestPeerClientKeyPinStore()
	sess, done := newTestKeyHistorySession(t, store, nil, func(settings *EncryptionSettings) {
		settings.PlatformAuthPolicy = policy
		settings.NewPeerClientKeyHistoryResultFetcher = func(peerId Id) func(context.Context) (*GetClientKeyHistoryResult, error) {
			return func(ctx context.Context) (*GetClientKeyHistoryResult, error) {
				return &GetClientKeyHistoryResult{
					History:     goldenClientKeyHistory(),
					PostQuantum: attestation,
				}, nil
			}
		}
	})
	defer done()

	armKeyHistoryGate(sess)
	sess.resolvePeerClientKeyHistory(goldenHeadPublicKey(t))
	deadline := time.Now().Add(5 * time.Second)
	for keyHistoryState(sess) == clientKeyHistoryPending && time.Now().Before(deadline) {
		select {
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := keyHistoryState(sess); got != clientKeyHistoryVerified {
		t.Fatalf("state = %s, want verified", got)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, PlatformAuthOutcomeVerified); count != 1 {
		t.Fatalf("history_verified = %d (%v)", count, policy.Stats().Outcomes)
	}
}

// Post-quantum peer identity in the seal (PQ-IDENTITY.md): the downgrade rule,
// strict mode, replays, rekeys, the listing reads and their cache.
package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

const postQuantumIdentityTestKind = protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87

// A peer's synthetic identity: its Ed25519 key, and the post-quantum key
// derived from the same seed, with the hash the platform would list.
type postQuantumIdentityTestPeer struct {
	id                    Id
	ed25519PrivateKey     ed25519.PrivateKey
	postQuantumPrivateKey *mldsa.PrivateKey
	hash                  [32]byte
}

func newPostQuantumIdentityTestPeer(t *testing.T, seedByte byte) *postQuantumIdentityTestPeer {
	t.Helper()
	seed := bytes.Repeat([]byte{seedByte}, ed25519.SeedSize)
	postQuantumPrivateKey, err := protocol.NewClientPostQuantumPrivateKey(postQuantumIdentityTestKind, seed)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := protocol.ClientPostQuantumKeyHash(postQuantumIdentityTestKind, postQuantumPrivateKey.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return &postQuantumIdentityTestPeer{
		id:                    NewId(),
		ed25519PrivateKey:     ed25519.NewKeyFromSeed(seed),
		postQuantumPrivateKey: postQuantumPrivateKey,
		hash:                  hash,
	}
}

func (self *postQuantumIdentityTestPeer) publicKey() ed25519.PublicKey {
	return self.ed25519PrivateKey.Public().(ed25519.PublicKey)
}

// The platform's listing of this peer: with its post-quantum hash, or without.
func (self *postQuantumIdentityTestPeer) listing(listed bool) *PeerClientKeyListing {
	listing := &PeerClientKeyListing{PublicKey: bytes.Clone(self.publicKey())}
	if listed {
		listing.PostQuantumKey = &PeerClientPostQuantumKeyListing{
			Kind:     postQuantumIdentityTestKind,
			KindName: "ml-dsa-87",
			Hash:     self.hash,
		}
	}
	return listing
}

// The peer's post-quantum proof for one epoch, signed in the peer's role.
func (self *postQuantumIdentityTestPeer) proof(t *testing.T, sess *peerEncryptionSession, epochId Id, exporter []byte) *protocol.PostQuantumIdentityProof {
	t.Helper()
	proof, err := protocol.NewPostQuantumIdentityProof(
		postQuantumIdentityTestKind,
		self.postQuantumPrivateKey,
		sess.role.complement().toProtobuf(),
		[16]byte(self.id),
		[16]byte(sess.client.ClientId()),
		[16]byte(epochId),
		exporter,
	)
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

// The listing fetcher a test answers call by call.
type postQuantumIdentityTestListingReply struct {
	listing *PeerClientKeyListing
	err     error
}

type postQuantumIdentityTestFetcher struct {
	calls chan chan postQuantumIdentityTestListingReply
}

func newPostQuantumIdentityTestFetcher() *postQuantumIdentityTestFetcher {
	return &postQuantumIdentityTestFetcher{calls: make(chan chan postQuantumIdentityTestListingReply)}
}

func (self *postQuantumIdentityTestFetcher) factory(Id) func(context.Context) (*PeerClientKeyListing, error) {
	return func(ctx context.Context) (*PeerClientKeyListing, error) {
		reply := make(chan postQuantumIdentityTestListingReply)
		select {
		case self.calls <- reply:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case r := <-reply:
			return r.listing, r.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Waits for the session's next read and answers it.
func (self *postQuantumIdentityTestFetcher) answer(t *testing.T, listing *PeerClientKeyListing, err error) {
	t.Helper()
	select {
	case reply := <-self.calls:
		reply <- postQuantumIdentityTestListingReply{listing: listing, err: err}
	case <-time.After(10 * time.Second):
		t.Fatal("the session never read the listing")
	}
}

// A session in the TLS-server role with a completed handshake injected, as in
// newTestSessionForIdentityProof, and a named epoch. configure adjusts the
// encryption settings before the session is made.
func newPostQuantumIdentityTestSession(t *testing.T, configure func(*EncryptionSettings)) (*peerEncryptionSession, *postQuantumIdentityTestPeer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeRequired
	settings.EncryptionSettings.PeerClientKeyListingRetryInterval = time.Millisecond
	settings.EncryptionSettings.PeerClientKeyListingRetryMaxInterval = time.Millisecond
	if configure != nil {
		configure(settings.EncryptionSettings)
	}
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	keyManager, err := NewClientKeyManager(ctx, client)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	manager := NewEncryptionSessionManager(ctx, client, keyManager, settings.EncryptionSettings)
	peer := newPostQuantumIdentityTestPeer(t, 0x51)
	sess := newPeerEncryptionSession(ctx, manager, client, peer.id, sequenceTlsRoleServer, settings.EncryptionSettings, manager.ServerTlsConfig(), false)
	// held, as a sequence holds it, so a final outcome does not reap it
	sess.retain()
	injectPostQuantumIdentityTestEpoch(sess, NewId(), bytes.Repeat([]byte{0x61}, sequenceTlsIdentityProofLength))
	t.Cleanup(func() {
		client.Cancel()
		cancel()
	})
	return sess, peer
}

// Installs a fresh in-flight epoch with a completed handshake as the current
// one, keeping any established epoch serving, as a rekey does. The session is
// the responder, whose epoch holds an attempt's name only once it answered
// that attempt's ClientHello (deliverAttemptHandshake), and takes only that
// attempt's proof, so the epoch has answered it.
func injectPostQuantumIdentityTestEpoch(sess *peerEncryptionSession, epochId Id, exporter []byte) *tlsHandshakeEpoch {
	epochCtx, epochCancel := context.WithCancel(sess.ctx)
	e := &tlsHandshakeEpoch{
		ctx:                 epochCtx,
		cancel:              epochCancel,
		epochId:             epochId,
		handshakeDone:       make(chan struct{}),
		establishmentDone:   make(chan struct{}),
		tlsExporter:         bytes.Clone(exporter),
		derivedTlsCipher:    &sequenceCipher{},
		clientHelloAnswered: true,
	}
	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	sess.epoch = e
	return e
}

// Seeds the session's listing so verification decides at once.
func setPostQuantumIdentityTestListing(sess *peerEncryptionSession, listing *PeerClientKeyListing) {
	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	sess.peerClientKeyListing = listing
}

// A fetcher that fails the test if a session reads through it.
func unexpectedPostQuantumIdentityTestFetcher(t *testing.T) func(Id) func(context.Context) (*PeerClientKeyListing, error) {
	return func(Id) func(context.Context) (*PeerClientKeyListing, error) {
		return func(context.Context) (*PeerClientKeyListing, error) {
			t.Error("unexpected listing read")
			return nil, errors.New("unexpected")
		}
	}
}

func epochOutcome(sess *peerEncryptionSession, e *tlsHandshakeEpoch) (verified bool, failed bool, terminal bool, mode PeerIdentityMode, reason string) {
	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	return e.peerIdentityVerified, e.identityFailed, e.identityFailedTerminal, e.identityMode, sess.lastEstablishFailureReason
}

// The root cause: a Required session sealed on the Ed25519 proof alone, so
// whoever could forge Ed25519 could answer for a peer. A peer the platform
// lists with a post-quantum key must now also prove it; an Ed25519-only proof
// fails the epoch closed, and the cipher stays withheld.
func TestPostQuantumIdentityListedPeerEd25519OnlyProofFails(t *testing.T) {
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
	})
	e := sess.currentEpoch()
	setPostQuantumIdentityTestListing(sess, peer.listing(true))
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofForEpoch(ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter), e.epochId)

	verified, failed, terminal, _, reason := epochOutcome(sess, e)
	if verified || !failed || !terminal {
		t.Fatalf("verified=%t failed=%t terminal=%t", verified, failed, terminal)
	}
	AssertEqual(t, "post-quantum identity proof missing", reason)
	AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())
	AssertEqual(t, uint64(1), sess.manager.PeerIdentityModeStats().PostQuantumFailedCount)
	// the peer may have gone back to an older release: the next epoch reads
	// a fresh listing
	sess.stateLock.Lock()
	listing := sess.peerClientKeyListing
	sess.stateLock.Unlock()
	AssertEqual(t, (*PeerClientKeyListing)(nil), listing)
}

// A valid hybrid proof seals, and the session reports how.
func TestPostQuantumIdentityHybridProofSeals(t *testing.T) {
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
	})
	e := sess.currentEpoch()
	setPostQuantumIdentityTestListing(sess, peer.listing(true))
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofControlForEpoch(
		ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
		peer.proof(t, sess, e.epochId, e.tlsExporter),
		e.epochId,
	)

	verified, failed, _, mode, _ := epochOutcome(sess, e)
	if !verified || failed {
		t.Fatalf("verified=%t failed=%t", verified, failed)
	}
	AssertEqual(t, PeerIdentityModeHybrid, mode)
	if sess.Cipher() == nil {
		t.Fatal("cipher withheld after a valid hybrid proof")
	}
	sealed, _, _, stateMode, _ := sess.encryptionStateSnapshot()
	AssertEqual(t, true, sealed)
	AssertEqual(t, PeerIdentityModeHybrid, stateMode)
	identity, ok := sess.verifiedPeerIdentityDetail()
	if !ok || identity.IdentityMode != PeerIdentityModeHybrid || !bytes.Equal(identity.PostQuantumKeyHash, peer.hash[:]) {
		t.Fatalf("identity %+v", identity)
	}
	AssertEqual(t, PeerIdentityModeStats{HybridCount: 1}, sess.manager.PeerIdentityModeStats())
}

// A peer the platform lists without a post-quantum key seals classically,
// unless strict mode demands a post-quantum identity from every peer. A proof
// the peer shows anyway is not trusted without a listing.
func TestPostQuantumIdentityUnlistedPeerClassicalUnlessStrict(t *testing.T) {
	for _, strict := range []bool{false, true} {
		sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
			settings.RequirePostQuantumIdentity = strict
			settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
		})
		e := sess.currentEpoch()
		setPostQuantumIdentityTestListing(sess, peer.listing(false))
		sess.SetPeerClientPublicKey(peer.publicKey())
		sess.receivePeerIdentityProofControlForEpoch(
			ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
			peer.proof(t, sess, e.epochId, e.tlsExporter),
			e.epochId,
		)
		verified, failed, terminal, mode, reason := epochOutcome(sess, e)
		if strict {
			if verified || !failed || !terminal {
				t.Fatalf("strict: verified=%t failed=%t terminal=%t", verified, failed, terminal)
			}
			AssertEqual(t, "peer lists no post-quantum identity key", reason)
			AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())
		} else {
			if !verified || failed {
				t.Fatalf("not strict: verified=%t failed=%t", verified, failed)
			}
			AssertEqual(t, PeerIdentityModeClassical, mode)
			if sess.Cipher() == nil {
				t.Fatal("cipher withheld from an unlisted peer outside strict mode")
			}
		}
	}
}

// A session with no listing fetcher reads every peer as unlisted: classical
// outside strict mode, refused in it.
func TestPostQuantumIdentityWithoutListingFetcher(t *testing.T) {
	for _, strict := range []bool{false, true} {
		sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
			settings.RequirePostQuantumIdentity = strict
		})
		e := sess.currentEpoch()
		sess.SetPeerClientPublicKey(peer.publicKey())
		sess.receivePeerIdentityProofForEpoch(ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter), e.epochId)
		verified, failed, _, mode, _ := epochOutcome(sess, e)
		if strict == verified || strict != failed {
			t.Fatalf("strict=%t: verified=%t failed=%t", strict, verified, failed)
		}
		if !strict {
			AssertEqual(t, PeerIdentityModeClassical, mode)
		}
	}
}

// A post-quantum key other than the listed one fails, even with a valid
// signature of its own: the listing, not the peer, names the key.
func TestPostQuantumIdentityKeyDifferingFromListedHashFails(t *testing.T) {
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
	})
	e := sess.currentEpoch()
	setPostQuantumIdentityTestListing(sess, peer.listing(true))
	impostor := newPostQuantumIdentityTestPeer(t, 0x52)
	impostor.id = peer.id
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofControlForEpoch(
		ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
		impostor.proof(t, sess, e.epochId, e.tlsExporter),
		e.epochId,
	)
	verified, failed, terminal, _, reason := epochOutcome(sess, e)
	if verified || !failed || !terminal {
		t.Fatalf("verified=%t failed=%t terminal=%t", verified, failed, terminal)
	}
	AssertEqual(t, "post-quantum identity key differs from the listed key", reason)
	AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())
}

// A listed key of a kind this build cannot check fails closed: it is still a
// listed key, and sealing on Ed25519 alone would be the downgrade.
func TestPostQuantumIdentityUnknownListedKindFails(t *testing.T) {
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
	})
	e := sess.currentEpoch()
	listing := peer.listing(true)
	listing.PostQuantumKey.Kind = protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyNone
	listing.PostQuantumKey.KindName = "a-later-kind"
	setPostQuantumIdentityTestListing(sess, listing)
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofControlForEpoch(
		ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
		peer.proof(t, sess, e.epochId, e.tlsExporter),
		e.epochId,
	)
	verified, failed, _, _, reason := epochOutcome(sess, e)
	if verified || !failed {
		t.Fatalf("verified=%t failed=%t", verified, failed)
	}
	AssertEqual(t, `listed post-quantum identity key kind "a-later-kind" is unknown`, reason)
}

// An attacker who forges Ed25519 signs this session's exporter with Ed25519,
// but can only replay a post-quantum proof the peer made for another session:
// another exporter, or the same exporter under another epoch. Both fail.
func TestPostQuantumIdentityProofReplayedOntoAnotherExporterOrEpochFails(t *testing.T) {
	cases := map[string]func(e *tlsHandshakeEpoch) (Id, []byte){
		"another exporter": func(e *tlsHandshakeEpoch) (Id, []byte) {
			return e.epochId, bytes.Repeat([]byte{0x62}, sequenceTlsIdentityProofLength)
		},
		"another epoch": func(e *tlsHandshakeEpoch) (Id, []byte) {
			return NewId(), e.tlsExporter
		},
		"an unnamed epoch": func(e *tlsHandshakeEpoch) (Id, []byte) {
			return Id{}, e.tlsExporter
		},
	}
	for name, replayed := range cases {
		sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
			settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
		})
		e := sess.currentEpoch()
		setPostQuantumIdentityTestListing(sess, peer.listing(true))
		sess.SetPeerClientPublicKey(peer.publicKey())
		replayEpochId, replayExporter := replayed(e)
		sess.receivePeerIdentityProofControlForEpoch(
			ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
			peer.proof(t, sess, replayEpochId, replayExporter),
			e.epochId,
		)
		verified, failed, terminal, _, reason := epochOutcome(sess, e)
		if verified || !failed || !terminal {
			t.Fatalf("%s: verified=%t failed=%t terminal=%t", name, verified, failed, terminal)
		}
		AssertEqual(t, "post-quantum identity proof verification failed", reason)
		AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())
	}
}

// Every rekey epoch carries and checks its own proof. A rekey whose proof is
// the previous epoch's replayed fails and leaves the established epoch
// serving; the next rekey with its own proof seals hybrid again, reusing the
// verified key.
func TestPostQuantumIdentityRekeyEpochsCarryAndCheckTheProof(t *testing.T) {
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
	})
	first := sess.currentEpoch()
	setPostQuantumIdentityTestListing(sess, peer.listing(true))
	sess.SetPeerClientPublicKey(peer.publicKey())
	firstProof := peer.proof(t, sess, first.epochId, first.tlsExporter)
	sess.receivePeerIdentityProofControlForEpoch(ed25519.Sign(peer.ed25519PrivateKey, first.tlsExporter), firstProof, first.epochId)
	if verified, _, _, mode, _ := epochOutcome(sess, first); !verified || mode != PeerIdentityModeHybrid {
		t.Fatalf("first epoch verified=%t mode=%s", verified, mode)
	}
	firstCipher := sess.Cipher()
	sess.stateLock.Lock()
	verifiedKey := sess.verifiedPeerPostQuantumKey
	sess.stateLock.Unlock()

	replayed := injectPostQuantumIdentityTestEpoch(sess, NewId(), bytes.Repeat([]byte{0x63}, sequenceTlsIdentityProofLength))
	sess.receivePeerIdentityProofControlForEpoch(ed25519.Sign(peer.ed25519PrivateKey, replayed.tlsExporter), firstProof, replayed.epochId)
	if verified, failed, _, _, reason := epochOutcome(sess, replayed); verified || !failed {
		t.Fatalf("replayed rekey verified=%t failed=%t (%s)", verified, failed, reason)
	}
	if sess.Cipher() != firstCipher {
		t.Fatal("a failed rekey replaced the established cipher")
	}

	rekey := injectPostQuantumIdentityTestEpoch(sess, NewId(), bytes.Repeat([]byte{0x64}, sequenceTlsIdentityProofLength))
	rekey.derivedTlsCipher = &sequenceCipher{}
	sess.receivePeerIdentityProofControlForEpoch(
		ed25519.Sign(peer.ed25519PrivateKey, rekey.tlsExporter),
		peer.proof(t, sess, rekey.epochId, rekey.tlsExporter),
		rekey.epochId,
	)
	if verified, _, _, mode, _ := epochOutcome(sess, rekey); !verified || mode != PeerIdentityModeHybrid {
		t.Fatalf("rekey verified=%t mode=%s", verified, mode)
	}
	sess.stateLock.Lock()
	established := sess.establishedEpoch
	sess.stateLock.Unlock()
	if established != rekey {
		t.Fatal("the verified rekey did not become the established epoch")
	}
	// a responder that holds a prior epoch seals under it until the peer is
	// seen sealing under the rekey (sealingEpochWithLock)
	if sess.Cipher() != firstCipher {
		t.Fatal("the responder sealed under the rekey before the peer did")
	}
	sess.observePeerSealed(rekey.derivedTlsCipher)
	if sess.Cipher() != rekey.derivedTlsCipher {
		t.Fatal("the rekey did not seal once the peer sealed under it")
	}
	sess.stateLock.Lock()
	reused := sess.verifiedPeerPostQuantumKey == verifiedKey
	sess.stateLock.Unlock()
	if !reused {
		t.Fatal("the rekey parsed the listed key again instead of reusing it")
	}
	AssertEqual(t, PeerIdentityModeStats{HybridCount: 2, PostQuantumFailedCount: 1}, sess.manager.PeerIdentityModeStats())
}

// No listing means no seal, never a classical one: a read error is retried
// while the epoch establishes, and the epoch seals once the listing answers.
func TestPostQuantumIdentityWaitsForTheListing(t *testing.T) {
	fetcher := newPostQuantumIdentityTestFetcher()
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = fetcher.factory
	})
	e := sess.currentEpoch()
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofControlForEpoch(
		ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
		peer.proof(t, sess, e.epochId, e.tlsExporter),
		e.epochId,
	)
	fetcher.answer(t, nil, errors.New("api unavailable"))
	// the retry is the reader's next call; until it is answered the proof waits
	if verified, failed, _, _, _ := epochOutcome(sess, e); verified || failed {
		t.Fatalf("decided without a listing: verified=%t failed=%t", verified, failed)
	}
	AssertEqual(t, (*sequenceCipher)(nil), sess.Cipher())
	fetcher.answer(t, peer.listing(true), nil)
	select {
	case <-e.establishmentDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the epoch did not establish once the listing answered")
	}
	if verified, _, _, mode, _ := epochOutcome(sess, e); !verified || mode != PeerIdentityModeHybrid {
		t.Fatalf("verified=%t mode=%s", verified, mode)
	}
}

// A listing for another Ed25519 key says nothing about the committed one: the
// proof waits, and the session reads again until the listing names its key.
func TestPostQuantumIdentityListingForAnotherKeyWaits(t *testing.T) {
	fetcher := newPostQuantumIdentityTestFetcher()
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = fetcher.factory
	})
	e := sess.currentEpoch()
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofForEpoch(ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter), e.epochId)
	rotated := newPostQuantumIdentityTestPeer(t, 0x53)
	// an unlisted answer for another key must not seal classically
	fetcher.answer(t, rotated.listing(false), nil)
	if verified, failed, _, _, _ := epochOutcome(sess, e); verified || failed {
		t.Fatalf("decided on another key's listing: verified=%t failed=%t", verified, failed)
	}
	fetcher.answer(t, peer.listing(true), nil)
	select {
	case <-e.establishmentDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the epoch did not decide once the listing named its key")
	}
	verified, failed, _, _, reason := epochOutcome(sess, e)
	if verified || !failed {
		t.Fatalf("verified=%t failed=%t", verified, failed)
	}
	AssertEqual(t, "post-quantum identity proof missing", reason)
}

// Another session with the peer read the listing that names its key, after this
// one read one from before the peer had published it. The proof is decided by
// that answer as it arrives: the session makes no read of its own then, so none
// would come back to the proof.
func TestPostQuantumIdentityListingReadByAnotherSessionDecides(t *testing.T) {
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
	})
	setPostQuantumIdentityTestListing(sess, &PeerClientKeyListing{})
	sess.manager.peerClientKeyListings.put(
		peer.id,
		peer.listing(true),
		time.Now(),
		sess.settings.PeerClientKeyListingCacheTtl,
		sess.settings.PeerClientKeyListingCacheMaxCount,
	)
	e := sess.currentEpoch()
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofControlForEpoch(
		ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
		peer.proof(t, sess, e.epochId, e.tlsExporter),
		e.epochId,
	)
	if verified, failed, _, mode, reason := epochOutcome(sess, e); !verified || mode != PeerIdentityModeHybrid {
		t.Fatalf("verified=%t failed=%t mode=%s reason=%q", verified, failed, mode, reason)
	}
}

// Opportunistic sessions behave as before: they never ask for a post-quantum
// proof, never read a listing, keep no post-quantum proof, and seal on
// Ed25519.
func TestPostQuantumIdentityOpportunisticUnchanged(t *testing.T) {
	sess, peer := newPostQuantumIdentityTestSession(t, func(settings *EncryptionSettings) {
		settings.Mode = EncryptionModeOpportunistic
		settings.RequirePostQuantumIdentity = true
		settings.NewPeerClientKeyListingFetcher = unexpectedPostQuantumIdentityTestFetcher(t)
	})
	ec := &protocol.EncryptedControl{}
	sess.stampPostQuantumIdentityRequest(ec)
	AssertEqual(t, false, ec.PostQuantumIdentityRequested)

	e := sess.currentEpoch()
	sess.SetPeerClientPublicKey(peer.publicKey())
	sess.receivePeerIdentityProofControlForEpoch(
		ed25519.Sign(peer.ed25519PrivateKey, e.tlsExporter),
		peer.proof(t, sess, e.epochId, bytes.Repeat([]byte{0x65}, sequenceTlsIdentityProofLength)),
		e.epochId,
	)
	verified, failed, _, mode, _ := epochOutcome(sess, e)
	if !verified || failed {
		t.Fatalf("verified=%t failed=%t", verified, failed)
	}
	AssertEqual(t, PeerIdentityModeClassical, mode)
	sess.stateLock.Lock()
	kept := e.pendingPeerPostQuantumIdentityProof
	sess.stateLock.Unlock()
	AssertEqual(t, (*protocol.PostQuantumIdentityProof)(nil), kept)
}

// A Required session asks on every control it sends. A peer attaches its
// post-quantum proof only when asked, signs it once per epoch, and the proof
// verifies from the asking side's view.
func TestPostQuantumIdentityProofAttachedOnlyWhenAsked(t *testing.T) {
	sess, _ := newPostQuantumIdentityTestSession(t, nil)
	asking := &protocol.EncryptedControl{}
	sess.stampPostQuantumIdentityRequest(asking)
	AssertEqual(t, true, asking.PostQuantumIdentityRequested)

	e := sess.currentEpoch()
	unasked := &protocol.EncryptedControl{}
	sess.attachPostQuantumIdentityProof(e, unasked)
	AssertEqual(t, (*protocol.PostQuantumIdentityProof)(nil), unasked.PostQuantumIdentityProof)

	sess.observePostQuantumIdentityRequest(&protocol.EncryptedControl{PostQuantumIdentityRequested: true})
	first := &protocol.EncryptedControl{}
	sess.attachPostQuantumIdentityProof(e, first)
	resend := &protocol.EncryptedControl{}
	sess.attachPostQuantumIdentityProof(e, resend)
	proof := first.PostQuantumIdentityProof
	if proof == nil || resend.PostQuantumIdentityProof == nil {
		t.Fatal("no post-quantum proof attached after the request")
	}
	if !bytes.Equal(proof.Signature, resend.PostQuantumIdentityProof.Signature) {
		t.Fatal("a resend signed the epoch again")
	}

	keyManager := sess.manager.clientKeyManager
	_, binding, publicKey, err := keyManager.postQuantumKeys()
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.VerifyClientPostQuantumKey([16]byte(sess.client.ClientId()), publicKey, binding); err != nil {
		t.Fatal(err)
	}
	listed, err := protocol.VerifyClientPostQuantumKeyListing(binding.Kind, mustClientPostQuantumKeyHash(t, binding), proof.Kind, proof.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := listed.VerifyIdentityProof(proof, sess.role.toProtobuf(), [16]byte(sess.client.ClientId()), [16]byte(sess.peerId), [16]byte(e.epochId), e.tlsExporter); err != nil {
		t.Fatal(err)
	}
}

func mustClientPostQuantumKeyHash(t *testing.T, key *protocol.ClientPostQuantumKey) [32]byte {
	t.Helper()
	hash, err := protocol.ClientPostQuantumKeyHash(key.Kind, key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

// The ClientKey publication carries the post-quantum binding for the published
// key while sessions are on, never when skipped or with sessions off, and a
// rotation publishes the new key's binding.
func TestClientKeyPublicationCarriesThePostQuantumKey(t *testing.T) {
	newKeyManager := func(mode EncryptionMode, skip bool) *ClientKeyManager {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = mode
		settings.SkipPostQuantumKeyPublication = skip
		settings.ClientKeySeed = bytes.Repeat([]byte{0x71}, ed25519.SeedSize)
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		t.Cleanup(client.Cancel)
		keyManager, err := NewClientKeyManager(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		return keyManager
	}

	keyManager := newKeyManager(EncryptionModeOpportunistic, false)
	message := keyManager.clientKeyMessage(keyManager.PublicKey())
	if err := protocol.VerifyClientPostQuantumKey([16]byte(keyManager.client.ClientId()), message.PublicKey, message.PostQuantumKey); err != nil {
		t.Fatal(err)
	}
	if err := keyManager.SetSeed(bytes.Repeat([]byte{0x72}, ed25519.SeedSize)); err != nil {
		t.Fatal(err)
	}
	rotated := keyManager.clientKeyMessage(keyManager.PublicKey())
	if err := protocol.VerifyClientPostQuantumKey([16]byte(keyManager.client.ClientId()), rotated.PublicKey, rotated.PostQuantumKey); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(rotated.PostQuantumKey.PublicKey, message.PostQuantumKey.PublicKey) {
		t.Fatal("the rotation kept the old post-quantum key")
	}
	// a publication of a key a rotation has replaced carries none
	stale := keyManager.clientKeyMessage(message.PublicKey)
	AssertEqual(t, (*protocol.ClientPostQuantumKey)(nil), stale.PostQuantumKey)

	for _, c := range []struct {
		mode EncryptionMode
		skip bool
	}{
		{mode: EncryptionModeRequired, skip: true},
		{mode: EncryptionModeOff, skip: false},
	} {
		keyManager := newKeyManager(c.mode, c.skip)
		message := keyManager.clientKeyMessage(keyManager.PublicKey())
		AssertEqual(t, (*protocol.ClientPostQuantumKey)(nil), message.PostQuantumKey)
	}
}

// The key lookup answer as the platform encodes it.
func TestNewPeerClientKeyListingReadsTheLookupAnswer(t *testing.T) {
	peer := newPostQuantumIdentityTestPeer(t, 0x54)
	encoded, err := json.Marshal(map[string]any{
		"public_key": peer.publicKey(),
		"post_quantum_key": map[string]any{
			"kind": "ml-dsa-87",
			"hash": peer.hash[:],
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var result GetClientKeyResult
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	listing, err := NewPeerClientKeyListing(&result)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(listing.PublicKey, peer.publicKey()) || listing.PostQuantumKey == nil ||
		listing.PostQuantumKey.Kind != postQuantumIdentityTestKind || listing.PostQuantumKey.Hash != peer.hash {
		t.Fatalf("listing %+v", listing)
	}

	// an older platform, or a client that published none
	var bare GetClientKeyResult
	if err := json.Unmarshal([]byte(`{"public_key":null}`), &bare); err != nil {
		t.Fatal(err)
	}
	listing, err = NewPeerClientKeyListing(&bare)
	if err != nil || listing.PostQuantumKey != nil || len(listing.PublicKey) != 0 {
		t.Fatalf("bare listing %+v %v", listing, err)
	}

	later := GetClientKeyResult{PublicKey: peer.publicKey(), PostQuantumKey: &GetClientPostQuantumKeyResult{Kind: "a-later-kind", Hash: peer.hash[:]}}
	listing, err = NewPeerClientKeyListing(&later)
	if err != nil || listing.PostQuantumKey.Kind != protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyNone || listing.PostQuantumKey.KindName != "a-later-kind" {
		t.Fatalf("later kind %+v %v", listing, err)
	}

	short := GetClientKeyResult{PublicKey: peer.publicKey(), PostQuantumKey: &GetClientPostQuantumKeyResult{Kind: "ml-dsa-87", Hash: peer.hash[:31]}}
	if _, err := NewPeerClientKeyListing(&short); err == nil {
		t.Fatal("a short hash read as a listing")
	}
}

// The manager's cache answers until its entries expire, and holds at most its
// bound, dropping the entry closest to expiring first.
func TestPeerClientKeyListingCacheBoundsAndExpires(t *testing.T) {
	var cache peerClientKeyListingCache
	now := time.Unix(1_800_000_000, 0)
	first, second, third := NewId(), NewId(), NewId()
	cache.put(first, &PeerClientKeyListing{PublicKey: []byte{1}}, now, time.Minute, 2)
	cache.put(second, &PeerClientKeyListing{PublicKey: []byte{2}}, now.Add(time.Second), time.Minute, 2)
	cache.put(third, &PeerClientKeyListing{PublicKey: []byte{3}}, now.Add(2*time.Second), time.Minute, 2)
	if cache.get(first, now.Add(3*time.Second)) != nil {
		t.Fatal("the bound kept the entry closest to expiring")
	}
	if cache.get(second, now.Add(3*time.Second)) == nil || cache.get(third, now.Add(3*time.Second)) == nil {
		t.Fatal("the bound dropped a newer entry")
	}
	if cache.get(second, now.Add(time.Second+time.Minute)) != nil {
		t.Fatal("an expired entry answered")
	}
	cache.remove(third)
	if cache.get(third, now.Add(3*time.Second)) != nil {
		t.Fatal("a removed entry answered")
	}
	cache.put(first, &PeerClientKeyListing{}, now, 0, 2)
	cache.put(first, &PeerClientKeyListing{}, now, time.Minute, 0)
	if cache.get(first, now) != nil {
		t.Fatal("a nonpositive ttl or bound kept an entry")
	}
}

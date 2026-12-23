package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/urnetwork/connect/v2026/protocol"
)

// ClientKeyManager owns the client's long-lived Ed25519 identity
// keypair. The public half is published once to the platform (via a
// `ClientKey` control message) and served back to other clients via an
// unauthenticated public-key lookup API. The private half stays in
// this process — it never leaves.
//
// The control goes through the client's out-of-band control when that is the
// platform api (`ApiOutOfBandControl`), whose response is the registration's
// outcome: a refused registration is sent again with backoff, and only an
// accepted one publishes the key (`Published`). The platform acknowledges an
// in-band control when it queues it, before the registration runs, so the
// in-band control is used only by a client with no api control, whose
// acknowledgment says the platform received the key, not that it registered
// it.
//
// `ClientSettings.SkipClientKeyPublication` keeps the public half local
// too, for a client whose key nothing reads. Any reader outranks it: a
// required registration, a close-report domain whose signed originals
// reference the registration, or per-peer sessions whose peers verify the
// cert signature and identity proof against it. The constructor then logs
// an error and publishes anyway, so a misapplied skip costs one
// registration rather than the reader's traffic or signatures.
//
// Trust model. The platform is not trusted to honestly distribute
// per-client public keys for new ClientIds. The expectation is that
// the (ClientId, public key) binding is registered at account creation
// and, from then on, any peer that wants to talk to this client
// fetches the binding through the lookup API rather than relying on
// values shipped inside contracts. With that binding in hand, the
// network operator can no longer substitute a per-peer TLS cert in a
// contract to mount a MITM: substituting the cert without also
// forging a signature under the (out-of-platform-control) client key
// produces a signature-verification failure on the sender side.
//
// Two uses for the key in the per-peer encryption flow:
//
//  1. Cert binding (Option 1 of the design). This client signs its
//     TLS-server cert chain with the client key. The signature is
//     published alongside the cert in `EncryptedKey` and propagated
//     into contracts as
//     `Contract.destination_client_key_signed_tls_certificate`. A
//     sender opening a session to us verifies the contract's cert
//     chain against this signature using our public client key (fetched
//     out-of-band), then verifies that the cert TLS presents during the
//     handshake matches a cert in the (now-validated) chain.
//
//  2. In-handshake identity proof (Option 4 of the design). After the
//     per-peer TLS handshake completes, each side derives 32 bytes of
//     keying material via `tls.ConnectionState.ExportKeyingMaterial`
//     under the label `urnetwork-sequence-identity-proof`, signs it
//     with its client key, and sends the signature to the peer in an
//     `EncryptedControl{IdentityProof, payload=signature}`. Each side
//     verifies the peer's signature against the peer's known public
//     client key. Only after the peer's signature has verified does
//     the AEAD cipher become observable from `Cipher()`. This binds
//     the actual session-key material to the long-lived identity:
//     even if cert distribution is fully compromised, an attacker who
//     terminates TLS to us on one leg and re-handshakes to the real
//     peer on the other gets two different exporters, and cannot
//     produce a signature over our exporter without our peer's
//     private key.
type ClientKeyManager struct {
	ctx    context.Context
	cancel context.CancelFunc
	client *Client

	privateKey ed25519.PrivateKey
	publicKey  ed25519.PublicKey
	// The published binding of the post-quantum identity key that belongs to
	// the current Ed25519 key (PQ-IDENTITY.md;
	// protocol/client_post_quantum_key.go). Made on first use, since most
	// window clients never need it, and cleared by a rotation. Guarded by
	// stateLock.
	postQuantumKey *protocol.ClientPostQuantumKey
	// The expanded post-quantum private key is not kept. It is 96 KiB, and it
	// signs only identity proofs, one per peer session epoch, while its 32-byte
	// seed derives from the Ed25519 seed the manager keeps anyway. A proof
	// derives it (about 2 ms, as long as the signature itself), and proofs
	// that overlap, as at connect when many sessions establish at once, share
	// one derivation; the last to finish drops it (postQuantumSigner).
	// Guarded by postQuantumSignerLock, which is never held with stateLock.
	postQuantumSignerLock sync.Mutex
	postQuantumSigner     *clientPostQuantumSigner
	// The constructor owns this value alongside the original close-report domain.
	historyDomainHash [32]byte
	// The settings' skip, unless the constructor found a reader of the key.
	skipPublication bool
	// The publications carry the post-quantum key: the client's encryption
	// sessions are on and its settings do not skip it. The zero value carries
	// none, so a manager built without the constructor keeps the legacy bytes.
	publishPostQuantumKey bool

	controlSync         *ControlSync
	registrationSync    *ControlSyncOob
	registrationUpdates *MonitorValue[clientKeyRegistrationGeneration]
	registrationReady   *MonitorValue[bool]
	// The processed registration's one publisher is running: from its start
	// until it finds the generation it completed still current, when it ends
	// (publishRegisteredClientKey). A rotation that finds it ended starts the
	// next one. Guarded by stateLock.
	registrationPublisherRunning bool
	// The native publication's processed path: set when the client requires
	// no processed registration and its out-of-band control is the platform
	// api. Nil sends the native publication in band (controlSync).
	publicationSync *ControlSyncOob

	// The native publication of a client that requires no processed
	// registration (Published). Each key the manager holds is a generation,
	// the constructor's 1 and each rotation the next. The acknowledgment of the
	// ClientKey control that carried a generation sets `published` while that
	// generation is still current, and a rotation clears it, so an
	// acknowledgment of a replaced key, or of the first key of an a-b-a
	// rotation, records nothing. Through publicationSync the acknowledgment
	// is the platform's accepted registration; in band it is the platform's
	// receipt. Guarded by stateLock.
	publicationGeneration uint64
	published             *MonitorValue[bool]

	stateLock sync.RWMutex
	closed    bool
	workers   *lifecycleAdmission
	// Nil test barriers expose SetSeed admission and manager join entry.
	beforePublisherAdmissionLockForTest func()
	beforeCloseWaitForTest              func()
}

// NewClientKeyManager constructs the manager and seeds (or generates)
// the client's long-lived Ed25519 identity keypair. When
// `client.settings.ClientKeySeed` is set to a valid 32-byte seed, the
// keypair is loaded from it (`ed25519.NewKeyFromSeed`); otherwise a
// fresh seed is generated. Callers can read the running seed back via
// `Seed()` to persist it across restarts.
func NewClientKeyManager(ctx context.Context, client *Client) (*ClientKeyManager, error) {
	skipPublication := client.settings.SkipClientKeyPublication
	if skipPublication {
		// each of these reads the published key, so skipping it would break
		// the reader rather than save a registration
		reader := ""
		switch {
		case client.settings.ClientKeyRegistrationRequired:
			reader = "processed registration is required"
		case client.settings.ContractManagerSettings != nil && client.settings.ContractManagerSettings.CloseReportDomainHash != ([32]byte{}):
			reader = "close reports are signed under a key history domain"
		case client.settings.EncryptionSettings != nil && client.settings.EncryptionSettings.Mode != EncryptionModeOff:
			reader = "per-peer sessions need peers to verify the published key"
		}
		if reader != "" {
			client.log.Errorf("[key]%s client key publication skip ignored: %s\n", client.ClientTag(), reader)
			skipPublication = false
		}
	}
	if client.settings.ClientKeyRegistrationRequired {
		control, ok := client.ClientOob().(*ApiOutOfBandControl)
		if !ok || control == nil || control.api == nil {
			return nil, errors.New("processed client key registration requires the actual ApiOutOfBandControl")
		}
	}
	var pub ed25519.PublicKey
	var priv ed25519.PrivateKey
	seed := client.settings.ClientKeySeed
	if len(seed) == ed25519.SeedSize {
		priv = ed25519.NewKeyFromSeed(seed)
		pub = priv.Public().(ed25519.PublicKey)
	} else {
		if 0 < len(seed) {
			// Caller supplied a seed of the wrong size — surface as
			// an explicit error rather than silently falling back to
			// fresh-generation, which would persist the wrong key on
			// the next save round-trip and likely break peer trust
			// silently.
			return nil, fmt.Errorf(
				"client key seed length %d (expected %d)",
				len(seed), ed25519.SeedSize,
			)
		}
		var err error
		pub, priv, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("generate client key: %w", err)
		}
	}
	managerCtx, cancel := context.WithCancel(ctx)
	m := &ClientKeyManager{
		ctx:         managerCtx,
		cancel:      cancel,
		client:      client,
		privateKey:  priv,
		publicKey:   pub,
		controlSync: NewControlSync(managerCtx, client, "client-key"),
		workers:     newLifecycleAdmission(),

		skipPublication: skipPublication,
		publishPostQuantumKey: !client.settings.SkipPostQuantumKeyPublication &&
			client.settings.EncryptionSettings != nil &&
			client.settings.EncryptionSettings.Mode != EncryptionModeOff,

		publicationGeneration: 1,
		published:             NewMonitorValue(false),
	}
	if client.settings.ContractManagerSettings != nil {
		m.historyDomainHash = client.settings.ContractManagerSettings.CloseReportDomainHash
	}
	if client.settings.ClientKeyRegistrationRequired {
		m.registrationSync = NewControlSyncOob(managerCtx, client, "client-key-registration")
		m.registrationUpdates = NewMonitorValue(clientKeyRegistrationGeneration{publicKey: [ed25519.PublicKeySize]byte(pub), generation: 1})
		m.registrationReady = NewMonitorValue(false)
	} else if control, ok := client.ClientOob().(*ApiOutOfBandControl); ok && control != nil && !skipPublication {
		// the api's response is the registration's outcome, where an in-band
		// acknowledgment is only the platform's receipt
		m.publicationSync = NewControlSyncOob(managerCtx, client, "client-key")
	}
	// Publish the public identity key once the client is fully wired.
	// `publishClientKey` waits on `client.ReadyNotify()` internally;
	// the goroutine launch here mirrors the pattern in
	// `NewContractManager` (`providePing`) and
	// `NewEncryptionSessionManager` (`publishEncryptedKey`). The processed
	// registration's publisher is marked running before it starts, so its
	// end cannot be overwritten.
	m.registrationPublisherRunning = m.registrationSync != nil
	if !m.startPublisherWithLock() {
		cancel()
		return nil, fmt.Errorf("client key manager closed during construction")
	}
	return m, nil
}

// Admits the constructor's single processed-registration owner, or one legacy
// publisher. Later legacy callers hold stateLock; processed rotations coalesce.
func (self *ClientKeyManager) startPublisherWithLock() bool {
	if !self.workers.start() {
		return false
	}
	go func() {
		defer self.workers.finish()
		HandleError(self.publishClientKey)
	}()
	return true
}

// Seed returns the 32-byte Ed25519 private-key seed for the local
// client identity key. Sufficient to fully reconstruct the keypair
// via `ed25519.NewKeyFromSeed`. Sensitive: hand it only to local
// persistent storage that the user has authorized.
func (self *ClientKeyManager) Seed() []byte {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()

	if self.privateKey == nil {
		return nil
	}
	return self.privateKey.Seed()
}

// PublicKey returns the local client's 32-byte Ed25519 public key.
// Safe to publish; this is the value the platform stores per
// `client_id` and serves via the public-key lookup API.
func (self *ClientKeyManager) PublicKey() ed25519.PublicKey {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()

	return ed25519.PublicKey(bytes.Clone(self.publicKey))
}

// Sign produces an Ed25519 signature of `data` under the local client
// key. Used for cert-chain binding and post-handshake identity
// proofs; both verifications go through `VerifyClientKeySignature`
// (or `VerifyCertChainSignature` for the cert-chain shape). The signature is
// a new slice, the caller's output: each caller hands it on in what it sends
// or publishes. SignTo signs into an array the caller owns.
func (self *ClientKeyManager) Sign(data []byte) []byte {
	signature := make([]byte, ed25519.SignatureSize)
	self.SignTo((*[ed25519.SignatureSize]byte)(signature), data)
	return signature
}

// Writes the Ed25519 signature of `data` under the local client key into
// signature, the same signature Sign returns. It allocates nothing:
// crypto/ed25519 keeps the expanded key of the manager's private key, and its
// signature is built on this stack and copied out. Safe for concurrent use,
// each signer with an array of its own: two goroutines must not sign into the
// same array.
func (self *ClientKeyManager) SignTo(signature *[ed25519.SignatureSize]byte, data []byte) {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()

	copy(signature[:], ed25519.Sign(self.privateKey, data))
}

// SetSeed replaces the local client's long-lived Ed25519 identity keypair
// with the key derived from seed and republishes the public key, unless
// publication is skipped.
func (self *ClientKeyManager) SetSeed(seed []byte) error {
	if len(seed) != ed25519.SeedSize {
		return fmt.Errorf("client key seed length %d (expected %d)", len(seed), ed25519.SeedSize)
	}

	privateKey := ed25519.NewKeyFromSeed(bytes.Clone(seed))
	publicKey := privateKey.Public().(ed25519.PublicKey)

	if self.beforePublisherAdmissionLockForTest != nil {
		self.beforePublisherAdmissionLockForTest()
	}
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return fmt.Errorf("client key manager closed")
	}
	if self.registrationSync != nil {
		if !bytes.Equal(self.publicKey, publicKey) {
			current := self.registrationUpdates.Value()
			if current.generation == math.MaxUint64 {
				self.stateLock.Unlock()
				return errors.New("client key publication generation reached its finite limit")
			}
			// Invalidate the old key before publishing the new local identity.
			self.registrationReady.Set(false)
			self.privateKey = privateKey
			self.publicKey = publicKey
			// the post-quantum key belongs to the seed it was derived from
			self.postQuantumKey = nil
			self.registrationUpdates.Set(clientKeyRegistrationGeneration{publicKey: [ed25519.PublicKeySize]byte(publicKey), generation: current.generation + 1})
			// A running publisher takes the new generation from the monitor.
			// One that ended after its registration completed is started
			// again, under the same lock it ended under, so there is never
			// more than one. A manager whose context ended has no publisher,
			// as a running one would have returned on that end.
			if !self.registrationPublisherRunning && self.ctx.Err() == nil && self.startPublisherWithLock() {
				self.registrationPublisherRunning = true
			}
		}
		self.stateLock.Unlock()
		return nil
	}
	if !self.startPublisherWithLock() {
		self.stateLock.Unlock()
		return fmt.Errorf("client key manager closed")
	}
	self.privateKey = privateKey
	self.publicKey = publicKey
	// the post-quantum key belongs to the seed it was derived from
	self.postQuantumKey = nil
	// the platform holds the old key until the new one is acknowledged
	self.publicationGeneration += 1
	self.published.Set(false)
	self.stateLock.Unlock()
	return nil
}

// Close prevents later key rotations and requests publication teardown
// without joining transfer-buffer ownership.
func (self *ClientKeyManager) Close() {
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return
	}
	self.closed = true
	if self.registrationReady != nil {
		self.registrationReady.Set(false)
	}
	self.stateLock.Unlock()

	self.cancel()
	self.workers.close()
	self.controlSync.Close()
	if self.registrationSync != nil {
		self.registrationSync.Close()
	}
	if self.publicationSync != nil {
		self.publicationSync.Close()
	}
}

// closeAndWait joins every admitted publisher and its control retry workers,
// or returns when ctx expires.
func (self *ClientKeyManager) closeAndWait(ctx context.Context) error {
	self.Close()
	if self.beforeCloseWaitForTest != nil {
		self.beforeCloseWaitForTest()
	}
	var result error
	if err := waitForLifecycleDone(
		ctx,
		self.workers.Done(),
		"client key publishers",
	); err != nil {
		result = errors.Join(result, err)
	}
	if err := self.controlSync.closeAndWait(ctx); err != nil {
		result = errors.Join(result, err)
	}
	if self.registrationSync != nil {
		if err := self.registrationSync.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if self.publicationSync != nil {
		if err := self.publicationSync.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

// SignCertChain signs the canonical encoding of a PEM cert chain
// (concatenation of the PEM blocks in order). Verifiers use
// `VerifyCertChainSignature` with the same chain and the publishing
// client's public key.
func (self *ClientKeyManager) SignCertChain(chain [][]byte) []byte {
	return self.Sign(canonicalCertChainBytes(chain))
}

// canonicalCertChainBytes builds the byte sequence that
// `SignCertChain` and `VerifyCertChainSignature` sign over: every PEM
// block concatenated in order. PEM blocks are self-delimiting
// (`-----BEGIN CERTIFICATE-----` / `-----END CERTIFICATE-----`
// fences plus newlines), so the concatenation has no boundary
// ambiguity.
func canonicalCertChainBytes(chain [][]byte) []byte {
	var n int
	for _, b := range chain {
		n += len(b)
	}
	buf := make([]byte, 0, n)
	for _, b := range chain {
		buf = append(buf, b...)
	}
	return buf
}

// VerifyClientKeySignature returns true iff `sig` is a valid Ed25519
// signature of `data` under `peerPub`. Returns false for any
// malformed input (wrong key or signature size) so callers can use it
// as a single guard without manual length checks.
func VerifyClientKeySignature(peerPub ed25519.PublicKey, data, sig []byte) bool {
	if len(peerPub) != ed25519.PublicKeySize {
		return false
	}
	if len(sig) != ed25519.SignatureSize {
		return false
	}
	return protocol.VerifyEd25519(peerPub, data, sig)
}

// VerifyCertChainSignature returns true iff `sig` is a valid Ed25519
// signature, under `peerPub`, of the canonical encoding of `chain`.
// Pair with `ClientKeyManager.SignCertChain` on the publishing side.
func VerifyCertChainSignature(peerPub ed25519.PublicKey, chain [][]byte, sig []byte) bool {
	return VerifyClientKeySignature(peerPub, canonicalCertChainBytes(chain), sig)
}

// publishClientKey sends a `ClientKey` control message to the platform
// with this client's public key. Idempotent on the platform side —
// every call replaces the stored key for this client. With an api control
// (publicationSync) it is sent out of band, retried with backoff until the
// platform accepts the registration; otherwise it uses `ControlSync`, which
// retries until the platform acknowledges receiving it. A newer send, a
// rotation's, replaces an older one still retrying.
//
// Started as a goroutine from `NewClientKeyManager`'s caller. Waits
// on the client's `ReadyNotify()` before its first send so the
// `sendBuffer` is wired up; without this gate the send path races the
// buffer wiring in `Client.initBuffers`.
//
// A skipped publication returns at the same point, so the constructor and
// every `SetSeed` rotation leave the key local. Nothing waits for it: only a
// required registration does, and that publishes whatever the skip says.
func (self *ClientKeyManager) publishClientKey() {
	if self.registrationSync != nil {
		self.publishRegisteredClientKey()
		return
	}
	if self.controlSync == nil {
		return
	}
	select {
	case <-self.client.ReadyNotify():
	case <-self.ctx.Done():
		return
	}
	if self.client.settings.beforeClientKeyPublishForTest != nil {
		self.client.settings.beforeClientKeyPublishForTest()
	}
	if self.skipPublication {
		return
	}
	// the key and its generation are read together, so the acknowledgment is
	// recorded against the key this frame carries
	publicKey, generation := func() (ed25519.PublicKey, uint64) {
		self.stateLock.RLock()
		defer self.stateLock.RUnlock()
		return self.publicKey, self.publicationGeneration
	}()
	frame, err := ToFrame(self.clientKeyMessage(publicKey), self.client.settings.ProtocolVersion)
	if err != nil {
		self.client.log.Errorf("[key]%s could not build ClientKey frame: %s\n", self.client.ClientTag(), err)
		return
	}
	acknowledged := func(err error) {
		if err == nil {
			self.publicationAcknowledged(generation)
		}
	}
	if self.publicationSync != nil {
		self.publicationSync.Send(frame, acknowledged)
		return
	}
	self.controlSync.Send(frame, nil, acknowledged)
}

// Records the platform's acknowledgment of the ClientKey control that carried
// one generation of the key: its accepted registration through an api
// control, else its receipt in band. A generation a rotation has replaced
// records nothing.
func (self *ClientKeyManager) publicationAcknowledged(generation uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed || generation != self.publicationGeneration {
		return
	}
	self.published.Set(true)
}

// Published reports whether the platform holds the current public key: its
// processed registration where the client requires one (Registered), and
// otherwise the platform's acknowledgment of the ClientKey control that
// published it, which through an api control is the platform's accepted
// registration. A refused registration never reads true. A client with no
// api control publishes in band, where the acknowledgment is only the
// platform's receipt. After a rotation it reads false until the new key is
// acknowledged in turn. A skipped publication never reads true, and neither
// does a closed manager.
func (self *ClientKeyManager) Published() bool {
	if self.registrationReady != nil {
		return self.Registered()
	}
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()
	return !self.closed && self.ctx.Err() == nil && self.published.Value()
}

// Waits until Published reads true, with caller and manager cancellation. A
// later rotation clears it again, so callers still read their live state
// before relying on it.
func (self *ClientKeyManager) WaitForPublication(ctx context.Context) error {
	if ctx == nil {
		return errors.New("client key publication wait has no context")
	}
	if self.registrationReady != nil {
		return self.WaitForRegistration(ctx)
	}
	for {
		published, changed := self.published.Get()
		if err := errors.Join(ctx.Err(), self.ctx.Err()); err != nil {
			return err
		}
		if published && self.Published() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-self.ctx.Done():
			return self.ctx.Err()
		case <-changed:
		}
	}
}

// Native and processed Http publication share one immutable domain. The zero
// value omits the new field so existing peers retain exact legacy wire bytes.
//
// The post-quantum key that belongs to publicKey rides beside it, unless its
// publication is skipped. A publication for a key a rotation has since replaced
// carries none: it is superseded by the rotation's own publication.
func (self *ClientKeyManager) clientKeyMessage(publicKey []byte) *protocol.ClientKey {
	message := &protocol.ClientKey{PublicKey: bytes.Clone(publicKey)}
	if self.historyDomainHash != ([32]byte{}) {
		message.HistoryDomainHash = bytes.Clone(self.historyDomainHash[:])
	}
	if self.publishPostQuantumKey {
		postQuantumKey, currentPublicKey, err := self.postQuantumKeys()
		switch {
		case err != nil:
			self.client.log.Errorf("[key]%s could not derive the post-quantum identity key: %s\n", self.client.ClientTag(), err)
		case bytes.Equal(currentPublicKey, publicKey):
			message.PostQuantumKey = postQuantumKey
		}
	}
	return message
}

// The published binding of the post-quantum identity key of the current
// Ed25519 key, and that Ed25519 public key. Made on first use and kept until a
// rotation; the derivation and the binding's signing run outside stateLock,
// and the private key they derive is dropped when they return.
func (self *ClientKeyManager) postQuantumKeys() (*protocol.ClientPostQuantumKey, ed25519.PublicKey, error) {
	privateKey, publicKey, postQuantumKey := func() (ed25519.PrivateKey, ed25519.PublicKey, *protocol.ClientPostQuantumKey) {
		self.stateLock.RLock()
		defer self.stateLock.RUnlock()
		return self.privateKey, self.publicKey, self.postQuantumKey
	}()
	if postQuantumKey != nil {
		return postQuantumKey, publicKey, nil
	}
	if len(privateKey) != ed25519.PrivateKeySize || self.client == nil {
		return nil, nil, errors.New("no client key")
	}
	// the derivation's memory in the API share of the client's api control,
	// as part of the registration it is made for (net_http_api_memory.go)
	if control, ok := self.client.ClientOob().(*ApiOutOfBandControl); ok {
		release, err := control.reserveApiMemory(self.ctx, self.client.settings.PostQuantumKeyMemoryByteCount)
		if err != nil {
			return nil, nil, err
		}
		defer release()
	}
	kind := protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	postQuantumKey, err := protocol.NewClientPostQuantumKey(kind, [16]byte(self.client.ClientId()), privateKey)
	if err != nil {
		return nil, nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !bytes.Equal(self.publicKey, publicKey) {
		// a rotation won; its own derivation is the current one
		return postQuantumKey, publicKey, nil
	}
	if self.postQuantumKey == nil {
		self.postQuantumKey = postQuantumKey
	}
	return self.postQuantumKey, publicKey, nil
}

// An expanded post-quantum private key and the proofs signing with it.
type clientPostQuantumSigner struct {
	// the Ed25519 public key whose seed derived it
	publicKey  ed25519.PublicKey
	privateKey *mldsa.PrivateKey
	// the proofs that hold it; guarded by the manager's postQuantumSignerLock
	holds int
}

// The expanded post-quantum private key of the current Ed25519 key, held
// until releasePostQuantumSigner. A proof already holding the current key
// shares it; otherwise this derives it under postQuantumSignerLock, so the
// proofs that overlap a derivation wait for it instead of each deriving 96 KiB.
func (self *ClientKeyManager) acquirePostQuantumSigner() (*clientPostQuantumSigner, error) {
	privateKey, publicKey := func() (ed25519.PrivateKey, ed25519.PublicKey) {
		self.stateLock.RLock()
		defer self.stateLock.RUnlock()
		return self.privateKey, self.publicKey
	}()
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("no client key")
	}

	self.postQuantumSignerLock.Lock()
	defer self.postQuantumSignerLock.Unlock()
	if signer := self.postQuantumSigner; signer != nil && bytes.Equal(signer.publicKey, publicKey) {
		signer.holds += 1
		return signer, nil
	}
	kind := protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	postQuantumPrivateKey, err := protocol.NewClientPostQuantumPrivateKey(kind, privateKey.Seed())
	if err != nil {
		return nil, err
	}
	// a signer of a rotated key stays with the proofs that hold it
	signer := &clientPostQuantumSigner{
		publicKey:  publicKey,
		privateKey: postQuantumPrivateKey,
		holds:      1,
	}
	self.postQuantumSigner = signer
	return signer, nil
}

// Ends one hold of signer. The last hold drops the expanded key.
func (self *ClientKeyManager) releasePostQuantumSigner(signer *clientPostQuantumSigner) {
	self.postQuantumSignerLock.Lock()
	defer self.postQuantumSignerLock.Unlock()
	signer.holds -= 1
	if signer.holds == 0 && self.postQuantumSigner == signer {
		self.postQuantumSigner = nil
	}
}

// Signs one epoch's post-quantum identity proof (PQ-IDENTITY.md §3.3) with the
// post-quantum key of the current Ed25519 key, for the peer verifierClientId
// that asked for it. signerRole is this client's session role. The key is
// derived for the proof, or shared with a proof signing at the same time, and
// not kept (postQuantumSigner).
func (self *ClientKeyManager) newPostQuantumIdentityProof(
	signerRole protocol.SequenceRole,
	verifierClientId Id,
	epochId Id,
	exporter []byte,
) (*protocol.PostQuantumIdentityProof, error) {
	if self.client == nil {
		return nil, errors.New("no client key")
	}
	signer, err := self.acquirePostQuantumSigner()
	if err != nil {
		return nil, err
	}
	defer self.releasePostQuantumSigner(signer)
	return protocol.NewPostQuantumIdentityProof(
		protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87,
		signer.privateKey,
		signerRole,
		[16]byte(self.client.ClientId()),
		[16]byte(verifierClientId),
		[16]byte(epochId),
		exporter,
	)
}

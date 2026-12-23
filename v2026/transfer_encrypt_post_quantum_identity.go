package connect

// Post-quantum peer identity in the per-peer seal (H6, step 2). See
// PQ-IDENTITY.md for the design; this file holds its parts that are not the
// handshake itself.
//
// A session in `EncryptionModeRequired` asks its peer for a post-quantum
// identity proof (`EncryptedControl.post_quantum_identity_requested`) on every
// control it sends. The peer answers by attaching the proof to its identity
// proof (`post_quantum_identity_proof`): its ML-DSA identity key and a
// signature over the TLS exporter. The session trusts the key only when its
// hash equals the hash the platform lists beside the peer's Ed25519 key
// (`/key/<client_id>`, read through `NewPeerClientKeyListingFetcher`).
//
// The downgrade rule (§3.4): a peer the platform lists with a post-quantum key
// must prove it, or the epoch fails closed. A peer listed without one seals
// classically, unless strict mode (`RequirePostQuantumIdentity`) refuses it.
// No answer from the platform means no seal, never a classical one.
//
// Off and Opportunistic sessions never ask and never check; they only answer a
// Required peer's request.
//
// Locks: a session's listing state is guarded by its stateLock. The manager's
// listing cache has its own leaf lock, taken under a session's stateLock and
// never held while taking another lock, so the manager-to-session lock order
// is unchanged.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// How the established epoch of a session verified its peer's identity.
type PeerIdentityMode int

const (
	// not sealed
	PeerIdentityModeNone PeerIdentityMode = iota
	// the Ed25519 proof alone: the session does not check post-quantum
	// identity (Off or Opportunistic), or the platform lists no post-quantum
	// key for the peer
	PeerIdentityModeClassical
	// the Ed25519 proof and the post-quantum proof under the key the platform
	// lists for the peer
	PeerIdentityModeHybrid
)

func (self PeerIdentityMode) String() string {
	switch self {
	case PeerIdentityModeClassical:
		return "classical"
	case PeerIdentityModeHybrid:
		return "hybrid"
	default:
		return ""
	}
}

// A peer's identity keys as the platform lists them at `/key/<client_id>`.
type PeerClientKeyListing struct {
	// the peer's Ed25519 public key; empty when it has published none
	PublicKey []byte
	// the post-quantum key listed beside PublicKey; nil when none is listed
	PostQuantumKey *PeerClientPostQuantumKeyListing
}

// A post-quantum key as the platform lists it: by kind and hash.
type PeerClientPostQuantumKeyListing struct {
	// `ClientPostQuantumKeyNone` for a kind name this build does not know
	Kind protocol.ClientPostQuantumKeyKind
	// the kind's name as listed
	KindName string
	// `protocol.ClientPostQuantumKeyHash` of the key
	Hash [32]byte
}

// Reads a key lookup answer. A post-quantum hash of the wrong width is an
// error: the answer is unusable, not an answer of "no key".
func NewPeerClientKeyListing(result *GetClientKeyResult) (*PeerClientKeyListing, error) {
	if result == nil {
		return nil, errors.New("no key lookup answer")
	}
	listing := &PeerClientKeyListing{
		PublicKey: bytes.Clone(result.PublicKey),
	}
	if postQuantumKey := result.PostQuantumKey; postQuantumKey != nil {
		if len(postQuantumKey.Hash) != 32 {
			return nil, fmt.Errorf("listed post-quantum key hash has %d bytes", len(postQuantumKey.Hash))
		}
		kind, _ := protocol.ClientPostQuantumKeyKindFromName(postQuantumKey.Kind)
		listing.PostQuantumKey = &PeerClientPostQuantumKeyListing{
			Kind:     kind,
			KindName: postQuantumKey.Kind,
			Hash:     [32]byte(postQuantumKey.Hash),
		}
	}
	return listing, nil
}

// Counts of a manager's sealed epochs by identity mode, and of the epochs that
// failed for post-quantum identity, since the manager started.
type PeerIdentityModeStats struct {
	HybridCount            uint64
	ClassicalCount         uint64
	PostQuantumFailedCount uint64
}

// The post-quantum half of one identity decision (PQ-IDENTITY.md §3.4), made
// after the Ed25519 proof verified.
type peerPostQuantumIdentityDecision struct {
	// the mode to seal with, when failure is empty
	mode PeerIdentityMode
	// the listed key the proof verified under, to keep for later epochs
	verifiedKey *protocol.VerifiedClientPostQuantumKey
	// non-empty fails the epoch closed
	failure string
	// the failure was a missing proof: the listing may be out of date
	proofMissing bool
}

// Decides the post-quantum half of a Required session's identity check. listed
// is the post-quantum key the platform lists beside the peer's committed
// Ed25519 key, nil when it lists none. verifiedKey is a key an earlier epoch
// verified, reused when the proof shows the same key under the same listing.
func decidePeerPostQuantumIdentity(
	listed *PeerClientPostQuantumKeyListing,
	strict bool,
	proof *protocol.PostQuantumIdentityProof,
	verifiedKey *protocol.VerifiedClientPostQuantumKey,
	signerRole protocol.SequenceRole,
	signerClientId Id,
	verifierClientId Id,
	epochId Id,
	exporter []byte,
) peerPostQuantumIdentityDecision {
	if listed == nil {
		if strict {
			return peerPostQuantumIdentityDecision{failure: "peer lists no post-quantum identity key"}
		}
		return peerPostQuantumIdentityDecision{mode: PeerIdentityModeClassical}
	}
	if listed.Kind == protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyNone {
		// a listed key this build cannot check is still a listed key
		return peerPostQuantumIdentityDecision{failure: fmt.Sprintf("listed post-quantum identity key kind %q is unknown", listed.KindName)}
	}
	if proof == nil {
		return peerPostQuantumIdentityDecision{
			failure:      "post-quantum identity proof missing",
			proofMissing: true,
		}
	}
	key := verifiedKey
	if key == nil || key.Kind() != listed.Kind || key.Hash() != listed.Hash || !key.Shows(proof) {
		var err error
		key, err = protocol.VerifyClientPostQuantumKeyListing(listed.Kind, listed.Hash, proof.Kind, proof.PublicKey)
		if err != nil {
			return peerPostQuantumIdentityDecision{failure: "post-quantum identity key differs from the listed key"}
		}
	}
	err := key.VerifyIdentityProof(
		proof,
		signerRole,
		[16]byte(signerClientId),
		[16]byte(verifierClientId),
		[16]byte(epochId),
		exporter,
	)
	if err != nil {
		return peerPostQuantumIdentityDecision{failure: "post-quantum identity proof verification failed"}
	}
	return peerPostQuantumIdentityDecision{
		mode:        PeerIdentityModeHybrid,
		verifiedKey: key,
	}
}

// A manager's bounded cache of peer listings, so one client's sessions with a
// peer share one read. Safe for concurrent use; its lock is a leaf.
type peerClientKeyListingCache struct {
	stateLock sync.Mutex
	entries   map[Id]peerClientKeyListingCacheEntry
}

type peerClientKeyListingCacheEntry struct {
	listing    *PeerClientKeyListing
	expireTime time.Time
}

// The listing kept for peerId, nil when none is fresh.
func (self *peerClientKeyListingCache) get(peerId Id, now time.Time) *PeerClientKeyListing {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry, ok := self.entries[peerId]
	if !ok {
		return nil
	}
	if !now.Before(entry.expireTime) {
		delete(self.entries, peerId)
		return nil
	}
	return entry.listing
}

// Keeps listing for ttl. At maxCount the expired entries go first, then the one
// closest to expiring. A nonpositive bound keeps nothing.
func (self *peerClientKeyListingCache) put(peerId Id, listing *PeerClientKeyListing, now time.Time, ttl time.Duration, maxCount int) {
	if listing == nil || ttl <= 0 || maxCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.entries == nil {
		self.entries = map[Id]peerClientKeyListingCacheEntry{}
	}
	if _, ok := self.entries[peerId]; !ok && maxCount <= len(self.entries) {
		for entryPeerId, entry := range self.entries {
			if !now.Before(entry.expireTime) {
				delete(self.entries, entryPeerId)
			}
		}
		for maxCount <= len(self.entries) {
			var oldestPeerId Id
			var oldestExpireTime time.Time
			first := true
			for entryPeerId, entry := range self.entries {
				if first || entry.expireTime.Before(oldestExpireTime) {
					oldestPeerId = entryPeerId
					oldestExpireTime = entry.expireTime
					first = false
				}
			}
			delete(self.entries, oldestPeerId)
		}
	}
	self.entries[peerId] = peerClientKeyListingCacheEntry{
		listing:    listing,
		expireTime: now.Add(ttl),
	}
}

func (self *peerClientKeyListingCache) remove(peerId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.entries, peerId)
}

// Whether this session checks its peer's post-quantum identity, and so asks
// for the proof: only `EncryptionModeRequired`.
func (self *peerEncryptionSession) checksPostQuantumIdentity() bool {
	return self.settings != nil && self.settings.Mode == EncryptionModeRequired
}

// Records a peer's request for this client's post-quantum identity proof. Every
// path that delivers the peer's controls calls it, so the request is known
// before this side completes TLS and sends its first identity proof.
func (self *peerEncryptionSession) observePostQuantumIdentityRequest(ec *protocol.EncryptedControl) {
	if ec.GetPostQuantumIdentityRequested() {
		self.peerRequestedPostQuantumIdentity.Store(true)
	}
}

// Asks the peer for its post-quantum identity proof when this session checks
// one. Every control this session sends goes through here.
func (self *peerEncryptionSession) stampPostQuantumIdentityRequest(ec *protocol.EncryptedControl) {
	if self.checksPostQuantumIdentity() {
		ec.PostQuantumIdentityRequested = true
	}
}

// Adds this side's post-quantum proof for e to an identity-proof control when
// the peer asked for it (PQ-IDENTITY.md §3.3). The proof is made once per epoch
// and reused by its resends; it is signed outside stateLock. Without a client
// key, or without an exporter, nothing is added.
func (self *peerEncryptionSession) attachPostQuantumIdentityProof(e *tlsHandshakeEpoch, ec *protocol.EncryptedControl) {
	if !self.peerRequestedPostQuantumIdentity.Load() || self.manager == nil || self.manager.clientKeyManager == nil {
		return
	}
	proof, exporter, epochId := func() (*protocol.PostQuantumIdentityProof, []byte, Id) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return e.postQuantumIdentityProof, e.tlsExporter, e.epochId
	}()
	if proof == nil {
		if len(exporter) == 0 {
			return
		}
		made, err := self.manager.clientKeyManager.newPostQuantumIdentityProof(self.role.toProtobuf(), self.peerId, epochId, exporter)
		if err != nil {
			self.client.log.Errorf("[tls]%s could not sign the post-quantum identity proof: %s\n", self.logTag, err)
			return
		}
		proof = func() *protocol.PostQuantumIdentityProof {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if e.postQuantumIdentityProof == nil {
				e.postQuantumIdentityProof = made
			}
			return e.postQuantumIdentityProof
		}()
	}
	// a fresh message per send; the byte slices are never written
	ec.PostQuantumIdentityProof = &protocol.PostQuantumIdentityProof{
		Kind:      proof.Kind,
		PublicKey: proof.PublicKey,
		Signature: proof.Signature,
	}
}

// The post-quantum key the platform lists beside peerPub, and whether a listing
// answers for peerPub at all. A session with no listing fetcher reads every
// peer as listing none. Caller holds stateLock.
func (self *peerEncryptionSession) peerPostQuantumKeyListingWithLock(peerPub ed25519.PublicKey) (*PeerClientPostQuantumKeyListing, bool) {
	if self.peerClientKeyListingFetcher == nil {
		return nil, true
	}
	listing := self.peerClientKeyListing
	if listing == nil && self.manager != nil {
		listing = self.manager.peerClientKeyListings.get(self.peerId, time.Now())
		self.peerClientKeyListing = listing
	}
	if listing == nil || len(peerPub) == 0 || !bytes.Equal(listing.PublicKey, peerPub) {
		return nil, false
	}
	return listing.PostQuantumKey, true
}

// Drops the listing after a listed peer sent no proof, so the next epoch reads
// a fresh one: the peer may have gone back to a release without the key.
// Caller holds stateLock.
func (self *peerEncryptionSession) dropPeerClientKeyListingWithLock() {
	self.peerClientKeyListing = nil
	self.nextPeerClientKeyListingFetchTime = time.Time{}
	if self.manager != nil {
		self.manager.peerClientKeyListings.remove(self.peerId)
	}
}

// Starts one reader of the peer's listing when this session checks
// post-quantum identity and no listing answers for the committed key. The
// reader retries errors, and a listing for another Ed25519 key, with backoff
// while an epoch is establishing, then wakes the pending proof. Caller holds
// stateLock.
func (self *peerEncryptionSession) startPeerClientKeyListingFetchWithLock() {
	if !self.checksPostQuantumIdentity() || self.peerClientKeyListingFetcher == nil || self.manager == nil ||
		self.peerClientKeyListingFetchInFlight || self.ctx.Err() != nil {
		return
	}
	if listing := self.peerClientKeyListing; listing != nil &&
		(len(self.peerClientPublicKey) == 0 || bytes.Equal(listing.PublicKey, self.peerClientPublicKey)) {
		return
	}
	now := time.Now()
	if cached := self.manager.peerClientKeyListings.get(self.peerId, now); cached != nil &&
		(len(self.peerClientPublicKey) == 0 || bytes.Equal(cached.PublicKey, self.peerClientPublicKey)) {
		self.peerClientKeyListing = cached
		return
	}
	if now.Before(self.nextPeerClientKeyListingFetchTime) {
		return
	}
	self.peerClientKeyListingFetchInFlight = true
	fetcher := self.peerClientKeyListingFetcher
	started := self.startWorker("peer key listing fetch", func() {
		self.runPeerClientKeyListingFetch(fetcher)
	})
	if !started {
		self.peerClientKeyListingFetchInFlight = false
	}
}

// The listing reader started by startPeerClientKeyListingFetchWithLock.
func (self *peerEncryptionSession) runPeerClientKeyListingFetch(fetcher func(context.Context) (*PeerClientKeyListing, error)) {
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.peerClientKeyListingFetchInFlight = false
	}()
	retryInterval := self.settings.PeerClientKeyListingRetryInterval
	for {
		listing, err := fetcher(self.ctx)
		if self.ctx.Err() != nil {
			return
		}
		if err == nil && listing == nil {
			err = errors.New("no listing")
		}
		if err == nil && self.manager != nil {
			self.manager.peerClientKeyListings.put(
				self.peerId,
				listing,
				time.Now(),
				self.settings.PeerClientKeyListingCacheTtl,
				self.settings.PeerClientKeyListingCacheMaxCount,
			)
		}
		epoch, retry := func() (*tlsHandshakeEpoch, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			answers := false
			if err == nil {
				self.peerClientKeyListing = listing
				answers = len(self.peerClientPublicKey) == 0 || bytes.Equal(listing.PublicKey, self.peerClientPublicKey)
			}
			if answers {
				return self.epoch, false
			}
			if 0 < retryInterval {
				self.nextPeerClientKeyListingFetchTime = time.Now().Add(retryInterval)
			}
			// only an establishing epoch waits on the listing; the next epoch
			// starts its own read
			return nil, self.handshakeInFlightLocked()
		}()
		if !retry || retryInterval <= 0 {
			if err != nil {
				if self.client.log.V(1).Enabled() {
					self.client.log.Infof("[key]%s peer key listing unavailable: %s\n", self.logTag, err)
				}
			} else if epoch == nil {
				if self.client.log.V(1).Enabled() {
					self.client.log.Infof("[key]%s peer key listing names another identity key\n", self.logTag)
				}
			}
			if epoch != nil {
				self.maybeVerifyPendingPeerIdentityProof(epoch)
			}
			return
		}
		if self.client.log.V(1).Enabled() {
			if err != nil {
				self.client.log.Infof("[key]%s peer key listing unavailable, retrying in %s: %s\n", self.logTag, retryInterval, err)
			} else {
				self.client.log.Infof("[key]%s peer key listing names another identity key, retrying in %s\n", self.logTag, retryInterval)
			}
		}
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(retryInterval):
		}
		retryInterval = min(2*retryInterval, max(retryInterval, self.settings.PeerClientKeyListingRetryMaxInterval))
	}
}

// Counts one verified epoch, or one epoch failed for post-quantum identity.
func (self *EncryptionSessionManager) recordIdentityMode(identityMode PeerIdentityMode) {
	switch identityMode {
	case PeerIdentityModeHybrid:
		self.identityModeHybridCount.Add(1)
	case PeerIdentityModeClassical:
		self.identityModeClassicalCount.Add(1)
	}
}

func (self *EncryptionSessionManager) recordPostQuantumIdentityFailure() {
	self.postQuantumIdentityFailedCount.Add(1)
}

// Counts of this manager's verified epochs by identity mode, and of the epochs
// that failed for post-quantum identity (PQ-IDENTITY.md §3.10).
func (self *EncryptionSessionManager) PeerIdentityModeStats() PeerIdentityModeStats {
	return PeerIdentityModeStats{
		HybridCount:            self.identityModeHybridCount.Load(),
		ClassicalCount:         self.identityModeClassicalCount.Load(),
		PostQuantumFailedCount: self.postQuantumIdentityFailedCount.Load(),
	}
}

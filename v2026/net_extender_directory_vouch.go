package connect

import (
	"container/heap"
	"crypto/ed25519"
	"encoding/hex"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The vouched keys of the client extender directory (GEOMAP §2.4, D26).
//
// A record leaves the directory for trust -- a revocation, its expiry, a root
// key that no longer verifies it, a reset, a forgotten release -- and for room
// alone: the active cap (MaxActiveRecordCount) evicts the records it prefers
// less, and an identity whose addresses the address cap or the removal policy
// dropped is pruned (pruneKeyRecordsWithLock). The probe gate of an extender
// asks whether a peer that pings it names a key the operator's root key vouched
// for, and that answer must not depend on room: an extender whose directory
// holds 512 of some five thousand records refused about nine in ten of its
// peers' pings as an unknown pinger, since a peer's record was only as likely
// to be held as the cap is to the fleet.
//
// So while a probe gate is served (ServeProbePeers), a record that leaves for
// room alone leaves its key behind here, with what decided its trust: its
// issue time and expiry, and whether it was released to this client alone
// (gated). The key stays vouched exactly as long as the record would have
// stayed active had it been held: until it expires (by the same skew), until
// a revocation at or after its issue time arrives (B5), until root keys that
// might not verify it replace the ones it was verified under, until a reset,
// and, for a gated record, until the released records are forgotten. Nothing
// else adds a key, so no key is vouched that the gate would not have admitted
// while its record was held.
//
// The vouched keys are bounded (MaxVouchedKeyCount): past the bound, the key
// whose record expires soonest goes first, and a new key that would expire
// before every one held is not kept. They are held in memory only, never in
// the store: a restart has none, and a peer's key is vouched again when its
// record next reaches the directory, which the operator's re-release does for
// every active extender within half a record's life (§2.8).
//
// A directory that serves no probe gate keeps none, which is every client's:
// only an extender judges peers by their keys.
//
// Everything here runs under the directory's state lock.

// One vouched key: the issue time and expiry of the record it was vouched by,
// and whether that record was gated, and its place in the heap.
type extenderVouchedKey struct {
	publicKey    [ed25519.PublicKeySize]byte
	issueTimeMs  uint64
	expireTimeMs uint64
	gated        bool
}

// The vouched keys, a min-heap by expiry (container/heap) with the index of
// each key's entry, and the root keys every entry's record verified under.
type extenderVouchedKeys struct {
	entries    []extenderVouchedKey
	keyIndexes map[[ed25519.PublicKeySize]byte]int
	// the keys put in keyIndexes since it was made (putHeldEntry)
	keyIndexPutCount int
	// the root key set in force when the newest entry was vouched; every entry
	// verified under it or under a set it contains
	rootKeySet *ExtenderRootKeySet
}

// The expiry an entry is ordered by: a record with no expiry orders last,
// since it never expires (keyRecordExpiredWithLock).
func (self *extenderVouchedKey) expireOrder() uint64 {
	if self.expireTimeMs == 0 {
		return ^uint64(0)
	}
	return self.expireTimeMs
}

func (self *extenderVouchedKeys) Len() int {
	return len(self.entries)
}

func (self *extenderVouchedKeys) Less(i int, j int) bool {
	return self.entries[i].expireOrder() < self.entries[j].expireOrder()
}

func (self *extenderVouchedKeys) Swap(i int, j int) {
	self.entries[i], self.entries[j] = self.entries[j], self.entries[i]
	self.keyIndexes[self.entries[i].publicKey] = i
	self.keyIndexes[self.entries[j].publicKey] = j
}

func (self *extenderVouchedKeys) Push(x any) {
	entry := x.(extenderVouchedKey)
	putHeldEntry(&self.keyIndexes, &self.keyIndexPutCount, entry.publicKey, len(self.entries))
	self.entries = append(self.entries, entry)
}

func (self *extenderVouchedKeys) Pop() any {
	last := len(self.entries) - 1
	entry := self.entries[last]
	self.entries[last] = extenderVouchedKey{}
	self.entries = self.entries[:last]
	delete(self.keyIndexes, entry.publicKey)
	return entry
}

// Forgets every key, and gives back what the heap and the index held.
func (self *extenderVouchedKeys) clear() {
	self.entries = nil
	self.keyIndexes = nil
	self.keyIndexPutCount = 0
	self.rootKeySet = nil
}

// Whether every root key of `other` is one of `keySet`'s, so every record
// `other` verifies, `keySet` verifies too. A nil `other` holds no key.
func extenderRootKeySetCovers(keySet *ExtenderRootKeySet, other *ExtenderRootKeySet) bool {
	if other == nil {
		return true
	}
	if keySet == nil {
		return other.Len() == 0
	}
	for _, otherPublicKey := range other.rootPublicKeys {
		covered := false
		for _, publicKey := range keySet.rootPublicKeys {
			if publicKey.Equal(otherPublicKey) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// ServeProbePeers marks the directory as judging the pings of peer extenders
// for a probe gate (GEOMAP §2.4) and returns the gate's verifier, IsVouchedKey,
// and the release, which may be called more than once. While any gate is
// served, a record that leaves the directory for room alone keeps its key
// vouched; once none is, the vouched keys are forgotten. A gate asks the
// verifier on its request goroutines: it takes the state lock briefly and
// never blocks on anything else.
func (self *ExtenderDirectory) ServeProbePeers() (verify func(publicKey []byte) bool, release func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.probePeerServeCount += 1
	released := false
	return self.IsVouchedKey, func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if released {
			return
		}
		released = true
		self.probePeerServeCount -= 1
		if self.probePeerServeCount <= 0 {
			self.vouched.clear()
			self.settleHeldWithLock()
		}
	}
}

// Whether the operator's root key vouched for this identity key through a
// record still in force: an active record the directory holds (IsActiveKey),
// or one it held and let go for room alone, which has not expired and that no
// revocation the directory has since applied reaches. It is what an extender
// asks of a pinger that names itself by its key (GEOMAP §2.4).
func (self *ExtenderDirectory) IsVouchedKey(publicKey []byte) bool {
	if len(publicKey) != ed25519.PublicKeySize {
		return false
	}
	keyHex := hex.EncodeToString(publicKey)
	now := self.settings.Now()

	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.keyActiveWithLock(keyHex, now) {
		return true
	}
	i, ok := self.vouched.keyIndexes[[ed25519.PublicKeySize]byte(publicKey)]
	if !ok {
		return false
	}
	entry := &self.vouched.entries[i]
	if self.recordExpireTimeExpiredWithLock(entry.expireTimeMs, now) {
		heap.Remove(&self.vouched, i)
		return false
	}
	// a revocation applied since already removed the key; one held from
	// before is judged here too, by the rule of B5
	if keyRecord := self.keyHexRecords[keyHex]; keyRecord != nil && keyRecord.revocationBody != nil &&
		entry.issueTimeMs <= keyRecord.revocationBody.IssueTimeMs {
		heap.Remove(&self.vouched, i)
		return false
	}
	return true
}

// The count of vouched keys held, expired ones included until they are
// swept (Expire).
func (self *ExtenderDirectory) VouchedKeyCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.vouched.entries)
}

// Keeps the key of a record that is about to leave the directory for room
// alone, when a probe gate is served and the record is active: verified under
// root keys in force, not revoked and not expired. A key already vouched by a
// record at least as new keeps that record's entry, the newest wins as in B5.
func (self *ExtenderDirectory) vouchKeyRecordWithLock(keyRecord *extenderDirectoryRecord, now time.Time) {
	if self.probePeerServeCount <= 0 || self.settings.MaxVouchedKeyCount <= 0 {
		return
	}
	if keyRecord == nil || keyRecord.recordBody == nil || len(keyRecord.recordBody.PublicKey) != ed25519.PublicKeySize {
		return
	}
	// a record held under no root keys is one loaded from the store and not
	// yet judged (SetRootKeys), which vouches for nothing
	if self.rootKeySet == nil || self.rootKeySet.Len() == 0 {
		return
	}
	if self.keyRecordRevokedWithLock(keyRecord) || self.keyRecordExpiredWithLock(keyRecord, now) {
		return
	}
	entry := extenderVouchedKey{
		publicKey:    [ed25519.PublicKeySize]byte(keyRecord.recordBody.PublicKey),
		issueTimeMs:  keyRecord.recordBody.IssueTimeMs,
		expireTimeMs: keyRecord.recordBody.ExpireTimeMs,
		gated:        ExtenderRecordGated(keyRecord.recordBody),
	}
	if self.vouched.keyIndexes == nil {
		self.vouched.keyIndexes = map[[ed25519.PublicKeySize]byte]int{}
	}
	if !extenderRootKeySetCovers(self.rootKeySet, self.vouched.rootKeySet) {
		// cannot happen while SetRootKeys forgets on a set that does not
		// cover, but a vouched key must never outlive its root key
		self.vouched.clear()
		self.vouched.keyIndexes = map[[ed25519.PublicKeySize]byte]int{}
	}
	self.vouched.rootKeySet = self.rootKeySet
	if i, ok := self.vouched.keyIndexes[entry.publicKey]; ok {
		if entry.issueTimeMs <= self.vouched.entries[i].issueTimeMs {
			return
		}
		self.vouched.entries[i] = entry
		heap.Fix(&self.vouched, i)
		return
	}
	self.sweepVouchedKeysWithLock(now)
	if self.settings.MaxVouchedKeyCount <= len(self.vouched.entries) {
		// the key that expires soonest goes first, which may be this one
		if entry.expireOrder() <= self.vouched.entries[0].expireOrder() {
			return
		}
		heap.Pop(&self.vouched)
	}
	heap.Push(&self.vouched, entry)
}

// Forgets the vouched key a revocation reaches: one whose record was issued at
// or before it (B5).
func (self *ExtenderDirectory) unvouchRevokedWithLock(revocationBody *protocol.ExtenderRevocationBody) {
	if revocationBody == nil || len(revocationBody.PublicKey) != ed25519.PublicKeySize {
		return
	}
	i, ok := self.vouched.keyIndexes[[ed25519.PublicKeySize]byte(revocationBody.PublicKey)]
	if !ok {
		return
	}
	if self.vouched.entries[i].issueTimeMs <= revocationBody.IssueTimeMs {
		heap.Remove(&self.vouched, i)
	}
}

// Forgets every key vouched by a gated record (ForgetGatedRecords): the rest
// are kept in place, their index rebuilt and the heap ordered again.
func (self *ExtenderDirectory) unvouchGatedWithLock() {
	entries := self.vouched.entries[:0]
	for _, entry := range self.vouched.entries {
		if !entry.gated {
			entries = append(entries, entry)
		}
	}
	if len(entries) == len(self.vouched.entries) {
		return
	}
	clear(self.vouched.entries[len(entries):])
	self.vouched.entries = entries
	clear(self.vouched.keyIndexes)
	for i, entry := range entries {
		self.vouched.keyIndexes[entry.publicKey] = i
	}
	heap.Init(&self.vouched)
}

// Forgets every vouched key when the new root keys do not cover the ones the
// keys were vouched under (SetRootKeys): which root key signed each record is
// not kept, so a retired root key retires every vouched key. An empty set
// judges nothing, as it judges no record.
func (self *ExtenderDirectory) judgeVouchedKeysWithLock(keySet *ExtenderRootKeySet) {
	if keySet == nil || keySet.Len() == 0 || len(self.vouched.entries) == 0 {
		return
	}
	if !extenderRootKeySetCovers(keySet, self.vouched.rootKeySet) {
		self.vouched.clear()
	}
}

// Drops the vouched keys whose records have expired, soonest first.
func (self *ExtenderDirectory) sweepVouchedKeysWithLock(now time.Time) {
	for 0 < len(self.vouched.entries) &&
		self.recordExpireTimeExpiredWithLock(self.vouched.entries[0].expireTimeMs, now) {
		heap.Pop(&self.vouched)
	}
}

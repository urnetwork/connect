package connect

// The provide mode's keyed contract MAC (storedContractVerifier) against Go's
// crypto/hmac with crypto/sha256: a reference that keys a MAC for each tag and
// states which tags verify, sharing no function with the code under test.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// HMAC-SHA256 by the standard library.
func referenceContractMac(key []byte, message []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	return mac.Sum(nil)
}

// Whether tag verifies contract under key at now: the standard tag always,
// the legacy one (the contract and then the MAC of nothing) before the
// settings' cutover, and no tag of an empty contract.
func referenceContractVerifies(settings *ContractManagerSettings, key []byte, contract []byte, tag []byte, now time.Time) bool {
	if len(contract) == 0 {
		return false
	}
	if bytes.Equal(tag, referenceContractMac(key, contract)) {
		return true
	}
	return settings != nil && now.Before(settings.NetworkEventTimeChangeHmac) &&
		bytes.Equal(tag, append(bytes.Clone(contract), referenceContractMac(key, nil)...))
}

// RFC 4231's HMAC-SHA256 test cases (5, a truncated tag, left out): keys of 4
// to 131 bytes, shorter and longer than the 64-byte block. The signer writes
// the published tag, and the keyed MAC verifies it, not one a bit off, and
// also once it has checked every other case's message.
func TestStoredContractVerifierPublishedVectors(t *testing.T) {
	ascending := make([]byte, 25)
	for i := range ascending {
		ascending[i] = byte(i + 1)
	}
	vectors := []struct {
		key     []byte
		message []byte
		tag     string
	}{
		{key: bytes.Repeat([]byte{0x0b}, 20), message: []byte("Hi There"),
			tag: "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7"},
		{key: []byte("Jefe"), message: []byte("what do ya want for nothing?"),
			tag: "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"},
		{key: bytes.Repeat([]byte{0xaa}, 20), message: bytes.Repeat([]byte{0xdd}, 50),
			tag: "773ea91e36800e46854db8ebd09181a72959098b3ef8c122d9635514ced565fe"},
		{key: ascending, message: bytes.Repeat([]byte{0xcd}, 50),
			tag: "82558a389a443c0ea4cc819899f2083a85f0faa3e578f8077a2e3ff46729665b"},
		{key: bytes.Repeat([]byte{0xaa}, 131), message: []byte("Test Using Larger Than Block-Size Key - Hash Key First"),
			tag: "60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54"},
		{key: bytes.Repeat([]byte{0xaa}, 131), message: []byte("This is a test using a larger than block-size key and a larger than block-size data. The key needs to be hashed before being used by the HMAC algorithm."),
			tag: "9b09ffa71b942fcb27635fbcd5b0e944bfdc63644f0713938a7f51535c3a35e2"},
	}
	now := time.Unix(1_000_000, 0)
	for index, vector := range vectors {
		tag, err := hex.DecodeString(vector.tag)
		if err != nil {
			t.Fatal(err)
		}
		if signed := signStoredContractAt(nil, vector.key, vector.message, now); !bytes.Equal(signed, tag) {
			t.Errorf("case %d: signed %x, published %x", index, signed, tag)
		}
		verifier := newStoredContractVerifier(vector.key)
		for _, other := range vectors {
			verifier.verifyAt(nil, other.message, tag, now)
		}
		if !verifier.verifyAt(nil, vector.message, tag, now) {
			t.Errorf("case %d: the published tag does not verify", index)
		}
		tag[index] ^= 0x10
		if verifier.verifyAt(nil, vector.message, tag, now) {
			t.Errorf("case %d: a changed tag verifies", index)
		}
	}
}

// The keys of the parity checks: none, and of every width around the hash's
// output and its block, shorter and longer, with two that HMAC takes as the
// same key as another (a long key's hash, a key with zeros after it).
func parityContractKeys(generator *rand.Rand) [][]byte {
	keys := [][]byte{nil, {0}}
	for _, width := range []int{1, 16, 31, 32, 33, 63, 64, 65, 127, 128, 129, 300} {
		keys = append(keys, testClientKeyRecoveryBytes(generator, width))
	}
	long := testClientKeyRecoveryBytes(generator, 100)
	longHash := sha256.Sum256(long)
	short := testClientKeyRecoveryBytes(generator, 20)
	return append(keys, long, longHash[:], short, append(bytes.Clone(short), 0, 0))
}

// Tags a peer could present for contract: both forms under key and under
// otherKey, the key-only MAC alone and on either side of the contract, each
// cut, extended or with a bit changed, none and random bytes.
func parityContractTags(generator *rand.Rand, key []byte, otherKey []byte, contract []byte) [][]byte {
	join := func(parts ...[]byte) []byte {
		return bytes.Join(parts, nil)
	}
	standard, keyOnly := referenceContractMac(key, contract), referenceContractMac(key, nil)
	legacy := join(contract, keyOnly)
	tags := [][]byte{
		nil, {}, keyOnly, join(keyOnly, contract), join(contract, standard),
		referenceContractMac(otherKey, contract), join(contract, referenceContractMac(otherKey, nil)),
		testClientKeyRecoveryBytes(generator, generator.IntN(2*len(contract)+80)),
	}
	for _, tag := range [][]byte{standard, legacy} {
		changed := bytes.Clone(tag)
		changed[generator.IntN(len(changed))] ^= byte(1 << generator.IntN(8))
		tags = append(tags, tag, changed, tag[:len(tag)-1], tag[1:], join(tag, []byte{0}))
	}
	return tags
}

// One keyed MAC per key, used for many contracts in any order, and the
// package's signer and one-off verifier, answer as crypto/hmac does: for keys
// and contracts of every width around the hash's block and output, an empty
// contract among them, genuine and forged tags of both forms, before, at and
// after the cutover, and with no settings.
func TestStoredContractVerifierParity(t *testing.T) {
	generator := newParityGenerator(t)
	cutover := time.Unix(1_000_000, 0)
	settings := &ContractManagerSettings{NetworkEventTimeChangeHmac: cutover}
	keys := parityContractKeys(generator)
	verifiers := []*storedContractVerifier{}
	for _, key := range keys {
		verifiers = append(verifiers, newStoredContractVerifier(key))
	}
	checkedCount, verifiedCount := 0, 0
	for _, contractByteCount := range []int{0, 1, 31, 32, 33, 55, 56, 63, 64, 65, 119, 120, 128, 300, 1500} {
		for range 4 {
			contract := testClientKeyRecoveryBytes(generator, contractByteCount)
			for index, key := range keys {
				for _, now := range []time.Time{cutover.Add(-1), cutover, cutover.Add(1)} {
					signed := signStoredContractAt(settings, key, contract, now)
					want := referenceContractMac(key, contract)
					if now.Before(cutover) {
						want = append(bytes.Clone(contract), referenceContractMac(key, nil)...)
					}
					if !bytes.Equal(signed, want) {
						t.Fatalf("key %x contract %x at %v: signed %x, crypto/hmac %x", key, contract, now, signed, want)
					}
				}
				for _, tag := range parityContractTags(generator, key, keys[generator.IntN(len(keys))], contract) {
					for _, now := range []time.Time{cutover.Add(-1), cutover, cutover.Add(1)} {
						for _, usedSettings := range []*ContractManagerSettings{settings, nil} {
							want := referenceContractVerifies(usedSettings, key, contract, tag, now)
							verified := verifiers[index].verifyAt(usedSettings, contract, tag, now)
							verifiedOnce := verifyStoredContractAt(usedSettings, key, contract, tag, now)
							if verified != want || verifiedOnce != want {
								t.Fatalf("key %x contract %x tag %x at %v, settings %t: the keyed MAC %t, the one-off %t, crypto/hmac %t",
									key, contract, tag, now, usedSettings != nil, verified, verifiedOnce, want)
							}
							checkedCount += 1
							if want {
								verifiedCount += 1
							}
						}
					}
				}
			}
		}
	}
	if verifiedCount == 0 || verifiedCount == checkedCount {
		t.Fatalf("%d of %d tags verified", verifiedCount, checkedCount)
	}
	t.Logf("%d checks, %d verified", checkedCount, verifiedCount)
}

// A provider's check (ContractManager.Verify) answers as crypto/hmac does
// under the key its provide mode holds at that check, through every way a key
// changes: replaced, changed in place, swapped with another mode's, and a mode
// turned off and on. So a MAC keyed with an earlier key, or another mode's,
// never answers.
func TestContractManagerVerifyParityAcrossKeyChanges(t *testing.T) {
	generator := newParityGenerator(t)
	client := newTestContractVerifierClient(t, bytes.Repeat([]byte{0x01}, 32))
	manager := client.ContractManager()
	modes := []protocol.ProvideMode{
		protocol.ProvideMode_Network, protocol.ProvideMode_Public, protocol.ProvideMode_FriendsAndFamily, protocol.ProvideMode_Stream,
	}
	keys := parityContractKeys(generator)[1:]
	withKeys := func(f func()) {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		f()
	}
	withKeys(func() {
		for index, mode := range modes {
			manager.provideModes[mode] = true
			manager.provideSecretKeys[mode] = bytes.Clone(keys[index])
		}
	})
	contracts := [][]byte{}
	for range 4 {
		contracts = append(contracts, newTestStoredContractBytes(t, client.ClientId(), 1024))
	}
	checkedCount, verifiedCount := 0, 0
	for range 4000 {
		mode, otherMode := modes[generator.IntN(len(modes))], modes[generator.IntN(len(modes))]
		switch generator.IntN(8) {
		case 0:
			manager.LoadProvideSecretKeys(map[protocol.ProvideMode][]byte{mode: bytes.Clone(keys[generator.IntN(len(keys))])})
		case 1:
			withKeys(func() {
				key := manager.provideSecretKeys[mode]
				key[generator.IntN(len(key))] ^= byte(1 << generator.IntN(8))
			})
		case 2:
			withKeys(func() {
				secretKeys := manager.provideSecretKeys
				secretKeys[mode], secretKeys[otherMode] = secretKeys[otherMode], secretKeys[mode]
			})
		case 3:
			withKeys(func() {
				manager.provideModes[mode] = !manager.provideModes[mode]
			})
		}
		var enabled bool
		var key, otherKey []byte
		withKeys(func() {
			enabled = manager.provideModes[mode]
			key = bytes.Clone(manager.provideSecretKeys[mode])
			otherKey = bytes.Clone(manager.provideSecretKeys[otherMode])
		})
		contract := contracts[generator.IntN(len(contracts))]
		for _, tag := range [][]byte{
			referenceContractMac(key, contract),
			referenceContractMac(otherKey, contract),
			append(bytes.Clone(contract), referenceContractMac(key, nil)...),
		} {
			want := enabled && referenceContractVerifies(manager.settings, key, contract, tag, time.Now())
			if verified := manager.Verify(tag, contract, mode); verified != want {
				t.Fatalf("mode %v (on %t) key %x contract %x tag %x: verified %t, crypto/hmac %t", mode, enabled, key, contract, tag, verified, want)
			}
			checkedCount += 1
			if want {
				verifiedCount += 1
			}
		}
	}
	if verifiedCount == 0 || verifiedCount == checkedCount {
		t.Fatalf("%d of %d tags verified", verifiedCount, checkedCount)
	}
	t.Logf("%d checks, %d verified", checkedCount, verifiedCount)
}

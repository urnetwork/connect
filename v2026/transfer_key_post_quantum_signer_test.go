package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"runtime"
	"sync"
	"testing"
	"weak"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A key manager over a fixed synthetic Ed25519 seed.
func newPostQuantumSignerTestKeyManager(t testing.TB, seed []byte) *ClientKeyManager {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeRequired
	settings.ClientKeySeed = bytes.Clone(seed)
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	keyManager, err := NewClientKeyManager(ctx, client)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Cancel()
		cancel()
	})
	return keyManager
}

// Checks proof as a peer does: against the hash the platform lists for the
// manager's published binding.
func verifyPostQuantumSignerTestProof(
	t *testing.T,
	keyManager *ClientKeyManager,
	proof *protocol.PostQuantumIdentityProof,
	verifierClientId Id,
	epochId Id,
	exporter []byte,
) {
	t.Helper()
	binding, publicKey, err := keyManager.postQuantumKeys()
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.VerifyClientPostQuantumKey([16]byte(keyManager.client.ClientId()), publicKey, binding); err != nil {
		t.Fatal(err)
	}
	hash, err := protocol.ClientPostQuantumKeyHash(binding.Kind, binding.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := protocol.VerifyClientPostQuantumKeyListing(binding.Kind, hash, proof.Kind, proof.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	err = listed.VerifyIdentityProof(
		proof,
		protocol.SequenceRole_SequenceRoleClient,
		[16]byte(keyManager.client.ClientId()),
		[16]byte(verifierClientId),
		[16]byte(epochId),
		exporter,
	)
	if err != nil {
		t.Fatal(err)
	}
}

// A proof signed with the key derived from the seed for the proof is the proof
// the kept expanded key signed: the same post-quantum public key, the one the
// published binding lists, and it verifies as a peer checks it. So does each
// later proof, each with its own derivation.
func TestClientKeyManagerPostQuantumProofFromSeedVerifies(t *testing.T) {
	seed := bytes.Repeat([]byte{0x5a}, ed25519.SeedSize)
	keyManager := newPostQuantumSignerTestKeyManager(t, seed)
	kind := protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	expanded, err := protocol.NewClientPostQuantumPrivateKey(kind, seed)
	if err != nil {
		t.Fatal(err)
	}
	expandedPublicKey := expanded.PublicKey().Bytes()

	verifierClientId := NewId()
	for i := range 3 {
		epochId := NewId()
		exporter := bytes.Repeat([]byte{byte(0x30 + i)}, protocol.PostQuantumIdentityProofExporterSize)
		proof, err := keyManager.newPostQuantumIdentityProof(protocol.SequenceRole_SequenceRoleClient, verifierClientId, epochId, exporter)
		if err != nil {
			t.Fatal(err)
		}
		if proof.Kind != kind || !bytes.Equal(proof.PublicKey, expandedPublicKey) {
			t.Fatalf("proof %d carries another post-quantum key than the seed's", i)
		}
		verifyPostQuantumSignerTestProof(t, keyManager, proof, verifierClientId, epochId, exporter)

		// the kept expanded key's proof of the same statement verifies the same
		kept, err := protocol.NewPostQuantumIdentityProof(
			kind,
			expanded,
			protocol.SequenceRole_SequenceRoleClient,
			[16]byte(keyManager.client.ClientId()),
			[16]byte(verifierClientId),
			[16]byte(epochId),
			exporter,
		)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(kept.PublicKey, proof.PublicKey) {
			t.Fatal("the kept key and the seed's key differ")
		}
		verifyPostQuantumSignerTestProof(t, keyManager, kept, verifierClientId, epochId, exporter)
	}
}

// The manager keeps the Ed25519 seed the post-quantum seed derives from, and
// not the 96-KiB expanded key: once a proof returns, nothing holds the key it
// signed with, and a collection frees it.
func TestClientKeyManagerKeepsNoPostQuantumPrivateKey(t *testing.T) {
	keyManager := newPostQuantumSignerTestKeyManager(t, bytes.Repeat([]byte{0x5b}, ed25519.SeedSize))
	verifierClientId := NewId()
	epochId := NewId()
	exporter := bytes.Repeat([]byte{0x41}, protocol.PostQuantumIdentityProofExporterSize)
	proof, err := keyManager.newPostQuantumIdentityProof(protocol.SequenceRole_SequenceRoleClient, verifierClientId, epochId, exporter)
	if err != nil {
		t.Fatal(err)
	}
	verifyPostQuantumSignerTestProof(t, keyManager, proof, verifierClientId, epochId, exporter)
	func() {
		keyManager.postQuantumSignerLock.Lock()
		defer keyManager.postQuantumSignerLock.Unlock()
		if keyManager.postQuantumSigner != nil {
			t.Fatal("the manager kept the expanded key after the proof")
		}
	}()

	// the key a proof signs with becomes garbage when its hold ends
	signer, err := keyManager.acquirePostQuantumSigner()
	if err != nil {
		t.Fatal(err)
	}
	expanded := weak.Make(signer.privateKey)
	keyManager.releasePostQuantumSigner(signer)
	signer = nil
	runtime.GC()
	if expanded.Value() != nil {
		t.Fatal("the expanded key is still reachable after its last hold ended")
	}
}

// Proofs that overlap share one derivation, which the last of them drops. A
// rotation while a proof holds the old key derives the new key for the next
// proof, and the old proof's release leaves the new key with its holder.
func TestClientKeyManagerOverlappingProofsShareOneDerivation(t *testing.T) {
	keyManager := newPostQuantumSignerTestKeyManager(t, bytes.Repeat([]byte{0x5c}, ed25519.SeedSize))
	first, err := keyManager.acquirePostQuantumSigner()
	if err != nil {
		t.Fatal(err)
	}
	second, err := keyManager.acquirePostQuantumSigner()
	if err != nil {
		t.Fatal(err)
	}
	if first != second || first.privateKey != second.privateKey {
		t.Fatal("overlapping proofs derived the key twice")
	}
	keyManager.releasePostQuantumSigner(first)
	if keyManager.postQuantumSigner != second {
		t.Fatal("a release dropped the key another proof holds")
	}
	keyManager.releasePostQuantumSigner(second)
	if keyManager.postQuantumSigner != nil {
		t.Fatal("the last release kept the key")
	}

	held, err := keyManager.acquirePostQuantumSigner()
	if err != nil {
		t.Fatal(err)
	}
	rotatedSeed := bytes.Repeat([]byte{0x5d}, ed25519.SeedSize)
	if err := keyManager.SetSeed(rotatedSeed); err != nil {
		t.Fatal(err)
	}
	rotated, err := keyManager.acquirePostQuantumSigner()
	if err != nil {
		t.Fatal(err)
	}
	if rotated == held {
		t.Fatal("a proof after the rotation shares the old key")
	}
	expanded, err := protocol.NewClientPostQuantumPrivateKey(protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87, rotatedSeed)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.privateKey.Equal(expanded) {
		t.Fatal("the key after the rotation is not the new seed's")
	}
	keyManager.releasePostQuantumSigner(held)
	if keyManager.postQuantumSigner != rotated {
		t.Fatal("the old key's release dropped the new key")
	}
	keyManager.releasePostQuantumSigner(rotated)
	if keyManager.postQuantumSigner != nil {
		t.Fatal("the last release kept the new key")
	}
}

// Proofs signed at once from many sessions, as at connect, each verify.
func TestClientKeyManagerConcurrentProofsVerify(t *testing.T) {
	keyManager := newPostQuantumSignerTestKeyManager(t, bytes.Repeat([]byte{0x5e}, ed25519.SeedSize))
	const proofCount = 8
	type signed struct {
		proof            *protocol.PostQuantumIdentityProof
		verifierClientId Id
		epochId          Id
		exporter         []byte
		err              error
	}
	results := make([]signed, proofCount)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range proofCount {
		results[i] = signed{
			verifierClientId: NewId(),
			epochId:          NewId(),
			exporter:         bytes.Repeat([]byte{byte(0x50 + i)}, protocol.PostQuantumIdentityProofExporterSize),
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			result := &results[i]
			result.proof, result.err = keyManager.newPostQuantumIdentityProof(
				protocol.SequenceRole_SequenceRoleClient,
				result.verifierClientId,
				result.epochId,
				result.exporter,
			)
		}()
	}
	close(start)
	wg.Wait()
	for _, result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		verifyPostQuantumSignerTestProof(t, keyManager, result.proof, result.verifierClientId, result.epochId, result.exporter)
	}
	if keyManager.postQuantumSigner != nil {
		t.Fatal("the manager kept the expanded key after the proofs")
	}
}

// The cost of one identity proof from the seed: the derivation and the
// signature. Compare BenchmarkPostQuantumIdentityProofKeptKey.
func BenchmarkClientKeyManagerPostQuantumIdentityProof(b *testing.B) {
	keyManager := newPostQuantumSignerTestKeyManager(b, bytes.Repeat([]byte{0x5f}, ed25519.SeedSize))
	verifierClientId := NewId()
	epochId := NewId()
	exporter := bytes.Repeat([]byte{0x61}, protocol.PostQuantumIdentityProofExporterSize)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := keyManager.newPostQuantumIdentityProof(protocol.SequenceRole_SequenceRoleClient, verifierClientId, epochId, exporter); err != nil {
			b.Fatal(err)
		}
	}
}

// The cost of one identity proof with the expanded key kept, as before: the
// signature alone.
func BenchmarkPostQuantumIdentityProofKeptKey(b *testing.B) {
	expanded, err := protocol.NewClientPostQuantumPrivateKey(
		protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87,
		bytes.Repeat([]byte{0x5f}, ed25519.SeedSize),
	)
	if err != nil {
		b.Fatal(err)
	}
	signerClientId := NewId()
	verifierClientId := NewId()
	epochId := NewId()
	exporter := bytes.Repeat([]byte{0x61}, protocol.PostQuantumIdentityProofExporterSize)
	b.ReportAllocs()
	for b.Loop() {
		_, err := protocol.NewPostQuantumIdentityProof(
			protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87,
			expanded,
			protocol.SequenceRole_SequenceRoleClient,
			[16]byte(signerClientId),
			[16]byte(verifierClientId),
			[16]byte(epochId),
			exporter,
		)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// The derivation a proof from the seed adds.
func BenchmarkClientPostQuantumPrivateKeyDerivation(b *testing.B) {
	seed := bytes.Repeat([]byte{0x5f}, ed25519.SeedSize)
	var expanded *mldsa.PrivateKey
	b.ReportAllocs()
	for b.Loop() {
		var err error
		expanded, err = protocol.NewClientPostQuantumPrivateKey(protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87, seed)
		if err != nil {
			b.Fatal(err)
		}
	}
	runtime.KeepAlive(expanded)
}

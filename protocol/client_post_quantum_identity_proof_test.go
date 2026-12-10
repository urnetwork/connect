package protocol

import (
	"bytes"
	"crypto/mldsa"
	"encoding/hex"
	"errors"
	"testing"
)

// A synthetic 32-byte exporter: start, start+1, ... start+31.
func postQuantumIdentityProofTestExporter(start byte) []byte {
	exporter := make([]byte, PostQuantumIdentityProofExporterSize)
	for i := range exporter {
		exporter[i] = start + byte(i)
	}
	return exporter
}

type postQuantumIdentityProofTestCase struct {
	privateKey       *mldsa.PrivateKey
	hash             [32]byte
	signerRole       SequenceRole
	signerClientId   [16]byte
	verifierClientId [16]byte
	epochId          [16]byte
	exporter         []byte
}

func newPostQuantumIdentityProofTestCase(t *testing.T) postQuantumIdentityProofTestCase {
	t.Helper()
	privateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, clientPostQuantumKeyTestSeed(0))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := ClientPostQuantumKeyHash(clientPostQuantumKeyTestKind, privateKey.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return postQuantumIdentityProofTestCase{
		privateKey:       privateKey,
		hash:             hash,
		signerRole:       SequenceRole_SequenceRoleServer,
		signerClientId:   clientPostQuantumKeyTestClientId(0x10),
		verifierClientId: clientPostQuantumKeyTestClientId(0x40),
		epochId:          clientPostQuantumKeyTestClientId(0x70),
		exporter:         postQuantumIdentityProofTestExporter(0xa0),
	}
}

func (self postQuantumIdentityProofTestCase) sign(t *testing.T) *PostQuantumIdentityProof {
	t.Helper()
	proof, err := NewPostQuantumIdentityProof(
		clientPostQuantumKeyTestKind,
		self.privateKey,
		self.signerRole,
		self.signerClientId,
		self.verifierClientId,
		self.epochId,
		self.exporter,
	)
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

func (self postQuantumIdentityProofTestCase) verify(proof *PostQuantumIdentityProof) error {
	key, err := VerifyClientPostQuantumKeyListing(clientPostQuantumKeyTestKind, self.hash, proof.Kind, proof.PublicKey)
	if err != nil {
		return err
	}
	return key.VerifyIdentityProof(proof, self.signerRole, self.signerClientId, self.verifierClientId, self.epochId, self.exporter)
}

// The statement is a wire format: a verifier on another release must rebuild
// the same bytes from the same parts.
func TestPostQuantumIdentityProofStatementVector(t *testing.T) {
	c := newPostQuantumIdentityProofTestCase(t)
	statement, err := postQuantumIdentityProofStatement(clientPostQuantumKeyTestKind, c.signerRole, c.signerClientId, c.verifierClientId, c.epochId, c.exporter)
	if err != nil {
		t.Fatal(err)
	}
	want := hex.EncodeToString([]byte(PostQuantumIdentityProofSchema)) +
		"00" + "01" + "02" +
		"101112131415161718191a1b1c1d1e1f" +
		"404142434445464748494a4b4c4d4e4f" +
		"707172737475767778797a7b7c7d7e7f" +
		"a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf"
	if got := hex.EncodeToString(statement); got != want {
		t.Fatalf("statement\n got %s\nwant %s", got, want)
	}
	if PostQuantumIdentityProofSchema != "urnetwork-sequence-post-quantum-identity-proof-v1" {
		t.Fatalf("schema %s", PostQuantumIdentityProofSchema)
	}
}

// A proof made for one epoch verifies under the listed key, and shows the key
// with its kind's widths. Signing is hedged.
func TestPostQuantumIdentityProofRoundTrip(t *testing.T) {
	c := newPostQuantumIdentityProofTestCase(t)
	proof := c.sign(t)
	if proof.Kind != clientPostQuantumKeyTestKind ||
		len(proof.PublicKey) != mldsa.MLDSA87().PublicKeySize() ||
		len(proof.Signature) != mldsa.MLDSA87().SignatureSize() {
		t.Fatalf("proof shape kind=%d key=%d signature=%d", proof.Kind, len(proof.PublicKey), len(proof.Signature))
	}
	if err := c.verify(proof); err != nil {
		t.Fatal(err)
	}
	again := c.sign(t)
	if bytes.Equal(proof.Signature, again.Signature) {
		t.Fatal("two signatures of one statement are equal; signing is not hedged")
	}
	if err := c.verify(again); err != nil {
		t.Fatal(err)
	}
}

// Every part of the statement binds: a proof moved to another exporter,
// epoch, role or pair of clients is refused with the one error.
func TestPostQuantumIdentityProofRefusesAnotherSession(t *testing.T) {
	c := newPostQuantumIdentityProofTestCase(t)
	proof := c.sign(t)
	changes := map[string]func(*postQuantumIdentityProofTestCase){
		"exporter": func(c *postQuantumIdentityProofTestCase) {
			c.exporter = postQuantumIdentityProofTestExporter(0xa1)
		},
		"epoch": func(c *postQuantumIdentityProofTestCase) {
			c.epochId = clientPostQuantumKeyTestClientId(0x71)
		},
		"unnamed epoch": func(c *postQuantumIdentityProofTestCase) {
			c.epochId = [16]byte{}
		},
		"role": func(c *postQuantumIdentityProofTestCase) {
			c.signerRole = SequenceRole_SequenceRoleClient
		},
		"signer": func(c *postQuantumIdentityProofTestCase) {
			c.signerClientId = clientPostQuantumKeyTestClientId(0x11)
		},
		"verifier": func(c *postQuantumIdentityProofTestCase) {
			c.verifierClientId = clientPostQuantumKeyTestClientId(0x41)
		},
		"swapped clients": func(c *postQuantumIdentityProofTestCase) {
			c.signerClientId, c.verifierClientId = c.verifierClientId, c.signerClientId
		},
	}
	for name, change := range changes {
		changed := c
		change(&changed)
		if err := changed.verify(proof); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A key is trusted only by the listed hash and kind; another key, even with a
// valid signature of its own, and malformed widths are refused.
func TestPostQuantumIdentityProofRefusesUnlistedKey(t *testing.T) {
	c := newPostQuantumIdentityProofTestCase(t)
	other := c
	otherPrivateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, clientPostQuantumKeyTestSeed(1))
	if err != nil {
		t.Fatal(err)
	}
	other.privateKey = otherPrivateKey
	otherProof := other.sign(t)
	if err := c.verify(otherProof); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
		t.Fatalf("another key's proof: %v", err)
	}

	proof := c.sign(t)
	if _, err := VerifyClientPostQuantumKeyListing(ClientPostQuantumKeyKind_ClientPostQuantumKeyNone, c.hash, proof.Kind, proof.PublicKey); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
		t.Fatalf("unknown listed kind: %v", err)
	}
	if _, err := VerifyClientPostQuantumKeyListing(clientPostQuantumKeyTestKind, c.hash, ClientPostQuantumKeyKind_ClientPostQuantumKeyNone, proof.PublicKey); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
		t.Fatalf("other kind: %v", err)
	}
	if _, err := VerifyClientPostQuantumKeyListing(clientPostQuantumKeyTestKind, c.hash, proof.Kind, proof.PublicKey[1:]); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
		t.Fatalf("short key: %v", err)
	}

	key, err := VerifyClientPostQuantumKeyListing(clientPostQuantumKeyTestKind, c.hash, proof.Kind, proof.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if key.Hash() != c.hash || key.Kind() != clientPostQuantumKeyTestKind || !key.Shows(proof) || key.Shows(otherProof) {
		t.Fatal("verified key does not describe the listed key")
	}
	short := &PostQuantumIdentityProof{Kind: proof.Kind, PublicKey: proof.PublicKey, Signature: proof.Signature[1:]}
	if err := key.VerifyIdentityProof(short, c.signerRole, c.signerClientId, c.verifierClientId, c.epochId, c.exporter); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
		t.Fatalf("short signature: %v", err)
	}
	if err := key.VerifyIdentityProof(otherProof, c.signerRole, c.signerClientId, c.verifierClientId, c.epochId, c.exporter); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
		t.Fatalf("proof showing another key: %v", err)
	}
}

// A statement must name a known kind and role, two distinct client ids and a
// 32-byte exporter.
func TestPostQuantumIdentityProofStatementRefusesMalformedParts(t *testing.T) {
	c := newPostQuantumIdentityProofTestCase(t)
	cases := map[string]func() ([]byte, error){
		"kind": func() ([]byte, error) {
			return postQuantumIdentityProofStatement(ClientPostQuantumKeyKind_ClientPostQuantumKeyNone, c.signerRole, c.signerClientId, c.verifierClientId, c.epochId, c.exporter)
		},
		"role": func() ([]byte, error) {
			return postQuantumIdentityProofStatement(clientPostQuantumKeyTestKind, SequenceRole_SequenceRoleUnknown, c.signerClientId, c.verifierClientId, c.epochId, c.exporter)
		},
		"zero signer": func() ([]byte, error) {
			return postQuantumIdentityProofStatement(clientPostQuantumKeyTestKind, c.signerRole, [16]byte{}, c.verifierClientId, c.epochId, c.exporter)
		},
		"same clients": func() ([]byte, error) {
			return postQuantumIdentityProofStatement(clientPostQuantumKeyTestKind, c.signerRole, c.signerClientId, c.signerClientId, c.epochId, c.exporter)
		},
		"exporter": func() ([]byte, error) {
			return postQuantumIdentityProofStatement(clientPostQuantumKeyTestKind, c.signerRole, c.signerClientId, c.verifierClientId, c.epochId, c.exporter[1:])
		},
	}
	for name, statement := range cases {
		if _, err := statement(); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a key of another parameter set cannot sign for this kind
	otherKey, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPostQuantumIdentityProof(clientPostQuantumKeyTestKind, otherKey, c.signerRole, c.signerClientId, c.verifierClientId, c.epochId, c.exporter); !errors.Is(err, ErrPostQuantumIdentityProofInvalid) {
		t.Fatalf("other parameter set: %v", err)
	}
}

// The key lookup api names kinds; the names map back to the kinds.
func TestClientPostQuantumKeyKindFromName(t *testing.T) {
	kind, ok := ClientPostQuantumKeyKindFromName("ml-dsa-87")
	if !ok || kind != ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87 {
		t.Fatalf("ml-dsa-87: %d %t", kind, ok)
	}
	for _, name := range []string{"", "ml-dsa-65", "ML-DSA-87"} {
		if kind, ok := ClientPostQuantumKeyKindFromName(name); ok || kind != ClientPostQuantumKeyKind_ClientPostQuantumKeyNone {
			t.Errorf("%q: %d %t", name, kind, ok)
		}
	}
}

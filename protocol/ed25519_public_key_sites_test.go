// The protocol messages a client signs with a key it chose refuse a
// small-order key. Before VerifyEd25519 each accepted the identity-key
// forgery (R = B, S = 1), which holds over any message.
package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/json"
	"testing"
)

// The identity key and a signature that verifies under it with
// crypto/ed25519 over any message.
func ed25519TestIdentityForgery() ([32]byte, [ed25519.SignatureSize]byte) {
	publicKey := [32]byte{0x01}
	var signature [ed25519.SignatureSize]byte
	copy(signature[:32], ed25519TestBaseEncoding)
	signature[32] = 0x01
	return publicKey, signature
}

func TestProtocolSelfSignedMessagesRefuseSmallOrderKeys(t *testing.T) {
	publicKey, signature := ed25519TestIdentityForgery()

	report, _ := originalCloseReportFixture(t)
	report.PublicKey, report.Signature = publicKey, signature
	if err := report.Verify(); err == nil {
		t.Errorf("original close report verifies under the identity key")
	}

	original, key := inventoryTestOriginal(t)
	raw, err := original.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := SignOriginalCloseInventory(OriginalCloseInventory{DomainHash: original.DomainHash, ClientId: original.ClientId, ContractId: original.ContractId, ReportHash: sha256.Sum256(raw), Sequence: 1, CumulativeAckedBytes: 121, Terminal: true}, key)
	if err != nil {
		t.Fatal(err)
	}
	inventory.PublicKey, inventory.Signature = publicKey, signature
	if _, err := inventory.Bytes(); err == nil {
		t.Errorf("original close inventory verifies under the identity key")
	}

	request, admission, _ := originalContractFixture(t, false, ProvideMode_Public)
	request.PublicKey, request.Signature = publicKey, signature
	if err := request.Verify(t.Context()); err == nil {
		t.Errorf("original contract request verifies under the identity key")
	}
	// the admission names its request, whose key must be the admission's own
	forgedRequest, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	admission.Request = forgedRequest
	admission.PublicKey, admission.Signature = publicKey, signature
	if err := admission.Verify(t.Context()); err == nil {
		t.Errorf("original contract admission verifies under the identity key")
	}

	cut, _, _, _ := wholeWorkProtocolFixture(t)
	cut.PublicKey, cut.Signature = publicKey, signature
	if err := cut.Verify(t.Context()); err == nil {
		t.Errorf("whole-work cut verifies under the identity key")
	}

	enrollment, err := SignOriginalWorkOwnerEnrollment(t.Context(), OriginalWorkOwnerEnrollment{DomainHash: [32]byte{1}, ClientId: [16]byte{2}, Generation: [16]byte{3}}, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{81}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	enrollment.PublicKey, enrollment.Signature = publicKey, signature
	if err := enrollment.Verify(t.Context()); err == nil {
		t.Errorf("whole-work owner enrollment verifies under the identity key")
	}
}

// The post-quantum key's Ed25519 binding: the ML-DSA half is honestly signed,
// so only the Ed25519 half is forged.
func TestClientPostQuantumKeyRefusesSmallOrderEd25519Key(t *testing.T) {
	publicKey, signature := ed25519TestIdentityForgery()
	clientId := [16]byte{0x0c}
	kind := ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	privateKey, err := NewClientPostQuantumPrivateKey(kind, bytes.Repeat([]byte{0x5a}, ed25519.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	postQuantumPublicKey := privateKey.PublicKey().Bytes()
	statement, err := clientPostQuantumKeyBindingBytes(clientId, publicKey[:], kind, postQuantumPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	postQuantumSignature, err := privateKey.Sign(nil, statement, &mldsa.Options{Context: ClientPostQuantumKeyBindingSchema})
	if err != nil {
		t.Fatal(err)
	}
	key := &ClientPostQuantumKey{
		Kind:                        kind,
		PublicKey:                   postQuantumPublicKey,
		Ed25519BindingSignature:     signature[:],
		PostQuantumBindingSignature: postQuantumSignature,
	}
	if err := VerifyClientPostQuantumKey(clientId, publicKey[:], key); err == nil {
		t.Fatalf("post-quantum key binds to the identity Ed25519 key")
	}
}

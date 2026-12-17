// A peer's post-quantum identity proof in the per-peer seal (H6, step 2;
// connect PQ-IDENTITY.md).
//
// After the per-peer TLS handshake each side signs the 32-byte TLS exporter
// with its Ed25519 client key. A side that checks post-quantum identity asks
// its peer to also sign a statement over the same exporter with its ML-DSA
// identity key (`client_post_quantum_key.go`), and to show that key. The
// verifier trusts the key only when its hash equals the hash the platform lists
// beside the peer's Ed25519 key, then checks the signature.
//
// The statement has fixed widths and starts with a version tag, so it has
// exactly one spelling. It names the kind, the signer's session role, both
// client ids, the epoch and the exporter. The exporter is fresh for every TLS
// handshake, so a proof cannot be moved to another session or epoch.
//
// The functions are pure and safe for concurrent use. A
// `VerifiedClientPostQuantumKey` is immutable and may be shared.
package protocol

import (
	"bytes"
	"crypto/mldsa"
	"errors"
	"fmt"
)

const (
	// The tag of the statement a post-quantum identity proof signs, and the
	// ML-DSA context of the signature.
	PostQuantumIdentityProofSchema = "urnetwork-sequence-post-quantum-identity-proof-v1"

	// The width of the TLS exporter output the statement names.
	PostQuantumIdentityProofExporterSize = 32
)

// One error for every reason a proof or a listed key fails, so that no caller
// branches on why.
var ErrPostQuantumIdentityProofInvalid = errors.New("post-quantum identity proof is invalid")

// Converts a kind name from the key lookup api ("ml-dsa-87") to its kind. False
// for a name this build does not know.
func ClientPostQuantumKeyKindFromName(name string) (ClientPostQuantumKeyKind, bool) {
	for _, kind := range []ClientPostQuantumKeyKind{
		ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87,
	} {
		if ClientPostQuantumKeyKindName(kind) == name {
			return kind, true
		}
	}
	return ClientPostQuantumKeyKind_ClientPostQuantumKeyNone, false
}

// The statement: tag, zero byte, kind, signer role, signer client id, verifier
// client id, epoch id, exporter. Each part has the one width its kind allows.
func postQuantumIdentityProofStatement(
	kind ClientPostQuantumKeyKind,
	signerRole SequenceRole,
	signerClientId [16]byte,
	verifierClientId [16]byte,
	epochId [16]byte,
	exporter []byte,
) ([]byte, error) {
	if _, _, ok := clientPostQuantumKeyParameters(kind); !ok {
		return nil, fmt.Errorf("%w: unknown kind %d", ErrPostQuantumIdentityProofInvalid, kind)
	}
	switch signerRole {
	case SequenceRole_SequenceRoleClient, SequenceRole_SequenceRoleServer:
	default:
		return nil, fmt.Errorf("%w: signer role %d", ErrPostQuantumIdentityProofInvalid, signerRole)
	}
	if signerClientId == ([16]byte{}) || verifierClientId == ([16]byte{}) || signerClientId == verifierClientId {
		return nil, fmt.Errorf("%w: client ids", ErrPostQuantumIdentityProofInvalid)
	}
	if len(exporter) != PostQuantumIdentityProofExporterSize {
		return nil, fmt.Errorf("%w: exporter width %d", ErrPostQuantumIdentityProofInvalid, len(exporter))
	}
	data := make([]byte, 0, len(PostQuantumIdentityProofSchema)+1+1+1+16+16+16+len(exporter))
	data = append(data, PostQuantumIdentityProofSchema...)
	data = append(data, 0)
	// every known kind and role is below 256
	data = append(data, byte(kind))
	data = append(data, byte(signerRole))
	data = append(data, signerClientId[:]...)
	data = append(data, verifierClientId[:]...)
	data = append(data, epochId[:]...)
	data = append(data, exporter...)
	return data, nil
}

// Signs the statement for one epoch with the signer's post-quantum identity key
// and shows the key. The signature is hedged (FIPS 204), so two calls give
// different signatures of the same statement.
func NewPostQuantumIdentityProof(
	kind ClientPostQuantumKeyKind,
	privateKey *mldsa.PrivateKey,
	signerRole SequenceRole,
	signerClientId [16]byte,
	verifierClientId [16]byte,
	epochId [16]byte,
	exporter []byte,
) (*PostQuantumIdentityProof, error) {
	parameters, _, ok := clientPostQuantumKeyParameters(kind)
	if !ok {
		return nil, fmt.Errorf("%w: unknown kind %d", ErrPostQuantumIdentityProofInvalid, kind)
	}
	if privateKey == nil || privateKey.PublicKey().Parameters() != parameters {
		return nil, fmt.Errorf("%w: private key of another kind", ErrPostQuantumIdentityProofInvalid)
	}
	statement, err := postQuantumIdentityProofStatement(kind, signerRole, signerClientId, verifierClientId, epochId, exporter)
	if err != nil {
		return nil, err
	}
	signature, err := privateKey.Sign(nil, statement, &mldsa.Options{Context: PostQuantumIdentityProofSchema})
	if err != nil {
		return nil, err
	}
	return &PostQuantumIdentityProof{
		Kind:      kind,
		PublicKey: privateKey.PublicKey().Bytes(),
		Signature: signature,
	}, nil
}

// A post-quantum public key whose hash matched the one the platform lists for a
// peer, parsed once. A session keeps it across epochs, so a rekey checks only
// its new signature.
type VerifiedClientPostQuantumKey struct {
	kind      ClientPostQuantumKeyKind
	hash      [32]byte
	encoded   []byte
	publicKey *mldsa.PublicKey
}

func (self *VerifiedClientPostQuantumKey) Kind() ClientPostQuantumKeyKind {
	return self.kind
}

func (self *VerifiedClientPostQuantumKey) Hash() [32]byte {
	return self.hash
}

// Checks that publicKey is the key the platform lists as (listedKind,
// listedHash): the kinds must be equal, the key must have the kind's width and
// encoding, and its hash (`ClientPostQuantumKeyHash`) must equal listedHash.
func VerifyClientPostQuantumKeyListing(
	listedKind ClientPostQuantumKeyKind,
	listedHash [32]byte,
	kind ClientPostQuantumKeyKind,
	publicKey []byte,
) (*VerifiedClientPostQuantumKey, error) {
	parameters, _, ok := clientPostQuantumKeyParameters(listedKind)
	if !ok {
		return nil, fmt.Errorf("%w: listed kind %d is unknown", ErrPostQuantumIdentityProofInvalid, listedKind)
	}
	if kind != listedKind {
		return nil, fmt.Errorf("%w: kind %d is not the listed kind %d", ErrPostQuantumIdentityProofInvalid, kind, listedKind)
	}
	hash, err := ClientPostQuantumKeyHash(kind, publicKey)
	if err != nil {
		return nil, fmt.Errorf("%w: key width", ErrPostQuantumIdentityProofInvalid)
	}
	if hash != listedHash {
		return nil, fmt.Errorf("%w: key hash differs from the listed hash", ErrPostQuantumIdentityProofInvalid)
	}
	parsed, err := mldsa.NewPublicKey(parameters, publicKey)
	if err != nil {
		return nil, fmt.Errorf("%w: key encoding", ErrPostQuantumIdentityProofInvalid)
	}
	return &VerifiedClientPostQuantumKey{
		kind:      kind,
		hash:      hash,
		encoded:   bytes.Clone(publicKey),
		publicKey: parsed,
	}, nil
}

// Whether proof shows this key, by kind and encoding.
func (self *VerifiedClientPostQuantumKey) Shows(proof *PostQuantumIdentityProof) bool {
	return proof != nil && proof.Kind == self.kind && bytes.Equal(proof.PublicKey, self.encoded)
}

// Checks proof's signature of the statement for one epoch under this key. The
// proof must show this key (`Shows`) and carry a signature of the kind's width.
func (self *VerifiedClientPostQuantumKey) VerifyIdentityProof(
	proof *PostQuantumIdentityProof,
	signerRole SequenceRole,
	signerClientId [16]byte,
	verifierClientId [16]byte,
	epochId [16]byte,
	exporter []byte,
) error {
	if !self.Shows(proof) {
		return fmt.Errorf("%w: proof shows another key", ErrPostQuantumIdentityProofInvalid)
	}
	parameters, _, _ := clientPostQuantumKeyParameters(self.kind)
	if len(proof.Signature) != parameters.SignatureSize() {
		return fmt.Errorf("%w: signature width %d", ErrPostQuantumIdentityProofInvalid, len(proof.Signature))
	}
	statement, err := postQuantumIdentityProofStatement(self.kind, signerRole, signerClientId, verifierClientId, epochId, exporter)
	if err != nil {
		return err
	}
	if err := mldsa.Verify(self.publicKey, statement, proof.Signature, &mldsa.Options{Context: PostQuantumIdentityProofSchema}); err != nil {
		return fmt.Errorf("%w: signature", ErrPostQuantumIdentityProofInvalid)
	}
	return nil
}

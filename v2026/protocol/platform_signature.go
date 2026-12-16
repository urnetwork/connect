// The platform's post-quantum signatures beside its classical ones (G6, G8;
// connect PLATFORM-AUTH.md §11, §12).
//
// Two online signing keys of the platform, each certified by a pinned root for
// a purpose of its own (platform_auth.go):
//   - the key-history signer (PlatformKeyPurposeKeyHistory) attests the head
//     of a client's signed key registration history. The history is a SHA-256
//     hash chain, so one attestation of its head covers every generation before
//     it (G6);
//   - the extender directory signer (PlatformKeyPurposeExtenderDirectory) signs
//     each directory record and revocation, the same body bytes the Ed25519
//     root signs (G8).
//
// Each signed statement has fixed widths and starts with a version tag, which
// is also the ML-DSA context of its signature, so a signature made for one kind
// of statement verifies for no other, and each names the certificate of the key
// that signs it, so a signature cannot be moved under another certificate.
//
// The functions are pure and safe for concurrent use.
package protocol

import (
	"bytes"
	"crypto/mldsa"
	"encoding/binary"
	"errors"
)

const (
	// The tag of a key-history attestation, and the ML-DSA context of its
	// signature.
	KeyHistoryAttestationSchema = "urnetwork-key-history-attestation-v1"
	// The tag of an extender directory proof's statement, and the ML-DSA
	// context of its signature.
	ExtenderDirectoryProofSchema = "urnetwork-extender-directory-proof-v1"

	// The version byte of a directory proof on the wire.
	ExtenderDirectoryProofVersion = 1
	// The largest directory proof the wire carries, and the largest body a
	// proof signs: a record body is a few hundred bytes.
	ExtenderDirectoryProofMaxSize     = 8 * 1024
	ExtenderDirectoryProofMaxBodySize = 16 * 1024

	KeyHistoryDomainDigestSize = 32
	KeyHistoryClientIdSize     = 16
	KeyHistoryHeadHashSize     = 32
)

// What a directory proof signs: a record body or a revocation body.
const (
	ExtenderDirectoryKindRecord     uint8 = 1
	ExtenderDirectoryKindRevocation uint8 = 2
)

// Why a signature failed, beside the reasons of a failed certificate
// (PlatformAuthReason...): the signature does not verify under the certified
// key over this statement.
const PlatformAuthReasonSignature = "signature"

// What the key-history signer attests: one client's signed registration
// history, by its head. The head's content hash is SHA-256 over the head's
// canonical stored bytes, which name the content hash of the generation
// before, and so on to generation 1.
type KeyHistoryAttestation struct {
	// the digest of the history's deployment domain
	DomainDigest [KeyHistoryDomainDigestSize]byte
	ClientId     [KeyHistoryClientIdSize]byte
	// the head's generation
	Generation uint64
	// SHA-256 over the head's canonical bytes
	HeadHash [KeyHistoryHeadHashSize]byte
}

// The statement the key-history signer signs: tag, zero byte, the signer's
// certificate hash, the domain digest, the client id, the head's generation
// (8 bytes, big-endian) and the head's hash.
func keyHistoryAttestationStatement(certificateHash [PlatformCertificateHashSize]byte, attestation *KeyHistoryAttestation) ([]byte, error) {
	if attestation == nil || attestation.Generation == 0 {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "no generation")
	}
	data := make([]byte, 0, len(KeyHistoryAttestationSchema)+1+PlatformCertificateHashSize+KeyHistoryDomainDigestSize+KeyHistoryClientIdSize+8+KeyHistoryHeadHashSize)
	data = append(data, KeyHistoryAttestationSchema...)
	data = append(data, 0)
	data = append(data, certificateHash[:]...)
	data = append(data, attestation.DomainDigest[:]...)
	data = append(data, attestation.ClientId[:]...)
	data = binary.BigEndian.AppendUint64(data, attestation.Generation)
	data = append(data, attestation.HeadHash[:]...)
	return data, nil
}

// Signs an attestation with the key-history signer whose certificate has
// certificateHash. The signature is hedged (FIPS 204).
func SignKeyHistoryAttestation(signer *mldsa.PrivateKey, certificateHash [PlatformCertificateHashSize]byte, attestation *KeyHistoryAttestation) ([]byte, error) {
	if signer == nil {
		return nil, errors.New("no signer")
	}
	statement, err := keyHistoryAttestationStatement(certificateHash, attestation)
	if err != nil {
		return nil, err
	}
	return signer.Sign(nil, statement, &mldsa.Options{Context: KeyHistoryAttestationSchema})
}

// Checks an attestation's signature under a key-history signer's verified
// certificate. A certificate of another purpose fails, whatever was asked of
// it when it was verified.
func (self *VerifiedPlatformCertificate) VerifyKeyHistoryAttestation(attestation *KeyHistoryAttestation, signature []byte) error {
	if self.certificate.Purpose != PlatformKeyPurposeKeyHistory {
		return newPlatformAuthError(PlatformAuthReasonPurpose, "purpose %s, not %s", PlatformKeyPurposeName(self.certificate.Purpose), PlatformKeyPurposeName(PlatformKeyPurposeKeyHistory))
	}
	parameters, _ := platformKeyParameters(self.certificate.KeyKind)
	if len(signature) != parameters.SignatureSize() {
		return newPlatformAuthError(PlatformAuthReasonMalformed, "signature width %d", len(signature))
	}
	statement, err := keyHistoryAttestationStatement(self.hash, attestation)
	if err != nil {
		return err
	}
	if err := mldsa.Verify(self.publicKey, statement, signature, &mldsa.Options{Context: KeyHistoryAttestationSchema}); err != nil {
		return newPlatformAuthError(PlatformAuthReasonSignature, "certificate %x", self.hash[:8])
	}
	return nil
}

// A directory proof on the wire: the signer's certificate hash and the
// signature over the statement of one record or revocation body.
type ExtenderDirectoryProof struct {
	CertificateHash [PlatformCertificateHashSize]byte
	Signature       []byte
}

// version, certificate hash, then the signature (2-byte length and bytes).
func (self *ExtenderDirectoryProof) Encode() ([]byte, error) {
	if len(self.Signature) == 0 || ExtenderDirectoryProofMaxSize < 1+PlatformCertificateHashSize+2+len(self.Signature) {
		return nil, errors.New("proof part out of range")
	}
	data := make([]byte, 0, 1+PlatformCertificateHashSize+2+len(self.Signature))
	data = append(data, ExtenderDirectoryProofVersion)
	data = append(data, self.CertificateHash[:]...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(self.Signature)))
	data = append(data, self.Signature...)
	return data, nil
}

// Reads a directory proof.
func ParseExtenderDirectoryProof(encoded []byte) (*ExtenderDirectoryProof, error) {
	if ExtenderDirectoryProofMaxSize < len(encoded) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "proof of %d bytes", len(encoded))
	}
	reader := platformAuthReader{data: encoded}
	if version := reader.readByte(); version != ExtenderDirectoryProofVersion {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "proof version %d", version)
	}
	proof := &ExtenderDirectoryProof{}
	reader.readInto(proof.CertificateHash[:])
	signatureLength := int(reader.readUint16())
	proof.Signature = bytes.Clone(reader.read(signatureLength))
	if reader.failed || reader.offset != len(encoded) || len(proof.Signature) == 0 {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "proof truncated or overlong")
	}
	return proof, nil
}

// The statement the directory signer signs: tag, zero byte, the signer's
// certificate hash, the kind, and the body as the Ed25519 root signs it.
func extenderDirectoryProofStatement(certificateHash [PlatformCertificateHashSize]byte, kind uint8, body []byte) ([]byte, error) {
	switch kind {
	case ExtenderDirectoryKindRecord, ExtenderDirectoryKindRevocation:
	default:
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "kind %d", kind)
	}
	if len(body) == 0 || ExtenderDirectoryProofMaxBodySize < len(body) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "body of %d bytes", len(body))
	}
	data := make([]byte, 0, len(ExtenderDirectoryProofSchema)+1+PlatformCertificateHashSize+1+len(body))
	data = append(data, ExtenderDirectoryProofSchema...)
	data = append(data, 0)
	data = append(data, certificateHash[:]...)
	data = append(data, kind)
	data = append(data, body...)
	return data, nil
}

// Signs one record or revocation body with the directory signer whose
// certificate has certificateHash, and returns the encoded proof. The
// signature is hedged (FIPS 204).
func SignExtenderDirectoryProof(signer *mldsa.PrivateKey, certificateHash [PlatformCertificateHashSize]byte, kind uint8, body []byte) ([]byte, error) {
	if signer == nil {
		return nil, errors.New("no signer")
	}
	statement, err := extenderDirectoryProofStatement(certificateHash, kind, body)
	if err != nil {
		return nil, err
	}
	signature, err := signer.Sign(nil, statement, &mldsa.Options{Context: ExtenderDirectoryProofSchema})
	if err != nil {
		return nil, err
	}
	return (&ExtenderDirectoryProof{
		CertificateHash: certificateHash,
		Signature:       signature,
	}).Encode()
}

// Checks a directory proof's signature over one body under a directory
// signer's verified certificate, whose hash the proof must name. A
// certificate of another purpose fails, whatever was asked of it when it was
// verified.
func (self *VerifiedPlatformCertificate) VerifyExtenderDirectoryProof(kind uint8, body []byte, proof *ExtenderDirectoryProof) error {
	if self.certificate.Purpose != PlatformKeyPurposeExtenderDirectory {
		return newPlatformAuthError(PlatformAuthReasonPurpose, "purpose %s, not %s", PlatformKeyPurposeName(self.certificate.Purpose), PlatformKeyPurposeName(PlatformKeyPurposeExtenderDirectory))
	}
	if proof == nil || proof.CertificateHash != self.hash {
		return newPlatformAuthError(PlatformAuthReasonUnknownCertificate, "the proof names another certificate")
	}
	parameters, _ := platformKeyParameters(self.certificate.KeyKind)
	if len(proof.Signature) != parameters.SignatureSize() {
		return newPlatformAuthError(PlatformAuthReasonMalformed, "signature width %d", len(proof.Signature))
	}
	statement, err := extenderDirectoryProofStatement(self.hash, kind, body)
	if err != nil {
		return err
	}
	if err := mldsa.Verify(self.publicKey, statement, proof.Signature, &mldsa.Options{Context: ExtenderDirectoryProofSchema}); err != nil {
		return newPlatformAuthError(PlatformAuthReasonSignature, "certificate %x", self.hash[:8])
	}
	return nil
}

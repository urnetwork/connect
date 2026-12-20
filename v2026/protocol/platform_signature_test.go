package protocol

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

// A signer certificate of a purpose for signerKey, certified for 72 hours
// from an hour before the test's clock.
func testSignerCertificate(t *testing.T, root *mldsa.PrivateKey, signerKey *mldsa.PrivateKey, purpose PlatformKeyPurpose) []byte {
	t.Helper()
	encoded, err := SignPlatformCertificate(root, &PlatformCertificate{
		Serial:    [PlatformCertificateSerialSize]byte{0xb0, byte(purpose)},
		Purpose:   purpose,
		NotBefore: testPlatformNow.Add(-1 * time.Hour),
		NotAfter:  testPlatformNow.Add(71 * time.Hour),
		Names:     []string{PlatformKeyPurposeName(purpose)},
		KeyKind:   PlatformKeyKindMlDsa87,
		PublicKey: signerKey.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func testKeyHistoryAttestation() *KeyHistoryAttestation {
	attestation := &KeyHistoryAttestation{
		Generation: 2,
	}
	for i := range attestation.DomainDigest {
		attestation.DomainDigest[i] = 0xd0 + byte(i)
	}
	for i := range attestation.ClientId {
		attestation.ClientId[i] = 0x10 + byte(i)
	}
	for i := range attestation.HeadHash {
		attestation.HeadHash[i] = 0x60 + byte(i)
	}
	return attestation
}

// A key-history attestation by a certified signer verifies, and one for any
// other head, generation, client or domain does not.
func TestKeyHistoryAttestationVerifies(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	signerKey := testPlatformKey(t, 0x51)
	roots := testPlatformRoots(t, root)
	verified, err := roots.VerifyCertificate(testSignerCertificate(t, root, signerKey, PlatformKeyPurposeKeyHistory), PlatformKeyPurposeKeyHistory, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	attestation := testKeyHistoryAttestation()
	signature, err := SignKeyHistoryAttestation(signerKey, verified.Hash(), attestation)
	if err != nil {
		t.Fatal(err)
	}
	if err := verified.VerifyKeyHistoryAttestation(attestation, signature); err != nil {
		t.Fatalf("the attestation: %v", err)
	}

	for _, change := range []func(attestation *KeyHistoryAttestation){
		func(attestation *KeyHistoryAttestation) { attestation.HeadHash[0] ^= 0x01 },
		func(attestation *KeyHistoryAttestation) { attestation.Generation += 1 },
		func(attestation *KeyHistoryAttestation) { attestation.ClientId[15] ^= 0x01 },
		func(attestation *KeyHistoryAttestation) { attestation.DomainDigest[31] ^= 0x01 },
	} {
		other := testKeyHistoryAttestation()
		change(other)
		requirePlatformAuthReason(t, verified.VerifyKeyHistoryAttestation(other, signature), PlatformAuthReasonSignature)
	}
	signature[0] ^= 0x01
	requirePlatformAuthReason(t, verified.VerifyKeyHistoryAttestation(attestation, signature), PlatformAuthReasonSignature)
	requirePlatformAuthReason(t, verified.VerifyKeyHistoryAttestation(attestation, signature[:100]), PlatformAuthReasonMalformed)
}

// A signature made under one certificate does not verify under another
// certificate of the same key: the statement names its certificate.
func TestKeyHistoryAttestationNamesItsCertificate(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	signerKey := testPlatformKey(t, 0x51)
	roots := testPlatformRoots(t, root)
	first, err := roots.VerifyCertificate(testSignerCertificate(t, root, signerKey, PlatformKeyPurposeKeyHistory), PlatformKeyPurposeKeyHistory, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	// the same key, certified again: another serial, another hash
	second, err := roots.VerifyCertificate(testSignerCertificate(t, root, signerKey, PlatformKeyPurposeKeyHistory), PlatformKeyPurposeKeyHistory, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	if first.Hash() == second.Hash() {
		t.Fatal("two certifications have one hash")
	}
	signature, err := SignKeyHistoryAttestation(signerKey, first.Hash(), testKeyHistoryAttestation())
	if err != nil {
		t.Fatal(err)
	}
	requirePlatformAuthReason(t, second.VerifyKeyHistoryAttestation(testKeyHistoryAttestation(), signature), PlatformAuthReasonSignature)
}

// A key certified for one purpose signs for no other: a directory signer's
// attestation of a history, and a key-history signer's directory proof, fail
// for their purpose, and so does a server key's.
func TestPlatformSignaturesHoldTheirPurpose(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	signerKey := testPlatformKey(t, 0x51)
	roots := testPlatformRoots(t, root)
	directory, err := roots.VerifyCertificate(testSignerCertificate(t, root, signerKey, PlatformKeyPurposeExtenderDirectory), PlatformKeyPurposeExtenderDirectory, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	keyHistory, err := roots.VerifyCertificate(testSignerCertificate(t, root, signerKey, PlatformKeyPurposeKeyHistory), PlatformKeyPurposeKeyHistory, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	server, err := roots.VerifyCertificate(testSignerCertificate(t, root, signerKey, PlatformKeyPurposeServer), PlatformKeyPurposeServer, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}

	attestationSignature, err := SignKeyHistoryAttestation(signerKey, directory.Hash(), testKeyHistoryAttestation())
	if err != nil {
		t.Fatal(err)
	}
	requirePlatformAuthReason(t, directory.VerifyKeyHistoryAttestation(testKeyHistoryAttestation(), attestationSignature), PlatformAuthReasonPurpose)
	requirePlatformAuthReason(t, server.VerifyKeyHistoryAttestation(testKeyHistoryAttestation(), attestationSignature), PlatformAuthReasonPurpose)

	body := []byte("a record body")
	encodedProof, err := SignExtenderDirectoryProof(signerKey, keyHistory.Hash(), ExtenderDirectoryKindRecord, body)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := ParseExtenderDirectoryProof(encodedProof)
	if err != nil {
		t.Fatal(err)
	}
	requirePlatformAuthReason(t, keyHistory.VerifyExtenderDirectoryProof(ExtenderDirectoryKindRecord, body, proof), PlatformAuthReasonPurpose)
	requirePlatformAuthReason(t, server.VerifyExtenderDirectoryProof(ExtenderDirectoryKindRecord, body, proof), PlatformAuthReasonPurpose)
}

// Every certificate lives at most a week, whatever its purpose.
func TestPlatformSignerCertificateLivesAtMostAWeek(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	signerKey := testPlatformKey(t, 0x51)
	roots := testPlatformRoots(t, root)
	for _, purpose := range []PlatformKeyPurpose{PlatformKeyPurposeKeyHistory, PlatformKeyPurposeExtenderDirectory} {
		encoded, err := SignPlatformCertificate(root, &PlatformCertificate{
			Purpose:   purpose,
			NotBefore: testPlatformNow.Add(-1 * time.Hour),
			NotAfter:  testPlatformNow.Add(7 * 24 * time.Hour),
			Names:     []string{PlatformKeyPurposeName(purpose)},
			KeyKind:   PlatformKeyKindMlDsa87,
			PublicKey: signerKey.PublicKey().Bytes(),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = roots.VerifyCertificate(encoded, purpose, testPlatformNow, 0)
		requirePlatformAuthReason(t, err, PlatformAuthReasonPurpose)
	}
}

// A directory proof verifies for the body and kind it signed, through the
// wire encoding, and for no other body, kind or certificate.
func TestExtenderDirectoryProofVerifies(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	signerKey := testPlatformKey(t, 0x61)
	roots := testPlatformRoots(t, root)
	verified, err := roots.VerifyCertificate(testSignerCertificate(t, root, signerKey, PlatformKeyPurposeExtenderDirectory), PlatformKeyPurposeExtenderDirectory, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("a record body, as the root signs it")
	encodedProof, err := SignExtenderDirectoryProof(signerKey, verified.Hash(), ExtenderDirectoryKindRecord, body)
	if err != nil {
		t.Fatal(err)
	}
	if len(encodedProof) != 1+PlatformCertificateHashSize+2+mldsa.MLDSA87SignatureSize {
		t.Fatalf("proof is %d bytes", len(encodedProof))
	}
	proof, err := ParseExtenderDirectoryProof(encodedProof)
	if err != nil {
		t.Fatal(err)
	}
	if err := verified.VerifyExtenderDirectoryProof(ExtenderDirectoryKindRecord, body, proof); err != nil {
		t.Fatalf("the proof: %v", err)
	}
	requirePlatformAuthReason(t, verified.VerifyExtenderDirectoryProof(ExtenderDirectoryKindRevocation, body, proof), PlatformAuthReasonSignature)
	requirePlatformAuthReason(t, verified.VerifyExtenderDirectoryProof(ExtenderDirectoryKindRecord, append(bytes.Clone(body), 0), proof), PlatformAuthReasonSignature)
	requirePlatformAuthReason(t, verified.VerifyExtenderDirectoryProof(9, body, proof), PlatformAuthReasonMalformed)

	otherHash := *proof
	otherHash.CertificateHash[0] ^= 0x01
	requirePlatformAuthReason(t, verified.VerifyExtenderDirectoryProof(ExtenderDirectoryKindRecord, body, &otherHash), PlatformAuthReasonUnknownCertificate)

	for _, malformed := range [][]byte{
		nil,
		encodedProof[:len(encodedProof)-1],
		append(bytes.Clone(encodedProof), 0),
		append([]byte{2}, encodedProof[1:]...),
	} {
		_, err := ParseExtenderDirectoryProof(malformed)
		requirePlatformAuthReason(t, err, PlatformAuthReasonMalformed)
	}
}

// The golden vector: fixed keys, serial and dates, signed deterministically.
// Any change to a statement's encoding or tag changes these digests, so a
// change of format is always on purpose (and needs a new tag).
func TestPlatformSignatureGoldenVector(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	keyHistoryKey := testPlatformKey(t, 0x51)
	directoryKey := testPlatformKey(t, 0x61)
	notBefore := time.Date(2026, 12, 10, 0, 20, 0, 0, time.UTC)
	notAfter := notBefore.Add(72 * time.Hour)
	signCertificate := func(signerKey *mldsa.PrivateKey, purpose PlatformKeyPurpose) []byte {
		encoded, err := signPlatformCertificate(root, &PlatformCertificate{
			Serial:    [PlatformCertificateSerialSize]byte{0xb0, 0xb1, 0xb2, byte(purpose)},
			Purpose:   purpose,
			NotBefore: notBefore,
			NotAfter:  notAfter,
			Names:     []string{PlatformKeyPurposeName(purpose)},
			KeyKind:   PlatformKeyKindMlDsa87,
			PublicKey: signerKey.PublicKey().Bytes(),
		}, func(message []byte, options *mldsa.Options) ([]byte, error) {
			return root.SignDeterministic(message, options)
		})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	keyHistoryCertificateHash := PlatformCertificateHash(signCertificate(keyHistoryKey, PlatformKeyPurposeKeyHistory))
	directoryCertificateHash := PlatformCertificateHash(signCertificate(directoryKey, PlatformKeyPurposeExtenderDirectory))

	attestationStatement, err := keyHistoryAttestationStatement(keyHistoryCertificateHash, testKeyHistoryAttestation())
	if err != nil {
		t.Fatal(err)
	}
	attestationSignature, err := keyHistoryKey.SignDeterministic(attestationStatement, &mldsa.Options{Context: KeyHistoryAttestationSchema})
	if err != nil {
		t.Fatal(err)
	}
	proofStatement, err := extenderDirectoryProofStatement(directoryCertificateHash, ExtenderDirectoryKindRevocation, []byte("a revocation body"))
	if err != nil {
		t.Fatal(err)
	}
	proofSignature, err := directoryKey.SignDeterministic(proofStatement, &mldsa.Options{Context: ExtenderDirectoryProofSchema})
	if err != nil {
		t.Fatal(err)
	}
	encodedProof, err := (&ExtenderDirectoryProof{CertificateHash: directoryCertificateHash, Signature: proofSignature}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	digest := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	for _, c := range []struct {
		name string
		got  string
		want string
	}{
		{name: "key-history certificate", got: hex.EncodeToString(keyHistoryCertificateHash[:]), want: platformSignatureGoldenKeyHistoryCertificateHash},
		{name: "directory certificate", got: hex.EncodeToString(directoryCertificateHash[:]), want: platformSignatureGoldenDirectoryCertificateHash},
		{name: "attestation statement", got: digest(attestationStatement), want: platformSignatureGoldenAttestationStatementDigest},
		{name: "attestation signature", got: digest(attestationSignature), want: platformSignatureGoldenAttestationSignatureDigest},
		{name: "proof statement", got: digest(proofStatement), want: platformSignatureGoldenProofStatementDigest},
		{name: "proof", got: digest(encodedProof), want: platformSignatureGoldenProofDigest},
	} {
		if c.got != c.want {
			t.Errorf("%s = %s, want %s", c.name, c.got, c.want)
		}
	}
	if len(attestationStatement) != len(KeyHistoryAttestationSchema)+1+32+32+16+8+32 {
		t.Errorf("attestation statement is %d bytes", len(attestationStatement))
	}
}

const (
	platformSignatureGoldenKeyHistoryCertificateHash  = "62a15b25229a974835f24ce77626c158736d8afa468cfdd1e359bd6fe55c440f"
	platformSignatureGoldenDirectoryCertificateHash   = "b9a25bab7ab026d66957c5094e90b3bdc4ba7f5ed42c1b81c9f84900d47daa35"
	platformSignatureGoldenAttestationStatementDigest = "fafc67d3b9e58d3015c523b3b8349ed8203b2b505a1eeef8e7b81d6c444451f2"
	platformSignatureGoldenAttestationSignatureDigest = "81041dd85ed87a1f380a48ad3b3f675c5ea068012f7d0027cd6258f62c82eb1c"
	platformSignatureGoldenProofStatementDigest       = "81527a6c59f115eeab267d965c31835025bba1de9c6a9fede934fb74c4185063"
	platformSignatureGoldenProofDigest                = "e45f68501cf5bd96b9f0fc56f4f9995116f7e5c2a2edab560cf1cb37cb0cf017"
)

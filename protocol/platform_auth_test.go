package protocol

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

// A test key from a fixed seed: seedByte, seedByte+1, ... Test only; the
// seeds are visibly synthetic.
func testPlatformKey(t *testing.T, seedByte byte) *mldsa.PrivateKey {
	t.Helper()
	seed := make([]byte, mldsa.PrivateKeySize)
	for i := range seed {
		seed[i] = seedByte + byte(i)
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testPlatformRoots(t *testing.T, keys ...*mldsa.PrivateKey) *PlatformRoots {
	t.Helper()
	rootKeys := []PlatformRootKey{}
	for _, key := range keys {
		rootKeys = append(rootKeys, PlatformRootKey{
			Kind:      PlatformKeyKindMlDsa87,
			PublicKey: key.PublicKey().Bytes(),
		})
	}
	roots, err := NewPlatformRoots(rootKeys...)
	if err != nil {
		t.Fatal(err)
	}
	return roots
}

// The test's clock: 2026-12-09T12:00:00Z.
var testPlatformNow = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func testServerCertificate(serverKey *mldsa.PrivateKey, notBefore time.Time, notAfter time.Time) *PlatformCertificate {
	return &PlatformCertificate{
		Serial:    [PlatformCertificateSerialSize]byte{0xa0, 0xa1, 0xa2, 0xa3},
		Purpose:   PlatformKeyPurposeServer,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		Names:     []string{PlatformServiceApi, PlatformServiceConnect},
		KeyKind:   PlatformKeyKindMlDsa87,
		PublicKey: serverKey.PublicKey().Bytes(),
	}
}

func testExporter(fill byte) []byte {
	return bytes.Repeat([]byte{fill}, PlatformAuthExporterSize)
}

func requirePlatformAuthReason(t *testing.T, err error, reason string) {
	t.Helper()
	if !errors.Is(err, ErrPlatformAuthInvalid) {
		t.Fatalf("err = %v, want ErrPlatformAuthInvalid (%s)", err, reason)
	}
	if got := PlatformAuthErrorReason(err); got != reason {
		t.Fatalf("reason = %s (%v), want %s", got, err, reason)
	}
}

// A certificate signed by a pinned root and a proof over the client's own
// exporter both pass, through the wire encoding.
func TestPlatformAuthValidChainAndProofPass(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	serverKey := testPlatformKey(t, 0x41)
	roots := testPlatformRoots(t, root)
	encodedCertificate, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	certificateHash := PlatformCertificateHash(encodedCertificate)
	exporter := testExporter(0x5a)
	signature, err := SignPlatformAuthProof(serverKey, certificateHash, PlatformServiceConnect, exporter)
	if err != nil {
		t.Fatal(err)
	}
	encodedProof, err := (&PlatformAuthProof{
		CertificateHash: certificateHash,
		Certificate:     encodedCertificate,
		Signature:       signature,
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}

	proof, err := ParsePlatformAuthProof(encodedProof)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := roots.VerifyCertificate(proof.Certificate, PlatformKeyPurposeServer, testPlatformNow, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if verified.Hash() != certificateHash {
		t.Fatal("verified certificate hash differs")
	}
	if err := verified.VerifyProof(PlatformServiceConnect, exporter, proof.Signature); err != nil {
		t.Fatal(err)
	}
	// the certificate's issuer is the root
	rootKeyId, err := PlatformKeyId(PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if verified.Certificate().IssuerKeyId != rootKeyId {
		t.Fatal("issuer key id is not the root's")
	}
}

// An expired server certificate fails, and so does one not yet valid; the
// allowance for the client's clock is honored on both ends.
func TestPlatformAuthExpiredServerCertificateFails(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	serverKey := testPlatformKey(t, 0x41)
	roots := testPlatformRoots(t, root)
	skew := 10 * time.Minute

	expired, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-73*time.Hour), testPlatformNow.Add(-1*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = roots.VerifyCertificate(expired, PlatformKeyPurposeServer, testPlatformNow, skew)
	requirePlatformAuthReason(t, err, PlatformAuthReasonExpired)

	notYetValid, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(1*time.Hour), testPlatformNow.Add(73*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = roots.VerifyCertificate(notYetValid, PlatformKeyPurposeServer, testPlatformNow, skew)
	requirePlatformAuthReason(t, err, PlatformAuthReasonNotYetValid)

	// within the allowance either way
	edge, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-72*time.Hour), testPlatformNow.Add(-5*time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roots.VerifyCertificate(edge, PlatformKeyPurposeServer, testPlatformNow, skew); err != nil {
		t.Fatalf("a certificate 5 minutes past its end, within 10 minutes' allowance: %v", err)
	}
	if _, err := roots.VerifyCertificate(edge, PlatformKeyPurposeServer, testPlatformNow, 0); err == nil {
		t.Fatal("a certificate 5 minutes past its end passed with no allowance")
	}
}

// A proof made over another connection's exporter fails: a relayed or
// intercepted connection has another exporter.
func TestPlatformAuthProofOverAnotherExporterFails(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	serverKey := testPlatformKey(t, 0x41)
	roots := testPlatformRoots(t, root)
	encodedCertificate, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	verified, err := roots.VerifyCertificate(encodedCertificate, PlatformKeyPurposeServer, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	// the server signed the exporter of its connection with the relay
	signature, err := SignPlatformAuthProof(serverKey, verified.Hash(), PlatformServiceApi, testExporter(0x11))
	if err != nil {
		t.Fatal(err)
	}
	// the client checks it against the exporter of its own connection
	requirePlatformAuthReason(t, verified.VerifyProof(PlatformServiceApi, testExporter(0x22), signature), PlatformAuthReasonProofSignature)
	// and a proof for another service fails too
	requirePlatformAuthReason(t, verified.VerifyProof(PlatformServiceConnect, testExporter(0x11), signature), PlatformAuthReasonProofSignature)
	// the right exporter and service pass
	if err := verified.VerifyProof(PlatformServiceApi, testExporter(0x11), signature); err != nil {
		t.Fatal(err)
	}
}

// A certificate signed by a key the client does not pin fails, even when it
// is well formed and its signature verifies under that key.
func TestPlatformAuthCertificateOfUnpinnedRootFails(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	other := testPlatformKey(t, 0x81)
	serverKey := testPlatformKey(t, 0x41)
	roots := testPlatformRoots(t, root)
	encodedCertificate, err := SignPlatformCertificate(other, testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = roots.VerifyCertificate(encodedCertificate, PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonUnpinnedRoot)

	// the same certificate passes for a client that pins the other key too
	if _, err := testPlatformRoots(t, root, other).VerifyCertificate(encodedCertificate, PlatformKeyPurposeServer, testPlatformNow, 0); err != nil {
		t.Fatal(err)
	}
}

// A certificate whose bytes were changed after signing fails its root's
// signature, and one that claims a pinned root's id but was signed by another
// key fails it too.
func TestPlatformAuthCertificateForgedUnderPinnedIdFails(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	other := testPlatformKey(t, 0x81)
	serverKey := testPlatformKey(t, 0x41)
	attackerKey := testPlatformKey(t, 0xc1)
	roots := testPlatformRoots(t, root)
	encodedCertificate, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	// swap the certified key for the attacker's, keeping the root's signature
	certificate, signed, signature, err := ParsePlatformCertificate(encodedCertificate)
	if err != nil {
		t.Fatal(err)
	}
	swapped := bytes.Clone(signed)
	copy(swapped[len(signed)-len(certificate.PublicKey):], attackerKey.PublicKey().Bytes())
	_, err = roots.VerifyCertificate(append(swapped, signature...), PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonCertificateSignature)

	// the pinned root's id over another key's signature
	forged, err := SignPlatformCertificate(other, testServerCertificate(attackerKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	rootKeyId, _ := PlatformKeyId(PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
	copy(forged[len(PlatformCertificateSchema)+1:], rootKeyId[:])
	_, err = roots.VerifyCertificate(forged, PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonCertificateSignature)
}

// A key certified for another purpose cannot stand for a server key, a server
// certificate may live at most 7 days, and a proof is only good for a service
// the certificate names.
func TestPlatformAuthPurposeAndNamesHold(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	serverKey := testPlatformKey(t, 0x41)
	roots := testPlatformRoots(t, root)

	keyHistory := testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour))
	keyHistory.Purpose = PlatformKeyPurposeKeyHistory
	keyHistory.Names = []string{"key-history"}
	encodedKeyHistory, err := SignPlatformCertificate(root, keyHistory)
	if err != nil {
		t.Fatal(err)
	}
	_, err = roots.VerifyCertificate(encodedKeyHistory, PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonPurpose)
	if _, err := roots.VerifyCertificate(encodedKeyHistory, PlatformKeyPurposeKeyHistory, testPlatformNow, 0); err != nil {
		t.Fatalf("a key-history certificate for its own purpose: %v", err)
	}

	tooLong, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(7*24*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = roots.VerifyCertificate(tooLong, PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonPurpose)

	apiOnly := testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour))
	apiOnly.Names = []string{PlatformServiceApi}
	encodedApiOnly, err := SignPlatformCertificate(root, apiOnly)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := roots.VerifyCertificate(encodedApiOnly, PlatformKeyPurposeServer, testPlatformNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := SignPlatformAuthProof(serverKey, verified.Hash(), PlatformServiceConnect, testExporter(0x33))
	if err != nil {
		t.Fatal(err)
	}
	requirePlatformAuthReason(t, verified.VerifyProof(PlatformServiceConnect, testExporter(0x33), signature), PlatformAuthReasonPurpose)
}

// A certificate has one spelling: unsorted or repeated names, an unknown
// purpose, a non-positive validity, a wrong tag and stray bytes fail to
// encode or parse.
func TestPlatformAuthCertificateIsCanonical(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	serverKey := testPlatformKey(t, 0x41)
	for _, mutate := range []func(certificate *PlatformCertificate){
		func(certificate *PlatformCertificate) { certificate.Names = []string{"connect", "api"} },
		func(certificate *PlatformCertificate) { certificate.Names = []string{"api", "api"} },
		func(certificate *PlatformCertificate) { certificate.Names = []string{"Api"} },
		func(certificate *PlatformCertificate) { certificate.Names = nil },
		func(certificate *PlatformCertificate) { certificate.Purpose = 9 },
		func(certificate *PlatformCertificate) { certificate.NotAfter = certificate.NotBefore },
		func(certificate *PlatformCertificate) { certificate.PublicKey = certificate.PublicKey[1:] },
	} {
		certificate := testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour))
		mutate(certificate)
		if _, err := SignPlatformCertificate(root, certificate); err == nil {
			t.Errorf("a non-canonical certificate %+v was signed", certificate.Names)
		}
	}

	encodedCertificate, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	roots := testPlatformRoots(t, root)
	// a stray byte after the signature
	_, err = roots.VerifyCertificate(append(bytes.Clone(encodedCertificate), 0), PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonMalformed)
	// another tag
	wrongTag := bytes.Clone(encodedCertificate)
	wrongTag[len(PlatformCertificateSchema)-1] ^= 0x01
	_, err = roots.VerifyCertificate(wrongTag, PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonMalformed)
	// truncated
	_, err = roots.VerifyCertificate(encodedCertificate[:100], PlatformKeyPurposeServer, testPlatformNow, 0)
	requirePlatformAuthReason(t, err, PlatformAuthReasonMalformed)
}

// A proof whose certificate does not have its hash, a bad version and stray
// bytes fail to parse; a proof without its certificate round-trips.
func TestPlatformAuthProofEncoding(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	serverKey := testPlatformKey(t, 0x41)
	encodedCertificate, err := SignPlatformCertificate(root, testServerCertificate(serverKey, testPlatformNow.Add(-1*time.Hour), testPlatformNow.Add(71*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	certificateHash := PlatformCertificateHash(encodedCertificate)
	signature, err := SignPlatformAuthProof(serverKey, certificateHash, PlatformServiceApi, testExporter(0x44))
	if err != nil {
		t.Fatal(err)
	}

	withoutCertificate, err := (&PlatformAuthProof{CertificateHash: certificateHash, Signature: signature}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(withoutCertificate) != 2+32+2+mldsa.MLDSA87SignatureSize {
		t.Fatalf("a proof without its certificate is %d bytes", len(withoutCertificate))
	}
	proof, err := ParsePlatformAuthProof(withoutCertificate)
	if err != nil {
		t.Fatal(err)
	}
	if proof.Certificate != nil || proof.CertificateHash != certificateHash || !bytes.Equal(proof.Signature, signature) {
		t.Fatal("a proof without its certificate did not round-trip")
	}

	otherHash := certificateHash
	otherHash[0] ^= 0xff
	mismatched, err := (&PlatformAuthProof{CertificateHash: otherHash, Certificate: encodedCertificate, Signature: signature}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	_, err = ParsePlatformAuthProof(mismatched)
	requirePlatformAuthReason(t, err, PlatformAuthReasonMalformed)

	badVersion := bytes.Clone(withoutCertificate)
	badVersion[0] = 2
	_, err = ParsePlatformAuthProof(badVersion)
	requirePlatformAuthReason(t, err, PlatformAuthReasonMalformed)

	_, err = ParsePlatformAuthProof(append(bytes.Clone(withoutCertificate), 0))
	requirePlatformAuthReason(t, err, PlatformAuthReasonMalformed)
}

// The QUIC request and answer round-trip, and an unknown status or stray
// bytes fail.
func TestPlatformAuthRequestAndResponseEncoding(t *testing.T) {
	request := &PlatformAuthRequest{
		HeldCertificateHashPrefixes: [][PlatformCertificateHashPrefixSize]byte{{0x01}, {0x02}},
		Report:                      map[string]uint32{"verified": 3, "proof_signature": 1},
		ClientInfo:                  []byte(`{"v":1,"device_type":"android","app_version":"2026.12.9"}`),
	}
	encoded, err := request.Encode()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParsePlatformAuthRequest(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.HeldCertificateHashPrefixes) != 2 || parsed.HeldCertificateHashPrefixes[1][0] != 0x02 || parsed.Report["verified"] != 3 || parsed.Report["proof_signature"] != 1 || !bytes.Equal(parsed.ClientInfo, request.ClientInfo) {
		t.Fatalf("request = %+v", parsed)
	}
	if _, err := ParsePlatformAuthRequest(append(encoded, 0)); err == nil {
		t.Fatal("a request with a stray byte parsed")
	}

	noKey := EncodePlatformAuthResponse(PlatformAuthResponseStatusNoKey, nil)
	status, proof, err := ParsePlatformAuthResponse(noKey)
	if err != nil || status != PlatformAuthResponseStatusNoKey || proof != nil {
		t.Fatalf("no key answer = %d %v %v", status, proof, err)
	}
	unknown := bytes.Clone(noKey)
	unknown[len(unknown)-1] = 9
	if _, _, err := ParsePlatformAuthResponse(unknown); err == nil {
		t.Fatal("an answer of unknown status parsed")
	}
}

// The golden vector: fixed keys, serial and dates, signed deterministically.
// Any change to an encoding, a tag, the key id or the statement changes these
// digests, so a change of format is always on purpose (and needs a new tag).
func TestPlatformAuthGoldenVector(t *testing.T) {
	root := testPlatformKey(t, 0x01)
	serverKey := testPlatformKey(t, 0x41)
	notBefore := time.Date(2026, 12, 9, 0, 20, 0, 0, time.UTC)
	notAfter := notBefore.Add(72 * time.Hour)

	rootKeyId, err := PlatformKeyId(PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	encodedCertificate, err := signPlatformCertificate(root, testServerCertificate(serverKey, notBefore, notAfter), func(message []byte, options *mldsa.Options) ([]byte, error) {
		return root.SignDeterministic(message, options)
	})
	if err != nil {
		t.Fatal(err)
	}
	_, signed, _, err := ParsePlatformCertificate(encodedCertificate)
	if err != nil {
		t.Fatal(err)
	}
	certificateHash := PlatformCertificateHash(encodedCertificate)
	statement, err := platformAuthProofStatement(certificateHash, PlatformServiceApi, testExporter(0x5a))
	if err != nil {
		t.Fatal(err)
	}
	proofSignature, err := serverKey.SignDeterministic(statement, &mldsa.Options{Context: PlatformAuthProofSchema})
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
		{name: "root key id", got: hex.EncodeToString(rootKeyId[:]), want: platformAuthGoldenRootKeyId},
		{name: "certificate signed bytes", got: digest(signed), want: platformAuthGoldenSignedDigest},
		{name: "certificate", got: hex.EncodeToString(certificateHash[:]), want: platformAuthGoldenCertificateHash},
		{name: "proof statement", got: digest(statement), want: platformAuthGoldenStatementDigest},
		{name: "proof signature", got: digest(proofSignature), want: platformAuthGoldenProofSignatureDigest},
	} {
		if c.got != c.want {
			t.Errorf("%s = %s, want %s", c.name, c.got, c.want)
		}
	}
	if len(encodedCertificate) != 7332 {
		t.Errorf("certificate is %d bytes, want 7332", len(encodedCertificate))
	}
	if len(signed) != 7332-mldsa.MLDSA87SignatureSize {
		t.Errorf("signed bytes are %d", len(signed))
	}
}

const (
	platformAuthGoldenRootKeyId            = "fe7fda2191059d8575cf9fb5334b14109dfe01847ae74469b3a8a260ce44f9cc"
	platformAuthGoldenSignedDigest         = "7af6e539279d160911e81aa19b21ffa361c1fd4081c9d93a1cde9aa722ca8716"
	platformAuthGoldenCertificateHash      = "97be502f608b5b8513c3688c1949f4b4fefd947e1767c1d044ad6ebd3aee369b"
	platformAuthGoldenStatementDigest      = "8b08363bbe0df159574bf45d24b087aab5d19ffd87d7b1596676e32de50b9684"
	platformAuthGoldenProofSignatureDigest = "b747b8b71738548b8ee5904cb1282159c5d2e6c56d9f719fe4559c1dd5dd452b"
)

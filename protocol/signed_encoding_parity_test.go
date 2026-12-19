package protocol

// The signed and hashed encodings of this package against the same bytes built
// here from their documented layouts and signed or hashed with crypto/mldsa,
// crypto/ed25519, crypto/sha256 and golang.org/x/crypto/hkdf. An Ed25519
// signature is deterministic, so it must be equal; an ML-DSA one is hedged, so
// each side's must verify at the other, and neither may verify over any other
// statement.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"
	"google.golang.org/protobuf/proto"
)

func newVettedMlDsa87Key(t testing.TB, seed []byte) *mldsa.PrivateKey {
	t.Helper()
	privateKey, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	return privateKey
}

// A statement as the ML-DSA encodings start: the tag, which is also the
// signature's context, and a zero byte.
func vettedStatement(tag string, parts ...[]byte) []byte {
	return slices.Concat([]byte(tag), []byte{0}, slices.Concat(parts...))
}

func vettedMlDsa87Sign(t testing.TB, privateKey *mldsa.PrivateKey, tag string, statement []byte) []byte {
	t.Helper()
	signature, err := privateKey.Sign(nil, statement, &mldsa.Options{Context: tag})
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

func vettedMlDsa87Verifies(publicKey *mldsa.PublicKey, tag string, statement []byte, signature []byte) bool {
	return mldsa.Verify(publicKey, statement, signature, &mldsa.Options{Context: tag}) == nil
}

// Both ways of one ML-DSA statement: the product's signature verifies over the
// reference's statement, and the reference's under the product, which refuses
// it under another context, over a changed statement, changed itself, and of
// another width.
func assertVettedMlDsa87(
	t testing.TB,
	parityRand *vettedParityRand,
	privateKey *mldsa.PrivateKey,
	tag string,
	statement []byte,
	signature []byte,
	verify func(signature []byte) bool,
) {
	t.Helper()
	if !vettedMlDsa87Verifies(privateKey.PublicKey(), tag, statement, signature) {
		t.Fatalf("%s: crypto/mldsa refuses the signature over %x", tag, statement)
	}
	if !verify(signature) || !verify(vettedMlDsa87Sign(t, privateKey, tag, statement)) {
		t.Fatalf("%s: a signature crypto/mldsa makes over %x is refused", tag, statement)
	}
	for description, changed := range map[string][]byte{
		"another context":     vettedMlDsa87Sign(t, privateKey, tag+"x", statement),
		"no context":          vettedMlDsa87Sign(t, privateKey, "", statement),
		"a changed statement": vettedMlDsa87Sign(t, privateKey, tag, parityRand.flipBit(statement)),
		"another key":         vettedMlDsa87Sign(t, newVettedMlDsa87Key(t, parityRand.bytes(32)), tag, statement),
		"a changed bit":       parityRand.flipBit(signature),
		"a short signature":   signature[:len(signature)-1],
		"a long signature":    append(slices.Clone(signature), 0),
		"no signature":        nil,
	} {
		if verify(changed) {
			t.Fatalf("%s: a signature with %s verifies", tag, description)
		}
	}
}

// PLATFORM-AUTH.md: certificates, key ids and hashes, exporter proofs, key
// history attestations and extender directory proofs.
func TestPlatformSignaturesMatchVettedEncodings(t *testing.T) {
	parityRand := newVettedParityRand(t)
	rootKey := newVettedMlDsa87Key(t, parityRand.bytes(32))
	rootPublicKey := rootKey.PublicKey().Bytes()
	rootKeyId := sha256.Sum256(vettedStatement("urnetwork-platform-key-id-v1", []byte{1}, rootPublicKey))
	if keyId, err := PlatformKeyId(PlatformKeyKindMlDsa87, rootPublicKey); err != nil || keyId != rootKeyId {
		t.Fatalf("key id %x, %v; want %x", keyId, err, rootKeyId)
	}
	roots, err := NewPlatformRoots(PlatformRootKey{Kind: PlatformKeyKindMlDsa87, PublicKey: rootPublicKey})
	if err != nil {
		t.Fatal(err)
	}
	if keyIds := roots.KeyIds(); len(keyIds) != 1 || keyIds[0] != rootKeyId {
		t.Fatalf("pinned %x, want %x", keyIds, rootKeyId)
	}

	const certificateTag = "urnetwork-platform-certificate-v1"
	for i := range 24 {
		serverKey := newVettedMlDsa87Key(t, parityRand.bytes(32))
		purpose := byte(1 + i%3)
		names := []string{}
		for j := range 1 + parityRand.IntN(8) {
			names = append(names, fmt.Sprintf("%d-%s", j, strings.Repeat("n", parityRand.IntN(31))))
		}
		notBefore := time.Unix(1_790_000_000+parityRand.Int64N(1e6), 0)
		notAfter := notBefore.Add(time.Duration(1+parityRand.IntN(7*24*60*60)) * time.Second)
		serial := parityRand.bytes(16)

		statementWith := func(issuerKeyId []byte, purpose byte, names []string) []byte {
			nameBytes := []byte{byte(len(names))}
			for _, name := range names {
				nameBytes = append(append(nameBytes, byte(len(name))), name...)
			}
			return vettedStatement(certificateTag,
				issuerKeyId,
				serial,
				[]byte{purpose},
				binary.BigEndian.AppendUint64(nil, uint64(notBefore.Unix())),
				binary.BigEndian.AppendUint64(nil, uint64(notAfter.Unix())),
				nameBytes,
				[]byte{1},
				serverKey.PublicKey().Bytes(),
			)
		}
		statement := statementWith(rootKeyId[:], purpose, names)
		encoded, err := SignPlatformCertificate(rootKey, &PlatformCertificate{
			Serial:    [PlatformCertificateSerialSize]byte(serial),
			Purpose:   PlatformKeyPurpose(purpose),
			NotBefore: notBefore,
			NotAfter:  notAfter,
			Names:     names,
			KeyKind:   PlatformKeyKindMlDsa87,
			PublicKey: serverKey.PublicKey().Bytes(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(encoded, statement) || len(encoded) != len(statement)+mldsa.MLDSA87SignatureSize {
			t.Fatalf("certificate %x does not start with %x", encoded, statement)
		}
		verify := func(encoded []byte) *VerifiedPlatformCertificate {
			verified, err := roots.VerifyCertificate(encoded, PlatformKeyPurpose(purpose), notBefore, 0)
			if err != nil {
				return nil
			}
			return verified
		}
		assertVettedMlDsa87(t, parityRand, rootKey, certificateTag, statement, encoded[len(statement):], func(signature []byte) bool {
			return verify(slices.Concat(statement, signature)) != nil
		})
		// well signed by the root, but no certificate it could have issued
		for description, refused := range map[string][]byte{
			"another issuer":   statementWith(parityRand.bytes(32), purpose, names),
			"another purpose":  statementWith(rootKeyId[:], 1+purpose%3, names),
			"an unknown one":   statementWith(rootKeyId[:], 4, names),
			"no names":         statementWith(rootKeyId[:], purpose, nil),
			"a repeated name":  statementWith(rootKeyId[:], purpose, []string{"api", "api"}),
			"unsorted names":   statementWith(rootKeyId[:], purpose, []string{"connect", "api"}),
			"an invalid name":  statementWith(rootKeyId[:], purpose, []string{"API"}),
			"a trailing byte":  append(slices.Clone(statement), 0),
			"a truncated key":  statement[:len(statement)-1],
			"another tag":      append([]byte("urnetwork-platform-certificate-v2"), statement[len(certificateTag):]...),
			"a 33-byte name":   statementWith(rootKeyId[:], purpose, []string{strings.Repeat("n", 33)}),
			"more than 8":      statementWith(rootKeyId[:], purpose, []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}),
			"an empty message": nil,
		} {
			if verify(append(slices.Clone(refused), vettedMlDsa87Sign(t, rootKey, certificateTag, refused)...)) != nil {
				t.Fatalf("a certificate with %s verifies", description)
			}
		}

		verified := verify(encoded)
		certificateHash := sha256.Sum256(vettedStatement("urnetwork-platform-certificate-hash-v1", encoded))
		if verified.Hash() != certificateHash || PlatformCertificateHash(encoded) != certificateHash {
			t.Fatalf("certificate hash %x, want %x", verified.Hash(), certificateHash)
		}
		if prefix := PlatformCertificateHashPrefix(certificateHash); !bytes.Equal(prefix[:], certificateHash[:len(prefix)]) {
			t.Fatalf("certificate hash prefix %x of %x", prefix, certificateHash)
		}

		// an exporter proof, for a service the certificate names
		service := names[parityRand.IntN(len(names))]
		exporter := parityRand.bytes(32)
		statement = vettedStatement("urnetwork-platform-auth-proof-v1", certificateHash[:], []byte{byte(len(service))}, []byte(service), exporter)
		signature, err := SignPlatformAuthProof(serverKey, certificateHash, service, exporter)
		if err != nil {
			t.Fatal(err)
		}
		assertVettedMlDsa87(t, parityRand, serverKey, "urnetwork-platform-auth-proof-v1", statement, signature, func(signature []byte) bool {
			return verified.VerifyProof(service, exporter, signature) == nil
		})
		if verified.VerifyProof(service, parityRand.flipBit(exporter), signature) == nil || verified.VerifyProof("unnamed", exporter, signature) == nil ||
			verified.VerifyProof(service, exporter[:31], signature) == nil {
			t.Fatal("a proof verifies for another connection or service")
		}
		proof := &PlatformAuthProof{CertificateHash: certificateHash, Certificate: encoded, Signature: signature}
		encodedProof, err := proof.Encode()
		wantProof := slices.Concat([]byte{1, 1}, certificateHash[:], binary.BigEndian.AppendUint16(nil, uint16(len(encoded))), encoded, binary.BigEndian.AppendUint16(nil, uint16(len(signature))), signature)
		if err != nil || !bytes.Equal(encodedProof, wantProof) {
			t.Fatalf("proof on the wire %x (%v), want %x", encodedProof, err, wantProof)
		}

		// an attestation of a key history's head, under its own purpose only
		attestation := &KeyHistoryAttestation{
			DomainDigest: parityRand.array32(),
			ClientId:     parityRand.array16(),
			Generation:   1 + parityRand.Uint64N(1<<63),
			HeadHash:     parityRand.array32(),
		}
		statement = vettedStatement("urnetwork-key-history-attestation-v1", certificateHash[:], attestation.DomainDigest[:], attestation.ClientId[:], binary.BigEndian.AppendUint64(nil, attestation.Generation), attestation.HeadHash[:])
		signature, err = SignKeyHistoryAttestation(serverKey, certificateHash, attestation)
		if err != nil {
			t.Fatal(err)
		}
		if purpose == 2 {
			assertVettedMlDsa87(t, parityRand, serverKey, "urnetwork-key-history-attestation-v1", statement, signature, func(signature []byte) bool {
				return verified.VerifyKeyHistoryAttestation(attestation, signature) == nil
			})
		} else if verified.VerifyKeyHistoryAttestation(attestation, signature) == nil {
			t.Fatalf("a certificate of purpose %d attests a key history", purpose)
		}

		// a directory proof of a record or revocation body
		kind := uint8(1 + parityRand.IntN(2))
		body := parityRand.bytes(1 + parityRand.IntN(600))
		const directoryTag = "urnetwork-extender-directory-proof-v1"
		statement = vettedStatement(directoryTag, certificateHash[:], []byte{kind}, body)
		encodedDirectoryProof, err := SignExtenderDirectoryProof(serverKey, certificateHash, kind, body)
		if err != nil {
			t.Fatal(err)
		}
		directoryHeader := slices.Concat([]byte{1}, certificateHash[:], binary.BigEndian.AppendUint16(nil, mldsa.MLDSA87SignatureSize))
		if !bytes.HasPrefix(encodedDirectoryProof, directoryHeader) {
			t.Fatalf("directory proof %x does not start with %x", encodedDirectoryProof, directoryHeader)
		}
		verifyDirectoryProof := func(kind uint8, body []byte, signature []byte) bool {
			proof := &ExtenderDirectoryProof{CertificateHash: certificateHash, Signature: signature}
			return verified.VerifyExtenderDirectoryProof(kind, body, proof) == nil
		}
		signature = encodedDirectoryProof[len(directoryHeader):]
		if purpose == 3 {
			assertVettedMlDsa87(t, parityRand, serverKey, directoryTag, statement, signature, func(signature []byte) bool {
				return verifyDirectoryProof(kind, body, signature)
			})
			if verifyDirectoryProof(3-kind, body, signature) || verifyDirectoryProof(kind, parityRand.flipBit(body), signature) || verifyDirectoryProof(kind, nil, signature) {
				t.Fatal("a directory proof verifies for another body")
			}
		} else if verifyDirectoryProof(kind, body, signature) {
			t.Fatalf("a certificate of purpose %d proves a directory body", purpose)
		}
	}
}

// PQ-IDENTITY.md: the derived key, its hash, the binding both keys sign, and a
// session's identity proof.
func TestPostQuantumIdentityMatchesVettedEncodings(t *testing.T) {
	parityRand := newVettedParityRand(t)
	const kind = ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	if kind != 1 || SequenceRole_SequenceRoleClient != 1 || SequenceRole_SequenceRoleServer != 2 {
		t.Fatal("a signed enum value changed")
	}
	for range 30 {
		seed := parityRand.bytes(32)
		ed25519Key := ed25519.NewKeyFromSeed(seed)
		ed25519PublicKey := []byte(ed25519Key[32:])
		mlDsaSeed := make([]byte, 32)
		if _, err := io.ReadFull(hkdf.New(sha256.New, seed, nil, []byte("urnetwork-client-post-quantum-key-ml-dsa-87-seed-v1")), mlDsaSeed); err != nil {
			t.Fatal(err)
		}
		wantKey := newVettedMlDsa87Key(t, mlDsaSeed)
		publicKey := wantKey.PublicKey().Bytes()
		privateKey, err := NewClientPostQuantumPrivateKey(kind, seed)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(privateKey.Bytes(), mlDsaSeed) || !bytes.Equal(privateKey.PublicKey().Bytes(), publicKey) {
			t.Fatalf("seed %x derives %x, want %x", seed, privateKey.Bytes(), mlDsaSeed)
		}
		wantHash := sha256.Sum256(vettedStatement("urnetwork-client-post-quantum-key-hash-v1", []byte{1}, publicKey))
		if hash, err := ClientPostQuantumKeyHash(kind, publicKey); err != nil || hash != wantHash {
			t.Fatalf("key hash %x, %v; want %x", hash, err, wantHash)
		}

		clientId := parityRand.array16()
		const bindingTag = "urnetwork-client-post-quantum-key-binding-v1"
		statement := vettedStatement(bindingTag, clientId[:], ed25519PublicKey, []byte{1}, publicKey)
		key, err := NewClientPostQuantumKey(kind, clientId, ed25519Key)
		if err != nil {
			t.Fatal(err)
		}
		if key.Kind != kind || !bytes.Equal(key.PublicKey, publicKey) {
			t.Fatalf("bound key %x, want %x", key.PublicKey, publicKey)
		}
		wantEd25519Signature := ed25519.Sign(ed25519Key, statement)
		if !bytes.Equal(key.Ed25519BindingSignature, wantEd25519Signature) {
			t.Fatalf("binding signature %x, want %x over %x", key.Ed25519BindingSignature, wantEd25519Signature, statement)
		}
		verifyBinding := func(ed25519Signature []byte, postQuantumSignature []byte) bool {
			return VerifyClientPostQuantumKey(clientId, ed25519PublicKey, &ClientPostQuantumKey{
				Kind:                        kind,
				PublicKey:                   publicKey,
				Ed25519BindingSignature:     ed25519Signature,
				PostQuantumBindingSignature: postQuantumSignature,
			}) == nil
		}
		assertVettedMlDsa87(t, parityRand, wantKey, bindingTag, statement, key.PostQuantumBindingSignature, func(signature []byte) bool {
			return verifyBinding(wantEd25519Signature, signature)
		})
		for description, changed := range map[string][]byte{
			"a changed signature": parityRand.flipBit(wantEd25519Signature),
			"a changed statement": ed25519.Sign(ed25519Key, parityRand.flipBit(statement)),
			"a short signature":   wantEd25519Signature[:63],
			"no signature":        nil,
		} {
			if verifyBinding(changed, key.PostQuantumBindingSignature) {
				t.Fatalf("a binding with %s verifies", description)
			}
		}
		if VerifyClientPostQuantumKey(parityRand.array16(), ed25519PublicKey, key) == nil || VerifyClientPostQuantumKey([16]byte{}, ed25519PublicKey, key) == nil ||
			VerifyClientPostQuantumKey(clientId, parityRand.flipBit(ed25519PublicKey), key) == nil {
			t.Fatal("a binding verifies for another client")
		}

		signerRole := SequenceRole(1 + parityRand.IntN(2))
		verifierClientId, epochId := parityRand.array16(), parityRand.array16()
		exporter := parityRand.bytes(32)
		const proofTag = "urnetwork-sequence-post-quantum-identity-proof-v1"
		statement = vettedStatement(proofTag, []byte{1, byte(signerRole)}, clientId[:], verifierClientId[:], epochId[:], exporter)
		proof, err := NewPostQuantumIdentityProof(kind, privateKey, signerRole, clientId, verifierClientId, epochId, exporter)
		if err != nil {
			t.Fatal(err)
		}
		verified, err := VerifyClientPostQuantumKeyListing(kind, wantHash, proof.Kind, proof.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyClientPostQuantumKeyListing(kind, [32]byte(parityRand.flipBit(wantHash[:])), proof.Kind, proof.PublicKey); err == nil {
			t.Fatal("a key verifies under another listed hash")
		}
		verifyProof := func(signerRole SequenceRole, clientId [16]byte, verifierClientId [16]byte, epochId [16]byte, exporter []byte, signature []byte) bool {
			return verified.VerifyIdentityProof(&PostQuantumIdentityProof{Kind: kind, PublicKey: publicKey, Signature: signature}, signerRole, clientId, verifierClientId, epochId, exporter) == nil
		}
		assertVettedMlDsa87(t, parityRand, wantKey, proofTag, statement, proof.Signature, func(signature []byte) bool {
			return verifyProof(signerRole, clientId, verifierClientId, epochId, exporter, signature)
		})
		if verifyProof(3-signerRole, clientId, verifierClientId, epochId, exporter, proof.Signature) ||
			verifyProof(signerRole, verifierClientId, clientId, epochId, exporter, proof.Signature) ||
			verifyProof(signerRole, clientId, verifierClientId, parityRand.array16(), exporter, proof.Signature) ||
			verifyProof(signerRole, clientId, verifierClientId, epochId, parityRand.flipBit(exporter), proof.Signature) ||
			verifyProof(signerRole, clientId, verifierClientId, epochId, exporter[:31], proof.Signature) {
			t.Fatal("an identity proof verifies for another session")
		}
	}
	for _, byteCount := range []int{0, 31, 33, 64} {
		if _, err := NewClientPostQuantumPrivateKey(kind, make([]byte, byteCount)); err == nil {
			t.Fatalf("a %d-byte seed derives a key", byteCount)
		}
	}
}

// The fixed-width originals a client signs for its closed contracts.
func TestOriginalCloseSignaturesMatchVettedEncodings(t *testing.T) {
	parityRand := newVettedParityRand(t)
	canonicalBool := func(value bool) byte {
		if value {
			return 1
		}
		return 0
	}
	for i := range 200 {
		privateKey := ed25519.NewKeyFromSeed(parityRand.bytes(32))
		report := OriginalCloseReport{
			DomainHash:       parityRand.array32(),
			ClientId:         parityRand.array16(),
			ContractId:       parityRand.array16(),
			ReportId:         parityRand.array16(),
			AckedByteCount:   parityRand.Uint64(),
			UnackedByteCount: parityRand.Uint64(),
			Checkpoint:       i%2 == 0,
		}
		statement := slices.Concat([]byte("urnetwork-original-close-report-v1\x00"), report.DomainHash[:], report.ClientId[:], report.ContractId[:], report.ReportId[:], privateKey[32:],
			binary.BigEndian.AppendUint64(nil, report.AckedByteCount), binary.BigEndian.AppendUint64(nil, report.UnackedByteCount), []byte{canonicalBool(report.Checkpoint)})
		wantRaw := slices.Concat(statement, ed25519.Sign(privateKey, statement))
		signed, err := SignOriginalCloseReport(report, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := signed.Bytes()
		if err != nil || !bytes.Equal(raw, wantRaw) {
			t.Fatalf("close report %x (%v), want %x", raw, err, wantRaw)
		}
		if hash, err := signed.ContentHash(); err != nil || hash != sha256.Sum256(wantRaw) {
			t.Fatalf("close report hash %x (%v)", hash, err)
		}
		if decoded, err := DecodeOriginalCloseReport(wantRaw); err != nil || decoded != signed {
			t.Fatalf("the reference's close report decodes to %+v (%v)", decoded, err)
		}
		if _, err := DecodeOriginalCloseReport(parityRand.flipBit(wantRaw)); err == nil {
			t.Fatal("a close report with a changed bit decodes")
		}
		if _, err := DecodeOriginalCloseReport(wantRaw[:parityRand.IntN(len(wantRaw))]); err == nil {
			t.Fatal("a truncated close report decodes")
		}

		inventory := OriginalCloseInventory{
			DomainHash:           report.DomainHash,
			ClientId:             report.ClientId,
			ContractId:           report.ContractId,
			ReportHash:           sha256.Sum256(wantRaw),
			Sequence:             1 + parityRand.Uint64N(1024),
			CumulativeAckedBytes: parityRand.Uint64(),
			Terminal:             i%2 == 1,
		}
		if 1 < inventory.Sequence {
			inventory.Previous = parityRand.array32()
		}
		statement = slices.Concat([]byte("urnetwork-original-close-inventory-v1\x00"), inventory.DomainHash[:], inventory.ClientId[:], inventory.ContractId[:], inventory.ReportHash[:],
			binary.BigEndian.AppendUint64(nil, inventory.Sequence), binary.BigEndian.AppendUint64(nil, inventory.CumulativeAckedBytes),
			inventory.Previous[:], []byte{canonicalBool(inventory.Terminal)}, privateKey[32:])
		wantRaw = slices.Concat(statement, ed25519.Sign(privateKey, statement))
		signedInventory, err := SignOriginalCloseInventory(inventory, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		raw, err = signedInventory.Bytes()
		if err != nil || !bytes.Equal(raw, wantRaw) {
			t.Fatalf("close inventory %x (%v), want %x", raw, err, wantRaw)
		}
		if decoded, err := DecodeOriginalCloseInventory(wantRaw); err != nil || decoded != signedInventory {
			t.Fatalf("the reference's close inventory decodes to %+v (%v)", decoded, err)
		}
		if _, err := DecodeOriginalCloseInventory(parityRand.flipBit(wantRaw)); err == nil {
			t.Fatal("a close inventory with a changed bit decodes")
		}
		if _, err := DecodeOriginalCloseInventory(wantRaw[:parityRand.IntN(len(wantRaw))]); err == nil {
			t.Fatal("a truncated close inventory decodes")
		}
	}
}

// One object of the json originals: its members in order, a fixed byte array as
// numbers, bytes as base64, and the signature last, all zero where it is signed.
type vettedJsonObject struct {
	members []string
}

func (self *vettedJsonObject) add(name string, value string) *vettedJsonObject {
	self.members = append(self.members, `"`+name+`":`+value)
	return self
}

func (self *vettedJsonObject) addString(name string, value string) *vettedJsonObject {
	return self.add(name, `"`+value+`"`)
}

func (self *vettedJsonObject) addArray(name string, value []byte) *vettedJsonObject {
	numbers := []string{}
	for _, b := range value {
		numbers = append(numbers, fmt.Sprintf("%d", b))
	}
	return self.add(name, "["+strings.Join(numbers, ",")+"]")
}

func (self *vettedJsonObject) addBytes(name string, value []byte) *vettedJsonObject {
	return self.addString(name, base64.StdEncoding.EncodeToString(value))
}

func (self *vettedJsonObject) text() string {
	return "{" + strings.Join(self.members, ",") + "}"
}

// The object signed: crypto/ed25519 over it with a zero signature, then with
// that signature in place.
func (self *vettedJsonObject) sign(privateKey ed25519.PrivateKey) []byte {
	withSignature := func(signature []byte) []byte {
		object := &vettedJsonObject{members: slices.Clone(self.members)}
		return []byte(object.addArray("signature", signature).text())
	}
	return withSignature(ed25519.Sign(privateKey, withSignature(make([]byte, 64))))
}

// The json originals: a contract's request and admission, a whole-work owner,
// request and cut. The reference's whole encoding must be the product's, and
// decode there.
func TestOriginalWorkSignaturesMatchVettedEncodings(t *testing.T) {
	parityRand := newVettedParityRand(t)
	ctx := t.Context()
	assertOriginal := func(description string, raw []byte, err error, want []byte, decode func(raw []byte) error) {
		t.Helper()
		if err != nil || !bytes.Equal(raw, want) {
			t.Fatalf("%s %s (%v), want %s", description, raw, err, want)
		}
		if err := decode(want); err != nil {
			t.Fatalf("the reference's %s is refused: %v", description, err)
		}
		if decode(parityRand.flipBit(want)) == nil || decode(want[:parityRand.IntN(len(want))]) == nil || decode(append(slices.Clone(want), ' ')) == nil {
			t.Fatalf("a changed %s decodes", description)
		}
	}
	for i := range 60 {
		privateKey := ed25519.NewKeyFromSeed(parityRand.bytes(32))
		publicKey := [32]byte(privateKey[32:])
		domainHash, clientId, generation, requestId := parityRand.array32(), parityRand.array16(), parityRand.array16(), parityRand.array16()

		// the owner's enrollment
		owner, err := SignOriginalWorkOwnerEnrollment(ctx, OriginalWorkOwnerEnrollment{DomainHash: domainHash, ClientId: clientId, Generation: generation}, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := owner.Bytes(ctx)
		want := (&vettedJsonObject{}).
			addString("schema", "urnetwork-sdk-whole-work-owner-v1").
			addArray("domain_hash", domainHash[:]).
			addArray("client_id", clientId[:]).
			addArray("generation", generation[:]).
			addArray("public_key", publicKey[:]).
			sign(privateKey)
		assertOriginal("owner enrollment", raw, err, want, func(raw []byte) error {
			_, err := DecodeOriginalWorkOwnerEnrollment(ctx, raw)
			return err
		})

		// a contract request and the admission of its response
		destinationId, contractId := parityRand.bytes(16), parityRand.bytes(16)
		newFrame := func(messageType MessageType, message proto.Message) []byte {
			messageBytes, err := proto.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			frame, err := proto.Marshal(&Frame{MessageType: messageType, MessageBytes: messageBytes})
			if err != nil {
				t.Fatal(err)
			}
			return frame
		}
		createContract := &CreateContract{DestinationId: destinationId, TransferByteCount: parityRand.Uint64N(1 << 40), Companion: i%2 == 0}
		requestFrame := newFrame(MessageType_TransferCreateContract, createContract)
		request, err := SignOriginalContractRequest(ctx, OriginalContractRequest{DomainHash: domainHash, ClientId: clientId, Generation: generation, RequestId: requestId, RequestFrame: requestFrame}, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		wantRequest := (&vettedJsonObject{}).
			addString("schema", "urnetwork-original-contract-request-v1").
			addArray("domain_hash", domainHash[:]).
			addArray("client_id", clientId[:]).
			addArray("generation", generation[:]).
			addArray("request_id", requestId[:]).
			addArray("public_key", publicKey[:]).
			addBytes("request_frame", requestFrame).
			sign(privateKey)
		raw, err = request.Bytes(ctx)
		assertOriginal("contract request", raw, err, wantRequest, func(raw []byte) error {
			_, err := DecodeOriginalContractRequest(ctx, raw)
			return err
		})
		if hash, err := request.ContentHash(ctx); err != nil || hash != sha256.Sum256(wantRequest) {
			t.Fatalf("contract request hash %x (%v)", hash, err)
		}
		storedContract, err := proto.Marshal(&StoredContract{ContractId: contractId, SourceId: clientId[:], DestinationId: destinationId, TransferByteCount: createContract.TransferByteCount})
		if err != nil {
			t.Fatal(err)
		}
		resultFrame := newFrame(MessageType_TransferCreateContractResult, &CreateContractResult{
			CreateContract: createContract,
			Contract:       &Contract{StoredContractBytes: storedContract, ProvideMode: ProvideMode_Public},
		})
		admission, err := SignOriginalContractAdmission(ctx, OriginalContractAdmission{Request: wantRequest, ResultFrame: resultFrame}, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		wantAdmission := (&vettedJsonObject{}).
			addString("schema", "urnetwork-original-contract-admission-v1").
			addArray("public_key", publicKey[:]).
			addBytes("request", wantRequest).
			addBytes("result_frame", resultFrame).
			sign(privateKey)
		raw, err = admission.Bytes(ctx)
		assertOriginal("contract admission", raw, err, wantAdmission, func(raw []byte) error {
			_, err := DecodeOriginalContractAdmission(ctx, raw)
			return err
		})

		// a cut of the owner's contracts
		epoch, block, revision, blockHash := parityRand.Uint64(), 1+parityRand.Uint64N(1<<40), parityRand.Uint64(), parityRand.array32()
		cut, err := SignOriginalWorkCut(ctx, OriginalWorkCut{
			DomainHash: domainHash,
			ClientId:   clientId,
			Generation: generation,
			Epoch:      epoch,
			Block:      block,
			BlockHash:  blockHash,
			Revision:   revision,
			Complete:   i%3 == 0,
			Contracts:  []OriginalWorkContract{{ContractId: [16]byte(contractId), StoredContract: storedContract, OriginalCreation: wantAdmission}},
		}, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		wantCut := (&vettedJsonObject{}).
			addString("schema", "urnetwork-sdk-whole-work-cut-v1").
			addArray("domain_hash", domainHash[:]).
			addArray("client_id", clientId[:]).
			addArray("generation", generation[:]).
			addArray("public_key", publicKey[:]).
			add("epoch", fmt.Sprintf("%d", epoch)).
			add("block", fmt.Sprintf("%d", block)).
			addArray("block_hash", blockHash[:]).
			add("revision", fmt.Sprintf("%d", revision)).
			add("complete", fmt.Sprintf("%t", i%3 == 0)).
			add("contracts", "["+(&vettedJsonObject{}).
				addArray("contract_id", contractId).
				addBytes("stored_contract", storedContract).
				addBytes("original_creation", wantAdmission).
				text()+"]").
			sign(privateKey)
		raw, err = cut.Bytes(ctx)
		assertOriginal("work cut", raw, err, wantCut, func(raw []byte) error {
			_, err := DecodeOriginalWorkCut(ctx, raw)
			return err
		})

		// the window owner's request for that cut, and the receipt of both
		signerKey := ed25519.NewKeyFromSeed(parityRand.bytes(32))
		signer := [32]byte(signerKey[32:])
		issuedAtUnix := 1 + parityRand.Int64N(1<<40)
		expiresAtUnix := issuedAtUnix + 1 + parityRand.Int64N(3600)
		kind := []string{"start", "end"}[i%2]
		workRequest, err := SignOriginalWorkRequest(OriginalWorkRequest{
			RequestId:     requestId,
			DomainHash:    domainHash,
			ClientId:      clientId,
			Generation:    generation,
			PublicKey:     publicKey,
			Epoch:         epoch,
			Kind:          kind,
			Block:         block,
			BlockHash:     blockHash,
			IssuedAtUnix:  issuedAtUnix,
			ExpiresAtUnix: expiresAtUnix,
		}, signerKey)
		if err != nil {
			t.Fatal(err)
		}
		wantWorkRequest := (&vettedJsonObject{}).
			addString("schema", "urnetwork-sdk-whole-work-request-v1").
			addArray("request_id", requestId[:]).
			addArray("domain_hash", domainHash[:]).
			addArray("client_id", clientId[:]).
			addArray("generation", generation[:]).
			addArray("public_key", publicKey[:]).
			add("epoch", fmt.Sprintf("%d", epoch)).
			addString("kind", kind).
			add("block", fmt.Sprintf("%d", block)).
			addArray("block_hash", blockHash[:]).
			add("issued_at_unix", fmt.Sprintf("%d", issuedAtUnix)).
			add("expires_at_unix", fmt.Sprintf("%d", expiresAtUnix)).
			addArray("signer", signer[:]).
			sign(signerKey)
		raw, err = workRequest.Bytes()
		assertOriginal("work request", raw, err, wantWorkRequest, func(raw []byte) error {
			_, err := DecodeOriginalWorkRequest(raw, signer)
			return err
		})
		if _, err := DecodeOriginalWorkRequest(wantWorkRequest, publicKey); err == nil {
			t.Fatal("a work request of another signer decodes")
		}
		receipt, err := VerifyOriginalWorkSubmission(ctx, OriginalWorkCutSubmission{Request: wantWorkRequest, Cut: wantCut}, signer)
		if err != nil || receipt.RequestHash != sha256.Sum256(wantWorkRequest) || receipt.CutHash != sha256.Sum256(wantCut) {
			t.Fatalf("receipt %s of request and cut (%v)", hex.EncodeToString(receipt.CutHash[:]), err)
		}
	}
}

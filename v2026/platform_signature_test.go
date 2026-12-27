package connect

import (
	"crypto/mldsa"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A signer of the tests: a key certified by a root for a purpose, from an hour
// before the test clock for 72 hours unless the dates are given.
type platformSignatureTestSigner struct {
	key             *mldsa.PrivateKey
	certificate     []byte
	certificateHash [protocol.PlatformCertificateHashSize]byte
}

func newPlatformSignatureTestSigner(t *testing.T, root *mldsa.PrivateKey, seedByte byte, purpose protocol.PlatformKeyPurpose) *platformSignatureTestSigner {
	t.Helper()
	return newPlatformSignatureTestSignerFor(t, root, seedByte, purpose, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
}

func newPlatformSignatureTestSignerFor(t *testing.T, root *mldsa.PrivateKey, seedByte byte, purpose protocol.PlatformKeyPurpose, notBefore time.Time, notAfter time.Time) *platformSignatureTestSigner {
	t.Helper()
	key := platformAuthTestKey(t, seedByte)
	certificate, err := protocol.SignPlatformCertificate(root, &protocol.PlatformCertificate{
		Serial:    [protocol.PlatformCertificateSerialSize]byte{0x5a, seedByte, byte(purpose)},
		Purpose:   purpose,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		Names:     []string{protocol.PlatformKeyPurposeName(purpose)},
		KeyKind:   protocol.PlatformKeyKindMlDsa87,
		PublicKey: key.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &platformSignatureTestSigner{
		key:             key,
		certificate:     certificate,
		certificateHash: protocol.PlatformCertificateHash(certificate),
	}
}

// The attestation of a fixed synthetic head.
func platformSignatureTestAttestation() *protocol.KeyHistoryAttestation {
	attestation := &protocol.KeyHistoryAttestation{Generation: 3}
	for i := range attestation.DomainDigest {
		attestation.DomainDigest[i] = 0xd0 + byte(i)
	}
	for i := range attestation.ClientId {
		attestation.ClientId[i] = 0x20 + byte(i)
	}
	for i := range attestation.HeadHash {
		attestation.HeadHash[i] = 0x70 + byte(i)
	}
	return attestation
}

// A history answer's attestation of attestation by signer, with its
// certificate unless left out.
func (self *platformSignatureTestSigner) attest(t *testing.T, attestation *protocol.KeyHistoryAttestation, withCertificate bool) *ClientKeyHistoryPostQuantum {
	t.Helper()
	signature, err := protocol.SignKeyHistoryAttestation(self.key, self.certificateHash, attestation)
	if err != nil {
		t.Fatal(err)
	}
	postQuantum := &ClientKeyHistoryPostQuantum{
		CertificateHash: self.certificateHash[:],
		Signature:       signature,
	}
	if withCertificate {
		postQuantum.Certificate = self.certificate
	}
	return postQuantum
}

// A directory proof of body by signer, wire form.
func (self *platformSignatureTestSigner) prove(t *testing.T, kind uint8, body []byte) []byte {
	t.Helper()
	proof, err := protocol.SignExtenderDirectoryProof(self.key, self.certificateHash, kind, body)
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

// The count of one check's outcome.
func platformSignatureTestCount(policy *PlatformAuthPolicy, check string, outcome string) uint64 {
	return policy.Stats().Outcomes[PlatformSignatureOutcome(check, outcome)]
}

// A key history whose head a certified signer attested passes and is counted
// verified; the next answer, which leaves the certificate out because the
// client said it holds it, passes on the held certificate.
func TestKeyHistoryAttestationVerifiedIsCounted(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	policy := newPlatformAuthTestPolicy(t, root, nil)

	if query := policy.SignatureRequestQuery(PlatformSignatureCheckKeyHistory); query != PlatformSignatureRequestParameter+"=v1" {
		t.Fatalf("first request query = %q", query)
	}
	attestation := platformSignatureTestAttestation()
	if err := policy.CheckKeyHistoryAttestation(attestation, signer.attest(t, attestation, true)); err != nil {
		t.Fatal(err)
	}
	query, err := url.ParseQuery(policy.SignatureRequestQuery(PlatformSignatureCheckKeyHistory))
	if err != nil {
		t.Fatal(err)
	}
	asks, held := ParsePlatformSignatureRequest(query)
	if !asks || len(held) != 1 || !PlatformCertificateHeld(held, signer.certificateHash) {
		t.Fatalf("second request asks %t, holds %v", asks, held)
	}
	// the directory's request names no key-history certificate
	if query := policy.SignatureRequestQuery(PlatformSignatureCheckExtenderDirectory); strings.Contains(query, PlatformSignatureHeldParameter) {
		t.Fatalf("directory request query = %q", query)
	}
	if err := policy.CheckKeyHistoryAttestation(attestation, signer.attest(t, attestation, false)); err != nil {
		t.Fatal(err)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, PlatformAuthOutcomeVerified); count != 2 {
		t.Fatalf("history_verified = %d, want 2 (%v)", count, policy.Stats().Outcomes)
	}
}

// In log mode a missing or bad attestation is counted by why, and nothing is
// refused.
func TestKeyHistoryAttestationMissingOrBadIsCountedInLogMode(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	attestation := platformSignatureTestAttestation()

	otherHead := platformSignatureTestAttestation()
	otherHead.HeadHash[0] ^= 0x01
	truncated := signer.attest(t, attestation, true)
	truncated.CertificateHash = truncated.CertificateHash[:8]
	wrongCertificate := signer.attest(t, attestation, true)
	wrongCertificate.CertificateHash = make([]byte, protocol.PlatformCertificateHashSize)
	unknown := newPlatformSignatureTestSigner(t, root, 0x52, protocol.PlatformKeyPurposeKeyHistory).attest(t, attestation, false)
	directorySigner := newPlatformSignatureTestSigner(t, root, 0x53, protocol.PlatformKeyPurposeExtenderDirectory)
	expired := newPlatformSignatureTestSignerFor(t, root, 0x54, protocol.PlatformKeyPurposeKeyHistory, platformAuthTestNow.Add(-73*time.Hour), platformAuthTestNow.Add(-1*time.Hour))

	for _, c := range []struct {
		postQuantum *ClientKeyHistoryPostQuantum
		outcome     string
	}{
		{postQuantum: nil, outcome: PlatformAuthOutcomeUnavailable},
		{postQuantum: signer.attest(t, otherHead, true), outcome: protocol.PlatformAuthReasonSignature},
		{postQuantum: truncated, outcome: protocol.PlatformAuthReasonMalformed},
		{postQuantum: wrongCertificate, outcome: protocol.PlatformAuthReasonMalformed},
		{postQuantum: unknown, outcome: protocol.PlatformAuthReasonUnknownCertificate},
		{postQuantum: directorySigner.attest(t, attestation, true), outcome: protocol.PlatformAuthReasonPurpose},
		{postQuantum: expired.attest(t, attestation, true), outcome: protocol.PlatformAuthReasonExpired},
	} {
		before := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, c.outcome)
		if err := policy.CheckKeyHistoryAttestation(attestation, c.postQuantum); err != nil {
			t.Fatalf("log mode refused %s: %v", c.outcome, err)
		}
		if after := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, c.outcome); after != before+1 {
			t.Errorf("%s counted %d, want %d (%v)", c.outcome, after, before+1, policy.Stats().Outcomes)
		}
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, PlatformAuthOutcomeVerified); count != 0 {
		t.Fatalf("history_verified = %d", count)
	}
}

// A signer certified by a root the client does not pin is counted
// unpinned_root, for the history and the directory alike, and not refused in
// log mode.
func TestPlatformSignatureUnpinnedSignerIsCounted(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	otherRoot := platformAuthTestKey(t, 0x11)
	policy := newPlatformAuthTestPolicy(t, root, nil)

	historySigner := newPlatformSignatureTestSigner(t, otherRoot, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	attestation := platformSignatureTestAttestation()
	if err := policy.CheckKeyHistoryAttestation(attestation, historySigner.attest(t, attestation, true)); err != nil {
		t.Fatal(err)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckKeyHistory, protocol.PlatformAuthReasonUnpinnedRoot); count != 1 {
		t.Fatalf("history_unpinned_root = %d (%v)", count, policy.Stats().Outcomes)
	}

	directorySigner := newPlatformSignatureTestSigner(t, otherRoot, 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{directorySigner.certificate})
	body := []byte("a record body")
	if err := policy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, body, directorySigner.prove(t, protocol.ExtenderDirectoryKindRecord, body)); err != nil {
		t.Fatal(err)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, protocol.PlatformAuthReasonUnpinnedRoot); count != 1 {
		t.Fatalf("directory_unpinned_root = %d (%v)", count, policy.Stats().Outcomes)
	}
	// a certificate that failed is not named as held
	if query := policy.SignatureRequestQuery(PlatformSignatureCheckExtenderDirectory); strings.Contains(query, PlatformSignatureHeldParameter) {
		t.Fatalf("request query = %q names a failed certificate", query)
	}
}

// A directory proof by a held certified signer passes; a missing, bad,
// unknown or expired one is counted by why, and nothing is refused in log
// mode.
func TestExtenderDirectoryProofIsCountedInLogMode(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	unheld := newPlatformSignatureTestSigner(t, root, 0x62, protocol.PlatformKeyPurposeExtenderDirectory)
	expired := newPlatformSignatureTestSignerFor(t, root, 0x63, protocol.PlatformKeyPurposeExtenderDirectory, platformAuthTestNow.Add(-73*time.Hour), platformAuthTestNow.Add(-1*time.Hour))
	policy := newPlatformAuthTestPolicy(t, root, nil)
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signer.certificate, expired.certificate})

	body := []byte("a record body")
	for _, c := range []struct {
		kind    uint8
		proof   []byte
		outcome string
	}{
		{kind: protocol.ExtenderDirectoryKindRecord, proof: signer.prove(t, protocol.ExtenderDirectoryKindRecord, body), outcome: PlatformAuthOutcomeVerified},
		{kind: protocol.ExtenderDirectoryKindRevocation, proof: signer.prove(t, protocol.ExtenderDirectoryKindRevocation, body), outcome: PlatformAuthOutcomeVerified},
		{kind: protocol.ExtenderDirectoryKindRecord, proof: nil, outcome: PlatformAuthOutcomeUnavailable},
		{kind: protocol.ExtenderDirectoryKindRevocation, proof: signer.prove(t, protocol.ExtenderDirectoryKindRecord, body), outcome: protocol.PlatformAuthReasonSignature},
		{kind: protocol.ExtenderDirectoryKindRecord, proof: []byte{1, 2, 3}, outcome: protocol.PlatformAuthReasonMalformed},
		{kind: protocol.ExtenderDirectoryKindRecord, proof: unheld.prove(t, protocol.ExtenderDirectoryKindRecord, body), outcome: protocol.PlatformAuthReasonUnknownCertificate},
		{kind: protocol.ExtenderDirectoryKindRecord, proof: expired.prove(t, protocol.ExtenderDirectoryKindRecord, body), outcome: protocol.PlatformAuthReasonExpired},
	} {
		before := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, c.outcome)
		if err := policy.CheckExtenderDirectoryProof(c.kind, body, c.proof); err != nil {
			t.Fatalf("log mode refused %s: %v", c.outcome, err)
		}
		if after := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, c.outcome); after != before+1 {
			t.Errorf("%s counted %d, want %d (%v)", c.outcome, after, before+1, policy.Stats().Outcomes)
		}
	}
}

// A PQ-off client checks nothing, counts nothing, holds no certificate and
// asks for nothing.
func TestPlatformSignaturePostQuantumOffChecksNothing(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	settings := DefaultPlatformAuthSettings()
	settings.KeyHistoryRefuseFromRelease = "2026.12.1"
	settings.ExtenderDirectoryRefuseFromRelease = "2026.12.1"
	policy := newPlatformAuthTestPolicy(t, root, settings)
	policy.SetPostQuantum(false)
	signer := newPlatformSignatureTestSigner(t, root, 0x61, protocol.PlatformKeyPurposeExtenderDirectory)

	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signer.certificate})
	if err := policy.CheckKeyHistoryAttestation(platformSignatureTestAttestation(), nil); err != nil {
		t.Fatal(err)
	}
	if err := policy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, []byte("a record body"), nil); err != nil {
		t.Fatal(err)
	}
	if outcomes := policy.Stats().Outcomes; len(outcomes) != 0 {
		t.Fatalf("a PQ-off client counted %v", outcomes)
	}
	if query := policy.SignatureRequestQuery(PlatformSignatureCheckKeyHistory); query != "" {
		t.Fatalf("a PQ-off client asks %q", query)
	}
	// a nil policy is PQ-off
	var nilPolicy *PlatformAuthPolicy
	if nilPolicy.SignatureRequestQuery(PlatformSignatureCheckExtenderDirectory) != "" || nilPolicy.CheckKeyHistoryAttestation(nil, nil) != nil || nilPolicy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, nil, nil) != nil {
		t.Fatal("a nil policy checks")
	}
	policy.SetPostQuantum(true)
	if query := policy.SignatureRequestQuery(PlatformSignatureCheckExtenderDirectory); strings.Contains(query, PlatformSignatureHeldParameter) {
		t.Fatalf("a certificate offered while PQ-off was held: %q", query)
	}
}

// With a check's release gate set, a PQ-on client of that release refuses a
// failure of that check, and only of that check; a verified signature is
// never refused.
func TestPlatformSignatureRefusesFromRelease(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	settings := DefaultPlatformAuthSettings()
	settings.KeyHistoryRefuseFromRelease = "2026.12.9"
	policy := newPlatformAuthTestPolicy(t, root, settings)
	signer := newPlatformSignatureTestSigner(t, root, 0x51, protocol.PlatformKeyPurposeKeyHistory)
	attestation := platformSignatureTestAttestation()

	err := policy.CheckKeyHistoryAttestation(attestation, nil)
	var refusal *PlatformSignatureRefusal
	if !errors.Is(err, ErrPlatformSignatureRefused) || !errors.As(err, &refusal) || refusal.Outcome != PlatformSignatureOutcome(PlatformSignatureCheckKeyHistory, PlatformAuthOutcomeUnavailable) {
		t.Fatalf("a missing attestation: %v", err)
	}
	if err := policy.CheckKeyHistoryAttestation(attestation, signer.attest(t, attestation, true)); err != nil {
		t.Fatalf("a verified attestation refused: %v", err)
	}
	// the directory's gate is its own, still empty
	if err := policy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, []byte("a record body"), nil); err != nil {
		t.Fatalf("the directory refused on the history's gate: %v", err)
	}

	settings = DefaultPlatformAuthSettings()
	settings.ExtenderDirectoryRefuseFromRelease = "2026.12.10"
	later := newPlatformAuthTestPolicy(t, root, settings)
	// the policy's release is 2026.12.9, before the gate
	if err := later.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, []byte("a record body"), nil); err != nil {
		t.Fatalf("a release before the gate refused: %v", err)
	}
	settings.ExtenderDirectoryRefuseFromRelease = "2026.12.9"
	if err := later.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, []byte("a record body"), nil); !errors.Is(err, ErrPlatformSignatureRefused) {
		t.Fatalf("a release at the gate did not refuse: %v", err)
	}
}

// No release refuses either check until the owner says so, in a change of its
// own, and the default settings refuse nothing.
func TestPlatformSignatureRefuseFromReleases(t *testing.T) {
	if PlatformKeyHistoryRefuseFromRelease != "" {
		t.Fatalf("PlatformKeyHistoryRefuseFromRelease = %q: refusing starts only with the owner's go, in its own change", PlatformKeyHistoryRefuseFromRelease)
	}
	if PlatformExtenderDirectoryRefuseFromRelease != "" {
		t.Fatalf("PlatformExtenderDirectoryRefuseFromRelease = %q: refusing starts only with the owner's go, in its own change", PlatformExtenderDirectoryRefuseFromRelease)
	}
	root := platformAuthTestKey(t, 0x01)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	if policy.refusesSignature(PlatformSignatureCheckKeyHistory) || policy.refusesSignature(PlatformSignatureCheckExtenderDirectory) {
		t.Fatal("the default settings refuse")
	}
}

// Every signature outcome is in the closed set the platform counts, fits a
// report name, and survives the report header and the QUIC request.
func TestPlatformSignatureOutcomesAreReported(t *testing.T) {
	outcomes := PlatformSignatureOutcomes()
	if len(outcomes) != 20 {
		t.Fatalf("%d signature outcomes", len(outcomes))
	}
	report := map[string]uint32{}
	for _, outcome := range outcomes {
		if !IsPlatformAuthOutcome(outcome) {
			t.Fatalf("%s is not in the closed set", outcome)
		}
		report[outcome] = 1000
	}
	for _, outcome := range PlatformAuthOutcomes {
		report[outcome] = 1000
	}
	header := formatPlatformAuthReport(report)
	if parsed := ParsePlatformAuthReport(header, 1000); len(parsed) != len(PlatformAuthOutcomes) {
		t.Fatalf("a report of every outcome (%d bytes) parsed %d of %d", len(header), len(parsed), len(PlatformAuthOutcomes))
	}
	encoded, err := (&protocol.PlatformAuthRequest{Report: report}).Encode()
	if err != nil {
		t.Fatalf("a request of every outcome: %v", err)
	}
	request, err := protocol.ParsePlatformAuthRequest(encoded)
	if err != nil || len(request.Report) != len(PlatformAuthOutcomes) {
		t.Fatalf("a request of every outcome parsed %v: %v", request, err)
	}
}

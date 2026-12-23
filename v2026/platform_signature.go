package connect

// platform_signature.go — a PQ-on client's check of the platform's other
// post-quantum signatures (G6, G8; PLATFORM-AUTH.md §11, §12).
//
// The platform signs two more things a PQ-on client trusts, each classically
// today and now also with ML-DSA-87, by a signer the pinned roots certify for
// a purpose of its own:
//   - the key-history signer attests the head of a peer's signed key
//     registration history (the answer of `/key/<client_id>/history`), beside
//     the operator's secp256k1 signature on each generation (G6);
//   - the extender directory signer signs each directory record and revocation
//     beside the Ed25519 root (G8).
//
// The check lives on the PlatformAuthPolicy, which holds the pinned roots,
// whether the client is PQ-on, its release, its clock and its counts. A PQ-off
// client checks nothing and asks for nothing. Each check ends in one outcome,
// its check's name then the outcome ("history_verified",
// "directory_unpinned_root"), counted with the connections' outcomes and
// reported to the platform on a later proof request (log mode).
//
// Refusing is built in and on by default, but held by a release, one for each
// check: KeyHistoryRefuseFromRelease and ExtenderDirectoryRefuseFromRelease,
// whose defaults are compiled in below. While a default is empty, no release
// refuses for its check. There is no remote switch.
//
// The signers' certificates reach the client with what they sign: a key
// history answer carries its signer's certificate unless the client said it
// holds it, and a PQ-on client's hello asks for the directory signers'
// certificates. A certificate is verified under the roots once, by hash, and
// its dates on every use.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The first app release whose PQ-on clients refuse a key history whose
// post-quantum attestation does not verify (yyyy.m.d). "" means no release
// refuses: the check only counts (log mode). The owner sets it, after two weeks
// with no failures, to the release that starts refusing;
// TestPlatformSignatureRefuseFromReleases holds it, so a change is always on
// purpose.
const PlatformKeyHistoryRefuseFromRelease = ""

// The first app release whose PQ-on clients refuse an extender directory
// record or revocation whose post-quantum proof does not verify (yyyy.m.d).
// "" means no release refuses: the check only counts (log mode). Held like
// PlatformKeyHistoryRefuseFromRelease.
const PlatformExtenderDirectoryRefuseFromRelease = ""

// The checks of the platform's signatures, as the prefixes of their outcomes.
const (
	PlatformSignatureCheckKeyHistory        = "history"
	PlatformSignatureCheckExtenderDirectory = "directory"
)

// How a request asks for the platform's post-quantum signature: the query
// parameter PlatformSignatureRequestParameter with PlatformAuthRequestVersion,
// and, when the client holds certificates of the signer, the parameter
// PlatformSignatureHeldParameter with their hash prefixes (base64url, comma
// separated). A PQ-off client asks for nothing.
const (
	PlatformSignatureRequestParameter = "post_quantum"
	PlatformSignatureHeldParameter    = "have"
)

// The outcomes of a check, after its prefix: verified, unavailable (nothing
// was signed: an older platform, one without a signer key in date, one too
// busy to sign, or a channel that does not carry the signature), and every
// reason a certificate or a signature fails.
var platformSignatureOutcomeSuffixes = []string{
	PlatformAuthOutcomeVerified,
	PlatformAuthOutcomeUnavailable,
	protocol.PlatformAuthReasonMalformed,
	protocol.PlatformAuthReasonUnknownCertificate,
	protocol.PlatformAuthReasonUnpinnedRoot,
	protocol.PlatformAuthReasonCertificateSignature,
	protocol.PlatformAuthReasonExpired,
	protocol.PlatformAuthReasonNotYetValid,
	protocol.PlatformAuthReasonPurpose,
	protocol.PlatformAuthReasonSignature,
}

// The outcome of a check as counted and reported: its check, then its outcome.
func PlatformSignatureOutcome(check string, outcome string) string {
	return check + "_" + outcome
}

// Every outcome of the signature checks, in check order.
func PlatformSignatureOutcomes() []string {
	outcomes := []string{}
	for _, check := range []string{PlatformSignatureCheckKeyHistory, PlatformSignatureCheckExtenderDirectory} {
		for _, suffix := range platformSignatureOutcomeSuffixes {
			outcomes = append(outcomes, PlatformSignatureOutcome(check, suffix))
		}
	}
	return outcomes
}

// The error of a signed answer refused because the platform's post-quantum
// signature on it did not verify.
var ErrPlatformSignatureRefused = errors.New("the platform's post-quantum signature did not verify")

// An answer refused for its check's outcome. It is ErrPlatformSignatureRefused.
type PlatformSignatureRefusal struct {
	// PlatformSignatureCheck...
	Check string
	// the outcome, after its check's prefix
	Outcome string
}

// See error.
func (self *PlatformSignatureRefusal) Error() string {
	return fmt.Sprintf("%s: %s (%s)", ErrPlatformSignatureRefused, self.Check, self.Outcome)
}

// See errors.Is.
func (self *PlatformSignatureRefusal) Is(target error) bool {
	return target == ErrPlatformSignatureRefused
}

// The post-quantum attestation of a key history's head, as a history answer
// carries it (GetClientKeyHistoryResult.PostQuantum).
type ClientKeyHistoryPostQuantum struct {
	// The key-history signer's certificate; left out when the request said
	// the client holds it.
	Certificate []byte `json:"certificate,omitempty"`
	// protocol.PlatformCertificateHash of the signer's certificate, 32 bytes.
	CertificateHash []byte `json:"certificate_hash"`
	// ML-DSA-87 over the attestation (protocol.SignKeyHistoryAttestation).
	Signature []byte `json:"signature"`
}

// One signer certificate held: as it arrived, and what its verification under
// the roots found (signature, issuer, purpose and shape; never its dates).
type platformSignerCertificate struct {
	purpose protocol.PlatformKeyPurpose
	// nil when the verification failed
	verified *protocol.VerifiedPlatformCertificate
	// why the verification failed, a protocol.PlatformAuthReason...
	reason string
}

// The purpose a check's signer is certified for.
func platformSignatureCheckPurpose(check string) protocol.PlatformKeyPurpose {
	if check == PlatformSignatureCheckKeyHistory {
		return protocol.PlatformKeyPurposeKeyHistory
	}
	return protocol.PlatformKeyPurposeExtenderDirectory
}

// Keeps a signer certificate of a purpose, verified now under the roots, the
// oldest dropped past capacity. One already held is kept as it was.
func (self *PlatformAuthPolicy) holdSignerCertificate(purpose protocol.PlatformKeyPurpose, encoded []byte) {
	if self.settings.SignerCertificateCacheCapacity <= 0 || len(encoded) == 0 {
		return
	}
	hash := protocol.PlatformCertificateHash(encoded)
	held := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		_, ok := self.signerCertificates[hash]
		return ok
	}()
	if held {
		return
	}
	// verified outside the lock: one ML-DSA-87 verification
	signerCertificate := &platformSignerCertificate{
		purpose: purpose,
	}
	verified, err := self.roots.VerifyCertificateSignature(encoded, purpose)
	if err != nil {
		signerCertificate.reason = protocol.PlatformAuthErrorReason(err)
	} else {
		signerCertificate.verified = verified
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, ok := self.signerCertificates[hash]; ok {
		return
	}
	self.signerCertificates[hash] = signerCertificate
	self.signerCertificateHashes = append(self.signerCertificateHashes, hash)
	for self.settings.SignerCertificateCacheCapacity < len(self.signerCertificateHashes) {
		delete(self.signerCertificates, self.signerCertificateHashes[0])
		self.signerCertificateHashes = self.signerCertificateHashes[1:]
	}
}

// Keeps signer certificates of a purpose that arrived together, such as the
// directory signers' of a hello answer. A PQ-off client keeps none.
func (self *PlatformAuthPolicy) HoldSignerCertificates(purpose protocol.PlatformKeyPurpose, encodedCertificates [][]byte) {
	if self == nil || !self.postQuantum.Load() {
		return
	}
	for _, encoded := range encodedCertificates {
		self.holdSignerCertificate(purpose, encoded)
	}
}

// The verified signer certificate of a purpose with hash, or why there is
// none: the reason its verification failed, or unknown_certificate when none
// is held. Its dates are not checked here.
func (self *PlatformAuthPolicy) signerCertificate(purpose protocol.PlatformKeyPurpose, hash [protocol.PlatformCertificateHashSize]byte) (*protocol.VerifiedPlatformCertificate, string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	signerCertificate, ok := self.signerCertificates[hash]
	if !ok {
		return nil, protocol.PlatformAuthReasonUnknownCertificate
	}
	if signerCertificate.purpose != purpose {
		return nil, protocol.PlatformAuthReasonPurpose
	}
	if signerCertificate.verified == nil {
		return nil, signerCertificate.reason
	}
	return signerCertificate.verified, ""
}

// The query a request of a PQ-on client adds to ask for the signature of a
// check: the version, and the hash prefixes of the signer certificates it
// holds and verified, newest first, at most
// protocol.PlatformAuthMaxHeldCertificateCount. "" for a PQ-off client, which
// asks for nothing.
func (self *PlatformAuthPolicy) SignatureRequestQuery(check string) string {
	if self == nil || !self.postQuantum.Load() {
		return ""
	}
	purpose := platformSignatureCheckPurpose(check)
	values := url.Values{}
	values.Set(PlatformSignatureRequestParameter, PlatformAuthRequestVersion)
	prefixes := func() []string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		prefixes := []string{}
		for i := len(self.signerCertificateHashes) - 1; 0 <= i && len(prefixes) < protocol.PlatformAuthMaxHeldCertificateCount; i -= 1 {
			hash := self.signerCertificateHashes[i]
			signerCertificate := self.signerCertificates[hash]
			if signerCertificate.purpose != purpose || signerCertificate.verified == nil {
				continue
			}
			prefix := protocol.PlatformCertificateHashPrefix(hash)
			prefixes = append(prefixes, base64.RawURLEncoding.EncodeToString(prefix[:]))
		}
		return prefixes
	}()
	if 0 < len(prefixes) {
		values.Set(PlatformSignatureHeldParameter, strings.Join(prefixes, ","))
	}
	return values.Encode()
}

// Reads a request's query: whether it asks for the platform's signature
// (version v1), and the hash prefixes of the signer certificates the client
// holds. Malformed prefixes are skipped; the server then sends the
// certificate.
func ParsePlatformSignatureRequest(values url.Values) (bool, [][protocol.PlatformCertificateHashPrefixSize]byte) {
	if values.Get(PlatformSignatureRequestParameter) != PlatformAuthRequestVersion {
		return false, nil
	}
	prefixes := [][protocol.PlatformCertificateHashPrefixSize]byte{}
	for _, encoded := range strings.Split(values.Get(PlatformSignatureHeldParameter), ",") {
		if protocol.PlatformAuthMaxHeldCertificateCount <= len(prefixes) {
			break
		}
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil || len(decoded) != protocol.PlatformCertificateHashPrefixSize {
			continue
		}
		var prefix [protocol.PlatformCertificateHashPrefixSize]byte
		copy(prefix[:], decoded)
		prefixes = append(prefixes, prefix)
	}
	return true, prefixes
}

// Whether held names the certificate with hash.
func PlatformCertificateHeld(held [][protocol.PlatformCertificateHashPrefixSize]byte, hash [protocol.PlatformCertificateHashSize]byte) bool {
	return slices.Contains(held, protocol.PlatformCertificateHashPrefix(hash))
}

// Whether a failed check of a signature refuses what it signed: a PQ-on
// client whose release is at or after the check's gate.
func (self *PlatformAuthPolicy) refusesSignature(check string) bool {
	if self == nil || !self.postQuantum.Load() {
		return false
	}
	gate := self.settings.ExtenderDirectoryRefuseFromRelease
	if check == PlatformSignatureCheckKeyHistory {
		gate = self.settings.KeyHistoryRefuseFromRelease
	}
	return platformAuthReleaseAtLeast(self.appVersion, gate)
}

// Counts a signature check's outcome. A refusal when the check refuses and the
// outcome is not verified; nil otherwise, so in log mode a failure is counted
// and what it signed is taken as before.
func (self *PlatformAuthPolicy) noteSignature(check string, outcome string) error {
	name := PlatformSignatureOutcome(check, outcome)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.outcomes[name] += 1
		self.unreported[name] += 1
	}()
	if self.noteObserverForTest != nil {
		self.noteObserverForTest(check, name)
	}
	if outcome != PlatformAuthOutcomeVerified && self.refusesSignature(check) {
		return &PlatformSignatureRefusal{Check: check, Outcome: name}
	}
	return nil
}

// The outcome of a signature under the signer certificate with hash, which a
// check of purpose holds (or carries, as encoded): the certificate must be
// held and verified, in date, and the signature must verify under it.
func (self *PlatformAuthPolicy) signatureOutcome(
	purpose protocol.PlatformKeyPurpose,
	hash [protocol.PlatformCertificateHashSize]byte,
	verify func(verified *protocol.VerifiedPlatformCertificate) error,
) string {
	verified, reason := self.signerCertificate(purpose, hash)
	if verified == nil {
		return reason
	}
	if err := verified.CheckTime(self.now(), self.settings.ClockSkew); err != nil {
		return protocol.PlatformAuthErrorReason(err)
	}
	if err := verify(verified); err != nil {
		return protocol.PlatformAuthErrorReason(err)
	}
	return PlatformAuthOutcomeVerified
}

// Checks the post-quantum attestation of a key history whose classical chain
// verified (G6), for a PQ-on client, and counts the outcome: postQuantum must
// carry a signature of a key-history signer the roots certified, in date,
// over attestation (the history's domain, client, head generation and head
// hash). Nil postQuantum counts unavailable. A PQ-off client checks nothing.
// A refusal (PlatformSignatureRefusal) only when the check refuses
// (KeyHistoryRefuseFromRelease); nil in log mode, whatever the outcome.
func (self *PlatformAuthPolicy) CheckKeyHistoryAttestation(
	attestation *protocol.KeyHistoryAttestation,
	postQuantum *ClientKeyHistoryPostQuantum,
) error {
	if self == nil || !self.postQuantum.Load() {
		return nil
	}
	outcome := func() string {
		if postQuantum == nil {
			return PlatformAuthOutcomeUnavailable
		}
		if len(postQuantum.CertificateHash) != protocol.PlatformCertificateHashSize || len(postQuantum.Signature) == 0 {
			return protocol.PlatformAuthReasonMalformed
		}
		hash := [protocol.PlatformCertificateHashSize]byte(postQuantum.CertificateHash)
		if postQuantum.Certificate != nil {
			if protocol.PlatformCertificateHash(postQuantum.Certificate) != hash {
				return protocol.PlatformAuthReasonMalformed
			}
			self.holdSignerCertificate(protocol.PlatformKeyPurposeKeyHistory, postQuantum.Certificate)
		}
		return self.signatureOutcome(protocol.PlatformKeyPurposeKeyHistory, hash, func(verified *protocol.VerifiedPlatformCertificate) error {
			return verified.VerifyKeyHistoryAttestation(attestation, postQuantum.Signature)
		})
	}()
	return self.noteSignature(PlatformSignatureCheckKeyHistory, outcome)
}

// Checks the post-quantum proof of one extender directory record or
// revocation whose Ed25519 root signature verified (G8), for a PQ-on client,
// and counts the outcome: encodedProof must be a signature of a directory
// signer the roots certified, in date, over the body (kind
// protocol.ExtenderDirectoryKind...). An empty proof counts unavailable. A
// PQ-off client checks nothing. A refusal (PlatformSignatureRefusal) only when
// the check refuses (ExtenderDirectoryRefuseFromRelease); nil in log mode,
// whatever the outcome.
func (self *PlatformAuthPolicy) CheckExtenderDirectoryProof(kind uint8, body []byte, encodedProof []byte) error {
	_, err := self.checkExtenderDirectoryProof(kind, body, encodedProof)
	return err
}

// As CheckExtenderDirectoryProof, with the outcome it counted, after its
// check's prefix (platformSignatureOutcomeSuffixes): "" when it checked
// nothing. The directory keeps the outcome beside a record it holds once the
// record's proof is dropped (ExtenderDirectory.checkPostQuantumRecord).
func (self *PlatformAuthPolicy) checkExtenderDirectoryProof(kind uint8, body []byte, encodedProof []byte) (string, error) {
	if self == nil || !self.postQuantum.Load() {
		return "", nil
	}
	outcome := func() string {
		if len(encodedProof) == 0 {
			return PlatformAuthOutcomeUnavailable
		}
		proof, err := protocol.ParseExtenderDirectoryProof(encodedProof)
		if err != nil {
			return protocol.PlatformAuthErrorReason(err)
		}
		return self.signatureOutcome(protocol.PlatformKeyPurposeExtenderDirectory, proof.CertificateHash, func(verified *protocol.VerifiedPlatformCertificate) error {
			return verified.VerifyExtenderDirectoryProof(kind, body, proof)
		})
	}()
	return outcome, self.noteSignature(PlatformSignatureCheckExtenderDirectory, outcome)
}

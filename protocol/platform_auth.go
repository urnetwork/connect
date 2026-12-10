// Post-quantum authentication of the platform's servers (G2; connect
// PLATFORM-AUTH.md).
//
// The apps pin ML-DSA-87 root keys. A root certifies short-lived ML-DSA-87
// keys: the server keys of the fronts, and the platform's other online signing
// keys (the key-history signer, G6, and the extender directory signer, G8),
// each certificate naming its purpose so none can stand for another. On each
// connection a front signs the connection's TLS exporter with its server key,
// and the client checks the chain to a pinned root and the signature over its
// own exporter.
//
// Every signed byte string has fixed widths and starts with a version tag, so
// each has exactly one spelling, and its tag is also the ML-DSA context of its
// signature, so a signature made for one kind of statement verifies for no
// other.
//
// The functions are pure and safe for concurrent use. PlatformRoots and
// VerifiedPlatformCertificate are immutable and may be shared.
package protocol

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	// The tag of a certificate, and the ML-DSA context of its root's
	// signature.
	PlatformCertificateSchema = "urnetwork-platform-certificate-v1"
	// The tag of the statement a server key signs over a connection's
	// exporter, and the ML-DSA context of that signature.
	PlatformAuthProofSchema = "urnetwork-platform-auth-proof-v1"
	// The tag of a proof request a client sends on its own QUIC stream.
	PlatformAuthRequestSchema = "urnetwork-platform-auth-request-v1"
	// The tag of the answer a server sends on its own QUIC stream.
	PlatformAuthResponseSchema = "urnetwork-platform-auth-response-v1"

	// The TLS exporter a proof signs: this label, no context, this width.
	PlatformAuthExporterLabel = "urnetwork-platform-auth-v1"
	PlatformAuthExporterSize  = 32

	// The tag of a key id and of a certificate hash.
	platformKeyIdSchema           = "urnetwork-platform-key-id-v1"
	platformCertificateHashSchema = "urnetwork-platform-certificate-hash-v1"

	PlatformKeyIdSize             = 32
	PlatformCertificateHashSize   = 32
	PlatformCertificateSerialSize = 16
	// The prefix of a certificate hash by which a client names a certificate
	// it holds.
	PlatformCertificateHashPrefixSize = 16
	// The most certificates a client names as held in one request.
	PlatformAuthMaxHeldCertificateCount = 4

	PlatformCertificateMaxNameCount  = 8
	PlatformCertificateMaxNameLength = 32

	// A certificate lives at most this long, by rule, whatever its purpose: a
	// certificate issued by mistake cannot outlive the week. The issuer
	// certifies every online key for 72 hours a day at a time.
	PlatformCertificateMaxValidity = 7 * 24 * time.Hour

	// The version byte of a proof on the wire.
	PlatformAuthProofVersion = 1
	// The flag of a proof that carries its certificate.
	platformAuthProofFlagCertificate = 0x01
	// The largest proof, certificate and request the wire carries.
	PlatformAuthProofMaxSize       = 32 * 1024
	PlatformCertificateMaxSize     = 16 * 1024
	PlatformAuthRequestMaxSize     = 4 * 1024
	platformAuthReportMaxNameCount = 32
)

// The kind of a certified key or of a root.
type PlatformKeyKind uint8

const (
	PlatformKeyKindMlDsa87 PlatformKeyKind = 1
)

// What a certified key may sign.
type PlatformKeyPurpose uint8

const (
	// a front's server key: signs the TLS exporters of its connections
	PlatformKeyPurposeServer PlatformKeyPurpose = 1
	// the key-history signer (G6)
	PlatformKeyPurposeKeyHistory PlatformKeyPurpose = 2
	// the extender directory signer (G8)
	PlatformKeyPurposeExtenderDirectory PlatformKeyPurpose = 3
)

// The services a server certificate names, and a proof is for.
const (
	PlatformServiceApi     = "api"
	PlatformServiceConnect = "connect"
)

// The status of a server's answer on its QUIC stream.
const (
	// a proof follows
	PlatformAuthResponseStatusProof uint8 = 0
	// the server holds no server key in date
	PlatformAuthResponseStatusNoKey uint8 = 1
	// the server did not sign: too many signatures at once
	PlatformAuthResponseStatusBusy uint8 = 2
)

// Why a certificate or a proof failed, as the client's outcomes name it.
const (
	PlatformAuthReasonMalformed            = "malformed"
	PlatformAuthReasonUnknownCertificate   = "unknown_certificate"
	PlatformAuthReasonUnpinnedRoot         = "unpinned_root"
	PlatformAuthReasonCertificateSignature = "certificate_signature"
	PlatformAuthReasonExpired              = "expired"
	PlatformAuthReasonNotYetValid          = "not_yet_valid"
	PlatformAuthReasonPurpose              = "purpose"
	PlatformAuthReasonProofSignature       = "proof_signature"
)

// Every failed certificate or proof is this error (errors.Is).
var ErrPlatformAuthInvalid = errors.New("platform authentication is invalid")

// A failed certificate or proof, with why.
type PlatformAuthError struct {
	// PlatformAuthReason...
	Reason string
	Detail string
}

// See error.
func (self *PlatformAuthError) Error() string {
	if self.Detail == "" {
		return fmt.Sprintf("%s: %s", ErrPlatformAuthInvalid, self.Reason)
	}
	return fmt.Sprintf("%s: %s (%s)", ErrPlatformAuthInvalid, self.Reason, self.Detail)
}

// See errors.Is.
func (self *PlatformAuthError) Is(target error) bool {
	return target == ErrPlatformAuthInvalid
}

func newPlatformAuthError(reason string, format string, a ...any) error {
	return &PlatformAuthError{
		Reason: reason,
		Detail: fmt.Sprintf(format, a...),
	}
}

// The reason of a failed certificate or proof; malformed for any other error.
func PlatformAuthErrorReason(err error) string {
	var platformAuthErr *PlatformAuthError
	if errors.As(err, &platformAuthErr) {
		return platformAuthErr.Reason
	}
	return PlatformAuthReasonMalformed
}

// The ML-DSA parameters of a kind; false for a kind this build does not know.
func platformKeyParameters(kind PlatformKeyKind) (mldsa.Parameters, bool) {
	switch kind {
	case PlatformKeyKindMlDsa87:
		return mldsa.MLDSA87(), true
	default:
		return mldsa.Parameters{}, false
	}
}

// The short name of a kind ("ml-dsa-87"), or "" for one this build does not
// know.
func PlatformKeyKindName(kind PlatformKeyKind) string {
	switch kind {
	case PlatformKeyKindMlDsa87:
		return "ml-dsa-87"
	default:
		return ""
	}
}

// The short name of a purpose, for logs and metric labels, or "" for one this
// build does not know.
func PlatformKeyPurposeName(purpose PlatformKeyPurpose) string {
	switch purpose {
	case PlatformKeyPurposeServer:
		return "server"
	case PlatformKeyPurposeKeyHistory:
		return "key-history"
	case PlatformKeyPurposeExtenderDirectory:
		return "extender-directory"
	default:
		return ""
	}
}

// A key's id: SHA-256 over the tag, a zero byte, the kind and the public key.
func PlatformKeyId(kind PlatformKeyKind, publicKey []byte) ([PlatformKeyIdSize]byte, error) {
	parameters, ok := platformKeyParameters(kind)
	if !ok {
		return [PlatformKeyIdSize]byte{}, newPlatformAuthError(PlatformAuthReasonMalformed, "unknown key kind %d", kind)
	}
	if len(publicKey) != parameters.PublicKeySize() {
		return [PlatformKeyIdSize]byte{}, newPlatformAuthError(PlatformAuthReasonMalformed, "key width %d", len(publicKey))
	}
	data := make([]byte, 0, len(platformKeyIdSchema)+1+1+len(publicKey))
	data = append(data, platformKeyIdSchema...)
	data = append(data, 0)
	data = append(data, byte(kind))
	data = append(data, publicKey...)
	return sha256.Sum256(data), nil
}

// A certificate's hash: SHA-256 over the tag, a zero byte and the whole
// encoded certificate, its signature included.
func PlatformCertificateHash(encoded []byte) [PlatformCertificateHashSize]byte {
	data := make([]byte, 0, len(platformCertificateHashSchema)+1+len(encoded))
	data = append(data, platformCertificateHashSchema...)
	data = append(data, 0)
	data = append(data, encoded...)
	return sha256.Sum256(data)
}

// The prefix of a certificate hash a client names a held certificate by.
func PlatformCertificateHashPrefix(hash [PlatformCertificateHashSize]byte) [PlatformCertificateHashPrefixSize]byte {
	var prefix [PlatformCertificateHashPrefixSize]byte
	copy(prefix[:], hash[:PlatformCertificateHashPrefixSize])
	return prefix
}

// The pinned roots. Immutable.
type PlatformRoots struct {
	keyIdKeys map[[PlatformKeyIdSize]byte]*platformRoot
}

type platformRoot struct {
	kind      PlatformKeyKind
	publicKey *mldsa.PublicKey
}

// One root to pin: its kind and its encoded public key.
type PlatformRootKey struct {
	Kind      PlatformKeyKind
	PublicKey []byte
}

// Pins the given roots, each parsed once. A key of an unknown kind or width
// fails.
func NewPlatformRoots(rootKeys ...PlatformRootKey) (*PlatformRoots, error) {
	keyIdKeys := map[[PlatformKeyIdSize]byte]*platformRoot{}
	for _, rootKey := range rootKeys {
		parameters, ok := platformKeyParameters(rootKey.Kind)
		if !ok {
			return nil, fmt.Errorf("root of unknown kind %d", rootKey.Kind)
		}
		keyId, err := PlatformKeyId(rootKey.Kind, rootKey.PublicKey)
		if err != nil {
			return nil, err
		}
		publicKey, err := mldsa.NewPublicKey(parameters, rootKey.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("root encoding: %w", err)
		}
		keyIdKeys[keyId] = &platformRoot{
			kind:      rootKey.Kind,
			publicKey: publicKey,
		}
	}
	return &PlatformRoots{
		keyIdKeys: keyIdKeys,
	}, nil
}

// The ids of the pinned roots, sorted.
func (self *PlatformRoots) KeyIds() [][PlatformKeyIdSize]byte {
	keyIds := [][PlatformKeyIdSize]byte{}
	if self == nil {
		return keyIds
	}
	for keyId := range self.keyIdKeys {
		keyIds = append(keyIds, keyId)
	}
	slices.SortFunc(keyIds, func(a [PlatformKeyIdSize]byte, b [PlatformKeyIdSize]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	return keyIds
}

// What a certificate says. The issuer's signature is not part of it.
type PlatformCertificate struct {
	IssuerKeyId [PlatformKeyIdSize]byte
	Serial      [PlatformCertificateSerialSize]byte
	Purpose     PlatformKeyPurpose
	// whole seconds
	NotBefore time.Time
	NotAfter  time.Time
	// the services the key serves: sorted, unique
	Names     []string
	KeyKind   PlatformKeyKind
	PublicKey []byte
}

// Whether a name has the allowed shape: 1-32 bytes of a-z, 0-9 and '-'.
func validPlatformCertificateName(name string) bool {
	if len(name) == 0 || PlatformCertificateMaxNameLength < len(name) {
		return false
	}
	for i := 0; i < len(name); i += 1 {
		c := name[i]
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// The bytes the issuer signs: tag, zero byte, issuer key id, serial, purpose,
// not before, not after, the names, key kind and public key. Each part has the
// one width its kind allows, so the encoding has one spelling.
func (self *PlatformCertificate) signedBytes() ([]byte, error) {
	if PlatformKeyPurposeName(self.Purpose) == "" {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "unknown purpose %d", self.Purpose)
	}
	parameters, ok := platformKeyParameters(self.KeyKind)
	if !ok {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "unknown key kind %d", self.KeyKind)
	}
	if len(self.PublicKey) != parameters.PublicKeySize() {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "key width %d", len(self.PublicKey))
	}
	if len(self.Names) == 0 || PlatformCertificateMaxNameCount < len(self.Names) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "%d names", len(self.Names))
	}
	for i, name := range self.Names {
		if !validPlatformCertificateName(name) {
			return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "name %q", name)
		}
		// sorted and unique, so a set has one spelling
		if 0 < i && self.Names[i-1] >= name {
			return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "names not sorted and unique")
		}
	}
	notBefore := self.NotBefore.Unix()
	notAfter := self.NotAfter.Unix()
	if notAfter <= notBefore {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "not after is not after not before")
	}
	size := len(PlatformCertificateSchema) + 1 + PlatformKeyIdSize + PlatformCertificateSerialSize + 1 + 8 + 8 + 1 + 1 + len(self.PublicKey)
	for _, name := range self.Names {
		size += 1 + len(name)
	}
	data := make([]byte, 0, size)
	data = append(data, PlatformCertificateSchema...)
	data = append(data, 0)
	data = append(data, self.IssuerKeyId[:]...)
	data = append(data, self.Serial[:]...)
	data = append(data, byte(self.Purpose))
	data = binary.BigEndian.AppendUint64(data, uint64(notBefore))
	data = binary.BigEndian.AppendUint64(data, uint64(notAfter))
	data = append(data, byte(len(self.Names)))
	for _, name := range self.Names {
		data = append(data, byte(len(name)))
		data = append(data, name...)
	}
	data = append(data, byte(self.KeyKind))
	data = append(data, self.PublicKey...)
	return data, nil
}

// Signs a certificate with a root, which becomes its issuer, and returns the
// encoded certificate: the signed bytes, then the signature. The signature is
// hedged (FIPS 204), so two calls give different certificates.
func SignPlatformCertificate(root *mldsa.PrivateKey, certificate *PlatformCertificate) ([]byte, error) {
	return signPlatformCertificate(root, certificate, func(message []byte, options *mldsa.Options) ([]byte, error) {
		return root.Sign(nil, message, options)
	})
}

// As SignPlatformCertificate, with the signing function given, so a test can
// sign deterministically.
func signPlatformCertificate(
	root *mldsa.PrivateKey,
	certificate *PlatformCertificate,
	sign func(message []byte, options *mldsa.Options) ([]byte, error),
) ([]byte, error) {
	if root == nil {
		return nil, errors.New("no root")
	}
	rootKind, ok := platformKeyKindOf(root.PublicKey().Parameters())
	if !ok {
		return nil, errors.New("root of unknown kind")
	}
	issuerKeyId, err := PlatformKeyId(rootKind, root.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	signed := *certificate
	signed.IssuerKeyId = issuerKeyId
	data, err := signed.signedBytes()
	if err != nil {
		return nil, err
	}
	signature, err := sign(data, &mldsa.Options{Context: PlatformCertificateSchema})
	if err != nil {
		return nil, err
	}
	return append(data, signature...), nil
}

// The kind of a parameter set, false for one without a kind here.
func platformKeyKindOf(parameters mldsa.Parameters) (PlatformKeyKind, bool) {
	if parameters == mldsa.MLDSA87() {
		return PlatformKeyKindMlDsa87, true
	}
	return 0, false
}

// Reads an encoded certificate without checking its signature: what it says,
// the signed bytes, and the signature (everything after the signed bytes).
func ParsePlatformCertificate(encoded []byte) (*PlatformCertificate, []byte, []byte, error) {
	if PlatformCertificateMaxSize < len(encoded) {
		return nil, nil, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "certificate of %d bytes", len(encoded))
	}
	reader := platformAuthReader{data: encoded}
	if !reader.readTag(PlatformCertificateSchema) {
		return nil, nil, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "certificate tag")
	}
	certificate := &PlatformCertificate{}
	reader.readInto(certificate.IssuerKeyId[:])
	reader.readInto(certificate.Serial[:])
	certificate.Purpose = PlatformKeyPurpose(reader.readByte())
	certificate.NotBefore = time.Unix(int64(reader.readUint64()), 0).UTC()
	certificate.NotAfter = time.Unix(int64(reader.readUint64()), 0).UTC()
	nameCount := int(reader.readByte())
	for range nameCount {
		nameLength := int(reader.readByte())
		certificate.Names = append(certificate.Names, string(reader.read(nameLength)))
	}
	certificate.KeyKind = PlatformKeyKind(reader.readByte())
	parameters, ok := platformKeyParameters(certificate.KeyKind)
	if !ok {
		return nil, nil, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "unknown key kind %d", certificate.KeyKind)
	}
	certificate.PublicKey = bytes.Clone(reader.read(parameters.PublicKeySize()))
	if reader.failed {
		return nil, nil, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "certificate truncated")
	}
	signedLength := reader.offset
	// re-encoding must give the same bytes, so a certificate has one spelling
	// (sorted unique names, a known purpose, a positive validity)
	signed, err := certificate.signedBytes()
	if err != nil {
		return nil, nil, nil, err
	}
	if !bytes.Equal(signed, encoded[:signedLength]) {
		return nil, nil, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "certificate is not canonical")
	}
	return certificate, encoded[:signedLength], encoded[signedLength:], nil
}

// A certificate whose issuer, signature, purpose and shape were checked under
// the pinned roots, with its key parsed once. Its dates are checked on every
// use (CheckTime). Immutable.
type VerifiedPlatformCertificate struct {
	certificate *PlatformCertificate
	hash        [PlatformCertificateHashSize]byte
	encoded     []byte
	publicKey   *mldsa.PublicKey
}

func (self *VerifiedPlatformCertificate) Certificate() *PlatformCertificate {
	return self.certificate
}

func (self *VerifiedPlatformCertificate) Hash() [PlatformCertificateHashSize]byte {
	return self.hash
}

// The encoded certificate.
func (self *VerifiedPlatformCertificate) Encoded() []byte {
	return self.encoded
}

// Checks an encoded certificate under the pinned roots for a purpose, at now,
// allowing clockSkew either way: the issuer must be pinned, its signature
// must verify, the purpose must be the one expected, the certificate must
// live at most PlatformCertificateMaxValidity, whatever its purpose, and now
// must be in its dates.
func (self *PlatformRoots) VerifyCertificate(
	encoded []byte,
	purpose PlatformKeyPurpose,
	now time.Time,
	clockSkew time.Duration,
) (*VerifiedPlatformCertificate, error) {
	verified, err := self.verifyCertificateSignature(encoded, purpose)
	if err != nil {
		return nil, err
	}
	if err := verified.CheckTime(now, clockSkew); err != nil {
		return nil, err
	}
	return verified, nil
}

// VerifyCertificate without the dates, which a cached certificate checks on
// each use (CheckTime).
func (self *PlatformRoots) VerifyCertificateSignature(encoded []byte, purpose PlatformKeyPurpose) (*VerifiedPlatformCertificate, error) {
	return self.verifyCertificateSignature(encoded, purpose)
}

func (self *PlatformRoots) verifyCertificateSignature(encoded []byte, purpose PlatformKeyPurpose) (*VerifiedPlatformCertificate, error) {
	certificate, signed, signature, err := ParsePlatformCertificate(encoded)
	if err != nil {
		return nil, err
	}
	var root *platformRoot
	if self != nil {
		root = self.keyIdKeys[certificate.IssuerKeyId]
	}
	if root == nil {
		return nil, newPlatformAuthError(PlatformAuthReasonUnpinnedRoot, "issuer %x", certificate.IssuerKeyId[:8])
	}
	rootParameters, _ := platformKeyParameters(root.kind)
	if len(signature) != rootParameters.SignatureSize() {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "signature width %d", len(signature))
	}
	if err := mldsa.Verify(root.publicKey, signed, signature, &mldsa.Options{Context: PlatformCertificateSchema}); err != nil {
		return nil, newPlatformAuthError(PlatformAuthReasonCertificateSignature, "issuer %x", certificate.IssuerKeyId[:8])
	}
	if certificate.Purpose != purpose {
		return nil, newPlatformAuthError(PlatformAuthReasonPurpose, "purpose %s, not %s", PlatformKeyPurposeName(certificate.Purpose), PlatformKeyPurposeName(purpose))
	}
	if PlatformCertificateMaxValidity < certificate.NotAfter.Sub(certificate.NotBefore) {
		return nil, newPlatformAuthError(PlatformAuthReasonPurpose, "%s certificate lives %s", PlatformKeyPurposeName(purpose), certificate.NotAfter.Sub(certificate.NotBefore))
	}
	parameters, _ := platformKeyParameters(certificate.KeyKind)
	publicKey, err := mldsa.NewPublicKey(parameters, certificate.PublicKey)
	if err != nil {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "key encoding")
	}
	return &VerifiedPlatformCertificate{
		certificate: certificate,
		hash:        PlatformCertificateHash(encoded),
		encoded:     bytes.Clone(encoded),
		publicKey:   publicKey,
	}, nil
}

// Checks that now is in the certificate's dates, allowing clockSkew either
// way.
func (self *VerifiedPlatformCertificate) CheckTime(now time.Time, clockSkew time.Duration) error {
	if now.Before(self.certificate.NotBefore.Add(-clockSkew)) {
		return newPlatformAuthError(PlatformAuthReasonNotYetValid, "valid from %s", self.certificate.NotBefore.Format(time.RFC3339))
	}
	if self.certificate.NotAfter.Add(clockSkew).Before(now) {
		return newPlatformAuthError(PlatformAuthReasonExpired, "expired %s", self.certificate.NotAfter.Format(time.RFC3339))
	}
	return nil
}

// Whether the certificate names the service.
func (self *VerifiedPlatformCertificate) Names(service string) bool {
	return slices.Contains(self.certificate.Names, service)
}

// The statement a server key signs: tag, zero byte, certificate hash, the
// service with its length, and the exporter.
func platformAuthProofStatement(certificateHash [PlatformCertificateHashSize]byte, service string, exporter []byte) ([]byte, error) {
	if !validPlatformCertificateName(service) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "service %q", service)
	}
	if len(exporter) != PlatformAuthExporterSize {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "exporter width %d", len(exporter))
	}
	data := make([]byte, 0, len(PlatformAuthProofSchema)+1+PlatformCertificateHashSize+1+len(service)+len(exporter))
	data = append(data, PlatformAuthProofSchema...)
	data = append(data, 0)
	data = append(data, certificateHash[:]...)
	data = append(data, byte(len(service)))
	data = append(data, service...)
	data = append(data, exporter...)
	return data, nil
}

// Signs a connection's exporter for a service with a server key whose
// certificate has certificateHash. The signature is hedged (FIPS 204).
func SignPlatformAuthProof(serverKey *mldsa.PrivateKey, certificateHash [PlatformCertificateHashSize]byte, service string, exporter []byte) ([]byte, error) {
	if serverKey == nil {
		return nil, errors.New("no server key")
	}
	statement, err := platformAuthProofStatement(certificateHash, service, exporter)
	if err != nil {
		return nil, err
	}
	return serverKey.Sign(nil, statement, &mldsa.Options{Context: PlatformAuthProofSchema})
}

// Checks a proof's signature over the exporter of the client's own connection
// for the service it dialed. The certificate must name the service.
func (self *VerifiedPlatformCertificate) VerifyProof(service string, exporter []byte, signature []byte) error {
	if !self.Names(service) {
		return newPlatformAuthError(PlatformAuthReasonPurpose, "certificate does not name %q", service)
	}
	parameters, _ := platformKeyParameters(self.certificate.KeyKind)
	if len(signature) != parameters.SignatureSize() {
		return newPlatformAuthError(PlatformAuthReasonMalformed, "signature width %d", len(signature))
	}
	statement, err := platformAuthProofStatement(self.hash, service, exporter)
	if err != nil {
		return err
	}
	if err := mldsa.Verify(self.publicKey, statement, signature, &mldsa.Options{Context: PlatformAuthProofSchema}); err != nil {
		return newPlatformAuthError(PlatformAuthReasonProofSignature, "certificate %x", self.hash[:8])
	}
	return nil
}

// A proof on the wire: the certificate's hash, the certificate unless the
// client said it holds it, and the signature over the exporter.
type PlatformAuthProof struct {
	CertificateHash [PlatformCertificateHashSize]byte
	// nil when left out
	Certificate []byte
	Signature   []byte
}

// version, flags, certificate hash, then the certificate (2-byte length and
// bytes) when the flag says so, then the signature (2-byte length and bytes).
func (self *PlatformAuthProof) Encode() ([]byte, error) {
	if PlatformCertificateMaxSize < len(self.Certificate) || len(self.Signature) == 0 || 0xffff < len(self.Signature) {
		return nil, errors.New("proof part out of range")
	}
	flags := byte(0)
	if self.Certificate != nil {
		flags |= platformAuthProofFlagCertificate
	}
	data := make([]byte, 0, 2+PlatformCertificateHashSize+2+len(self.Certificate)+2+len(self.Signature))
	data = append(data, PlatformAuthProofVersion, flags)
	data = append(data, self.CertificateHash[:]...)
	if self.Certificate != nil {
		data = binary.BigEndian.AppendUint16(data, uint16(len(self.Certificate)))
		data = append(data, self.Certificate...)
	}
	data = binary.BigEndian.AppendUint16(data, uint16(len(self.Signature)))
	data = append(data, self.Signature...)
	return data, nil
}

// Reads a proof. A carried certificate must have the proof's hash.
func ParsePlatformAuthProof(encoded []byte) (*PlatformAuthProof, error) {
	if PlatformAuthProofMaxSize < len(encoded) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "proof of %d bytes", len(encoded))
	}
	reader := platformAuthReader{data: encoded}
	if version := reader.readByte(); version != PlatformAuthProofVersion {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "proof version %d", version)
	}
	flags := reader.readByte()
	if flags&^platformAuthProofFlagCertificate != 0 {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "proof flags %x", flags)
	}
	proof := &PlatformAuthProof{}
	reader.readInto(proof.CertificateHash[:])
	if flags&platformAuthProofFlagCertificate != 0 {
		certificateLength := int(reader.readUint16())
		proof.Certificate = bytes.Clone(reader.read(certificateLength))
	}
	signatureLength := int(reader.readUint16())
	proof.Signature = bytes.Clone(reader.read(signatureLength))
	if reader.failed || reader.offset != len(encoded) || len(proof.Signature) == 0 {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "proof truncated or overlong")
	}
	if proof.Certificate != nil && PlatformCertificateHash(proof.Certificate) != proof.CertificateHash {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "certificate does not have the proof's hash")
	}
	return proof, nil
}

// A proof request a client sends on its own QUIC stream: the certificates it
// holds, by hash prefix, its outcome counts since its last report, and its
// client info (the json of the X-UR-ClientInfo header), which labels the
// report.
type PlatformAuthRequest struct {
	HeldCertificateHashPrefixes [][PlatformCertificateHashPrefixSize]byte
	// outcome name -> count
	Report     map[string]uint32
	ClientInfo []byte
}

// The most client info a request carries.
const PlatformAuthRequestMaxClientInfoSize = 512

// tag, zero byte, held count, each prefix, report count, then each outcome
// as a 1-byte length, its name and a 4-byte count, in name order, then the
// client info with a 2-byte length.
func (self *PlatformAuthRequest) Encode() ([]byte, error) {
	if PlatformAuthMaxHeldCertificateCount < len(self.HeldCertificateHashPrefixes) || platformAuthReportMaxNameCount < len(self.Report) || PlatformAuthRequestMaxClientInfoSize < len(self.ClientInfo) {
		return nil, errors.New("request part out of range")
	}
	names := []string{}
	for name := range self.Report {
		if !validPlatformCertificateName(platformAuthReportNameForm(name)) {
			return nil, fmt.Errorf("report name %q", name)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	data := []byte{}
	data = append(data, PlatformAuthRequestSchema...)
	data = append(data, 0)
	data = append(data, byte(len(self.HeldCertificateHashPrefixes)))
	for _, prefix := range self.HeldCertificateHashPrefixes {
		data = append(data, prefix[:]...)
	}
	data = append(data, byte(len(names)))
	for _, name := range names {
		data = append(data, byte(len(name)))
		data = append(data, name...)
		data = binary.BigEndian.AppendUint32(data, self.Report[name])
	}
	data = binary.BigEndian.AppendUint16(data, uint16(len(self.ClientInfo)))
	data = append(data, self.ClientInfo...)
	return data, nil
}

// Reads a proof request.
func ParsePlatformAuthRequest(encoded []byte) (*PlatformAuthRequest, error) {
	if PlatformAuthRequestMaxSize < len(encoded) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "request of %d bytes", len(encoded))
	}
	reader := platformAuthReader{data: encoded}
	if !reader.readTag(PlatformAuthRequestSchema) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "request tag")
	}
	request := &PlatformAuthRequest{
		Report: map[string]uint32{},
	}
	heldCount := int(reader.readByte())
	if PlatformAuthMaxHeldCertificateCount < heldCount {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "%d held certificates", heldCount)
	}
	for range heldCount {
		var prefix [PlatformCertificateHashPrefixSize]byte
		reader.readInto(prefix[:])
		request.HeldCertificateHashPrefixes = append(request.HeldCertificateHashPrefixes, prefix)
	}
	reportCount := int(reader.readByte())
	if platformAuthReportMaxNameCount < reportCount {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "%d report names", reportCount)
	}
	for range reportCount {
		nameLength := int(reader.readByte())
		name := string(reader.read(nameLength))
		count := reader.readUint32()
		if reader.failed || !validPlatformCertificateName(platformAuthReportNameForm(name)) {
			return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "report name")
		}
		request.Report[name] = count
	}
	clientInfoLength := int(reader.readUint16())
	if PlatformAuthRequestMaxClientInfoSize < clientInfoLength {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "client info of %d bytes", clientInfoLength)
	}
	request.ClientInfo = bytes.Clone(reader.read(clientInfoLength))
	if reader.failed || reader.offset != len(encoded) {
		return nil, newPlatformAuthError(PlatformAuthReasonMalformed, "request truncated or overlong")
	}
	return request, nil
}

// An outcome name in the shape of a certificate name: outcomes use '_' where
// names use '-'.
func platformAuthReportNameForm(name string) string {
	form := []byte(name)
	for i, c := range form {
		if c == '_' {
			form[i] = '-'
		}
	}
	return string(form)
}

// A server's answer on its QUIC stream: tag, zero byte, status, then the
// encoded proof when the status is PlatformAuthResponseStatusProof.
func EncodePlatformAuthResponse(status uint8, encodedProof []byte) []byte {
	data := make([]byte, 0, len(PlatformAuthResponseSchema)+1+1+len(encodedProof))
	data = append(data, PlatformAuthResponseSchema...)
	data = append(data, 0)
	data = append(data, status)
	if status == PlatformAuthResponseStatusProof {
		data = append(data, encodedProof...)
	}
	return data
}

// Reads a server's answer: its status, and its proof when it has one.
func ParsePlatformAuthResponse(encoded []byte) (uint8, *PlatformAuthProof, error) {
	reader := platformAuthReader{data: encoded}
	if !reader.readTag(PlatformAuthResponseSchema) {
		return 0, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "response tag")
	}
	status := reader.readByte()
	if reader.failed {
		return 0, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "response truncated")
	}
	switch status {
	case PlatformAuthResponseStatusProof:
		proof, err := ParsePlatformAuthProof(encoded[reader.offset:])
		if err != nil {
			return 0, nil, err
		}
		return status, proof, nil
	case PlatformAuthResponseStatusNoKey, PlatformAuthResponseStatusBusy:
		if reader.offset != len(encoded) {
			return 0, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "response overlong")
		}
		return status, nil, nil
	default:
		return 0, nil, newPlatformAuthError(PlatformAuthReasonMalformed, "response status %d", status)
	}
}

// Reads fixed-width parts; any read past the end marks it failed and reads
// zeros, so a parser checks once at the end.
type platformAuthReader struct {
	data   []byte
	offset int
	failed bool
}

func (self *platformAuthReader) read(n int) []byte {
	if self.failed || n < 0 || len(self.data)-self.offset < n {
		self.failed = true
		return make([]byte, max(n, 0))
	}
	part := self.data[self.offset : self.offset+n]
	self.offset += n
	return part
}

func (self *platformAuthReader) readInto(b []byte) {
	copy(b, self.read(len(b)))
}

func (self *platformAuthReader) readByte() byte {
	return self.read(1)[0]
}

func (self *platformAuthReader) readUint16() uint16 {
	return binary.BigEndian.Uint16(self.read(2))
}

func (self *platformAuthReader) readUint32() uint32 {
	return binary.BigEndian.Uint32(self.read(4))
}

func (self *platformAuthReader) readUint64() uint64 {
	return binary.BigEndian.Uint64(self.read(8))
}

// Reads a tag and its zero byte; false when they are not there.
func (self *platformAuthReader) readTag(tag string) bool {
	part := self.read(len(tag) + 1)
	return !self.failed && string(part[:len(tag)]) == tag && part[len(tag)] == 0
}

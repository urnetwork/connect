package connect

// Client-key registration history: the verifier for operator-signed,
// hash-chained identity-key records.
//
// DESIGNNOTES3. Both defences of the sealed session verify against
// `peerClientPublicKey`, and the shipping client takes that value from the
// platform-authored contract (`SendSequence.setContract` ->
// `SetPeerClientPublicKey`). A platform that substitutes the certificate, the
// certificate signature and `destination_client_public_key` in lockstep
// defeats both. Comparing the contract value against the platform's own
// unsigned `/key/<clientId>` endpoint only catches a platform that is
// inconsistent between two of its own channels.
//
// A registration history is a stronger comparison target because the operator
// SIGNED it. Each record names the deployment domain it belongs to, carries a
// monotonic generation, and links to its predecessor by that predecessor's
// content hash. An operator that substitutes a key must therefore sign a
// record saying so, inside a chain it cannot fork without producing two signed
// and permanently attributable histories for the same client id.
//
// What this does NOT do, and no document describing it may imply otherwise: it
// does not stop an operator that is malicious from a client's first contact
// and internally consistent about it. Such an operator signs one coherent
// chain naming its own key. Detecting that needs an independent view of which
// signer is authoritative -- the plurality read across operators, which is
// deferred (DESIGNNOTES3 §10). "Signed" is not "unforgeable by the signer".
//
// The wire format is reproduced here from its canonical definition rather than
// imported, so that the mobile builds do not take a dependency on a chain
// client. `TestClientKeyRegistrationGoldenVector` pins the reproduction
// against bytes produced by the canonical implementation; if that test fails,
// this file is wrong and not the other way round.
//
// Registration v2 (sn protocol.ClientKeyRegistrationV2, owner decision 52):
// the same record without network_id, since the history route is public and
// a network id names the device's account. A history moves to v2 once, by a
// v2 generation that re-states the v1 head; after that an operator serves the
// v2 generations only, so a served history may start at that step instead of
// generation one. `TestClientKeyRegistrationV2GoldenVectors` pins the v2
// bytes. DESIGNNOTES3 §11 records what the ratchet keeps across the step.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/sha3"
)

const (
	clientKeyRegistrationSchema = "urnetwork-operator-client-key-registration-v1"
	// a v2 record has no network_id: zero in the struct, absent from its bytes
	clientKeyRegistrationV2Schema = "urnetwork-client-key-registration-v2"
	clientKeyDomainTag            = "urnetwork-operator-client-key-domain-v1"

	// clientKeyAddressSize is the operator signer address width (the trailing
	// 20 bytes of the Keccak-256 of the uncompressed public key).
	clientKeyAddressSize = 20
	// clientKeySignatureSize is the recoverable signature width: R || S || V.
	clientKeySignatureSize = 65
	// clientKeyRecoveryMagic is the offset the compact-signature recovery code
	// is carried at by the recovery routine used below. The wire format keeps
	// the recovery code last and unbiased, so the two are converted at the
	// boundary.
	clientKeyRecoveryMagic = 27

	// MaxClientKeyRegistrationBytes bounds one encoded registration. The
	// canonical definition bounds a statement at 8 KiB; a registration is
	// smaller, and the bound exists to stop unbounded decode work on a
	// hostile response rather than to be tight.
	MaxClientKeyRegistrationBytes = 8 * 1024
)

// The secp256k1 generator, and the group order as a field element, for
// recovery without the base point table. Immutable after init.
var (
	clientKeyCurveGenerator = func() secp256k1.JacobianPoint {
		var x, y [32]byte
		secp256k1.Params().Gx.FillBytes(x[:])
		secp256k1.Params().Gy.FillBytes(y[:])
		var generator secp256k1.JacobianPoint
		generator.X.SetBytes(&x)
		generator.Y.SetBytes(&y)
		generator.Z.SetInt(1)
		return generator
	}()
	clientKeyCurveOrderField = func() secp256k1.FieldVal {
		var n [32]byte
		secp256k1.Params().N.FillBytes(n[:])
		var order secp256k1.FieldVal
		order.SetBytes(&n)
		return order
	}()
	// n - 2, big-endian: the exponent of the scalar inverse
	// (invertClientKeyScalar)
	clientKeyCurveOrderMinusTwo = func() [32]byte {
		var exponent [32]byte
		new(big.Int).Sub(secp256k1.Params().N, big.NewInt(2)).FillBytes(exponent[:])
		return exponent
	}()
)

// Sets result to the inverse of value mod the group order n, for a nonzero
// value: value^(n-2) (Fermat, n prime), by square and multiply over the bits
// of n-2 with the library's scalar arithmetic. The value InverseValNonConst
// computes, without its math/big round trip (568 B a call); about 256
// squarings and 190 multiplications, all on the stack. The exponent and the
// values recovery inverts are public, so its variable time exposes nothing.
func invertClientKeyScalar(result *secp256k1.ModNScalar, value *secp256k1.ModNScalar) {
	var inverse secp256k1.ModNScalar
	inverse.SetInt(1)
	for _, exponentByte := range clientKeyCurveOrderMinusTwo {
		for bit := 7; 0 <= bit; bit -= 1 {
			inverse.Square()
			if exponentByte>>bit&1 == 1 {
				inverse.Mul(value)
			}
		}
	}
	result.Set(&inverse)
}

var (
	// ErrClientKeyRegistrationInvalid is returned for any registration or
	// chain that fails verification. It is deliberately one error: a caller
	// must not branch on WHY a chain failed, only on whether it did. The
	// distinction that callers do need -- a verified disagreement versus a
	// failure to obtain evidence at all -- lives at the transport boundary,
	// not here. See DESIGNNOTES3 §5.3.
	ErrClientKeyRegistrationInvalid = errors.New("client key registration is invalid")
)

// ClientKeyAddress is an operator root-signer address.
type ClientKeyAddress [clientKeyAddressSize]byte

// MarshalJSON renders the address as lowercase 0x-prefixed hex, which is the
// canonical encoding the content hash is taken over.
func (self ClientKeyAddress) MarshalJSON() ([]byte, error) {
	return json.Marshal("0x" + hex.EncodeToString(self[:]))
}

func (self *ClientKeyAddress) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if len(s) != 2+2*clientKeyAddressSize || s[0] != '0' || s[1] != 'x' {
		return fmt.Errorf("%w: signer address width", ErrClientKeyRegistrationInvalid)
	}
	raw, err := hex.DecodeString(s[2:])
	if err != nil {
		return fmt.Errorf("%w: signer address encoding", ErrClientKeyRegistrationInvalid)
	}
	copy(self[:], raw)
	return nil
}

func (self ClientKeyAddress) String() string {
	return "0x" + hex.EncodeToString(self[:])
}

func (self ClientKeyAddress) isZero() bool {
	return self == ClientKeyAddress{}
}

// ClientKeyHistoryDomain names one immutable deployment/history namespace. A
// registration cannot migrate across domains, so pinning the domain pins which
// deployment's history a chain belongs to.
type ClientKeyHistoryDomain struct {
	ChainID          uint64           `json:"chain_id"`
	GenesisHash      [32]byte         `json:"genesis_hash"`
	Netuid           uint16           `json:"netuid"`
	Coordinator      ClientKeyAddress `json:"coordinator"`
	SettlementVault  ClientKeyAddress `json:"settlement_vault"`
	DeploymentIDHash [32]byte         `json:"deployment_id_hash"`
	PolicyHash       [32]byte         `json:"policy_hash"`
	NoID             uint64           `json:"no_id"`
}

func (self ClientKeyHistoryDomain) validate() error {
	if self.ChainID == 0 ||
		self.GenesisHash == ([32]byte{}) ||
		self.Netuid == 0 ||
		self.Coordinator.isZero() ||
		self.SettlementVault.isZero() ||
		self.DeploymentIDHash == ([32]byte{}) ||
		self.PolicyHash == ([32]byte{}) ||
		self.NoID == 0 {
		return fmt.Errorf("%w: domain is incomplete", ErrClientKeyRegistrationInvalid)
	}
	return nil
}

// The width of the domain's signing encoding (appendPayload).
const clientKeyHistoryDomainPayloadSize = 8 + 32 + 2 + clientKeyAddressSize + clientKeyAddressSize + 32 + 32 + 8

// Appends the fixed-width tagged signing encoding. The JSON spellings above
// are the storage encoding and are deliberately not the signing authority.
func (self ClientKeyHistoryDomain) appendPayload(data []byte) []byte {
	data = binary.BigEndian.AppendUint64(data, self.ChainID)
	data = append(data, self.GenesisHash[:]...)
	data = binary.BigEndian.AppendUint16(data, self.Netuid)
	data = append(data, self.Coordinator[:]...)
	data = append(data, self.SettlementVault[:]...)
	data = append(data, self.DeploymentIDHash[:]...)
	data = append(data, self.PolicyHash[:]...)
	return binary.BigEndian.AppendUint64(data, self.NoID)
}

// Digest names this domain. Pinning a domain digest is how a client refuses a
// chain signed for some other deployment.
func (self ClientKeyHistoryDomain) Digest() ([32]byte, error) {
	if err := self.validate(); err != nil {
		return [32]byte{}, err
	}
	// built on the stack: the tag and the payload have fixed widths
	var buffer [len(clientKeyDomainTag) + 1 + clientKeyHistoryDomainPayloadSize]byte
	data := append(buffer[:0], clientKeyDomainTag...)
	data = append(data, 0)
	return sha256.Sum256(self.appendPayload(data)), nil
}

// ClientKeyEffectiveBoundary is the finalized chain identity the operator
// observed while handling the registration. The client does not resolve it
// against any chain; it is used only for monotonicity, so that a history
// cannot be rewound.
type ClientKeyEffectiveBoundary struct {
	Epoch uint64   `json:"epoch"`
	Block uint64   `json:"block"`
	Hash  [32]byte `json:"hash"`
}

func (self ClientKeyEffectiveBoundary) validate() error {
	if self.Block == 0 || self.Hash == ([32]byte{}) {
		return fmt.Errorf("%w: effective boundary is incomplete", ErrClientKeyRegistrationInvalid)
	}
	return nil
}

// The width of the boundary's signing encoding (appendPayload).
const clientKeyEffectiveBoundaryPayloadSize = 8 + 8 + 32

func (self ClientKeyEffectiveBoundary) appendPayload(data []byte) []byte {
	data = binary.BigEndian.AppendUint64(data, self.Epoch)
	data = binary.BigEndian.AppendUint64(data, self.Block)
	return append(data, self.Hash[:]...)
}

// ClientKeyRegistration is one signed generation of a client's identity key.
// `Present` false is a signed tombstone: the client's key was withdrawn, and
// the record proving it is as durable as any other generation. `Schema` names
// v1 or v2; a v2 record names no network, so its `NetworkID` is zero and its
// encoding has no network_id (MarshalJSON).
type ClientKeyRegistration struct {
	Schema            string                       `json:"schema"`
	Domain            ClientKeyHistoryDomain       `json:"domain"`
	ClientID          [16]byte                     `json:"client_id"`
	NetworkID         [16]byte                     `json:"network_id"`
	Generation        uint64                       `json:"generation"`
	Present           bool                         `json:"present"`
	PublicKey         [32]byte                     `json:"public_key"`
	PreviousHash      [32]byte                     `json:"previous_hash"`
	EffectiveBoundary ClientKeyEffectiveBoundary   `json:"effective_boundary"`
	Signer            ClientKeyAddress             `json:"signer"`
	Signature         [clientKeySignatureSize]byte `json:"signature"`
}

// isV2 reports whether the record is a registration v2 record.
func (self ClientKeyRegistration) isV2() bool {
	return self.Schema == clientKeyRegistrationV2Schema
}

// Digest is what the operator signs. A v2 digest is the v1 layout without the
// network id, under the v2 schema tag.
func (self ClientKeyRegistration) Digest() ([32]byte, error) {
	if err := errors.Join(self.Domain.validate(), self.EffectiveBoundary.validate()); err != nil {
		return [32]byte{}, err
	}
	// `Present` and a non-zero key are the same fact stated twice, so they must
	// agree; a zero key can never mean a usable Ed25519 identity. Generation 1
	// is the only generation permitted to have no predecessor. A v1 record
	// names a network and a v2 record names none.
	if self.Schema != clientKeyRegistrationSchema && !self.isV2() ||
		self.ClientID == ([16]byte{}) ||
		(self.NetworkID == ([16]byte{})) != self.isV2() ||
		self.Generation == 0 ||
		self.Signer.isZero() ||
		self.Present == (self.PublicKey == ([32]byte{})) ||
		(self.Generation == 1) != (self.PreviousHash == ([32]byte{})) {
		return [32]byte{}, fmt.Errorf("%w: identity, generation or key", ErrClientKeyRegistrationInvalid)
	}
	// built on the stack: the schema is one of the two, and every other field
	// has a fixed width
	var buffer [clientKeyRegistrationDigestMaxBytes]byte
	data := append(buffer[:0], self.Schema...)
	data = append(data, 0)
	data = self.Domain.appendPayload(data)
	data = append(data, self.ClientID[:]...)
	if !self.isV2() {
		data = append(data, self.NetworkID[:]...)
	}
	data = binary.BigEndian.AppendUint64(data, self.Generation)
	if self.Present {
		data = append(data, 1)
	} else {
		data = append(data, 0)
	}
	data = append(data, self.PublicKey[:]...)
	data = append(data, self.PreviousHash[:]...)
	data = self.EffectiveBoundary.appendPayload(data)
	data = append(data, self.Signer[:]...)
	return sha256.Sum256(data), nil
}

// The widest signing encoding of a registration (Digest): the v1 schema, the
// longer of the two, with its network id.
const clientKeyRegistrationDigestMaxBytes = len(clientKeyRegistrationSchema) + 1 +
	clientKeyHistoryDomainPayloadSize + 16 + 16 + 8 + 1 + 32 + 32 +
	clientKeyEffectiveBoundaryPayloadSize + clientKeyAddressSize

// VerifySignature checks that the signature is canonical and recovers to the
// stated signer.
//
// It does NOT establish that the signer is an authorized operator. That is a
// separate question the caller must answer against pinned state, and the whole
// value of the mechanism depends on the caller actually doing it. See
// `ClientKeyHistoryPolicy`.
func (self ClientKeyRegistration) VerifySignature() error {
	digest, err := self.Digest()
	if err != nil {
		return err
	}
	signer, err := recoverClientKeySigner(digest, self.Signature)
	if err != nil {
		return err
	}
	if signer != self.Signer {
		return fmt.Errorf("%w: signature recovers to a different signer", ErrClientKeyRegistrationInvalid)
	}
	return nil
}

// recoverClientKeySigner recovers the signer address from a canonical
// recoverable signature over digest.
//
// Everything it builds is on the stack: the scalars, the compact signature,
// the recovered point, its coordinates and the Keccak state, which stays
// there because NewLegacyKeccak256 inlines and the hash's calls devirtualize.
func recoverClientKeySigner(digest [32]byte, signature [clientKeySignatureSize]byte) (ClientKeyAddress, error) {
	// Non-malleable form only: r and s in [1, n-1], s in the lower half, and a
	// recovery code of 0 or 1. A high-s twin of a valid signature verifies
	// just as well, so accepting one would let a signed record be restated
	// with different bytes -- and the content hash is what the chain links on.
	// An overflow is a value at or past the group order n, and s past n/2 is
	// over the half order.
	var r, s secp256k1.ModNScalar
	rOverflow := r.SetByteSlice(signature[:32])
	sOverflow := s.SetByteSlice(signature[32:64])
	v := signature[64]
	if 1 < v ||
		rOverflow || r.IsZero() ||
		sOverflow || s.IsZero() || s.IsOverHalfOrder() {
		return ClientKeyAddress{}, fmt.Errorf("%w: signature is not canonical", ErrClientKeyRegistrationInvalid)
	}
	var compact [clientKeySignatureSize]byte
	compact[0] = clientKeyRecoveryMagic + v
	copy(compact[1:], signature[:64])
	publicKey, err := recoverClientKeyCompactPublicKey(compact[:], digest[:])
	if err != nil {
		return ClientKeyAddress{}, fmt.Errorf("%w: signature does not recover", ErrClientKeyRegistrationInvalid)
	}
	// the address is over the coordinate bytes only, without the 0x04
	// uncompressed-point tag
	var point secp256k1.JacobianPoint
	publicKey.AsJacobian(&point)
	var coordinates [64]byte
	point.X.PutBytesUnchecked(coordinates[:32])
	point.Y.PutBytesUnchecked(coordinates[32:])
	keccak := sha3.NewLegacyKeccak256()
	keccak.Write(coordinates[:])
	var sum [32]byte
	keccak.Sum(sum[:0])
	var address ClientKeyAddress
	copy(address[:], sum[len(sum)-clientKeyAddressSize:])
	return address, nil
}

// Recovers the public key of a compact recoverable signature over hash: a
// recovery byte of 27 to 34, then R and S. It accepts, rejects and recovers
// exactly as ecdsa.RecoverCompact does (SEC1 4.1.6, Q = u1·G + u2·R), which
// `TestClientKeyCompactRecoveryMatchesDecred` pins, except that u1·G uses the
// generic multiplier and 1/r is taken by invertClientKeyScalar. RecoverCompact's base point multiply builds decred's
// precomputed table on first use, 983,040 bytes kept for the life of the
// process plus about 1.3 MB transient, and every post-quantum window client
// checks a key history this way. A memory-limited extension cannot carry
// that for a few recoveries; the generic multiply costs one more variable
// point multiplication per recovery instead. The signature, digest and key
// are public, so variable-time arithmetic exposes nothing secret. The key is
// returned by value, so a caller that keeps no pointer to it keeps it on its
// stack.
func recoverClientKeyCompactPublicKey(compact []byte, hash []byte) (secp256k1.PublicKey, error) {
	if len(compact) != clientKeySignatureSize {
		return secp256k1.PublicKey{}, fmt.Errorf("%w: compact signature width", ErrClientKeyRegistrationInvalid)
	}
	// The recovery byte also carries a compressed-key flag (4), which does
	// not change the key. Bit 0 is the y parity of R, and bit 1 marks an x
	// coordinate of R at or past the group order.
	if compact[0] < clientKeyRecoveryMagic || clientKeyRecoveryMagic+4+3 < compact[0] {
		return secp256k1.PublicKey{}, fmt.Errorf("%w: recovery code", ErrClientKeyRegistrationInvalid)
	}
	code := (compact[0] - clientKeyRecoveryMagic) & 3
	var r, s secp256k1.ModNScalar
	if overflow := r.SetByteSlice(compact[1:33]); overflow || r.IsZero() {
		return secp256k1.PublicKey{}, fmt.Errorf("%w: r out of range", ErrClientKeyRegistrationInvalid)
	}
	if overflow := s.SetByteSlice(compact[33:]); overflow || s.IsZero() {
		return secp256k1.PublicKey{}, fmt.Errorf("%w: s out of range", ErrClientKeyRegistrationInvalid)
	}
	var rBytes [32]byte
	r.PutBytes(&rBytes)
	var x secp256k1.FieldVal
	x.SetBytes(&rBytes)
	if code&2 != 0 {
		// x = r + n must still be below the field prime.
		if x.IsGtOrEqPrimeMinusOrder() {
			return secp256k1.PublicKey{}, fmt.Errorf("%w: r + n is not a field element", ErrClientKeyRegistrationInvalid)
		}
		x.Add(&clientKeyCurveOrderField)
	}
	x.Normalize()
	var signingPoint secp256k1.JacobianPoint
	if !secp256k1.DecompressY(&x, code&1 != 0, &signingPoint.Y) {
		return secp256k1.PublicKey{}, fmt.Errorf("%w: r is not on the curve", ErrClientKeyRegistrationInvalid)
	}
	signingPoint.X.Set(&x)
	signingPoint.Z.SetInt(1)
	// e = hash mod n, w = 1/r, u1 = -e·w, u2 = s·w
	var e, w, u1, u2 secp256k1.ModNScalar
	e.SetByteSlice(hash)
	invertClientKeyScalar(&w, &r)
	u1.Mul2(&e, &w).Negate()
	u2.Mul2(&s, &w)
	var u1G, u2R, q secp256k1.JacobianPoint
	secp256k1.ScalarMultNonConst(&u1, &clientKeyCurveGenerator, &u1G)
	secp256k1.ScalarMultNonConst(&u2, &signingPoint, &u2R)
	secp256k1.AddNonConst(&u1G, &u2R, &q)
	if q.X.IsZero() && q.Y.IsZero() || q.Z.IsZero() {
		return secp256k1.PublicKey{}, fmt.Errorf("%w: recovers the point at infinity", ErrClientKeyRegistrationInvalid)
	}
	q.ToAffine()
	return *secp256k1.NewPublicKey(&q.X, &q.Y), nil
}

// ContentHash is the immutable byte identity a successor links to. It is taken
// over the canonical stored encoding, NOT over the signing digest; the two are
// different values and interchanging them would break the chain link in a way
// that still type-checks.
func (self ClientKeyRegistration) ContentHash() ([32]byte, error) {
	if err := self.VerifySignature(); err != nil {
		return [32]byte{}, err
	}
	encoded, err := json.Marshal(self)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

// follows reports whether self is a valid successor of prior.
func (self ClientKeyRegistration) follows(prior *ClientKeyRegistration) error {
	return self.followsWithHash(prior, nil)
}

// follows, given prior's content hash when the caller has it. A caller that
// verified prior and holds its canonical bytes has it as their hash, with no
// second recovery of prior's signer and no encoding.
func (self ClientKeyRegistration) followsWithHash(prior *ClientKeyRegistration, priorHash *[32]byte) error {
	if err := self.VerifySignature(); err != nil {
		return err
	}
	if prior == nil {
		if self.Generation != 1 || self.PreviousHash != ([32]byte{}) {
			return fmt.Errorf("%w: chain does not start at generation 1", ErrClientKeyRegistrationInvalid)
		}
		return nil
	}
	if prior.isV2() && !self.isV2() {
		return fmt.Errorf("%w: a history returns from v2 to v1", ErrClientKeyRegistrationInvalid)
	}
	if priorHash == nil {
		contentHash, err := prior.ContentHash()
		if err != nil {
			return err
		}
		priorHash = &contentHash
	}
	// A successor may not skip a generation, relink, move deployment or
	// network, restate the same value as new work, or rewind the boundary.
	// The one v1 -> v2 step is the exception: it re-states the v1 head's
	// value exactly, and only changes the schema.
	if self.Generation != prior.Generation+1 ||
		self.PreviousHash != *priorHash ||
		self.Domain != prior.Domain ||
		self.ClientID != prior.ClientID {
		return fmt.Errorf("%w: does not extend its predecessor", ErrClientKeyRegistrationInvalid)
	}
	switch {
	case self.isV2() && !prior.isV2():
		if self.Present != prior.Present || self.PublicKey != prior.PublicKey {
			return fmt.Errorf("%w: the v2 step does not re-state its v1 head", ErrClientKeyRegistrationInvalid)
		}
	case self.NetworkID != prior.NetworkID || self.Present == prior.Present && self.PublicKey == prior.PublicKey:
		return fmt.Errorf("%w: does not extend its predecessor", ErrClientKeyRegistrationInvalid)
	}
	if self.EffectiveBoundary.Epoch < prior.EffectiveBoundary.Epoch ||
		self.EffectiveBoundary.Block < prior.EffectiveBoundary.Block ||
		self.EffectiveBoundary.Block == prior.EffectiveBoundary.Block &&
			self.EffectiveBoundary != prior.EffectiveBoundary {
		return fmt.Errorf("%w: rolls back its effective boundary", ErrClientKeyRegistrationInvalid)
	}
	return nil
}

// startsServedHistory checks the first record an operator serves: generation
// 1, or, once it serves registration v2 only, the v2 step whose v1 head it no
// longer serves. A v1 history is never served without generation 1.
func (self ClientKeyRegistration) startsServedHistory() error {
	if self.Generation == 1 {
		return self.follows(nil)
	}
	if !self.isV2() {
		return fmt.Errorf("%w: chain does not start at generation 1", ErrClientKeyRegistrationInvalid)
	}
	return self.VerifySignature()
}

// The two wire shapes. A v1 record encodes every field in the canonical
// order; a v2 record omits network_id. The v1 shape is the struct itself,
// converted so its encoding does not recurse into MarshalJSON.
type clientKeyRegistrationV1Wire ClientKeyRegistration

type clientKeyRegistrationV2Wire struct {
	Schema            string                       `json:"schema"`
	Domain            ClientKeyHistoryDomain       `json:"domain"`
	ClientID          [16]byte                     `json:"client_id"`
	Generation        uint64                       `json:"generation"`
	Present           bool                         `json:"present"`
	PublicKey         [32]byte                     `json:"public_key"`
	PreviousHash      [32]byte                     `json:"previous_hash"`
	EffectiveBoundary ClientKeyEffectiveBoundary   `json:"effective_boundary"`
	Signer            ClientKeyAddress             `json:"signer"`
	Signature         [clientKeySignatureSize]byte `json:"signature"`
}

// MarshalJSON writes the canonical bytes of the record's schema. A v2 record
// that names a network has no encoding.
func (self ClientKeyRegistration) MarshalJSON() ([]byte, error) {
	if !self.isV2() {
		return json.Marshal(clientKeyRegistrationV1Wire(self))
	}
	if self.NetworkID != ([16]byte{}) {
		return nil, fmt.Errorf("%w: a v2 registration names no network", ErrClientKeyRegistrationInvalid)
	}
	return json.Marshal(clientKeyRegistrationV2Wire{
		Schema:            self.Schema,
		Domain:            self.Domain,
		ClientID:          self.ClientID,
		Generation:        self.Generation,
		Present:           self.Present,
		PublicKey:         self.PublicKey,
		PreviousHash:      self.PreviousHash,
		EffectiveBoundary: self.EffectiveBoundary,
		Signer:            self.Signer,
		Signature:         self.Signature,
	})
}

// UnmarshalJSON reads the shape its schema field names, refusing any field
// that shape does not have: a v2 record carrying a network_id does not decode.
func (self *ClientKeyRegistration) UnmarshalJSON(data []byte) error {
	var named struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(data, &named); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if named.Schema != clientKeyRegistrationV2Schema {
		var wire clientKeyRegistrationV1Wire
		if err := decoder.Decode(&wire); err != nil {
			return err
		}
		*self = ClientKeyRegistration(wire)
		return nil
	}
	var wire clientKeyRegistrationV2Wire
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	*self = ClientKeyRegistration{
		Schema:            wire.Schema,
		Domain:            wire.Domain,
		ClientID:          wire.ClientID,
		Generation:        wire.Generation,
		Present:           wire.Present,
		PublicKey:         wire.PublicKey,
		PreviousHash:      wire.PreviousHash,
		EffectiveBoundary: wire.EffectiveBoundary,
		Signer:            wire.Signer,
		Signature:         wire.Signature,
	}
	return nil
}

// decodeClientKeyRegistration decodes one canonical registration. Unknown
// fields, trailing JSON and any non-canonical re-encoding are refused: the
// content hash is taken over these exact bytes, so a decoder that accepted
// variant spellings would admit two distinct byte strings for one record.
//
// The canonical bytes of the two schemas are read in place
// (readCanonicalClientKeyRegistration); anything else takes encoding/json
// (decodeClientKeyRegistrationJson) for its answer and its error.
func decodeClientKeyRegistration(encoded []byte) (ClientKeyRegistration, error) {
	var registration ClientKeyRegistration
	if len(encoded) == 0 || MaxClientKeyRegistrationBytes < len(encoded) {
		return registration, fmt.Errorf("%w: encoded width", ErrClientKeyRegistrationInvalid)
	}
	if readCanonicalClientKeyRegistration(encoded, &registration) {
		return registration, nil
	}
	return decodeClientKeyRegistrationJson(encoded)
}

// decodeClientKeyRegistration through encoding/json, for bytes of any width
// within the bound. Its record and decoder are on the heap, so it is a
// function of its own: a canonical record never pays for them.
func decodeClientKeyRegistrationJson(encoded []byte) (ClientKeyRegistration, error) {
	var registration ClientKeyRegistration
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&registration); err != nil {
		return ClientKeyRegistration{}, fmt.Errorf("%w: %s", ErrClientKeyRegistrationInvalid, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return ClientKeyRegistration{}, fmt.Errorf("%w: trailing JSON", ErrClientKeyRegistrationInvalid)
	}
	canonical, err := json.Marshal(registration)
	if err != nil || !bytes.Equal(canonical, encoded) {
		return ClientKeyRegistration{}, fmt.Errorf("%w: bytes are not canonical", ErrClientKeyRegistrationInvalid)
	}
	return registration, nil
}

// ClientKeyTrustedSigner pins one authorized (domain, signer) pair.
type ClientKeyTrustedSigner struct {
	DomainDigest [32]byte
	Signer       ClientKeyAddress
}

// ClientKeyPin is the per-peer ratchet state. Once a peer has been seen with a
// verified signed history, it is never again accepted without one: otherwise an
// operator could drop a client to the unsigned path by simply withholding the
// history, which is cheaper and quieter than forging it.
type ClientKeyPin struct {
	// DomainDigest and Signer are the domain and signer the peer was first
	// verified under.
	DomainDigest [32]byte
	Signer       ClientKeyAddress
	// Generation is the highest generation verified for this peer. A later
	// chain must reach at least this far.
	Generation uint64
	// PublicKey is the identity key at that generation.
	PublicKey [32]byte
}

// ClientKeyHistoryPolicy is the verification policy for one resolution.
type ClientKeyHistoryPolicy struct {
	// TrustedSigners pins which (domain, signer) pairs may sign. When empty,
	// build-pinning is disabled and only Pin (trust on first use) constrains
	// the signer -- which means first contact with an unknown peer establishes
	// rather than checks. That is a real weakening and is only appropriate
	// where the pin store is durable.
	TrustedSigners []ClientKeyTrustedSigner
	// Pin, when non-nil, is the peer's existing ratchet state.
	Pin *ClientKeyPin
	// MaxGenerations bounds an accepted chain.
	MaxGenerations int
}

// VerifyClientKeyHistory verifies a complete registration chain for clientId
// and returns the head record and the pin state a caller should persist.
//
// The chain must start at generation 1 and be contiguous to the head: a
// caller cannot be handed a suffix, because a suffix would let an operator
// hide the generation in which it substituted a key. The one exception is the
// registration v2 step: an operator that serves v2 generations only starts
// the chain at the v2 record that re-states the withheld v1 head (§11).
func VerifyClientKeyHistory(
	clientId Id,
	encodedHistory [][]byte,
	policy ClientKeyHistoryPolicy,
) (head ClientKeyRegistration, pin ClientKeyPin, returnErr error) {
	if len(encodedHistory) == 0 {
		return head, pin, fmt.Errorf("%w: empty history", ErrClientKeyRegistrationInvalid)
	}
	maxGenerations := policy.MaxGenerations
	if maxGenerations <= 0 || maxGenerations < len(encodedHistory) {
		return head, pin, fmt.Errorf("%w: history exceeds its generation bound", ErrClientKeyRegistrationInvalid)
	}

	// Nothing here outlives an iteration but the prior record and its content
	// hash, and the chain's facts the pin check reads (extendedBy), so a
	// history of any length verifies on the stack. The prior's content hash is
	// the hash of its bytes: they are canonical (decodeClientKeyRegistration),
	// and its signature verified in its own iteration.
	var prior ClientKeyRegistration
	var priorHash [32]byte
	var first ClientKeyRegistration
	var pinned ClientKeyRegistration
	var domainDigest [32]byte
	for index, encoded := range encodedHistory {
		registration, err := decodeClientKeyRegistration(encoded)
		if err != nil {
			return ClientKeyRegistration{}, ClientKeyPin{}, err
		}
		if index == 0 {
			err = registration.startsServedHistory()
		} else {
			err = registration.followsWithHash(&prior, &priorHash)
		}
		if err != nil {
			return ClientKeyRegistration{}, ClientKeyPin{}, err
		}
		if registration.ClientID != [16]byte(clientId) {
			return ClientKeyRegistration{}, ClientKeyPin{}, fmt.Errorf(
				"%w: history names another client", ErrClientKeyRegistrationInvalid)
		}
		if index == 0 {
			domainDigest, err = registration.Domain.Digest()
			if err != nil {
				return ClientKeyRegistration{}, ClientKeyPin{}, err
			}
		}
		// `follows` already pins Domain equality against the predecessor, so
		// checking the head's signer authority covers the chain -- except for
		// the signer itself, which may legitimately differ across generations
		// only if every generation is independently authorized.
		if err := policy.authorizeSigner(domainDigest, registration.Signer); err != nil {
			return ClientKeyRegistration{}, ClientKeyPin{}, err
		}
		if index == 0 {
			first = registration
		}
		if policy.Pin != nil && registration.Generation == policy.Pin.Generation {
			pinned = registration
		}
		prior = registration
		priorHash = sha256.Sum256(encoded)
	}

	head = prior
	if !head.Present {
		// A tombstoned client has no usable identity key. This is a verified
		// answer, not missing evidence: the peer cannot complete a handshake.
		return ClientKeyRegistration{}, ClientKeyPin{}, fmt.Errorf(
			"%w: head generation withdraws the key", ErrClientKeyRegistrationInvalid)
	}

	if policy.Pin != nil {
		if err := policy.Pin.extendedBy(domainDigest, &first, &head, &pinned); err != nil {
			return ClientKeyRegistration{}, ClientKeyPin{}, err
		}
	}

	pin = ClientKeyPin{
		DomainDigest: domainDigest,
		Signer:       head.Signer,
		Generation:   head.Generation,
		PublicKey:    head.PublicKey,
	}
	return head, pin, nil
}

// authorizeSigner answers the question the signature check cannot: is this
// signer allowed to speak for this domain?
func (self ClientKeyHistoryPolicy) authorizeSigner(domainDigest [32]byte, signer ClientKeyAddress) error {
	if self.Pin != nil && self.Pin.DomainDigest == domainDigest && self.Pin.Signer == signer {
		return nil
	}
	for _, trusted := range self.TrustedSigners {
		if trusted.DomainDigest == domainDigest && trusted.Signer == signer {
			return nil
		}
	}
	if len(self.TrustedSigners) == 0 && self.Pin == nil {
		// trust on first use: nothing to check against yet
		return nil
	}
	return fmt.Errorf("%w: signer %s is not authorized for this domain",
		ErrClientKeyRegistrationInvalid, signer)
}

// Checks that a freshly verified chain is a forward extension of the pinned
// state rather than a fork or a rewind: the same domain, a head at or past
// the pinned generation, and the pinned generation still naming the pinned
// key. Generations run contiguously from the chain's first (see follows), so
// a chain holds the pinned one unless it starts past it. A chain that rewrites
// the pinned generation is a fork even when it also adds generations past it:
// that is two signed histories for one generation, not a rotation. A rotation
// keeps the pinned generation and appends.
//
// A chain served from the registration v2 step does not hold the v1
// generations before it. When the pin is the v1 head, the step re-states it,
// so the step must name the pinned key. A pin older than that names a
// generation the operator no longer serves, and the ratchet re-anchors at the
// verified head (§11).
//
// The chain is given by its first record, its head, and its record at the
// pinned generation (zero when it holds none): of a verified chain, that is
// all the check reads.
func (self *ClientKeyPin) extendedBy(domainDigest [32]byte, first *ClientKeyRegistration, head *ClientKeyRegistration, pinned *ClientKeyRegistration) error {
	if self.DomainDigest != domainDigest {
		return fmt.Errorf("%w: history changed deployment domain", ErrClientKeyRegistrationInvalid)
	}
	if self.Generation == 0 {
		return fmt.Errorf("%w: pin names no generation", ErrClientKeyRegistrationInvalid)
	}
	if head.Generation < self.Generation {
		return fmt.Errorf("%w: history rewound below the pinned generation", ErrClientKeyRegistrationInvalid)
	}
	switch {
	case first.Generation <= self.Generation:
		// the chain runs from first to head, so it holds the pinned generation
		if pinned.Generation != self.Generation || !pinned.Present || pinned.PublicKey != self.PublicKey {
			return fmt.Errorf("%w: pinned generation now names a different key", ErrClientKeyRegistrationInvalid)
		}
	case first.Generation == self.Generation+1:
		if !first.Present || first.PublicKey != self.PublicKey {
			return fmt.Errorf("%w: the v2 step re-states another key than the pinned v1 head", ErrClientKeyRegistrationInvalid)
		}
	}
	return nil
}

// ClientKeyRegistrationPublicKey returns the head's identity key as an
// ed25519.PublicKey for comparison against a contract-supplied value.
func (self ClientKeyRegistration) ClientKeyRegistrationPublicKey() ed25519.PublicKey {
	if !self.Present {
		return nil
	}
	key := make(ed25519.PublicKey, ed25519.PublicKeySize)
	copy(key, self.PublicKey[:])
	return key
}

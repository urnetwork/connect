package connect

// The client key history code against a reference built only from vetted
// implementations: encoding/json for the record's bytes, crypto/sha256 and
// encoding/binary for its digests, math/big and decred's secp256k1/ecdsa for
// its scalars and signatures, and x/crypto's Keccak for the signer's address.
// The reference shares no function with the code under test and takes nothing
// from it but its type names: its records are its own structs, and it states
// the rules of a history from the format's definition (the comments of
// transfer_key_history.go), not from the code. What is compared, accepted and
// refused inputs alike:
//   - the scalar inverse (invertClientKeyScalar) with math/big and decred;
//   - the signer recovery (recoverClientKeySigner) with decred's
//     RecoverCompact, and with published vectors;
//   - the canonical reader with encoding/json;
//   - VerifyClientKeyHistory with the reference verifier: the same answer,
//     head and pin.
//
// Every edge value is checked on every run. The random inputs are new on
// every run, and their seed is logged (newParityGenerator).

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"math/rand/v2"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

// Replays a parity test's random inputs: the seed it logged.
const paritySeedEnv = "CONNECT_PARITY_SEED"

// The generator of a parity test's random inputs. Its seed is new on every
// run, so repeated runs cover new inputs, and is logged, so a failure names
// its inputs and CONNECT_PARITY_SEED replays them.
func newParityGenerator(t *testing.T) *rand.Rand {
	t.Helper()
	seed := rand.Uint64()
	if value := os.Getenv(paritySeedEnv); value != "" {
		replayed, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			t.Fatalf("%s=%q: %v", paritySeedEnv, value, err)
		}
		seed = replayed
	}
	t.Logf("random inputs from %s=%d", paritySeedEnv, seed)
	return rand.New(rand.NewPCG(seed, 0))
}

// ---------------------------------------------------------------------------
// the reference
// ---------------------------------------------------------------------------

type referenceClientKeyDomain struct {
	ChainId          uint64   `json:"chain_id"`
	GenesisHash      [32]byte `json:"genesis_hash"`
	Netuid           uint16   `json:"netuid"`
	Coordinator      string   `json:"coordinator"`
	SettlementVault  string   `json:"settlement_vault"`
	DeploymentIdHash [32]byte `json:"deployment_id_hash"`
	PolicyHash       [32]byte `json:"policy_hash"`
	NoId             uint64   `json:"no_id"`
}

type referenceClientKeyBoundary struct {
	Epoch uint64   `json:"epoch"`
	Block uint64   `json:"block"`
	Hash  [32]byte `json:"hash"`
}

// The record's fields before and after its network id, which only a v1 record
// encodes. encoding/json writes embedded structs' fields in place, in order.
type referenceClientKeyRecordStart struct {
	Schema   string                   `json:"schema"`
	Domain   referenceClientKeyDomain `json:"domain"`
	ClientId [16]byte                 `json:"client_id"`
}

type referenceClientKeyRecordNetwork struct {
	NetworkId [16]byte `json:"network_id"`
}

type referenceClientKeyRecordEnd struct {
	Generation        uint64                     `json:"generation"`
	Present           bool                       `json:"present"`
	PublicKey         [32]byte                   `json:"public_key"`
	PreviousHash      [32]byte                   `json:"previous_hash"`
	EffectiveBoundary referenceClientKeyBoundary `json:"effective_boundary"`
	Signer            string                     `json:"signer"`
	Signature         [65]byte                   `json:"signature"`
}

// A record of either schema, in the v1 shape: a v2 record's network is zero.
type referenceClientKeyRecord struct {
	referenceClientKeyRecordStart
	referenceClientKeyRecordNetwork
	referenceClientKeyRecordEnd
}

type referenceClientKeyRecordV2 struct {
	referenceClientKeyRecordStart
	referenceClientKeyRecordEnd
}

const (
	referenceClientKeySchemaV1 = "urnetwork-operator-client-key-registration-v1"
	referenceClientKeySchemaV2 = "urnetwork-client-key-registration-v2"
	referenceClientKeyDomainV1 = "urnetwork-operator-client-key-domain-v1"
)

var referenceClientKeyAddress = regexp.MustCompile(`^0x[0-9a-f]{40}$`)

// The canonical bytes of a record: json.Marshal of its schema's shape. A v2
// record that names a network has none; its v1 shape stands in, which a
// reader must refuse.
func (self referenceClientKeyRecord) encode(t testing.TB) []byte {
	t.Helper()
	var encoded []byte
	var err error
	if self.Schema == referenceClientKeySchemaV2 && self.NetworkId == ([16]byte{}) {
		encoded, err = json.Marshal(referenceClientKeyRecordV2{
			referenceClientKeyRecordStart: self.referenceClientKeyRecordStart,
			referenceClientKeyRecordEnd:   self.referenceClientKeyRecordEnd,
		})
	} else {
		encoded, err = json.Marshal(self)
	}
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// The record whose canonical encoding encoded is, and whether it is one: what
// encoding/json decodes with no unknown field and encodes back to the same
// bytes, its addresses lowercase hex.
func decodeReferenceClientKeyRecord(encoded []byte) (referenceClientKeyRecord, bool) {
	none := referenceClientKeyRecord{}
	if 8*1024 < len(encoded) {
		return none, false
	}
	var named struct {
		Schema string `json:"schema"`
	}
	// refuses trailing bytes, which a decoder leaves unread
	if err := json.Unmarshal(encoded, &named); err != nil {
		return none, false
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var record referenceClientKeyRecord
	var canonical []byte
	var err error
	switch named.Schema {
	case referenceClientKeySchemaV1:
		if err = decoder.Decode(&record); err == nil {
			canonical, err = json.Marshal(record)
		}
	case referenceClientKeySchemaV2:
		var recordV2 referenceClientKeyRecordV2
		if err = decoder.Decode(&recordV2); err == nil {
			canonical, err = json.Marshal(recordV2)
		}
		record.referenceClientKeyRecordStart = recordV2.referenceClientKeyRecordStart
		record.referenceClientKeyRecordEnd = recordV2.referenceClientKeyRecordEnd
	default:
		return none, false
	}
	if err != nil || !bytes.Equal(canonical, encoded) {
		return none, false
	}
	for _, address := range []string{record.Domain.Coordinator, record.Domain.SettlementVault, record.Signer} {
		if !referenceClientKeyAddress.MatchString(address) {
			return none, false
		}
	}
	return record, true
}

// The bytes of an address the reference decoded.
func referenceClientKeyAddressBytes(address string) []byte {
	raw, err := hex.DecodeString(strings.TrimPrefix(address, "0x"))
	if err != nil {
		panic(err)
	}
	return raw
}

// Whether every byte is zero.
func referenceZero(value []byte) bool {
	return bytes.Count(value, []byte{0}) == len(value)
}

func (self referenceClientKeyDomain) payload() []byte {
	payload := binary.BigEndian.AppendUint64(nil, self.ChainId)
	payload = append(payload, self.GenesisHash[:]...)
	payload = binary.BigEndian.AppendUint16(payload, self.Netuid)
	payload = append(payload, referenceClientKeyAddressBytes(self.Coordinator)...)
	payload = append(payload, referenceClientKeyAddressBytes(self.SettlementVault)...)
	payload = append(payload, self.DeploymentIdHash[:]...)
	payload = append(payload, self.PolicyHash[:]...)
	return binary.BigEndian.AppendUint64(payload, self.NoId)
}

func (self referenceClientKeyDomain) digest() [32]byte {
	return sha256.Sum256(append([]byte(referenceClientKeyDomainV1+"\x00"), self.payload()...))
}

// What the operator signs: the schema, a zero byte, and each field at its
// fixed width, the network in a v1 record only.
func (self referenceClientKeyRecord) digest() [32]byte {
	payload := append([]byte(self.Schema+"\x00"), self.Domain.payload()...)
	payload = append(payload, self.ClientId[:]...)
	if self.Schema == referenceClientKeySchemaV1 {
		payload = append(payload, self.NetworkId[:]...)
	}
	payload = binary.BigEndian.AppendUint64(payload, self.Generation)
	present := byte(0)
	if self.Present {
		present = 1
	}
	payload = append(payload, present)
	payload = append(payload, self.PublicKey[:]...)
	payload = append(payload, self.PreviousHash[:]...)
	payload = binary.BigEndian.AppendUint64(payload, self.EffectiveBoundary.Epoch)
	payload = binary.BigEndian.AppendUint64(payload, self.EffectiveBoundary.Block)
	payload = append(payload, self.EffectiveBoundary.Hash[:]...)
	return sha256.Sum256(append(payload, referenceClientKeyAddressBytes(self.Signer)...))
}

// Whether the record says what a record of its schema must: a complete domain
// and boundary, a client, a network only in a v1 record, a key exactly when it
// is present, and a predecessor exactly when it is not the first generation.
func (self referenceClientKeyRecord) complete() bool {
	domain := self.Domain
	return (self.Schema == referenceClientKeySchemaV1 || self.Schema == referenceClientKeySchemaV2) &&
		domain.ChainId != 0 && !referenceZero(domain.GenesisHash[:]) && domain.Netuid != 0 &&
		!referenceZero(referenceClientKeyAddressBytes(domain.Coordinator)) &&
		!referenceZero(referenceClientKeyAddressBytes(domain.SettlementVault)) &&
		!referenceZero(domain.DeploymentIdHash[:]) && !referenceZero(domain.PolicyHash[:]) && domain.NoId != 0 &&
		self.EffectiveBoundary.Block != 0 && !referenceZero(self.EffectiveBoundary.Hash[:]) &&
		!referenceZero(self.ClientId[:]) &&
		referenceZero(self.NetworkId[:]) == (self.Schema == referenceClientKeySchemaV2) &&
		self.Generation != 0 &&
		self.Present == !referenceZero(self.PublicKey[:]) &&
		(self.Generation == 1) == referenceZero(self.PreviousHash[:]) &&
		!referenceZero(referenceClientKeyAddressBytes(self.Signer))
}

// The address a wire signature (R || S || V) over digest recovers to, through
// math/big and decred's RecoverCompact, and whether the signature is in its
// one accepted form: r in [1, n-1], s in [1, n/2], V 0 or 1.
func referenceClientKeySigner(digest []byte, signature [65]byte) (string, bool) {
	n := secp256k1.Params().N
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:64])
	if 1 < signature[64] || r.Sign() == 0 || 0 <= r.Cmp(n) || s.Sign() == 0 ||
		0 < new(big.Int).Lsh(s, 1).Cmp(n) {
		return "", false
	}
	publicKey, _, err := ecdsa.RecoverCompact(append([]byte{27 + signature[64]}, signature[:64]...), digest)
	if err != nil {
		return "", false
	}
	return "0x" + hex.EncodeToString(keccak256(publicKey.SerializeUncompressed()[1:])[12:]), true
}

// VerifyClientKeyHistory's answer by the format's rules, each read over the
// whole history.
func verifyReferenceClientKeyHistory(clientId Id, encodedHistory [][]byte, policy ClientKeyHistoryPolicy) (referenceClientKeyRecord, ClientKeyPin, bool) {
	refused := func() (referenceClientKeyRecord, ClientKeyPin, bool) {
		return referenceClientKeyRecord{}, ClientKeyPin{}, false
	}
	if len(encodedHistory) == 0 || policy.MaxGenerations < len(encodedHistory) {
		return refused()
	}
	records := []referenceClientKeyRecord{}
	for _, encoded := range encodedHistory {
		record, ok := decodeReferenceClientKeyRecord(encoded)
		if !ok || !record.complete() {
			return refused()
		}
		digest := record.digest()
		if signer, ok := referenceClientKeySigner(digest[:], record.Signature); !ok || signer != record.Signer {
			return refused()
		}
		records = append(records, record)
	}
	first, head := records[0], records[len(records)-1]
	domainDigest := first.Domain.digest()
	authorized := func(signer string) bool {
		if policy.Pin == nil && len(policy.TrustedSigners) == 0 {
			// trust on first use
			return true
		}
		if policy.Pin != nil && policy.Pin.DomainDigest == domainDigest && policy.Pin.Signer.String() == signer {
			return true
		}
		for _, trusted := range policy.TrustedSigners {
			if trusted.DomainDigest == domainDigest && trusted.Signer.String() == signer {
				return true
			}
		}
		return false
	}
	for _, record := range records {
		if record.ClientId != [16]byte(clientId) || record.Domain != first.Domain || !authorized(record.Signer) {
			return refused()
		}
	}
	if first.Generation != 1 && first.Schema != referenceClientKeySchemaV2 {
		return refused()
	}
	for index, record := range records[1:] {
		prior := records[index]
		boundary, priorBoundary := record.EffectiveBoundary, prior.EffectiveBoundary
		if prior.Generation == math.MaxUint64 || record.Generation != prior.Generation+1 ||
			record.PreviousHash != sha256.Sum256(encodedHistory[index]) ||
			boundary.Epoch < priorBoundary.Epoch || boundary.Block < priorBoundary.Block ||
			boundary.Block == priorBoundary.Block && boundary != priorBoundary {
			return refused()
		}
		sameKey := record.Present == prior.Present && record.PublicKey == prior.PublicKey
		switch {
		case prior.Schema == record.Schema:
			if sameKey || record.NetworkId != prior.NetworkId {
				return refused()
			}
		case record.Schema == referenceClientKeySchemaV2:
			// the one step to v2 re-states the v1 head
			if !sameKey {
				return refused()
			}
		default:
			return refused()
		}
	}
	if !head.Present {
		return refused()
	}
	if pin := policy.Pin; pin != nil {
		if pin.DomainDigest != domainDigest || pin.Generation == 0 || head.Generation < pin.Generation {
			return refused()
		}
		if pin.Generation == first.Generation-1 {
			// the v2 step re-states the pinned head it does not serve
			if !first.Present || first.PublicKey != pin.PublicKey {
				return refused()
			}
		}
		for _, record := range records {
			if record.Generation == pin.Generation && (!record.Present || record.PublicKey != pin.PublicKey) {
				return refused()
			}
		}
	}
	return head, ClientKeyPin{
		DomainDigest: domainDigest,
		Signer:       ClientKeyAddress(referenceClientKeyAddressBytes(head.Signer)),
		Generation:   head.Generation,
		PublicKey:    head.PublicKey,
	}, true
}

// The reference's view of a record the code under test decoded.
func referenceOfClientKeyRegistration(registration ClientKeyRegistration) referenceClientKeyRecord {
	address := func(value ClientKeyAddress) string {
		return "0x" + hex.EncodeToString(value[:])
	}
	return referenceClientKeyRecord{
		referenceClientKeyRecordStart: referenceClientKeyRecordStart{
			Schema: registration.Schema,
			Domain: referenceClientKeyDomain{
				ChainId:          registration.Domain.ChainID,
				GenesisHash:      registration.Domain.GenesisHash,
				Netuid:           registration.Domain.Netuid,
				Coordinator:      address(registration.Domain.Coordinator),
				SettlementVault:  address(registration.Domain.SettlementVault),
				DeploymentIdHash: registration.Domain.DeploymentIDHash,
				PolicyHash:       registration.Domain.PolicyHash,
				NoId:             registration.Domain.NoID,
			},
			ClientId: registration.ClientID,
		},
		referenceClientKeyRecordNetwork: referenceClientKeyRecordNetwork{
			NetworkId: registration.NetworkID,
		},
		referenceClientKeyRecordEnd: referenceClientKeyRecordEnd{
			Generation:   registration.Generation,
			Present:      registration.Present,
			PublicKey:    registration.PublicKey,
			PreviousHash: registration.PreviousHash,
			EffectiveBoundary: referenceClientKeyBoundary{
				Epoch: registration.EffectiveBoundary.Epoch,
				Block: registration.EffectiveBoundary.Block,
				Hash:  registration.EffectiveBoundary.Hash,
			},
			Signer:    address(registration.Signer),
			Signature: registration.Signature,
		},
	}
}

// ---------------------------------------------------------------------------
// scalars and signatures
// ---------------------------------------------------------------------------

// The 32-byte values a scalar's handling could differ at: 0, 1, 2, around the
// group order n, around n/2, around the field prime p, p - n (r + n is a field
// element below it), and the widest ones.
func parityClientKeyScalars() []*big.Int {
	n, p := secp256k1.Params().N, secp256k1.Params().P
	offset := func(value *big.Int, by int64) *big.Int {
		return new(big.Int).Add(value, big.NewInt(by))
	}
	half := new(big.Int).Rsh(n, 1)
	widest := offset(new(big.Int).Lsh(big.NewInt(1), 256), -1)
	return []*big.Int{
		big.NewInt(0), big.NewInt(1), big.NewInt(2),
		offset(n, -2), offset(n, -1), n, offset(n, 1), offset(n, 2),
		offset(half, -1), half, offset(half, 1), offset(half, 2),
		offset(p, -1), p, offset(p, 1),
		offset(new(big.Int).Sub(p, n), -1), new(big.Int).Sub(p, n), offset(new(big.Int).Sub(p, n), 1),
		new(big.Int).Lsh(big.NewInt(1), 128), new(big.Int).Lsh(big.NewInt(1), 255), widest,
	}
}

// The scalar inverse is math/big's ModInverse and decred's, for every edge
// value (each also as the same scalar read from at or past n), every power of
// two and random values, and when the result is the value's own scalar. Zero
// has no inverse: it stays zero, as decred's does. The refused values of the
// wire, zero and at or past n, never reach it (recoverClientKeySigner).
func TestClientKeyScalarInverseParity(t *testing.T) {
	n := secp256k1.Params().N
	values := parityClientKeyScalars()
	for shift := range uint(256) {
		values = append(values, new(big.Int).Lsh(big.NewInt(1), shift))
	}
	generator := newParityGenerator(t)
	for range 1024 {
		values = append(values, new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 32)))
	}
	for _, value := range values {
		var scalar, inverse, decredInverse secp256k1.ModNScalar
		overflow := scalar.SetByteSlice(testClientKeyRecoveryScalarBytes(value))
		if overflow != (0 <= value.Cmp(n)) {
			t.Fatalf("%x read as a scalar with overflow %t", value, overflow)
		}
		want := new(big.Int)
		if reduced := new(big.Int).Mod(value, n); reduced.Sign() != 0 {
			want.ModInverse(reduced, n)
		}
		invertClientKeyScalar(&inverse, &scalar)
		decredInverse.InverseValNonConst(&scalar)
		inverseBytes := inverse.Bytes()
		if new(big.Int).SetBytes(inverseBytes[:]).Cmp(want) != 0 || !inverse.Equals(&decredInverse) {
			t.Fatalf("1/%x mod n: %x, math/big %x, decred %x", value, inverseBytes, want, decredInverse.Bytes())
		}
		invertClientKeyScalar(&scalar, &scalar)
		if !scalar.Equals(&inverse) {
			t.Fatalf("1/%x mod n into its own scalar: %x, want %x", value, scalar.Bytes(), inverseBytes)
		}
	}
	t.Logf("%d scalars", len(values))
}

// Published recoverable signatures: the ECRECOVER example of the Ethereum
// precompile's documentation and go-ethereum's crypto package test signature.
// The recovery gives the published signer, as decred's does.
func TestClientKeySignerRecoveryPublishedVectors(t *testing.T) {
	unhex := func(value string) []byte {
		raw, err := hex.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	goEthereumPublicKey := unhex("04e32df42865e97135acfb65f3bae71bdc86f4d49150ad6a440b6f15878109880a0a2b2667f7e725ceea70c673093bf67663e0312623c8e091b13cf2c0f11ef652")
	for _, vector := range []struct {
		name      string
		digest    string
		signature string
		signer    string
	}{
		{
			name:   "the precompile's example",
			digest: "456e9aea5e197a1f1af7a3e85a3212fa4049a3ba34c2289b4c860fc0b0c64ef3",
			signature: "9242685bf161793cc25603c231bc2f568eb630ea16aa137d2664ac8038825608" +
				"4f8ae3bd7535248d0bd448298cc2e2071e56992d0774dc340c368ae950852ada" + "01",
			signer: "0x7156526fbd7a3c72969b54f64e42c10fbb768c8a",
		},
		{
			name:   "go-ethereum's test signature",
			digest: "ce0677bb30baa8cf067c88db9811f4333d131bf8bcf12fe7065d211dce971008",
			signature: "90f27b8b488db00b00606796d2987f6a5f59ae62ea05effe84fef5b8b0e54998" +
				"4a691139ad57a3f0b906637673aa2f63d1f55cb1a69199d4009eea23ceaddc93" + "01",
			signer: "0x" + hex.EncodeToString(keccak256(goEthereumPublicKey[1:])[12:]),
		},
	} {
		digest := [32]byte(unhex(vector.digest))
		signature := [65]byte(unhex(vector.signature))
		if reference, ok := referenceClientKeySigner(digest[:], signature); !ok || reference != vector.signer {
			t.Fatalf("%s: decred recovers %s (%t), published %s", vector.name, reference, ok, vector.signer)
		}
		if signer, err := recoverClientKeySigner(digest, signature); err != nil || signer.String() != vector.signer {
			t.Errorf("%s: recovered %s (%v), published %s", vector.name, signer, err, vector.signer)
		}
	}
}

// The signer recovery accepts, refuses and recovers as math/big's bounds and
// decred's RecoverCompact do: for every pair of edge values as r and s with
// both recovery codes, every value of the recovery byte, real signatures with
// their high-s twins and one-bit changes, random scalars, and digests of zero
// and at or past n. A signature it accepts verifies under the recovered key by
// decred's ecdsa.Verify.
func TestClientKeySignerRecoveryParity(t *testing.T) {
	n := secp256k1.Params().N
	generator := newParityGenerator(t)
	accepted, refused := 0, 0
	check := func(digest [32]byte, signature [65]byte) bool {
		t.Helper()
		reference, ok := referenceClientKeySigner(digest[:], signature)
		signer, err := recoverClientKeySigner(digest, signature)
		if ok != (err == nil) || ok && signer.String() != reference || !ok && signer != (ClientKeyAddress{}) {
			t.Fatalf("digest %x signature %x: recovered %s (%v), the reference %s (%t)", digest, signature, signer, err, reference, ok)
		}
		if err != nil {
			if !errors.Is(err, ErrClientKeyRegistrationInvalid) {
				t.Fatalf("digest %x signature %x: refused with %v", digest, signature, err)
			}
			refused += 1
			return false
		}
		accepted += 1
		return true
	}
	signatureOf := func(r *big.Int, s *big.Int, v byte) [65]byte {
		var signature [65]byte
		r.FillBytes(signature[:32])
		s.FillBytes(signature[32:64])
		signature[64] = v
		return signature
	}
	digest := [32]byte(testClientKeyRecoveryBytes(generator, 32))
	edges := []*big.Int{}
	for _, value := range parityClientKeyScalars() {
		if value.BitLen() <= 256 {
			edges = append(edges, value)
		}
	}
	for _, r := range edges {
		for _, s := range edges {
			for v := range byte(4) {
				check(digest, signatureOf(r, s, v))
			}
		}
	}
	// codes 2 and 3 name a point whose x is r + n, a field element only for
	// an r below p - n: both refused, though decred recovers a key from them
	smallCount := 0
	for range 64 {
		r := new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 16))
		s := new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 31))
		for v := byte(2); v < 4; v += 1 {
			signature := signatureOf(r, s, v)
			if _, _, err := ecdsa.RecoverCompact(append([]byte{27 + v}, signature[:64]...), digest[:]); err == nil {
				smallCount += 1
			}
			if check(digest, signature) {
				t.Fatalf("signature %x was accepted with code %d", signature, v)
			}
		}
	}
	if smallCount == 0 {
		t.Fatal("decred recovered no key from a code of 2 or 3: they were refused for another reason")
	}

	digests := [][32]byte{{}, [32]byte(testClientKeyRecoveryScalarBytes(n)), [32]byte(bytes.Repeat([]byte{0xff}, 32))}
	for range 128 {
		digests = append(digests, [32]byte(testClientKeyRecoveryBytes(generator, 32)))
	}
	for index, digest := range digests {
		privateKey := testClientKeyRecoveryPrivateKey(generator)
		compact := ecdsa.SignCompact(privateKey, digest[:], false)
		r, s := new(big.Int).SetBytes(compact[1:33]), new(big.Int).SetBytes(compact[33:])
		signature := signatureOf(r, s, compact[0]-27)
		if !check(digest, signature) {
			t.Fatalf("decred's signature %x over %x was refused", signature, digest)
		}
		signer, _ := recoverClientKeySigner(digest, signature)
		if want := keccak256(privateKey.PubKey().SerializeUncompressed()[1:])[12:]; !bytes.Equal(signer[:], want) {
			t.Fatalf("signature %x over %x: signer %s, want %x", signature, digest, signer, want)
		}
		var rScalar, sScalar secp256k1.ModNScalar
		rScalar.SetByteSlice(signature[:32])
		sScalar.SetByteSlice(signature[32:64])
		if !ecdsa.NewSignature(&rScalar, &sScalar).Verify(digest[:], privateKey.PubKey()) {
			t.Fatalf("decred does not verify its signature %x over %x", signature, digest)
		}
		// the high-s twin recovers the same key, and is refused
		if check(digest, signatureOf(r, new(big.Int).Sub(n, s), signature[64]^1)) {
			t.Fatalf("the high-s twin of %x was accepted", signature)
		}
		if index < 2 {
			for v := range 256 {
				check(digest, signatureOf(r, s, byte(v)))
			}
		}
		for range 4 {
			changed := signature
			changed[generator.IntN(len(changed))] ^= byte(1 << generator.IntN(8))
			check(digest, changed)
		}
		check(digest, signatureOf(
			new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 32)),
			new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 32)),
			byte(generator.IntN(2)),
		))
	}
	t.Logf("%d signatures accepted, %d refused", accepted, refused)
}

// ---------------------------------------------------------------------------
// the canonical reader
// ---------------------------------------------------------------------------

// The reader and the whole decode (decodeClientKeyRegistration) against the
// reference's encoding/json for encoded: each accepts it exactly when the
// reference does, and to the same values. Reports whether they did.
func checkClientKeyRegistrationParity(t *testing.T, encoded []byte) bool {
	t.Helper()
	reference, ok := decodeReferenceClientKeyRecord(encoded)
	var registration ClientKeyRegistration
	if read := readCanonicalClientKeyRegistration(encoded, &registration); read != ok {
		t.Fatalf("%q: the reader's answer is %t, encoding/json's %t", encoded, read, ok)
	} else if read && referenceOfClientKeyRegistration(registration) != reference {
		t.Fatalf("%q: read to %+v, encoding/json decodes %+v", encoded, registration, reference)
	}
	decoded, err := decodeClientKeyRegistration(encoded)
	if err != nil && !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("%q: refused with %v", encoded, err)
	}
	// a record of another schema may decode: its check refuses it
	known := decoded.Schema == referenceClientKeySchemaV1 || decoded.Schema == referenceClientKeySchemaV2
	if (err == nil && known) != ok || ok && decoded != registration {
		t.Fatalf("%q: decoded to %+v (%v), encoding/json decodes %+v (%t)", encoded, decoded, err, reference, ok)
	}
	return ok
}

// The canonical reader accepts exactly the bytes json.Marshal writes for a
// record, with the same values: the golden records, records of both schemas
// with every field at and between its bounds; two of them cut, short of a
// byte, and with a byte changed and added, at every position; empty and
// oversized input; and random token changes: other spellings of a value,
// whitespace, dropped, doubled, moved and unknown fields, longer and shorter
// arrays.
func TestClientKeyRegistrationReaderParity(t *testing.T) {
	generator := newParityGenerator(t)
	encodings := [][]byte{}
	for _, golden := range testClientKeyRegistrationGoldenEncodings() {
		encodings = append(encodings, []byte(golden))
	}
	for _, registration := range testClientKeyRegistrationVariants(generator, 256) {
		reference := referenceOfClientKeyRegistration(registration)
		encoded := reference.encode(t)
		// the code's own encoding is encoding/json's of the reference's shape
		if own, err := json.Marshal(registration); err != nil || !bytes.Equal(own, encoded) {
			t.Fatalf("%+v encodes as %q (%v), the reference as %q", registration, own, err, encoded)
		}
		encodings = append(encodings, encoded)
	}
	for _, encoded := range encodings {
		if !checkClientKeyRegistrationParity(t, encoded) {
			t.Fatalf("the canonical %q was refused", encoded)
		}
	}

	if checkClientKeyRegistrationParity(t, nil) || checkClientKeyRegistrationParity(t, bytes.Repeat([]byte{' '}, MaxClientKeyRegistrationBytes+1)) {
		t.Fatal("empty or oversized bytes decoded")
	}
	changedCount, acceptedCount := 0, 0
	check := func(candidate []byte) {
		changedCount += 1
		if checkClientKeyRegistrationParity(t, candidate) {
			acceptedCount += 1
		}
	}
	characters := []byte(`0129-eaF",:[]{} `)
	for _, encoded := range [][]byte{encodings[0], []byte(goldenClientKeyV2G3)} {
		for i := range encoded {
			check(encoded[:i])
			check(append(bytes.Clone(encoded[:i]), encoded[i+1:]...))
			c := characters[generator.IntN(len(characters))]
			changed := bytes.Clone(encoded)
			changed[i] = c
			check(changed)
			check(append(append(bytes.Clone(encoded[:i]), c), encoded[i:]...))
		}
	}
	for range 8000 {
		check(changeClientKeyEncoding(generator, encodings[generator.IntN(len(encodings))]))
	}
	if acceptedCount == 0 {
		t.Fatal("no changed encoding was canonical")
	}
	t.Logf("%d canonical encodings; %d changed ones, %d of them canonical", len(encodings), changedCount, acceptedCount)
}

// As TestClientKeyRegistrationReaderParity, deeper: token changes of random
// records.
func FuzzClientKeyRegistrationReaderParity(f *testing.F) {
	f.Add(uint64(1), uint64(2))
	f.Fuzz(func(t *testing.T, seed1 uint64, seed2 uint64) {
		generator := rand.New(rand.NewPCG(seed1, seed2))
		registration := testClientKeyRegistrationVariants(generator, 1)[0]
		encoded := referenceOfClientKeyRegistration(registration).encode(t)
		checkClientKeyRegistrationParity(t, changeClientKeyEncoding(generator, encoded))
	})
}

// The tokens of a canonical encoding in order: punctuation, strings (which
// hold no escape), numbers and literals.
func clientKeyEncodingTokens(encoded []byte) []string {
	tokens := []string{}
	for i := 0; i < len(encoded); {
		end := i + 1
		switch {
		case encoded[i] == '"':
			for end < len(encoded) && encoded[end] != '"' {
				end += 1
			}
			end = min(end+1, len(encoded))
		case !strings.ContainsRune("{}[],:", rune(encoded[i])):
			for end < len(encoded) && !strings.ContainsRune("{}[],:\"", rune(encoded[end])) {
				end += 1
			}
		}
		tokens = append(tokens, string(encoded[i:end]))
		i = end
	}
	return tokens
}

// Other spellings of a number token, and numbers at and past each width.
func changeClientKeyNumber(generator *rand.Rand, number string) string {
	spellings := []string{
		"0" + number, "-" + number, "+" + number, number + ".0", number + "e0", number + "E0", " " + number, number + "\n",
		number + number, "\"" + number + "\"", "-0", "0.0", "00", "1e2", "255", "256", "65535", "65536",
		"18446744073709551615", "18446744073709551616", "99999999999999999999", strings.Repeat("9", 400),
		"0x10", "null", "true", "[]", "{}", "",
	}
	return spellings[generator.IntN(len(spellings))]
}

// Other spellings of a string token (a key, the schema or an address), and
// strings another field or schema would hold.
func changeClientKeyString(generator *rand.Rand, text string) string {
	inner := text[1 : len(text)-1]
	spellings := []string{
		strings.ToUpper(inner), strings.Replace(inner, "0x", "0X", 1), strings.Replace(inner, "0x", "", 1),
		strings.Replace(inner, "0", `\u0030`, 1), strings.Replace(inner, "x", `\u0078`, 1),
		strings.Replace(inner, "-", `\u002d`, 1), strings.Replace(inner, "e", `\u0065`, 1),
		inner + "a", inner + "\u0000", inner + "\u00e9", inner + "\xff", inner[:max(0, len(inner)-1)],
		referenceClientKeySchemaV1, referenceClientKeySchemaV2, "urnetwork-operator-client-key-registration-v3",
		strings.ToUpper(referenceClientKeySchemaV2), "Schema", "network_id", "network_ID", "signer", "signature", "extra",
		"0x" + strings.Repeat("0", 40), "0x" + strings.Repeat("g", 40), "0x" + strings.Repeat("F", 40),
		"0x" + strings.Repeat("ab", 19), "0x" + strings.Repeat("ab", 21),
	}
	if index := generator.IntN(len(spellings) + 1); index < len(spellings) {
		return "\"" + spellings[index] + "\""
	}
	return "null"
}

// encoded with one to three of its tokens changed, dropped, doubled, moved or
// added to.
func changeClientKeyEncoding(generator *rand.Rand, encoded []byte) []byte {
	tokens := clientKeyEncodingTokens(encoded)
	insert := func(at int, added ...string) {
		tokens = append(append(append([]string{}, tokens[:at]...), added...), tokens[at:]...)
	}
	pick := func(values ...string) string {
		return values[generator.IntN(len(values))]
	}
	// the key at tokens[i] and its value end before the index returned; i is
	// no key when it is 0
	pairEnd := func(i int) int {
		if tokens[i][0] != '"' || len(tokens) <= i+2 || tokens[i+1] != ":" {
			return 0
		}
		depth := 0
		for end := i + 2; end < len(tokens); end += 1 {
			switch tokens[end] {
			case "[", "{":
				depth += 1
			case "]", "}":
				depth -= 1
			}
			if depth <= 0 {
				return end + 1
			}
		}
		return 0
	}
	for range 1 + generator.IntN(3) {
		if len(tokens) == 0 {
			break
		}
		i := generator.IntN(len(tokens))
		token := tokens[i]
		switch generator.IntN(10) {
		case 0, 1, 2:
			switch {
			case token[0] == '"' && 1 < len(token):
				tokens[i] = changeClientKeyString(generator, token)
			case strings.ContainsRune("{}[],:", rune(token[0])):
				tokens[i] = pick("", "{", "}", "[", "]", ",", ":", ",,", "[]", "{}")
			default:
				tokens[i] = changeClientKeyNumber(generator, token)
			}
			if tokens[i] == "" {
				tokens = append(tokens[:i:i], tokens[i+1:]...)
			}
		case 3:
			insert(i, pick(" ", "\n", "\t", "\r", "\u00a0", "\ufeff"))
		case 4:
			tokens = append(tokens[:i:i], tokens[i+1:]...)
		case 5:
			insert(i, token)
		case 6:
			insert(len(tokens), pick(" ", "\n", "}", "{}", "\x00", "[]", "null", ",", "0"))
		case 7:
			// a field given twice, dropped, or moved before the one ahead of it
			end := pairEnd(i)
			if end == 0 {
				break
			}
			pair := append([]string{}, tokens[i:end]...)
			switch generator.IntN(3) {
			case 0:
				insert(end, append([]string{","}, pair...)...)
			case 1:
				if 0 < i && tokens[i-1] == "," {
					tokens = append(tokens[:i-1:i-1], tokens[end:]...)
				}
			case 2:
				for before := i - 2; 0 <= before; before -= 1 {
					if beforeEnd := pairEnd(before); beforeEnd == i-1 {
						tokens = append(tokens[:i-1:i-1], tokens[end:]...)
						insert(before, append(pair, ",")...)
						break
					}
				}
			}
		case 8:
			// a field the record does not have, or a v2 record must not
			switch token {
			case "{":
				insert(i+1, `"x"`, ":", "0", ",")
			case "}":
				insert(i, ",", `"network_id"`, ":", "["+strings.Repeat("1,", 15)+"1]")
			}
		case 9:
			// an array one value longer or shorter
			if token == "[" && i+2 < len(tokens) {
				if generator.IntN(2) == 0 {
					insert(i+1, "0", ",")
				} else if tokens[i+2] == "," {
					tokens = append(tokens[:i+1:i+1], tokens[i+3:]...)
				}
			}
		}
	}
	return []byte(strings.Join(tokens, ""))
}

// ---------------------------------------------------------------------------
// whole histories
// ---------------------------------------------------------------------------

// VerifyClientKeyHistory and the reference verifier give one answer for a
// history and policy: refused by both, with no head and no pin, or accepted
// by both with the same head and pin. Reports whether they accepted it.
func checkClientKeyHistoryParity(t *testing.T, clientId Id, encodedHistory [][]byte, policy ClientKeyHistoryPolicy) bool {
	t.Helper()
	referenceHead, referencePin, ok := verifyReferenceClientKeyHistory(clientId, encodedHistory, policy)
	head, pin, err := VerifyClientKeyHistory(clientId, encodedHistory, policy)
	same := ok == (err == nil) && pin == referencePin
	if ok {
		same = same && referenceOfClientKeyRegistration(head) == referenceHead
	} else {
		same = same && head == (ClientKeyRegistration{}) && errors.Is(err, ErrClientKeyRegistrationInvalid)
	}
	if !same {
		t.Fatalf("history %s\npolicy %+v pin %+v\nverified %+v %+v %v\nreference %+v %+v %t",
			bytes.Join(encodedHistory, []byte("\n")), policy, policy.Pin, head, pin, err, referenceHead, referencePin, ok)
	}
	return ok
}

// A wire signature by signer over digest, or one broken in a way the accepted
// form or the recovery is about.
func parityClientKeySignature(t *testing.T, generator *rand.Rand, signer *testClientKeySigner, digest [32]byte, broken bool) [65]byte {
	t.Helper()
	signature := signer.sign(t, digest)
	if !broken {
		return signature
	}
	n := secp256k1.Params().N
	switch generator.IntN(8) {
	case 0:
		// the high-s twin, which recovers the same key
		new(big.Int).Sub(n, new(big.Int).SetBytes(signature[32:64])).FillBytes(signature[32:64])
		signature[64] ^= 1
	case 1:
		signature[64] ^= 1
	case 2:
		signature[64] = byte(2 + generator.IntN(254))
	case 3:
		scalars := parityClientKeyScalars()
		scalars[generator.IntN(len(scalars))].FillBytes(signature[:32])
	case 4:
		scalars := parityClientKeyScalars()
		scalars[generator.IntN(len(scalars))].FillBytes(signature[32:64])
	case 5:
		signature = [65]byte{}
	default:
		signature[generator.IntN(64)] ^= byte(1 << generator.IntN(8))
	}
	return signature
}

// Where a served history starts and moves to v2.
type parityClientKeyShape struct {
	length          int
	firstGeneration uint64
	// the first v2 record, length for none
	v2From int
}

// What a record of a history could say otherwise, one at a time: each breaks a
// rule of the record or of its place after prior (itself for the first), or,
// where the rule does not hold at that place, none; an allowed one breaks none
// anywhere.
var parityClientKeyRecordDefects = []struct {
	name    string
	allowed bool
	apply   func(record *referenceClientKeyRecord, prior referenceClientKeyRecord)
}{
	{name: "withdraws the key", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Present, r.PublicKey = false, [32]byte{}
	}},
	{name: "re-states its predecessor", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Present, r.PublicKey = prior.Present, prior.PublicKey
	}},
	{name: "names another key", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.PublicKey = testClientKeyPublicKey(0xc1)
	}},
	{name: "present without a key", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.PublicKey = [32]byte{} }},
	{name: "withdrawn with a key", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Present = false }},
	{name: "generation 0", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Generation = 0 }},
	{name: "generation 1", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Generation = 1 }},
	{name: "its predecessor's generation", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Generation = prior.Generation }},
	{name: "a generation skipped", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Generation += 1 }},
	{name: "the last generation", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Generation = math.MaxUint64 }},
	{name: "no previous hash", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.PreviousHash = [32]byte{} }},
	{name: "a bit of the previous hash", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.PreviousHash[31] ^= 1 }},
	{name: "its predecessor's signing digest for the hash", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.PreviousHash = prior.digest() }},
	{name: "another chain", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Domain.ChainId += 1 }},
	{name: "another vault", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Domain.SettlementVault = "0x" + strings.Repeat("cd", 20)
	}},
	{name: "no chain", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Domain.ChainId = 0 }},
	{name: "no genesis", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Domain.GenesisHash = [32]byte{} }},
	{name: "no netuid", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Domain.Netuid = 0 }},
	{name: "no coordinator", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Domain.Coordinator = "0x" + strings.Repeat("00", 20)
	}},
	{name: "no vault", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Domain.SettlementVault = "0x" + strings.Repeat("00", 20)
	}},
	{name: "no deployment", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Domain.DeploymentIdHash = [32]byte{}
	}},
	{name: "no policy", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Domain.PolicyHash = [32]byte{} }},
	{name: "no operator", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.Domain.NoId = 0 }},
	{name: "another client", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.ClientId[15] ^= 1 }},
	{name: "no client", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.ClientId = [16]byte{} }},
	{name: "another network", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.NetworkId[0] ^= 1 }},
	{name: "no network", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.NetworkId = [16]byte{} }},
	{name: "v1", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Schema, r.NetworkId = referenceClientKeySchemaV1, testClientKeyNetworkId()
	}},
	{name: "v2", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Schema, r.NetworkId = referenceClientKeySchemaV2, [16]byte{}
	}},
	{name: "v3", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.Schema = "urnetwork-operator-client-key-registration-v3"
	}},
	{name: "an earlier epoch", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.EffectiveBoundary.Epoch -= 1 }},
	{name: "an earlier block", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.EffectiveBoundary.Block = prior.EffectiveBoundary.Block - 1
	}},
	{name: "its predecessor's boundary", allowed: true, apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.EffectiveBoundary = prior.EffectiveBoundary
	}},
	{name: "another hash for its predecessor's block", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.EffectiveBoundary.Block = prior.EffectiveBoundary.Block
		r.EffectiveBoundary.Hash[0] ^= 1
	}},
	{name: "no block", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) { r.EffectiveBoundary.Block = 0 }},
	{name: "no block hash", apply: func(r *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		r.EffectiveBoundary.Hash = [32]byte{}
	}},
}

// The history of shape that breaks no rule, but for what alter changes in each
// record before seal signs and encodes it. Each record links to the bytes of
// the one before it.
func parityClientKeyHistoryOf(
	shape parityClientKeyShape,
	alter func(index int, record *referenceClientKeyRecord, prior referenceClientKeyRecord),
	seal func(index int, record *referenceClientKeyRecord) []byte,
) ([]referenceClientKeyRecord, [][]byte) {
	base := referenceOfClientKeyRegistration(ClientKeyRegistration{
		Domain:            testClientKeyDomain(),
		ClientID:          [16]byte(testClientId()),
		NetworkID:         testClientKeyNetworkId(),
		EffectiveBoundary: testClientKeyBoundary(1000),
	})
	records := []referenceClientKeyRecord{}
	encodedHistory := [][]byte{}
	var previousHash [32]byte
	if shape.firstGeneration != 1 {
		// the v1 head the operator no longer serves
		previousHash = [32]byte{0x77}
	}
	for index := range shape.length {
		record := base
		record.Schema = referenceClientKeySchemaV1
		record.Generation = shape.firstGeneration + uint64(index)
		record.Present = true
		record.PublicKey = testClientKeyPublicKey(byte(0x10 * (index + 1)))
		record.PreviousHash = previousHash
		record.EffectiveBoundary.Block += uint64(index)
		prior := record
		if 0 < index {
			prior = records[index-1]
		}
		if shape.v2From <= index {
			record.Schema = referenceClientKeySchemaV2
			record.NetworkId = [16]byte{}
			if index == shape.v2From && 0 < index {
				// the step re-states the v1 head
				record.Present, record.PublicKey = prior.Present, prior.PublicKey
			}
		}
		alter(index, &record, prior)
		encoded := seal(index, &record)
		records = append(records, record)
		encodedHistory = append(encodedHistory, encoded)
		previousHash = sha256.Sum256(encoded)
	}
	return records, encodedHistory
}

// Signs record as signer, named in it, and returns its canonical bytes.
func sealParityClientKeyRecord(t *testing.T, signer *testClientKeySigner, record *referenceClientKeyRecord) []byte {
	t.Helper()
	record.Signer = signer.address.String()
	record.Signature = signer.sign(t, record.digest())
	return record.encode(t)
}

// A random served history of one to four records, most with no defect or a few,
// at any record: of what it says, its signature, its signer or its spelling,
// or of the records' order.
func parityClientKeyHistory(t *testing.T, generator *rand.Rand, signers []*testClientKeySigner) ([]referenceClientKeyRecord, [][]byte) {
	t.Helper()
	length := 1 + generator.IntN(4)
	shape := parityClientKeyShape{length: length, firstGeneration: 1, v2From: length}
	switch generator.IntN(4) {
	case 0:
		shape.firstGeneration = 1 + uint64(generator.IntN(4))
		shape.v2From = 0
	case 1:
		shape.v2From = generator.IntN(length + 1)
	}
	// a defect in every record would hide the checks past the first
	rarity := []int{0, 2, 2, 6}[generator.IntN(4)]
	defect := func(oneIn int) bool {
		return rarity != 0 && generator.IntN(oneIn*rarity) == 0
	}
	records, encodedHistory := parityClientKeyHistoryOf(shape, func(index int, record *referenceClientKeyRecord, prior referenceClientKeyRecord) {
		for defect(3) {
			parityClientKeyRecordDefects[generator.IntN(len(parityClientKeyRecordDefects))].apply(record, prior)
		}
	}, func(index int, record *referenceClientKeyRecord) []byte {
		signer := signers[0]
		if defect(4) {
			signer = signers[generator.IntN(len(signers))]
		}
		record.Signer = signer.address.String()
		if defect(12) {
			// signed by one, naming another
			record.Signer = signers[generator.IntN(len(signers))].address.String()
		}
		record.Signature = parityClientKeySignature(t, generator, signer, record.digest(), defect(4))
		encoded := record.encode(t)
		if defect(8) {
			encoded = changeClientKeyEncoding(generator, encoded)
		}
		return encoded
	})
	// a record served twice, dropped, or before its predecessor
	if 1 < length && defect(8) {
		index := generator.IntN(length - 1)
		switch generator.IntN(3) {
		case 0:
			encodedHistory = append(encodedHistory[:index+1:index+1], encodedHistory[index:]...)
		case 1:
			encodedHistory = append(encodedHistory[:index:index], encodedHistory[index+1:]...)
		case 2:
			encodedHistory[index], encodedHistory[index+1] = encodedHistory[index+1], encodedHistory[index]
		}
	}
	return records, encodedHistory
}

// A policy a client could hold for a history of records: build-pinned signers
// or none, and a pin of an earlier contact or none, most often one the history
// extends.
func parityClientKeyPolicy(generator *rand.Rand, signers []*testClientKeySigner, records []referenceClientKeyRecord) ClientKeyHistoryPolicy {
	domain := referenceOfClientKeyRegistration(ClientKeyRegistration{Domain: testClientKeyDomain()}).Domain
	otherDomain := domain
	otherDomain.ChainId += 1
	domainDigest := func(otherOneIn int) [32]byte {
		if generator.IntN(otherOneIn) == 0 {
			return otherDomain.digest()
		}
		return domain.digest()
	}
	policy := ClientKeyHistoryPolicy{MaxGenerations: 8}
	if generator.IntN(12) == 0 {
		policy.MaxGenerations = generator.IntN(6) - 1
	}
	for _, signer := range signers {
		if generator.IntN(3) != 0 {
			policy.TrustedSigners = append(policy.TrustedSigners, ClientKeyTrustedSigner{
				DomainDigest: domainDigest(16),
				Signer:       signer.address,
			})
		}
	}
	if generator.IntN(2) == 0 {
		policy.Pin = &ClientKeyPin{
			DomainDigest: domainDigest(12),
			Signer:       signers[generator.IntN(len(signers))].address,
			Generation:   uint64(generator.IntN(8)),
			PublicKey:    testClientKeyPublicKey(byte(0x10 * (1 + generator.IntN(5)))),
		}
		for _, record := range records {
			if (record.Generation == policy.Pin.Generation || record.Generation == policy.Pin.Generation+1) && generator.IntN(4) != 0 {
				policy.Pin.PublicKey = record.PublicKey
				break
			}
		}
	}
	return policy
}

func parityClientKeySigners(t *testing.T) []*testClientKeySigner {
	t.Helper()
	return []*testClientKeySigner{
		newTestClientKeySigner(t, goldenSignerPrivateKeyHex),
		newTestClientKeySigner(t, strings.Repeat("11", 32)),
		newTestClientKeySigner(t, strings.Repeat("22", 32)),
	}
}

// One random history and policy, checked. Reports whether it was accepted,
// and the number of records it had.
func checkRandomClientKeyHistoryParity(t *testing.T, generator *rand.Rand, signers []*testClientKeySigner) (bool, int) {
	t.Helper()
	records, encodedHistory := parityClientKeyHistory(t, generator, signers)
	policy := parityClientKeyPolicy(generator, signers, records)
	clientId := testClientId()
	if generator.IntN(30) == 0 {
		clientId[15] ^= 1
	}
	return checkClientKeyHistoryParity(t, clientId, encodedHistory, policy), len(encodedHistory)
}

// The whole verification accepts, refuses and pins as the reference verifier:
// the golden histories of both schemas (each prefix, each suffix, with and
// without their signer trusted, pinned at every generation from 0 to past the
// head to each key), no history, histories at and past the generation bound,
// and random ones with defects at every rule, by every kind of signature
// defect, spelling and policy. About a fifth of the random ones are accepted.
func TestClientKeyHistoryVerifierParity(t *testing.T) {
	signers := parityClientKeySigners(t)
	goldenHistories := [][][]byte{
		goldenClientKeyHistory(),
		goldenClientKeyV2Chain(t, goldenClientKeyG1, goldenClientKeyG2, goldenClientKeyV2G3, goldenClientKeyV2G4),
		goldenClientKeyV2Chain(t, goldenClientKeyV2G3, goldenClientKeyV2G4),
		goldenClientKeyV2Chain(t, goldenClientKeyV2N1),
	}
	checkedCount, acceptedCount := 0, 0
	check := func(encodedHistory [][]byte, policy ClientKeyHistoryPolicy) {
		checkedCount += 1
		clientId := goldenClientKeyId()
		if 0 < len(encodedHistory) {
			if record, ok := decodeReferenceClientKeyRecord(encodedHistory[0]); ok {
				clientId = Id(record.ClientId)
			}
		}
		if checkClientKeyHistoryParity(t, clientId, encodedHistory, policy) {
			acceptedCount += 1
		}
	}
	for _, history := range goldenHistories {
		records := []referenceClientKeyRecord{}
		for _, encoded := range history {
			record, ok := decodeReferenceClientKeyRecord(encoded)
			if !ok {
				t.Fatalf("the reference does not decode the golden %q", encoded)
			}
			records = append(records, record)
		}
		domainDigest := records[0].Domain.digest()
		signer := ClientKeyAddress(referenceClientKeyAddressBytes(records[0].Signer))
		trusted := []ClientKeyTrustedSigner{{DomainDigest: domainDigest, Signer: signer}}
		untrusted := []ClientKeyTrustedSigner{{DomainDigest: domainDigest, Signer: signers[1].address}}
		for start := range history {
			for end := start; end <= len(history); end += 1 {
				for _, trustedSigners := range [][]ClientKeyTrustedSigner{nil, trusted, untrusted} {
					check(history[start:end], ClientKeyHistoryPolicy{TrustedSigners: trustedSigners, MaxGenerations: len(history)})
				}
			}
			for generation := uint64(0); generation <= records[len(records)-1].Generation+1; generation += 1 {
				for _, record := range records {
					pin := &ClientKeyPin{DomainDigest: domainDigest, Signer: signer, Generation: generation, PublicKey: record.PublicKey}
					check(history[start:], ClientKeyHistoryPolicy{Pin: pin, MaxGenerations: 8})
				}
			}
		}
		for maxGenerations := -1; maxGenerations <= len(history); maxGenerations += 1 {
			check(history, ClientKeyHistoryPolicy{TrustedSigners: trusted, MaxGenerations: maxGenerations})
		}
	}
	if acceptedCount == 0 || acceptedCount == checkedCount {
		t.Fatalf("%d of %d golden histories and policies accepted", acceptedCount, checkedCount)
	}
	t.Logf("%d golden histories and policies, %d accepted", checkedCount, acceptedCount)

	generator := newParityGenerator(t)
	randomCount, randomAcceptedCounts := 1200, map[int]int{}
	for range randomCount {
		if ok, recordCount := checkRandomClientKeyHistoryParity(t, generator, signers); ok {
			randomAcceptedCounts[recordCount] += 1
		}
	}
	for recordCount := 1; recordCount <= 4; recordCount += 1 {
		if randomAcceptedCounts[recordCount] == 0 {
			t.Errorf("no random history of %d records was accepted", recordCount)
		}
	}
	t.Logf("%d random histories and policies; accepted by their record count: %v", randomCount, randomAcceptedCounts)
}

// Every defect of a record alone, at every place of a history of each shape
// that otherwise breaks no rule, and every place signed by another signer than
// the one trusted: the verification answers as the reference verifier. So a
// rule dropped at one place is caught on every run, whatever the random
// histories draw.
func TestClientKeyHistoryVerifierParityOfEachDefect(t *testing.T) {
	signers := parityClientKeySigners(t)
	signer := signers[0]
	trusted := ClientKeyHistoryPolicy{MaxGenerations: 8, TrustedSigners: []ClientKeyTrustedSigner{{
		DomainDigest: referenceOfClientKeyRegistration(ClientKeyRegistration{Domain: testClientKeyDomain()}).Domain.digest(),
		Signer:       signer.address,
	}}}
	shapes := []parityClientKeyShape{
		{length: 1, firstGeneration: 1, v2From: 1},
		{length: 1, firstGeneration: 1, v2From: 0},
		{length: 1, firstGeneration: 5, v2From: 0},
		{length: 4, firstGeneration: 1, v2From: 4},
		{length: 4, firstGeneration: 1, v2From: 0},
		{length: 4, firstGeneration: 5, v2From: 0},
		{length: 4, firstGeneration: 1, v2From: 1},
		{length: 4, firstGeneration: 1, v2From: 2},
		{length: 4, firstGeneration: 1, v2From: 3},
	}
	historyCount := 0
	refusedCounts := map[string]int{}
	for _, shape := range shapes {
		seal := func(index int, record *referenceClientKeyRecord) []byte {
			return sealParityClientKeyRecord(t, signer, record)
		}
		_, genuine := parityClientKeyHistoryOf(shape, func(int, *referenceClientKeyRecord, referenceClientKeyRecord) {}, seal)
		for _, policy := range []ClientKeyHistoryPolicy{trusted, {MaxGenerations: 8}} {
			if !checkClientKeyHistoryParity(t, testClientId(), genuine, policy) {
				t.Fatalf("%+v: the history without a defect was refused", shape)
			}
		}
		for place := range shape.length {
			for _, defect := range parityClientKeyRecordDefects {
				_, encodedHistory := parityClientKeyHistoryOf(shape, func(index int, record *referenceClientKeyRecord, prior referenceClientKeyRecord) {
					if index == place {
						defect.apply(record, prior)
					}
				}, seal)
				historyCount += 1
				// trusted on first use: another domain would not be the trusted one
				if !checkClientKeyHistoryParity(t, testClientId(), encodedHistory, ClientKeyHistoryPolicy{MaxGenerations: 8}) {
					refusedCounts[defect.name] += 1
				}
			}
			_, encodedHistory := parityClientKeyHistoryOf(shape, func(int, *referenceClientKeyRecord, referenceClientKeyRecord) {}, func(index int, record *referenceClientKeyRecord) []byte {
				if index == place {
					return sealParityClientKeyRecord(t, signers[1], record)
				}
				return seal(index, record)
			})
			if checkClientKeyHistoryParity(t, testClientId(), encodedHistory, trusted) {
				t.Errorf("%+v: record %d signed by a signer not trusted was accepted", shape, place)
			}
		}
	}
	for _, defect := range parityClientKeyRecordDefects {
		if refused := 0 < refusedCounts[defect.name]; refused == defect.allowed {
			t.Errorf("%s in one record: refused %t", defect.name, refused)
		}
	}
	t.Logf("%d histories with one defect each", historyCount)
}

// As TestClientKeyHistoryVerifierParity, deeper: random histories.
func FuzzClientKeyHistoryVerifierParity(f *testing.F) {
	f.Add(uint64(1), uint64(2))
	f.Fuzz(func(t *testing.T, seed1 uint64, seed2 uint64) {
		checkRandomClientKeyHistoryParity(t, rand.New(rand.NewPCG(seed1, seed2)), parityClientKeySigners(t))
	})
}

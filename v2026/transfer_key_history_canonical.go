package connect

// The canonical bytes of a client-key registration, read in place.
//
// decodeClientKeyRegistration accepts a record only when its bytes are the
// canonical encoding of the record they decode to (json.Marshal, through
// ClientKeyRegistration.MarshalJSON). For the two schemas that encoding is a
// fixed sequence: the fields in declaration order with no whitespace, each
// number in its shortest decimal form, each fixed-width byte array as a JSON
// array of its byte values, each signer address as "0x" and 40 lowercase hex
// digits, and network_id only in a v1 record. readCanonicalClientKeyRegistration
// matches that sequence byte by byte and builds the record as it goes, so a
// canonical record is decoded without encoding/json, a decoder, a reflection
// walk or a re-encoding: it allocates nothing.
//
// It accepts no bytes the encoding/json path refuses and decodes no record
// differently (TestClientKeyRegistrationCanonicalReaderMatchesJson). Bytes it
// does not match, every non-canonical spelling and any other schema, take the
// encoding/json path, which gives them its answer and its error, as before.
// The record and its bytes are public, so reading them in variable time
// exposes nothing.

import (
	"math"
)

// The literal runs between the values of each schema's encoding.
const (
	clientKeyRegistrationCanonicalV1Prefix = `{"schema":"` + clientKeyRegistrationSchema + `","domain":{"chain_id":`
	clientKeyRegistrationCanonicalV2Prefix = `{"schema":"` + clientKeyRegistrationV2Schema + `","domain":{"chain_id":`
)

// A cursor over canonical bytes. Each read matches the next value or literal
// and advances; after the first mismatch ok is false and every read is a
// no-op.
type clientKeyRegistrationCanonicalReader struct {
	encoded []byte
	offset  int
	ok      bool
}

// Whether the remaining bytes start with literal, consuming it if they do.
func (self *clientKeyRegistrationCanonicalReader) has(literal string) bool {
	if !self.ok || len(self.encoded)-self.offset < len(literal) || string(self.encoded[self.offset:self.offset+len(literal)]) != literal {
		return false
	}
	self.offset += len(literal)
	return true
}

func (self *clientKeyRegistrationCanonicalReader) literal(literal string) {
	if !self.has(literal) {
		self.ok = false
	}
}

// An unsigned decimal of at most max, in its shortest form: 0, or a nonzero
// digit and then digits.
func (self *clientKeyRegistrationCanonicalReader) unsigned(max uint64) uint64 {
	if !self.ok {
		return 0
	}
	start := self.offset
	var value uint64
	for self.offset < len(self.encoded) {
		c := self.encoded[self.offset]
		if c < '0' || '9' < c {
			break
		}
		digit := uint64(c - '0')
		if (max-digit)/10 < value {
			self.ok = false
			return 0
		}
		value = 10*value + digit
		self.offset += 1
	}
	if self.offset == start || self.encoded[start] == '0' && start+1 < self.offset {
		self.ok = false
		return 0
	}
	return value
}

// A JSON array of exactly len(out) byte values.
func (self *clientKeyRegistrationCanonicalReader) byteArray(out []byte) {
	self.literal("[")
	for i := range out {
		if 0 < i {
			self.literal(",")
		}
		out[i] = byte(self.unsigned(math.MaxUint8))
	}
	self.literal("]")
}

// A signer address: "0x" and its 40 lowercase hex digits, as
// ClientKeyAddress.MarshalJSON writes it.
func (self *clientKeyRegistrationCanonicalReader) address(out *ClientKeyAddress) {
	self.literal(`"0x`)
	if !self.ok || len(self.encoded)-self.offset < 2*len(out) {
		self.ok = false
		return
	}
	nibble := func(c byte) (byte, bool) {
		switch {
		case '0' <= c && c <= '9':
			return c - '0', true
		case 'a' <= c && c <= 'f':
			return c - 'a' + 10, true
		default:
			return 0, false
		}
	}
	for i := range out {
		high, highOk := nibble(self.encoded[self.offset])
		low, lowOk := nibble(self.encoded[self.offset+1])
		if !highOk || !lowOk {
			self.ok = false
			return
		}
		out[i] = high<<4 | low
		self.offset += 2
	}
	self.literal(`"`)
}

func (self *clientKeyRegistrationCanonicalReader) boolean() bool {
	switch {
	case self.has("true"):
		return true
	case self.has("false"):
		return false
	default:
		self.ok = false
		return false
	}
}

// Decodes registration from the canonical bytes of a v1 or v2 record, and
// reports whether encoded was one. On false registration is unspecified.
func readCanonicalClientKeyRegistration(encoded []byte, registration *ClientKeyRegistration) bool {
	reader := clientKeyRegistrationCanonicalReader{encoded: encoded, ok: true}
	*registration = ClientKeyRegistration{}
	v2 := false
	switch {
	case reader.has(clientKeyRegistrationCanonicalV1Prefix):
		registration.Schema = clientKeyRegistrationSchema
	case reader.has(clientKeyRegistrationCanonicalV2Prefix):
		registration.Schema = clientKeyRegistrationV2Schema
		v2 = true
	default:
		return false
	}
	domain := &registration.Domain
	domain.ChainID = reader.unsigned(math.MaxUint64)
	reader.literal(`,"genesis_hash":`)
	reader.byteArray(domain.GenesisHash[:])
	reader.literal(`,"netuid":`)
	domain.Netuid = uint16(reader.unsigned(math.MaxUint16))
	reader.literal(`,"coordinator":`)
	reader.address(&domain.Coordinator)
	reader.literal(`,"settlement_vault":`)
	reader.address(&domain.SettlementVault)
	reader.literal(`,"deployment_id_hash":`)
	reader.byteArray(domain.DeploymentIDHash[:])
	reader.literal(`,"policy_hash":`)
	reader.byteArray(domain.PolicyHash[:])
	reader.literal(`,"no_id":`)
	domain.NoID = reader.unsigned(math.MaxUint64)
	reader.literal(`},"client_id":`)
	reader.byteArray(registration.ClientID[:])
	if !v2 {
		reader.literal(`,"network_id":`)
		reader.byteArray(registration.NetworkID[:])
	}
	reader.literal(`,"generation":`)
	registration.Generation = reader.unsigned(math.MaxUint64)
	reader.literal(`,"present":`)
	registration.Present = reader.boolean()
	reader.literal(`,"public_key":`)
	reader.byteArray(registration.PublicKey[:])
	reader.literal(`,"previous_hash":`)
	reader.byteArray(registration.PreviousHash[:])
	boundary := &registration.EffectiveBoundary
	reader.literal(`,"effective_boundary":{"epoch":`)
	boundary.Epoch = reader.unsigned(math.MaxUint64)
	reader.literal(`,"block":`)
	boundary.Block = reader.unsigned(math.MaxUint64)
	reader.literal(`,"hash":`)
	reader.byteArray(boundary.Hash[:])
	reader.literal(`},"signer":`)
	reader.address(&registration.Signer)
	reader.literal(`,"signature":`)
	reader.byteArray(registration.Signature[:])
	reader.literal("}")
	return reader.ok && reader.offset == len(encoded)
}

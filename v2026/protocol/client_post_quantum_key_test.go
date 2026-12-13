package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

const clientPostQuantumKeyTestKind = ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87

// A synthetic seed: start, start+1, ... start+31.
func clientPostQuantumKeyTestSeed(start byte) []byte {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = start + byte(i)
	}
	return seed
}

// A synthetic client id: start, start+1, ... start+15.
func clientPostQuantumKeyTestClientId(start byte) [16]byte {
	var clientId [16]byte
	for i := range clientId {
		clientId[i] = start + byte(i)
	}
	return clientId
}

func clientPostQuantumKeyTestHex(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

// The derivation is a wire format: every platform must derive the same key from
// the same seed, for as long as any client keeps a seed. The seed value was also
// checked against an independent HKDF-SHA-256 (RFC 5869).
func TestClientPostQuantumKeyDerivationVector(t *testing.T) {
	seed := clientPostQuantumKeyTestSeed(0)
	privateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, seed)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(privateKey.Bytes()); got != "1a28ad7926ad00aa0f87c2bb4f9f3ad9b42a0ce76293867e7a8d5372355aa50e" {
		t.Fatalf("derived seed %s", got)
	}
	publicKey := privateKey.PublicKey().Bytes()
	if len(publicKey) != mldsa.MLDSA87PublicKeySize {
		t.Fatalf("public key width %d", len(publicKey))
	}
	publicKeyHash := sha256.Sum256(publicKey)
	if got := hex.EncodeToString(publicKeyHash[:]); got != "cb7489b4a848ea63c3b094258a8202a302ef6b39663042348f0ba059da1f30aa" {
		t.Fatalf("public key sha-256 %s", got)
	}
	commitment, err := ClientPostQuantumKeyHash(clientPostQuantumKeyTestKind, publicKey)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(commitment[:]); got != "08542916b33f32d31ab975ed4284ec94ef3b9b3e795c0bc3923db72f96beaef8" {
		t.Fatalf("commitment %s", got)
	}
	again, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, bytes.Clone(seed))
	if err != nil {
		t.Fatal(err)
	}
	if !again.Equal(privateKey) {
		t.Fatal("one seed derived two keys")
	}
	if ClientPostQuantumKeyKindName(clientPostQuantumKeyTestKind) != "ml-dsa-87" {
		t.Fatal("kind name changed")
	}
}

// The derived seed is none of the values an Ed25519 key is made of, so a broken
// Ed25519 key gives no part of it.
func TestClientPostQuantumKeySeedIsNotAnEd25519Value(t *testing.T) {
	seed := clientPostQuantumKeyTestSeed(0)
	privateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, seed)
	if err != nil {
		t.Fatal(err)
	}
	expanded := sha512.Sum512(seed)
	ed25519PrivateKey := ed25519.NewKeyFromSeed(seed)
	for _, value := range [][]byte{seed, expanded[:32], expanded[32:], ed25519PrivateKey[32:]} {
		if bytes.Equal(privateKey.Bytes(), value) {
			t.Fatal("the post-quantum seed equals an Ed25519 value")
		}
	}
	other, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, clientPostQuantumKeyTestSeed(1))
	if err != nil {
		t.Fatal(err)
	}
	if other.Equal(privateKey) {
		t.Fatal("two seeds derived one key")
	}
}

// The binding statement and both signatures are wire formats too. The ML-DSA
// signature here is the deterministic variant, so its bytes can be pinned; the
// signer uses the hedged one.
func TestClientPostQuantumKeyBindingVector(t *testing.T) {
	seed := clientPostQuantumKeyTestSeed(0)
	clientId := clientPostQuantumKeyTestClientId(0xa0)
	ed25519PrivateKey := ed25519.NewKeyFromSeed(seed)
	ed25519PublicKey := ed25519PrivateKey.Public().(ed25519.PublicKey)
	if hex.EncodeToString(ed25519PublicKey) != "03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8" {
		t.Fatal("Ed25519 public key of the synthetic seed changed")
	}
	privateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, seed)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := privateKey.PublicKey().Bytes()
	statement, err := clientPostQuantumKeyBindingBytes(clientId, ed25519PublicKey, clientPostQuantumKeyTestKind, publicKey)
	if err != nil {
		t.Fatal(err)
	}
	statementHash := sha256.Sum256(statement)
	if len(statement) != 2686 || hex.EncodeToString(statementHash[:]) != "fc8ea37cfff55e8658579a69bfd9433c8fcdc56f7a3ee42e00b30ce6505bab33" {
		t.Fatalf("statement width %d sha-256 %x", len(statement), statementHash)
	}
	postQuantumSignature, err := privateKey.SignDeterministic(statement, &mldsa.Options{Context: ClientPostQuantumKeyBindingSchema})
	if err != nil {
		t.Fatal(err)
	}
	postQuantumSignatureHash := sha256.Sum256(postQuantumSignature)
	if hex.EncodeToString(postQuantumSignatureHash[:]) != "2d506ce76c0811d45dabbf3bf87890060f5cc5d289fc669db0cccc5b3dd06ba5" {
		t.Fatalf("deterministic post-quantum signature sha-256 %x", postQuantumSignatureHash)
	}
	ed25519Signature := clientPostQuantumKeyTestHex(t, "d5d9c4d25d8b04a78a40793968c1532d8d051e259fb117578f5fd74445a10fea31d93b44ae4c0681bd356cd18083c6eed12f4a1f43d0f4aa5fbb863afb86ac09")
	if !bytes.Equal(ed25519.Sign(ed25519PrivateKey, statement), ed25519Signature) {
		t.Fatal("Ed25519 binding signature changed")
	}
	key := &ClientPostQuantumKey{
		Kind:                        clientPostQuantumKeyTestKind,
		PublicKey:                   publicKey,
		Ed25519BindingSignature:     ed25519Signature,
		PostQuantumBindingSignature: postQuantumSignature,
	}
	if err := VerifyClientPostQuantumKey(clientId, ed25519PublicKey, key); err != nil {
		t.Fatal(err)
	}
}

func TestClientPostQuantumKeyBindingVerifies(t *testing.T) {
	clientId := clientPostQuantumKeyTestClientId(0xa0)
	ed25519PrivateKey := ed25519.NewKeyFromSeed(clientPostQuantumKeyTestSeed(0))
	ed25519PublicKey := ed25519PrivateKey.Public().(ed25519.PublicKey)
	key, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, clientId, ed25519PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyClientPostQuantumKey(clientId, ed25519PublicKey, key); err != nil {
		t.Fatal(err)
	}
	// the key the binding carries is the derived one
	privateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, ed25519PrivateKey.Seed())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key.PublicKey, privateKey.PublicKey().Bytes()) {
		t.Fatal("bound key is not the key derived from the seed")
	}

	// it survives the trip in a ClientKey message
	encoded, err := proto.Marshal(&ClientKey{PublicKey: ed25519PublicKey, PostQuantumKey: key})
	if err != nil {
		t.Fatal(err)
	}
	decoded := &ClientKey{}
	if err := proto.Unmarshal(encoded, decoded); err != nil {
		t.Fatal(err)
	}
	if err := VerifyClientPostQuantumKey(clientId, decoded.PublicKey, decoded.PostQuantumKey); err != nil {
		t.Fatal(err)
	}

	// hedged: a second binding signs differently, and verifies as well
	second, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, clientId, ed25519PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(second.PostQuantumBindingSignature, key.PostQuantumBindingSignature) {
		t.Fatal("post-quantum binding signature is not hedged")
	}
	if !bytes.Equal(second.PublicKey, key.PublicKey) || !bytes.Equal(second.Ed25519BindingSignature, key.Ed25519BindingSignature) {
		t.Fatal("a second binding of the same seed changed its key")
	}
	if err := VerifyClientPostQuantumKey(clientId, ed25519PublicKey, second); err != nil {
		t.Fatal(err)
	}
}

// Every change to a bound key, or to what it is checked against, is refused with
// the one error.
func TestClientPostQuantumKeyBindingRefusesChanges(t *testing.T) {
	clientId := clientPostQuantumKeyTestClientId(0xa0)
	otherClientId := clientPostQuantumKeyTestClientId(0xb0)
	ed25519PrivateKey := ed25519.NewKeyFromSeed(clientPostQuantumKeyTestSeed(0))
	ed25519PublicKey := ed25519PrivateKey.Public().(ed25519.PublicKey)
	otherEd25519PrivateKey := ed25519.NewKeyFromSeed(clientPostQuantumKeyTestSeed(1))
	otherEd25519PublicKey := otherEd25519PrivateKey.Public().(ed25519.PublicKey)
	key, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, clientId, ed25519PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, ed25519PrivateKey.Seed())
	if err != nil {
		t.Fatal(err)
	}
	otherPrivateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, clientPostQuantumKeyTestSeed(2))
	if err != nil {
		t.Fatal(err)
	}
	statement, err := clientPostQuantumKeyBindingBytes(clientId, ed25519PublicKey, clientPostQuantumKeyTestKind, key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	otherClientKey, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, otherClientId, ed25519PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	signWithContext := func(signer *mldsa.PrivateKey, context string) []byte {
		signature, err := signer.SignDeterministic(statement, &mldsa.Options{Context: context})
		if err != nil {
			t.Fatal(err)
		}
		return signature
	}
	flip := func(value []byte, index int) []byte {
		flipped := bytes.Clone(value)
		flipped[index] ^= 0x01
		return flipped
	}

	type refusal struct {
		name             string
		clientId         [16]byte
		ed25519PublicKey []byte
		change           func(key *ClientPostQuantumKey) *ClientPostQuantumKey
	}
	same := func(key *ClientPostQuantumKey) *ClientPostQuantumKey { return key }
	cases := []refusal{
		{name: "another client id", clientId: otherClientId, ed25519PublicKey: ed25519PublicKey, change: same},
		{name: "no client id", clientId: [16]byte{}, ed25519PublicKey: ed25519PublicKey, change: same},
		{name: "another Ed25519 key", clientId: clientId, ed25519PublicKey: otherEd25519PublicKey, change: same},
		{name: "a short Ed25519 key", clientId: clientId, ed25519PublicKey: ed25519PublicKey[:31], change: same},
		{name: "another client's binding", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(*ClientPostQuantumKey) *ClientPostQuantumKey {
			return otherClientKey
		}},
		{name: "no key", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(*ClientPostQuantumKey) *ClientPostQuantumKey {
			return nil
		}},
		{name: "kind none", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.Kind = ClientPostQuantumKeyKind_ClientPostQuantumKeyNone
			return key
		}},
		{name: "an unknown kind", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.Kind = ClientPostQuantumKeyKind(2)
			return key
		}},
		{name: "another post-quantum key", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PublicKey = otherPrivateKey.PublicKey().Bytes()
			return key
		}},
		{name: "a post-quantum key one byte short", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PublicKey = key.PublicKey[:len(key.PublicKey)-1]
			return key
		}},
		{name: "a post-quantum key changed", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PublicKey = flip(key.PublicKey, 100)
			return key
		}},
		{name: "an Ed25519 signature by another key", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.Ed25519BindingSignature = ed25519.Sign(otherEd25519PrivateKey, statement)
			return key
		}},
		{name: "an Ed25519 signature changed", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.Ed25519BindingSignature = flip(key.Ed25519BindingSignature, 7)
			return key
		}},
		{name: "an Ed25519 signature one byte short", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.Ed25519BindingSignature = key.Ed25519BindingSignature[:ed25519.SignatureSize-1]
			return key
		}},
		{name: "no Ed25519 signature", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.Ed25519BindingSignature = nil
			return key
		}},
		{name: "a post-quantum signature by another key", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PostQuantumBindingSignature = signWithContext(otherPrivateKey, ClientPostQuantumKeyBindingSchema)
			return key
		}},
		{name: "a post-quantum signature with no context", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PostQuantumBindingSignature = signWithContext(privateKey, "")
			return key
		}},
		{name: "a post-quantum signature for another purpose", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PostQuantumBindingSignature = signWithContext(privateKey, "urnetwork-sequence-identity-proof")
			return key
		}},
		{name: "a post-quantum signature changed", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PostQuantumBindingSignature = flip(key.PostQuantumBindingSignature, 1000)
			return key
		}},
		{name: "a post-quantum signature one byte long", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PostQuantumBindingSignature = append(key.PostQuantumBindingSignature, 0)
			return key
		}},
		{name: "no post-quantum signature", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.PostQuantumBindingSignature = nil
			return key
		}},
		{name: "the signatures swapped", clientId: clientId, ed25519PublicKey: ed25519PublicKey, change: func(key *ClientPostQuantumKey) *ClientPostQuantumKey {
			key.Ed25519BindingSignature, key.PostQuantumBindingSignature = key.PostQuantumBindingSignature, key.Ed25519BindingSignature
			return key
		}},
	}
	for _, c := range cases {
		changed := c.change(proto.Clone(key).(*ClientPostQuantumKey))
		err := VerifyClientPostQuantumKey(c.clientId, c.ed25519PublicKey, changed)
		if !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// the unchanged key still verifies, so each refusal above is its change's
	if err := VerifyClientPostQuantumKey(clientId, ed25519PublicKey, key); err != nil {
		t.Fatal(err)
	}
}

func TestClientPostQuantumKeyRefusesMalformedInput(t *testing.T) {
	clientId := clientPostQuantumKeyTestClientId(0xa0)
	ed25519PrivateKey := ed25519.NewKeyFromSeed(clientPostQuantumKeyTestSeed(0))
	for _, seed := range [][]byte{nil, clientPostQuantumKeyTestSeed(0)[:31], append(clientPostQuantumKeyTestSeed(0), 0)} {
		if _, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, seed); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
			t.Errorf("seed width %d: %v", len(seed), err)
		}
	}
	for _, kind := range []ClientPostQuantumKeyKind{ClientPostQuantumKeyKind_ClientPostQuantumKeyNone, ClientPostQuantumKeyKind(2)} {
		if _, err := NewClientPostQuantumPrivateKey(kind, clientPostQuantumKeyTestSeed(0)); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
			t.Errorf("kind %d: %v", kind, err)
		}
		if _, err := NewClientPostQuantumKey(kind, clientId, ed25519PrivateKey); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
			t.Errorf("binding kind %d: %v", kind, err)
		}
		if ClientPostQuantumKeyKindName(kind) != "" {
			t.Errorf("kind %d has a name", kind)
		}
	}
	if _, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, clientId, ed25519PrivateKey[:63]); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
		t.Errorf("short Ed25519 private key: %v", err)
	}
	// a private key whose public half belongs to another seed
	mismatched := bytes.Clone(ed25519PrivateKey)
	copy(mismatched[32:], ed25519.NewKeyFromSeed(clientPostQuantumKeyTestSeed(1))[32:])
	if _, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, clientId, mismatched); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
		t.Errorf("mismatched Ed25519 halves: %v", err)
	}
	if _, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, [16]byte{}, ed25519PrivateKey); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
		t.Errorf("no client id: %v", err)
	}
	privateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, ed25519PrivateKey.Seed())
	if err != nil {
		t.Fatal(err)
	}
	publicKey := privateKey.PublicKey().Bytes()
	for _, value := range [][]byte{nil, publicKey[:len(publicKey)-1], append(bytes.Clone(publicKey), 0)} {
		if _, err := ClientPostQuantumKeyHash(clientPostQuantumKeyTestKind, value); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
			t.Errorf("hash of width %d: %v", len(value), err)
		}
	}
	if _, err := ClientPostQuantumKeyHash(ClientPostQuantumKeyKind(2), publicKey); !errors.Is(err, ErrClientPostQuantumKeyInvalid) {
		t.Errorf("hash of an unknown kind: %v", err)
	}
	otherPrivateKey, err := NewClientPostQuantumPrivateKey(clientPostQuantumKeyTestKind, clientPostQuantumKeyTestSeed(1))
	if err != nil {
		t.Fatal(err)
	}
	a, err := ClientPostQuantumKeyHash(clientPostQuantumKeyTestKind, publicKey)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ClientPostQuantumKeyHash(clientPostQuantumKeyTestKind, otherPrivateKey.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("two keys have one hash")
	}
}

// A ClientKey without the new field keeps its exact bytes, and with it, the old
// fields keep theirs.
func TestClientKeyPostQuantumFieldLeavesOldFieldsAsTheyWere(t *testing.T) {
	ed25519PrivateKey := ed25519.NewKeyFromSeed(clientPostQuantumKeyTestSeed(0))
	ed25519PublicKey := ed25519PrivateKey.Public().(ed25519.PublicKey)
	domainHash := bytes.Repeat([]byte{0x5a}, 32)

	legacy := protowire.AppendTag(nil, 1, protowire.BytesType)
	legacy = protowire.AppendBytes(legacy, ed25519PublicKey)
	legacy = protowire.AppendTag(legacy, 2, protowire.BytesType)
	legacy = protowire.AppendBytes(legacy, domainHash)

	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(&ClientKey{PublicKey: ed25519PublicKey, HistoryDomainHash: domainHash})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, legacy) {
		t.Fatal("a ClientKey without a post-quantum key changed its bytes")
	}

	key, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, clientPostQuantumKeyTestClientId(0xa0), ed25519PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = proto.MarshalOptions{Deterministic: true}.Marshal(&ClientKey{PublicKey: ed25519PublicKey, HistoryDomainHash: domainHash, PostQuantumKey: key})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(encoded, legacy) {
		t.Fatal("the old fields changed their bytes")
	}
	rest := encoded[len(legacy):]
	number, wireType, n := protowire.ConsumeTag(rest)
	if n < 0 || number != 3 || wireType != protowire.BytesType {
		t.Fatalf("the new field is %d/%d", number, wireType)
	}
	value, m := protowire.ConsumeBytes(rest[n:])
	if m < 0 || n+m != len(rest) || len(value) == 0 {
		t.Fatal("the new field is not one length-delimited field")
	}
}

// A descriptor of ClientKey without field 3 models a platform from before it.
// It reads a ClientKey that carries a post-quantum key exactly as one that does
// not, both when it keeps unknown fields (generated code) and when it drops them.
func TestClientKeyPostQuantumFieldIsSkippedByOlderPlatforms(t *testing.T) {
	file := protodesc.ToFileDescriptorProto(File_transfer_proto)
	found := false
	for _, message := range file.MessageType {
		if message.GetName() != "ClientKey" {
			continue
		}
		fields := message.Field[:0]
		for _, field := range message.Field {
			if field.GetNumber() == 3 {
				found = true
				continue
			}
			fields = append(fields, field)
		}
		message.Field = fields
	}
	if !found {
		t.Fatal("the post-quantum key field is missing from the current descriptor")
	}
	legacyFile, err := protodesc.NewFile(file, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	legacyClientKey := legacyFile.Messages().ByName("ClientKey")
	if legacyClientKey.Fields().ByNumber(3) != nil {
		t.Fatal("legacy descriptor still knows the post-quantum key")
	}

	ed25519PrivateKey := ed25519.NewKeyFromSeed(clientPostQuantumKeyTestSeed(0))
	ed25519PublicKey := ed25519PrivateKey.Public().(ed25519.PublicKey)
	domainHash := bytes.Repeat([]byte{0x5a}, 32)
	key, err := NewClientPostQuantumKey(clientPostQuantumKeyTestKind, clientPostQuantumKeyTestClientId(0xa0), ed25519PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	withKey, err := proto.Marshal(&ClientKey{PublicKey: ed25519PublicKey, HistoryDomainHash: domainHash, PostQuantumKey: key})
	if err != nil {
		t.Fatal(err)
	}
	withoutKey, err := proto.Marshal(&ClientKey{PublicKey: ed25519PublicKey, HistoryDomainHash: domainHash})
	if err != nil {
		t.Fatal(err)
	}
	want := dynamicpb.NewMessage(legacyClientKey)
	if err := proto.Unmarshal(withoutKey, want); err != nil {
		t.Fatal(err)
	}
	for _, discardUnknown := range []bool{false, true} {
		legacy := dynamicpb.NewMessage(legacyClientKey)
		if err := (proto.UnmarshalOptions{DiscardUnknown: discardUnknown}).Unmarshal(withKey, legacy); err != nil {
			t.Fatal(err)
		}
		for _, name := range []protoreflect.Name{"public_key", "history_domain_hash"} {
			field := legacyClientKey.Fields().ByName(name)
			if !bytes.Equal(legacy.Get(field).Bytes(), want.Get(field).Bytes()) {
				t.Fatalf("discard_unknown=%t: %s reads differently", discardUnknown, name)
			}
		}
		if discardUnknown != (len(legacy.GetUnknown()) == 0) {
			t.Fatalf("discard_unknown=%t: unknown bytes %d", discardUnknown, len(legacy.GetUnknown()))
		}
	}
}

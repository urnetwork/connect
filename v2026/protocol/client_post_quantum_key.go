// A client's post-quantum identity key, beside its Ed25519 key (H6).
//
// The key is ML-DSA-87 (FIPS 204). Its 32-byte seed is derived from the
// client's Ed25519 seed with HKDF-SHA-256 under a label of its own, so every
// place that keeps the Ed25519 seed (the apps' local state, the macOS identity
// handoff, the provider key file) has this key too, and a new seed changes
// both keys at once.
//
// Deriving does not weaken the new key if Ed25519 breaks. Breaking Ed25519
// yields the secret scalar behind its public key, and that scalar is half of a
// SHA-512 output of the seed. The seed, and so the key derived from it here,
// stay secret.
//
// The binding statement names the client id and both public keys, and both
// keys sign it. The Ed25519 signature says the identity peers know today
// accepts the new key; the ML-DSA signature proves the client holds the new
// key, so no client can list another client's key as its own. The platform
// checks both before it lists a key, and keeps only the key's hash
// (`ClientPostQuantumKeyHash`), which peers compare with the key a client shows
// them.
//
// Every signed byte string has fixed widths and starts with a version tag, so
// each has exactly one spelling. The functions are pure and safe for concurrent
// use.
package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/mldsa"
	"crypto/sha256"
	"errors"
	"fmt"
)

const (
	// The tag of the statement both keys sign, and the ML-DSA context of the
	// post-quantum signature of it.
	ClientPostQuantumKeyBindingSchema = "urnetwork-client-post-quantum-key-binding-v1"

	// The HKDF info that derives an ML-DSA-87 seed from an Ed25519 seed.
	clientPostQuantumKeyMlDsa87SeedLabel = "urnetwork-client-post-quantum-key-ml-dsa-87-seed-v1"
	// The tag of the hash the platform keeps in place of the key.
	clientPostQuantumKeyHashSchema = "urnetwork-client-post-quantum-key-hash-v1"
)

// One error for every reason a key or binding fails, so that no caller branches
// on why.
var ErrClientPostQuantumKeyInvalid = errors.New("client post-quantum key is invalid")

// The ML-DSA parameters and seed label of a kind, false for a kind this build
// does not know.
func clientPostQuantumKeyParameters(kind ClientPostQuantumKeyKind) (mldsa.Parameters, string, bool) {
	switch kind {
	case ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87:
		return mldsa.MLDSA87(), clientPostQuantumKeyMlDsa87SeedLabel, true
	default:
		return mldsa.Parameters{}, "", false
	}
}

// The short name of a kind, for metric labels and the key lookup api, or "" for
// a kind this build does not know.
func ClientPostQuantumKeyKindName(kind ClientPostQuantumKeyKind) string {
	switch kind {
	case ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87:
		return "ml-dsa-87"
	default:
		return ""
	}
}

// Derives the post-quantum private key that belongs to a 32-byte Ed25519 seed.
// The same seed gives the same key on every platform.
func NewClientPostQuantumPrivateKey(kind ClientPostQuantumKeyKind, ed25519Seed []byte) (*mldsa.PrivateKey, error) {
	parameters, label, ok := clientPostQuantumKeyParameters(kind)
	if !ok {
		return nil, fmt.Errorf("%w: unknown kind %d", ErrClientPostQuantumKeyInvalid, kind)
	}
	if len(ed25519Seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%w: seed width %d", ErrClientPostQuantumKeyInvalid, len(ed25519Seed))
	}
	seed, err := hkdf.Key(sha256.New, ed25519Seed, nil, label, mldsa.PrivateKeySize)
	if err != nil {
		return nil, err
	}
	return mldsa.NewPrivateKey(parameters, seed)
}

// The statement both keys sign: tag, zero byte, client id, Ed25519 public key,
// kind, post-quantum public key. Each part has the one width its kind allows.
func clientPostQuantumKeyBindingBytes(
	clientId [16]byte,
	ed25519PublicKey []byte,
	kind ClientPostQuantumKeyKind,
	publicKey []byte,
) ([]byte, error) {
	parameters, _, ok := clientPostQuantumKeyParameters(kind)
	if !ok {
		return nil, fmt.Errorf("%w: unknown kind %d", ErrClientPostQuantumKeyInvalid, kind)
	}
	if clientId == ([16]byte{}) || len(ed25519PublicKey) != ed25519.PublicKeySize || len(publicKey) != parameters.PublicKeySize() {
		return nil, fmt.Errorf("%w: client id or key width", ErrClientPostQuantumKeyInvalid)
	}
	data := make([]byte, 0, len(ClientPostQuantumKeyBindingSchema)+1+len(clientId)+len(ed25519PublicKey)+1+len(publicKey))
	data = append(data, ClientPostQuantumKeyBindingSchema...)
	data = append(data, 0)
	data = append(data, clientId[:]...)
	data = append(data, ed25519PublicKey...)
	// every known kind is below 256
	data = append(data, byte(kind))
	data = append(data, publicKey...)
	return data, nil
}

// Derives the post-quantum key of an Ed25519 private key and signs the binding
// statement for clientId with both keys. The post-quantum signature is hedged
// (FIPS 204), so two calls give different signatures of the same statement.
func NewClientPostQuantumKey(
	kind ClientPostQuantumKeyKind,
	clientId [16]byte,
	ed25519PrivateKey ed25519.PrivateKey,
) (*ClientPostQuantumKey, error) {
	if len(ed25519PrivateKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%w: Ed25519 private key width", ErrClientPostQuantumKeyInvalid)
	}
	// a private key whose public half was not made from its seed would bind a
	// key the seed does not sign for
	derived := ed25519.NewKeyFromSeed(ed25519PrivateKey.Seed())
	if !bytes.Equal(derived, ed25519PrivateKey) {
		return nil, fmt.Errorf("%w: Ed25519 private key halves differ", ErrClientPostQuantumKeyInvalid)
	}
	privateKey, err := NewClientPostQuantumPrivateKey(kind, derived.Seed())
	if err != nil {
		return nil, err
	}
	publicKey := privateKey.PublicKey().Bytes()
	statement, err := clientPostQuantumKeyBindingBytes(clientId, derived.Public().(ed25519.PublicKey), kind, publicKey)
	if err != nil {
		return nil, err
	}
	postQuantumSignature, err := privateKey.Sign(nil, statement, &mldsa.Options{Context: ClientPostQuantumKeyBindingSchema})
	if err != nil {
		return nil, err
	}
	return &ClientPostQuantumKey{
		Kind:                        kind,
		PublicKey:                   publicKey,
		Ed25519BindingSignature:     ed25519.Sign(derived, statement),
		PostQuantumBindingSignature: postQuantumSignature,
	}, nil
}

// Checks that key is bound to clientId and ed25519PublicKey: both signatures
// of the binding statement must verify. A nil key, a kind this build does not
// know, and any width other than the kind's are refused.
func VerifyClientPostQuantumKey(clientId [16]byte, ed25519PublicKey []byte, key *ClientPostQuantumKey) error {
	if key == nil {
		return fmt.Errorf("%w: no key", ErrClientPostQuantumKeyInvalid)
	}
	parameters, _, ok := clientPostQuantumKeyParameters(key.Kind)
	if !ok {
		return fmt.Errorf("%w: unknown kind %d", ErrClientPostQuantumKeyInvalid, key.Kind)
	}
	if len(key.Ed25519BindingSignature) != ed25519.SignatureSize || len(key.PostQuantumBindingSignature) != parameters.SignatureSize() {
		return fmt.Errorf("%w: signature width", ErrClientPostQuantumKeyInvalid)
	}
	statement, err := clientPostQuantumKeyBindingBytes(clientId, ed25519PublicKey, key.Kind, key.PublicKey)
	if err != nil {
		return err
	}
	if !ed25519.Verify(ed25519.PublicKey(ed25519PublicKey), statement, key.Ed25519BindingSignature) {
		return fmt.Errorf("%w: Ed25519 binding signature", ErrClientPostQuantumKeyInvalid)
	}
	publicKey, err := mldsa.NewPublicKey(parameters, key.PublicKey)
	if err != nil {
		return fmt.Errorf("%w: public key encoding", ErrClientPostQuantumKeyInvalid)
	}
	if err := mldsa.Verify(publicKey, statement, key.PostQuantumBindingSignature, &mldsa.Options{Context: ClientPostQuantumKeyBindingSchema}); err != nil {
		return fmt.Errorf("%w: post-quantum binding signature", ErrClientPostQuantumKeyInvalid)
	}
	return nil
}

// The 32-byte hash the platform keeps and serves in place of a post-quantum
// public key: SHA-256 of tag, zero byte, kind and key. A peer that is shown the
// key compares its hash with this one before it checks a signature with it.
func ClientPostQuantumKeyHash(kind ClientPostQuantumKeyKind, publicKey []byte) ([32]byte, error) {
	parameters, _, ok := clientPostQuantumKeyParameters(kind)
	if !ok {
		return [32]byte{}, fmt.Errorf("%w: unknown kind %d", ErrClientPostQuantumKeyInvalid, kind)
	}
	if len(publicKey) != parameters.PublicKeySize() {
		return [32]byte{}, fmt.Errorf("%w: key width", ErrClientPostQuantumKeyInvalid)
	}
	data := make([]byte, 0, len(clientPostQuantumKeyHashSchema)+1+1+len(publicKey))
	data = append(data, clientPostQuantumKeyHashSchema...)
	data = append(data, 0)
	data = append(data, byte(kind))
	data = append(data, publicKey...)
	return sha256.Sum256(data), nil
}

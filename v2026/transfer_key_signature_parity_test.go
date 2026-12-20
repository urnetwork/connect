package connect

// The client key's signatures (ClientKeyManager.Sign and SignTo) and their
// check (VerifyClientKeySignature) against Go's crypto/ed25519. Ed25519 is
// deterministic, so a signature must be the library's own, byte for byte.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"sync"
	"testing"
)

// A client key manager under seed.
func newTestClientKeyManagerWithSeed(t *testing.T, seed []byte) *ClientKeyManager {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientSettings()
	settings.SkipClientKeyPublication = true
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(func() {
		client.Cancel()
		cancel()
	})
	manager := client.ClientKeyManager()
	if err := manager.SetSeed(seed); err != nil {
		t.Fatal(err)
	}
	return manager
}

// RFC 8032 7.1's Ed25519 tests 1 to 3: an empty message, one byte and two.
func TestClientKeySignaturePublishedVectors(t *testing.T) {
	for _, vector := range []struct {
		seed      string
		publicKey string
		message   string
		signature string
	}{
		{
			seed:      "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
			publicKey: "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a",
			message:   "",
			signature: "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b",
		},
		{
			seed:      "4ccd089b28ff96da9db6c346ec114e0f5b8a319f35aba624da8cf6ed4fb8a6fb",
			publicKey: "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c",
			message:   "72",
			signature: "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00",
		},
		{
			seed:      "c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7",
			publicKey: "fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025",
			message:   "af82",
			signature: "6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a",
		},
	} {
		unhex := func(value string) []byte {
			raw, err := hex.DecodeString(value)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		message, published := unhex(vector.message), unhex(vector.signature)
		manager := newTestClientKeyManagerWithSeed(t, unhex(vector.seed))
		if publicKey := manager.PublicKey(); !bytes.Equal(publicKey, unhex(vector.publicKey)) {
			t.Fatalf("seed %s: public key %x, published %s", vector.seed, publicKey, vector.publicKey)
		}
		var signature [ed25519.SignatureSize]byte
		manager.SignTo(&signature, message)
		if signed := manager.Sign(message); !bytes.Equal(signed, published) || !bytes.Equal(signature[:], published) {
			t.Errorf("message %q: Sign %x, SignTo %x, published %s", vector.message, signed, signature, vector.signature)
		}
		if !VerifyClientKeySignature(manager.PublicKey(), message, published) {
			t.Errorf("message %q: the published signature does not verify", vector.message)
		}
	}
}

// Sign and SignTo write crypto/ed25519's signature for random seeds and for
// messages of no bytes, of widths around SHA-512's block and of 64 KiB, also
// over an array that held another signature and when the message is the array
// signed into; and the check answers as ed25519.Verify does for the signature,
// for one with a bit changed, for another message or key, and refuses every
// wrong width.
func TestClientKeySignatureParity(t *testing.T) {
	generator := newParityGenerator(t)
	for range 4 {
		seed := testClientKeyRecoveryBytes(generator, ed25519.SeedSize)
		privateKey := ed25519.NewKeyFromSeed(seed)
		publicKey := privateKey.Public().(ed25519.PublicKey)
		otherPublicKey := ed25519.NewKeyFromSeed(testClientKeyRecoveryBytes(generator, ed25519.SeedSize)).Public().(ed25519.PublicKey)
		manager := newTestClientKeyManagerWithSeed(t, bytes.Clone(seed))
		if !bytes.Equal(manager.PublicKey(), publicKey) {
			t.Fatalf("seed %x: public key %x, want %x", seed, manager.PublicKey(), publicKey)
		}
		// kept from one message to the next
		var signature [ed25519.SignatureSize]byte
		for _, messageByteCount := range []int{0, 1, 31, 32, 63, 64, 65, 79, 80, 111, 112, 127, 128, 129, 1400, 64 * 1024} {
			for range 4 {
				message := testClientKeyRecoveryBytes(generator, messageByteCount)
				want := ed25519.Sign(privateKey, message)
				manager.SignTo(&signature, message)
				if signed := manager.Sign(message); !bytes.Equal(signed, want) || !bytes.Equal(signature[:], want) {
					t.Fatalf("seed %x message %x: Sign %x, SignTo %x, crypto/ed25519 %x", seed, message, signed, signature, want)
				}
				changedSignature := bytes.Clone(want)
				changedSignature[generator.IntN(len(changedSignature))] ^= byte(1 << generator.IntN(8))
				for _, check := range []struct {
					publicKey ed25519.PublicKey
					message   []byte
					signature []byte
				}{
					{publicKey: publicKey, message: message, signature: want},
					{publicKey: publicKey, message: message, signature: changedSignature},
					{publicKey: publicKey, message: append(bytes.Clone(message), 0), signature: want},
					{publicKey: otherPublicKey, message: message, signature: want},
				} {
					wantVerified := ed25519.Verify(check.publicKey, check.message, check.signature)
					if verified := VerifyClientKeySignature(check.publicKey, check.message, check.signature); verified != wantVerified {
						t.Fatalf("key %x message %x signature %x: verified %t, crypto/ed25519 %t", check.publicKey, check.message, check.signature, verified, wantVerified)
					}
				}
			}
		}
		message := []byte("width")
		want := ed25519.Sign(privateKey, message)
		for _, width := range []int{0, 1, ed25519.SignatureSize - 1, ed25519.SignatureSize + 1} {
			if VerifyClientKeySignature(publicKey, message, append(bytes.Clone(want), 0)[:width]) {
				t.Errorf("a signature of %d bytes verified", width)
			}
		}
		for _, width := range []int{0, 1, ed25519.PublicKeySize - 1, ed25519.PublicKeySize + 1} {
			if VerifyClientKeySignature(append(bytes.Clone(publicKey), 0)[:width], message, want) {
				t.Errorf("a signature verified under a key of %d bytes", width)
			}
		}

		for range 64 {
			copy(signature[:], testClientKeyRecoveryBytes(generator, len(signature)))
			start := generator.IntN(len(signature))
			end := start + generator.IntN(len(signature)-start+1)
			want := ed25519.Sign(privateKey, bytes.Clone(signature[start:end]))
			manager.SignTo(&signature, signature[start:end])
			if !bytes.Equal(signature[:], want) {
				t.Fatalf("signed into its message: %x, crypto/ed25519 %x", signature, want)
			}
		}
	}
}

// Signers at once, each into its own array, each write crypto/ed25519's
// signature of their own message.
func TestClientKeySignatureParityConcurrently(t *testing.T) {
	generator := newParityGenerator(t)
	seed := testClientKeyRecoveryBytes(generator, ed25519.SeedSize)
	privateKey := ed25519.NewKeyFromSeed(seed)
	manager := newTestClientKeyManagerWithSeed(t, bytes.Clone(seed))
	var waitGroup sync.WaitGroup
	for index := range 8 {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			message := bytes.Repeat([]byte{byte(index)}, 100)
			want := ed25519.Sign(privateKey, message)
			var signature [ed25519.SignatureSize]byte
			for range 256 {
				manager.SignTo(&signature, message)
				if !bytes.Equal(signature[:], want) {
					t.Errorf("signer %d: %x, want %x", index, signature, want)
					return
				}
				clear(signature[:])
			}
		}()
	}
	waitGroup.Wait()
}

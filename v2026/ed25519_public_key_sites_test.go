package connect

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"io"
	"math/big"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The connect checks of a signature under a key another party chose refuse a
// small-order key: a `/verify` seed key, a peer's client key, an extender key.
// Before protocol.VerifyEd25519 each accepted the identity-key forgery
// (R = B, S = 1), which crypto/ed25519 verifies over any message.

// The identity key and a signature crypto/ed25519 accepts under it over any
// message.
func testIdentityKeyForgery() (ed25519.PublicKey, []byte) {
	publicKey := make([]byte, ed25519.PublicKeySize)
	publicKey[0] = 0x01
	signature := make([]byte, ed25519.SignatureSize)
	signature[0] = 0x58
	copy(signature[1:32], bytes.Repeat([]byte{0x66}, 31))
	signature[32] = 0x01
	return publicKey, signature
}

// A signer that returns the forgery for whatever it is asked to sign.
type testForgingSigner struct {
	publicKey ed25519.PublicKey
	signature []byte
}

func (self testForgingSigner) Public() crypto.PublicKey {
	return self.publicKey
}

func (self testForgingSigner) Sign(_ io.Reader, _ []byte, _ crypto.SignerOpts) ([]byte, error) {
	return self.signature, nil
}

func TestVerifySeedSignatureRefusesSmallOrderKey(t *testing.T) {
	vpk, signature := testIdentityKeyForgery()
	message, err := BuildVerifySeedMessage(vpk, bytes.Repeat([]byte{0x07}, VerifyNonceSize), 8)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(vpk, message, signature) {
		t.Fatalf("crypto/ed25519 no longer accepts the identity-key forgery")
	}
	if VerifyVerifyMessageSignature(vpk, message, signature) {
		t.Fatalf("a seed signature verifies under the identity key")
	}
}

func TestClientKeySignatureRefusesSmallOrderKey(t *testing.T) {
	peerPublicKey, signature := testIdentityKeyForgery()
	chain := [][]byte{[]byte("-----BEGIN CERTIFICATE-----\nc3ludGhldGlj\n-----END CERTIFICATE-----\n")}
	if VerifyCertChainSignature(peerPublicKey, chain, signature) {
		t.Fatalf("a cert chain signature verifies under the identity key")
	}
	if VerifyClientKeySignature(peerPublicKey, []byte("synthetic"), signature) {
		t.Fatalf("a client key signature verifies under the identity key")
	}
}

func TestExtenderKeysRefuseSmallOrderKey(t *testing.T) {
	publicKey, signature := testIdentityKeyForgery()

	if _, err := ParseExtenderPublicKeyHex(hex.EncodeToString(publicKey)); err == nil {
		t.Errorf("the identity key parses as an extender key")
	}

	if VerifyExtenderChallenge(publicKey, bytes.Repeat([]byte{0x09}, ExtenderChallengeByteCount), signature) {
		t.Errorf("a challenge response verifies under the identity key")
	}

	body, err := proto.Marshal(newTestLagReportBody(publicKey, time.Unix(1_800_000_000, 0)))
	if err != nil {
		t.Fatal(err)
	}
	report := &protocol.LagReport{Body: body, Signature: signature}
	if _, err := VerifyLagReport(report, publicKey); err == nil {
		t.Errorf("a lag report verifies under the identity key")
	}

	leafPrivateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{Organization: []string{"Extender Test"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"spoof.example"},
	}
	// crypto/x509 checks the signature it is handed, and accepts the forgery
	leafBytes, err := x509.CreateCertificate(rand.Reader, template, template, leafPrivateKey.Public(), testForgingSigner{publicKey: publicKey, signature: signature})
	if err != nil {
		t.Fatal(err)
	}
	if err := newExtenderLeafVerifier(publicKey)([][]byte{leafBytes}, nil); err == nil {
		t.Errorf("a leaf forged under the identity key passes the record key check")
	}
}

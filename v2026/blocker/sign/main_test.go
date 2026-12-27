package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// Every key here is made in a temporary directory for the test and dropped
// with it; none is a production key.

const signTestVersion = 1764300000

func signTestPayload(t *testing.T, dir string) string {
	t.Helper()
	payload, err := connect.EncodeBlockerUpdatePayload(&connect.BlockerUpdateTables{
		Version:     signTestVersion,
		Pepper:      strings.Repeat("p", 32),
		HostBuckets: strings.Repeat("\x00", 257*4),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "payload")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func signTestKey(t *testing.T, dir string, name string) (string, ed25519.PublicKey) {
	t.Helper()
	path := filepath.Join(dir, name)
	var out bytes.Buffer
	if err := generate(path, &out); err != nil {
		t.Fatal(err)
	}
	privateKey, err := readPrivateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, privateKey.Public().(ed25519.PublicKey)
}

// A new key is written for its owner only, never replaces a key, and only its
// public half is printed.
func TestGenerateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "blocker-update.pem")
	var out bytes.Buffer
	if err := generate(path, &out); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %o, want 600", info.Mode().Perm())
	}
	privateKey, err := readPrivateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	wantLine := fmt.Sprintf("const blockerUpdatePublicKeyHex = %q", hex.EncodeToString(privateKey.Public().(ed25519.PublicKey)))
	if !strings.Contains(out.String(), wantLine) {
		t.Fatalf("printed %q, want the public key line", out.String())
	}
	if strings.Contains(out.String(), hex.EncodeToString(privateKey.Seed())) || strings.Contains(out.String(), "PRIVATE") {
		t.Fatal("the private key was printed")
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := generate(path, &bytes.Buffer{}); err == nil {
		t.Fatal("a second generate replaced the key")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the key file changed")
	}

	var again bytes.Buffer
	if err := printPublicKey(path, &again); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(again.String(), wantLine) {
		t.Fatal("-public-key printed another key")
	}
}

// The signed file verifies under the key; a key the apps do not trust, a
// malformed payload or a key file others can read signs nothing.
func TestSign(t *testing.T) {
	dir := t.TempDir()
	keyPath, publicKey := signTestKey(t, dir, "signing.pem")
	_, otherPublicKey := signTestKey(t, dir, "other.pem")
	payloadPath := signTestPayload(t, dir)
	outPath := filepath.Join(dir, "signed.bin")

	var out bytes.Buffer
	if err := sign(keyPath, payloadPath, outPath, nil, &out); err != nil {
		t.Fatal(err)
	}
	signed, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	update, err := connect.ParseBlockerUpdate(signed, []ed25519.PublicKey{publicKey}, connect.DefaultBlockerUpdateSettings().MaxFileBytes)
	if err != nil {
		t.Fatal(err)
	}
	if update.Version() != signTestVersion {
		t.Fatalf("signed version %d", update.Version())
	}
	if _, err := connect.ParseBlockerUpdate(signed, []ed25519.PublicKey{otherPublicKey}, connect.DefaultBlockerUpdateSettings().MaxFileBytes); err == nil {
		t.Fatal("the signed file verified under another key")
	}

	// signing with a key the apps do not trust writes nothing
	untrustedOut := filepath.Join(dir, "untrusted.bin")
	if err := sign(keyPath, payloadPath, untrustedOut, []ed25519.PublicKey{otherPublicKey}, &bytes.Buffer{}); err == nil {
		t.Fatal("signed with a key the apps do not trust")
	}
	if _, err := os.Stat(untrustedOut); !os.IsNotExist(err) {
		t.Fatal("a file was written for an untrusted key")
	}
	if err := sign(keyPath, payloadPath, filepath.Join(dir, "trusted.bin"), []ed25519.PublicKey{otherPublicKey, publicKey}, &bytes.Buffer{}); err != nil {
		t.Fatalf("a trusted key refused: %v", err)
	}

	// a malformed payload is never signed
	malformedPath := filepath.Join(dir, "malformed")
	if err := os.WriteFile(malformedPath, []byte("URBLKUP1 not a payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	malformedOut := filepath.Join(dir, "malformed.bin")
	if err := sign(keyPath, malformedPath, malformedOut, nil, &bytes.Buffer{}); err == nil {
		t.Fatal("signed a malformed payload")
	}
	if _, err := os.Stat(malformedOut); !os.IsNotExist(err) {
		t.Fatal("a file was written for a malformed payload")
	}

	// a key file others can read is refused
	if err := os.Chmod(keyPath, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := sign(keyPath, payloadPath, filepath.Join(dir, "readable.bin"), nil, &bytes.Buffer{}); err == nil {
		t.Fatal("signed with a key file others can read")
	}
	// and so is a missing one
	if err := sign(filepath.Join(dir, "missing.pem"), payloadPath, filepath.Join(dir, "missing.bin"), nil, &bytes.Buffer{}); err == nil {
		t.Fatal("signed without a key file")
	}
	if strings.Contains(out.String(), "PRIVATE") {
		t.Fatal("the private key was printed")
	}
}

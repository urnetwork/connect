// Command sign signs the blocker's network update payload with the release
// signing key, and makes that key (connect blocker/README.md, "Network
// updates").
//
// A payload the generator wrote (go run ./blocker -update-out ...) is signed
// by hand with:
//
//	go run ./blocker/sign -key <private key file> -in <payload> -out <signed file>
//
// The block-list release signs the same way in its own code. A key pair is
// made once with:
//
//	go run ./blocker/sign -generate-key <private key file>
//
// and commits the public key line it prints. -public-key prints that line
// again for an existing key file:
//
//	go run ./blocker/sign -public-key -key <private key file>
//
// The private key file is PKCS#8 PEM, as `openssl genpkey -algorithm ed25519`
// writes it too, and must be readable by its owner only. Nothing here prints
// or writes the private key anywhere but the file -generate-key creates.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/urnetwork/connect/v2026"
)

func main() {
	keyFile := flag.String("key", "", "the private key file (PKCS#8 PEM, owner-only permissions)")
	in := flag.String("in", "", "the unsigned update payload")
	out := flag.String("out", "", "the signed update file to write")
	generateKey := flag.String("generate-key", "", "make a new key pair: write the private key to this new file and print the public key line")
	publicKey := flag.Bool("public-key", false, "print the public key line of -key")
	flag.Parse()

	var err error
	switch {
	case *generateKey != "":
		err = generate(*generateKey, os.Stdout)
	case *publicKey:
		err = printPublicKey(*keyFile, os.Stdout)
	default:
		err = sign(*keyFile, *in, *out, connect.BlockerUpdatePublicKeys(), os.Stdout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// Writes a new private key to a new file only its owner can read, and prints
// the public key line to commit.
func generate(path string, stdout io.Writer) error {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// O_EXCL: never replace a key
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := pem.Encode(file, &pem.Block{Type: "PRIVATE KEY", Bytes: der}); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return writePublicKeyLine(stdout, publicKey)
}

func printPublicKey(keyFile string, stdout io.Writer) error {
	privateKey, err := readPrivateKey(keyFile)
	if err != nil {
		return err
	}
	return writePublicKeyLine(stdout, privateKey.Public().(ed25519.PublicKey))
}

func writePublicKeyLine(stdout io.Writer, publicKey ed25519.PublicKey) error {
	_, err := fmt.Fprintf(stdout, "public key (commit in connect ip_blocker_update.go):\nconst blockerUpdatePublicKeyHex = %q\n", hex.EncodeToString(publicKey))
	return err
}

// Signs the payload and checks the signed file as the apps will: it must parse
// and verify under the key's public half. When the apps trust keys
// (trustedKeys, the production key compiled into connect), the signing key
// must be one of them; a file no app would accept is never written.
func sign(keyFile string, in string, out string, trustedKeys []ed25519.PublicKey, stdout io.Writer) error {
	if keyFile == "" || in == "" || out == "" {
		return errors.New("-key, -in and -out are required")
	}
	privateKey, err := readPrivateKey(keyFile)
	if err != nil {
		return err
	}
	publicKey := privateKey.Public().(ed25519.PublicKey)
	trusted := func(trustedKey ed25519.PublicKey) bool {
		return publicKey.Equal(trustedKey)
	}
	if 0 < len(trustedKeys) && !slices.ContainsFunc(trustedKeys, trusted) {
		return fmt.Errorf("the signing key %s is not a key the apps trust; nothing was signed", hex.EncodeToString(publicKey))
	}
	settings := connect.DefaultBlockerUpdateSettings()
	payload, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	signed, err := connect.SignBlockerUpdate(payload, privateKey)
	if err != nil {
		return err
	}
	update, err := connect.ParseBlockerUpdate(signed, []ed25519.PublicKey{publicKey}, settings.MaxFileBytes)
	if err != nil {
		return fmt.Errorf("the signed file does not verify: %w", err)
	}
	tempPath := out + ".tmp"
	if err := os.WriteFile(tempPath, signed, 0o644); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, out); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	_, err = fmt.Fprintf(stdout, "signed blocker update version %d (%d bytes) with key %s\n", update.Version(), len(signed), hex.EncodeToString(publicKey))
	return err
}

// Reads an Ed25519 PKCS#8 PEM key from a file that only its owner can read.
func readPrivateKey(keyFile string) (ed25519.PrivateKey, error) {
	if keyFile == "" {
		return nil, errors.New("-key is required")
	}
	info, err := os.Stat(keyFile)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("the key file %s must be readable by its owner only (chmod 600)", keyFile)
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("the key file %s is not a PKCS#8 PEM private key", keyFile)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("the key file %s does not parse", keyFile)
	}
	privateKey, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("the key file %s is not an Ed25519 key", keyFile)
	}
	return privateKey, nil
}

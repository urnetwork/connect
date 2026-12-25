package connect

// A signature by the client key into an array its caller owns.

import (
	"context"
	"crypto/ed25519"
	"testing"
)

// A signature by the client key and its check, as each peer session's identity
// proof makes them. Sign's signature is a new slice, its caller's output,
// which each caller hands on in what it sends: the operation's one allocation
// (64 B). Signed into an array the caller owns (SignTo), the signature and its
// check allocate nothing. Counted in a process of its own
// (allocationsInFreshProcess). SignTo is found through an interface, so a
// manager that only signs into a new slice fails here rather than at build.
func TestClientKeySignatureIntoTheCallersArrayAllocatesNothing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.SkipClientKeyPublication = true
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	keyManager := client.ClientKeyManager()
	signer, ok := any(keyManager).(interface {
		SignTo(signature *[ed25519.SignatureSize]byte, data []byte)
	})
	if !ok {
		t.Fatal("the client key manager signs only into a new slice: every signature allocates its 64 bytes")
	}
	publicKey := keyManager.PublicKey()
	data := []byte("identity proof exporter material")
	var signature [ed25519.SignatureSize]byte
	signAndVerify := func() {
		signer.SignTo(&signature, data)
		if !VerifyClientKeySignature(publicKey, data, signature[:]) {
			t.Fatal("the signature did not verify")
		}
	}
	signAndVerify()
	if allocations := testing.AllocsPerRun(1000, signAndVerify); allocations != 0 {
		t.Fatalf("a signature and its check allocate %g times, want none", allocations)
	}
}

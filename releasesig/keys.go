package releasesig

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
)

// What every updater built from this code trusts and demands. One constant per
// release; TestBuiltInPolicy holds them, so a change is always on purpose.
//
// Roll-out (design H4, section 4): State0 now, so a missing or bad ML-DSA-87
// signature is only logged. The ML-DSA-87 public keys (a daily key and an
// offline spare) are added once they exist; RequireBothFrom is set in the
// same change, never before, since without a built-in key every release at
// or above it would be refused. A later release moves to State2.

// ReleaseKeys are the public keys our releases are signed with.
var ReleaseKeys = Keys{
	Ed25519: []ed25519.PublicKey{mustEd25519("Qm4V/UTZcuIRMFJuAzDhxf2CK6ycwxF0HFOcFhXBIYQ=")},
	MlDsa87: mustMlDsa87s(),
}

// DefaultPolicy is what updaters demand now.
var DefaultPolicy = Policy{
	State:           State0,
	RequireBothFrom: "",
}

func mustEd25519(encoded string) ed25519.PublicKey {
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize {
		panic("bad built-in ed25519 key")
	}
	return ed25519.PublicKey(key)
}

func mustMlDsa87s(encodeds ...string) []*mldsa.PublicKey {
	var keys []*mldsa.PublicKey
	for _, encoded := range encodeds {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			panic("bad built-in ml-dsa-87 key")
		}
		key, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
		if err != nil {
			panic("bad built-in ml-dsa-87 key")
		}
		keys = append(keys, key)
	}
	return keys
}

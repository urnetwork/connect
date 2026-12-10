package connect

// platform_auth_roots.go — the post-quantum roots the apps pin for the
// platform's servers (PLATFORM-AUTH.md §2): the root, which the issuer signs
// with, and its spare, which the issuer moves to with no app release.
//
// Each is an ML-DSA-87 public key, standard base64, with its key id
// (protocol.PlatformKeyId) in the comment above it. Both come from the owner's
// key ceremony, and are pinned here in a change of their own, which
// TestPlatformAuthRootsArePinned holds. Until then no root is pinned, and a
// PQ-on client counts every certificate unpinned_root (log mode).

import (
	"encoding/base64"
	"sync"

	"github.com/urnetwork/connect/protocol"
)

// The pinned roots' public keys.
var platformAuthRootPublicKeys = []string{}

var (
	defaultPlatformAuthRootsOnce sync.Once
	defaultPlatformAuthRoots     *protocol.PlatformRoots
	defaultPlatformAuthRootsErr  error
)

// The pinned roots, parsed once.
func DefaultPlatformAuthRoots() (*protocol.PlatformRoots, error) {
	defaultPlatformAuthRootsOnce.Do(func() {
		defaultPlatformAuthRoots, defaultPlatformAuthRootsErr = parsePlatformAuthRoots(platformAuthRootPublicKeys)
	})
	return defaultPlatformAuthRoots, defaultPlatformAuthRootsErr
}

// Parses ML-DSA-87 public keys, standard base64, into roots.
func parsePlatformAuthRoots(encodedPublicKeys []string) (*protocol.PlatformRoots, error) {
	rootKeys := []protocol.PlatformRootKey{}
	for _, encoded := range encodedPublicKeys {
		publicKey, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, err
		}
		rootKeys = append(rootKeys, protocol.PlatformRootKey{
			Kind:      protocol.PlatformKeyKindMlDsa87,
			PublicKey: publicKey,
		})
	}
	return protocol.NewPlatformRoots(rootKeys...)
}

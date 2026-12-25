// Ed25519 public keys that an untrusted party chose: a wallet address, a
// client's identity key, an extender key, a `/verify` key.
//
// crypto/ed25519.Verify checks RFC 8032's cofactorless equation
// [S]B = R + [k]A for any key that decodes. Under one of the eight small-order
// points, [k]A is the identity, or a torsion point that an offline search over
// R matches, so a signature verifies over any message with no private key. For
// the identity key 0x01 0x00..., R = B and S = 1 is enough. No key generator
// yields such a point, so a small-order key is refused before Verify, as
// libsodium does. So is a non-canonical encoding (y >= p), which names a point
// under bytes no generator writes. A mixed-order key (a prime-order point
// plus torsion) still needs its private scalar to sign, and is not refused.
// crypto/ed25519 already refuses a non-canonical S (S >= L).
//
// The checks compare bytes of the encoding, with no curve arithmetic and no
// dependency beyond the standard library, so every module that builds connect
// can call them. Keys pinned in code or operator configuration need none of
// this, but pass it. The functions are pure and safe for concurrent use.
package protocol

import (
	"crypto/ed25519"
	"errors"
)

var (
	ErrEd25519PublicKeySize         = errors.New("ed25519 public key must be 32 bytes")
	ErrEd25519PublicKeyNonCanonical = errors.New("ed25519 public key is not canonically encoded")
	ErrEd25519PublicKeySmallOrder   = errors.New("ed25519 public key has small order")
)

// p = 2^255 - 19, little-endian.
var ed25519FieldPrime = [32]byte{
	0xed, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f,
}

// The y coordinates of the eight small-order points, little-endian with the
// sign bit clear. Each order-8 y and y = 0 carry two points (x and -x); y = 1
// (the identity) and y = p - 1 (order 2) carry one, at x = 0.
var ed25519SmallOrderYs = [][32]byte{
	// 0, order 4
	{},
	// 1, order 1
	{0x01},
	// p - 1, order 2
	{
		0xec, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f,
	},
	// order 8
	{
		0x26, 0xe8, 0x95, 0x8f, 0xc2, 0xb2, 0x27, 0xb0,
		0x45, 0xc3, 0xf4, 0x89, 0xf2, 0xef, 0x98, 0xf0,
		0xd5, 0xdf, 0xac, 0x05, 0xd3, 0xc6, 0x33, 0x39,
		0xb1, 0x38, 0x02, 0x88, 0x6d, 0x53, 0xfc, 0x05,
	},
	// p minus the one above, order 8
	{
		0xc7, 0x17, 0x6a, 0x70, 0x3d, 0x4d, 0xd8, 0x4f,
		0xba, 0x3c, 0x0b, 0x76, 0x0d, 0x10, 0x67, 0x0f,
		0x2a, 0x20, 0x53, 0xfa, 0x2c, 0x39, 0xcc, 0xc6,
		0x4e, 0xc7, 0xfd, 0x77, 0x92, 0xac, 0x03, 0x7a,
	},
}

// Refuses a key of the wrong width, a non-canonical encoding and a
// small-order point. A key that is not on the curve passes: Verify refuses
// every signature under it.
func CheckEd25519PublicKey(publicKey []byte) error {
	if len(publicKey) != ed25519.PublicKeySize {
		return ErrEd25519PublicKeySize
	}
	var y [32]byte
	copy(y[:], publicKey)
	y[31] &= 0x7f
	// y < p, compared from the most significant byte
	canonical := false
	for i := len(y) - 1; 0 <= i; i -= 1 {
		if y[i] != ed25519FieldPrime[i] {
			canonical = y[i] < ed25519FieldPrime[i]
			break
		}
	}
	if !canonical {
		return ErrEd25519PublicKeyNonCanonical
	}
	// the sign bit does not matter: it picks x or -x, and both points of a
	// small-order y have small order (x = 0 with the sign bit set is caught here)
	for _, smallOrderY := range ed25519SmallOrderYs {
		if y == smallOrderY {
			return ErrEd25519PublicKeySmallOrder
		}
	}
	return nil
}

// ed25519.Verify for a key an untrusted party chose: false for any key
// CheckEd25519PublicKey refuses, and for a signature of the wrong width,
// rather than a panic.
func VerifyEd25519(publicKey []byte, message []byte, signature []byte) bool {
	if CheckEd25519PublicKey(publicKey) != nil || len(signature) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(publicKey), message, signature)
}

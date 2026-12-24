package protocol

// The key check of ed25519_public_key.go against crypto/ecdh. The birational
// map u = (1 + y) / (1 - y) of RFC 7748 4.1 takes an edwards25519 point to
// curve25519, and x25519 multiplies by a scalar that is a multiple of 8, so its
// shared secret is zero, which crypto/ecdh refuses, exactly when the point has
// small order. An encoding is canonical when its y, read by math/big, is below
// the field prime.

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"errors"
	"math/big"
	"slices"
	"testing"
)

var vettedEd25519P = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))

func vettedReversed(b []byte) []byte {
	reversed := slices.Clone(b)
	slices.Reverse(reversed)
	return reversed
}

// The y of an encoding, with the sign bit cleared.
func vettedEd25519Y(publicKey []byte) *big.Int {
	bigEndian := vettedReversed(publicKey)
	bigEndian[0] &= 0x7f
	return new(big.Int).SetBytes(bigEndian)
}

// Whether crypto/ecdh finds small order in the point of y. The inverse of zero
// is zero, as x25519 takes it, so the identity (y = 1) maps to u = 0.
func vettedEd25519SmallOrder(t testing.TB, privateKey *ecdh.PrivateKey, y *big.Int) bool {
	t.Helper()
	numerator := new(big.Int).Add(big.NewInt(1), y)
	denominator := new(big.Int).Sub(big.NewInt(1), y)
	denominator.Mod(denominator, vettedEd25519P)
	u := new(big.Int)
	if denominator.Sign() != 0 {
		u.Mul(numerator, new(big.Int).ModInverse(denominator, vettedEd25519P))
		u.Mod(u, vettedEd25519P)
	}
	remotePublicKey, err := ecdh.X25519().NewPublicKey(vettedReversed(u.FillBytes(make([]byte, 32))))
	if err != nil {
		t.Fatal(err)
	}
	_, err = privateKey.ECDH(remotePublicKey)
	return err != nil
}

func TestEd25519PublicKeyCheckMatchesVettedCurve(t *testing.T) {
	parityRand := newVettedParityRand(t)
	privateKey, err := ecdh.X25519().NewPrivateKey(parityRand.bytes(32))
	if err != nil {
		t.Fatal(err)
	}
	errCounts := map[error]int{}
	check := func(description string, publicKey []byte) {
		t.Helper()
		y := vettedEd25519Y(publicKey)
		var want error
		if 0 <= y.Cmp(vettedEd25519P) {
			want = ErrEd25519PublicKeyNonCanonical
		} else if vettedEd25519SmallOrder(t, privateKey, y) {
			want = ErrEd25519PublicKeySmallOrder
		}
		if err := CheckEd25519PublicKey(publicKey); !errors.Is(err, want) {
			t.Fatalf("%s %x: %v, want %v", description, publicKey, err, want)
		}
		errCounts[want] += 1
	}
	checkBothSigns := func(description string, y *big.Int) {
		t.Helper()
		publicKey := vettedReversed(y.FillBytes(make([]byte, 32)))
		check(description, publicKey)
		publicKey[31] |= 0x80
		check(description, publicKey)
	}

	// the y below 2^255 at the edges of the field, and around each small order
	// y that x25519's low order points map back to, y = (u - 1) / (u + 1); the
	// points are as remembered, checked against crypto/ecdh, which refuses each
	for i := range int64(1500) {
		checkBothSigns("a small y", big.NewInt(i))
		checkBothSigns("a y below the prime", new(big.Int).Sub(vettedEd25519P, big.NewInt(1+i)))
	}
	for i := range int64(19) {
		checkBothSigns("a y from the prime on", new(big.Int).Add(vettedEd25519P, big.NewInt(i)))
	}
	smallOrderYCount := 0
	for _, uHex := range []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"0100000000000000000000000000000000000000000000000000000000000000",
		"e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800",
		"5f9c95bca3508c24b1d0b1559c83ef5b04445cc4581c8e86d8224eddd09f1157",
	} {
		u := new(big.Int).SetBytes(vettedReversed(vettedHex(t, uHex)))
		inverse := new(big.Int).ModInverse(new(big.Int).Add(u, big.NewInt(1)), vettedEd25519P)
		y := new(big.Int).Mul(new(big.Int).Sub(u, big.NewInt(1)), inverse)
		y.Mod(y, vettedEd25519P)
		if !vettedEd25519SmallOrder(t, privateKey, y) {
			t.Fatalf("crypto/ecdh takes the low order point %s", uHex)
		}
		smallOrderYCount += 1
		checkBothSigns("a small order y", y)
		for offset := range int64(50) {
			checkBothSigns("a y beside a small order one", new(big.Int).Mod(new(big.Int).Add(y, big.NewInt(1+offset)), vettedEd25519P))
			checkBothSigns("a y beside a small order one", new(big.Int).Mod(new(big.Int).Sub(y, big.NewInt(1+offset)), vettedEd25519P))
		}
		smallOrderKey := vettedReversed(y.FillBytes(make([]byte, 32)))
		for bitIndex := range 8 * 32 {
			changed := slices.Clone(smallOrderKey)
			changed[bitIndex/8] ^= 1 << (bitIndex % 8)
			check("a small order key with a changed bit", changed)
		}
	}
	for range 3000 {
		check("random bytes", parityRand.bytes(32))
		check("a generated key", ed25519.NewKeyFromSeed(parityRand.bytes(32))[32:])
	}
	// both sign bits of the five small order y, and of the 19 y from the prime on
	if smallOrderYCount != 4 || errCounts[ErrEd25519PublicKeySmallOrder] < 10 || errCounts[ErrEd25519PublicKeyNonCanonical] < 38 || errCounts[nil] < 10000 {
		t.Fatalf("%v verdicts do not exercise the check", errCounts)
	}
	for byteCount := range 70 {
		if err := CheckEd25519PublicKey(make([]byte, byteCount)); errors.Is(err, ErrEd25519PublicKeySize) != (byteCount != 32) {
			t.Fatalf("a %d-byte key: %v", byteCount, err)
		}
	}
}

// VerifyEd25519 is crypto/ed25519.Verify, but for the keys the reference finds
// non-canonical or of small order, and for widths crypto/ed25519 panics on.
func TestVerifyEd25519MatchesVettedVerify(t *testing.T) {
	parityRand := newVettedParityRand(t)
	privateX25519Key, err := ecdh.X25519().NewPrivateKey(parityRand.bytes(32))
	if err != nil {
		t.Fatal(err)
	}
	// with no private key: R is the base point and S is 1, which crypto/ed25519
	// takes under the identity over any message
	base := append([]byte{0x58}, bytes.Repeat([]byte{0x66}, 31)...)
	one := append([]byte{1}, make([]byte, 31)...)
	// the group order, as remembered, checked against crypto/ed25519: one less
	// is the scalar of the negated base point
	groupOrder := new(big.Int).SetBytes(vettedReversed(vettedHex(t, "edd3f55c1a631258d69cf7a2def9de1400000000000000000000000000000010")))
	negatedBase := slices.Clone(base)
	negatedBase[31] |= 0x80
	greatestScalar := vettedReversed(new(big.Int).Sub(groupOrder, big.NewInt(1)).FillBytes(make([]byte, 32)))
	if !ed25519.Verify(one, nil, slices.Concat(negatedBase, greatestScalar)) {
		t.Fatal("crypto/ed25519 has another group order")
	}
	verifiedCount, weakCount := 0, 0
	check := func(publicKey []byte, message []byte, signature []byte) bool {
		t.Helper()
		want := ed25519.Verify(publicKey, message, signature)
		y := vettedEd25519Y(publicKey)
		if 0 <= y.Cmp(vettedEd25519P) || vettedEd25519SmallOrder(t, privateX25519Key, y) {
			if want {
				weakCount += 1
			}
			want = false
		}
		if got := VerifyEd25519(publicKey, message, signature); got != want {
			t.Fatalf("key %x message %x signature %x: verifies %t, want %t", publicKey, message, signature, got, want)
		}
		if want {
			verifiedCount += 1
		}
		return want
	}
	for range 400 {
		privateKey := ed25519.NewKeyFromSeed(parityRand.bytes(32))
		publicKey := []byte(privateKey[32:])
		message := parityRand.bytes(parityRand.IntN(300))
		signature := ed25519.Sign(privateKey, message)
		if !check(publicKey, message, signature) {
			t.Fatal("a signature of crypto/ed25519 is refused")
		}
		check(parityRand.flipBit(publicKey), message, signature)
		check(publicKey, append(slices.Clone(message), 0), signature)
		check(publicKey, message, parityRand.flipBit(signature))
		check(publicKey, message, parityRand.bytes(64))
		// S plus the group order, which names the same scalar
		s := new(big.Int).SetBytes(vettedReversed(signature[32:]))
		s.Add(s, groupOrder)
		if check(publicKey, message, slices.Concat(signature[:32], vettedReversed(s.FillBytes(make([]byte, 32))))) {
			t.Fatal("a signature verifies with S plus the group order")
		}
		for _, byteCount := range []int{0, 31, 33} {
			if VerifyEd25519(make([]byte, byteCount), message, signature) {
				t.Fatalf("a %d-byte key verifies", byteCount)
			}
		}
		for _, byteCount := range []int{0, 63, 65} {
			if VerifyEd25519(publicKey, message, append(slices.Clone(signature), 0)[:byteCount]) {
				t.Fatalf("a %d-byte signature verifies", byteCount)
			}
		}

		// the identity, and its other encodings
		for _, identity := range [][]byte{
			one,
			append(slices.Clone(one[:31]), 0x80),
			// y = p + 1, the same point
			append([]byte{0xee}, append(bytes.Repeat([]byte{0xff}, 30), 0x7f)...),
		} {
			check(identity, message, slices.Concat(base, one))
		}
	}
	if weakCount < 1000 || verifiedCount < 400 {
		t.Fatalf("%d forgeries and %d signatures do not exercise the check", weakCount, verifiedCount)
	}

	// the second test of RFC 8032 7.1, values as remembered, checked against
	// crypto/ed25519
	publicKey := vettedHex(t, "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c")
	signature := vettedHex(t, "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00")
	if !check(publicKey, []byte{0x72}, signature) {
		t.Fatal("the published signature is refused")
	}
}

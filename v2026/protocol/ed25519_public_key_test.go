package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
	"slices"
	"testing"
)

// An independent model of edwards25519 in math/big, so the small-order table
// is derived here rather than trusted: the torsion subgroup is [L]Q for a
// point Q off the prime-order subgroup. Affine coordinates; the twisted
// Edwards addition law is complete on this curve.

type ed25519TestPoint struct {
	x *big.Int
	y *big.Int
}

var (
	ed25519TestP = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	ed25519TestL = func() *big.Int {
		l, _ := new(big.Int).SetString("27742317777372353535851937790883648493", 10)
		return l.Add(l, new(big.Int).Lsh(big.NewInt(1), 252))
	}()
	ed25519TestD = func() *big.Int {
		d := new(big.Int).ModInverse(big.NewInt(121666), ed25519TestP)
		d.Mul(d, big.NewInt(-121665))
		return d.Mod(d, ed25519TestP)
	}()
	ed25519TestSqrtMinusOne = new(big.Int).Exp(
		big.NewInt(2),
		new(big.Int).Rsh(new(big.Int).Sub(ed25519TestP, big.NewInt(1)), 2),
		ed25519TestP,
	)
	ed25519TestIdentity = ed25519TestPoint{x: big.NewInt(0), y: big.NewInt(1)}
	// the base point, as RFC 8032 encodes it
	ed25519TestBaseEncoding = append([]byte{0x58}, bytes.Repeat([]byte{0x66}, 31)...)
)

func ed25519TestMod(v *big.Int) *big.Int {
	return v.Mod(v, ed25519TestP)
}

func ed25519TestAdd(a ed25519TestPoint, b ed25519TestPoint) ed25519TestPoint {
	p := ed25519TestP
	x1y2 := new(big.Int).Mul(a.x, b.y)
	y1x2 := new(big.Int).Mul(a.y, b.x)
	x1x2 := new(big.Int).Mul(a.x, b.x)
	y1y2 := new(big.Int).Mul(a.y, b.y)
	dxxyy := ed25519TestMod(new(big.Int).Mul(ed25519TestD, ed25519TestMod(new(big.Int).Mul(x1x2, y1y2))))
	xDenominator := new(big.Int).ModInverse(ed25519TestMod(new(big.Int).Add(big.NewInt(1), dxxyy)), p)
	yDenominator := new(big.Int).ModInverse(ed25519TestMod(new(big.Int).Sub(big.NewInt(1), dxxyy)), p)
	return ed25519TestPoint{
		x: ed25519TestMod(new(big.Int).Mul(new(big.Int).Add(x1y2, y1x2), xDenominator)),
		y: ed25519TestMod(new(big.Int).Mul(new(big.Int).Add(y1y2, x1x2), yDenominator)),
	}
}

func ed25519TestMultiply(k *big.Int, a ed25519TestPoint) ed25519TestPoint {
	result := ed25519TestIdentity
	for i := k.BitLen() - 1; 0 <= i; i -= 1 {
		result = ed25519TestAdd(result, result)
		if k.Bit(i) == 1 {
			result = ed25519TestAdd(result, a)
		}
	}
	return result
}

func ed25519TestEqual(a ed25519TestPoint, b ed25519TestPoint) bool {
	return a.x.Cmp(b.x) == 0 && a.y.Cmp(b.y) == 0
}

// Decodes as crypto/ed25519 does: y is reduced mod p, and x = 0 with the sign
// bit set is accepted.
func ed25519TestDecode(encoding []byte) (ed25519TestPoint, bool) {
	littleEndian := slices.Clone(encoding)
	sign := uint(littleEndian[31] >> 7)
	littleEndian[31] &= 0x7f
	slices.Reverse(littleEndian)
	y := ed25519TestMod(new(big.Int).SetBytes(littleEndian))
	ySquared := ed25519TestMod(new(big.Int).Mul(y, y))
	u := ed25519TestMod(new(big.Int).Sub(ySquared, big.NewInt(1)))
	v := ed25519TestMod(new(big.Int).Add(new(big.Int).Mul(ed25519TestD, ySquared), big.NewInt(1)))
	xSquared := ed25519TestMod(new(big.Int).Mul(u, new(big.Int).ModInverse(v, ed25519TestP)))
	exponent := new(big.Int).Rsh(new(big.Int).Add(ed25519TestP, big.NewInt(3)), 3)
	x := new(big.Int).Exp(xSquared, exponent, ed25519TestP)
	if ed25519TestMod(new(big.Int).Mul(x, x)).Cmp(xSquared) != 0 {
		x = ed25519TestMod(x.Mul(x, ed25519TestSqrtMinusOne))
	}
	if ed25519TestMod(new(big.Int).Mul(x, x)).Cmp(xSquared) != 0 {
		return ed25519TestPoint{}, false
	}
	if x.Bit(0) != sign {
		x = ed25519TestMod(x.Neg(x))
	}
	return ed25519TestPoint{x: x, y: y}, true
}

func ed25519TestEncode(a ed25519TestPoint) []byte {
	encoding := a.y.FillBytes(make([]byte, 32))
	slices.Reverse(encoding)
	encoding[31] |= byte(a.x.Bit(0) << 7)
	return encoding
}

// The 32-byte little-endian encoding of y with the given sign bit, for any y
// below 2^255 (also y >= p).
func ed25519TestEncodingOfY(y *big.Int, sign byte) []byte {
	encoding := y.FillBytes(make([]byte, 32))
	slices.Reverse(encoding)
	encoding[31] |= sign << 7
	return encoding
}

func ed25519TestBase(t *testing.T) ed25519TestPoint {
	base, ok := ed25519TestDecode(ed25519TestBaseEncoding)
	if !ok {
		t.Fatalf("the base point does not decode")
	}
	return base
}

// The eight points of the torsion subgroup.
func ed25519TestTorsion(t *testing.T) []ed25519TestPoint {
	for y := int64(2); y < 1000; y += 1 {
		q, ok := ed25519TestDecode(ed25519TestEncodingOfY(big.NewInt(y), 0))
		if !ok {
			continue
		}
		generator := ed25519TestMultiply(ed25519TestL, q)
		if ed25519TestEqual(ed25519TestMultiply(big.NewInt(4), generator), ed25519TestIdentity) {
			continue
		}
		torsion := []ed25519TestPoint{}
		for i := int64(0); i < 8; i += 1 {
			torsion = append(torsion, ed25519TestMultiply(big.NewInt(i), generator))
		}
		if !ed25519TestEqual(ed25519TestMultiply(big.NewInt(8), generator), ed25519TestIdentity) {
			t.Fatalf("[8][L]Q is not the identity")
		}
		return torsion
	}
	t.Fatalf("no point of order 8 found")
	return nil
}

// Every encoding crypto/ed25519 decodes to a small-order point: the eight
// canonical ones, x = 0 with the sign bit set, and y >= p.
func ed25519TestSmallOrderEncodings(t *testing.T) [][]byte {
	candidates := [][]byte{}
	for _, point := range ed25519TestTorsion(t) {
		encoding := ed25519TestEncode(point)
		flipped := slices.Clone(encoding)
		flipped[31] ^= 0x80
		candidates = append(candidates, encoding, flipped)
	}
	for i := int64(0); i < 19; i += 1 {
		y := new(big.Int).Add(ed25519TestP, big.NewInt(i))
		candidates = append(candidates, ed25519TestEncodingOfY(y, 0), ed25519TestEncodingOfY(y, 1))
	}
	seen := map[[32]byte]bool{}
	encodings := [][]byte{}
	for _, candidate := range candidates {
		point, ok := ed25519TestDecode(candidate)
		if !ok || !ed25519TestEqual(ed25519TestMultiply(big.NewInt(8), point), ed25519TestIdentity) {
			continue
		}
		if seen[[32]byte(candidate)] {
			continue
		}
		seen[[32]byte(candidate)] = true
		encodings = append(encodings, candidate)
	}
	return encodings
}

// A signature that crypto/ed25519.Verify accepts under a small-order key with
// no private key: R = [S]B for the first S whose challenge k makes [k]A
// vanish, found by trying S = 1, 2, ... (about 8 tries for an order-8 key; S = 1
// for the identity).
func ed25519TestForge(t *testing.T, publicKey []byte, message []byte) []byte {
	base := ed25519TestBase(t)
	r := ed25519TestIdentity
	for s := uint64(1); s <= 512; s += 1 {
		r = ed25519TestAdd(r, base)
		signature := append(ed25519TestEncode(r), make([]byte, 32)...)
		binary.LittleEndian.PutUint64(signature[32:], s)
		if ed25519.Verify(ed25519.PublicKey(publicKey), message, signature) {
			return signature
		}
	}
	t.Fatalf("no forged signature found under %x", publicKey)
	return nil
}

// The report's vector: the identity key, R = B, S = 1, over any message.
func TestEd25519IdentityKeyForgedSignatureIsRefused(t *testing.T) {
	publicKey := append([]byte{0x01}, make([]byte, 31)...)
	signature := append(slices.Clone(ed25519TestBaseEncoding), append([]byte{0x01}, make([]byte, 31)...)...)
	for _, message := range [][]byte{[]byte("synthetic challenge one"), []byte("synthetic challenge two"), {}} {
		if !ed25519.Verify(ed25519.PublicKey(publicKey), message, signature) {
			t.Fatalf("crypto/ed25519 no longer accepts the identity-key forgery; revisit the doc comment")
		}
		if VerifyEd25519(publicKey, message, signature) {
			t.Fatalf("the identity-key forgery verifies over %q", message)
		}
	}
	if err := CheckEd25519PublicKey(publicKey); !errors.Is(err, ErrEd25519PublicKeySmallOrder) {
		t.Fatalf("identity key: %v, expected %v", err, ErrEd25519PublicKeySmallOrder)
	}
}

// Every encoding of every small-order point carries a forgery crypto/ed25519
// accepts, and none passes the check.
func TestEd25519SmallOrderKeysForgedSignaturesAreRefused(t *testing.T) {
	message := []byte("synthetic wallet challenge 2001:db8::1")
	encodings := ed25519TestSmallOrderEncodings(t)
	// 8 canonical, 2 with x = 0 and the sign bit set, 4 with y >= p (y = p and
	// p + 1, each with both sign bits)
	if len(encodings) != 14 {
		t.Fatalf("%d small-order encodings, expected 14", len(encodings))
	}
	for _, publicKey := range encodings {
		signature := ed25519TestForge(t, publicKey, message)
		if VerifyEd25519(publicKey, message, signature) {
			t.Errorf("forged signature under small-order key %x verifies", publicKey)
		}
		if CheckEd25519PublicKey(publicKey) == nil {
			t.Errorf("small-order key %x passes the check", publicKey)
		}
	}
}

// The table of small-order y coordinates is exactly the torsion subgroup's.
func TestEd25519SmallOrderTableMatchesTheTorsionSubgroup(t *testing.T) {
	derived := map[[32]byte]bool{}
	for _, point := range ed25519TestTorsion(t) {
		y := [32]byte(ed25519TestEncode(point))
		y[31] &= 0x7f
		derived[y] = true
	}
	table := map[[32]byte]bool{}
	for _, y := range ed25519SmallOrderYs {
		table[y] = true
	}
	if len(derived) != 5 || len(table) != 5 {
		t.Fatalf("%d derived and %d tabled small-order y, expected 5 each", len(derived), len(table))
	}
	for y := range derived {
		if !table[y] {
			t.Errorf("small-order y %x is missing from the table", y)
		}
	}
}

// Every y >= p is refused with either sign bit.
func TestEd25519NonCanonicalKeysAreRefused(t *testing.T) {
	for i := int64(0); i < 19; i += 1 {
		y := new(big.Int).Add(ed25519TestP, big.NewInt(i))
		for _, sign := range []byte{0, 1} {
			publicKey := ed25519TestEncodingOfY(y, sign)
			if err := CheckEd25519PublicKey(publicKey); !errors.Is(err, ErrEd25519PublicKeyNonCanonical) {
				t.Errorf("key %x: %v, expected %v", publicKey, err, ErrEd25519PublicKeyNonCanonical)
			}
		}
	}
	for _, publicKey := range [][]byte{nil, make([]byte, 31), make([]byte, 33)} {
		if err := CheckEd25519PublicKey(publicKey); !errors.Is(err, ErrEd25519PublicKeySize) {
			t.Errorf("%d-byte key: %v, expected %v", len(publicKey), err, ErrEd25519PublicKeySize)
		}
		if VerifyEd25519(publicKey, nil, make([]byte, ed25519.SignatureSize)) {
			t.Errorf("%d-byte key verifies", len(publicKey))
		}
	}
}

// Generated keys pass and verify, and so do mixed-order keys (generated key
// plus an order-8 point), which still need the private scalar to sign.
func TestEd25519GeneratedKeysVerify(t *testing.T) {
	torsion := ed25519TestTorsion(t)
	message := []byte("synthetic message")
	for i := 0; i < 64; i += 1 {
		seed := sha256.Sum256(binary.BigEndian.AppendUint64([]byte("synthetic ed25519 seed "), uint64(i)))
		privateKey := ed25519.NewKeyFromSeed(seed[:])
		publicKey := []byte(privateKey.Public().(ed25519.PublicKey))
		if err := CheckEd25519PublicKey(publicKey); err != nil {
			t.Fatalf("generated key %x: %v", publicKey, err)
		}
		if !VerifyEd25519(publicKey, message, ed25519.Sign(privateKey, message)) {
			t.Fatalf("generated key %x does not verify its signature", publicKey)
		}
		point, ok := ed25519TestDecode(publicKey)
		if !ok {
			t.Fatalf("generated key %x does not decode", publicKey)
		}
		mixed := ed25519TestEncode(ed25519TestAdd(point, torsion[1+i%7]))
		if err := CheckEd25519PublicKey(mixed); err != nil {
			t.Fatalf("mixed-order key %x: %v", mixed, err)
		}
	}
}

// crypto/ed25519 refuses S + L, so the helper needs no S check of its own.
func TestEd25519NonCanonicalScalarIsRefused(t *testing.T) {
	seed := sha256.Sum256([]byte("synthetic ed25519 scalar seed"))
	privateKey := ed25519.NewKeyFromSeed(seed[:])
	publicKey := []byte(privateKey.Public().(ed25519.PublicKey))
	message := []byte("synthetic message")
	signature := ed25519.Sign(privateKey, message)
	littleEndian := slices.Clone(signature[32:])
	slices.Reverse(littleEndian)
	s := new(big.Int).Add(new(big.Int).SetBytes(littleEndian), ed25519TestL)
	malleated := append(slices.Clone(signature[:32]), ed25519TestEncodingOfY(s, 0)...)
	if !VerifyEd25519(publicKey, message, signature) {
		t.Fatalf("the canonical signature does not verify")
	}
	if ed25519.Verify(ed25519.PublicKey(publicKey), message, malleated) || VerifyEd25519(publicKey, message, malleated) {
		t.Fatalf("S + L verifies")
	}
}

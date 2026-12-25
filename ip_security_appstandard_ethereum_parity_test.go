package connect

// The invariants of the Ethereum detectors
// (ip_security_appstandard_ethereum.go) against decred's
// secp256k1.ParsePubKey and the curve equation in math/big, a fresh
// golang.org/x/crypto/sha3 Keccak per hash, and an rlp list header read here
// from its definition, with a packet and a key of EIP-8.

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"slices"
	"sync"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/sha3"
)

// The field prime and the group order, then the base point, values as
// remembered, checked against decred's secp256k1.S256.
var (
	vettedSecp256k1P, _ = new(big.Int).SetString("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f", 16)
	vettedSecp256k1N, _ = new(big.Int).SetString("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141", 16)
)

const vettedSecp256k1BasePoint = "0479be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" +
	"483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8"

// y^2 = x^3 + 7 mod p, for coordinates below p.
func vettedSecp256k1OnCurve(x *big.Int, y *big.Int) bool {
	if 0 <= x.Cmp(vettedSecp256k1P) || 0 <= y.Cmp(vettedSecp256k1P) {
		return false
	}
	left := new(big.Int).Mul(y, y)
	right := new(big.Int).Exp(x, big.NewInt(3), vettedSecp256k1P)
	right.Add(right, big.NewInt(7))
	difference := new(big.Int).Sub(left, right)
	return difference.Mod(difference, vettedSecp256k1P).Sign() == 0
}

func TestSecp256k1PointCheckMatchesDecred(t *testing.T) {
	parityRand := newVettedParityRand(t)
	validCount, invalidCount := 0, 0
	check := func(description string, b []byte) bool {
		t.Helper()
		got := isSecp256k1UncompressedPoint(b)
		_, err := secp256k1.ParsePubKey(b)
		// decred also reads compressed keys and the hybrid form of 65 bytes
		want := err == nil && len(b) == 65 && b[0] == 0x04
		if got != want {
			t.Fatalf("%s %x: a point %t, decred says %t (%v)", description, b, got, want, err)
		}
		if len(b) == 65 && b[0] == 0x04 {
			if onCurve := vettedSecp256k1OnCurve(new(big.Int).SetBytes(b[1:33]), new(big.Int).SetBytes(b[33:])); got != onCurve {
				t.Fatalf("%s %x: a point %t, the curve equation says %t", description, b, got, onCurve)
			}
		}
		if got {
			validCount += 1
		} else {
			invalidCount += 1
		}
		return got
	}
	encode := func(x *big.Int, y *big.Int) []byte {
		b := make([]byte, 65)
		b[0] = 0x04
		x.FillBytes(b[1:33])
		y.FillBytes(b[33:])
		return b
	}

	curve := secp256k1.S256()
	if curve.P.Cmp(vettedSecp256k1P) != 0 || curve.N.Cmp(vettedSecp256k1N) != 0 || !bytes.Equal(encode(curve.Gx, curve.Gy), vettedHex(t, vettedSecp256k1BasePoint)) {
		t.Fatal("decred's curve has other parameters")
	}
	if !check("the base point", vettedHex(t, vettedSecp256k1BasePoint)) {
		t.Fatal("the base point is refused")
	}
	points := [][]byte{}
	scalars := []*big.Int{
		big.NewInt(1), big.NewInt(2), big.NewInt(3), big.NewInt(7),
		new(big.Int).Sub(vettedSecp256k1N, big.NewInt(1)),
		new(big.Int).Sub(vettedSecp256k1N, big.NewInt(2)),
		new(big.Int).Rsh(vettedSecp256k1N, 1),
	}
	for range 1500 {
		scalars = append(scalars, new(big.Int).SetBytes(parityRand.bytes(32)))
	}
	for _, scalar := range scalars {
		point := secp256k1.PrivKeyFromBytes(scalar.FillBytes(make([]byte, 32))).PubKey()
		b := point.SerializeUncompressed()
		points = append(points, b)
		if !check("a multiple of the base point", b) {
			t.Fatalf("a valid point is refused: %x", b)
		}
		x, y := new(big.Int).SetBytes(b[1:33]), new(big.Int).SetBytes(b[33:])
		check("the negated point", encode(x, new(big.Int).Sub(vettedSecp256k1P, y)))
		check("a changed bit", parityRand.flipBit(b))
		check("swapped coordinates", encode(y, x))
		check("a compressed point", point.SerializeCompressed())
		for _, format := range []byte{0x00, 0x02, 0x03, 0x05, 0x06, 0x07, 0xff} {
			other := slices.Clone(b)
			other[0] = format
			check("another format", other)
		}
		check("a truncated point", b[:parityRand.IntN(65)])
		check("a longer point", append(slices.Clone(b), 0))
		check("random coordinates", append([]byte{0x04}, parityRand.bytes(64)...))
	}

	// a coordinate at or past p names a point again below it: p + x fits 32
	// bytes for x up to 2^32 + 976
	aliasCount := 0
	maxAlias := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), vettedSecp256k1P)
	for i := range int64(400) {
		x := big.NewInt(i)
		if i%2 == 1 {
			x = new(big.Int).Sub(maxAlias, big.NewInt(i))
		}
		ySquared := new(big.Int).Exp(x, big.NewInt(3), vettedSecp256k1P)
		ySquared.Add(ySquared, big.NewInt(7))
		y := new(big.Int).ModSqrt(ySquared, vettedSecp256k1P)
		if y == nil {
			check("an x with no y", encode(x, big.NewInt(1)))
			continue
		}
		if !check("a small x", encode(x, y)) {
			t.Fatalf("the point at x = %d is refused", x)
		}
		if check("x + p", encode(new(big.Int).Add(x, vettedSecp256k1P), y)) {
			t.Fatalf("x = p + %d is a point", x)
		}
		aliasCount += 1
	}
	for _, coordinate := range []*big.Int{
		big.NewInt(0), big.NewInt(1), big.NewInt(7),
		new(big.Int).Sub(vettedSecp256k1P, big.NewInt(1)), vettedSecp256k1P, new(big.Int).Add(vettedSecp256k1P, big.NewInt(1)),
		new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)),
	} {
		for _, b := range points[:4] {
			x, y := new(big.Int).SetBytes(b[1:33]), new(big.Int).SetBytes(b[33:])
			check("an edge x", encode(coordinate, y))
			check("an edge y", encode(x, coordinate))
		}
		check("edge coordinates", encode(coordinate, coordinate))
	}
	for byteCount := range 130 {
		check("zeros", make([]byte, byteCount))
		check("fours", bytes.Repeat([]byte{0x04}, byteCount))
	}
	if aliasCount < 100 || validCount < 3000 || invalidCount < 10000 {
		t.Fatalf("%d aliases, %d points and %d others do not exercise the check", aliasCount, validCount, invalidCount)
	}
}

// The pooled Keccak answers as a new one does, at every length around its
// 136-byte block, whatever it hashed before and from many goroutines at once.
func TestPooledKeccakMatchesVettedKeccak(t *testing.T) {
	parityRand := newVettedParityRand(t)
	// values as remembered, checked against x/crypto/sha3
	for _, vector := range []struct {
		data string
		sum  string
	}{
		{data: "", sum: "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470"},
		{data: "abc", sum: "4e03657aea45a94fc7d47ba826c8d667c0d1e6e33a64a036ec44f58fa12d6c45"},
	} {
		hash := sha3.NewLegacyKeccak256()
		hash.Write([]byte(vector.data))
		if !bytes.Equal(hash.Sum(nil), vettedHex(t, vector.sum)) {
			t.Fatalf("x/crypto/sha3 hashes %q to another sum", vector.data)
		}
		if !legacyKeccak256Equals([]byte(vector.data), vettedHex(t, vector.sum)) {
			t.Fatalf("the hash of %q differs", vector.data)
		}
	}
	type keccakCase struct {
		data       []byte
		sum        []byte
		changedSum []byte
		// sha3-256 of the same data, which pads differently
		sha3Sum [32]byte
	}
	cases := []*keccakCase{}
	for byteCount := range 700 {
		data := parityRand.bytes(byteCount)
		hash := sha3.NewLegacyKeccak256()
		hash.Write(data)
		sum := hash.Sum(nil)
		cases = append(cases, &keccakCase{
			data:       data,
			sum:        sum,
			changedSum: parityRand.flipBit(sum),
			sha3Sum:    sha3.Sum256(data),
		})
	}
	var workers sync.WaitGroup
	for worker := range 8 {
		workers.Go(func() {
			for i := range cases {
				c := cases[(i*(2*worker+1))%len(cases)]
				if !legacyKeccak256Equals(c.data, c.sum) {
					t.Errorf("%d bytes: the vetted hash differs", len(c.data))
				}
				if legacyKeccak256Equals(c.data, c.changedSum) || legacyKeccak256Equals(c.data, c.sha3Sum[:]) ||
					legacyKeccak256Equals(c.data, c.sum[:31]) || legacyKeccak256Equals(c.data, append(slices.Clone(c.sum), 0)) ||
					legacyKeccak256Equals(c.data, nil) {
					t.Errorf("%d bytes: another hash matches", len(c.data))
				}
			}
		})
	}
	workers.Wait()
}

// The encoded length of the rlp list b starts with, its definition as remembered:
// 0xc0 + n for a payload of n <= 55 bytes, else 0xf7 + k and the payload length
// in k big-endian bytes, the fewest that hold it. Only a canonical header of a
// list b holds whole, with a payload under 64 KiB, is read.
func vettedRlpListLength(b []byte) (int, bool) {
	if len(b) == 0 || b[0] < 0xc0 {
		return 0, false
	}
	headerByteCount, payloadByteCount := 1, big.NewInt(int64(b[0])-0xc0)
	if 0xf7 < b[0] {
		headerByteCount += int(b[0]) - 0xf7
		if len(b) < headerByteCount {
			return 0, false
		}
		payloadByteCount.SetBytes(b[1:headerByteCount])
		canonicalHeader := append([]byte{0xf7 + byte(len(payloadByteCount.Bytes()))}, payloadByteCount.Bytes()...)
		if payloadByteCount.Cmp(big.NewInt(55)) <= 0 || !bytes.Equal(b[:headerByteCount], canonicalHeader) ||
			0 <= payloadByteCount.Cmp(big.NewInt(64*1024)) {
			return 0, false
		}
	}
	byteCount := headerByteCount + int(payloadByteCount.Int64())
	return byteCount, byteCount <= len(b)
}

func TestRlpListLengthMatchesTheRlpDefinition(t *testing.T) {
	parityRand := newVettedParityRand(t)
	listCount := 0
	check := func(b []byte) {
		t.Helper()
		got, gotOk := rlpListLength(b)
		want, wantOk := vettedRlpListLength(b)
		if gotOk != wantOk || gotOk && got != want {
			t.Fatalf("%x... of %d bytes: list of %d (%t), want %d (%t)", b[:min(len(b), 10)], len(b), got, gotOk, want, wantOk)
		}
		if gotOk {
			listCount += 1
		}
	}
	check(nil)
	buffer := make([]byte, 70_000)
	for first := range 256 {
		buffer[0] = byte(first)
		for _, second := range []byte{0, 1, 54, 55, 56, 57, 127, 128, 254, 255} {
			buffer[1] = second
			for _, third := range []byte{0, 1, 55, 56, 255} {
				buffer[2] = third
				for _, byteCount := range []int{1, 2, 3, 4, 10, 55, 56, 57, 58, 59, 300, 65_535, 65_537, 65_538, 65_539, len(buffer)} {
					check(buffer[:byteCount])
				}
			}
		}
	}
	// every length a list here can have, whole and one byte short
	for payloadByteCount := range 66_000 {
		var header []byte
		switch {
		case payloadByteCount <= 55:
			header = []byte{0xc0 + byte(payloadByteCount)}
		case payloadByteCount <= 0xff:
			header = []byte{0xf8, byte(payloadByteCount)}
		case payloadByteCount <= 0xffff:
			header = binary.BigEndian.AppendUint16([]byte{0xf9}, uint16(payloadByteCount))
		default:
			header = []byte{0xfa, byte(payloadByteCount >> 16), byte(payloadByteCount >> 8), byte(payloadByteCount)}
		}
		copy(buffer, header)
		check(buffer[:len(header)+payloadByteCount])
		check(buffer[:len(header)+payloadByteCount-min(1, payloadByteCount)])
	}
	for range 20_000 {
		b := parityRand.bytes(1 + parityRand.IntN(400))
		b[0] |= 0xc0
		check(b)
	}
	if listCount < 65_000 {
		t.Fatalf("only %d lists", listCount)
	}
}

// A discovery v4 packet and the ephemeral key of an RLPx auth, EIP-8's test
// vectors as remembered, the packet checked against x/crypto/sha3 by its own
// hash and the key against decred. Each matches, and with any bit changed does
// not.
func TestEthereumDetectorsMatchEip8Vectors(t *testing.T) {
	// its ping with version 4 and additional list elements
	packet := vettedHex(t, "e9614ccfd9fc3e74360018522d30e1419a143407ffcce748de3e22116b7e8dc9"+
		"2ff74788c0b6663aaa3d67d641936511c8f8d6ad8698b820a7cf9e1be7155e9a241f556658c55428ec0563514365799a4be2be5a685a80971ddcfa80cb422cdd01"+
		"01ec04cb847f000001820cfa8215a8d790000000000000000000000000000000018208ae820d058443b9a3550102")
	hash := sha3.NewLegacyKeccak256()
	hash.Write(packet[32:])
	if !bytes.Equal(hash.Sum(nil), packet[:32]) {
		t.Fatal("the packet does not start with its hash")
	}
	if end, ok := ethereumDiscv4Packet(packet); !ok || end != len(packet) {
		t.Fatalf("the packet ends at %d (%t), want %d", end, ok, len(packet))
	}
	for bitIndex := range 8 * len(packet) {
		if _, ok := ethereumDiscv4Packet(vettedFlipBit(packet, bitIndex)); ok {
			t.Fatalf("the packet matches with bit %d changed", bitIndex)
		}
	}

	ephemeralKey := vettedHex(t, "048ca79ad18e4b0659fab4853fe5bc58eb83992980f4c9cc147d2aa31532efd29a"+
		"3d3dc6a3d89eaf913150cfc777ce0ce4af2758bf4810235f6e6ceccfee1acc6b")
	if _, err := secp256k1.ParsePubKey(ephemeralKey); err != nil {
		t.Fatalf("decred refuses the ephemeral key: %v", err)
	}
	auth := append(slices.Clone(ephemeralKey), make([]byte, 307-65)...)
	if end, ok := ethereumRlpxAuth(auth); !ok || end != 65 {
		t.Fatalf("a pre-EIP-8 auth with ephemeral key %s ends at %d (%t)", hex.EncodeToString(ephemeralKey), end, ok)
	}
	sized := slices.Concat(binary.BigEndian.AppendUint16(nil, 400), ephemeralKey, make([]byte, 400-65))
	if end, ok := ethereumRlpxAuth(sized); !ok || end != 67 {
		t.Fatalf("an EIP-8 auth ends at %d (%t)", end, ok)
	}
	for bitIndex := range 8 * 65 {
		if _, ok := ethereumRlpxAuth(vettedFlipBit(auth, bitIndex)); ok {
			t.Fatalf("an auth matches with bit %d of its key changed", bitIndex)
		}
	}
	for bitIndex := range 8 * 67 {
		if _, ok := ethereumRlpxAuth(vettedFlipBit(sized, bitIndex)); ok {
			t.Fatalf("an EIP-8 auth matches with bit %d of its size or key changed", bitIndex)
		}
	}
}

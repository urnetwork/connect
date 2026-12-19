package connect

// Shared by the parity tests (*_parity_test.go). Each compares crypto code of
// this package with a vetted implementation (Go's crypto packages,
// golang.org/x/crypto, quic-go, pion, decred), composed in the test from the
// construction and none of this package's helpers: what one accepts and returns
// the other must too (owner, 2026-12-18: "for any crypto implementation, a full
// parity test with a vetted implementation like go must be included in the unit
// tests").
//
// No outside document was opened for these tests. Where one names an rfc or
// another standard, its layout is as remembered, and the vetted library named
// beside it is what checks it. A published value says where it came from and
// what it was checked against.

import (
	"encoding/binary"
	"encoding/hex"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
)

// Replays the inputs of a run from the seed it logged, a decimal number.
const vettedParitySeedEnv = "CONNECT_PARITY_SEED"

// The random inputs of one parity test.
type vettedParityRand struct {
	*rand.Rand
	source *rand.ChaCha8
}

// Draws a new seed, or takes the one of `vettedParitySeedEnv`, and logs it.
func newVettedParityRand(t testing.TB) *vettedParityRand {
	t.Helper()
	seed := rand.Uint64()
	if value := os.Getenv(vettedParitySeedEnv); value != "" {
		replayedSeed, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			t.Fatalf("%s=%q: %v", vettedParitySeedEnv, value, err)
		}
		seed = replayedSeed
	}
	t.Logf("random inputs from %s=%d", vettedParitySeedEnv, seed)
	var sourceSeed [32]byte
	binary.BigEndian.PutUint64(sourceSeed[:], seed)
	source := rand.NewChaCha8(sourceSeed)
	return &vettedParityRand{
		Rand:   rand.New(source),
		source: source,
	}
}

func (self *vettedParityRand) bytes(byteCount int) []byte {
	b := make([]byte, byteCount)
	self.source.Read(b)
	return b
}

func (self *vettedParityRand) array32() [32]byte {
	return [32]byte(self.bytes(32))
}

func (self *vettedParityRand) id() Id {
	return Id(self.bytes(16))
}

// A copy of b with one random bit changed.
func (self *vettedParityRand) flipBit(b []byte) []byte {
	return vettedFlipBit(b, self.IntN(8*len(b)))
}

func vettedFlipBit(b []byte, bitIndex int) []byte {
	flipped := slices.Clone(b)
	flipped[bitIndex/8] ^= 1 << (bitIndex % 8)
	return flipped
}

func vettedHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

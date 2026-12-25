package protocol

// Shared by the parity tests of this package (*_parity_test.go), which compare
// its checks and signed encodings with Go's crypto packages over bytes composed
// in the test (connect's vetted_parity_test.go). As there, no outside document
// was opened: an rfc named here is as remembered, and the vetted library beside
// it is what checks it.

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

func (self *vettedParityRand) array16() [16]byte {
	return [16]byte(self.bytes(16))
}

func (self *vettedParityRand) array32() [32]byte {
	return [32]byte(self.bytes(32))
}

// A copy of b with one random bit changed.
func (self *vettedParityRand) flipBit(b []byte) []byte {
	flipped := slices.Clone(b)
	bitIndex := self.IntN(8 * len(b))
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

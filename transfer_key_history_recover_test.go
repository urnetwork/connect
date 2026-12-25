// Client-key signer recovery without decred's base point table: the table-free
// recovery must agree with ecdsa.RecoverCompact on every input, and a process
// that only recovers signers must never build the table.
package connect

import (
	"context"
	"encoding/hex"
	"math/big"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

// Names the one test a child process runs; unset in the parent.
const clientKeyRecoveryChildEnv = "CONNECT_CLIENT_KEY_RECOVERY_CHILD"

// Hex wire vectors for the child: digest, signature and signer per line.
const clientKeyRecoveryVectorsEnv = "CONNECT_CLIENT_KEY_RECOVERY_VECTORS"

// One compact-signature input and the category it exercises.
type clientKeyRecoveryVector struct {
	category  string
	signature []byte
	hash      []byte
}

// A fixed private key from the deterministic generator. Zero is skipped: it
// has no public key.
func testClientKeyRecoveryPrivateKey(generator *rand.Rand) *secp256k1.PrivateKey {
	for {
		var raw [32]byte
		for i := range raw {
			raw[i] = byte(generator.Uint32())
		}
		key := secp256k1.PrivKeyFromBytes(raw[:])
		if !key.Key.IsZero() {
			return key
		}
	}
}

func testClientKeyRecoveryBytes(generator *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(generator.Uint32())
	}
	return b
}

func testClientKeyRecoveryScalarBytes(value *big.Int) []byte {
	b := make([]byte, 32)
	value.FillBytes(b)
	return b
}

func testClientKeyRecoveryCompact(code byte, r []byte, s []byte) []byte {
	compact := make([]byte, 0, clientKeySignatureSize)
	compact = append(compact, code)
	compact = append(compact, r...)
	return append(compact, s...)
}

// Fixed-seed vectors over every recovery code, high and low s, scalars at and
// past the group order, x coordinates past the order, points off the curve,
// a recovery at infinity, zero digests, and malformed widths and headers.
func testClientKeyRecoveryVectors(t *testing.T) []clientKeyRecoveryVector {
	t.Helper()
	// Deterministic so that a disagreement names a reproducible input; the
	// differential is only as strong as its coverage, which is asserted below.
	generator := rand.New(rand.NewChaCha8([32]byte{'c', 'l', 'i', 'e', 'n', 't', '-', 'k', 'e', 'y'}))
	n := secp256k1.S256().N
	p := secp256k1.S256().P
	var vectors []clientKeyRecoveryVector
	add := func(category string, signature []byte, hash []byte) {
		vectors = append(vectors, clientKeyRecoveryVector{category: category, signature: signature, hash: hash})
	}
	for range 128 {
		key := testClientKeyRecoveryPrivateKey(generator)
		hash := testClientKeyRecoveryBytes(generator, 32)
		for _, compressed := range []bool{false, true} {
			signature := ecdsa.SignCompact(key, hash, compressed)
			add("signed", signature, hash)
			// Every recovery code, including both overflow codes.
			for code := range byte(4) {
				changed := append([]byte{}, signature...)
				changed[0] = clientKeyRecoveryMagic + code
				if compressed {
					changed[0] += 4
				}
				add("code", changed, hash)
			}
			// The high-s twin with the opposite y parity recovers the same key.
			s := new(big.Int).SetBytes(signature[33:])
			twinCode := clientKeyRecoveryMagic + ((signature[0] - clientKeyRecoveryMagic) ^ 1)
			high := testClientKeyRecoveryCompact(twinCode, signature[1:33], testClientKeyRecoveryScalarBytes(new(big.Int).Sub(n, s)))
			add("high-s", high, hash)
			add("high-s-same-code", testClientKeyRecoveryCompact(signature[0], high[1:33], high[33:]), hash)
			add("other-digest", signature, testClientKeyRecoveryBytes(generator, 32))
		}
		// Arbitrary scalars: about half of all x are on the curve.
		code := clientKeyRecoveryMagic + byte(generator.IntN(8))
		add("random", testClientKeyRecoveryCompact(code, testClientKeyRecoveryBytes(generator, 32), testClientKeyRecoveryBytes(generator, 32)), testClientKeyRecoveryBytes(generator, 32))
	}
	// x = r + n below the prime needs r < p - n, just over 2^128.
	pMinusN := new(big.Int).Sub(p, n)
	for range 64 {
		r := append(make([]byte, 16), testClientKeyRecoveryBytes(generator, 16)...)
		code := clientKeyRecoveryMagic + 2 + byte(generator.IntN(2))
		add("overflow", testClientKeyRecoveryCompact(code, r, testClientKeyRecoveryBytes(generator, 32)), testClientKeyRecoveryBytes(generator, 32))
	}
	// Overflow with r + n at or past the prime.
	add("overflow-past-prime", testClientKeyRecoveryCompact(clientKeyRecoveryMagic+2, testClientKeyRecoveryScalarBytes(pMinusN), testClientKeyRecoveryBytes(generator, 32)), testClientKeyRecoveryBytes(generator, 32))
	add("overflow-past-prime", testClientKeyRecoveryCompact(clientKeyRecoveryMagic+3, testClientKeyRecoveryScalarBytes(new(big.Int).Sub(n, big.NewInt(1))), testClientKeyRecoveryBytes(generator, 32)), testClientKeyRecoveryBytes(generator, 32))
	// The signing point k·G with k = e/s recovers u1·G + u2·R = infinity.
	for range 32 {
		e := new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 32))
		e.Mod(e, n)
		s := new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 32))
		s.Mod(s, n)
		if e.Sign() == 0 || s.Sign() == 0 {
			continue
		}
		k := new(big.Int).Mul(e, new(big.Int).ModInverse(s, n))
		k.Mod(k, n)
		point := secp256k1.PrivKeyFromBytes(testClientKeyRecoveryScalarBytes(k)).PubKey()
		x, y := point.X(), point.Y()
		code := clientKeyRecoveryMagic + byte(y.Bit(0))
		if x.Cmp(n) >= 0 {
			x.Sub(x, n)
			code += 2
		}
		add("infinity", testClientKeyRecoveryCompact(code, testClientKeyRecoveryScalarBytes(x), testClientKeyRecoveryScalarBytes(s)), testClientKeyRecoveryScalarBytes(e))
	}
	// A digest of zero, or of n, makes u1 zero: Q = u2·R alone.
	key := testClientKeyRecoveryPrivateKey(generator)
	for _, hash := range [][]byte{make([]byte, 32), testClientKeyRecoveryScalarBytes(n)} {
		add("zero-digest", ecdsa.SignCompact(key, hash, false), hash)
	}
	// Digests are read as their first 32 bytes, reduced by n.
	long := testClientKeyRecoveryBytes(generator, 48)
	add("long-digest", ecdsa.SignCompact(key, long[:32], false), long)
	short := testClientKeyRecoveryBytes(generator, 20)
	add("short-digest", ecdsa.SignCompact(key, short, false), short)
	add("short-digest", ecdsa.SignCompact(key, short, false), nil)
	// Scalars at the boundaries of [1, n-1].
	valid := ecdsa.SignCompact(key, long[:32], false)
	nMinusOne := testClientKeyRecoveryScalarBytes(new(big.Int).Sub(n, big.NewInt(1)))
	for _, r := range [][]byte{make([]byte, 32), testClientKeyRecoveryScalarBytes(n), nMinusOne, bytesOf(0xff, 32), testClientKeyRecoveryScalarBytes(big.NewInt(1))} {
		add("bounds", testClientKeyRecoveryCompact(valid[0], r, valid[33:]), long[:32])
		add("bounds", testClientKeyRecoveryCompact(valid[0], valid[1:33], r), long[:32])
	}
	// Recovery bytes outside 27..34 and malformed widths.
	for _, code := range []byte{0, 1, 26, 35, 36, 0x80, 0xff} {
		add("header", testClientKeyRecoveryCompact(code, valid[1:33], valid[33:]), long[:32])
	}
	for _, width := range []int{0, 1, 64, 66, 130} {
		signature := append([]byte{}, valid...)
		if width <= len(signature) {
			signature = signature[:width]
		} else {
			signature = append(signature, make([]byte, width-len(signature))...)
		}
		add("width", signature, long[:32])
	}
	return vectors
}

func bytesOf(value byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = value
	}
	return b
}

// The table-free recovery accepts, rejects and recovers exactly as decred's
// RecoverCompact over every category of input.
func TestClientKeyCompactRecoveryMatchesDecred(t *testing.T) {
	type outcome struct {
		accepted int
		rejected int
	}
	outcomes := map[string]*outcome{}
	vectors := testClientKeyRecoveryVectors(t)
	for i, vector := range vectors {
		want, _, wantErr := ecdsa.RecoverCompact(vector.signature, vector.hash)
		got, gotErr := recoverClientKeyCompactPublicKey(vector.signature, vector.hash)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("vector %d (%s) %x/%x: decred err=%v, table-free err=%v", i, vector.category, vector.signature, vector.hash, wantErr, gotErr)
		}
		if outcomes[vector.category] == nil {
			outcomes[vector.category] = &outcome{}
		}
		if wantErr != nil {
			outcomes[vector.category].rejected++
			continue
		}
		outcomes[vector.category].accepted++
		if !want.IsEqual(&got) || string(want.SerializeUncompressed()) != string(got.SerializeUncompressed()) {
			t.Fatalf("vector %d (%s) %x/%x: decred=%x, table-free=%x", i, vector.category, vector.signature, vector.hash, want.SerializeUncompressed(), got.SerializeUncompressed())
		}
	}
	t.Logf("%d vectors in %d categories", len(vectors), len(outcomes))
	// Each category must have reached the outcomes it exists for.
	for category, expected := range map[string]struct{ accepted, rejected bool }{
		"signed":              {accepted: true},
		"code":                {accepted: true, rejected: true},
		"high-s":              {accepted: true},
		"high-s-same-code":    {accepted: true},
		"other-digest":        {accepted: true},
		"random":              {accepted: true, rejected: true},
		"overflow":            {accepted: true, rejected: true},
		"overflow-past-prime": {rejected: true},
		"infinity":            {rejected: true},
		"zero-digest":         {accepted: true},
		"long-digest":         {accepted: true},
		"short-digest":        {accepted: true},
		"bounds":              {accepted: true, rejected: true},
		"header":              {rejected: true},
		"width":               {rejected: true},
	} {
		got := outcomes[category]
		if got == nil || expected.accepted != (0 < got.accepted) || expected.rejected != (0 < got.rejected) {
			t.Errorf("category %s: outcomes %+v, want accepted=%t rejected=%t", category, got, expected.accepted, expected.rejected)
		}
	}
}

// The recovery's scalar inverse is decred's InverseValNonConst for every
// nonzero scalar: the bounds of [1, n-1], powers of two, the half order and
// random values.
func TestClientKeyScalarInverseMatchesDecred(t *testing.T) {
	// a fixed seed, so a failure names its input
	generator := rand.New(rand.NewPCG(0x1ce, 0x5ca1a7))
	n := secp256k1.Params().N
	values := []*big.Int{
		big.NewInt(1),
		big.NewInt(2),
		big.NewInt(3),
		new(big.Int).Sub(n, big.NewInt(1)),
		new(big.Int).Sub(n, big.NewInt(2)),
		new(big.Int).Rsh(n, 1),
		new(big.Int).Add(new(big.Int).Rsh(n, 1), big.NewInt(1)),
	}
	for shift := range 256 {
		if value := new(big.Int).Lsh(big.NewInt(1), uint(shift)); value.Cmp(n) < 0 {
			values = append(values, value)
		}
	}
	for range 1024 {
		value := new(big.Int).SetBytes(testClientKeyRecoveryBytes(generator, 32))
		if value.Sign() != 0 && value.Cmp(n) < 0 {
			values = append(values, value)
		}
	}
	for _, value := range values {
		var scalar secp256k1.ModNScalar
		if overflow := scalar.SetByteSlice(testClientKeyRecoveryScalarBytes(value)); overflow || scalar.IsZero() {
			t.Fatalf("%x is not a nonzero scalar", value)
		}
		var want, got, product secp256k1.ModNScalar
		want.InverseValNonConst(&scalar)
		invertClientKeyScalar(&got, &scalar)
		if !got.Equals(&want) || !product.Mul2(&got, &scalar).Equals(new(secp256k1.ModNScalar).SetInt(1)) {
			t.Fatalf("1/%x: %x, decred %x", value, got.Bytes(), want.Bytes())
		}
	}
	t.Logf("%d scalars", len(values))
}

// The registration-level check is unchanged: the signer recovered from every
// wire signature matches the previous RecoverCompact derivation, and the
// canonical form check still runs first.
func TestClientKeySignerRecoveryMatchesDecred(t *testing.T) {
	reference := func(digest [32]byte, signature [clientKeySignatureSize]byte) (ClientKeyAddress, bool) {
		r := new(big.Int).SetBytes(signature[:32])
		s := new(big.Int).SetBytes(signature[32:64])
		v := signature[64]
		if 1 < v || r.Sign() <= 0 || 0 <= r.Cmp(clientKeyCurveOrder) || s.Sign() <= 0 || 0 < s.Cmp(clientKeyCurveHalfOrder) {
			return ClientKeyAddress{}, false
		}
		compact := append([]byte{clientKeyRecoveryMagic + v}, signature[:64]...)
		publicKey, _, err := ecdsa.RecoverCompact(compact, digest[:])
		if err != nil {
			return ClientKeyAddress{}, false
		}
		sum := keccak256(publicKey.SerializeUncompressed()[1:])
		var address ClientKeyAddress
		copy(address[:], sum[len(sum)-clientKeyAddressSize:])
		return address, true
	}
	accepted, rejected := 0, 0
	for i, vector := range testClientKeyRecoveryVectors(t) {
		if len(vector.signature) != clientKeySignatureSize || len(vector.hash) != 32 {
			continue
		}
		var digest [32]byte
		copy(digest[:], vector.hash)
		// Wire order is R || S || V; V spans 0..255 to cover high codes too.
		var signature [clientKeySignatureSize]byte
		copy(signature[:64], vector.signature[1:])
		signature[64] = vector.signature[0] - clientKeyRecoveryMagic
		want, wantOk := reference(digest, signature)
		got, err := recoverClientKeySigner(digest, signature)
		if wantOk != (err == nil) || want != got {
			t.Fatalf("vector %d (%s): reference=%x/%t, recovered=%x/%v", i, vector.category, want, wantOk, got, err)
		}
		if wantOk {
			accepted++
		} else {
			rejected++
		}
	}
	if accepted == 0 || rejected == 0 {
		t.Fatalf("signer vectors accepted=%d rejected=%d, want both", accepted, rejected)
	}
}

// Recovering signers in a fresh process never builds decred's precomputed
// base point table (983,040 bytes, retained for the life of the process).
// The child records every allocation and looks for any made by the table
// loader, and checks the live heap the recoveries leave behind.
func TestClientKeySignerRecoveryNeverBuildsBaseTable(t *testing.T) {
	if os.Getenv(clientKeyRecoveryChildEnv) == t.Name() {
		testClientKeySignerRecoveryChild(t)
		return
	}
	// Signing builds the table, so vectors are made here and only recovered
	// in the child.
	signer := newTestClientKeySigner(t, goldenSignerPrivateKeyHex)
	var lines []string
	for i := range 16 {
		digest := [32]byte{byte(i), 'd', 'i', 'g', 'e', 's', 't'}
		signature := signer.sign(t, digest)
		lines = append(lines, hex.EncodeToString(digest[:])+" "+hex.EncodeToString(signature[:])+" "+hex.EncodeToString(signer.address[:]))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	// Every allocation is profiled from process start, so a table built at
	// any point, init included, is attributed.
	godebug := "memprofilerate=1"
	if inherited := os.Getenv("GODEBUG"); inherited != "" {
		godebug = inherited + "," + godebug
	}
	command.Env = append(os.Environ(), clientKeyRecoveryChildEnv+"="+t.Name(), clientKeyRecoveryVectorsEnv+"="+strings.Join(lines, ";"), "GODEBUG="+godebug)
	output, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "--- PASS: "+t.Name()) {
		t.Fatalf("child: %v\n%s", err, output)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "recoveries=") {
			t.Log(strings.TrimSpace(line))
		}
	}
}

func testClientKeySignerRecoveryChild(t *testing.T) {
	type wireVector struct {
		digest    [32]byte
		signature [clientKeySignatureSize]byte
		signer    ClientKeyAddress
	}
	var vectors []wireVector
	for _, line := range strings.Split(os.Getenv(clientKeyRecoveryVectorsEnv), ";") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("vector line %q", line)
		}
		var vector wireVector
		for i, destination := range [][]byte{vector.digest[:], vector.signature[:], vector.signer[:]} {
			if decoded, err := hex.DecodeString(fields[i]); err != nil || len(decoded) != len(destination) {
				t.Fatalf("vector field %q: %v", fields[i], err)
			} else {
				copy(destination, decoded)
			}
		}
		vectors = append(vectors, vector)
	}
	if runtime.MemProfileRate != 1 {
		t.Fatalf("memory profile rate=%d, want every allocation", runtime.MemProfileRate)
	}
	live := func() uint64 {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	const rounds = 4
	before := live()
	started := time.Now()
	var first time.Duration
	for round := range rounds {
		for _, vector := range vectors {
			signer, err := recoverClientKeySigner(vector.digest, vector.signature)
			if err != nil || signer != vector.signer {
				t.Fatalf("recovered %x/%v, want %x", signer, err, vector.signer)
			}
			if round == 0 && first == 0 {
				first = time.Since(started)
			}
		}
	}
	elapsed := time.Since(started)
	retained := int64(live()) - int64(before)
	// Two collections publish every allocation made before them.
	records := make([]runtime.MemProfileRecord, 1024)
	for {
		n, ok := runtime.MemProfile(records, true)
		if ok {
			records = records[:n]
			break
		}
		records = make([]runtime.MemProfileRecord, 2*n)
	}
	// The loader's own state is allocated at package init; anything else
	// under the loader is the table, its decompressed bytes or the reader.
	tableAllocated, tableInUse := int64(0), int64(0)
	for _, record := range records {
		loader, initialization := false, false
		frames := runtime.CallersFrames(record.Stack())
		for {
			frame, more := frames.Next()
			if strings.Contains(frame.File, "dcrec/secp256k1") && strings.HasSuffix(frame.File, "/loadprecomputed.go") {
				loader = true
			}
			if strings.HasPrefix(frame.Function, "runtime.doInit") {
				initialization = true
			}
			if !more {
				break
			}
		}
		if loader && !initialization {
			tableAllocated += record.AllocBytes
			tableInUse += record.InUseBytes()
		}
	}
	recoveries := rounds * len(vectors)
	t.Logf("recoveries=%d table-allocated=%d table-in-use=%d retained=%d first=%s mean=%s", recoveries, tableAllocated, tableInUse, retained, first, elapsed/time.Duration(recoveries))
	if tableAllocated != 0 || tableInUse != 0 {
		t.Fatalf("signer recovery built the base point table: allocated=%d in use=%d", tableAllocated, tableInUse)
	}
	// The table alone is 983,040 bytes; what recovery keeps is tens of bytes
	// of package state plus collector noise.
	if 64*1024 < retained {
		t.Fatalf("signer recovery retained %d bytes", retained)
	}
}

// A golden-key wire signature, for the benchmarks.
func benchmarkClientKeyRecoverySignature(b *testing.B) ([32]byte, [clientKeySignatureSize]byte) {
	raw, err := hex.DecodeString(goldenSignerPrivateKeyHex)
	if err != nil {
		b.Fatal(err)
	}
	digest := [32]byte{'b', 'e', 'n', 'c', 'h'}
	compact := ecdsa.SignCompact(secp256k1.PrivKeyFromBytes(raw), digest[:], false)
	var signature [clientKeySignatureSize]byte
	copy(signature[:64], compact[1:])
	signature[64] = compact[0] - clientKeyRecoveryMagic
	return digest, signature
}

// Per-recovery cost of the registration signer check, on the table-free path.
func BenchmarkClientKeySignerRecovery(b *testing.B) {
	digest, signature := benchmarkClientKeyRecoverySignature(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := recoverClientKeySigner(digest, signature); err != nil {
			b.Fatal(err)
		}
	}
}

// The same recovery through decred's RecoverCompact with its table already
// built: the previous per-recovery cost.
func BenchmarkClientKeySignerRecoveryDecredTable(b *testing.B) {
	digest, signature := benchmarkClientKeyRecoverySignature(b)
	compact := append([]byte{clientKeyRecoveryMagic + signature[64]}, signature[:64]...)
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := ecdsa.RecoverCompact(compact, digest[:]); err != nil {
			b.Fatal(err)
		}
	}
}

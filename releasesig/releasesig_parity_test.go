package releasesig

// The release and key notice checks against crypto/ed25519 and crypto/mldsa
// over the bytes each signature is documented to cover, with the signature
// files written here from their format. Every random release is judged twice:
// by Check, and by a reading of the files and the rules of each state made in
// the test.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
)

// Replays the inputs of a run from the seed it logged.
const vettedParitySeedEnv = "URNETWORK_PARITY_SEED"

// The random inputs of one parity test, as connect's vetted_parity_test.go.
type vettedParityRand struct {
	*rand.Rand
	source *rand.ChaCha8
}

func newVettedParityRand(t testing.TB) *vettedParityRand {
	t.Helper()
	var seed [32]byte
	if seedHex := os.Getenv(vettedParitySeedEnv); seedHex != "" {
		seedBytes, err := hex.DecodeString(seedHex)
		if err != nil || len(seedBytes) != len(seed) {
			t.Fatalf("%s must be %d bytes of hex", vettedParitySeedEnv, len(seed))
		}
		copy(seed[:], seedBytes)
	} else if _, err := cryptorand.Read(seed[:]); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s=%x", vettedParitySeedEnv, seed)
	source := rand.NewChaCha8(seed)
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

func (self *vettedParityRand) flipBit(b []byte) []byte {
	flipped := slices.Clone(b)
	bitIndex := self.IntN(8 * len(b))
	flipped[bitIndex/8] ^= 1 << (bitIndex % 8)
	return flipped
}

// A generated signing pair of each kind.
type vettedReleaseKeys struct {
	ed25519Key ed25519.PrivateKey
	mlDsa87Key *mldsa.PrivateKey
}

func newVettedReleaseKeys(t testing.TB, parityRand *vettedParityRand) *vettedReleaseKeys {
	t.Helper()
	mlDsa87Key, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), parityRand.bytes(32))
	if err != nil {
		t.Fatal(err)
	}
	return &vettedReleaseKeys{
		ed25519Key: ed25519.NewKeyFromSeed(parityRand.bytes(32)),
		mlDsa87Key: mlDsa87Key,
	}
}

func (self *vettedReleaseKeys) ed25519PublicKey() ed25519.PublicKey {
	return self.ed25519Key.Public().(ed25519.PublicKey)
}

func (self *vettedReleaseKeys) trusted() Keys {
	return Keys{
		Ed25519: []ed25519.PublicKey{self.ed25519PublicKey()},
		MlDsa87: []*mldsa.PublicKey{self.mlDsa87Key.PublicKey()},
	}
}

func vettedKeyId(name string, publicKey []byte) string {
	sum := sha256.Sum256(slices.Concat([]byte(name), []byte{0}, publicKey))
	return hex.EncodeToString(sum[:8])
}

func vettedSigLine(name string, publicKey []byte, signature []byte) string {
	return name + " " + vettedKeyId(name, publicKey) + " " + base64.StdEncoding.EncodeToString(signature) + "\n"
}

func vettedMlDsa87Sign(t testing.TB, privateKey *mldsa.PrivateKey, message []byte, context string) []byte {
	t.Helper()
	signature, err := privateKey.Sign(nil, message, &mldsa.Options{Context: context})
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

func TestReleaseCheckMatchesVettedSignatures(t *testing.T) {
	parityRand := newVettedParityRand(t)
	const version = "2026.12.18-1112000000"
	const fileName = "urnetwork-parity-" + version + "-linux-amd64.tar.gz"
	const versionBefore = "2026.12.17"
	const versionAfter = "2026.12.19"

	keys, otherKeys := newVettedReleaseKeys(t, parityRand), newVettedReleaseKeys(t, parityRand)
	if id, want := KeyId(Ed25519Name, keys.ed25519PublicKey()), vettedKeyId("ed25519", keys.ed25519PublicKey()); id != want {
		t.Fatalf("key id %s, want %s", id, want)
	}
	if id, want := KeyId(MlDsa87Name, keys.mlDsa87Key.PublicKey().Bytes()), vettedKeyId("ml-dsa-87", keys.mlDsa87Key.PublicKey().Bytes()); id != want {
		t.Fatalf("key id %s, want %s", id, want)
	}

	// the outcome of one kind's signature
	type signatureCase struct {
		present bool
		good    bool
	}
	outcomeOf := func(cases ...signatureCase) Outcome {
		outcome := Missing
		for _, c := range cases {
			if c.present && !c.good {
				return Bad
			}
			if c.present {
				outcome = Good
			}
		}
		return outcome
	}
	acceptCount, refuseCount := 0, 0
	for range 1200 {
		fileSum := sha256.Sum256(parityRand.bytes(100))
		sums := []byte(fmt.Sprintf("%x  another-file-%s\n%x  %s\n", parityRand.bytes(32), version, fileSum, fileName))
		release := Release{Version: version, Sha256Sums: sums}

		// SHA256SUMS.sig: bare base64 of one Ed25519 signature
		var sigFile signatureCase
		signature := ed25519.Sign(keys.ed25519Key, sums)
		sigFile.present = true
		switch parityRand.IntN(8) {
		case 0, 1, 2:
			sigFile.good = true
		case 3:
			sigFile.present = false
		case 4:
			signature = parityRand.flipBit(signature)
		case 5:
			signature = ed25519.Sign(otherKeys.ed25519Key, sums)
		case 6:
			signature = ed25519.Sign(keys.ed25519Key, parityRand.flipBit(sums))
		case 7:
			signature = signature[:parityRand.IntN(64)]
		}
		if sigFile.present {
			release.Sig = []byte(base64.StdEncoding.EncodeToString(signature) + "\n")
		}

		// SHA256SUMS.sigs: one line per signature; a key we do not hold is
		// skipped, and any bad line makes the file unreadable
		var ed25519Line, mlDsa87Line signatureCase
		unreadable := false
		sigs := "urnetwork-signatures 1\n"
		ed25519PublicKey, mlDsa87PublicKey := []byte(keys.ed25519PublicKey()), keys.mlDsa87Key.PublicKey().Bytes()
		ed25519Line.present = true
		switch parityRand.IntN(6) {
		case 0, 1, 2:
			ed25519Line.good = true
			sigs += vettedSigLine("ed25519", ed25519PublicKey, ed25519.Sign(keys.ed25519Key, sums))
		case 3:
			ed25519Line.present = false
			sigs += vettedSigLine("ed25519", otherKeys.ed25519PublicKey(), ed25519.Sign(otherKeys.ed25519Key, sums))
		case 4:
			sigs += vettedSigLine("ed25519", ed25519PublicKey, parityRand.flipBit(ed25519.Sign(keys.ed25519Key, sums)))
		case 5:
			sigs += vettedSigLine("ed25519", ed25519PublicKey, parityRand.bytes(1+parityRand.IntN(100)))
		}
		mlDsa87Line.present = true
		switch parityRand.IntN(10) {
		case 0, 1, 2, 3:
			mlDsa87Line.good = true
			sigs += vettedSigLine("ml-dsa-87", mlDsa87PublicKey, vettedMlDsa87Sign(t, keys.mlDsa87Key, sums, "urnetwork-release-1"))
		case 4:
			mlDsa87Line.present = false
			sigs += vettedSigLine("ml-dsa-87", otherKeys.mlDsa87Key.PublicKey().Bytes(), vettedMlDsa87Sign(t, otherKeys.mlDsa87Key, sums, "urnetwork-release-1"))
		case 5:
			sigs += vettedSigLine("ml-dsa-87", mlDsa87PublicKey, vettedMlDsa87Sign(t, keys.mlDsa87Key, sums, ""))
		case 6:
			sigs += vettedSigLine("ml-dsa-87", mlDsa87PublicKey, vettedMlDsa87Sign(t, keys.mlDsa87Key, sums, "urnetwork-keys-1"))
		case 7:
			sigs += vettedSigLine("ml-dsa-87", mlDsa87PublicKey, parityRand.flipBit(vettedMlDsa87Sign(t, keys.mlDsa87Key, sums, "urnetwork-release-1")))
		case 8:
			sigs += vettedSigLine("ml-dsa-87", mlDsa87PublicKey, vettedMlDsa87Sign(t, otherKeys.mlDsa87Key, sums, "urnetwork-release-1"))
		case 9:
			sigs += vettedSigLine("ml-dsa-87", mlDsa87PublicKey, vettedMlDsa87Sign(t, keys.mlDsa87Key, sums, "urnetwork-release-1")[:mldsa.MLDSA87SignatureSize-1])
		}
		sigs += vettedSigLine("slh-dsa", parityRand.bytes(32), parityRand.bytes(10))
		switch parityRand.IntN(12) {
		case 0:
			unreadable = true
			sigs = strings.TrimSuffix(sigs, "\n")
		case 1:
			unreadable = true
			lines := strings.SplitAfter(sigs, "\n")
			sigs += lines[1+parityRand.IntN(3)]
		case 2:
			unreadable = true
			sigs = strings.Replace(sigs, "urnetwork-signatures 1", "urnetwork-signatures 2", 1)
		case 3:
			unreadable = true
			sigs += "\n"
		}
		hasSigs := parityRand.IntN(8) != 0
		if hasSigs {
			release.Sigs = []byte(sigs)
		}
		if !hasSigs || unreadable {
			ed25519Line, mlDsa87Line = signatureCase{}, signatureCase{present: hasSigs}
		}

		policy := Policy{State: State(parityRand.IntN(4))}
		wantState := policy.State
		switch parityRand.IntN(4) {
		case 0:
			policy.RequireBothFrom = versionBefore
			wantState = max(wantState, State2)
		case 1:
			policy.RequireBothFrom = versionAfter
		}
		wantEd25519, wantMlDsa87 := outcomeOf(sigFile, ed25519Line), outcomeOf(mlDsa87Line)
		want := false
		switch wantState {
		case State0:
			want = wantEd25519 != Bad
		case State1:
			want = wantEd25519 == Good
		case State2:
			want = wantEd25519 == Good && wantMlDsa87 == Good
		case State3:
			want = wantMlDsa87 == Good
		}

		verdict, err := Check(policy, keys.trusted(), release, fileName)
		description := fmt.Sprintf("policy %+v sig %+v lines %+v %+v (file %t unreadable %t)", policy, sigFile, ed25519Line, mlDsa87Line, hasSigs, unreadable)
		if (err == nil) != want {
			t.Fatalf("%s: %+v, %v; want accepted %t", description, verdict, err, want)
		}
		if err != nil {
			refuseCount += 1
			continue
		}
		acceptCount += 1
		wantSum := ""
		if wantMlDsa87 == Good || wantEd25519 == Good {
			wantSum = hex.EncodeToString(fileSum[:])
		}
		if verdict.State != wantState || verdict.Ed25519 != wantEd25519 || verdict.MlDsa87 != wantMlDsa87 || verdict.Sha256 != wantSum {
			t.Fatalf("%s: %+v, want state %d %s %s %q", description, verdict, wantState, wantEd25519, wantMlDsa87, wantSum)
		}
	}
	if acceptCount < 100 || refuseCount < 100 {
		t.Fatalf("%d accepted and %d refused do not exercise both", acceptCount, refuseCount)
	}
}

// A notice counts with both spare keys' signatures only: Ed25519 over the
// label, a zero byte and the notice, ML-DSA-87 over the notice under the label
// as its context.
func TestKeyNoticeMatchesVettedSignatures(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 40 {
		spares, otherKeys, newKeys := newVettedReleaseKeys(t, parityRand), newVettedReleaseKeys(t, parityRand), newVettedReleaseKeys(t, parityRand)
		number := 2 + parityRand.Uint64N(1000)
		notice := []byte(fmt.Sprintf("urnetwork-key-notice 1\nnumber %d\n", number) +
			vettedSigLine("ed25519", newKeys.ed25519PublicKey(), newKeys.ed25519PublicKey()) +
			vettedSigLine("ml-dsa-87", newKeys.mlDsa87Key.PublicKey().Bytes(), newKeys.mlDsa87Key.PublicKey().Bytes()))
		if rendered := RenderKeyNotice(number, newKeys.trusted()); !bytes.Equal(rendered, notice) {
			t.Fatalf("notice %s, want %s", rendered, notice)
		}
		labeled := slices.Concat([]byte("urnetwork-keys-1\x00"), notice)
		spareEd25519, spareMlDsa87 := []byte(spares.ed25519PublicKey()), spares.mlDsa87Key.PublicKey().Bytes()
		ed25519Line := vettedSigLine("ed25519", spareEd25519, ed25519.Sign(spares.ed25519Key, labeled))
		mlDsa87Line := vettedSigLine("ml-dsa-87", spareMlDsa87, vettedMlDsa87Sign(t, spares.mlDsa87Key, notice, "urnetwork-keys-1"))

		// made here, read by crypto/ed25519 and crypto/mldsa
		if line := SignNoticeEd25519(spares.ed25519Key, notice); string(RenderSigs([]SigLine{line})) != "urnetwork-signatures 1\n"+ed25519Line {
			t.Fatalf("ed25519 notice line %+v, want %s", line, ed25519Line)
		}
		line, err := SignNoticeMlDsa87(spares.mlDsa87Key, notice)
		if err != nil {
			t.Fatal(err)
		}
		if line.KeyId != vettedKeyId("ml-dsa-87", spareMlDsa87) || mldsa.Verify(spares.mlDsa87Key.PublicKey(), notice, line.Signature, &mldsa.Options{Context: "urnetwork-keys-1"}) != nil {
			t.Fatal("crypto/mldsa refuses the notice's signature")
		}

		check := func(notice []byte, lastNumber uint64, lines ...string) *KeyNotice {
			checked, err := CheckKeyNotice(spares.trusted(), notice, []byte("urnetwork-signatures 1\n"+strings.Join(lines, "")), lastNumber)
			if err != nil {
				return nil
			}
			return checked
		}
		checked := check(notice, number-1, ed25519Line, mlDsa87Line)
		if checked == nil || checked.Number != number || !checked.Keys.Ed25519[0].Equal(newKeys.ed25519PublicKey()) ||
			!bytes.Equal(checked.Keys.MlDsa87[0].Bytes(), newKeys.mlDsa87Key.PublicKey().Bytes()) {
			t.Fatalf("the reference's notice reads %+v", checked)
		}
		changedNotice := bytes.Replace(notice, []byte("number "), []byte("number 1"), 1)
		for description, refused := range map[string]*KeyNotice{
			"no newer number":             check(notice, number, ed25519Line, mlDsa87Line),
			"another number":              check(changedNotice, number-1, ed25519Line, mlDsa87Line),
			"one key alone":               check(notice, number-1, ed25519Line),
			"the other key alone":         check(notice, number-1, mlDsa87Line),
			"an unlabeled signature":      check(notice, number-1, vettedSigLine("ed25519", spareEd25519, ed25519.Sign(spares.ed25519Key, notice)), mlDsa87Line),
			"a release context":           check(notice, number-1, ed25519Line, vettedSigLine("ml-dsa-87", spareMlDsa87, vettedMlDsa87Sign(t, spares.mlDsa87Key, notice, "urnetwork-release-1"))),
			"a changed ed25519 signature": check(notice, number-1, vettedSigLine("ed25519", spareEd25519, parityRand.flipBit(ed25519.Sign(spares.ed25519Key, labeled))), mlDsa87Line),
			"a changed ml-dsa signature":  check(notice, number-1, ed25519Line, vettedSigLine("ml-dsa-87", spareMlDsa87, parityRand.flipBit(vettedMlDsa87Sign(t, spares.mlDsa87Key, notice, "urnetwork-keys-1")))),
			"another signer":              check(notice, number-1, vettedSigLine("ed25519", spareEd25519, ed25519.Sign(otherKeys.ed25519Key, labeled)), mlDsa87Line),
			"another signer's key": check(notice, number-1,
				vettedSigLine("ed25519", otherKeys.ed25519PublicKey(), ed25519.Sign(otherKeys.ed25519Key, labeled)),
				vettedSigLine("ml-dsa-87", otherKeys.mlDsa87Key.PublicKey().Bytes(), vettedMlDsa87Sign(t, otherKeys.mlDsa87Key, notice, "urnetwork-keys-1"))),
		} {
			if refused != nil {
				t.Fatalf("a notice with %s is taken", description)
			}
		}
	}
}

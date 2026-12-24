package connect

// What a served client key history is checked for at each of its records: the
// record's own signature wherever it is in the history, the record at the
// pinned generation, and the one canonical spelling of each record. The
// parity tests (transfer_key_history_parity_test.go) reach these among random
// histories; here each place is named.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
)

// A history of three linked records that name signer and are signed by it, but
// for the record at brokenIndex (-1 for none), which broken changes after it
// was signed. The records after it link to the bytes served, so nothing but
// that record's signature is wrong. Records from v2From on are v2.
func testClientKeyHistoryBrokenAt(t *testing.T, signer *testClientKeySigner, firstGeneration uint64, v2From int, brokenIndex int, broken func(*ClientKeyRegistration)) [][]byte {
	t.Helper()
	encodedHistory := [][]byte{}
	previousHash := [32]byte{}
	if firstGeneration != 1 {
		// the v1 head the operator no longer serves
		previousHash = [32]byte{0x77}
	}
	for index := range 3 {
		registration := ClientKeyRegistration{
			Schema:            clientKeyRegistrationSchema,
			Domain:            testClientKeyDomain(),
			ClientID:          [16]byte(testClientId()),
			NetworkID:         testClientKeyNetworkId(),
			Generation:        firstGeneration + uint64(index),
			Present:           true,
			PublicKey:         testClientKeyPublicKey(byte(0x10 * (index + 1))),
			PreviousHash:      previousHash,
			EffectiveBoundary: testClientKeyBoundary(uint64(1000 + index)),
			Signer:            signer.address,
		}
		if v2From <= index {
			registration.Schema = clientKeyRegistrationV2Schema
			registration.NetworkID = [16]byte{}
			if index == v2From && 0 < index {
				// the v2 step re-states the v1 head
				registration.PublicKey = testClientKeyPublicKey(byte(0x10 * index))
			}
		}
		digest, err := registration.Digest()
		if err != nil {
			t.Fatal(err)
		}
		registration.Signature = signer.sign(t, digest)
		if index == brokenIndex {
			broken(&registration)
		}
		encoded, err := json.Marshal(registration)
		if err != nil {
			t.Fatal(err)
		}
		encodedHistory = append(encodedHistory, encoded)
		previousHash = sha256.Sum256(encoded)
	}
	return encodedHistory
}

// Every record's signature is checked in a history, at every place in it: the
// first of a v1 history, the first of one served from the v2 step, each
// successor and the head. Each record is verified once, in its own iteration,
// so a place that skipped it would accept an unsigned key.
func TestClientKeyHistoryChecksEveryRecordsSignature(t *testing.T) {
	signer := newTestClientKeySigner(t, goldenSignerPrivateKeyHex)
	otherSigner := newTestClientKeySigner(t, strings.Repeat("11", 32))
	policy := testPolicyFor(t, signer)
	for _, shape := range []struct {
		name            string
		firstGeneration uint64
		v2From          int
	}{
		{name: "v1", firstGeneration: 1, v2From: 3},
		{name: "v1 then v2", firstGeneration: 1, v2From: 1},
		{name: "from the v2 step", firstGeneration: 5, v2From: 0},
	} {
		genuine := testClientKeyHistoryBrokenAt(t, signer, shape.firstGeneration, shape.v2From, -1, nil)
		if _, _, err := VerifyClientKeyHistory(testClientId(), genuine, policy); err != nil {
			t.Fatalf("%s: the genuine history did not verify: %v", shape.name, err)
		}
		for _, c := range []struct {
			name   string
			broken func(*ClientKeyRegistration)
		}{
			{name: "another r", broken: func(r *ClientKeyRegistration) { r.Signature[0] ^= 1 }},
			{name: "another s", broken: func(r *ClientKeyRegistration) { r.Signature[63] ^= 1 }},
			{name: "the other recovery code", broken: func(r *ClientKeyRegistration) { r.Signature[64] ^= 1 }},
			{name: "the high-s twin", broken: func(r *ClientKeyRegistration) {
				s := new(big.Int).SetBytes(r.Signature[32:64])
				s.Sub(clientKeyCurveOrder, s).FillBytes(r.Signature[32:64])
				r.Signature[64] ^= 1
			}},
			{name: "no signature", broken: func(r *ClientKeyRegistration) { r.Signature = [clientKeySignatureSize]byte{} }},
			{name: "another signer's", broken: func(r *ClientKeyRegistration) {
				digest, err := r.Digest()
				if err != nil {
					t.Fatal(err)
				}
				r.Signature = otherSigner.sign(t, digest)
			}},
			{name: "a signature over another boundary", broken: func(r *ClientKeyRegistration) { r.EffectiveBoundary.Hash[31] ^= 1 }},
		} {
			for index := range 3 {
				encodedHistory := testClientKeyHistoryBrokenAt(t, signer, shape.firstGeneration, shape.v2From, index, c.broken)
				// the whole history, and the one whose head is the broken record
				for _, history := range [][][]byte{encodedHistory, encodedHistory[:index+1]} {
					if _, _, err := VerifyClientKeyHistory(testClientId(), history, policy); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
						t.Errorf("%s: record %d of %d with %s verified: %v", shape.name, index, len(history), c.name, err)
					}
				}
			}
		}
	}
}

// The record the pin is checked against is the served one at the pinned
// generation, wherever it is in the history.
func TestClientKeyHistoryPinReadsThePinnedGeneration(t *testing.T) {
	signer := newTestClientKeySigner(t, goldenSignerPrivateKeyHex)
	domainDigest, err := testClientKeyDomain().Digest()
	if err != nil {
		t.Fatal(err)
	}
	for _, firstGeneration := range []uint64{1, 5} {
		v2From := 3
		if firstGeneration != 1 {
			v2From = 0
		}
		history := testClientKeyHistoryBrokenAt(t, signer, firstGeneration, v2From, -1, nil)
		for pinnedIndex := range 3 {
			for keyIndex := range 3 {
				policy := ClientKeyHistoryPolicy{MaxGenerations: 8, Pin: &ClientKeyPin{
					DomainDigest: domainDigest,
					Signer:       signer.address,
					Generation:   firstGeneration + uint64(pinnedIndex),
					PublicKey:    testClientKeyPublicKey(byte(0x10 * (keyIndex + 1))),
				}}
				_, _, err := VerifyClientKeyHistory(testClientId(), history, policy)
				if verified := err == nil; verified != (pinnedIndex == keyIndex) {
					t.Errorf("from generation %d, pinned at record %d with record %d's key: %v", firstGeneration, pinnedIndex, keyIndex, err)
				}
			}
		}
	}
}

// Spellings json.Unmarshal reads to the genuine record, or that a reader
// truncating a value would: each is another byte string for one record, so
// the history's hash link would be malleable if it decoded.
func TestClientKeyRegistrationRefusesOtherSpellings(t *testing.T) {
	golden := goldenClientKeyG1
	replaced := func(old string, new string) string {
		t.Helper()
		if strings.Count(golden, old) < 1 {
			t.Fatalf("the golden record has no %q", old)
		}
		return strings.Replace(golden, old, new, 1)
	}
	coordinator := golden[strings.Index(golden, `"coordinator":"0x`)+len(`"coordinator":"0x`):][:40]
	if strings.ToUpper(coordinator) == coordinator {
		t.Fatalf("the golden coordinator %s has no hex letter", coordinator)
	}
	for name, encoded := range map[string]string{
		"uppercase hex":         replaced(coordinator, strings.ToUpper(coordinator)),
		"netuid past its width": replaced(`"netuid":521,`, fmt.Sprintf(`"netuid":%d,`, 521+64*1024)),
		"byte past its width":   replaced(`"client_id":[16,`, fmt.Sprintf(`"client_id":[%d,`, 16+256)),
		"chain id past 64 bits": replaced(`"chain_id":945,`, `"chain_id":18446744073709552561,`),
	} {
		var registration ClientKeyRegistration
		if encoded == golden || readCanonicalClientKeyRegistration([]byte(encoded), &registration) {
			t.Errorf("%s: the reader decoded it", name)
		}
		if _, err := decodeClientKeyRegistration([]byte(encoded)); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
			t.Errorf("%s: decoded: %v", name, err)
		}
	}
}

package connect

import (
	"bytes"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The key ids of the roots the apps pin, as the owner's key ceremony of
// 2026-12-10 printed them (platformauthctl): the root, which the issuer signs
// with, then its spare.
var platformAuthTestCeremonyRootKeyIds = []string{
	// platform-auth-root
	"313c24b959a8c20ba9fd2f5dcaaa2958d747c79e034fb02cc1e8decc86f61ea7",
	// platform-auth-spare
	"6f9206e7c5fdd9b5d79f7cf418288c163e3173f507680c22e54665022f831ef3",
}

// The pinned roots parse, and are the ceremony's root and spare and nothing
// else: a change to them is a change of its own, and changes these ids on
// purpose.
func TestPlatformAuthRootsArePinned(t *testing.T) {
	roots, err := DefaultPlatformAuthRoots()
	if err != nil {
		t.Fatal(err)
	}
	keyIds := []string{}
	for _, keyId := range roots.KeyIds() {
		keyIds = append(keyIds, hex.EncodeToString(keyId[:]))
	}
	// KeyIds sorts by bytes, an order lowercase hex keeps
	wantKeyIds := slices.Clone(platformAuthTestCeremonyRootKeyIds)
	slices.Sort(wantKeyIds)
	if !slices.Equal(keyIds, wantKeyIds) {
		t.Fatalf("pinned roots %v, want the root and its spare %v", keyIds, wantKeyIds)
	}
}

// Each pinned key, the root then its spare, is the standard base64 of an
// ML-DSA-87 public key whose key id (protocol.PlatformKeyId, as the issuer and
// platformauthctl derive it) is the ceremony's.
func TestPlatformAuthRootKeyIdsMatchPublicKeys(t *testing.T) {
	if len(platformAuthRootPublicKeys) != len(platformAuthTestCeremonyRootKeyIds) {
		t.Fatalf("%d keys pinned, want %d: the root, then its spare", len(platformAuthRootPublicKeys), len(platformAuthTestCeremonyRootKeyIds))
	}
	for i, encoded := range platformAuthRootPublicKeys {
		publicKey, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("key %d: %s", i, err)
		}
		// one spelling
		if base64.StdEncoding.EncodeToString(publicKey) != encoded {
			t.Errorf("key %d is not in standard base64", i)
		}
		if _, err := mldsa.NewPublicKey(mldsa.MLDSA87(), publicKey); err != nil {
			t.Errorf("key %d is not an ML-DSA-87 public key: %s", i, err)
		}
		keyId, err := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, publicKey)
		if err != nil {
			t.Fatalf("key %d: %s", i, err)
		}
		if hex.EncodeToString(keyId[:]) != platformAuthTestCeremonyRootKeyIds[i] {
			t.Errorf("key %d has key id %x, want %s", i, keyId[:], platformAuthTestCeremonyRootKeyIds[i])
		}
	}
}

// A PQ-on client's check under the roots as the apps pin them: the pinned
// list parsed as DefaultPlatformAuthRoots parses it, with a test root pinned
// beside it in the same form, standing in for the ceremony's root, whose
// private key never leaves the vault. A server certificate the test root
// signed verifies; one a key nobody pinned signed counts unpinned_root; and
// one that names the ceremony's root or spare as its issuer is checked under
// that pinned key, so signed by any other key it counts certificate_signature,
// not unpinned_root.
func TestPlatformAuthPinnedRootsCheckCertificates(t *testing.T) {
	testRoot := platformAuthTestKey(t, 0x01)
	unpinned := platformAuthTestKey(t, 0x81)
	encodedPublicKeys := append(
		slices.Clone(platformAuthRootPublicKeys),
		base64.StdEncoding.EncodeToString(testRoot.PublicKey().Bytes()),
	)
	roots, err := parsePlatformAuthRoots(encodedPublicKeys)
	if err != nil {
		t.Fatal(err)
	}

	notBefore := platformAuthTestNow.Add(-1 * time.Hour)
	notAfter := platformAuthTestNow.Add(71 * time.Hour)
	// a front whose certificate unpinned signed, but which names issuerKeyId
	// as its issuer
	claimingFront := func(issuerKeyId string) *platformAuthTestFront {
		front := newPlatformAuthTestFront(t, unpinned, notBefore, notAfter)
		keyId, err := hex.DecodeString(issuerKeyId)
		if err != nil || len(keyId) != protocol.PlatformKeyIdSize {
			t.Fatalf("key id %s", issuerKeyId)
		}
		// the issuer key id follows the tag and its zero byte
		certificate := bytes.Clone(front.certificate)
		copy(certificate[len(protocol.PlatformCertificateSchema)+1:], keyId)
		front.certificate = certificate
		return front
	}

	type certificateCase struct {
		name    string
		front   *platformAuthTestFront
		outcome string
	}
	cases := []certificateCase{
		{
			name:    "test root",
			front:   newPlatformAuthTestFront(t, testRoot, notBefore, notAfter),
			outcome: PlatformAuthOutcomeVerified,
		},
		{
			name:    "unpinned key",
			front:   newPlatformAuthTestFront(t, unpinned, notBefore, notAfter),
			outcome: protocol.PlatformAuthReasonUnpinnedRoot,
		},
	}
	for _, keyId := range platformAuthTestCeremonyRootKeyIds {
		cases = append(cases, certificateCase{
			name:    "claims " + keyId,
			front:   claimingFront(keyId),
			outcome: protocol.PlatformAuthReasonCertificateSignature,
		})
	}

	exporter := bytes.Repeat([]byte{0x5a}, protocol.PlatformAuthExporterSize)
	for _, c := range cases {
		policy := NewPlatformAuthPolicy(roots, []string{platformAuthTestApiHost}, []string{platformAuthTestConnectHost}, "2026.12.9-1120000000", DefaultPlatformAuthSettings())
		policy.setNowForTest(func() time.Time { return platformAuthTestNow })
		policy.SetPostQuantum(true)
		// log mode: counted, never refused
		encodedProof := c.front.encodedProof(t, protocol.PlatformServiceApi, exporter)
		if err := policy.checkEncodedProof(platformAuthTestApiHost, protocol.PlatformServiceApi, exporter, encodedProof); err != nil {
			t.Errorf("%s: %s", c.name, err)
		}
		outcomes := platformAuthTestOutcomes(policy)
		if len(outcomes) != 1 || outcomes[c.outcome] != 1 {
			t.Errorf("%s: outcomes %v, want one %s", c.name, outcomes, c.outcome)
		}
	}
}

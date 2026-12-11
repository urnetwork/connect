package connect

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A record signed by the directory's root, with the directory signer's
// post-quantum proof of its body when signer is set.
func signTestRecordWithProof(t *testing.T, directory *ExtenderDirectory, rootPrivateKey []byte, signer *platformSignatureTestSigner, ip string, issueTime time.Time) *protocol.ExtenderRecord {
	t.Helper()
	record := signTestRecord(t, rootPrivateKey, newTestExtenderKey(t), issueTime, issueTime.Add(24*time.Hour), testExtenderAddress(ip))
	if signer != nil {
		record.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRecord, record.Body)
	}
	return record
}

// A directory whose PQ-on policy pins root and holds the signer's certificate,
// as a hello would have brought it.
func newTestPostQuantumExtenderDirectory(t *testing.T, settings *PlatformAuthSettings, signers ...*platformSignatureTestSigner) (*ExtenderDirectory, []byte, *PlatformAuthPolicy, *testClock) {
	t.Helper()
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), settings)
	certificates := [][]byte{}
	for _, signer := range signers {
		certificates = append(certificates, signer.certificate)
	}
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, certificates)
	directory.SetPostQuantumPolicy(policy)
	return directory, rootPrivateKey, policy, clock
}

// A record and a revocation with a proof by a certified directory signer apply
// and are counted verified, and a record applied again is not counted again.
func TestExtenderDirectoryPostQuantumProofVerified(t *testing.T) {
	signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	directory, rootPrivateKey, policy, clock := newTestPostQuantumExtenderDirectory(t, nil, signer)

	record := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.21", clock.Now())
	if changed, err := directory.ApplyRecord(record, ExtenderSourceGossip); err != nil || !changed {
		t.Fatalf("apply = %t, %v", changed, err)
	}
	if changed, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil || changed {
		t.Fatalf("the same record again = %t, %v", changed, err)
	}
	body := &protocol.ExtenderRecordBody{}
	if err := proto.Unmarshal(record.Body, body); err != nil {
		t.Fatal(err)
	}
	revocation := signTestRevocation(t, rootPrivateKey, body.PublicKey, clock.Now().Add(time.Minute))
	revocation.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRevocation, revocation.Body)
	if changed, err := directory.ApplyRevocationSource(revocation, ExtenderSourceGossip); err != nil || !changed {
		t.Fatalf("revocation = %t, %v", changed, err)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, PlatformAuthOutcomeVerified); count != 2 {
		t.Fatalf("directory_verified = %d, want 2 (%v)", count, policy.Stats().Outcomes)
	}
}

// In log mode a record with no proof, a bad proof, or a proof by a signer no
// pinned root certified still applies, and each is counted by why.
func TestExtenderDirectoryPostQuantumProofCountedInLogMode(t *testing.T) {
	signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	unpinned := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x11), 0x62, protocol.PlatformKeyPurposeExtenderDirectory)
	directory, rootPrivateKey, policy, clock := newTestPostQuantumExtenderDirectory(t, nil, signer, unpinned)

	missing := signTestRecordWithProof(t, directory, rootPrivateKey, nil, "192.0.2.31", clock.Now())
	bad := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.32", clock.Now())
	// a proof of another body
	bad.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRecord, []byte("another body"))
	unpinnedRecord := signTestRecordWithProof(t, directory, rootPrivateKey, unpinned, "192.0.2.33", clock.Now())

	for _, c := range []struct {
		record  *protocol.ExtenderRecord
		ip      string
		outcome string
	}{
		{record: missing, ip: "192.0.2.31", outcome: PlatformAuthOutcomeUnavailable},
		{record: bad, ip: "192.0.2.32", outcome: protocol.PlatformAuthReasonSignature},
		{record: unpinnedRecord, ip: "192.0.2.33", outcome: protocol.PlatformAuthReasonUnpinnedRoot},
	} {
		if changed, err := directory.ApplyRecord(c.record, ExtenderSourceGossip); err != nil || !changed {
			t.Fatalf("%s: apply = %t, %v (log mode)", c.outcome, changed, err)
		}
		if state := testDirectoryState(t, directory, netip.MustParseAddr(c.ip)); state != ExtenderStateActive {
			t.Fatalf("%s: state = %s, want active", c.outcome, state)
		}
		if count := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, c.outcome); count != 1 {
			t.Errorf("directory_%s = %d (%v)", c.outcome, count, policy.Stats().Outcomes)
		}
	}
}

// A PQ-off client, and a directory without a policy, check nothing.
func TestExtenderDirectoryPostQuantumOffChecksNothing(t *testing.T) {
	settings := DefaultPlatformAuthSettings()
	settings.ExtenderDirectoryRefuseFromRelease = "2026.12.9"
	directory, rootPrivateKey, policy, clock := newTestPostQuantumExtenderDirectory(t, settings)
	policy.SetPostQuantum(false)
	if changed, err := directory.ApplyRecord(signTestRecordWithProof(t, directory, rootPrivateKey, nil, "192.0.2.41", clock.Now()), ExtenderSourceGossip); err != nil || !changed {
		t.Fatalf("apply = %t, %v", changed, err)
	}
	if outcomes := policy.Stats().Outcomes; len(outcomes) != 0 {
		t.Fatalf("a PQ-off client counted %v", outcomes)
	}

	plain, plainRootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	if changed, err := plain.ApplyRecord(signTestRecordWithProof(t, plain, plainRootPrivateKey, nil, "192.0.2.42", clock.Now()), ExtenderSourceGossip); err != nil || !changed {
		t.Fatalf("apply without a policy = %t, %v", changed, err)
	}
}

// With the directory's release gate set, a PQ-on client refuses a record,
// revocation or released record whose proof does not verify, and applies one
// whose proof does.
func TestExtenderDirectoryPostQuantumRefusesFromRelease(t *testing.T) {
	signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	settings := DefaultPlatformAuthSettings()
	settings.ExtenderDirectoryRefuseFromRelease = "2026.12.9"
	directory, rootPrivateKey, _, clock := newTestPostQuantumExtenderDirectory(t, settings, signer)

	missing := signTestRecordWithProof(t, directory, rootPrivateKey, nil, "192.0.2.51", clock.Now())
	if changed, err := directory.ApplyRecord(missing, ExtenderSourceGossip); !errors.Is(err, ErrPlatformSignatureRefused) || changed {
		t.Fatalf("a record without a proof = %t, %v", changed, err)
	}
	if testDirectoryKnown(directory, netip.MustParseAddr("192.0.2.51")) {
		t.Fatal("a refused record's address is known")
	}
	proved := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.52", clock.Now())
	if changed, err := directory.ApplyRecord(proved, ExtenderSourceGossip); err != nil || !changed {
		t.Fatalf("a proved record = %t, %v", changed, err)
	}

	body := &protocol.ExtenderRecordBody{}
	if err := proto.Unmarshal(proved.Body, body); err != nil {
		t.Fatal(err)
	}
	revocation := signTestRevocation(t, rootPrivateKey, body.PublicKey, clock.Now().Add(time.Minute))
	if changed, err := directory.ApplyRevocationSource(revocation, ExtenderSourceGossip); !errors.Is(err, ErrPlatformSignatureRefused) || changed {
		t.Fatalf("a revocation without a proof = %t, %v", changed, err)
	}
	if state := testDirectoryState(t, directory, netip.MustParseAddr("192.0.2.52")); state != ExtenderStateActive {
		t.Fatalf("state = %s after a refused revocation", state)
	}

	gatedBody := &protocol.ExtenderRecordBody{
		PublicKey:     newTestExtenderKey(t),
		Addresses:     []*protocol.ExtenderAddress{testExtenderAddress("192.0.2.53")},
		TcpPort:       443,
		IssueTimeMs:   uint64(clock.Now().UnixMilli()),
		ExpireTimeMs:  uint64(clock.Now().Add(24 * time.Hour).UnixMilli()),
		NetworkHost:   testExtenderNetworkHost,
		DirectoryTier: ExtenderDirectoryTierGated,
	}
	gated, err := SignExtenderRecord(rootPrivateKey, gatedBody)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := directory.ApplyReleaseRecord(gated, directory.ResetGeneration()); !errors.Is(err, ErrPlatformSignatureRefused) || changed {
		t.Fatalf("a released record without a proof = %t, %v", changed, err)
	}
	gated.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRecord, gated.Body)
	if changed, err := directory.ApplyReleaseRecord(gated, directory.ResetGeneration()); err != nil || !changed {
		t.Fatalf("a proved released record = %t, %v", changed, err)
	}
}

// A record without its proof is the record: the root signature covers the
// body alone, so the copy a channel without proofs sends verifies.
func TestExtenderRecordWithoutPostQuantumProofVerifies(t *testing.T) {
	signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	record := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.61", clock.Now())
	stripped := ExtenderRecordWithoutPostQuantumProof(record)
	if len(stripped.PostQuantumProof) != 0 || len(record.PostQuantumProof) == 0 {
		t.Fatal("the proof was not stripped from a copy, or was stripped from the record")
	}
	if _, err := directory.RootKeys().VerifyRecord(stripped); err != nil {
		t.Fatalf("the stripped record: %v", err)
	}
	message := ExtenderGossipMessageWithoutPostQuantumProof(&protocol.ExtenderGossipMessage{
		Message: &protocol.ExtenderGossipMessage_Record{Record: record},
	})
	if len(message.GetRecord().PostQuantumProof) != 0 {
		t.Fatal("the gossip message kept its proof")
	}
	plain := ExtenderRecordWithoutPostQuantumProof(stripped)
	if plain != stripped {
		t.Fatal("a record without a proof was copied")
	}
}

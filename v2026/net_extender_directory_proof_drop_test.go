package connect

// The directory holds each record and revocation without its post-quantum
// proof once the proof is checked (G8, owner decision 2026-12-17), unless a
// feed serves the directory's proofs to others. The memory bound is
// net_extender_directory_proof_drop_memory_test.go's.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The proof bytes `message`, an ExtenderRecord's or an ExtenderRevocation's
// encoding, carries in field 4, whatever else it carries.
func testEncodedProofByteCount(t *testing.T, messageBytes []byte) int {
	t.Helper()
	byteCount := 0
	for b := messageBytes; 0 < len(b); {
		number, wireType, n := protowire.ConsumeField(b)
		if n < 0 {
			t.Fatalf("a stored message does not parse: %v", protowire.ParseError(n))
		}
		if number == 4 && wireType == protowire.BytesType {
			_, _, tagLen := protowire.ConsumeTag(b)
			value, _ := protowire.ConsumeBytes(b[tagLen:])
			byteCount += len(value)
		}
		b = b[n:]
	}
	return byteCount
}

// A directory over `stateBytes` that trusts the root of `rootPrivateKey`, as
// the next start of the process that stored them builds it.
func newTestProofDropRestartedDirectory(
	t *testing.T,
	clock *testClock,
	rootPrivateKey ed25519.PrivateKey,
	store ExtenderDirectoryStore,
	configure func(settings *ExtenderDirectorySettings),
) *ExtenderDirectory {
	t.Helper()
	settings := DefaultExtenderDirectorySettings()
	settings.Now = clock.Now
	settings.NetworkHosts = []string{testExtenderNetworkHost}
	settings.Store = store
	if configure != nil {
		configure(settings)
	}
	ctx, cancel := context.WithCancel(context.Background())
	directory := NewExtenderDirectory(ctx, settings)
	directory.SetRootKeys(NewExtenderRootKeySet(rootPrivateKey.Public().(ed25519.PublicKey)))
	t.Cleanup(func() {
		directory.Close()
		cancel()
	})
	return directory
}

// The held record and revocation of one key, and their outcomes.
func testHeldMessages(directory *ExtenderDirectory, publicKey []byte) (*protocol.ExtenderRecord, string, *protocol.ExtenderRevocation, string) {
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	keyRecord := directory.keyHexRecords[hex.EncodeToString(publicKey)]
	if keyRecord == nil {
		return nil, "", nil, ""
	}
	return keyRecord.record, keyRecord.recordPostQuantumOutcome, keyRecord.revocation, keyRecord.revocationPostQuantumOutcome
}

func testRecordPublicKey(t *testing.T, record *protocol.ExtenderRecord) []byte {
	t.Helper()
	body := &protocol.ExtenderRecordBody{}
	if err := proto.Unmarshal(record.Body, body); err != nil {
		t.Fatal(err)
	}
	return body.PublicKey
}

// A PQ-on client checks each record's and revocation's proof as it arrives and
// counts the outcome as it always did, and applies in log mode whatever the
// outcome; what it holds, and stores, is each message without its proof and
// with the outcome of its check, and a start reads the outcomes back. The
// caller's message keeps its proof.
func TestExtenderDirectoryDropsThePostQuantumProofOnceChecked(t *testing.T) {
	signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
	})
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signer.certificate})
	directory.SetPostQuantumPolicy(policy)

	verified := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.81", clock.Now())
	bad := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.82", clock.Now())
	bad.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRecord, []byte("another body"))
	missing := signTestRecordWithProof(t, directory, rootPrivateKey, nil, "192.0.2.83", clock.Now())
	revoked := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.84", clock.Now())
	revocation := signTestRevocation(t, rootPrivateKey, testRecordPublicKey(t, revoked), clock.Now().Add(time.Minute))
	revocation.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRevocation, revocation.Body)

	cases := []struct {
		record  *protocol.ExtenderRecord
		ip      string
		outcome string
	}{
		{record: verified, ip: "192.0.2.81", outcome: PlatformAuthOutcomeVerified},
		{record: bad, ip: "192.0.2.82", outcome: protocol.PlatformAuthReasonSignature},
		{record: missing, ip: "192.0.2.83", outcome: PlatformAuthOutcomeUnavailable},
		{record: revoked, ip: "192.0.2.84", outcome: PlatformAuthOutcomeVerified},
	}
	for _, c := range cases {
		proof := bytes.Clone(c.record.PostQuantumProof)
		if changed, err := directory.ApplyRecord(c.record, ExtenderSourceFeed); err != nil || !changed {
			t.Fatalf("%s: apply = %t, %v (log mode)", c.ip, changed, err)
		}
		if !bytes.Equal(c.record.PostQuantumProof, proof) {
			t.Fatalf("%s: the caller's record lost its proof", c.ip)
		}
	}
	if changed, err := directory.ApplyRevocationSource(revocation, ExtenderSourceFeed); err != nil || !changed {
		t.Fatalf("revocation = %t, %v", changed, err)
	}
	if len(revocation.PostQuantumProof) == 0 {
		t.Fatal("the caller's revocation lost its proof")
	}

	// the counts are the check's, as before
	for outcome, count := range map[string]uint64{
		PlatformAuthOutcomeVerified:          3,
		protocol.PlatformAuthReasonSignature: 1,
		PlatformAuthOutcomeUnavailable:       1,
	} {
		if got := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, outcome); got != count {
			t.Errorf("directory_%s = %d, expected %d (%v)", outcome, got, count, policy.Stats().Outcomes)
		}
	}
	for _, c := range cases {
		held, outcome, _, _ := testHeldMessages(directory, testRecordPublicKey(t, c.record))
		if held == nil || len(held.PostQuantumProof) != 0 {
			t.Fatalf("%s: the held record is %v, expected one without its proof", c.ip, held)
		}
		if !proto.Equal(held, ExtenderRecordWithoutPostQuantumProof(c.record)) {
			t.Errorf("%s: the held record is not the one applied without its proof", c.ip)
		}
		if outcome != c.outcome {
			t.Errorf("%s: held with outcome %q, expected %q", c.ip, outcome, c.outcome)
		}
	}
	if state := testDirectoryState(t, directory, netip.MustParseAddr("192.0.2.82")); state != ExtenderStateActive {
		t.Errorf("a record that failed its check in log mode is %s, expected active", state)
	}
	if state := testDirectoryState(t, directory, netip.MustParseAddr("192.0.2.84")); state != ExtenderStateRevoked {
		t.Errorf("the revoked record is %s", state)
	}
	_, _, heldRevocation, revocationOutcome := testHeldMessages(directory, testRecordPublicKey(t, revoked))
	if heldRevocation == nil || len(heldRevocation.PostQuantumProof) != 0 || revocationOutcome != PlatformAuthOutcomeVerified {
		t.Fatalf("the held revocation is %v with outcome %q, expected one without its proof, verified", heldRevocation, revocationOutcome)
	}

	// the store holds no proof, and each outcome
	directory.Close()
	_, stateBytes := store.counts()
	state := &extenderDirectoryStoreState{}
	if err := json.Unmarshal(stateBytes, state); err != nil {
		t.Fatal(err)
	}
	storedOutcomes := map[string][2]string{}
	for _, storeRecord := range state.Records {
		if proofByteCount := testEncodedProofByteCount(t, storeRecord.Record) + testEncodedProofByteCount(t, storeRecord.Revocation); proofByteCount != 0 {
			t.Fatalf("%s: the store holds %d proof bytes", storeRecord.PublicKey, proofByteCount)
		}
		storedOutcomes[storeRecord.PublicKey] = [2]string{storeRecord.RecordPostQuantum, storeRecord.RevocationPostQuantum}
	}
	if outcomes := storedOutcomes[hex.EncodeToString(testRecordPublicKey(t, revoked))]; outcomes != [2]string{PlatformAuthOutcomeVerified, PlatformAuthOutcomeVerified} {
		t.Errorf("the revoked identity is stored with outcomes %q", outcomes)
	}

	// and a start reads the outcomes back
	loaded := newTestProofDropRestartedDirectory(t, clock, rootPrivateKey, &testProofDropStore{stateBytes: stateBytes}, nil)
	for _, c := range cases {
		held, outcome, _, _ := testHeldMessages(loaded, testRecordPublicKey(t, c.record))
		if held == nil || len(held.PostQuantumProof) != 0 || outcome != c.outcome {
			t.Errorf("%s: loaded %v with outcome %q, expected the record without its proof, %s", c.ip, held, outcome, c.outcome)
		}
	}
	if _, _, loadedRevocation, outcome := testHeldMessages(loaded, testRecordPublicKey(t, revoked)); loadedRevocation == nil || outcome != PlatformAuthOutcomeVerified {
		t.Errorf("loaded revocation %v with outcome %q", loadedRevocation, outcome)
	}
	if loaded.promptSavePending() {
		t.Error("a load with no proof to drop is a change to save")
	}
}

// A start reads an envelope an earlier build stored, each message whole with
// its proof: it holds each without its proof -- a field this build does not
// know kept, and a message whose base64 the envelope escapes decoded as
// encoding/json decodes it -- and the load is a change, whose save writes the
// envelope of the same messages without their proofs.
func TestExtenderDirectoryDropsTheProofsAnEarlierBuildStored(t *testing.T) {
	signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)

	plain := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.91", clock.Now())
	escaped := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.92", clock.Now())
	unknown := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.93", clock.Now())
	revokedRecord := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.94", clock.Now())
	revocation := signTestRevocation(t, rootPrivateKey, testRecordPublicKey(t, revokedRecord), clock.Now().Add(time.Minute))
	revocation.PostQuantumProof = signer.prove(t, protocol.ExtenderDirectoryKindRevocation, revocation.Body)

	marshal := func(message proto.Message) []byte {
		messageBytes, err := proto.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		return messageBytes
	}
	// a field a newer build added, after the proof
	unknownField := protowire.AppendBytes(protowire.AppendTag(nil, 9, protowire.BytesType), []byte("a newer field"))
	unknownBytes := append(marshal(unknown), unknownField...)

	state := &extenderDirectoryStoreState{
		Version:   ExtenderDirectoryStoreVersion,
		Records:   []*extenderDirectoryStoreRecord{},
		Addresses: []*extenderDirectoryStoreAddress{},
	}
	for i, storeRecord := range []*extenderDirectoryStoreRecord{
		{PublicKey: hex.EncodeToString(testRecordPublicKey(t, plain)), Record: marshal(plain)},
		{PublicKey: hex.EncodeToString(testRecordPublicKey(t, escaped)), Record: marshal(escaped)},
		{PublicKey: hex.EncodeToString(testRecordPublicKey(t, unknown)), Record: unknownBytes},
		{PublicKey: hex.EncodeToString(testRecordPublicKey(t, revokedRecord)), Record: marshal(revokedRecord), Revocation: marshal(revocation)},
	} {
		state.Records = append(state.Records, storeRecord)
		// a record's address, without which the load prunes its identity
		state.Addresses = append(state.Addresses, &extenderDirectoryStoreAddress{
			Ip:        netip.AddrFrom4([4]byte{192, 0, 2, byte(91 + i)}).String(),
			Source:    ExtenderSourceFeed,
			PublicKey: storeRecord.PublicKey,
			AddTimeMs: extenderTimeMs(clock.Now()),
		})
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	// json escapes a solidus only when asked; an envelope that does still
	// decodes
	escapedBase64 := base64.StdEncoding.EncodeToString(marshal(escaped))
	if !strings.Contains(escapedBase64, "/") {
		t.Fatal("the escaped record's base64 has no solidus to escape")
	}
	stateBytes = bytes.Replace(stateBytes, []byte(escapedBase64), []byte(strings.ReplaceAll(escapedBase64, "/", `\/`)), 1)

	store := &testProofDropStore{stateBytes: stateBytes}
	loaded := newTestProofDropRestartedDirectory(t, clock, rootPrivateKey, store, func(settings *ExtenderDirectorySettings) {
		settings.SaveTimeout = time.Hour
	})
	expectUnknown := proto.Clone(unknown).(*protocol.ExtenderRecord)
	expectUnknown.PostQuantumProof = nil
	if err := (proto.UnmarshalOptions{Merge: true}).Unmarshal(unknownField, expectUnknown); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		record *protocol.ExtenderRecord
		expect *protocol.ExtenderRecord
	}{
		{name: "plain", record: plain, expect: ExtenderRecordWithoutPostQuantumProof(plain)},
		{name: "escaped", record: escaped, expect: ExtenderRecordWithoutPostQuantumProof(escaped)},
		{name: "unknown", record: unknown, expect: expectUnknown},
		{name: "revoked", record: revokedRecord, expect: ExtenderRecordWithoutPostQuantumProof(revokedRecord)},
	} {
		held, outcome, _, _ := testHeldMessages(loaded, testRecordPublicKey(t, c.record))
		if held == nil || len(held.PostQuantumProof) != 0 || !proto.Equal(held, c.expect) || outcome != "" {
			t.Errorf("%s: loaded %v with outcome %q, expected the record without its proof and no outcome", c.name, held, outcome)
		}
	}
	_, _, heldRevocation, _ := testHeldMessages(loaded, testRecordPublicKey(t, revokedRecord))
	if heldRevocation == nil || !proto.Equal(heldRevocation, ExtenderRevocationWithoutPostQuantumProof(revocation)) {
		t.Errorf("loaded revocation %v, expected the revocation without its proof", heldRevocation)
	}
	if testDirectoryHeldProofByteCount(loaded) != 0 {
		t.Fatal("the loaded directory holds proof bytes")
	}
	if !loaded.promptSavePending() {
		t.Fatal("a load that dropped proofs is no change to save")
	}

	loaded.save()
	assertTestSameBytes(t, "the save after the load", store.bytes(), testExtenderDirectoryJsonEnvelope(t, loaded))
	saved := &extenderDirectoryStoreState{}
	if err := json.Unmarshal(store.bytes(), saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Records) != 4 {
		t.Fatalf("saved identities = %d, expected 4", len(saved.Records))
	}
	for _, storeRecord := range saved.Records {
		if proofByteCount := testEncodedProofByteCount(t, storeRecord.Record) + testEncodedProofByteCount(t, storeRecord.Revocation); proofByteCount != 0 {
			t.Fatalf("%s: the save holds %d proof bytes", storeRecord.PublicKey, proofByteCount)
		}
	}
}

// A directory a feed serves (ServePostQuantumProofs, the extender role) keeps
// the proofs of what it applies while any feed serves it, gives them to its
// subscribers and its sample, and stores them; once the last feed is gone,
// what it applies is held without its proof again. A directory built to be
// served (KeepPostQuantumProofs) loads the stored proofs, and one that is
// not drops them.
func TestExtenderDirectoryServedByAFeedKeepsThePostQuantumProofs(t *testing.T) {
	signer := newPlatformSignatureTestSigner(t, platformAuthTestKey(t, 0x01), 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	clock := newTestClock()
	store := &testProofDropStore{}
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
	})
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signer.certificate})
	directory.SetPostQuantumPolicy(policy)

	releaseFirst := directory.ServePostQuantumProofs()
	releaseSecond := directory.ServePostQuantumProofs()
	messages, unsubscribe := directory.Subscribe()
	defer unsubscribe()

	served := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.101", clock.Now())
	if changed, err := directory.ApplyRecord(served, ExtenderSourceGossip); err != nil || !changed {
		t.Fatalf("apply = %t, %v", changed, err)
	}
	held, outcome, _, _ := testHeldMessages(directory, testRecordPublicKey(t, served))
	if held == nil || !bytes.Equal(held.PostQuantumProof, served.PostQuantumProof) || outcome != PlatformAuthOutcomeVerified {
		t.Fatalf("a served directory holds %v with outcome %q, expected the record with its proof, verified", held, outcome)
	}
	if published := <-messages; !bytes.Equal(published.GetRecord().GetPostQuantumProof(), served.PostQuantumProof) {
		t.Fatal("the subscriber was given the record without its proof")
	}
	sample := directory.SampleRecords(8, nil, nil)
	if len(sample) != 1 || !bytes.Equal(sample[0].GetRecord().GetPostQuantumProof(), served.PostQuantumProof) {
		t.Fatalf("the sample is %v, expected the record with its proof", sample)
	}

	// one feed of two gone, its release called twice: still served
	releaseFirst()
	releaseFirst()
	stillServed := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.102", clock.Now())
	if _, err := directory.ApplyRecord(stillServed, ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	if held, _, _, _ := testHeldMessages(directory, testRecordPublicKey(t, stillServed)); held == nil || len(held.PostQuantumProof) == 0 {
		t.Fatal("a directory one feed still serves dropped a proof")
	}

	// the last feed gone
	releaseSecond()
	unserved := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.103", clock.Now())
	if _, err := directory.ApplyRecord(unserved, ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	if held, outcome, _, _ := testHeldMessages(directory, testRecordPublicKey(t, unserved)); held == nil || len(held.PostQuantumProof) != 0 || outcome != PlatformAuthOutcomeVerified {
		t.Fatalf("a directory no feed serves holds %v with outcome %q, expected the record without its proof", held, outcome)
	}

	// the store holds the proofs the served directory kept
	directory.Close()
	stateBytes := bytes.Clone(store.bytes())
	keeping := newTestProofDropRestartedDirectory(t, clock, rootPrivateKey, &testProofDropStore{stateBytes: stateBytes}, func(settings *ExtenderDirectorySettings) {
		settings.KeepPostQuantumProofs = true
	})
	for _, record := range []*protocol.ExtenderRecord{served, stillServed} {
		if held, _, _, _ := testHeldMessages(keeping, testRecordPublicKey(t, record)); held == nil || !bytes.Equal(held.PostQuantumProof, record.PostQuantumProof) {
			t.Fatal("a directory built to be served did not load a stored proof")
		}
	}
	if keeping.promptSavePending() {
		t.Error("a load that keeps the proofs is a change to save")
	}
	dropping := newTestProofDropRestartedDirectory(t, clock, rootPrivateKey, &testProofDropStore{stateBytes: stateBytes}, nil)
	if testDirectoryHeldRecordCount(dropping) != 3 || testDirectoryHeldProofByteCount(dropping) != 0 {
		t.Fatal("a directory no feed serves loaded the stored proofs")
	}
}

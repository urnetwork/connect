package connect

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
)

// Registration v2 golden vectors, produced by the canonical implementation
// (sn protocol.SignClientKeyRegistrationV2, TestClientKeyRegistrationV2GoldenVector)
// with the golden signer: generation 3 is the v1 -> v2 step after
// goldenClientKeyG2, generation 4 a v2 rotation, and N1 a client first
// registered under v2. The server's reproduction pins the same bytes.
const (
	goldenClientKeyV2G3        = `{"schema":"urnetwork-client-key-registration-v2","domain":{"chain_id":945,"genesis_hash":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32],"netuid":521,"coordinator":"0x00112233445566778899aabbccddeeff00112233","settlement_vault":"0x445566778899aabbccddeeff0011223344556677","deployment_id_hash":[2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33],"policy_hash":[3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34],"no_id":7},"client_id":[16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31],"generation":3,"present":true,"public_key":[96,97,98,99,100,101,102,103,104,105,106,107,108,109,110,111,112,113,114,115,116,117,118,119,120,121,122,123,124,125,126,127],"previous_hash":[67,145,233,39,131,4,186,176,131,112,36,210,184,215,103,172,251,227,46,175,230,194,233,43,73,131,248,200,124,172,216,125],"effective_boundary":{"epoch":4,"block":1003,"hash":[64,65,66,67,68,69,70,71,72,73,74,75,76,77,78,79,80,81,82,83,84,85,86,87,88,89,90,91,92,93,94,95]},"signer":"0xf2fdd092e615e638930d31467ededb0fd15696b0","signature":[158,129,147,22,77,94,222,233,142,197,251,3,66,209,128,194,54,192,237,88,158,38,136,48,148,178,78,119,178,11,249,186,60,224,45,42,86,188,20,72,187,23,37,89,191,217,141,174,142,93,179,19,236,112,100,83,235,236,156,73,19,88,138,113,0]}`
	goldenClientKeyV2G4        = `{"schema":"urnetwork-client-key-registration-v2","domain":{"chain_id":945,"genesis_hash":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32],"netuid":521,"coordinator":"0x00112233445566778899aabbccddeeff00112233","settlement_vault":"0x445566778899aabbccddeeff0011223344556677","deployment_id_hash":[2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33],"policy_hash":[3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34],"no_id":7},"client_id":[16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31],"generation":4,"present":true,"public_key":[128,129,130,131,132,133,134,135,136,137,138,139,140,141,142,143,144,145,146,147,148,149,150,151,152,153,154,155,156,157,158,159],"previous_hash":[11,117,143,111,211,198,193,199,125,109,255,145,55,67,207,8,168,76,216,161,52,28,140,15,174,122,161,85,183,24,4,87],"effective_boundary":{"epoch":5,"block":1004,"hash":[64,65,66,67,68,69,70,71,72,73,74,75,76,77,78,79,80,81,82,83,84,85,86,87,88,89,90,91,92,93,94,95]},"signer":"0xf2fdd092e615e638930d31467ededb0fd15696b0","signature":[184,36,22,232,9,163,135,51,70,195,17,114,250,82,54,153,250,17,36,148,48,64,144,253,97,172,13,54,220,58,70,96,67,89,13,188,133,227,103,34,101,4,203,202,164,152,170,240,47,24,217,0,211,78,210,145,201,71,73,180,81,10,20,58,0]}`
	goldenClientKeyV2N1        = `{"schema":"urnetwork-client-key-registration-v2","domain":{"chain_id":945,"genesis_hash":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32],"netuid":521,"coordinator":"0x00112233445566778899aabbccddeeff00112233","settlement_vault":"0x445566778899aabbccddeeff0011223344556677","deployment_id_hash":[2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33],"policy_hash":[3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34],"no_id":7},"client_id":[48,49,50,51,52,53,54,55,56,57,58,59,60,61,62,63],"generation":1,"present":true,"public_key":[160,161,162,163,164,165,166,167,168,169,170,171,172,173,174,175,176,177,178,179,180,181,182,183,184,185,186,187,188,189,190,191],"previous_hash":[0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0],"effective_boundary":{"epoch":5,"block":1004,"hash":[64,65,66,67,68,69,70,71,72,73,74,75,76,77,78,79,80,81,82,83,84,85,86,87,88,89,90,91,92,93,94,95]},"signer":"0xf2fdd092e615e638930d31467ededb0fd15696b0","signature":[234,55,103,141,144,57,168,209,242,207,31,241,46,173,76,172,12,195,233,143,159,70,148,151,62,186,178,163,213,27,64,80,26,114,13,73,101,246,24,219,152,112,36,11,180,71,54,46,61,246,58,254,233,197,211,217,164,157,247,76,116,44,62,254,0]}`
	goldenClientKeyV2G3Digest  = "0d8df4efdcfe9d0faa5d7199d23d50505150b59312dc18dd6baba3fc0d33c60a"
	goldenClientKeyV2G3Content = "0b758f6fd3c6c1c77d6dff913743cf08a84cd8a1341c8c0fae7aa155b7180457"
	goldenClientKeyV2G4Content = "f0dfee7cb89c130b7b4662ebae8d801e5455117e44362b68fadae903f48bec69"
	goldenClientKeyV2N1Content = "e9886ddbfc64f51a87425b1f0fe22eb558af747e710b349e813d7c8a4b4e3a76"
)

func goldenClientKeyV2Chain(t *testing.T, encoded ...string) [][]byte {
	t.Helper()
	history := [][]byte{}
	for _, registration := range encoded {
		history = append(history, []byte(registration))
	}
	return history
}

// The reproduction reads, hashes and re-encodes the canonical v2 bytes
// exactly, and they name no network.
func TestClientKeyRegistrationV2GoldenVectors(t *testing.T) {
	for _, golden := range []struct{ encoded, content string }{
		{goldenClientKeyV2G3, goldenClientKeyV2G3Content},
		{goldenClientKeyV2G4, goldenClientKeyV2G4Content},
		{goldenClientKeyV2N1, goldenClientKeyV2N1Content},
	} {
		registration, err := decodeClientKeyRegistration([]byte(golden.encoded))
		if err != nil || !registration.isV2() || registration.NetworkID != ([16]byte{}) {
			t.Fatalf("decode v2 golden: %v", err)
		}
		if err := registration.VerifySignature(); err != nil {
			t.Fatalf("verify v2 golden signature: %s", err)
		}
		contentHash, err := registration.ContentHash()
		if err != nil || hex.EncodeToString(contentHash[:]) != golden.content {
			t.Fatalf("v2 content hash %x, %v", contentHash, err)
		}
		remarshalled, err := json.Marshal(registration)
		if err != nil || string(remarshalled) != golden.encoded {
			t.Fatalf("v2 re-marshal is not byte-identical: %v\n got %s\nwant %s", err, remarshalled, golden.encoded)
		}
		if strings.Contains(golden.encoded, "network_id") {
			t.Fatal("a v2 registration names a network")
		}
	}
	g3, err := decodeClientKeyRegistration([]byte(goldenClientKeyV2G3))
	if err != nil {
		t.Fatal(err)
	}
	digest, err := g3.Digest()
	if err != nil || hex.EncodeToString(digest[:]) != goldenClientKeyV2G3Digest {
		t.Fatalf("v2 signing digest %x, %v", digest, err)
	}
	// the v1 golden vectors still re-encode exactly
	g2, err := decodeClientKeyRegistration([]byte(goldenClientKeyG2))
	if err != nil {
		t.Fatal(err)
	}
	if remarshalled, err := json.Marshal(g2); err != nil || string(remarshalled) != goldenClientKeyG2 {
		t.Fatalf("v1 re-marshal changed: %v", err)
	}
	if err := g3.follows(&g2); err != nil {
		t.Fatalf("the golden step does not follow the golden v1 head: %s", err)
	}
}

// A chain read whole, v1 generations then the step and v2 after it, verifies
// to the v2 head.
func TestClientKeyHistoryVerifiesTheV2Step(t *testing.T) {
	history := goldenClientKeyV2Chain(t, goldenClientKeyG1, goldenClientKeyG2, goldenClientKeyV2G3, goldenClientKeyV2G4)
	head, pin, err := VerifyClientKeyHistory(goldenClientKeyId(), history, goldenClientKeyPolicy(t))
	if err != nil || head.Generation != 4 || !head.isV2() || pin.Generation != 4 || pin.PublicKey != head.PublicKey {
		t.Fatalf("verify v1 + v2 chain: head %d pin %d: %v", head.Generation, pin.Generation, err)
	}
	// the head's hash is the v2 bytes' hash, which the post-quantum
	// attestation of the head covers
	headHash, err := head.ContentHash()
	if err != nil || hex.EncodeToString(headHash[:]) != goldenClientKeyV2G4Content {
		t.Fatalf("v2 head hash %x, %v", headHash, err)
	}
}

// Served from the step, a chain verifies with no pin, and against a pin at
// the v1 head the step re-states; a pin older than the v1 head re-anchors.
func TestClientKeyHistoryServedFromTheV2Step(t *testing.T) {
	served := goldenClientKeyV2Chain(t, goldenClientKeyV2G3, goldenClientKeyV2G4)
	if head, _, err := VerifyClientKeyHistory(goldenClientKeyId(), served, goldenClientKeyPolicy(t)); err != nil || head.Generation != 4 {
		t.Fatalf("served from the step: %v", err)
	}
	_, v1Head, err := VerifyClientKeyHistory(goldenClientKeyId(), goldenClientKeyHistory(), goldenClientKeyPolicy(t))
	if err != nil || v1Head.Generation != 2 {
		t.Fatalf("pin at the v1 head: %v", err)
	}
	_, v1First, err := VerifyClientKeyHistory(goldenClientKeyId(), goldenClientKeyHistory()[:1], goldenClientKeyPolicy(t))
	if err != nil || v1First.Generation != 1 {
		t.Fatalf("pin at v1 generation 1: %v", err)
	}
	for name, pin := range map[string]ClientKeyPin{"the v1 head": v1Head, "an older v1 generation": v1First} {
		policy := goldenClientKeyPolicy(t)
		policy.Pin = &pin
		head, next, err := VerifyClientKeyHistory(goldenClientKeyId(), served, policy)
		if err != nil || head.Generation != 4 || next.Generation != 4 {
			t.Fatalf("pin at %s: %v", name, err)
		}
	}
	// a pin at the v1 head names a key the step does not re-state
	substituted := v1Head
	substituted.PublicKey[0] ^= 1
	policy := goldenClientKeyPolicy(t)
	policy.Pin = &substituted
	if _, _, err := VerifyClientKeyHistory(goldenClientKeyId(), served, policy); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("a step re-stating another key than the pinned v1 head verified: %v", err)
	}
	// a pin at the step: a chain served from the generation after it would
	// have to re-state the pinned key, which a v2 rotation never does
	_, stepPin, err := VerifyClientKeyHistory(goldenClientKeyId(), served[:1], goldenClientKeyPolicy(t))
	if err != nil || stepPin.Generation != 3 {
		t.Fatalf("pin at the step: %v", err)
	}
	policy = goldenClientKeyPolicy(t)
	policy.Pin = &stepPin
	if _, _, err := VerifyClientKeyHistory(goldenClientKeyId(), served[1:], policy); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("a v2 chain served past the pinned step verified: %v", err)
	}
	// and the pinned step itself still verifies the whole served chain
	if _, _, err := VerifyClientKeyHistory(goldenClientKeyId(), served, policy); err != nil {
		t.Fatalf("pin at the step against the served chain: %v", err)
	}
}

// A v1 chain is never served from past generation 1, and a client first
// registered under v2 starts at generation 1.
func TestClientKeyHistoryV2StartsAndSuffixes(t *testing.T) {
	if _, _, err := VerifyClientKeyHistory(goldenClientKeyId(), goldenClientKeyHistory()[1:], goldenClientKeyPolicy(t)); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("a v1 chain served from generation 2 verified: %v", err)
	}
	n1, err := decodeClientKeyRegistration([]byte(goldenClientKeyV2N1))
	if err != nil {
		t.Fatal(err)
	}
	head, pin, err := VerifyClientKeyHistory(Id(n1.ClientID), goldenClientKeyV2Chain(t, goldenClientKeyV2N1), goldenClientKeyPolicy(t))
	if err != nil || head.Generation != 1 || pin.Generation != 1 {
		t.Fatalf("a client first registered under v2: %v", err)
	}
	if _, _, err := VerifyClientKeyHistory(goldenClientKeyId(), goldenClientKeyV2Chain(t, goldenClientKeyV2N1), goldenClientKeyPolicy(t)); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("another client's v2 history verified: %v", err)
	}
}

func (self *testClientKeySigner) signRegistrationV2(t *testing.T, registration ClientKeyRegistration) ClientKeyRegistration {
	t.Helper()
	registration.Schema = clientKeyRegistrationV2Schema
	registration.NetworkID = [16]byte{}
	registration.Signer = self.address
	digest, err := registration.Digest()
	if err != nil {
		t.Fatalf("v2 digest: %s", err)
	}
	registration.Signature = self.sign(t, digest)
	return registration
}

// The step re-states its v1 head and nothing returns to v1; a v2 record
// names no network.
func TestClientKeyRegistrationV2StepRules(t *testing.T) {
	signer := newTestClientKeySigner(t, goldenSignerPrivateKeyHex)
	chain := buildTestChain(t, signer, testClientId(), [][32]byte{testClientKeyPublicKey(0x50)})
	v1Head := chain[0]
	v1Hash, err := v1Head.ContentHash()
	if err != nil {
		t.Fatal(err)
	}
	step := ClientKeyRegistration{Domain: v1Head.Domain, ClientID: v1Head.ClientID, Generation: 2, Present: true, PublicKey: v1Head.PublicKey, PreviousHash: v1Hash, EffectiveBoundary: testClientKeyBoundary(1001)}
	signedStep := signer.signRegistrationV2(t, step)
	if err := signedStep.follows(&v1Head); err != nil {
		t.Fatalf("the step: %s", err)
	}
	changed := step
	changed.PublicKey = testClientKeyPublicKey(0x60)
	if err := signer.signRegistrationV2(t, changed).follows(&v1Head); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("a step changing the key followed its v1 head: %v", err)
	}
	stepHash, err := signedStep.ContentHash()
	if err != nil {
		t.Fatal(err)
	}
	back := signer.signRegistration(t, ClientKeyRegistration{Domain: v1Head.Domain, ClientID: v1Head.ClientID, NetworkID: v1Head.NetworkID, Generation: 3, Present: true, PublicKey: testClientKeyPublicKey(0x70), PreviousHash: stepHash, EffectiveBoundary: testClientKeyBoundary(1002)})
	if err := back.follows(&signedStep); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("a history returned from v2 to v1: %v", err)
	}
	rotation := signer.signRegistrationV2(t, ClientKeyRegistration{Domain: v1Head.Domain, ClientID: v1Head.ClientID, Generation: 3, Present: true, PublicKey: testClientKeyPublicKey(0x70), PreviousHash: stepHash, EffectiveBoundary: testClientKeyBoundary(1002)})
	if err := rotation.follows(&signedStep); err != nil {
		t.Fatalf("a v2 rotation: %s", err)
	}
	// a v2 record with a network has no digest and no encoding
	networked := signedStep
	networked.NetworkID = testClientKeyNetworkId()
	if _, err := networked.Digest(); err == nil {
		t.Fatal("a v2 record naming a network has a digest")
	}
	if _, err := json.Marshal(networked); err == nil {
		t.Fatal("a v2 record naming a network encoded")
	}
	encoded, err := json.Marshal(signedStep)
	if err != nil {
		t.Fatal(err)
	}
	withNetwork := strings.Replace(string(encoded), `"generation":`, `"network_id":[32,33,34,35,36,37,38,39,40,41,42,43,44,45,46,47],"generation":`, 1)
	if _, err := decodeClientKeyRegistration([]byte(withNetwork)); !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("a v2 record with a network_id decoded: %v", err)
	}
	// a v1 schema over v2 bytes is no v1 record
	renamed := strings.Replace(string(encoded), clientKeyRegistrationV2Schema, clientKeyRegistrationSchema, 1)
	if registration, err := decodeClientKeyRegistration([]byte(renamed)); err == nil && registration.VerifySignature() == nil {
		t.Fatal("v2 bytes renamed v1 verified")
	}
}

// Both installed history fetchers ask for registration v2.
func TestOperatorClientSettingsAsksForRegistrationV2Histories(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := newOperatorKeyApiForTest(t, "")
	api.publish(goldenClientKeyId(), nil, goldenClientKeyHistory())
	clientStrategy := newOperatorKeyApiTestStrategy(ctx)
	defer clientStrategy.Close()
	settings := NewOperatorClientSettings(nil, api.url(), clientStrategy)
	_, newHistoryFetcher := operatorKeyFetchersForTest(t, settings)
	if _, err := newHistoryFetcher(goldenClientKeyId())(ctx); err != nil {
		t.Fatal(err)
	}
	if settings.EncryptionSettings.NewPeerClientKeyHistoryResultFetcher == nil {
		t.Fatal("the history result fetcher was not installed")
	}
	if _, err := settings.EncryptionSettings.NewPeerClientKeyHistoryResultFetcher(goldenClientKeyId())(ctx); err != nil {
		t.Fatal(err)
	}
	queries := api.recordedQueries()
	if len(queries) != 2 {
		t.Fatalf("history requests %v, want 2", queries)
	}
	for _, query := range queries {
		values, err := url.ParseQuery(query)
		if err != nil || values.Get("registration") != "v2" || query != ClientKeyHistoryRegistrationV2Query {
			t.Fatalf("history request query %q does not ask for registration v2: %v", query, err)
		}
	}
}

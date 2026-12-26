package extender

import (
	"context"
	"crypto/ed25519"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// The probe gate of an extender wired to its directory as connectctl and the
// sdk wire it (ExtenderDirectory.ServeProbePeers), with the directory's caps
// in play (GEOMAP §2.4, D26).

// The space of the gate's directory.
const testVouchNetworkHost = "space.example"

// A directory of the gate under one root key, whose active cap is one record:
// a full apply evicts the first record of the rest, so each record applied
// evicts the one applied before it. Returns the directory, the root key and
// the gate's verifier.
func newTestVouchGateDirectory(t *testing.T) (*connect.ExtenderDirectory, ed25519.PrivateKey, func(publicKey []byte) bool) {
	t.Helper()
	seed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := connect.ExtenderPrivateKeyFromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	settings := connect.DefaultExtenderDirectorySettings()
	settings.NetworkHosts = []string{testVouchNetworkHost}
	settings.MaxActiveRecordCount = 1
	settings.Random = func() float64 {
		return 0
	}
	ctx, cancel := context.WithCancel(context.Background())
	directory := connect.NewExtenderDirectory(ctx, settings)
	directory.SetRootKeys(connect.NewExtenderRootKeySet(rootPrivateKey.Public().(ed25519.PublicKey)))
	verify, release := directory.ServeProbePeers()
	t.Cleanup(func() {
		release()
		directory.Close()
		cancel()
	})
	return directory, rootPrivateKey, verify
}

// Signs one record of the gate's space for a key at a documentation address.
func signTestVouchRecord(
	t *testing.T,
	rootPrivateKey ed25519.PrivateKey,
	publicKey ed25519.PublicKey,
	ip string,
	issueTime time.Time,
) *protocol.ExtenderRecord {
	t.Helper()
	record, err := connect.SignExtenderRecord(rootPrivateKey, &protocol.ExtenderRecordBody{
		PublicKey: publicKey,
		Addresses: []*protocol.ExtenderAddress{
			{Ip: ip, IpVersion: 4, Carriers: []string{connect.ExtenderCarrierTcp}},
		},
		TcpPort:      443,
		CountryCode:  "zz",
		IssueTimeMs:  uint64(issueTime.UnixMilli()),
		ExpireTimeMs: uint64(issueTime.Add(24 * time.Hour).UnixMilli()),
		NetworkHost:  testVouchNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// A peer whose record the gate's directory evicted for room is co-signed: the
// operator vouched for its key, and the record left for the cap, not for
// trust. A peer whose record never reached the directory is refused as an
// unknown pinger, and so is the evicted peer once a revocation of its record
// arrives. Before the vouched keys the gate asked whether the directory still
// held the record (IsActiveKey), and refused the evicted peer as an unknown
// pinger: with 512 records held of about 5.2k extenders, nine pings in ten.
func TestExtenderProbeGateAdmitsPeerEvictedByCap(t *testing.T) {
	directory, rootPrivateKey, verify := newTestVouchGateDirectory(t)
	fixture, publicKey, _ := newTestProbeFixture(t, func(settings *ExtenderSettings) {
		settings.ProbePeerVerifier = verify
		// this is about who the pinger is: two round trips of a busy machine
		// can differ by more than any tolerance (connectctl's command test)
		settings.ProbeRttTolerance = 24 * time.Hour
	})

	now := time.Now()
	evictedAttestor, evictedPublicKey, _ := newTestPeerAttestor(t)
	if _, err := directory.ApplyRecord(signTestVouchRecord(t, rootPrivateKey, evictedPublicKey, "203.0.113.1", now), connect.ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	_, heldPublicKey, _ := newTestPeerAttestor(t)
	if _, err := directory.ApplyRecord(signTestVouchRecord(t, rootPrivateKey, heldPublicKey, "203.0.113.2", now), connect.ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	if directory.IsActiveKey(evictedPublicKey) || !directory.IsActiveKey(heldPublicKey) {
		t.Fatal("the cap did not evict the first peer's record for the second's")
	}

	evicted := probeTestFixture(t, fixture, connect.ExtenderCarrierTcp, publicKey, evictedAttestor)
	if evicted.Outcome != connect.ExtenderPingCosigned || !evicted.Cosigned {
		t.Fatalf("the evicted peer came to %q reason %d (%v, %v)", evicted.Outcome, evicted.Reason, evicted.Verdict, evicted.VerdictErr)
	}
	if !connect.VerifyExtenderProbeVerdict(publicKey, evicted.Attestation, evicted.Verdict) {
		t.Fatal("the co-signature does not verify under the extender's key")
	}

	// a peer the operator never vouched for to this directory
	unknownAttestor, _, _ := newTestPeerAttestor(t)
	unknown := probeTestFixture(t, fixture, connect.ExtenderCarrierTcp, publicKey, unknownAttestor)
	if unknown.Outcome != connect.ExtenderPingRejected || unknown.Reason != connect.ExtenderProbeVerdictReasonUnknownPinger {
		t.Fatalf("the unknown peer came to %q reason %d", unknown.Outcome, unknown.Reason)
	}
	if err := waitForFixtureError(t, fixture, "probe gate"); !strings.Contains(err.Error(), "not an active peer") {
		t.Fatalf("refused for %v", err)
	}

	// the evicted peer, revoked after it left
	revocation, err := connect.SignExtenderRevocation(rootPrivateKey, &protocol.ExtenderRevocationBody{
		PublicKey:   evictedPublicKey,
		IssueTimeMs: uint64(now.Add(time.Second).UnixMilli()),
		NetworkHost: testVouchNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := directory.ApplyRevocation(revocation); err != nil {
		t.Fatal(err)
	}
	revoked := probeTestFixture(t, fixture, connect.ExtenderCarrierTcp, publicKey, evictedAttestor)
	if revoked.Outcome != connect.ExtenderPingRejected || revoked.Reason != connect.ExtenderProbeVerdictReasonUnknownPinger {
		t.Fatalf("the revoked peer came to %q reason %d", revoked.Outcome, revoked.Reason)
	}
}

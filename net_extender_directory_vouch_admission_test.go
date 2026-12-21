//go:build !js

package connect

import (
	"testing"
)

// The admission of peer extenders' pings by a target whose directory holds
// only a share of the fleet (GEOMAP §2.4, D26).

// Every peer's ping is admitted by a target whose directory holds a quarter of
// the fleet. The gossip mesh brings every one of 2048 peers' records to the
// target's directory, whose active cap of 512 keeps a quarter of them; the
// verifier the target's probe gate asks (ServeProbePeers) admits all 2048.
// Before the vouched keys the gate asked only for a held record, so it
// admitted the 512 the cap happened to keep and refused the other three in
// four as an unknown pinger: across the fleet the co-signed share fell to the
// cap's share of it, 12 % at 5.2k extenders.
func TestExtenderPeerPingAdmissionAboveCap(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxActiveRecordCount = 512
		// deterministic evictions, so the run is the same every time
		settings.Random = testSeededRandom(1221)
	})
	verify, release := directory.ServeProbePeers()
	defer release()

	const fleetCount = 2048
	capRecords := make([]*testCapRecord, 0, fleetCount)
	for i := range fleetCount {
		capRecord := signTestCapRecord(t, rootPrivateKey, clock.Now(), i, "")
		if _, err := directory.ApplyRecord(capRecord.record, ExtenderSourceGossip); err != nil {
			t.Fatal(err)
		}
		capRecords = append(capRecords, capRecord)
	}

	heldCount := 0
	admittedCount := 0
	for _, capRecord := range capRecords {
		if directory.IsActiveKey(capRecord.publicKey) {
			heldCount += 1
		}
		if verify(capRecord.publicKey) {
			admittedCount += 1
		}
	}
	t.Logf("%d peers: %d held by the target's directory, %d admitted by its gate", fleetCount, heldCount, admittedCount)
	if heldCount != 512 {
		t.Fatalf("the directory holds %d records, expected the cap's 512", heldCount)
	}
	// at least 99 %, which is every one here: nothing has expired or been
	// revoked, and the vouched keys hold the whole fleet
	if admittedCount*100 < fleetCount*99 {
		t.Fatalf("the gate admits %d of %d peers (%.1f %%), expected at least 99 %%",
			admittedCount, fleetCount, 100*float64(admittedCount)/float64(fleetCount))
	}
	if admittedCount != fleetCount {
		t.Fatalf("the gate admits %d of %d peers, expected every one", admittedCount, fleetCount)
	}
}

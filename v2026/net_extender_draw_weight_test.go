package connect

import (
	"crypto/ed25519"
	mathrand "math/rand/v2"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The draw ordered by the path weight within each class (EXTENDER.md E8; owner
// 2026-11-29, "Within each class"): the gated preference's classes and verified
// before unverified still lead; inside a class the greater path weight comes
// first in the hinted continent's place, and measured latency orders the
// extenders it places alike. With no direction -- no point for this client or
// the platform -- the draw is the hinted continent's, as it was.

// A signed record of one country and continent, of the open tier or the gated.
func signTestDrawRecord(
	t *testing.T,
	rootPrivateKey ed25519.PrivateKey,
	clock *testClock,
	countryCode string,
	continentCode string,
	directoryTier int,
	ip string,
) *protocol.ExtenderRecord {
	t.Helper()
	record, err := SignExtenderRecord(rootPrivateKey, &protocol.ExtenderRecordBody{
		PublicKey:     newTestExtenderKey(t),
		Addresses:     []*protocol.ExtenderAddress{testExtenderAddress(ip, ExtenderCarrierTcp)},
		TcpPort:       443,
		UdpPort:       443,
		DnsPort:       53,
		DnsTld:        "x.example.",
		CountryCode:   countryCode,
		ContinentCode: continentCode,
		IssueTimeMs:   uint64(clock.Now().UnixMilli()),
		ExpireTimeMs:  uint64(clock.Now().Add(14 * 24 * time.Hour).UnixMilli()),
		NetworkHost:   testExtenderNetworkHost,
		DirectoryTier: uint32(directoryTier),
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func testDrawIps(candidates []*ExtenderCandidate) []netip.Addr {
	ips := []netip.Addr{}
	for _, candidate := range candidates {
		ips = append(ips, candidate.Ip)
	}
	return ips
}

// Applies open records in ru (domestic to the client of these tests), fi (on
// the client's path to the platform), jp and br (off it), their continents
// stamped, and a manual address no record verifies; and gives each a latency
// sample but ru's that ranks them against the path: br and jp the fastest, fi
// slow. Returns the addresses in that order, the manual one last.
func applyTestDrawRecords(t *testing.T, directory *ExtenderDirectory, rootPrivateKey ed25519.PrivateKey, clock *testClock) []netip.Addr {
	t.Helper()
	entries := []struct {
		ip            string
		countryCode   string
		continentCode string
		latency       time.Duration
	}{
		{ip: "192.0.2.10", countryCode: "ru", continentCode: "EU"},
		{ip: "192.0.2.11", countryCode: "fi", continentCode: "EU", latency: 200 * time.Millisecond},
		{ip: "192.0.2.12", countryCode: "jp", continentCode: "AS", latency: 20 * time.Millisecond},
		{ip: "192.0.2.13", countryCode: "br", continentCode: "SA", latency: 10 * time.Millisecond},
	}
	ips := []netip.Addr{}
	for _, entry := range entries {
		record := signTestDrawRecord(t, rootPrivateKey, clock, entry.countryCode, entry.continentCode, ExtenderDirectoryTierOpen, entry.ip)
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		ip := netip.MustParseAddr(entry.ip)
		if 0 < entry.latency {
			directory.RecordLatency(ip, entry.latency, false)
		}
		ips = append(ips, ip)
	}
	manualIp := netip.MustParseAddr("192.0.2.20")
	directory.AddBootstrap(manualIp, ExtenderSourceManual)
	directory.RecordLatency(manualIp, 5*time.Millisecond, false)
	return append(ips, manualIp)
}

// With the operator's points the draw orders the verified class by the path
// weight: the domestic extender, unmeasured, before the one next door on the
// path, measured slow, before the far east and the far south, measured fast.
// The manual address, though the fastest of all, still comes after every
// verified one. Without the platform's point the draw is the hinted
// continent's and then latency's, as it was.
func TestExtenderDirectoryDrawOrdersAClassByThePathWeight(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	ips := applyTestDrawRecords(t, directory, rootPrivateKey, clock)
	ruIp, fiIp, jpIp, brIp, manualIp := ips[0], ips[1], ips[2], ips[3], ips[4]

	// the country and the continent alone, no platform: the continent's order
	directory.SetCountryHint("ru")
	directory.SetContinentHint("EU")
	if order := testDrawIps(directory.Candidates(4, 10)); !slices.Equal(order, []netip.Addr{fiIp, ruIp, brIp, jpIp, manualIp}) {
		t.Fatalf("draw without the platform = %v, expected the hinted continent's order %v", order, []netip.Addr{fiIp, ruIp, brIp, jpIp, manualIp})
	}

	directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)
	if order := testDrawIps(directory.Candidates(4, 10)); !slices.Equal(order, []netip.Addr{ruIp, fiIp, jpIp, brIp, manualIp}) {
		t.Fatalf("draw = %v, expected the path weight's order within the verified class %v", order, []netip.Addr{ruIp, fiIp, jpIp, brIp, manualIp})
	}
	// the verified-only draw is the same order without the manual address
	if order := testDrawIps(directory.VerifiedCandidates(4, 10)); !slices.Equal(order, []netip.Addr{ruIp, fiIp, jpIp, brIp}) {
		t.Fatalf("verified draw = %v", order)
	}
	// and from the east of the same country, by the hint's own point, the far
	// east is the nearer path
	directory.SetLocationHint("ru", testPathClientEast, nil)
	if order := testDrawIps(directory.Candidates(4, 10)); !slices.Equal(order, []netip.Addr{ruIp, jpIp, fiIp, brIp, manualIp}) {
		t.Fatalf("draw from the east = %v, expected %v", order, []netip.Addr{ruIp, jpIp, fiIp, brIp, manualIp})
	}
}

// Extenders the path weight places alike -- those of one country, at its
// point -- are ordered as the hinted continent's tier orders them: measured
// before unmeasured, then by latency.
func TestExtenderDirectoryDrawOrdersOneCountryByLatency(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	entries := []struct {
		ip      string
		latency time.Duration
	}{
		{ip: "192.0.2.31"},
		{ip: "192.0.2.32", latency: 90 * time.Millisecond},
		{ip: "192.0.2.33", latency: 30 * time.Millisecond},
	}
	for _, entry := range entries {
		record := signTestDrawRecord(t, rootPrivateKey, clock, "fi", "EU", ExtenderDirectoryTierOpen, entry.ip)
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		if 0 < entry.latency {
			directory.RecordLatency(netip.MustParseAddr(entry.ip), entry.latency, false)
		}
	}
	// a far extender, measured fastest, behind all three
	farRecord := signTestDrawRecord(t, rootPrivateKey, clock, "za", "AF", ExtenderDirectoryTierOpen, "192.0.2.34")
	if _, err := directory.ApplyRecord(farRecord, ExtenderSourceFeed); err != nil {
		t.Fatal(err)
	}
	directory.RecordLatency(netip.MustParseAddr("192.0.2.34"), 5*time.Millisecond, false)

	directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)
	expected := []netip.Addr{
		netip.MustParseAddr("192.0.2.33"),
		netip.MustParseAddr("192.0.2.32"),
		netip.MustParseAddr("192.0.2.31"),
		netip.MustParseAddr("192.0.2.34"),
	}
	if order := testDrawIps(directory.Candidates(4, 10)); !slices.Equal(order, expected) {
		t.Fatalf("draw = %v, expected one country by latency, then the far one: %v", order, expected)
	}
}

// Seeded random cases: extenders in random countries, verified or manual,
// measured or not, applied in random order. In every case each verified
// candidate comes before each unverified one; within a class the path weight
// never rises; and where it is equal, measured comes before unmeasured and
// latency never falls. So an on-path extender in a class is drawn ahead of an
// off-path one in the same class, whatever their samples, and never ahead of
// the class before it. The generator's seed is fixed, so the cases are the same
// in every run (CODESTYLE.md "Randomness": a deterministic generator belongs in
// a test).
func TestExtenderDirectoryDrawSeededSelection(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	random := mathrand.New(mathrand.NewPCG(1129, 31))
	countryCodes := []string{"ru", "fi", "se", "de", "tr", "jp", "sg", "br", "za", "us"}
	onPathAheadCount := 0
	for round := range 24 {
		clock := newTestClock()
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
		type testDrawEntry struct {
			ip          netip.Addr
			countryCode string
			verified    bool
			latency     time.Duration
		}
		entries := []*testDrawEntry{}
		for i := range 8 + random.IntN(8) {
			entry := &testDrawEntry{
				ip:          netip.AddrFrom4([4]byte{192, 0, 2, byte(1 + i)}),
				countryCode: countryCodes[random.IntN(len(countryCodes))],
				verified:    random.IntN(5) != 0,
			}
			if random.IntN(3) != 0 {
				entry.latency = time.Duration(5+random.IntN(400)) * time.Millisecond
			}
			entries = append(entries, entry)
		}
		random.Shuffle(len(entries), func(i int, j int) {
			entries[i], entries[j] = entries[j], entries[i]
		})
		ips := []netip.Addr{}
		for _, entry := range entries {
			if entry.verified {
				record := signTestDrawRecord(t, rootPrivateKey, clock, entry.countryCode, "", ExtenderDirectoryTierOpen, entry.ip.String())
				if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
					t.Fatal(err)
				}
			} else {
				directory.AddBootstrap(entry.ip, ExtenderSourceManual)
			}
			ips = append(ips, entry.ip)
		}
		for _, entry := range entries {
			if 0 < entry.latency {
				directory.RecordLatency(entry.ip, entry.latency, false)
			}
		}
		directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)

		candidates := directory.Candidates(4, len(entries))
		if len(candidates) != len(entries) {
			t.Fatalf("round %d: %d candidates, expected all %d", round, len(candidates), len(entries))
		}
		weights := directory.PathWeights(ips)
		for i := 1; i < len(candidates); i++ {
			a, b := candidates[i-1], candidates[i]
			if !a.Verified && b.Verified {
				t.Fatalf("round %d: unverified %s drawn before verified %s", round, a.Ip, b.Ip)
			}
			if a.Verified != b.Verified {
				continue
			}
			aWeight, bWeight := weights[a.Ip], weights[b.Ip]
			if aWeight < bWeight {
				t.Fatalf("round %d: %s (path weight %v) drawn before %s (%v) in the same class", round, a.Ip, aWeight, b.Ip, bWeight)
			}
			if aWeight == bWeight {
				if a.Latency == 0 && 0 < b.Latency {
					t.Fatalf("round %d: unmeasured %s drawn before measured %s at the same path weight", round, a.Ip, b.Ip)
				}
				if 0 < a.Latency && 0 < b.Latency && b.Latency < a.Latency {
					t.Fatalf("round %d: %s (%s) drawn before faster %s (%s) at the same path weight", round, a.Ip, a.Latency, b.Ip, b.Latency)
				}
			} else if b.Latency != 0 && (a.Latency == 0 || b.Latency < a.Latency) {
				// the path weight, not the sample, put the on-path one first
				onPathAheadCount += 1
			}
		}
	}
	if onPathAheadCount == 0 {
		t.Fatal("no case drew an on-path extender ahead of a faster off-path one; the cases test nothing")
	}
}

// With the gated preference on, the gated class still leads: while the policy
// attempts its gated records the draw holds them alone, in the path weight's
// order, and once it falls back the open records follow them, in theirs, the
// domestic open one too. The off-path records have the lower addresses and the
// faster samples, so no other key gives this order.
func TestExtenderDirectoryDrawKeepsTheGatedClassFirst(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	directory.SetGatedPreference(&ExtenderGatedPreferenceSettings{
		Enabled:        true,
		AttemptTimeout: time.Hour,
	})
	gatedOffPathIp := netip.MustParseAddr("192.0.2.41")
	gatedOnPathIp := netip.MustParseAddr("192.0.2.42")
	openOffPathIp := netip.MustParseAddr("192.0.2.43")
	openDomesticIp := netip.MustParseAddr("192.0.2.44")
	for _, entry := range []struct {
		ip          netip.Addr
		countryCode string
		latency     time.Duration
	}{
		{ip: gatedOffPathIp, countryCode: "br", latency: 10 * time.Millisecond},
		{ip: gatedOnPathIp, countryCode: "fi", latency: 200 * time.Millisecond},
	} {
		record := signTestDrawRecord(t, rootPrivateKey, clock, entry.countryCode, "", ExtenderDirectoryTierGated, entry.ip.String())
		if changed, err := directory.ApplyReleaseRecord(record, directory.ResetGeneration()); err != nil || !changed {
			t.Fatalf("the released record was not applied: changed=%t err=%v", changed, err)
		}
		directory.RecordLatency(entry.ip, entry.latency, false)
	}
	for _, entry := range []struct {
		ip          netip.Addr
		countryCode string
	}{
		{ip: openOffPathIp, countryCode: "jp"},
		{ip: openDomesticIp, countryCode: "ru"},
	} {
		record := signTestDrawRecord(t, rootPrivateKey, clock, entry.countryCode, "", ExtenderDirectoryTierOpen, entry.ip.String())
		if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
	}
	directory.RecordLatency(openOffPathIp, 20*time.Millisecond, false)
	directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)

	if order := testDrawIps(directory.ConnectCandidates([]int{4}, 10, false, nil)[0]); !slices.Equal(order, []netip.Addr{gatedOnPathIp, gatedOffPathIp}) {
		t.Fatalf("attempt draw = %v, expected the gated records alone, on the path first", order)
	}
	if !directory.AllowOpenForControlReach() {
		t.Fatal("the policy did not fall back to the open records")
	}
	expected := []netip.Addr{gatedOnPathIp, gatedOffPathIp, openDomesticIp, openOffPathIp}
	if order := testDrawIps(directory.ConnectCandidates([]int{4}, 10, false, nil)[0]); !slices.Equal(order, expected) {
		t.Fatalf("fallback draw = %v, expected the gated class first, each class in the path weight's order: %v", order, expected)
	}
}

// The strategy's first expansion dials what the draw puts first: the
// extender on the path, measured slow, rather than the one off it, measured
// fast -- which is what it dials without the operator's points.
func TestClientStrategyFirstExpansionDialsTheOnPathExtender(t *testing.T) {
	setTestNetworkCountryCode(t, "")
	onPathIp := netip.MustParseAddr("192.0.2.51")
	offPathIp := netip.MustParseAddr("192.0.2.52")
	expandFirst := func(withPoints bool) netip.Addr {
		clock := newTestClock()
		clientStrategy, directory, rootPrivateKey := newTestExtenderStrategy(t, clock, func(settings *ClientStrategySettings) {
			settings.ExpandExtenderProfileCount = 1
		})
		for _, entry := range []struct {
			ip          netip.Addr
			countryCode string
			latency     time.Duration
		}{
			{ip: onPathIp, countryCode: "fi", latency: 200 * time.Millisecond},
			{ip: offPathIp, countryCode: "br", latency: 10 * time.Millisecond},
		} {
			record := signTestDrawRecord(t, rootPrivateKey, clock, entry.countryCode, "", ExtenderDirectoryTierOpen, entry.ip.String())
			if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
				t.Fatal(err)
			}
			directory.RecordLatency(entry.ip, entry.latency, false)
		}
		if withPoints {
			directory.SetLocationHint("ru", testPathClientWest, testPathPlatform)
		}
		expandedDialers := clientStrategy.expandExtenderDialers()
		if len(expandedDialers) != 1 {
			t.Fatalf("dialers = %d, expected the one the expansion draws", len(expandedDialers))
		}
		return expandedDialers[0].extenderConfig.Ip
	}
	if ip := expandFirst(false); ip != offPathIp {
		t.Fatalf("first expansion without the points dialed %s, expected the faster %s", ip, offPathIp)
	}
	if ip := expandFirst(true); ip != onPathIp {
		t.Fatalf("first expansion dialed %s, expected the extender on the path %s", ip, onPathIp)
	}
}

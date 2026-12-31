package connect

import (
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

// Addresses that differ in nothing else are ordered by their text, which a sort
// compares without making it.

// The order of extenders that differ in nothing but their address is the order
// of its text, and a comparison writes none: a sort of 200 compares at least
// 199 times and wrote both addresses each time, so with the read's lists it
// made more than 398 objects.
func TestExtenderDirectoryDialOrderWritesNoText(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const count = 200
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	ips := testSnapshotIps(count)
	for _, ip := range ips {
		applyTestSnapshotRecord(t, directory, rootPrivateKey, newTestExtenderKey(t), clock.Now(), testExtenderAddress(ip))
	}
	slices.Sort(ips)
	var candidates []*ExtenderCandidate
	for _, order := range []struct {
		name string
		read func()
	}{
		{name: "candidates", read: func() { candidates = directory.VerifiedCandidates(0, 1) }},
		{name: "probe candidates", read: func() { candidates = directory.ProbeCandidates(0, 1, false) }},
	} {
		allocations := testing.AllocsPerRun(50, order.read)
		t.Logf("%s: %.0f objects", order.name, allocations)
		if len(candidates) != 1 || candidates[0].Ip.String() != ips[0] {
			t.Errorf("%s: %d read, the first is not %s", order.name, len(candidates), ips[0])
		}
		if 2*(count-1) <= allocations {
			t.Errorf("%s: the first of %d takes %.0f objects", order.name, count, allocations)
		}
	}
}

// Extenders that differ in nothing but their address are dialed, probed and
// evicted in the order of its text, in which 192.0.2.10 is before 192.0.2.2.
func TestExtenderDirectoryTiesFollowTheTextOfTheAddress(t *testing.T) {
	const count = 40
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.MaxAddressCount = count
	})
	ips := testSnapshotIps(count)
	for _, ip := range ips {
		applyTestSnapshotRecord(t, directory, rootPrivateKey, newTestExtenderKey(t), clock.Now(), testExtenderAddress(ip))
	}
	slices.Sort(ips)
	check := func(name string, candidates []*ExtenderCandidate, expectedIps []string) {
		t.Helper()
		candidateIps := []string{}
		for _, candidate := range candidates {
			candidateIps = append(candidateIps, candidate.Ip.String())
		}
		if !slices.Equal(candidateIps, expectedIps) {
			t.Errorf("%s: the order is\n%v\nexpected\n%v", name, candidateIps, expectedIps)
		}
	}
	check("dial order", directory.VerifiedCandidates(0, count), ips)
	check("probe order", directory.ProbeCandidates(0, count, false), ips)

	// each address past the cap evicts the first of those known as long
	clock.advance(time.Minute)
	for i := range 10 {
		directory.AddBootstrap(netip.MustParseAddr(fmt.Sprintf("203.0.113.%d", i+1)), ExtenderSourceDns)
		check(fmt.Sprintf("%d past the cap", i+1), directory.VerifiedCandidates(0, count), ips[i+1:])
	}
}

// The order of two valid addresses, which the directory's all are, is the order
// of their texts, for each family, a mapped address, a zone, and texts that
// begin the same.
func TestCompareIpTextIsTheOrderOfTheTexts(t *testing.T) {
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	// repeatable from the logged seed
	random := rand.New(rand.NewPCG(seed, 0))
	ips := []netip.Addr{}
	for _, ip := range []string{
		"192.0.2.1", "192.0.2.10", "192.0.2.100", "192.0.2.2", "192.0.2.20", "198.51.100.1", "203.0.113.9",
		"::", "::1", "2001:db8::", "2001:db8::1", "2001:db8::10", "2001:db8:0:1::1", "2001:db8:1::", "2001:db8:10::1",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"::ffff:192.0.2.1", "::ffff:192.0.2.10", "::ffff:255.255.255.255",
		"fe80::1%eth0", "fe80::1%eth1", "fe80::1",
		"fe80:1111:1111:1111:1111:1111:1111:1111%a-zone-that-makes-the-text-longer-than-any-address",
	} {
		ips = append(ips, netip.MustParseAddr(ip))
	}
	for range 200 {
		var ip4 [4]byte
		var ip16 [16]byte
		for i := range ip4 {
			ip4[i] = byte(random.IntN(256))
		}
		for i := range ip16 {
			// half the bytes zero, so the shortened forms are drawn too
			ip16[i] = byte(random.IntN(256) * random.IntN(2))
		}
		ips = append(ips, netip.AddrFrom4(ip4), netip.AddrFrom16(ip16))
	}
	for _, a := range ips {
		for _, b := range ips {
			if order, expected := compareIpText(a, b), strings.Compare(a.String(), b.String()); order != expected {
				t.Fatalf("%s and %s compare %d, their texts %d", a, b, order, expected)
			}
		}
	}
}

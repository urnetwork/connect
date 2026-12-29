package main

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// A feed that lists an address of connect.CfaaReputationExemptAddrs, a Telegram
// call endpoint or a resolver, must not put that address in the table: the
// reputation check runs before the endpoint exceptions, so the table entry
// would turn the exception or the resolver off on every provider. Everything
// else the feed listed around it stays blocked. An address inside an exempt
// range leaves with its whole range and is not counted here
// (TestFeedRangeAcrossAnExemptPrefixIsCutAtBothEnds).
func TestFeedListingAnExemptAddrLeavesItUnblocked(t *testing.T) {
	exemptAddrs := slices.DeleteFunc(connect.CfaaReputationExemptAddrs(), func(addr netip.Addr) bool {
		return slices.ContainsFunc(connect.CfaaReputationExemptPrefixes(), func(prefix netip.Prefix) bool {
			return prefix.Contains(addr)
		})
	})
	if len(exemptAddrs) == 0 {
		t.Fatal("no exempt addresses")
	}

	// each exempt address inside a listed block, as a feed lists a /24
	var ranges []iprange
	var ranges6 []ip6range
	exemptIpv4Count := uint64(0)
	exemptIpv6Count := uint64(0)
	for _, addr := range exemptAddrs {
		if addr.Is4() {
			ranges = append(ranges, prefixRange(addr, 24))
			exemptIpv4Count += 1
		} else {
			lo, hi := prefixBounds6(netip.PrefixFrom(addr, 120))
			ranges6 = append(ranges6, ip6range{lo: lo, hi: hi})
			exemptIpv6Count += 1
		}
	}
	if exemptIpv4Count == 0 || exemptIpv6Count == 0 {
		t.Fatalf("exempt addresses ipv4=%d ipv6=%d, want both families", exemptIpv4Count, exemptIpv6Count)
	}

	final, final6 := blockedRanges(ranges, ranges6)

	for _, addr := range exemptAddrs {
		if addr.Is4() {
			v := addrU32(addr)
			for _, r := range final {
				if r.lo <= v && v <= r.hi {
					t.Errorf("table holds exempt address %s in %s-%s", addr, u32Str(r.lo), u32Str(r.hi))
				}
			}
		} else {
			for _, r := range final6 {
				if r.lo.Compare(addr) <= 0 && addr.Compare(r.hi) <= 0 {
					t.Errorf("table holds exempt address %s in %s-%s", addr, r.lo, r.hi)
				}
			}
		}
	}

	// only the exempt addresses left the table: none of the listed blocks is
	// reserved space, so the listed coverage less the exempt count remains
	coverage := func(rs []iprange) uint64 {
		total := uint64(0)
		for _, r := range rs {
			total += uint64(r.hi-r.lo) + 1
		}
		return total
	}
	coverage6 := func(rs []ip6range) uint64 {
		total := uint64(0)
		for _, r := range rs {
			lo := r.lo.As16()
			hi := r.hi.As16()
			if binary.BigEndian.Uint64(lo[:8]) != binary.BigEndian.Uint64(hi[:8]) {
				t.Fatalf("range %s-%s spans more than its listed blocks", r.lo, r.hi)
			}
			total += binary.BigEndian.Uint64(hi[8:]) - binary.BigEndian.Uint64(lo[8:]) + 1
		}
		return total
	}
	if got, want := coverage(final), coverage(mergeRanges(ranges))-exemptIpv4Count; got != want {
		t.Errorf("ipv4 table covers %d addresses, want the listed %d less %d exempt = %d", got, coverage(mergeRanges(ranges)), exemptIpv4Count, want)
	}
	if got, want := coverage6(final6), coverage6(mergeRanges6(ranges6))-exemptIpv6Count; got != want {
		t.Errorf("ipv6 table covers %d addresses, want the listed %d less %d exempt = %d", got, coverage6(mergeRanges6(ranges6)), exemptIpv6Count, want)
	}
}

// Ranges as "lo-hi" strings, IPv4 then IPv6.
func rangeStrings(ranges []iprange, ranges6 []ip6range) []string {
	values := []string{}
	for _, r := range ranges {
		values = append(values, u32Str(r.lo)+"-"+u32Str(r.hi))
	}
	for _, r := range ranges6 {
		values = append(values, r.lo.String()+"-"+r.hi.String())
	}
	return values
}

// A feed that lists the shared front addresses of a delivery network
// (connect.CfaaReputationExemptPrefixes) puts none of them in the table,
// whether it lists one address, a block inside the range or a block across its
// ends. What the same lines list outside the range stays, to the address.
func TestFeedAcrossASharedFrontRangeKeepsOnlyTheRest(t *testing.T) {
	for _, test := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"single front addresses", []string{"104.16.0.0", "104.21.16.1", "104.27.255.255"}, []string{}},
		{"the neighbors of both ends", []string{"104.15.255.255", "104.16.0.0", "104.27.255.255", "104.28.0.0"},
			[]string{"104.15.255.255-104.15.255.255", "104.28.0.0-104.28.0.0"}},
		{"a block inside", []string{"172.67.0.0/16"}, []string{}},
		{"a block across both ends", []string{"104.0.0.0/11"},
			[]string{"104.0.0.0-104.15.255.255", "104.28.0.0-104.31.255.255"}},
		{"a block across the first address", []string{"131.0.68.0/22", "131.0.72.0/24"},
			[]string{"131.0.68.0-131.0.71.255"}},
		{"a block across the last address", []string{"131.0.75.0/24", "131.0.76.0/24"},
			[]string{"131.0.76.0-131.0.76.255"}},
		{"ipv6 single front addresses", []string{"2606:4700::", "2606:4700:ffff:ffff:ffff:ffff:ffff:ffff"}, []string{}},
		{"ipv6 the neighbors of both ends", []string{"2606:46ff:ffff:ffff:ffff:ffff:ffff:ffff", "2606:4700::/32", "2606:4701::"},
			[]string{
				"2606:46ff:ffff:ffff:ffff:ffff:ffff:ffff-2606:46ff:ffff:ffff:ffff:ffff:ffff:ffff",
				"2606:4701::-2606:4701::",
			}},
		{"ipv6 a block across both ends", []string{"2606:4600::/23"},
			[]string{
				"2606:4600::-2606:46ff:ffff:ffff:ffff:ffff:ffff:ffff",
				"2606:4701::-2606:47ff:ffff:ffff:ffff:ffff:ffff:ffff",
			}},
		{"addresses outside", []string{"8.9.10.11", "2001:4861::/32"},
			[]string{"8.9.10.11-8.9.10.11", "2001:4861::-2001:4861:ffff:ffff:ffff:ffff:ffff:ffff"}},
	} {
		ranges, ranges6, _, _, bad := parseText([]byte(strings.Join(test.lines, "\n")))
		if bad != 0 {
			t.Fatalf("%s: feed %q has %d bad lines", test.name, test.lines, bad)
		}
		if table := rangeStrings(blockedRanges(ranges, ranges6)); !slices.Equal(table, test.want) {
			t.Errorf("%s: feed %q gives table %q, want %q", test.name, test.lines, table, test.want)
		}
	}
}

// Every exempt range, not only the ones spelled out above, is cut out of a
// feed range that reaches 256 addresses past both its ends, and those 512
// addresses stay. Ranges that touch are cut as one.
func TestFeedRangeAcrossAnExemptPrefixIsCutAtBothEnds(t *testing.T) {
	const margin = 256
	exempt := []iprange{}
	exempt6 := []ip6range{}
	for _, prefix := range connect.CfaaReputationExemptPrefixes() {
		if prefix.Addr().Is4() {
			exempt = append(exempt, cidrRange(prefix.String()))
		} else {
			lo, hi := prefixBounds6(prefix)
			exempt6 = append(exempt6, ip6range{lo: lo, hi: hi})
		}
	}
	if len(exempt) == 0 || len(exempt6) == 0 {
		t.Fatalf("exempt ranges ipv4=%d ipv6=%d, want both families", len(exempt), len(exempt6))
	}

	for _, r := range mergeRanges(exempt) {
		table := rangeStrings(blockedRanges([]iprange{{lo: r.lo - margin, hi: r.hi + margin}}, nil))
		want := rangeStrings([]iprange{{lo: r.lo - margin, hi: r.lo - 1}, {lo: r.hi + 1, hi: r.hi + margin}}, nil)
		if !slices.Equal(table, want) {
			t.Errorf("a feed range across %s-%s leaves %q, want %q", u32Str(r.lo), u32Str(r.hi), table, want)
		}
	}
	for _, r := range mergeRanges6(exempt6) {
		lo := r.lo
		hi := r.hi
		for range margin {
			lo = lo.Prev()
			hi = hi.Next()
		}
		table := rangeStrings(blockedRanges(nil, []ip6range{{lo: lo, hi: hi}}))
		want := rangeStrings(nil, []ip6range{{lo: lo, hi: r.lo.Prev()}, {lo: r.hi.Next(), hi: hi}})
		if !slices.Equal(table, want) {
			t.Errorf("a feed range across %s-%s leaves %q, want %q", r.lo, r.hi, table, want)
		}
	}
}

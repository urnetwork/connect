package main

import (
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// A feed that lists an address of connect.CfaaReputationExemptAddrs, a Telegram
// call endpoint or a resolver, must not put that address in the table: the
// reputation check runs before the endpoint exceptions, so the table entry
// would turn the exception or the resolver off on every provider. Everything
// else the feed listed around it stays blocked.
func TestFeedListingAnExemptAddrLeavesItUnblocked(t *testing.T) {
	exemptAddrs := connect.CfaaReputationExemptAddrs()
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

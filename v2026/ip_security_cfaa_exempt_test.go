package connect

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
)

// The committed reputation table holds none of the addresses the generator
// subtracts (CfaaReputationExemptAddrs). The reputation check runs first, so a
// table entry would turn off a Telegram call endpoint or a resolver on every
// provider, on every port: a DoH dial on 443 is checked here as the resolver
// case. A table generated before an address joined the exempt set fails here
// until the next regeneration.
func TestCfaaTableHoldsNoExemptAddr(t *testing.T) {
	detector := newCfaaDetector(DefaultCfaaSecurityPolicySettings())
	for _, addr := range CfaaReputationExemptAddrs() {
		if addr.Is4() {
			ip4 := addr.As4()
			if cfaaBlockedIp4(binary.BigEndian.Uint32(ip4[:])) {
				t.Errorf("reputation table holds exempt address %s", addr)
			}
			if verdict, reason := detector.inspectReason(net.IP(ip4[:]), 443, IpProtocolTcp, 4); verdict == cfaaDrop {
				t.Errorf("exempt address %s:443/tcp = %s/%v, want no drop", addr, cfaaVerdictName(verdict), reason)
			}
		} else {
			ip16 := addr.As16()
			if cfaaBlockedIp6(ip16) {
				t.Errorf("reputation table holds exempt address %s", addr)
			}
			if verdict, reason := detector.inspectReason(net.IP(ip16[:]), 443, IpProtocolTcp, 6); verdict == cfaaDrop {
				t.Errorf("exempt address %s:443/tcp = %s/%v, want no drop", addr, cfaaVerdictName(verdict), reason)
			}
		}
	}
}

// The exempt set is exactly Telegram's published call endpoints (the reflector
// snapshot and the protocol-v12 TCP fallback), the well known resolver
// addresses and the DoH operators' addresses, unmapped, sorted and unique.
func TestCfaaReputationExemptAddrsCoverEndpointsAndResolvers(t *testing.T) {
	exemptAddrs := CfaaReputationExemptAddrs()
	for i, addr := range exemptAddrs {
		if addr != addr.Unmap() {
			t.Errorf("exempt address %s is mapped", addr)
		}
		if 0 < i && exemptAddrs[i-1].Compare(addr) >= 0 {
			t.Fatalf("exempt addresses are not sorted and unique at %d: %s then %s", i, exemptAddrs[i-1], addr)
		}
	}
	exempt := map[netip.Addr]bool{}
	for _, addr := range exemptAddrs {
		exempt[addr] = true
	}

	want := map[netip.Addr]bool{}
	telegramEndpointCount := 0
	for _, addressRange := range telegramCallReflectorIpv4Ranges {
		for endpoint := uint64(addressRange.lo); endpoint <= uint64(addressRange.hi); endpoint += 1 {
			addr, _ := netip.AddrFromSlice(telegramTestIp(uint32(endpoint)).To4())
			want[addr] = true
			telegramEndpointCount += 1
		}
	}
	fallback, _ := netip.AddrFromSlice(telegramTestIp(telegramCallV12TcpFallbackIpv4).To4())
	want[fallback] = true
	if telegramEndpointCount != 154 {
		t.Fatalf("Telegram endpoints = %d, want the published snapshot's 154", telegramEndpointCount)
	}
	for _, addr := range WellKnownResolverAddrs() {
		want[addr.Unmap()] = true
	}
	for _, operator := range dohOperatorTlsNames {
		for _, value := range operator.addrs {
			want[netip.MustParseAddr(value).Unmap()] = true
		}
	}

	for addr := range want {
		if !exempt[addr] {
			t.Errorf("exempt set lacks %s", addr)
		}
	}
	for addr := range exempt {
		if !want[addr] {
			t.Errorf("exempt set holds %s, which is neither a Telegram endpoint nor a resolver", addr)
		}
	}
}

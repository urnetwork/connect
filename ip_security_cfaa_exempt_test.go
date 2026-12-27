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

// Every record of the committed reputation table, IPv4 then IPv6, as address
// ranges.
func cfaaTableRanges() [][2]netip.Addr {
	ranges := make([][2]netip.Addr, 0, cfaaBlockedPrefixCount+cfaaBlockedPrefix6Count)
	for i := range cfaaBlockedPrefixCount {
		data := cfaaBlockedPrefixData[i*8:]
		ranges = append(ranges, [2]netip.Addr{
			netip.AddrFrom4([4]byte([]byte(data[0:4]))),
			netip.AddrFrom4([4]byte([]byte(data[4:8]))),
		})
	}
	for i := range cfaaBlockedPrefix6Count {
		data := cfaaBlockedPrefix6Data[i*32:]
		ranges = append(ranges, [2]netip.Addr{
			netip.AddrFrom16([16]byte([]byte(data[0:16]))),
			netip.AddrFrom16([16]byte([]byte(data[16:32]))),
		})
	}
	return ranges
}

// The last address of a prefix.
func lastPrefixAddr(prefix netip.Prefix) netip.Addr {
	b := prefix.Masked().Addr().AsSlice()
	for i := prefix.Bits(); i < 8*len(b); i += 1 {
		b[i/8] |= 0x80 >> (i % 8)
	}
	addr, _ := netip.AddrFromSlice(b)
	return addr
}

func cfaaInspectAddr(detector *cfaaDetector, addr netip.Addr, port int, protocol IpProtocol) (cfaaVerdict, SecurityPolicyReason) {
	version := 4
	if addr.Is6() {
		version = 6
	}
	return detector.inspectReason(net.IP(addr.AsSlice()), port, protocol, version)
}

// No record of the committed reputation table shares an address with a range
// the generator subtracts (CfaaReputationExemptPrefixes), in either family.
// One entry there would refuse every site behind a shared front address. Every
// record the table does hold is still dropped at both its ends, by the
// reputation rule and on a port the port policy passes. A table generated
// before a range joined the exempt set fails here until it is regenerated.
func TestCfaaTableHoldsNoExemptPrefix(t *testing.T) {
	detector := newCfaaDetector(DefaultCfaaSecurityPolicySettings())
	exemptPrefixes := CfaaReputationExemptPrefixes()
	overlapCount := 0
	for _, tableRange := range cfaaTableRanges() {
		lo, hi := tableRange[0], tableRange[1]
		for _, prefix := range exemptPrefixes {
			if prefix.Addr().Is4() != lo.Is4() {
				continue
			}
			if lo.Compare(lastPrefixAddr(prefix)) <= 0 && prefix.Addr().Compare(hi) <= 0 {
				overlapCount += 1
				if overlapCount <= 8 {
					t.Errorf("reputation table holds %s-%s in exempt range %s", lo, hi, prefix)
				}
			}
		}
		for _, addr := range tableRange {
			if verdict, reason := cfaaInspectAddr(detector, addr, 443, IpProtocolTcp); verdict != cfaaDrop || reason != SecurityPolicyReasonCfaaDropIp {
				t.Fatalf("listed address %s:443/tcp = %s/%v, want a reputation drop", addr, cfaaVerdictName(verdict), reason)
			}
		}
	}
	if overlapCount != 0 {
		t.Errorf("reputation table holds %d records in exempt ranges, want none", overlapCount)
	}
}

// An exempt range is exempt from the reputation table alone. The port policy
// answers for its first, a middle and its last address exactly as for an
// address no feed lists.
func TestCfaaPortPolicyAppliesToExemptPrefixes(t *testing.T) {
	detector := newCfaaDetector(DefaultCfaaSecurityPolicySettings())
	for _, prefix := range CfaaReputationExemptPrefixes() {
		first := prefix.Addr()
		last := lastPrefixAddr(prefix)
		middle := netip.PrefixFrom(last, prefix.Bits()+1).Masked().Addr()
		for _, addr := range []netip.Addr{first, middle, last} {
			for _, test := range []struct {
				port     int
				protocol IpProtocol
				verdict  cfaaVerdict
				reason   SecurityPolicyReason
			}{
				{443, IpProtocolTcp, cfaaPass, SecurityPolicyReasonUnknown},
				{443, IpProtocolUdp, cfaaPass, SecurityPolicyReasonUnknown},
				{80, IpProtocolTcp, cfaaPass, SecurityPolicyReasonUnknown},
				{8443, IpProtocolTcp, cfaaPass, SecurityPolicyReasonUnknown},
				{53, IpProtocolUdp, cfaaAllow, SecurityPolicyReasonCfaaAllow},
				{0, IpProtocolIcmp, cfaaAllow, SecurityPolicyReasonCfaaAllow},
				{80, IpProtocolUdp, cfaaDrop, SecurityPolicyReasonCfaaDropPort},
				{53, IpProtocolTcp, cfaaDrop, SecurityPolicyReasonCfaaDropPort},
				{25, IpProtocolTcp, cfaaDrop, SecurityPolicyReasonCfaaDropPort},
				{22, IpProtocolTcp, cfaaDrop, SecurityPolicyReasonCfaaDropPort},
				{6881, IpProtocolTcp, cfaaDrop, SecurityPolicyReasonCfaaDropPort},
				{1337, IpProtocolUdp, cfaaDrop, SecurityPolicyReasonCfaaDropPort},
			} {
				verdict, reason := cfaaInspectAddr(detector, addr, test.port, test.protocol)
				if verdict != test.verdict || reason != test.reason {
					t.Errorf("%s (%s) port %d/%s = %s/%v, want %s/%v", addr, prefix, test.port, test.protocol,
						cfaaVerdictName(verdict), reason, cfaaVerdictName(test.verdict), test.reason)
				}
			}
		}
	}
}

// The exempt ranges are canonical, disjoint and public, cover both families,
// and none is broader than a delivery network publishes, so a mistyped mask
// cannot empty the reputation table. The caller gets a copy.
func TestCfaaReputationExemptPrefixesAreBounded(t *testing.T) {
	prefixes := CfaaReputationExemptPrefixes()
	ipv4Count := 0
	ipv6Count := 0
	for i, prefix := range prefixes {
		if !prefix.IsValid() || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			t.Fatalf("exempt range %s is not canonical", prefix)
		}
		minBits := 13
		if prefix.Addr().Is4() {
			ipv4Count += 1
		} else {
			minBits = 29
			ipv6Count += 1
		}
		if prefix.Bits() < minBits {
			t.Errorf("exempt range %s is broader than a /%d", prefix, minBits)
		}
		for _, addr := range []netip.Addr{prefix.Addr(), lastPrefixAddr(prefix)} {
			if !isPublicUnicast(net.IP(addr.AsSlice())) {
				t.Errorf("exempt range %s holds %s, which is not public", prefix, addr)
			}
		}
		for _, other := range prefixes[:i] {
			if prefix.Overlaps(other) {
				t.Errorf("exempt ranges %s and %s overlap", other, prefix)
			}
		}
	}
	if ipv4Count == 0 || ipv6Count == 0 {
		t.Fatalf("exempt ranges ipv4=%d ipv6=%d, want both families", ipv4Count, ipv6Count)
	}

	first := prefixes[0]
	prefixes[0] = netip.Prefix{}
	if CfaaReputationExemptPrefixes()[0] != first {
		t.Error("a caller can change the exempt ranges")
	}
}

package connect

import (
	"context"
	"net/netip"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

// The wrappers sidecar's egress checks with agree with the egress's own decisions (sidecar's DESIGN-COMPUTE §22.4): an
// address SidecarEgressPublic refuses is one a public-rule egress answers as an Incident for not being public, or
// drops as shared address space once DropSharedAddressSpace is on, and one it passes is neither; and on every port,
// SidecarEgressPortAllowed refuses exactly what the static policy drops for TCP to an address no table names.
func TestSidecarEgressPublicMatchesEgress(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfaaSettings := DefaultCfaaSecurityPolicySettings()
	cfaaSettings.DropSharedAddressSpace = true
	policy := NewSecurityPolicy(ctx, cfaaSettings, DefaultDmcaSecurityPolicySettings(), DefaultWebStandardSettings(), DefaultSecurityPolicyStatsCollector()).(*securityPolicy)

	cases := []struct {
		address string
		public  bool
	}{
		// RFC 5737's TEST-NETs and RFC 9637's 3fff::/20 stand for public addresses: no table names them
		{"192.0.2.10", true},
		{"198.51.100.20", true},
		{"203.0.113.30", true},
		{"3fff:10::1", true},
		{"::ffff:203.0.113.31", true},
		{"10.1.2.3", false},
		{"172.16.5.6", false},
		{"192.168.1.1", false},
		{"127.0.0.1", false},
		{"169.254.169.254", false},
		{"169.254.10.10", false},
		{"0.0.0.0", false},
		{"224.0.0.251", false},
		{"100.64.0.1", false},
		{"100.88.1.2", false},
		{"100.127.255.254", false},
		{"::1", false},
		{"::", false},
		{"fe80::1", false},
		{"fd00:ec2::254", false},
		{"fc00::1", false},
		{"ff02::fb", false},
		{"fec0::1", false},
		{"64:ff9b::c000:20a", false},
		{"64:ff9b:1::1", false},
		{"2002:c000:20a::1", false},
		{"2001:0:4136:e378::1", false},
		{"2001:db8::1", false},
		{"100::1", false},
		{"3ffe::1", false},
		{"::c000:20a", false},
		{"::ffff:10.0.0.1", false},
		{"::ffff:127.0.0.1", false},
		{"::ffff:100.64.0.1", false},
		{"::ffff:169.254.169.254", false},
	}
	for _, c := range cases {
		addr := netip.MustParseAddr(c.address)
		if got := SidecarEgressPublic(addr); got != c.public {
			t.Errorf("%s: public %t, want %t", c.address, got, c.public)
		}
		version := 6
		if addr.Is4() {
			version = 4
		}
		ipPath := &IpPath{
			Version:         version,
			Protocol:        IpProtocolTcp,
			SourceIp:        netip.MustParseAddr("192.0.2.1").AsSlice(),
			SourcePort:      40000,
			DestinationIp:   addr.AsSlice(),
			DestinationPort: 443,
		}
		if version == 6 {
			ipPath.SourceIp = netip.MustParseAddr("3fff:10::2").AsSlice()
		}
		result, decision := policy.inspectEgressForSenderDetailed(Id{}, protocol.ProvideMode_Public, ipPath, nil)
		refused := (result == SecurityPolicyResultIncident && decision.reason == SecurityPolicyReasonNotPublic) ||
			(result == SecurityPolicyResultDrop && decision.reason == SecurityPolicyReasonSharedAddressSpace)
		if refused == SidecarEgressPublic(addr) {
			t.Errorf("%s: the egress decided %v (%v), the wrapper public %t", c.address, result, decision.reason, SidecarEgressPublic(addr))
		}
	}
	if SidecarEgressPublic(netip.Addr{}) || SidecarEgressPublic(netip.MustParseAddr("fe80::1%en0")) {
		t.Errorf("an invalid or zoned address passed")
	}

	// every port, against the static policy for TCP to an address no table names
	detector := newCfaaDetector(DefaultCfaaSecurityPolicySettings())
	ip := netip.MustParseAddr("203.0.113.7").AsSlice()
	for port := 1; port <= 65535; port += 1 {
		verdict, _ := detector.inspectReason(ip, port, IpProtocolTcp, 4)
		if allowed := SidecarEgressPortAllowed(port); allowed != (verdict != cfaaDrop) {
			t.Fatalf("port %d: allowed %t, the policy %s", port, allowed, cfaaVerdictName(verdict))
		}
	}
	for _, port := range []int{0, -1, 65536} {
		if SidecarEgressPortAllowed(port) {
			t.Errorf("port %d allowed", port)
		}
	}
	for _, c := range []struct {
		port    int
		allowed bool
	}{
		{80, true}, {443, true}, {1024, true}, {8443, true}, {25, false}, {22, false}, {53, false}, {6881, false}, {1337, false},
	} {
		if SidecarEgressPortAllowed(c.port) != c.allowed {
			t.Errorf("port %d: allowed %t, want %t", c.port, !c.allowed, c.allowed)
		}
	}
}

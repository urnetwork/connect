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
		// RFC 5737's TEST-NETs stand for public addresses, which the public rule
		// keeps public; RFC 9637's 3fff::/20 it does not (ip_security_public.go)
		{address: "192.0.2.10", public: true},
		{address: "198.51.100.20", public: true},
		{address: "203.0.113.30", public: true},
		{address: "3fff:10::1", public: false},
		{address: "::ffff:203.0.113.31", public: true},
		{address: "10.1.2.3", public: false},
		{address: "172.16.5.6", public: false},
		{address: "192.168.1.1", public: false},
		{address: "127.0.0.1", public: false},
		{address: "169.254.169.254", public: false},
		{address: "169.254.10.10", public: false},
		{address: "0.0.0.0", public: false},
		{address: "224.0.0.251", public: false},
		{address: "100.64.0.1", public: false},
		{address: "100.88.1.2", public: false},
		{address: "100.127.255.254", public: false},
		{address: "::1", public: false},
		{address: "::", public: false},
		{address: "fe80::1", public: false},
		{address: "fd00:ec2::254", public: false},
		{address: "fc00::1", public: false},
		{address: "ff02::fb", public: false},
		{address: "fec0::1", public: false},
		{address: "64:ff9b::c000:20a", public: false},
		{address: "64:ff9b:1::1", public: false},
		{address: "2002:c000:20a::1", public: false},
		{address: "2001:0:4136:e378::1", public: false},
		{address: "2001:db8::1", public: false},
		{address: "100::1", public: false},
		{address: "3ffe::1", public: false},
		{address: "::c000:20a", public: false},
		{address: "::ffff:10.0.0.1", public: false},
		{address: "::ffff:127.0.0.1", public: false},
		{address: "::ffff:100.64.0.1", public: false},
		{address: "::ffff:169.254.169.254", public: false},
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
		{port: 80, allowed: true}, {port: 443, allowed: true}, {port: 1024, allowed: true}, {port: 8443, allowed: true}, {port: 25, allowed: false}, {port: 22, allowed: false}, {port: 53, allowed: false}, {port: 6881, allowed: false}, {port: 1337, allowed: false},
	} {
		if SidecarEgressPortAllowed(c.port) != c.allowed {
			t.Errorf("port %d: allowed %t, want %t", c.port, !c.allowed, c.allowed)
		}
	}
}

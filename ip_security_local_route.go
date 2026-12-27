package connect

import (
	"slices"
)

// Which traffic the port and address rules refuse (ip_security_cfaa.go) still
// takes the local route of the local security bypass
// (RemoteUserNatMultiClient.securityRoute).
//
// The bypass gives a program the device's own route for a protocol no provider
// carries: ssh, ftp, plain imap and pop3, and the other system services on their
// tcp ports below 1024. Everything else these rules refuse stays inside the
// tunnel's rules: every udp and icmp flow, and tcp on any other port. It is
// blocked and refused to the app at once, and a user's own rule for the
// destination decides as always.

// The tcp ports below 1024 of programs' own protocols, sorted: the ports that
// all of these lists keep for them (read 2026-12-26).
//   - the Fetch standard's bad ports, fetch.spec.whatwg.org/#port-blocking
//   - Chromium, net/base/port_util.cc
//   - Firefox, netwerk/base/nsIOService.cpp
//   - WebKit, Source/WTF/wtf/URL.cpp
//
// Left out on purpose:
//   - 53: names resolve under the tunnel's dns rules, over tcp as over udp
//   - 25: it has its own rule, which decides first (smtpRoutesLocally)
//   - 0, which no program can connect to
//   - 1024 and above: any program may use these for anything, so the port doesn't
//     tell the protocol, whatever these lists say
var localRouteTcpPorts = []int{
	1, 7, 9, 11, 13, 15, 17, 19, 20, 21, 22, 23, 37, 42, 43, 69, 77, 79, 87, 95,
	101, 102, 103, 104, 109, 110, 111, 113, 115, 117, 119, 123, 135, 137, 139,
	143, 161, 179, 389, 427, 465, 512, 513, 514, 515, 526, 530, 531, 532, 540,
	548, 554, 556, 563, 587, 601, 636, 989, 990, 993, 995,
}

// policyRefusalStaysInTunnel reports whether a flow the policy dropped for this
// reason keeps to the tunnel's rules with the local security bypass on. Only
// the port and address rules are asked: what looked like unsanctioned encrypted
// traffic keeps the bypass's local route, a custom policy's drop too, and a
// BitTorrent signature is an incident no route applies to.
func policyRefusalStaysInTunnel(reason SecurityPolicyReason, ipPath *IpPath) bool {
	switch reason {
	case SecurityPolicyReasonCfaaDropPort, SecurityPolicyReasonCfaaDropIp:
	default:
		return false
	}
	if ipPath.Protocol != IpProtocolTcp {
		return true
	}
	_, local := slices.BinarySearch(localRouteTcpPorts, ipPath.DestinationPort)
	return !local
}

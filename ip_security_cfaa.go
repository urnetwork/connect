package connect

// Static endpoint-reputation policy (the "CFAA" layer): blocked-destination IPs
// plus a fixed port/protocol policy. It is the cheap, stateless front half of
// the egress security pipeline — evaluated before the stateful payload detector
// in ip_security_dmca.go — and is mirrored on the ingress source endpoint.
//
// inspect returns a three-way verdict so the caller can distinguish "definitely
// drop" and "definitely allow, do not inspect further" from "no opinion, hand
// to deep-packet inspection":
//
//   - cfaaDrop  -> blocked IP, or a known-abused / privileged-non-whitelisted
//                  port. The packet is dropped outright.
//   - cfaaAllow -> a structured system protocol or narrow endpoint exception
//                  that must never be entropy-dropped by the payload detector
//                  (NTP, IKE / wifi calling, plain DNS, Telegram reflectors).
//                  Allowed without further checks.
//   - cfaaPass  -> no static verdict; the caller proceeds to DPI (egress) or
//                  simply allows (ingress).
//
// The blocked-IP ranges (cfaaBlockedPrefixData) are generated; see
// ip_security_cfaa_block.go and security/main.go. cfaaBlockedIp4/cfaaBlockedIp6,
// below, binary-search the packed tables via the shared zero-allocation
// searches in ip_util.go. The generator subtracts the addresses of
// CfaaReputationExemptAddrs and the ranges of CfaaReputationExemptPrefixes
// from every feed, so the reputation check that runs first can never turn off
// an exact endpoint exception, a resolver or the shared front addresses of a
// delivery network.

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
)

type cfaaVerdict int

const (
	// cfaaPass means the static rules reached no verdict; the caller decides
	// (egress hands the packet to the stateful detector, ingress allows it).
	cfaaPass cfaaVerdict = iota
	// cfaaAllow is a definitive allow that must skip payload inspection.
	cfaaAllow
	// cfaaDrop is a definitive drop.
	cfaaDrop
)

// CfaaSecurityPolicySettings configures the static endpoint-reputation policy.
// Use DefaultCfaaSecurityPolicySettings for reasonable defaults.
type CfaaSecurityPolicySettings struct {
	// Enabled turns the static policy on. When false, inspect always returns
	// cfaaPass and neither the IP blocklist nor the port policy is applied.
	Enabled bool

	// AllowTelegramCalls enables the narrowly scoped Telegram reflector
	// exception in ip_security_telegram.go. It applies only to Telegram's
	// published IPv4 reflector endpoints on TCP or UDP ports 596-599 plus its
	// exact protocol-v12 TCP fallback on port 595. It never overrides the IP
	// blocklist, which never holds these endpoints (CfaaReputationExemptAddrs).
	AllowTelegramCalls bool

	// Drops a public-rule egress to 100.64.0.0/10 (RFC 6598) with
	// `SecurityPolicyReasonSharedAddressSpace`, ahead of the public-unicast
	// rule, the static rules and DPI. The public-unicast rule refuses the range
	// as not public, an Incident that counts as abuse by the source; this refuses
	// it as a Drop instead, so reaching a carrier's or an overlay's address
	// counts against nobody. Network sources keep their bypass.
	//
	// False, the default, changes no verdict: the packet is the not-public
	// Incident, and the reason is counted beside it, so a release can measure
	// what the drop would decide before one turns it on. Unlike the rules above
	// it applies whatever `Enabled` says, as the public-unicast rule beside it
	// does.
	//
	// Omitted from JSON while false, so a default policy's SecurityPolicyHash and
	// rules pin are unchanged, and turning it on changes the hash. Making true
	// the default is a default change, which raises
	// SecurityPolicyRulesGeneration.
	DropSharedAddressSpace bool `json:",omitempty"`

	// Prefixes the public-unicast rule judges public unicast whatever IANA's
	// special-purpose tables say (ip_security_public.go): a public-rule egress
	// to an address inside one passes that rule, and every rule after it still
	// applies, the provider-local guard, the static rules and DPI. The shared
	// address space drop above runs first, so a prefix inside 100.64.0.0/10 is
	// still dropped where `DropSharedAddressSpace` is on, and its reason is
	// counted beside the verdict where it is off. A v4-mapped v6 destination is
	// judged as the v4 address it carries. Like the drop, it applies whatever
	// `Enabled` says.
	//
	// The sidecar names its network's overlay block here on the clients and
	// hosts it builds (sidecar design §17.6, QD-1523), so a flow to an overlay
	// address reaches the host's egress hook while the rest of 100.64.0.0/10
	// keeps the not-public incident. Nothing else reads it: a share's private
	// destinations (C18), the provider's dial guard (ip_security_dial.go) and
	// the provider-local snapshot judge addresses by the tables alone.
	//
	// Empty, the default, changes no verdict. Omitted from JSON while empty, so
	// a default policy's SecurityPolicyHash and rules pin are unchanged, and
	// naming a prefix changes the hash.
	PublicUnicastPrefixes []netip.Prefix `json:",omitempty"`
}

func DefaultCfaaSecurityPolicySettings() *CfaaSecurityPolicySettings {
	return &CfaaSecurityPolicySettings{
		Enabled:            true,
		AllowTelegramCalls: true,
	}
}

type cfaaDetector struct {
	settings *CfaaSecurityPolicySettings
}

func newCfaaDetector(settings *CfaaSecurityPolicySettings) *cfaaDetector {
	return &cfaaDetector{
		settings: settings,
	}
}

// Whether ip lies inside one of `PublicUnicastPrefixes`, a v4-mapped v6
// address judged as the v4 address it carries. It never allocates.
func (self *cfaaDetector) publicUnicastPrefixesContain(ip net.IP) bool {
	prefixes := self.settings.PublicUnicastPrefixes
	if len(prefixes) == 0 {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return ok && prefixesContain(prefixes, addr.Unmap())
}

// inspect applies the static rules to a single endpoint (destination on egress,
// source on ingress). version is the IP version (4 or 6); the blocklist is
// checked in its corresponding address family.
//
// Port policy (see ip_security_cfaa_test.go for the exhaustive table):
//   - bittorrent / abused ports                     -> drop
//   - ntp (123), ike+nat-t (500, 4500), dns/udp     -> allow (never inspected)
//   - Telegram reflector IPv4s on TCP/UDP 596-599,
//     plus its exact TCP/595 v12 fallback           -> allow (explicit exception)
//   - https/quic (443), dot (853), http/tcp (80),
//     email (465, 587/tcp, 993, 995),
//     and user/ephemeral ports (>=1024)             -> pass (to DPI)
//     (the SMTP guard runs before this policy and holds 465, 587 and their
//     alternate submission ports 2465, 2525, 2587 and 3535 to its rules)
//   - every other privileged port (<1024),
//     dns/tcp, 587/udp and 80/udp                   -> drop
func (self *cfaaDetector) inspect(ip net.IP, port int, protocol IpProtocol, version int) cfaaVerdict {
	verdict, _ := self.inspectReason(ip, port, protocol, version)
	return verdict
}

// inspectReason is inspect plus the rule that decided it. A drop is attributed
// to the ip reputation table or to the port policy; pass carries no reason.
func (self *cfaaDetector) inspectReason(ip net.IP, port int, protocol IpProtocol, version int) (cfaaVerdict, SecurityPolicyReason) {
	if !self.settings.Enabled {
		return cfaaPass, SecurityPolicyReasonUnknown
	}

	// Blocked-IP reputation takes precedence over the port policy.
	switch version {
	case 4:
		if ip4 := ip.To4(); ip4 != nil {
			if cfaaBlockedIp4(binary.BigEndian.Uint32(ip4)) {
				return cfaaDrop, SecurityPolicyReasonCfaaDropIp
			}
		}
	case 6:
		if ip16 := ip.To16(); ip16 != nil {
			if cfaaBlockedIp6([16]byte(ip16)) {
				return cfaaDrop, SecurityPolicyReasonCfaaDropIp
			}
		}
	}

	// icmp has no ports, so the port policy below does not apply; the
	// blocked-ip reputation check above still does. echo-only parsing
	// constrains what reaches here (see ICMP.md).
	if protocol == IpProtocolIcmp {
		return cfaaAllow, SecurityPolicyReasonCfaaAllow
	}

	// Telegram's call reflectors use privileged ports 596-599, with one exact
	// TCP/595 fallback. Keep this as a named endpoint-and-port exception instead
	// of weakening the privileged-port rule for every host. The reputation check
	// above intentionally remains authoritative; the table generator keeps the
	// published endpoints out of the table (CfaaReputationExemptAddrs).
	if self.settings.AllowTelegramCalls && isTelegramCallReflector(ip, port, protocol, version) {
		return cfaaAllow, SecurityPolicyReasonCfaaAllow
	}

	return cfaaPortVerdict(port, protocol)
}

// cfaaPortVerdict is the static port policy alone, which inspectReason applies
// after its address rules (the ip reputation table, icmp and the Telegram
// endpoint exception): the verdict for a non-icmp protocol and port, whatever
// the address. Kept apart so sidecar's egress reads the same policy an exit
// applies (SidecarEgressPortAllowed).
func cfaaPortVerdict(port int, protocol IpProtocol) (cfaaVerdict, SecurityPolicyReason) {
	switch {
	case 6881 <= port && port <= 6889, port == 6969, port == 1337, port == 9337, port == 2710:
		// bittorrent and unofficial bittorrent-related ports
		return cfaaDrop, SecurityPolicyReasonCfaaDropPort
	case port == 123, port == 500, port == 4500:
		// apple system ports: ntp (123), wifi calling / ike+nat-t (500, 4500)
		// see https://support.apple.com/en-us/103229
		return cfaaAllow, SecurityPolicyReasonCfaaAllow
	case port == 53:
		// plain dns over udp is allowed (and must not be entropy-dropped); dns
		// over tcp is not whitelisted here.
		// FIXME allow plain dns for now; TODO upgrade to doh inline.
		if protocol == IpProtocolUdp {
			return cfaaAllow, SecurityPolicyReasonCfaaAllow
		}
		return cfaaDrop, SecurityPolicyReasonCfaaDropPort
	case port == 443, port == 853, port == 465, port == 993, port == 995,
		port == smtpStartTlsPort && protocol == IpProtocolTcp:
		// https/quic, dns over tls, and secure email -> downstream DPI
		// The main client egress paths invoke the SMTP guard before this policy,
		// restricting TCP/587 plaintext negotiation and requiring STARTTLS plus
		// a ClientHello before transaction or authentication commands.
		return cfaaPass, SecurityPolicyReasonUnknown
	case port == 80:
		// http over tcp is allowed through to DPI (some radio streaming relies on
		// it); 80/udp is not http.
		// FIXME allow http for now; TODO upgrade to https inline.
		if protocol == IpProtocolTcp {
			return cfaaPass, SecurityPolicyReasonUnknown
		}
		return cfaaDrop, SecurityPolicyReasonCfaaDropPort
	case port < 1024:
		// other privileged ports are not permitted
		return cfaaDrop, SecurityPolicyReasonCfaaDropPort
	default:
		// user / ephemeral ports: no static verdict, hand to DPI
		return cfaaPass, SecurityPolicyReasonUnknown
	}
}

// The addresses the blocked-ip reputation table must never hold, unmapped and
// sorted, for the table generator (security/main.go), which subtracts them
// from every feed:
//   - Telegram's published call endpoints: the reflector snapshot and the
//     protocol-v12 TCP fallback (ip_security_telegram.go). The reputation
//     check runs before the Telegram exception, so a feed that listed one
//     would end calls through it on every provider. Without a table entry the
//     address still gets the port policy, and the exception still admits only
//     its exact ports and transports.
//   - every dns resolver address connect ships or a user may name
//     (WellKnownResolverAddrs, and the DoH operators' addresses of
//     dohOperatorTlsNames): resolution infrastructure, which the blocker
//     generator excludes from its table for the same reason.
//
// Feeds list such addresses from honeypot reports. Whole ranges are exempt in
// CfaaReputationExemptPrefixes. The reputation check stays authoritative for
// every other address.
func CfaaReputationExemptAddrs() []netip.Addr {
	addrs := map[netip.Addr]bool{}
	addIpv4 := func(v uint32) {
		addrs[netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})] = true
	}
	for _, addressRange := range telegramCallReflectorIpv4Ranges {
		for endpoint := uint64(addressRange.lo); endpoint <= uint64(addressRange.hi); endpoint += 1 {
			addIpv4(uint32(endpoint))
		}
	}
	addIpv4(telegramCallV12TcpFallbackIpv4)
	for _, addr := range WellKnownResolverAddrs() {
		addrs[addr.Unmap()] = true
	}
	for _, operator := range dohOperatorTlsNames {
		for _, value := range operator.addrs {
			addrs[netip.MustParseAddr(value).Unmap()] = true
		}
	}
	exemptAddrs := make([]netip.Addr, 0, len(addrs))
	for addr := range addrs {
		exemptAddrs = append(exemptAddrs, addr)
	}
	slices.SortFunc(exemptAddrs, func(a netip.Addr, b netip.Addr) int {
		return a.Compare(b)
	})
	return exemptAddrs
}

// The published address ranges of delivery networks whose front addresses are
// shared: one address answers for many unrelated sites, and only the server
// name tells them apart. Canonical prefixes, IPv4 then IPv6, each copied from
// the list the network publishes.
//
// The table only shapes the feed-generated reputation table, so a change here
// comes with a regenerated table and no new SecurityPolicyRulesGeneration.
var sharedFrontNetworkPrefixes = [...]netip.Prefix{
	// Cloudflare IPv4 (https://www.cloudflare.com/ips/, read 2026-12-27; the
	// list is dated 2023-09-28).
	netip.MustParsePrefix("173.245.48.0/20"),
	netip.MustParsePrefix("103.21.244.0/22"),
	netip.MustParsePrefix("103.22.200.0/22"),
	netip.MustParsePrefix("103.31.4.0/22"),
	netip.MustParsePrefix("141.101.64.0/18"),
	netip.MustParsePrefix("108.162.192.0/18"),
	netip.MustParsePrefix("190.93.240.0/20"),
	netip.MustParsePrefix("188.114.96.0/20"),
	netip.MustParsePrefix("197.234.240.0/22"),
	netip.MustParsePrefix("198.41.128.0/17"),
	netip.MustParsePrefix("162.158.0.0/15"),
	netip.MustParsePrefix("104.16.0.0/13"),
	netip.MustParsePrefix("104.24.0.0/14"),
	netip.MustParsePrefix("172.64.0.0/13"),
	netip.MustParsePrefix("131.0.72.0/22"),

	// Cloudflare IPv6 (the same page).
	netip.MustParsePrefix("2400:cb00::/32"),
	netip.MustParsePrefix("2606:4700::/32"),
	netip.MustParsePrefix("2803:f800::/32"),
	netip.MustParsePrefix("2405:b500::/32"),
	netip.MustParsePrefix("2405:8100::/32"),
	netip.MustParsePrefix("2a06:98c0::/29"),
	netip.MustParsePrefix("2c0f:f248::/32"),
}

// The address ranges the blocked-ip reputation table must never hold, for the
// table generator (security/main.go), which subtracts them from every feed as
// it does CfaaReputationExemptAddrs. A feed lists a shared front address for
// one of the sites behind it, and an entry would refuse all of them. Without
// one the address still gets the port policy and payload inspection.
func CfaaReputationExemptPrefixes() []netip.Prefix {
	return slices.Clone(sharedFrontNetworkPrefixes[:])
}

// cfaaBlockedIp4 reports whether the IPv4 address ip — a network-order
// (big-endian) uint32, e.g. binary.BigEndian.Uint32(addr.To4()) — falls within
// any blocked range. It binary-searches the packed, sorted, pairwise-disjoint
// ranges in the generated cfaaBlockedPrefixData (8 bytes per record: big-endian
// uint32 lo, then hi) and performs no heap allocation: the table is a read-only
// string constant read in place.
func cfaaBlockedIp4(ip uint32) bool {
	return searchRange4(cfaaBlockedPrefixData, cfaaBlockedPrefixCount, ip)
}

// cfaaBlockedIp6 reports whether the IPv6 address ip falls within any blocked
// range. It decodes ip into its two big-endian uint64 halves and binary-searches
// the packed table (searchRange6, ip_util.go).
func cfaaBlockedIp6(ip [16]byte) bool {
	return searchRange6(
		cfaaBlockedPrefix6Data,
		cfaaBlockedPrefix6Count,
		uint64(ip[0])<<56|uint64(ip[1])<<48|uint64(ip[2])<<40|uint64(ip[3])<<32|
			uint64(ip[4])<<24|uint64(ip[5])<<16|uint64(ip[6])<<8|uint64(ip[7]),
		uint64(ip[8])<<56|uint64(ip[9])<<48|uint64(ip[10])<<40|uint64(ip[11])<<32|
			uint64(ip[12])<<24|uint64(ip[13])<<16|uint64(ip[14])<<8|uint64(ip[15]),
	)
}

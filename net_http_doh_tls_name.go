package connect

// net_http_doh_tls_name.go — the name a DoH server's tls handshake carries,
// and that its certificate is verified against.
//
// The DoH servers connect and the sdk ship are addressed by ip
// (`https://<address>/dns-query`), so that no lookup has to precede the first
// lookup. A tls client that addresses a server by ip sends no server name
// (RFC 6066 allows no address there) and verifies the certificate against the
// address. Both are fragile on the open internet: a proxy or middlebox that
// routes or filters by server name resets or answers garbage to a handshake
// without one, which whole provider fleets began doing to every resolver
// address on 2026-12-02 while their handshakes with a name passed; and an
// address certificate is a side offer of the operator's (DNS.SB's is
// reissued every few days by a different authority than its name
// certificate). So every DoH dial of an operator's address first sends the
// name the operator serves DoH under, the one a browser sends, and verifies
// the certificate against that name (DohTlsServerName, which
// httpClientWithDialer's tls dial applies).
//
// A censor that blocks a well known DoH name (as in ir, tm, and cn and ru
// beyond their regional presets) can do the opposite: let a handshake without
// a name through and stop one with the name. So a named handshake that ends before
// the server's hello, by a reset, an end of stream, a refusal or its share of
// the handshake timer (DohSettings.NamedTlsTimeout), and with no certificate
// seen, is retried once on the same server without a name and verified
// against the address, as every dial was before 2026-12-05. A named handshake
// that got the server's hello and then failed, a certificate that does not
// verify for the name above all, is never retried without the name: the
// server answered under the name, and the failure is its own. The retry stays
// inside the handshake timer, and the connection that answers says which way
// it was made (DohRoute.TlsServerName; dohTlsNameCounts).
//
// Each operator's name is kept here with the addresses it serves it at
// (dohOperatorTlsNames), and every ip addressed DoH url that connect or the
// sdk ships is one of those addresses, which tests pin by walking every
// shipped list. A url addressed by an ip that no operator here serves, which
// only a user's own list can hold, has no name to send: it is dialed as the
// user wrote it, by address, and verified against the address.

import (
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
)

// One DoH operator's service: the name it serves DoH under, and the addresses
// it serves that name at.
type dohOperatorTlsName struct {
	tlsServerName string
	addrs         []string
}

// The operators whose DoH servers connect or the sdk address by ip: the
// defaults (DefaultDnsResolverSettings), the regional bootstrap presets
// (regionalControlDohServers), the operators a user may still name
// (knownDohUrlPairs) and the sdk's ip addressed presets. Every address was
// checked against the operator's live certificate, sent the name and verified
// against it, and answered a DoH query (2026-12-05).
var dohOperatorTlsNames = []*dohOperatorTlsName{
	// Cloudflare, a default
	{tlsServerName: "cloudflare-dns.com", addrs: []string{"1.1.1.1", "1.0.0.1", "2606:4700:4700::1111", "2606:4700:4700::1001"}},
	// Cloudflare's malware blocking, an sdk preset
	{tlsServerName: "security.cloudflare-dns.com", addrs: []string{"1.1.1.2", "1.0.0.2", "2606:4700:4700::1112", "2606:4700:4700::1002"}},
	// Cloudflare's family filter, an sdk preset
	{tlsServerName: "family.cloudflare-dns.com", addrs: []string{"1.1.1.3", "1.0.0.3", "2606:4700:4700::1113", "2606:4700:4700::1003"}},
	// Quad9's unfiltered service, a default
	{tlsServerName: "dns10.quad9.net", addrs: []string{"9.9.9.10", "2620:fe::10"}},
	// Quad9's filtering service, an sdk preset
	{tlsServerName: "dns.quad9.net", addrs: []string{"9.9.9.9", "149.112.112.112", "2620:fe::fe", "2620:fe::9"}},
	// DNS.SB, a default. Its name certificate, not its short-lived address
	// certificate, answers this name.
	{tlsServerName: "doh.dns.sb", addrs: []string{"185.222.222.222", "45.11.45.11", "2a09::", "2a11::"}},
	// Google Public DNS, which a user may name
	{tlsServerName: "dns.google", addrs: []string{"8.8.8.8", "8.8.4.4", "2001:4860:4860::8888", "2001:4860:4860::8844"}},
	// OpenDNS, which a user may name
	{tlsServerName: "doh.opendns.com", addrs: []string{"208.67.222.222", "208.67.220.220", "2620:119:35::35", "2620:119:53::53"}},
	// Alidns, a cn bootstrap preset
	{tlsServerName: "dns.alidns.com", addrs: []string{"223.5.5.5", "223.6.6.6"}},
	// DNSPod, a cn bootstrap preset
	{tlsServerName: "doh.pub", addrs: []string{"1.12.12.12", "120.53.53.53"}},
	// Yandex.DNS's unfiltered service, a ru bootstrap preset at its v4
	// addresses. Its v6 addresses answer under the name too, but its
	// certificate names none of them (2026-12-07).
	{tlsServerName: "common.dot.dns.yandex.net", addrs: []string{"77.88.8.8", "77.88.8.1", "2a02:6b8::feed:ff", "2a02:6b8:0:1::feed:ff"}},
}

// By address, unmapped, the name its operator serves DoH under
// (dohOperatorTlsNames). An address listed twice keeps its first name.
var dohAddrTlsServerNames = sync.OnceValue(func() map[netip.Addr]string {
	addrTlsServerNames := map[netip.Addr]string{}
	for _, operator := range dohOperatorTlsNames {
		for _, value := range operator.addrs {
			addr := netip.MustParseAddr(value).Unmap()
			if _, ok := addrTlsServerNames[addr]; !ok {
				addrTlsServerNames[addr] = operator.tlsServerName
			}
		}
	}
	return addrTlsServerNames
})

// The name a DoH server's tls handshake carries and its certificate is
// verified against, for the host of its url: for an address that an operator
// of dohOperatorTlsNames serves, the operator's name; for any other host, the
// host itself, so a name stays the name, and an address no operator here
// serves (one in a user's own list) is verified as an address and sends no
// name. ok is false for that last case only. Every DoH client of connect
// dials under it (httpClientWithDialer), and a check of a DoH server that
// must see what those clients see (the sdk's dnspresetcheck) uses it too.
func DohTlsServerName(host string) (tlsServerName string, ok bool) {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host, true
	}
	if addr.Zone() == "" {
		if tlsServerName, ok := dohAddrTlsServerNames()[addr.Unmap()]; ok {
			return tlsServerName, true
		}
	}
	return host, false
}

// The tls handshakes of one DoH owner's dials of servers that an operator of
// dohOperatorTlsNames serves at an address (httpClientWithDialer): the named
// handshakes that completed, the nameless retries made after a named
// handshake ended before the server's hello, and the retries that completed.
// Safe for concurrent use; the zero value counts from zero.
type dohTlsNameCounts struct {
	named           atomic.Uint64
	namelessRetries atomic.Uint64
	nameless        atomic.Uint64
}

// A connection a client's tls handshake reads through, which keeps the first
// bytes the server sent, enough to tell whether its first record was a
// ServerHello (serverHello). Read and serverHello are not safe for concurrent
// use with each other: the handshake reads, then its caller asks.
type dohServerHelloWatch struct {
	net.Conn
	head []byte
}

// The bytes of a TLS record header and the type of the handshake message
// that follows it: what tells a ServerHello from anything else.
const dohServerHelloHeadByteCount = 6

func (self *dohServerHelloWatch) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	if 0 < n && len(self.head) < dohServerHelloHeadByteCount {
		self.head = append(self.head, b[:min(n, dohServerHelloHeadByteCount-len(self.head))]...)
	}
	return n, err
}

// Whether the server's first record was a handshake record that starts with
// a ServerHello (a HelloRetryRequest is one too): the server engaged with the
// handshake as it was sent. Nothing read, an alert, or anything else is no
// ServerHello.
func (self *dohServerHelloWatch) serverHello() bool {
	const recordTypeHandshake = 22
	const handshakeTypeServerHello = 2
	return dohServerHelloHeadByteCount <= len(self.head) && self.head[0] == recordTypeHandshake && self.head[5] == handshakeTypeServerHello
}

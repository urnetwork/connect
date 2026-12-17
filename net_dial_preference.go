package connect

// net_dial_preference.go — the addresses a dial of a host tries before it
// resolves the name.
//
// A process that runs beside the service it calls, such as a hosted proxy on
// an edge that also runs the api, can reach it without leaving the host. Its
// `ConnectSettings.DialPreference` names the address of that service on its own
// host, and a dial of the service's name tries it first. The address stands in
// for the name the way a move's target does (resident_move.go): the literal is
// dialed while the TLS server name and the HTTP host, decided above this layer
// from the url, keep the name, so a wrong answer can only fail a dial.
//
// A preference is a bias. An address that refuses, or that does not connect
// within `DialPreferenceTimeout`, is reported and the same dial goes on as if
// there were no preference, through the settings' own resolver and race. What
// fails above the connect, the TLS handshake or the request, is the caller's to
// retry; the owner of the preference learns of the service's health from its
// other dials.
//
// Only stream dials of a name are preferred: an ip literal has nothing to
// resolve, a datagram dial cannot tell whether an address answers, and a dial
// through a proxy leaves from the proxy's host. A move's targets and a
// placement's outrank a preference.
//
// Every function here is safe for concurrent use when the preference is.

import (
	"context"
	"errors"
	"net"
	"net/netip"
)

var errPreferredDialNoConnection = errors.New("the dial returned no connection")

// Chooses the addresses a dial of a host tries first. Asked on the dial path of
// every stream dial of a name, so it must answer from memory and not block, and
// be safe for concurrent use.
type DialPreference interface {
	// The addresses to try, in order, before resolving `host`. None resolves
	// it.
	PreferredDialAddrs(host string) []netip.Addr
	// How a dial of `addr`, an answer for `host`, ended: nil once it
	// connected. A dial its caller canceled is not reported.
	PreferredDialEnded(host string, addr netip.Addr, err error)
}

// A connection to the first preferred address of `addr`'s host that connects,
// nil when there is none or none connects.
func (self *ConnectSettings) dialPreferred(
	ctx context.Context,
	network string,
	addr string,
	dialContext DialContextFunction,
) net.Conn {
	if self.DialPreference == nil || self.ProxySettings != nil || !isRaceableDialNetwork(network) {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || isIPLiteralDialAddr(host) || isZonedIPLiteralDialHost(host) {
		return nil
	}
	dial := func(preferredAddr netip.Addr) (net.Conn, error) {
		dialCtx := ctx
		if 0 < self.DialPreferenceTimeout {
			timeoutCtx, timeoutCancel := context.WithTimeout(ctx, self.DialPreferenceTimeout)
			defer timeoutCancel()
			dialCtx = timeoutCtx
		}
		return dialContext(dialCtx, familyDialNetwork(network, preferredAddr), net.JoinHostPort(preferredAddr.String(), port))
	}
	for _, preferredAddr := range dialAddrsMatchNetwork(network, self.DialPreference.PreferredDialAddrs(host)) {
		preferredAddr = preferredAddr.Unmap()
		if !preferredAddr.IsValid() || preferredAddr.IsUnspecified() {
			continue
		}
		conn, err := dial(preferredAddr)
		if err == nil && conn != nil {
			self.DialPreference.PreferredDialEnded(host, preferredAddr, nil)
			return conn
		}
		if conn != nil {
			conn.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			err = errPreferredDialNoConnection
		}
		self.DialPreference.PreferredDialEnded(host, preferredAddr, err)
	}
	return nil
}

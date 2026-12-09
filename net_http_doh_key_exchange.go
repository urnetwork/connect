package connect

// net_http_doh_key_exchange.go — the DoH lookups of a client whose post quantum
// setting is on (owner, 2026-12-09, D3).
//
// A DoH connection whose key exchange has no ML-KEM part can be read later from
// a recording, by whoever breaks its curve, and with it the names the client
// looked up. So while the owner of a DoH cache requires post-quantum
// (DohSettings.PostQuantumRequired), every lookup goes out only on a
// connection that settled on a hybrid: a connection that settled on any other
// group, a plain curve or tls 1.2, is closed after its handshake, before the
// query is written, and is counted under its dial path. The hello is Go's,
// unchanged: it offers the hybrid first, and nothing of the client's is on a
// connection that is refused.
//
// The resolver that answered plain is left out of the fan-outs for
// DohServerPlainHoldoff, so a lookup does not pay a refused handshake each time,
// and is dialed again after that, so a resolver that adds the hybrid comes back
// by itself. A lookup whose every resolver is left out asks none: it fails as
// a lookup whose resolvers are unreachable fails. The tunnel's resolver has no
// plaintext path to fall to (DefaultUpgradeMuxSettings); the control names keep
// their bootstrap fallback, the space's own names alone, after every encrypted
// resolver failed (DohSettings.BootstrapPlainDnsDomains).
//
// Each dial path of a cache has two http clients (newDohHttpClients): the one
// every lookup used before, which accepts any key exchange, and one that holds
// its connections to a hybrid. A lookup takes the held one while the setting
// is on, read at each request, so a change holds from the next lookup, and a
// lookup made while it is on is never carried by a connection pooled while it
// was off. The two keep separate pools and session tickets. The held one is
// made at its first use, so an owner whose setting stays off, a hosted device
// on a cloud host above all, pays nothing for it, and settings without the
// setting (servers, proxies, the extender) have none.
//
// The platform's own dials are held by the key exchange policy, which follows
// the same setting (net_key_exchange.go, KeyExchangePolicy.SetPostQuantumRequired).

import (
	"crypto/tls"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// DohKeyExchangeStats counts, since the process started, the DoH connections
// closed because their key exchange had no post-quantum part while
// post-quantum was required (DohSettings.PostQuantumRequired), and the lookups
// that had no resolver left to ask because each had answered so, by the path
// of the dial.
type DohKeyExchangeStats struct {
	// dialed from this host: the control names' resolvers, and the tunnel's
	// fallback during its connect
	HostRefusedCount uint64
	// dialed through the tunnel
	TunRefusedCount uint64
	// dialed through a dialer or proxy of the caller's
	CallerRefusedCount uint64
	// dialed by a path not known
	UnknownRefusedCount uint64
	// the lookups, by the same paths, whose every resolver was left out
	HostNoServerCount    uint64
	TunNoServerCount     uint64
	CallerNoServerCount  uint64
	UnknownNoServerCount uint64
}

// By dial path, process wide like the resolver counts (net_http_doh_observation.go).
var dohKeyExchangeRefusedCounts [dohPathCount]atomic.Uint64
var dohKeyExchangeNoServerCounts [dohPathCount]atomic.Uint64

// GetDohKeyExchangeStats returns the DoH key exchange counts.
func GetDohKeyExchangeStats() DohKeyExchangeStats {
	return DohKeyExchangeStats{
		HostRefusedCount:     dohKeyExchangeRefusedCounts[dohPathHost].Load(),
		TunRefusedCount:      dohKeyExchangeRefusedCounts[dohPathTun].Load(),
		CallerRefusedCount:   dohKeyExchangeRefusedCounts[dohPathCaller].Load(),
		UnknownRefusedCount:  dohKeyExchangeRefusedCounts[dohPathUnknown].Load(),
		HostNoServerCount:    dohKeyExchangeNoServerCounts[dohPathHost].Load(),
		TunNoServerCount:     dohKeyExchangeNoServerCounts[dohPathTun].Load(),
		CallerNoServerCount:  dohKeyExchangeNoServerCounts[dohPathCaller].Load(),
		UnknownNoServerCount: dohKeyExchangeNoServerCounts[dohPathUnknown].Load(),
	}
}

// The hold of one DoH http client's connections to a post-quantum key
// exchange (httpClientWithDialer). A nil hold holds none.
type dohKeyExchangeHold struct {
	// the path the client dials over, which a refusal is counted under
	path dohDialPath
}

// Judges a completed handshake with host by its key exchange: an error refuses
// the connection, which the caller closes before it sends anything. The
// refusal is the platform's error (KeyExchangeError), so a caller tells it by
// ErrKeyExchangeNotPostQuantum.
func (self *dohKeyExchangeHold) check(log Logger, host string, state tls.ConnectionState) error {
	if self == nil || IsPostQuantumKeyExchange(state.CurveID) {
		return nil
	}
	dohKeyExchangeRefusedCounts[self.path].Add(1)
	if emit, suppressed := controlDialThrottle("doh key exchange|" + self.path.String() + "|" + host).Allow(time.Now()); emit {
		loggerOrDefault(log).Infof(
			"[doh]tls %s: refused, post quantum is on and the key exchange is %s (%s); the server is left out for a while (%d suppressed)\n",
			host, KeyExchangeName(state.CurveID), tls.VersionName(state.Version), suppressed,
		)
	}
	keyExchangeErr := &KeyExchangeError{ServerName: state.ServerName, Group: state.CurveID}
	if state.ServerName == "" {
		keyExchangeErr.ServerName = host
	}
	if state.Version != 0 && state.Version < tls.VersionTLS13 {
		keyExchangeErr.Version = state.Version
	}
	return keyExchangeErr
}

// The DoH settings of a client strategy whose dials to the platform the policy
// holds: a copy whose lookups follow the policy's post quantum setting
// (KeyExchangePolicy.PostQuantumRequired), so that the control names and the
// extender bootstrap of a client with the setting on resolve as its platform
// dials connect. The settings themselves for nil settings, for no policy, and
// for settings that carry a setting of their own.
func keyExchangePolicyDohSettings(settings *DohSettings, keyExchangePolicy *KeyExchangePolicy) *DohSettings {
	if settings == nil || keyExchangePolicy == nil || settings.PostQuantumRequired != nil {
		return settings
	}
	copied := *settings
	copied.PostQuantumRequired = keyExchangePolicy.PostQuantumRequired
	return &copied
}

// The http clients of one DoH dial path over dialContext: the one that accepts
// any key exchange, and, for settings with PostQuantumRequired, the one that
// holds its connections to a post-quantum key exchange, made at its first use;
// nil otherwise. The two share the dial and the name counts, and nothing else.
func newDohHttpClients(settings *DohSettings, dialContext DialContextFunction, tlsNameCounts *dohTlsNameCounts, path dohDialPath) (httpClient *http.Client, postQuantumHttpClient *dohLazyHttpClient) {
	httpClient = httpClientWithDialer(settings, dialContext, tlsNameCounts, nil)
	if settings.PostQuantumRequired != nil {
		postQuantumHttpClient = &dohLazyHttpClient{
			newHttpClient: func() *http.Client {
				return httpClientWithDialer(settings, dialContext, tlsNameCounts, &dohKeyExchangeHold{path: path})
			},
		}
	}
	return
}

// An http client made at its first use. Safe for concurrent use.
type dohLazyHttpClient struct {
	newHttpClient func() *http.Client
	once          sync.Once
	// nil until the first use
	httpClient atomic.Pointer[http.Client]
}

// The client, made now if this is its first use.
func (self *dohLazyHttpClient) get() *http.Client {
	self.once.Do(func() {
		self.httpClient.Store(self.newHttpClient())
	})
	return self.httpClient.Load()
}

// Releases the client's idle pooled connections, if it was made. A nil client
// has none.
func (self *dohLazyHttpClient) closeIdleConnections() {
	if self == nil {
		return
	}
	if httpClient := self.httpClient.Load(); httpClient != nil {
		httpClient.CloseIdleConnections()
	}
}

// The error of a lookup that requires post-quantum on a caller's http client,
// which has no hold (DohQueryWithClient).
var errDohKeyExchangeUnheldClient = errors.New("post quantum is on, and the DoH client cannot hold its key exchange")

// Whether the owner requires post-quantum now (DohSettings.PostQuantumRequired).
func (self *dohClient) postQuantumRequiredNow() bool {
	return self.postQuantumRequired != nil && self.postQuantumRequired()
}

// The http client a request goes out on now: the post-quantum one while the
// owner requires it, else the other. A caller's client, which has no
// post-quantum one, carries no request while it is required.
func (self *dohClient) requestHttpClient() (*http.Client, error) {
	if !self.postQuantumRequiredNow() {
		return self.httpClient, nil
	}
	if self.postQuantumHttpClient == nil {
		return nil, errDohKeyExchangeUnheldClient
	}
	return self.postQuantumHttpClient.get(), nil
}

// The servers of dohUrls that no plain answer holds off (serverStats.recordPlain),
// in order. A lookup left with none is counted and logged.
func (self *dohClient) withoutPlainServers(dohUrls []string) []string {
	kept := self.stats.withoutPlain(dohUrls, time.Now())
	if 0 < len(dohUrls) && len(kept) == 0 {
		dohKeyExchangeNoServerCounts[self.path].Add(1)
		if emit, suppressed := controlDialThrottle("doh key exchange none|" + self.path.String()).Allow(time.Now()); emit {
			loggerOrDefault(self.log).Infof(
				"[doh]%s: post quantum is on and each of the lookup's %d resolvers answered with a plain key exchange; none is asked (%d suppressed)\n",
				self.path, len(dohUrls), suppressed,
			)
		}
	}
	return kept
}

// Releases the idle pooled connections of both http clients.
func (self *dohClient) closeIdleConnections() {
	self.httpClient.CloseIdleConnections()
	self.postQuantumHttpClient.closeIdleConnections()
}

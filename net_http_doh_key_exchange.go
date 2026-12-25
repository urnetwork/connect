package connect

// net_http_doh_key_exchange.go — the DoH lookups of a client whose post quantum
// setting is on (owner, 2026-12-09, D3).
//
// A DoH connection whose key exchange has no ML-KEM part can be read later from
// a recording, by whoever breaks its curve, and with it the names the client
// looked up. So while the owner of a DoH cache requires post-quantum
// (DohSettings.PostQuantumRequired), every lookup to a built-in resolver goes
// out only on a connection that settled on a hybrid: a connection that settled
// on any other group, a plain curve or tls 1.2, is closed after its handshake,
// before the query is written, and is counted under its dial path. The hello
// is Go's, unchanged: it offers the hybrid first, and nothing of the client's
// is on a connection that is refused.
//
// Only the resolvers connect ships are held (dohBuiltInEndpoints): the
// defaults, the regional bootstrap presets, and the lists made of them, the
// failover and the fast dns fallback. A resolver the user chose, in a custom
// list, by a preset or a personal profile they picked, or as a bootstrap DoH
// server they named, is used whatever its key exchange, and is never left out
// of a lookup here: its requests go out on the client that accepts any key
// exchange (owner, 2026-12-15: "the postquantum dns should be the defaults.
// however if a user adds a custom dns, we must use it, even if it's not post
// quantum and pq is on"). A user who names a built-in endpoint gets the hold
// for that endpoint, because it is the same endpoint, as with the
// policy-filter guard. Before that rule, a user's resolver that answered plain
// was refused and left out while a built-in hybrid one was in the list, as a
// bootstrap DoH server always is, so a network that blocks the defaults left
// the user's names unresolved; and the verification of a plain personal
// profile was refused at every probe.
//
// The built-in resolver that answered plain is left out of the fan-outs for
// DohServerPlainHoldoff, so a lookup does not pay a refused handshake each time,
// and is dialed again after that, so a resolver that adds the hybrid comes back
// by itself. A lookup runs in passes (dohKeyExchangePasses): a pass whose
// resolvers were refused for a plain key exchange, with no answer, is followed
// at once by a pass over the resolvers left, so the first lookup after the
// setting turned on is answered by a hybrid resolver of the list if it has one.
//
// A list of built-in resolvers none of which offers the hybrid (on 2026-12-09:
// Quad9, DNS.SB, Yandex and DNSPod, which settle on P-384, or tls 1.2), with
// no resolver of the user's, carries its lookups plain rather than not at all,
// each counted under its dial path and logged. Whether such a list should fail
// instead is the owner's to decide; the count says how often it happens.
//
// Each dial path of a cache has two http clients (newDohHttpClients): the one
// every lookup used before, which accepts any key exchange, and one that holds
// its connections to a hybrid. A request to a built-in resolver takes the held
// one while the setting is on, read at each request, so a change holds from
// the next lookup, and a lookup made while it is on is never carried to a
// built-in resolver by a connection pooled while it was off. The two keep
// separate pools and session tickets. The held one is made at its first use,
// so an owner whose setting stays off, a hosted device on a cloud host above
// all, pays nothing for it, and settings without the setting (servers,
// proxies, the extender) have none.
//
// The platform's own dials are held by the key exchange policy, which follows
// the same setting (net_key_exchange.go, KeyExchangePolicy.SetPostQuantumRequired).

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// DohKeyExchangeStats counts, since the process started, the DoH connections
// closed because their key exchange had no post-quantum part while
// post-quantum was required (DohSettings.PostQuantumRequired), and the lookups
// carried plain because none of their resolvers offered the hybrid, by the
// path of the dial.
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
	// the lookups, by the same paths, carried plain because none of their
	// resolvers offered the hybrid
	HostPlainLookupCount    uint64
	TunPlainLookupCount     uint64
	CallerPlainLookupCount  uint64
	UnknownPlainLookupCount uint64
}

// By dial path, process wide like the resolver counts (net_http_doh_observation.go).
var dohKeyExchangeRefusedCounts [dohPathCount]atomic.Uint64
var dohKeyExchangePlainLookupCounts [dohPathCount]atomic.Uint64

// GetDohKeyExchangeStats returns the DoH key exchange counts.
func GetDohKeyExchangeStats() DohKeyExchangeStats {
	return DohKeyExchangeStats{
		HostRefusedCount:        dohKeyExchangeRefusedCounts[dohPathHost].Load(),
		TunRefusedCount:         dohKeyExchangeRefusedCounts[dohPathTun].Load(),
		CallerRefusedCount:      dohKeyExchangeRefusedCounts[dohPathCaller].Load(),
		UnknownRefusedCount:     dohKeyExchangeRefusedCounts[dohPathUnknown].Load(),
		HostPlainLookupCount:    dohKeyExchangePlainLookupCounts[dohPathHost].Load(),
		TunPlainLookupCount:     dohKeyExchangePlainLookupCounts[dohPathTun].Load(),
		CallerPlainLookupCount:  dohKeyExchangePlainLookupCounts[dohPathCaller].Load(),
		UnknownPlainLookupCount: dohKeyExchangePlainLookupCounts[dohPathUnknown].Load(),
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

// Whether a request to dohUrl holds to the hybrid while post-quantum is
// required: a built-in resolver's does (dohEndpointBuiltIn), and the request
// to a resolver the user chose never does.
func (self *dohClient) postQuantumHeld(dohUrl string) bool {
	if self.testingBuiltInDohUrl != nil {
		return self.testingBuiltInDohUrl(dohUrl)
	}
	return self.servers.builtIn(dohUrl)
}

// The http client a request to dohUrl goes out on now: the post-quantum one
// for a built-in resolver (postQuantumHeld) while the pass of its lookup holds
// to the hybrid (dohKeyExchangePass), or, for a request outside a pass, while
// the owner requires it; else the other, which a resolver the user chose
// always takes. A caller's client, which has no post-quantum one, carries no
// request that must hold.
func (self *dohClient) requestHttpClient(ctx context.Context, dohUrl string) (*http.Client, error) {
	postQuantum := self.postQuantumRequiredNow()
	if pass := dohKeyExchangePassOf(ctx); pass != nil {
		postQuantum = pass.postQuantum
	}
	if !postQuantum || !self.postQuantumHeld(dohUrl) {
		return self.httpClient, nil
	}
	if self.postQuantumHttpClient == nil {
		return nil, errDohKeyExchangeUnheldClient
	}
	return self.postQuantumHttpClient.get(), nil
}

// One pass of a lookup (dohKeyExchangePasses): whether its requests to
// built-in servers hold to the hybrid, and the servers the lookup's passes so
// far refused for a plain key exchange.
type dohKeyExchangePass struct {
	postQuantum bool
	refusals    *dohPlainRefusals
}

type dohKeyExchangePassKey struct{}

// ctx, carrying the pass to the requests of its fan-out.
func (self *dohKeyExchangePass) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, dohKeyExchangePassKey{}, self)
}

// The pass ctx carries, nil outside one.
func dohKeyExchangePassOf(ctx context.Context) *dohKeyExchangePass {
	pass, _ := ctx.Value(dohKeyExchangePassKey{}).(*dohKeyExchangePass)
	return pass
}

// The servers of one lookup refused for a plain key exchange. Safe for
// concurrent use; a nil set holds none and takes none.
type dohPlainRefusals struct {
	stateLock sync.Mutex
	dohUrls   map[string]bool
}

func (self *dohPlainRefusals) add(dohUrl string) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.dohUrls == nil {
		self.dohUrls = map[string]bool{}
	}
	self.dohUrls[dohUrl] = true
}

func (self *dohPlainRefusals) count() int {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.dohUrls)
}

// dohUrls without the refused, in order.
func (self *dohPlainRefusals) without(dohUrls []string) []string {
	if self == nil {
		return dohUrls
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.dohUrls) == 0 {
		return dohUrls
	}
	kept := make([]string, 0, len(dohUrls))
	for _, dohUrl := range dohUrls {
		if !self.dohUrls[dohUrl] {
			kept = append(kept, dohUrl)
		}
	}
	return kept
}

// The next pass of a lookup over dohUrls, and the servers it asks, in order.
// While the owner requires post-quantum, the pass holds its requests to
// built-in servers to the hybrid, and asks every server the user chose and
// the built-in servers that neither a plain answer holds off
// (serverStats.recordPlain) nor an earlier pass of the lookup refused. When
// none is left, the list has no server of the user's and none of its built-in
// servers offers the hybrid, and the pass carries the lookup plain over all of
// them, counted and logged, rather than not at all
// (net_http_doh_key_exchange.go). Otherwise the pass asks all of them, as
// before.
func (self *dohClient) keyExchangePass(dohUrls []string, refusals *dohPlainRefusals) (*dohKeyExchangePass, []string) {
	if !self.postQuantumRequiredNow() {
		return &dohKeyExchangePass{refusals: refusals}, dohUrls
	}
	unrefusedDohUrls := refusals.without(self.stats.withoutPlain(dohUrls, time.Now()))
	servers := make([]string, 0, len(dohUrls))
	for _, dohUrl := range dohUrls {
		// a server the user chose is never left out, whatever it answered
		if !self.postQuantumHeld(dohUrl) || slices.Contains(unrefusedDohUrls, dohUrl) {
			servers = append(servers, dohUrl)
		}
	}
	if len(servers) == 0 && 0 < len(dohUrls) {
		dohKeyExchangePlainLookupCounts[self.path].Add(1)
		if emit, suppressed := controlDialThrottle("doh key exchange plain|" + self.path.String()).Allow(time.Now()); emit {
			loggerOrDefault(self.log).Infof(
				"[doh]%s: post quantum is on and none of the lookup's %d resolvers offers the hybrid; carried plain (%d suppressed)\n",
				self.path, len(dohUrls), suppressed,
			)
		}
		return &dohKeyExchangePass{refusals: refusals}, dohUrls
	}
	return &dohKeyExchangePass{postQuantum: true, refusals: refusals}, servers
}

// Runs a lookup over dohUrls in passes (dohClient.keyExchangePass), and
// returns the result of the last. A pass held to the hybrid that ends
// unanswered after it refused servers for a plain key exchange is followed at
// once by the next, over the servers left, or plain over all of them when none
// is left. Every pass that is followed refused at least one server the next
// leaves out, so the passes end, at the latest with the plain one. A pass that
// is answered, that is not held, that refused nothing, or whose ctx ended, is
// the last. pass returns its result and whether it was answered.
func dohKeyExchangePasses[T any](
	ctx context.Context,
	client *dohClient,
	dohUrls []string,
	pass func(keyExchangePass *dohKeyExchangePass, servers []string) (T, bool),
) T {
	refusals := &dohPlainRefusals{}
	for {
		keyExchangePass, servers := client.keyExchangePass(dohUrls, refusals)
		refusalCount := refusals.count()
		result, answered := pass(keyExchangePass, servers)
		if answered || !keyExchangePass.postQuantum || refusals.count() == refusalCount || ctx.Err() != nil {
			return result
		}
	}
}

// Releases the idle pooled connections of both http clients.
func (self *dohClient) closeIdleConnections() {
	self.httpClient.CloseIdleConnections()
	self.postQuantumHttpClient.closeIdleConnections()
}

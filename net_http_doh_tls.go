package connect

// net_http_doh_tls.go — the DoH clients' tls dials, with the server's chain
// verified through a verified-chain cache (net_tls_chain_cache.go).
//
// A DoH client (`httpClientWithDialer`) dials its servers with Go's tls, which
// verifies the server's whole chain on every full handshake: a few ecdsa and
// rsa signature checks, most of a DoH handshake's cpu in a proxy process. The
// servers present the same chain on every dial, so the clients here verify it
// through `processDohTlsVerifiedChainCache`. The cache remembers only a
// verification that succeeded, keyed by the exact certificate bytes, the server
// name and the root pool, and answers it again only while the dial's clock is
// inside every certificate's validity window. The leaf's name is checked on
// every handshake. Anything else verifies in full, exactly as Go's tls does,
// and an error is never remembered.
//
// Go's tls replaces its chain verification only all at once
// (`tls.Config.InsecureSkipVerify` with `tls.Config.VerifyConnection`), and the
// callback learns the server name only from sni, which is empty for a server
// named by its address, as the default DoH servers are. So the client's
// transport makes its tls dials itself (`http.Transport.DialTLSContext`), as
// net/http makes them (`Transport.dial` and `persistConn.addTLS`: the same
// configuration, server name, handshake timeout and close on failure), with a
// configuration of its own for each dial, which knows the name.
//
// With its verification skipped, Go's tls also skips its checks of a stored
// session before it offers it for resumption (`Conn.loadSession`): that the
// session's chain was verified, that its leaf holds the name, and that one of
// its verified chains is still valid and rooted in the pool. The client keeps
// its sessions in its own store (`dohTlsSessionStore`), the lru of
// `tls.NewLRUClientSessionCache` with the same bound and order, which also
// keeps the verified chains of the handshake each session came from. Each dial
// runs Go's checks on a session before it offers it. So the same handshakes are
// full or resumed as with Go's own verification, and a resumed handshake is
// accepted as Go accepts it, without verifying its chain again.
//
// Unchanged: Go's tls checks key possession (the server's signature, the rsa
// key transport, the Finished macs) after this, on every handshake, and a
// refusal is the same `*tls.CertificateVerificationError` with the same x509
// error, after the same alert. Changed: a connection reports no
// `tls.ConnectionState.VerifiedChains`, as Go reports a skipped verification.
// Nothing in the DoH clients reads them.
//
// Served are the clients whose configuration Go itself would verify (no
// verification callback, not skipped, no ech, not in fips 140 mode) with the
// client's own session store, against a root pool registered with the cache or
// the system roots where Go verifies against them itself. On windows, darwin
// and ios Go asks the platform's verifier for the system roots, which may
// consult more than the certificate bytes, so a client there with the system
// roots verifies as before. A chain that verified under the system roots
// verifies under them for the process's life: Go loads them once.
//
// The cache is process wide, like the platform dials' (a separate instance, so
// the two keep their own counts and bounds). It holds facts about public
// certificate bytes under a root pool, the same for every owner, and nothing on
// the wire depends on it. It holds no dns answer and no admission or lifecycle
// state, so it is not the DoH state each owner keeps for itself (CODESTYLE.md):
// an owner that closes leaves it to the others, and its bound and its short
// lock (no I/O and no verification inside it) let no owner hold another back.
// A cache per owner would be cold for exactly the short-lived owners, a new
// hosted device or a one-shot query, that make the full handshakes.

import (
	"container/list"
	"context"
	"crypto/fips140"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// processDohTlsVerifiedChainCache verifies the DoH clients' chains
// (`newDohTlsChainVerifier`).
var processDohTlsVerifiedChainCache = newTlsVerifiedChainCache(defaultTlsVerifiedChainCacheSettings())

// The identity the system roots verify under in a verified-chain cache: a
// registered pool's identity is never zero.
const dohTlsSystemRootPoolIdentity uint64 = 0

// DohTlsHandshakeStats counts the tls handshakes of the DoH clients whose
// chains `processDohTlsVerifiedChainCache` verifies (net_http_doh_tls.go),
// since the process started. A client that verifies as before is not counted.
type DohTlsHandshakeStats struct {
	// handshakes that verified the server's chain: full handshakes
	FullCount uint64
	// handshakes that resumed a session, which Go does not verify again
	ResumedCount uint64
	// full handshakes a remembered verification answered
	CacheHitCount uint64
	// full handshakes that verified the chain in full
	CacheMissCount uint64
	// full handshakes refused because the chain did not verify
	RefusedCount uint64
}

var dohTlsHandshakeCounts struct {
	full      atomic.Uint64
	resumed   atomic.Uint64
	cacheHit  atomic.Uint64
	cacheMiss atomic.Uint64
	refused   atomic.Uint64
}

// GetDohTlsHandshakeStats returns the DoH clients' tls handshake counts.
func GetDohTlsHandshakeStats() DohTlsHandshakeStats {
	return DohTlsHandshakeStats{
		FullCount:      dohTlsHandshakeCounts.full.Load(),
		ResumedCount:   dohTlsHandshakeCounts.resumed.Load(),
		CacheHitCount:  dohTlsHandshakeCounts.cacheHit.Load(),
		CacheMissCount: dohTlsHandshakeCounts.cacheMiss.Load(),
		RefusedCount:   dohTlsHandshakeCounts.refused.Load(),
	}
}

// Whether Go verifies a chain against the system roots itself, with a nil
// root pool, rather than asking the platform's verifier (crypto/x509
// `Certificate.Verify`).
func dohTlsSystemRootsVerifiedByGo(goos string) bool {
	switch goos {
	case "windows", "darwin", "ios":
		return false
	default:
		return true
	}
}

// The chain verification of one DoH client's tls dials, with the client's
// sessions. Safe for concurrent use.
type dohTlsChainVerifier struct {
	cache            *tlsVerifiedChainCache
	rootPoolIdentity uint64
	// nil is the system roots
	rootPool *x509.CertPool
	// the operating system, which selects Go's check of a stored session's
	// chains
	goos     string
	sessions *dohTlsSessionStore
}

// The verifier of a DoH client with the tls configuration config, or nil when
// cache does not serve the client (see the file comment): then the client
// verifies as before. sessionCacheCapacity bounds the client's sessions, as
// `tls.NewLRUClientSessionCache` takes it. goos is the operating system
// (`runtime.GOOS`).
func newDohTlsChainVerifier(cache *tlsVerifiedChainCache, config *tls.Config, sessionCacheCapacity int, goos string) *dohTlsChainVerifier {
	if cache == nil || cache.settings.MaxEntryCount <= 0 || cache.settings.MaxEntryAge <= 0 {
		return nil
	}
	if config.InsecureSkipVerify || config.VerifyPeerCertificate != nil || config.VerifyConnection != nil {
		return nil
	}
	// ech verifies a rejection differently, and fips 140 mode filters the
	// verified chains
	if config.EncryptedClientHelloConfigList != nil || fips140.Enabled() {
		return nil
	}
	// a session cache of the caller's may hold sessions of other
	// configurations, whose verification this client cannot know
	if config.ClientSessionCache != nil {
		return nil
	}
	var rootPoolIdentity uint64
	if config.RootCAs == nil {
		if !dohTlsSystemRootsVerifiedByGo(goos) {
			return nil
		}
		rootPoolIdentity = dohTlsSystemRootPoolIdentity
	} else {
		identity, ok := cache.rootPoolIdentity(config.RootCAs)
		if !ok {
			return nil
		}
		rootPoolIdentity = identity
	}
	return &dohTlsChainVerifier{
		cache:            cache,
		rootPoolIdentity: rootPoolIdentity,
		rootPool:         config.RootCAs,
		goos:             goos,
		sessions:         newDohTlsSessionStore(sessionCacheCapacity),
	}
}

// The DialTLSContext of the client's transport: the tcp dial over dialContext
// and the tls handshake as net/http makes them for transport (net/http
// transport.go `Transport.dial` and `persistConn.addTLS`), with a configuration
// for each dial that verifies through the cache. The handshake timeout runs as
// net/http runs it, on a timer that closes the connection, and its error reads
// as net/http's (`dohTlsHandshakeTimeoutError`).
func (self *dohTlsChainVerifier) dialTlsContext(transport *http.Transport, dialContext DialContextFunction) func(ctx context.Context, network string, addr string) (net.Conn, error) {
	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		plainConn, err := dialContext(ctx, network, addr)
		if plainConn == nil && err == nil {
			err = errors.New("net/http: Transport.DialContext hook returned (nil, nil)")
		}
		if err != nil {
			return nil, err
		}
		serverName, _, err := net.SplitHostPort(addr)
		if err != nil {
			plainConn.Close()
			return nil, err
		}
		// read at the dial, as net/http reads it: the transport settles its
		// application protocols at its first request
		config := transport.TLSClientConfig.Clone()
		if config.ServerName == "" {
			config.ServerName = serverName
		}
		dial := &dohTlsDial{
			verifier:   self,
			serverName: config.ServerName,
			time:       config.Time,
		}
		// the dial verifies the chain in place of Go's tls, and checks a
		// stored session before Go offers it
		config.InsecureSkipVerify = true
		config.VerifyConnection = dial.verifyConnection
		config.ClientSessionCache = dial
		tlsConn := tls.Client(plainConn, config)
		// net/http's timer, rather than a context deadline: the timeout closes
		// the connection and its error is net/http's
		errc := make(chan error, 2)
		var timer *time.Timer
		if timeout := transport.TLSHandshakeTimeout; timeout != 0 {
			timer = time.AfterFunc(timeout, func() {
				errc <- dohTlsHandshakeTimeoutError{}
			})
		}
		go func() {
			err := tlsConn.HandshakeContext(ctx)
			if timer != nil {
				timer.Stop()
			}
			errc <- err
		}()
		if err := <-errc; err != nil {
			plainConn.Close()
			if err == (dohTlsHandshakeTimeoutError{}) {
				// the handshake returns once its connection is closed
				<-errc
			}
			return nil, err
		}
		return tlsConn, nil
	}
}

// net/http's tls handshake timeout error (transport.go
// `tlsHandshakeTimeoutError`, unexported): the same text, a timeout and
// temporary.
type dohTlsHandshakeTimeoutError struct{}

func (self dohTlsHandshakeTimeoutError) Timeout() bool {
	return true
}

func (self dohTlsHandshakeTimeoutError) Temporary() bool {
	return true
}

func (self dohTlsHandshakeTimeoutError) Error() string {
	return "net/http: TLS handshake timeout"
}

// One tls dial of a DoH client: its configuration's session cache, which runs
// Go's checks of a stored session before Go offers it, and its chain
// verification (`tls.Config.VerifyConnection`). Get and verifyConnection run
// on the handshake's goroutine; Put may run later, on the connection's reader.
type dohTlsDial struct {
	verifier   *dohTlsChainVerifier
	serverName string
	// the dial's clock (`tls.Config.Time`); nil is the wall clock
	time func() time.Time
	// the leaf and verified chains of the handshake, which the sessions the
	// connection stores keep: the offered session's until a full handshake
	// verifies
	verified atomic.Pointer[dohTlsDialVerification]
}

type dohTlsDialVerification struct {
	leaf           *x509.Certificate
	verifiedChains [][]*x509.Certificate
}

func (self *dohTlsDial) now() time.Time {
	if self.time != nil {
		return self.time()
	}
	return time.Now()
}

// Offers the client's stored session for sessionKey only where Go's tls offers
// one to a dial whose chain it verifies itself (crypto/tls handshake_client.go
// `Conn.loadSession`), in Go's order:
//   - the leaf's validity has not ended (else the session is dropped);
//   - the handshake that made the session verified its chain;
//   - the leaf holds the dial's server name;
//   - one of the verified chains is valid now and rooted in the dial's roots
//     (else the session is dropped).
//
// Go then makes its remaining checks, the leaf's end among them, as before.
func (self *dohTlsDial) Get(sessionKey string) (*tls.ClientSessionState, bool) {
	entry, ok := self.verifier.sessions.get(sessionKey)
	if !ok || entry.session == nil {
		return entry.session, ok
	}
	now := self.now()
	if entry.leaf != nil && now.After(entry.leaf.NotAfter) {
		self.verifier.sessions.put(sessionKey, nil, nil, nil)
		return nil, false
	}
	if entry.leaf == nil || len(entry.verifiedChains) == 0 {
		return nil, false
	}
	if err := entry.leaf.VerifyHostname(self.serverName); err != nil {
		return nil, false
	}
	options := x509.VerifyOptions{
		CurrentTime: now,
		Roots:       self.verifier.rootPool,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if !dohTlsAnyValidVerifiedChain(entry.verifiedChains, options, self.verifier.goos) {
		self.verifier.sessions.put(sessionKey, nil, nil, nil)
		return nil, false
	}
	self.verified.Store(&dohTlsDialVerification{
		leaf:           entry.leaf,
		verifiedChains: entry.verifiedChains,
	})
	return entry.session, true
}

// Stores a session of the connection with the handshake's leaf and verified
// chains. A nil session drops sessionKey's, as Go asks.
func (self *dohTlsDial) Put(sessionKey string, session *tls.ClientSessionState) {
	if session == nil {
		self.verifier.sessions.put(sessionKey, nil, nil, nil)
		return
	}
	verified := self.verified.Load()
	if verified == nil {
		// a session of no verified handshake is never offered
		self.verifier.sessions.put(sessionKey, session, nil, nil)
		return
	}
	self.verifier.sessions.put(sessionKey, session, verified.leaf, verified.verifiedChains)
}

// Verifies the chain of a full handshake through the cache, as Go's tls would
// verify it (`Conn.verifyServerCertificate`, whose fips chain filter is off
// for a served client), and accepts a resumed one, which Go does not verify
// again: Get checked its session before Go offered it.
func (self *dohTlsDial) verifyConnection(state tls.ConnectionState) error {
	certificates := state.PeerCertificates
	if len(certificates) == 0 {
		// Go's tls refuses an empty certificate message before this
		return &tls.CertificateVerificationError{Err: errors.New("tls: the server presented no certificate")}
	}
	if state.DidResume {
		dohTlsHandshakeCounts.resumed.Add(1)
		return nil
	}
	dohTlsHandshakeCounts.full.Add(1)
	verifiedChains, cached, err := self.verifier.cache.verifyChain(
		self.verifier.rootPoolIdentity,
		self.verifier.rootPool,
		self.serverName,
		self.now(),
		certificates,
	)
	if cached {
		dohTlsHandshakeCounts.cacheHit.Add(1)
	} else {
		dohTlsHandshakeCounts.cacheMiss.Add(1)
	}
	if err != nil {
		dohTlsHandshakeCounts.refused.Add(1)
		return &tls.CertificateVerificationError{UnverifiedCertificates: certificates, Err: err}
	}
	self.verified.Store(&dohTlsDialVerification{
		leaf:           certificates[0],
		verifiedChains: verifiedChains,
	})
	return nil
}

// crypto/tls common.go `anyValidVerifiedChain`, which `Conn.loadSession` runs
// on a stored session's verified chains: one chain whose every certificate is
// valid at options.CurrentTime, and rooted in options.Roots. goos selects Go's
// check of the root, as runtime.GOOS does in Go.
func dohTlsAnyValidVerifiedChain(verifiedChains [][]*x509.Certificate, options x509.VerifyOptions, goos string) bool {
	for _, chain := range verifiedChains {
		if len(chain) == 0 {
			continue
		}
		if slices.ContainsFunc(chain, func(certificate *x509.Certificate) bool {
			return options.CurrentTime.Before(certificate.NotBefore) || options.CurrentTime.After(certificate.NotAfter)
		}) {
			continue
		}
		if goos == "windows" || goos == "darwin" || goos == "ios" {
			options.Intermediates = x509.NewCertPool()
			for _, certificate := range chain[1:max(1, len(chain)-1)] {
				options.Intermediates.AddCert(certificate)
			}
			if _, err := chain[0].Verify(options); err == nil {
				return true
			}
		} else {
			if _, err := chain[len(chain)-1].Verify(options); err == nil {
				return true
			}
		}
	}
	return false
}

// A DoH client's tls sessions in the lru of `tls.NewLRUClientSessionCache`
// (crypto/tls common.go `lruSessionCache`), with its bound and order exactly,
// each with the leaf and verified chains of the handshake it came from: what
// Go's tls keeps in a session it verified itself, and checks before it offers
// the session again. Its own Get and Put are the lru's alone; the client's
// dials use it through `dohTlsDial`. Safe for concurrent use.
type dohTlsSessionStore struct {
	capacity int

	stateLock sync.Mutex
	// most recently used first; each value is a *dohTlsSessionEntry
	entries    *list.List
	keyEntries map[string]*list.Element
}

type dohTlsSessionEntry struct {
	key     string
	session *tls.ClientSessionState
	// nil when not known
	leaf *x509.Certificate
	// empty when not known; such a session is never offered, as Go offers no
	// session it did not verify to a dial that verifies
	verifiedChains [][]*x509.Certificate
}

// A store of at most capacity sessions; less than one is
// `tls.NewLRUClientSessionCache`'s default, 64.
func newDohTlsSessionStore(capacity int) *dohTlsSessionStore {
	if capacity < 1 {
		capacity = 64
	}
	return &dohTlsSessionStore{
		capacity:   capacity,
		entries:    list.New(),
		keyEntries: map[string]*list.Element{},
	}
}

// `lruSessionCache.Put`, with the session's leaf and verified chains. A nil
// session drops key's entry; for a key with no entry, the lru stores it as an
// entry that answers nil, as Go's does.
func (self *dohTlsSessionStore) put(key string, session *tls.ClientSessionState, leaf *x509.Certificate, verifiedChains [][]*x509.Certificate) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if element, ok := self.keyEntries[key]; ok {
		if session == nil {
			self.entries.Remove(element)
			delete(self.keyEntries, key)
		} else {
			entry := element.Value.(*dohTlsSessionEntry)
			entry.session = session
			entry.leaf = leaf
			entry.verifiedChains = verifiedChains
			self.entries.MoveToFront(element)
		}
		return
	}
	if self.entries.Len() < self.capacity {
		self.keyEntries[key] = self.entries.PushFront(&dohTlsSessionEntry{
			key:            key,
			session:        session,
			leaf:           leaf,
			verifiedChains: verifiedChains,
		})
		return
	}
	element := self.entries.Back()
	entry := element.Value.(*dohTlsSessionEntry)
	delete(self.keyEntries, entry.key)
	entry.key = key
	entry.session = session
	entry.leaf = leaf
	entry.verifiedChains = verifiedChains
	self.entries.MoveToFront(element)
	self.keyEntries[key] = element
}

// `lruSessionCache.Get`: key's entry, a copy, made the most recently used.
func (self *dohTlsSessionStore) get(key string) (dohTlsSessionEntry, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	element, ok := self.keyEntries[key]
	if !ok {
		return dohTlsSessionEntry{}, false
	}
	self.entries.MoveToFront(element)
	return *element.Value.(*dohTlsSessionEntry), true
}

// Get is `tls.ClientSessionCache.Get` of the lru alone.
func (self *dohTlsSessionStore) Get(sessionKey string) (*tls.ClientSessionState, bool) {
	entry, ok := self.get(sessionKey)
	return entry.session, ok
}

// Put is `tls.ClientSessionCache.Put` of the lru alone: the session keeps no
// verified chains.
func (self *dohTlsSessionStore) Put(sessionKey string, session *tls.ClientSessionState) {
	self.put(sessionKey, session, nil, nil)
}

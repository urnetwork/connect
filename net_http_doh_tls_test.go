package connect

// net_http_doh_tls_test.go — the DoH clients' tls dials through the
// verified-chain cache (net_http_doh_tls.go), against Go's own verification.
// Each verdict case runs the same dials through a client whose chain Go's tls
// verifies, as net/http dials it, and through a client that verifies through
// the cache, and compares every step: the verdict, the error, and whether the
// handshake resumed. The cases cross the synthetic pki of the chain cache tests
// (net_tls_chain_cache_test.go) with names, certificates, roots, tls versions,
// clocks and a server that renews its certificate.

import (
	"context"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A synthetic address the IP-named test servers are certified for.
const testDohTlsServerIp = "192.0.2.53"

// A local tls server for the DoH dial tests: it presents the certificate it
// holds now, keeps one ticket key across certificate changes (so a session
// can resume after a renewal, as at a real server), and writes one byte after
// each handshake so a client's read takes in a tls 1.3 ticket.
type testDohTlsServer struct {
	address     string
	certificate atomic.Pointer[tls.Certificate]
	close       func()
}

func newTestDohTlsServer(t testing.TB, certificate tls.Certificate, maxVersion uint16) *testDohTlsServer {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &testDohTlsServer{
		address: listener.Addr().String(),
	}
	server.certificate.Store(&certificate)
	config := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return server.certificate.Load(), nil
		},
		MaxVersion: maxVersion,
		NextProtos: []string{"h2", "http/1.1"},
	}
	var connections sync.WaitGroup
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer connections.Done()
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(30 * time.Second))
				tlsConn := tls.Server(conn, config)
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				if _, err := tlsConn.Write([]byte{1}); err != nil {
					return
				}
				io.Copy(io.Discard, tlsConn)
			}()
		}
	}()
	var closeOnce sync.Once
	server.close = func() {
		closeOnce.Do(func() {
			listener.Close()
			connections.Wait()
		})
	}
	t.Cleanup(server.close)
	return server
}

// A leaf for serverName, a DNS name or an address, valid from notBefore to
// notAfter, with the chain the server presents and the leaf's key.
func newTestDohTlsLeaf(t testing.TB, pki *testTlsChainPki, serverName string, notBefore time.Time, notAfter time.Time) tls.Certificate {
	t.Helper()
	template := &x509.Certificate{
		Subject:     pkix.Name{CommonName: serverName},
		NotBefore:   notBefore,
		NotAfter:    notAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(serverName); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{serverName}
	}
	leafKey := newTestTlsChainKey(t, elliptic.P256())
	leaf := newTestTlsChainCertificate(t, template, pki.intermediate, &leafKey.PublicKey, pki.intermediateKey)
	chain := [][]byte{leaf.Raw, pki.intermediate.Raw}
	if pki.crossRoot != nil {
		chain = append(chain, pki.crossRoot.Raw)
	}
	return tls.Certificate{
		Certificate: chain,
		PrivateKey:  leafKey,
		Leaf:        leaf,
	}
}

// The certificate with one byte of the leaf's signature changed: it parses,
// and no longer verifies.
func testDohTlsChangedByte(certificate tls.Certificate) tls.Certificate {
	leafDer := slices.Clone(certificate.Certificate[0])
	leafDer[len(leafDer)-1] ^= 0x01
	chain := slices.Clone(certificate.Certificate)
	chain[0] = leafDer
	return tls.Certificate{
		Certificate: chain,
		PrivateKey:  certificate.PrivateKey,
	}
}

// One DoH client's tls dials to a server: either Go's own, as net/http makes
// them (`persistConn.addTLS`: the template's clone with the server name), or
// through the verified-chain cache (`dohTlsChainVerifier.dialTlsContext`).
type testDohTlsClient struct {
	template *tls.Config
	// nil for Go's own dials
	dialTls func(ctx context.Context, network string, addr string) (net.Conn, error)
}

// A client of server with Go's own verification: the template with its own
// lru of tickets, as `httpClientWithDialer` builds it for an unserved client.
func newTestDohTlsGoClient(rootPool *x509.CertPool, clock *testTlsChainClock) *testDohTlsClient {
	return &testDohTlsClient{
		template: &tls.Config{
			RootCAs:            rootPool,
			Time:               clock.now,
			NextProtos:         []string{"h2", "http/1.1"},
			ClientSessionCache: tls.NewLRUClientSessionCache(DefaultDohSettings().TlsSessionCacheCapacity),
		},
	}
}

// A client of server that verifies through cache, as `httpClientWithDialer`
// builds it for a served client.
func newTestDohTlsCachedClient(t testing.TB, cache *tlsVerifiedChainCache, rootPool *x509.CertPool, clock *testTlsChainClock, server *testDohTlsServer) (*testDohTlsClient, *dohTlsChainVerifier) {
	t.Helper()
	template := &tls.Config{
		RootCAs:    rootPool,
		Time:       clock.now,
		NextProtos: []string{"h2", "http/1.1"},
	}
	verifier := newDohTlsChainVerifier(cache, template, DefaultDohSettings().TlsSessionCacheCapacity, runtime.GOOS)
	if verifier == nil {
		t.Fatal("the cache does not serve the client")
	}
	template.ClientSessionCache = verifier.sessions
	transport := &http.Transport{
		TLSClientConfig:     template,
		TLSHandshakeTimeout: 30 * time.Second,
	}
	dialContext := func(ctx context.Context, network string, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", server.address)
	}
	return &testDohTlsClient{
		template: template,
		dialTls:  verifier.dialTlsContext(transport, dialContext),
	}, verifier
}

// Dials server for serverName, completes the handshake and reads the server's
// byte. The state is the connection's as a caller reads it.
func (self *testDohTlsClient) dial(t testing.TB, server *testDohTlsServer, serverName string) (tls.ConnectionState, error) {
	t.Helper()
	state, handshakeErr, err := self.dialOnce(server, serverName)
	if err != nil {
		t.Fatal(err)
	}
	return state, handshakeErr
}

// dial without the test: handshakeErr is the handshake's refusal, err a
// failure of the test's own setup or of the read after an accepted handshake.
// Safe to call from any goroutine.
func (self *testDohTlsClient) dialOnce(server *testDohTlsServer, serverName string) (state tls.ConnectionState, handshakeErr error, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var tlsConn *tls.Conn
	if self.dialTls == nil {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", server.address)
		if err != nil {
			return tls.ConnectionState{}, nil, err
		}
		config := self.template.Clone()
		if config.ServerName == "" {
			config.ServerName = serverName
		}
		tlsConn = tls.Client(conn, config)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return tls.ConnectionState{}, err, nil
		}
	} else {
		conn, err := self.dialTls(ctx, "tcp", net.JoinHostPort(serverName, "443"))
		if err != nil {
			return tls.ConnectionState{}, err, nil
		}
		tlsConn = conn.(*tls.Conn)
	}
	defer tlsConn.Close()
	tlsConn.SetDeadline(time.Now().Add(30 * time.Second))
	var b [1]byte
	if _, err := io.ReadFull(tlsConn, b[:]); err != nil {
		return tls.ConnectionState{}, nil, fmt.Errorf("read after the handshake: %w", err)
	}
	return tlsConn.ConnectionState(), nil, nil
}

// Fails unless the cached client's verdict is Go's: both accept, resumed or
// full alike, over the same version with the same certificates, or both
// refuse with the same error type, cause and text. A cached connection reports
// no verified chains, as Go reports a skipped verification.
func assertTestDohTlsSameVerdict(t *testing.T, description string, cachedState tls.ConnectionState, cachedErr error, goState tls.ConnectionState, goErr error) {
	t.Helper()
	if (cachedErr == nil) != (goErr == nil) {
		t.Fatalf("%s: cached err = %v, go err = %v", description, cachedErr, goErr)
	}
	if cachedErr != nil {
		if fmt.Sprintf("%T", cachedErr) != fmt.Sprintf("%T", goErr) || cachedErr.Error() != goErr.Error() {
			t.Fatalf("%s: cached err = %v (%T), go err = %v (%T)", description, cachedErr, cachedErr, goErr, goErr)
		}
		var cachedVerificationErr *tls.CertificateVerificationError
		var goVerificationErr *tls.CertificateVerificationError
		if errors.As(cachedErr, &cachedVerificationErr) != errors.As(goErr, &goVerificationErr) {
			t.Fatalf("%s: one refusal is a certificate verification error and the other is not", description)
		}
		if cachedVerificationErr != nil && fmt.Sprintf("%T", cachedVerificationErr.Err) != fmt.Sprintf("%T", goVerificationErr.Err) {
			t.Fatalf("%s: cached cause %T, go cause %T", description, cachedVerificationErr.Err, goVerificationErr.Err)
		}
		return
	}
	if cachedState.DidResume != goState.DidResume || cachedState.Version != goState.Version {
		t.Fatalf("%s: cached resumed=%t version=%x, go resumed=%t version=%x", description, cachedState.DidResume, cachedState.Version, goState.DidResume, goState.Version)
	}
	if !slices.EqualFunc(cachedState.PeerCertificates, goState.PeerCertificates, func(a *x509.Certificate, b *x509.Certificate) bool {
		return a.Equal(b)
	}) {
		t.Fatalf("%s: the clients saw different certificates", description)
	}
	if len(cachedState.VerifiedChains) != 0 || len(goState.VerifiedChains) == 0 {
		t.Fatalf("%s: cached chains %d, go chains %d", description, len(cachedState.VerifiedChains), len(goState.VerifiedChains))
	}
}

// The cached client's verdict is Go's at every step of every case: tls 1.3 and
// 1.2; a DNS name and an address, each right and wrong; a plain chain, a
// cross-signed one and one whose intermediate ends before the leaf; a genuine
// leaf, one with a changed byte, one held without its key, an expired one and
// one not yet valid; the client's roots holding the chain's root or not; and a
// server that keeps its certificate or renews it once the intermediate ended.
// Each case dials twice (a full handshake, then a resumption where Go resumes),
// twice more after the intermediate ended, and once after the leaf ended. The
// cache is shared by all the cases, as in a process.
func TestDohTlsVerdictsMatchGoTls(t *testing.T) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	leafNotAfter := now.Add(2 * time.Hour)
	intermediateEnd := now.Add(time.Hour)
	pkis := map[string]*testTlsChainPki{
		"plain":       newTestTlsChainPki(t, now, false),
		"cross":       newTestTlsChainPki(t, now, true),
		"short":       newTestTlsChainPkiWithIntermediateWindow(t, now, now.Add(-365*24*time.Hour), intermediateEnd, false),
		"other roots": newTestTlsChainPki(t, now, false),
		"renewal":     newTestTlsChainPki(t, now, false),
	}
	// the clients' roots: every pki's but one, which stands for a root the
	// clients do not hold
	clientRootPool := x509.NewCertPool()
	for name, pki := range pkis {
		if name != "other roots" {
			clientRootPool.AddCert(pki.root)
		}
	}
	cache := newTestTlsChainCache(clock, clientRootPool)

	type leafVariant struct {
		name        string
		certificate func(pki *testTlsChainPki, serverName string) tls.Certificate
	}
	leafVariants := []leafVariant{
		{"genuine", func(pki *testTlsChainPki, serverName string) tls.Certificate {
			return newTestDohTlsLeaf(t, pki, serverName, now.Add(-time.Hour), leafNotAfter)
		}},
		{"changed byte", func(pki *testTlsChainPki, serverName string) tls.Certificate {
			return testDohTlsChangedByte(newTestDohTlsLeaf(t, pki, serverName, now.Add(-time.Hour), leafNotAfter))
		}},
		{"without its key", func(pki *testTlsChainPki, serverName string) tls.Certificate {
			return testTlsChainImpostor(t, newTestDohTlsLeaf(t, pki, serverName, now.Add(-time.Hour), leafNotAfter))
		}},
		{"expired", func(pki *testTlsChainPki, serverName string) tls.Certificate {
			return newTestDohTlsLeaf(t, pki, serverName, now.Add(-2*time.Hour), now.Add(-time.Hour))
		}},
		{"not yet valid", func(pki *testTlsChainPki, serverName string) tls.Certificate {
			return newTestDohTlsLeaf(t, pki, serverName, now.Add(30*time.Minute), leafNotAfter)
		}},
	}
	type nameVariant struct {
		certified string
		dialed    string
	}
	nameVariants := []nameVariant{
		{testTlsChainServerName, testTlsChainServerName},
		{testTlsChainServerName, testTlsChainOtherServerName},
		{testDohTlsServerIp, testDohTlsServerIp},
		{testDohTlsServerIp, "192.0.2.54"},
	}

	caseCount := 0
	for _, maxVersion := range []uint16{tls.VersionTLS13, tls.VersionTLS12} {
		for _, pkiName := range []string{"plain", "cross", "short", "other roots"} {
			for _, leaf := range leafVariants {
				for _, name := range nameVariants {
					for _, renew := range []bool{false, true} {
						clock.set(now)
						caseCount += 1
						description := fmt.Sprintf("version %x, %s pki, %s leaf, %s dialed as %s, renewed %t", maxVersion, pkiName, leaf.name, name.certified, name.dialed, renew)
						server := newTestDohTlsServer(t, leaf.certificate(pkis[pkiName], name.certified), maxVersion)
						goClient := newTestDohTlsGoClient(clientRootPool, clock)
						cachedClient, _ := newTestDohTlsCachedClient(t, cache, clientRootPool, clock, server)
						step := func(stepName string) {
							goState, goErr := goClient.dial(t, server, name.dialed)
							cachedState, cachedErr := cachedClient.dial(t, server, name.dialed)
							assertTestDohTlsSameVerdict(t, description+", "+stepName, cachedState, cachedErr, goState, goErr)
						}
						step("first")
						step("second")
						clock.set(intermediateEnd.Add(time.Minute))
						if renew {
							renewed := newTestDohTlsLeaf(t, pkis["renewal"], name.certified, now.Add(-time.Hour), leafNotAfter)
							server.certificate.Store(&renewed)
						}
						step("after the intermediate ended")
						step("after the intermediate ended, again")
						clock.set(leafNotAfter.Add(time.Minute))
						step("after the leaf ended")
						server.close()
					}
				}
			}
		}
	}
	if caseCount != 2*4*len(leafVariants)*len(nameVariants)*2 {
		t.Fatalf("ran %d cases", caseCount)
	}
}

// The first case above, step by step: the second dial resumes for both
// clients, so the comparison covers resumption and not only full handshakes.
func TestDohTlsResumesWhereGoResumes(t *testing.T) {
	for _, maxVersion := range []uint16{tls.VersionTLS13, tls.VersionTLS12} {
		now := time.Now()
		clock := newTestTlsChainClock(now)
		pki := newTestTlsChainPki(t, now, false)
		server := newTestDohTlsServer(t, newTestDohTlsLeaf(t, pki, testDohTlsServerIp, now.Add(-time.Hour), now.Add(time.Hour)), maxVersion)
		cache := newTestTlsChainCache(clock, pki.rootPool)
		goClient := newTestDohTlsGoClient(pki.rootPool, clock)
		cachedClient, _ := newTestDohTlsCachedClient(t, cache, pki.rootPool, clock, server)
		for _, resumed := range []bool{false, true, true} {
			goState, goErr := goClient.dial(t, server, testDohTlsServerIp)
			cachedState, cachedErr := cachedClient.dial(t, server, testDohTlsServerIp)
			assertTestDohTlsSameVerdict(t, fmt.Sprintf("version %x", maxVersion), cachedState, cachedErr, goState, goErr)
			if cachedState.DidResume != resumed {
				t.Fatalf("version %x: resumed = %t, want %t", maxVersion, cachedState.DidResume, resumed)
			}
		}
	}
}

// A session whose verified chains all ended while its leaf has not is not
// offered, and is dropped, as Go drops it: with a renewed server the next dial
// is a full handshake that succeeds, never a resumption that is refused.
func TestDohTlsDropsASessionWhoseChainEnded(t *testing.T) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	intermediateEnd := now.Add(time.Hour)
	shortPki := newTestTlsChainPkiWithIntermediateWindow(t, now, now.Add(-365*24*time.Hour), intermediateEnd, false)
	renewalPki := newTestTlsChainPki(t, now, false)
	rootPool := x509.NewCertPool()
	rootPool.AddCert(shortPki.root)
	rootPool.AddCert(renewalPki.root)
	server := newTestDohTlsServer(t, newTestDohTlsLeaf(t, shortPki, testDohTlsServerIp, now.Add(-time.Hour), now.Add(2*time.Hour)), 0)
	cache := newTestTlsChainCache(clock, rootPool)
	cachedClient, verifier := newTestDohTlsCachedClient(t, cache, rootPool, clock, server)
	if _, err := cachedClient.dial(t, server, testDohTlsServerIp); err != nil {
		t.Fatal(err)
	}
	if _, ok := verifier.sessions.Get(testDohTlsServerIp); !ok {
		t.Fatal("the full handshake stored no session")
	}

	clock.set(intermediateEnd.Add(time.Minute))
	renewed := newTestDohTlsLeaf(t, renewalPki, testDohTlsServerIp, now.Add(-time.Hour), now.Add(2*time.Hour))
	server.certificate.Store(&renewed)
	state, err := cachedClient.dial(t, server, testDohTlsServerIp)
	if err != nil {
		t.Fatalf("err = %v, want a full handshake with the renewed chain", err)
	}
	if state.DidResume || !state.PeerCertificates[0].Equal(renewed.Leaf) {
		t.Fatalf("resumed = %t, want a full handshake with the renewed leaf", state.DidResume)
	}
}

// A second full handshake of the same chain, name and roots reuses the first
// one's verification: one chain verification for both. This is the saving; it
// fails if the dials verify in full again.
func TestDohTlsSecondFullHandshakeReusesTheVerification(t *testing.T) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	pki := newTestTlsChainPki(t, now, true)
	server := newTestDohTlsServer(t, newTestDohTlsLeaf(t, pki, testDohTlsServerIp, now.Add(-time.Hour), now.Add(time.Hour)), 0)
	cache := newTestTlsChainCache(clock, pki.rootPool)
	// two clients, as two owners or two one-shot queries: no shared ticket, so
	// both handshakes are full
	for range 2 {
		cachedClient, _ := newTestDohTlsCachedClient(t, cache, pki.rootPool, clock, server)
		state, err := cachedClient.dial(t, server, testDohTlsServerIp)
		if err != nil || state.DidResume {
			t.Fatalf("err = %v, resumed = %t", err, state.DidResume)
		}
	}
	assertTestTlsChainStats(t, "two full handshakes", cache, TlsVerifiedChainCacheStats{HitCount: 1, MissCount: 1, StoreCount: 1, EntryCount: 1})
}

// A DoH client built by httpClientWithDialer verifies through the process
// cache where it serves the configuration, end to end: two one-shot queries,
// each with a client of its own, make two full handshakes and one chain
// verification. The counts are the process's (GetDohTlsHandshakeStats).
func TestDohTlsClientVerifiesThroughTheCache(t *testing.T) {
	server, url, serverClientConfig := newWarmTestDohServer(t, 4)
	defer server.Close()
	rootPool := serverClientConfig.RootCAs
	processDohTlsVerifiedChainCache.addRootPool(rootPool)
	defer processDohTlsVerifiedChainCache.testingRemoveRootPool(rootPool)

	settings := DefaultDohSettings()
	settings.RequestTimeout = 10 * time.Second
	settings.DnsResolverSettings = remoteDohResolverSettings(4, url)
	settings.DnsResolverSettings.TlsConfig = &tls.Config{RootCAs: rootPool}

	httpClient := httpClientWithDialer(settings, settings.DialContext)
	transport := httpClient.Transport.(*http.Transport)
	if transport.DialTLSContext == nil {
		t.Fatal("the client does not verify through the cache")
	}
	if _, ok := transport.TLSClientConfig.ClientSessionCache.(*dohTlsSessionStore); !ok {
		t.Fatalf("the client keeps its tickets in %T", transport.TLSClientConfig.ClientSessionCache)
	}
	if transport.TLSClientConfig.InsecureSkipVerify || transport.TLSClientConfig.VerifyConnection != nil {
		t.Fatal("the client's own configuration skips verification")
	}

	before := GetDohTlsHandshakeStats()
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		result := DohQuery(ctx, 4, "A", settings, "one-shot.example")
		cancel()
		if _, ok := result[testLoopbackAddr(4)]; !ok {
			t.Fatalf("query = %v", result)
		}
	}
	after := GetDohTlsHandshakeStats()
	if after.FullCount-before.FullCount < 2 || after.CacheMissCount-before.CacheMissCount < 1 || after.CacheHitCount-before.CacheHitCount < 1 || after.RefusedCount != before.RefusedCount {
		t.Fatalf("stats moved from %+v to %+v, want two full handshakes, the second reusing the first's verification", before, after)
	}

	// a server the roots do not hold is refused, as by Go's tls
	untrusted := &tls.Config{RootCAs: x509.NewCertPool()}
	processDohTlsVerifiedChainCache.addRootPool(untrusted.RootCAs)
	defer processDohTlsVerifiedChainCache.testingRemoveRootPool(untrusted.RootCAs)
	settings.DnsResolverSettings.TlsConfig = untrusted
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if result := DohQuery(ctx, 4, "A", settings, "one-shot.example"); len(result) != 0 {
		t.Fatalf("query = %v from a server the roots do not hold", result)
	}
	if GetDohTlsHandshakeStats().RefusedCount == after.RefusedCount {
		t.Fatal("the refusal was not counted")
	}
}

// The tls dial the transport makes itself times out as net/http's own: a
// server that accepts and never answers the hello fails a request after the
// transport's handshake timeout, with the same error text, and a timeout.
func TestDohTlsHandshakeTimeoutMatchesNetHttp(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var connections sync.WaitGroup
	held := make(chan struct{})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer connections.Done()
				defer conn.Close()
				<-held
			}()
		}
	}()
	defer func() {
		listener.Close()
		close(held)
		connections.Wait()
	}()
	clock := newTestTlsChainClock(time.Now())
	rootPool := x509.NewCertPool()
	cache := newTestTlsChainCache(clock, rootPool)
	request := func(served bool) error {
		dialContext := func(ctx context.Context, network string, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", listener.Addr().String())
		}
		transport := &http.Transport{
			DialContext:         dialContext,
			TLSHandshakeTimeout: 200 * time.Millisecond,
			TLSClientConfig:     &tls.Config{RootCAs: rootPool},
		}
		if served {
			verifier := newDohTlsChainVerifier(cache, transport.TLSClientConfig, DefaultDohSettings().TlsSessionCacheCapacity, runtime.GOOS)
			transport.TLSClientConfig.ClientSessionCache = verifier.sessions
			transport.DialTLSContext = verifier.dialTlsContext(transport, dialContext)
		}
		defer transport.CloseIdleConnections()
		_, err := (&http.Client{Transport: transport}).Get("https://" + testDohTlsServerIp + "/dns-query")
		return err
	}
	goErr := request(false)
	cachedErr := request(true)
	if goErr == nil || cachedErr == nil || goErr.Error() != cachedErr.Error() {
		t.Fatalf("cached err = %v, go err = %v", cachedErr, goErr)
	}
	for _, err := range []error{goErr, cachedErr} {
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("err = %v, want a timeout", err)
		}
	}
}

// Only a configuration Go would verify itself, with the client's own tickets,
// against registered roots or the system roots where Go verifies them, is
// served; every other client verifies as before.
func TestDohTlsChainVerifierServesOnlyGoVerifiedConfigs(t *testing.T) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	registered := x509.NewCertPool()
	cache := newTestTlsChainCache(clock, registered)
	for _, c := range []struct {
		name   string
		config *tls.Config
		goos   string
		served bool
	}{
		{"system roots, linux", &tls.Config{}, "linux", true},
		{"system roots, android", &tls.Config{}, "android", true},
		{"system roots, darwin", &tls.Config{}, "darwin", false},
		{"system roots, ios", &tls.Config{}, "ios", false},
		{"system roots, windows", &tls.Config{}, "windows", false},
		{"registered roots, darwin", &tls.Config{RootCAs: registered}, "darwin", true},
		{"unregistered roots", &tls.Config{RootCAs: x509.NewCertPool()}, "linux", false},
		{"preset server name", &tls.Config{ServerName: "pinned.example"}, "linux", true},
		{"verification skipped", &tls.Config{InsecureSkipVerify: true}, "linux", false},
		{"peer certificate callback", &tls.Config{VerifyPeerCertificate: func([][]byte, [][]*x509.Certificate) error { return nil }}, "linux", false},
		{"connection callback", &tls.Config{VerifyConnection: func(tls.ConnectionState) error { return nil }}, "linux", false},
		{"ech", &tls.Config{EncryptedClientHelloConfigList: []byte{0}}, "linux", false},
		{"caller's tickets", &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(4)}, "linux", false},
	} {
		verifier := newDohTlsChainVerifier(cache, c.config, DefaultDohSettings().TlsSessionCacheCapacity, c.goos)
		if (verifier != nil) != c.served {
			t.Fatalf("%s: served = %t, want %t", c.name, verifier != nil, c.served)
		}
		if verifier != nil && c.config.RootCAs == nil && verifier.rootPoolIdentity != dohTlsSystemRootPoolIdentity {
			t.Fatalf("%s: the system roots verify under identity %d", c.name, verifier.rootPoolIdentity)
		}
	}
	// a cache that remembers nothing serves no client
	settings := defaultTlsVerifiedChainCacheSettings()
	settings.MaxEntryCount = 0
	if newDohTlsChainVerifier(newTlsVerifiedChainCache(settings), &tls.Config{}, DefaultDohSettings().TlsSessionCacheCapacity, "linux") != nil {
		t.Fatal("a cache that remembers nothing serves a client")
	}

	// httpClientWithDialer leaves an unserved client as it was
	unserved := DefaultDohSettings()
	unserved.DnsResolverSettings = remoteDohResolverSettings(4, "https://"+testDohTlsServerIp+"/dns-query")
	unserved.DnsResolverSettings.TlsConfig = &tls.Config{RootCAs: x509.NewCertPool()}
	transport := httpClientWithDialer(unserved, unserved.DialContext).Transport.(*http.Transport)
	if transport.DialTLSContext != nil {
		t.Fatal("an unserved client dials tls itself")
	}
	if _, ok := transport.TLSClientConfig.ClientSessionCache.(*dohTlsSessionStore); ok {
		t.Fatal("an unserved client keeps its tickets in the chain verifier's store")
	}
}

// The session store is crypto/tls's lru: on a long generated sequence of gets,
// puts and drops over a few keys, it answers each get as
// tls.NewLRUClientSessionCache does, with the same bound and order.
func TestDohTlsSessionStoreIsTheLru(t *testing.T) {
	for _, capacity := range []int{0, 1, 2, 3, 16} {
		store := newDohTlsSessionStore(capacity)
		lru := tls.NewLRUClientSessionCache(capacity)
		// a fixed seed, so the sequence is the same on every run
		random := mathrand.New(mathrand.NewPCG(uint64(capacity), 1204))
		keys := []string{"a", "b", "c", "d", "e"}
		for operation := range 20000 {
			key := keys[random.IntN(len(keys))]
			switch random.IntN(3) {
			case 0:
				storeSession, storeOk := store.Get(key)
				lruSession, lruOk := lru.Get(key)
				if storeSession != lruSession || storeOk != lruOk {
					t.Fatalf("capacity %d, operation %d: get %s = %p %t, lru %p %t", capacity, operation, key, storeSession, storeOk, lruSession, lruOk)
				}
			case 1:
				session := &tls.ClientSessionState{}
				store.Put(key, session)
				lru.Put(key, session)
			default:
				store.Put(key, nil)
				lru.Put(key, nil)
			}
		}
	}
}

// crypto/tls's check of a stored session's chains: a chain counts only while
// every certificate of it is valid, and only if rooted in the roots, on every
// operating system's form of the check.
func TestDohTlsAnyValidVerifiedChain(t *testing.T) {
	now := time.Now()
	pki := newTestTlsChainPkiWithIntermediateWindow(t, now, now.Add(-time.Hour), now.Add(time.Hour), false)
	leaf := newTestDohTlsLeaf(t, pki, testTlsChainServerName, now.Add(-time.Hour), now.Add(2*time.Hour))
	chain := []*x509.Certificate{leaf.Leaf, pki.intermediate, pki.root}
	otherRoots := newTestTlsChainPki(t, now, false).rootPool
	for _, goos := range []string{"linux", "darwin"} {
		for _, c := range []struct {
			name  string
			time  time.Time
			roots *x509.CertPool
			valid bool
		}{
			{"valid", now, pki.rootPool, true},
			{"intermediate ended", now.Add(90 * time.Minute), pki.rootPool, false},
			{"before the intermediate", now.Add(-90 * time.Minute), pki.rootPool, false},
			{"other roots", now, otherRoots, false},
		} {
			options := x509.VerifyOptions{
				CurrentTime: c.time,
				Roots:       c.roots,
				KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			}
			if valid := dohTlsAnyValidVerifiedChain([][]*x509.Certificate{chain}, options, goos); valid != c.valid {
				t.Fatalf("%s, %s: valid = %t, want %t", goos, c.name, valid, c.valid)
			}
		}
		if dohTlsAnyValidVerifiedChain(nil, x509.VerifyOptions{CurrentTime: now, Roots: pki.rootPool}, goos) {
			t.Fatalf("%s: no chain is valid", goos)
		}
	}
}

// Owners share only the verification: two resolvers (DohCache) of their own,
// each with its own tickets. One closing leaves the other resolving, and the
// other's full handshake reuses the verification the first one made. The
// counts are the process's (GetDohTlsHandshakeStats).
func TestDohTlsOwnersShareOnlyTheVerification(t *testing.T) {
	server, url, serverClientConfig := newWarmTestDohServer(t, 4)
	defer server.Close()
	rootPool := serverClientConfig.RootCAs
	processDohTlsVerifiedChainCache.addRootPool(rootPool)
	defer processDohTlsVerifiedChainCache.testingRemoveRootPool(rootPool)
	newSettings := func() *DohSettings {
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.RequestTimeout = 10 * time.Second
		settings.DnsResolverSettings = remoteDohResolverSettings(4, url)
		settings.DnsResolverSettings.TlsConfig = &tls.Config{RootCAs: rootPool}
		settings.DialContextSettings = &DialContextSettings{DialContext: (&net.Dialer{}).DialContext}
		return settings
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	first := NewDohCache(newSettings())
	second := NewDohCache(newSettings())
	defer second.Close()
	if addrs, _ := first.QueryResult(ctx, "A", "first.example"); len(addrs) == 0 {
		t.Fatal("the first owner did not resolve")
	}
	first.Close()
	before := GetDohTlsHandshakeStats()
	if addrs, _ := second.QueryResult(ctx, "A", "second.example"); len(addrs) == 0 {
		t.Fatal("the second owner did not resolve after the first closed")
	}
	after := GetDohTlsHandshakeStats()
	if after.FullCount-before.FullCount < 1 || after.ResumedCount != before.ResumedCount || after.CacheHitCount-before.CacheHitCount < 1 {
		t.Fatalf("stats moved from %+v to %+v, want a full handshake of the second owner's own that reused the verification", before, after)
	}
}

// Concurrent dials through one client and one cache, for the race detector:
// every dial is accepted, and its tickets land in the client's store.
func TestDohTlsConcurrentDials(t *testing.T) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	pki := newTestTlsChainPki(t, now, true)
	server := newTestDohTlsServer(t, newTestDohTlsLeaf(t, pki, testDohTlsServerIp, now.Add(-time.Hour), now.Add(time.Hour)), 0)
	cache := newTestTlsChainCache(clock, pki.rootPool)
	cachedClient, verifier := newTestDohTlsCachedClient(t, cache, pki.rootPool, clock, server)
	var dials sync.WaitGroup
	errs := make(chan error, 32)
	for range 32 {
		dials.Add(1)
		go func() {
			defer dials.Done()
			_, handshakeErr, err := cachedClient.dialOnce(server, testDohTlsServerIp)
			if handshakeErr != nil {
				errs <- handshakeErr
			} else if err != nil {
				errs <- err
			}
		}()
	}
	dials.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if _, ok := verifier.sessions.Get(testDohTlsServerIp); !ok {
		t.Fatal("no ticket was stored")
	}
	if stats := cache.stats(); stats.MissCount == 0 || stats.EntryCount != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

// Full DoH-style handshakes over loopback (no resumption), client and server in
// this process, with Go's chain verification and with the verification reused
// from the cache. The chain is the platform's shape (P-256 leaf, P-384
// intermediate, P-384 root cross-signed by the pool's root); the name is an
// address, as the default DoH servers'.
func BenchmarkDohTlsHandshakeGoVerified(b *testing.B) {
	benchmarkDohTlsHandshake(b, false)
}

func BenchmarkDohTlsHandshakeChainReused(b *testing.B) {
	benchmarkDohTlsHandshake(b, true)
}

func benchmarkDohTlsHandshake(b *testing.B, reuse bool) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	pki := newTestTlsChainPki(b, now, true)
	server := newTestDohTlsServer(b, newTestDohTlsLeaf(b, pki, testDohTlsServerIp, now.Add(-time.Hour), now.Add(time.Hour)), 0)
	var client *testDohTlsClient
	if reuse {
		client, _ = newTestDohTlsCachedClient(b, newTestTlsChainCache(clock, pki.rootPool), pki.rootPool, clock, server)
	} else {
		client = newTestDohTlsGoClient(pki.rootPool, clock)
	}
	client.template.SessionTicketsDisabled = true
	if _, err := client.dial(b, server, testDohTlsServerIp); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		state, err := client.dial(b, server, testDohTlsServerIp)
		if err != nil || state.DidResume {
			b.Fatalf("err = %v, resumed = %t", err, state.DidResume)
		}
	}
}

// The chain verification alone, as a full DoH handshake makes it: Go's
// (`x509.Certificate.Verify` with the presented intermediates, as
// `Conn.verifyServerCertificate` calls it) against the dial's verification
// reused from the cache.
func BenchmarkDohTlsVerificationGo(b *testing.B) {
	benchmarkDohTlsVerification(b, false)
}

func BenchmarkDohTlsVerificationReused(b *testing.B) {
	benchmarkDohTlsVerification(b, true)
}

func benchmarkDohTlsVerification(b *testing.B, reuse bool) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	pki := newTestTlsChainPki(b, now, true)
	certificate := newTestDohTlsLeaf(b, pki, testDohTlsServerIp, now.Add(-time.Hour), now.Add(time.Hour))
	state := tls.ConnectionState{PeerCertificates: testTlsChainBenchmarkState(b, certificate).PeerCertificates}
	verifier := newDohTlsChainVerifier(newTestTlsChainCache(clock, pki.rootPool), &tls.Config{RootCAs: pki.rootPool}, DefaultDohSettings().TlsSessionCacheCapacity, runtime.GOOS)
	dial := &dohTlsDial{verifier: verifier, serverName: testDohTlsServerIp, time: clock.now}
	verifyGo := func() error {
		options := x509.VerifyOptions{
			Roots:         pki.rootPool,
			CurrentTime:   clock.now(),
			DNSName:       testDohTlsServerIp,
			Intermediates: x509.NewCertPool(),
		}
		for _, intermediate := range state.PeerCertificates[1:] {
			options.Intermediates.AddCert(intermediate)
		}
		_, err := state.PeerCertificates[0].Verify(options)
		return err
	}
	if err := dial.verifyConnection(state); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var err error
		if reuse {
			err = dial.verifyConnection(state)
		} else {
			err = verifyGo()
		}
		if err != nil {
			b.Fatal(err)
		}
	}
}

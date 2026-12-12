package connect

// net_http_doh_tls_test.go — the DoH clients' tls dials through the
// verified-chain cache (net_http_doh_tls.go), against Go's own verification.
// Each verdict case runs the same dials through a client whose chain Go's tls
// verifies and through a client that verifies through the cache, each
// handshake made as `httpClientWithDialer` makes it (a clone of the client's
// configuration with the handshake's server name), and compares every step:
// the verdict, the error, and whether the handshake resumed. The cases cross
// the synthetic pki of the chain cache tests (net_tls_chain_cache_test.go)
// with names, certificates, roots, tls versions, clocks and a server that
// renews its certificate.
//
// Where the cache meets the server names of the DoH dials
// (net_http_doh_tls_name.go), the real dials of `httpClientWithDialer`, with
// their roots registered with the process cache and without, run side by
// side for every ip addressed DoH url connect ships: the same handshakes
// under the same names, the same nameless retries, and the same answers and
// refusals, with a verification remembered under one name never answering
// another.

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
	"net/netip"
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

// One DoH client's tls dials to a server, each handshake made as
// `httpClientWithDialer` makes it: a clone of the template with the
// handshake's server name, verified through the verified-chain cache where the
// client has a verifier (`dohTlsChainVerifier.configureDial`), and by Go's tls
// where it has none.
type testDohTlsClient struct {
	template *tls.Config
	// nil for Go's own verification
	verifier *dohTlsChainVerifier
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

// A client that verifies through cache, as `httpClientWithDialer` builds it
// for a served client.
func newTestDohTlsCachedClient(t testing.TB, cache *tlsVerifiedChainCache, rootPool *x509.CertPool, clock *testTlsChainClock) (*testDohTlsClient, *dohTlsChainVerifier) {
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
	return &testDohTlsClient{
		template: template,
		verifier: verifier,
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
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", server.address)
	if err != nil {
		return tls.ConnectionState{}, nil, err
	}
	config := self.template.Clone()
	if config.ServerName == "" {
		config.ServerName = serverName
	}
	if self.verifier != nil {
		self.verifier.configureDial(config)
	}
	tlsConn := tls.Client(conn, config)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		conn.Close()
		return tls.ConnectionState{}, err, nil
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
						cachedClient, _ := newTestDohTlsCachedClient(t, cache, clientRootPool, clock)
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
		cachedClient, _ := newTestDohTlsCachedClient(t, cache, pki.rootPool, clock)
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
	cachedClient, verifier := newTestDohTlsCachedClient(t, cache, rootPool, clock)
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
		cachedClient, _ := newTestDohTlsCachedClient(t, cache, pki.rootPool, clock)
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

	httpClient := httpClientWithDialer(settings, settings.DialContext, &dohTlsNameCounts{}, nil)
	transport := httpClient.Transport.(*http.Transport)
	if _, ok := transport.TLSClientConfig.ClientSessionCache.(*dohTlsSessionStore); !ok {
		t.Fatalf("the client keeps its tickets in %T, not the chain verifier's store", transport.TLSClientConfig.ClientSessionCache)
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

	// a handshake without a server name is left to Go's tls, which refuses
	// it, and no remembered verification answers for no name
	verifier := newDohTlsChainVerifier(cache, &tls.Config{RootCAs: registered}, DefaultDohSettings().TlsSessionCacheCapacity, "linux")
	nameless := &tls.Config{RootCAs: registered, ClientSessionCache: verifier.sessions}
	verifier.configureDial(nameless)
	if nameless.InsecureSkipVerify || nameless.VerifyConnection != nil || nameless.ClientSessionCache != tls.ClientSessionCache(verifier.sessions) {
		t.Fatal("a handshake without a server name skips Go's verification")
	}
	named := &tls.Config{RootCAs: registered, ServerName: testTlsChainServerName, ClientSessionCache: verifier.sessions}
	verifier.configureDial(named)
	if !named.InsecureSkipVerify || named.VerifyConnection == nil {
		t.Fatal("a named handshake does not verify through the cache")
	}
	if dial, ok := named.ClientSessionCache.(*dohTlsDial); !ok || dial.serverName != testTlsChainServerName {
		t.Fatalf("a named handshake keeps its tickets in %T", named.ClientSessionCache)
	}

	// httpClientWithDialer leaves an unserved client's tickets in a plain lru,
	// and its handshakes to Go's verification
	unserved := DefaultDohSettings()
	unserved.DnsResolverSettings = remoteDohResolverSettings(4, "https://"+testDohTlsServerIp+"/dns-query")
	unserved.DnsResolverSettings.TlsConfig = &tls.Config{RootCAs: x509.NewCertPool()}
	transport := httpClientWithDialer(unserved, unserved.DialContext, &dohTlsNameCounts{}, nil).Transport.(*http.Transport)
	if _, ok := transport.TLSClientConfig.ClientSessionCache.(*dohTlsSessionStore); ok {
		t.Fatal("an unserved client keeps its tickets in the chain verifier's store")
	}
	if transport.TLSClientConfig.ClientSessionCache == nil || transport.TLSClientConfig.InsecureSkipVerify || transport.TLSClientConfig.VerifyConnection != nil {
		t.Fatal("an unserved client's configuration changed")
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
	cachedClient, verifier := newTestDohTlsCachedClient(t, cache, pki.rootPool, clock)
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

// A tls server of one DoH url for the dials under each server name: it
// answers a ClientHello that carries a server name with the named
// certificate, and one without a name with the nameless one, where nil resets
// the connection before any ServerHello, as a censor of the name, or a filter
// of handshakes without one, does. It records the name of every ClientHello
// ("" for none), keeps one ticket key, and writes one byte after each
// handshake, so a client's read takes in a tls 1.3 ticket. Safe for
// concurrent use.
type testDohTlsFixedServer struct {
	address string

	stateLock  sync.Mutex
	named      *tls.Certificate
	nameless   *tls.Certificate
	helloNames []string
}

func newTestDohTlsFixedServer(t testing.TB) *testDohTlsFixedServer {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &testDohTlsFixedServer{
		address: listener.Addr().String(),
	}
	config := &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			certificate := func() *tls.Certificate {
				server.stateLock.Lock()
				defer server.stateLock.Unlock()
				server.helloNames = append(server.helloNames, hello.ServerName)
				if hello.ServerName == "" {
					return server.nameless
				}
				return server.named
			}()
			if certificate == nil {
				if tcpConn, ok := hello.Conn.(*net.TCPConn); ok {
					tcpConn.SetLinger(0)
				}
				hello.Conn.Close()
				return nil, errors.New("reset")
			}
			// the ticket keys stay the listener config's
			return &tls.Config{
				Certificates: []tls.Certificate{*certificate},
				NextProtos:   []string{"h2", "http/1.1"},
			}, nil
		},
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
	t.Cleanup(func() {
		listener.Close()
		connections.Wait()
	})
	return server
}

// From the next handshake on, answers a ClientHello with a name with named
// and one without with nameless; nil resets it.
func (self *testDohTlsFixedServer) present(named *tls.Certificate, nameless *tls.Certificate) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.named = named
	self.nameless = nameless
}

// The names the ClientHellos carried since the last call, "" for none.
func (self *testDohTlsFixedServer) takeHelloNames() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	helloNames := self.helloNames
	self.helloNames = nil
	return helloNames
}

// The transport of a DoH client as `httpClientWithDialer` builds it, with the
// default settings and the roots of rootPool, whose tcp dials all reach
// server, with the client's counts of named handshakes and nameless retries.
// A pool registered with the process cache makes a client whose chains the
// cache verifies; any other, one whose chains Go's tls verifies.
func newTestDohTlsClientTransport(t testing.TB, server *testDohTlsFixedServer, rootPool *x509.CertPool, sessionTicketsDisabled bool) (*http.Transport, *dohTlsNameCounts) {
	t.Helper()
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.DnsResolverSettings = &DnsResolverSettings{
		TlsConfig: &tls.Config{
			RootCAs:                rootPool,
			SessionTicketsDisabled: sessionTicketsDisabled,
		},
	}
	tlsNameCounts := &dohTlsNameCounts{}
	dialContext := func(ctx context.Context, network string, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", server.address)
	}
	transport := httpClientWithDialer(settings, dialContext, tlsNameCounts, nil).Transport.(*http.Transport)
	t.Cleanup(transport.CloseIdleConnections)
	return transport, tlsNameCounts
}

// Dials the DoH server at addr as the transport dials one for a request, and
// reads the server's byte: the connection's state, or the dial's error.
func testDohTlsClientDial(t testing.TB, transport *http.Transport, addr netip.Addr) (tls.ConnectionState, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := transport.DialTLSContext(ctx, "tcp", net.JoinHostPort(addr.String(), "443"))
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer conn.Close()
	tlsConn := conn.(*tls.Conn)
	tlsConn.SetDeadline(time.Now().Add(30 * time.Second))
	var b [1]byte
	if _, err := io.ReadFull(tlsConn, b[:]); err != nil {
		t.Fatalf("read after the handshake: %v", err)
	}
	return tlsConn.ConnectionState(), nil
}

// Fails unless a dial whose chains the cache verified ended as the same dial
// whose chains Go's tls verified: both answered, over connections with the
// same server name, version, resumption and certificates, the cache's with no
// verified chains (Go reports none for a verification it skipped) and Go's
// with some; or both failed, a certificate refusal with the same x509 error
// on both. A failure without a certificate (a reset) names the connection's
// local port, so only its kind is compared.
func assertTestDohTlsSameDial(t *testing.T, description string, cachedState tls.ConnectionState, cachedErr error, goState tls.ConnectionState, goErr error) {
	t.Helper()
	if (cachedErr == nil) != (goErr == nil) {
		t.Fatalf("%s: cached err = %v, go err = %v", description, cachedErr, goErr)
	}
	if cachedErr != nil {
		var cachedVerificationErr *tls.CertificateVerificationError
		var goVerificationErr *tls.CertificateVerificationError
		if errors.As(cachedErr, &cachedVerificationErr) != errors.As(goErr, &goVerificationErr) {
			t.Fatalf("%s: cached err = %v, go err = %v, one a certificate refusal and the other not", description, cachedErr, goErr)
		}
		if cachedVerificationErr != nil && (fmt.Sprintf("%T", cachedVerificationErr.Err) != fmt.Sprintf("%T", goVerificationErr.Err) || cachedVerificationErr.Err.Error() != goVerificationErr.Err.Error()) {
			t.Fatalf("%s: cached refusal %v (%T), go refusal %v (%T)", description, cachedVerificationErr.Err, cachedVerificationErr.Err, goVerificationErr.Err, goVerificationErr.Err)
		}
		return
	}
	if cachedState.ServerName != goState.ServerName || cachedState.Version != goState.Version || cachedState.DidResume != goState.DidResume {
		t.Fatalf("%s: cached name %q version %x resumed %t, go name %q version %x resumed %t", description, cachedState.ServerName, cachedState.Version, cachedState.DidResume, goState.ServerName, goState.Version, goState.DidResume)
	}
	if !slices.EqualFunc(cachedState.PeerCertificates, goState.PeerCertificates, func(a *x509.Certificate, b *x509.Certificate) bool {
		return a.Equal(b)
	}) {
		t.Fatalf("%s: the clients saw different certificates", description)
	}
	if len(cachedState.VerifiedChains) != 0 || len(goState.VerifiedChains) == 0 {
		t.Fatalf("%s: cached chains %d, go chains %d, want the cache to verify the one and Go the other", description, len(cachedState.VerifiedChains), len(goState.VerifiedChains))
	}
}

// Fails unless two clients counted the same named handshakes and nameless
// retries.
func assertTestDohTlsSameNameCounts(t *testing.T, description string, cachedCounts *dohTlsNameCounts, goCounts *dohTlsNameCounts) {
	t.Helper()
	cached := [3]uint64{cachedCounts.named.Load(), cachedCounts.namelessRetries.Load(), cachedCounts.nameless.Load()}
	want := [3]uint64{goCounts.named.Load(), goCounts.namelessRetries.Load(), goCounts.nameless.Load()}
	if cached != want {
		t.Fatalf("%s: cached named, nameless retries, nameless %v, go %v", description, cached, want)
	}
}

// Where the cache meets the server names of the DoH dials
// (net_http_doh_tls_name.go): for every ip addressed DoH url connect ships,
// the real dial of a client whose chains the cache verifies and of one whose
// chains Go's tls verifies, side by side, each step with new clients (so every
// handshake is full): the same handshakes under the same names, the same
// nameless retries, and the same answers and refusals. The name's certificate
// answers under the name, the second time from the cache; reset under the
// name, the retry without a name refuses the name's certificate though the
// cache holds its verification under the name, and accepts the address's; the
// address's certificate, remembered under the address, is refused under the
// name and never retried. A cache that verified a retry under the operator's
// name, or keyed a verification without the name, would accept one of these.
func TestDohTlsCachedDialsVerifyEachHandshakeUnderItsName(t *testing.T) {
	now := time.Now()
	pki := newTestTlsChainPki(t, now, false)
	cachedRoots := pki.rootPool
	processDohTlsVerifiedChainCache.addRootPool(cachedRoots)
	defer processDohTlsVerifiedChainCache.testingRemoveRootPool(cachedRoots)
	// the same roots in a pool the cache does not know: Go verifies its dials
	goRoots := pki.rootPool.Clone()

	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		addr := testDohUrlAddr(dohUrl)
		name, ok := DohTlsServerName(addr.String())
		if !ok {
			t.Fatalf("%s: no operator name", dohUrl)
		}
		nameLeaf := newTestDohTlsLeaf(t, pki, name, now.Add(-time.Hour), now.Add(time.Hour))
		addrLeaf := newTestDohTlsLeaf(t, pki, addr.String(), now.Add(-time.Hour), now.Add(time.Hour))
		server := newTestDohTlsFixedServer(t)
		for _, step := range []struct {
			description string
			named       *tls.Certificate
			nameless    *tls.Certificate
			// the server names of the handshakes, in order
			wantHelloNames []string
			// whether the dial answers, and then the server name of its
			// connection; else whether it is a certificate refusal
			wantAnswer     bool
			wantServerName string
			wantRefusal    bool
			// a full handshake the cache answered from a verification
			// remembered by an earlier step
			wantCacheHit bool
		}{
			{
				description:    "the name's certificate",
				named:          &nameLeaf,
				nameless:       &addrLeaf,
				wantHelloNames: []string{name},
				wantAnswer:     true,
				wantServerName: name,
			},
			{
				description:    "the name's certificate again",
				named:          &nameLeaf,
				nameless:       &addrLeaf,
				wantHelloNames: []string{name},
				wantAnswer:     true,
				wantServerName: name,
				wantCacheHit:   true,
			},
			{
				description:    "a reset under the name, then the name's certificate without a name",
				nameless:       &nameLeaf,
				wantHelloNames: []string{name, ""},
				wantRefusal:    true,
			},
			{
				description:    "a reset under the name, then the address's certificate without a name",
				nameless:       &addrLeaf,
				wantHelloNames: []string{name, ""},
				wantAnswer:     true,
			},
			{
				description:    "the address's certificate under the name",
				named:          &addrLeaf,
				nameless:       &addrLeaf,
				wantHelloNames: []string{name},
				wantRefusal:    true,
			},
			{
				description:    "a reset under the name and without a name",
				wantHelloNames: []string{name, ""},
			},
		} {
			description := dohUrl + ", " + step.description
			server.present(step.named, step.nameless)

			goTransport, goCounts := newTestDohTlsClientTransport(t, server, goRoots, false)
			goState, goErr := testDohTlsClientDial(t, goTransport, addr)
			if helloNames := server.takeHelloNames(); !slices.Equal(helloNames, step.wantHelloNames) {
				t.Fatalf("%s: go handshake server names %q, want %q", description, helloNames, step.wantHelloNames)
			}
			cachedTransport, cachedCounts := newTestDohTlsClientTransport(t, server, cachedRoots, false)
			if _, ok := cachedTransport.TLSClientConfig.ClientSessionCache.(*dohTlsSessionStore); !ok {
				t.Fatalf("%s: the cache does not verify the client", description)
			}
			before := GetDohTlsHandshakeStats()
			cachedState, cachedErr := testDohTlsClientDial(t, cachedTransport, addr)
			after := GetDohTlsHandshakeStats()
			if helloNames := server.takeHelloNames(); !slices.Equal(helloNames, step.wantHelloNames) {
				t.Fatalf("%s: cached handshake server names %q, want %q", description, helloNames, step.wantHelloNames)
			}

			assertTestDohTlsSameDial(t, description, cachedState, cachedErr, goState, goErr)
			assertTestDohTlsSameNameCounts(t, description, cachedCounts, goCounts)
			if (cachedErr == nil) != step.wantAnswer {
				t.Fatalf("%s: err = %v, want an answer %t", description, cachedErr, step.wantAnswer)
			}
			if cachedErr == nil && (cachedState.ServerName != step.wantServerName || cachedState.DidResume) {
				t.Fatalf("%s: server name %q resumed %t, want %q in a full handshake", description, cachedState.ServerName, cachedState.DidResume, step.wantServerName)
			}
			var verificationErr *tls.CertificateVerificationError
			if cachedErr != nil && errors.As(cachedErr, &verificationErr) != step.wantRefusal {
				t.Fatalf("%s: err = %v, want a certificate refusal %t", description, cachedErr, step.wantRefusal)
			}
			if step.wantCacheHit && after.CacheHitCount == before.CacheHitCount {
				t.Fatalf("%s: stats moved from %+v to %+v, want a full handshake the cache answered", description, before, after)
			}
			if step.wantRefusal && after.RefusedCount == before.RefusedCount {
				t.Fatalf("%s: stats moved from %+v to %+v, want the refusal counted", description, before, after)
			}
		}
	}
}

// One client's sessions are kept by the server name of each handshake, as
// Go keeps them: the name's ticket is never offered to the nameless retry,
// which makes a full handshake; a ticket offered to a handshake that then
// failed (the named handshake the censor reset) is dropped, as Go drops it
// (RFC 5077, section 3.2); and each name resumes its own ticket. The same
// steps through a client whose chains Go's tls verifies, side by side, for
// every ip addressed DoH url connect ships.
func TestDohTlsCachedDialsResumeOnlyUnderTheirOwnName(t *testing.T) {
	now := time.Now()
	pki := newTestTlsChainPki(t, now, false)
	cachedRoots := pki.rootPool
	processDohTlsVerifiedChainCache.addRootPool(cachedRoots)
	defer processDohTlsVerifiedChainCache.testingRemoveRootPool(cachedRoots)
	goRoots := pki.rootPool.Clone()

	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		addr := testDohUrlAddr(dohUrl)
		name, _ := DohTlsServerName(addr.String())
		nameLeaf := newTestDohTlsLeaf(t, pki, name, now.Add(-time.Hour), now.Add(time.Hour))
		addrLeaf := newTestDohTlsLeaf(t, pki, addr.String(), now.Add(-time.Hour), now.Add(time.Hour))
		server := newTestDohTlsFixedServer(t)
		goTransport, goCounts := newTestDohTlsClientTransport(t, server, goRoots, false)
		cachedTransport, cachedCounts := newTestDohTlsClientTransport(t, server, cachedRoots, false)
		for _, step := range []struct {
			description    string
			named          *tls.Certificate
			wantHelloNames []string
			wantServerName string
			wantResumed    bool
		}{
			{
				description:    "under the name",
				named:          &nameLeaf,
				wantHelloNames: []string{name},
				wantServerName: name,
			},
			{
				description:    "reset under the name with its ticket offered, then without a name",
				wantHelloNames: []string{name, ""},
			},
			{
				description:    "reset under the name, then without a name again",
				wantHelloNames: []string{name, ""},
				wantResumed:    true,
			},
			{
				description:    "under the name again, its ticket dropped",
				named:          &nameLeaf,
				wantHelloNames: []string{name},
				wantServerName: name,
			},
			{
				description:    "under the name once more",
				named:          &nameLeaf,
				wantHelloNames: []string{name},
				wantServerName: name,
				wantResumed:    true,
			},
		} {
			description := dohUrl + ", " + step.description
			server.present(step.named, &addrLeaf)
			goState, goErr := testDohTlsClientDial(t, goTransport, addr)
			if helloNames := server.takeHelloNames(); !slices.Equal(helloNames, step.wantHelloNames) {
				t.Fatalf("%s: go handshake server names %q, want %q", description, helloNames, step.wantHelloNames)
			}
			cachedState, cachedErr := testDohTlsClientDial(t, cachedTransport, addr)
			if helloNames := server.takeHelloNames(); !slices.Equal(helloNames, step.wantHelloNames) {
				t.Fatalf("%s: cached handshake server names %q, want %q", description, helloNames, step.wantHelloNames)
			}
			assertTestDohTlsSameDial(t, description, cachedState, cachedErr, goState, goErr)
			assertTestDohTlsSameNameCounts(t, description, cachedCounts, goCounts)
			if cachedErr != nil || cachedState.ServerName != step.wantServerName || cachedState.DidResume != step.wantResumed {
				t.Fatalf("%s: err = %v, server name %q, resumed %t, want %q, resumed %t", description, cachedErr, cachedState.ServerName, cachedState.DidResume, step.wantServerName, step.wantResumed)
			}
		}
	}
}

// Registers the server's test authority with the process DoH verified-chain
// cache until the test ends, so the DoH clients of its settings verify every
// chain through the cache (`newDohTlsChainVerifier`).
func (self *testDohNameServer) verifyThroughTheDohChainCache(t *testing.T) {
	t.Helper()
	processDohTlsVerifiedChainCache.addRootPool(self.rootCas)
	t.Cleanup(func() {
		processDohTlsVerifiedChainCache.testingRemoveRootPool(self.rootCas)
	})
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
		client, _ = newTestDohTlsCachedClient(b, newTestTlsChainCache(clock, pki.rootPool), pki.rootPool, clock)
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

// Full handshakes through the DoH client's own dial, as `httpClientWithDialer`
// builds it with the default settings and a request dials the first default
// server: the operator's name in the hello, the chain of the platform's shape
// (as above) for that name, tickets disabled so every dial is a full
// handshake, client and server over loopback in this process. Go's chain
// verification against the cache's.
func BenchmarkDohTlsClientDialGoVerified(b *testing.B) {
	benchmarkDohTlsClientDial(b, false)
}

func BenchmarkDohTlsClientDialChainReused(b *testing.B) {
	benchmarkDohTlsClientDial(b, true)
}

func benchmarkDohTlsClientDial(b *testing.B, cached bool) {
	now := time.Now()
	pki := newTestTlsChainPki(b, now, true)
	rootPool := pki.rootPool
	if cached {
		processDohTlsVerifiedChainCache.addRootPool(rootPool)
		defer processDohTlsVerifiedChainCache.testingRemoveRootPool(rootPool)
	} else {
		// the same roots in a pool the cache does not know
		rootPool = rootPool.Clone()
	}
	addr := testDohUrlAddr(DefaultDnsResolverSettings().RemoteDohUrlsIpv4[0])
	name, ok := DohTlsServerName(addr.String())
	if !ok {
		b.Fatalf("%s: no operator name", addr)
	}
	leaf := newTestDohTlsLeaf(b, pki, name, now.Add(-time.Hour), now.Add(time.Hour))
	server := newTestDohTlsFixedServer(b)
	server.present(&leaf, &leaf)
	transport, _ := newTestDohTlsClientTransport(b, server, rootPool, true)
	if _, ok := transport.TLSClientConfig.ClientSessionCache.(*dohTlsSessionStore); ok != cached {
		b.Fatalf("the cache verifies the client %t, want %t", ok, cached)
	}
	if _, err := testDohTlsClientDial(b, transport, addr); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		state, err := testDohTlsClientDial(b, transport, addr)
		if err != nil || state.DidResume || state.ServerName != name {
			b.Fatalf("err = %v, resumed = %t, server name %q", err, state.DidResume, state.ServerName)
		}
		server.takeHelloNames()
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

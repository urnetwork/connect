package connect

// net_ech_test.go — ECH on the dials to edge names (net_ech.go, ECH.md)
// against local Go tls servers that hold ECH keys: the handshake of every
// normal and resilient dialer, the dial order with a config, after a
// rejection and without a config, key rotation, an edge without keys, the
// blocked judgment, and the config list an edge response carries.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/cryptobyte"
)

// The synthetic public name the test edges publish as their ECH outer name.
// The edge name is testTlsHelloServerName.
const testEchPublicName = "public.ech-test.example"

// One test edge key: its marshalled config and private key.
type testEchKey struct {
	config     []byte
	privateKey []byte
}

// A new test edge key for the public name, as the edge's keys are made.
func newTestEchKey(t *testing.T, configId uint8) *testEchKey {
	t.Helper()
	config, privateKey, err := GenerateEchKey(configId, testEchPublicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	return &testEchKey{config: config, privateKey: privateKey}
}

// A new test edge key for the public name, of kemId.
func newTestEchKeyWithKem(t *testing.T, kemId uint16, configId uint8) *testEchKey {
	t.Helper()
	config, privateKey, err := GenerateEchKeyWithKem(kemId, configId, testEchPublicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	return &testEchKey{config: config, privateKey: privateKey}
}

// The config list of keys, in order.
func testEchConfigList(t *testing.T, keys ...*testEchKey) []byte {
	t.Helper()
	configs := [][]byte{}
	for _, key := range keys {
		configs = append(configs, key.config)
	}
	configList, err := MarshalEchConfigList(configs)
	if err != nil {
		t.Fatal(err)
	}
	return configList
}

// The server form of key; sendAsRetry puts its config in the retry configs.
func (self *testEchKey) serverKey(sendAsRetry bool) tls.EncryptedClientHelloKey {
	return tls.EncryptedClientHelloKey{
		Config:      self.config,
		PrivateKey:  self.privateKey,
		SendAsRetry: sendAsRetry,
	}
}

// A private root and a leaf it certifies for each name.
func newTestEchCertificates(t *testing.T, names ...string) (*x509.CertPool, map[string]tls.Certificate) {
	t.Helper()
	now := time.Now()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ech test root"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	rootDer, err := x509.CreateCertificate(rand.Reader, rootTemplate, rootTemplate, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(rootDer)
	if err != nil {
		t.Fatal(err)
	}
	certificates := map[string]tls.Certificate{}
	for i, name := range names {
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leafTemplate := &x509.Certificate{
			SerialNumber: big.NewInt(int64(2 + i)),
			Subject:      pkix.Name{CommonName: name},
			DNSNames:     []string{name},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		leafDer, err := x509.CreateCertificate(rand.Reader, leafTemplate, root, &leafKey.PublicKey, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		certificates[name] = tls.Certificate{Certificate: [][]byte{leafDer}, PrivateKey: leafKey}
	}
	rootCertPool := x509.NewCertPool()
	rootCertPool.AddCert(root)
	return rootCertPool, certificates
}

// How a test edge serves.
type testEchEdge struct {
	// the edge's ECH keys; none for an edge without ECH
	keys []tls.EncryptedClientHelloKey
	// whether the edge holds a certificate for the public name, so a
	// rejection is authenticated
	publicNameCertificate bool
	// the key exchange groups the edge accepts; none for Go's own
	groups []tls.CurveID
}

// Starts a local https edge for testTlsHelloServerName that captures every
// hello as it arrived, serving handler.
func newTestEchServer(t *testing.T, handler http.Handler, edge testEchEdge) *testTlsHelloServer {
	t.Helper()
	rootCertPool, certificates := newTestEchCertificates(t, testTlsHelloServerName, testEchPublicName)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	helloServer := &testTlsHelloServer{
		rootCertPool: rootCertPool,
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener.Close()
	server.Listener = &testHelloCaptureListener{Listener: listener, server: helloServer}
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		NextProtos:               []string{"h2", "http/1.1"},
		EncryptedClientHelloKeys: edge.keys,
		CurvePreferences:         edge.groups,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName == testEchPublicName && edge.publicNameCertificate {
				certificate := certificates[testEchPublicName]
				return &certificate, nil
			}
			certificate := certificates[testTlsHelloServerName]
			return &certificate, nil
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	helloServer.server = server
	return helloServer
}

// A store for the edge name, holding configList when it is set.
func newTestEchStore(t *testing.T, configList []byte) *EchConfigStore {
	t.Helper()
	store := NewEchConfigStore(t.Context(), []string{testTlsHelloServerName}, DefaultEchSettings())
	if configList != nil {
		if _, err := store.SetConfigList(configList, EchConfigSourceEdge); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// The dialer of this kind over settings, with the settings' ECH store, as
// NewClientStrategy builds it.
func (self testTlsHelloDialer) echClientDialer(settings *ClientStrategySettings) *clientDialer {
	dialer := &clientDialer{
		description: self.description,
		settings:    settings,
	}
	if self.resilient {
		dialer.dialTlsContext = newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, self.fragment, self.reorder, self.segment, clientWebSocketNextProtos)
		dialer.httpDialTlsContext = newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, self.fragment, self.reorder, self.segment, clientHttpNextProtos)
	} else {
		dialer.dialTlsContext = newNormalDialTlsContext(settings, clientWebSocketNextProtos)
		dialer.httpDialTlsContext = newNormalDialTlsContext(settings, clientHttpNextProtos)
	}
	return dialer
}

// The outer server names of the hellos the server captured, in order.
func testEchHelloServerNames(t *testing.T, server *testTlsHelloServer) []string {
	t.Helper()
	serverNames := []string{}
	for _, hello := range server.capturedHellos() {
		serverNames = append(serverNames, parseTestClientHello(t, hello.message).serverName)
	}
	return serverNames
}

// Fails unless every captured hello presented the public name, so none
// presented the edge name in the clear.
func assertTestEchHellosHideEdgeName(t *testing.T, server *testTlsHelloServer, wantCount int) {
	t.Helper()
	serverNames := testEchHelloServerNames(t, server)
	if len(serverNames) != wantCount {
		t.Fatalf("captured %d hellos %q, want %d", len(serverNames), serverNames, wantCount)
	}
	for _, serverName := range serverNames {
		if serverName != testEchPublicName {
			t.Fatalf("a hello presented %q in the clear, want only the public name: %q", serverName, serverNames)
		}
	}
}

// Answers "ok" at / with the tls state the edge saw in headers, and at /ws
// upgrades as testTlsHelloHandler does.
func testEchHandler() http.Handler {
	helloHandler := testTlsHelloHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			w.Header().Set("X-Test-Ech-Accepted", map[bool]string{true: "true", false: "false"}[r.TLS.ECHAccepted])
			w.Header().Set("X-Test-Server-Name", r.TLS.ServerName)
		}
		helloHandler.ServeHTTP(w, r)
	})
}

// Every normal and resilient dialer dials the edge name with ECH when the
// store holds the edge's config: the api request and the websocket both
// handshake with ECH accepted, the edge sees the edge name inside, and every
// hello that crossed the wire presented only the public name.
func TestEchDialAcceptedForEveryDialer(t *testing.T) {
	key := newTestEchKey(t, 1)
	for _, kind := range testTlsHelloDialers {
		server := newTestEchServer(t, testEchHandler(), testEchEdge{
			keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
			publicNameCertificate: true,
		})
		settings := server.clientStrategySettings(t)
		settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, key))
		dialer := kind.echClientDialer(settings)

		client := dialer.HttpClient()
		response := testTlsHelloApiRequest(t, client, server.authority())
		client.CloseIdleConnections()
		if response.TLS == nil || !response.TLS.ECHAccepted {
			t.Fatalf("%s: api request did not use ech", kind.description)
		}
		if response.ProtoMajor != 2 {
			t.Fatalf("%s: api request negotiated HTTP/%d, want HTTP/2", kind.description, response.ProtoMajor)
		}
		if response.Header.Get("X-Test-Ech-Accepted") != "true" || response.Header.Get("X-Test-Server-Name") != testTlsHelloServerName {
			t.Fatalf("%s: the edge saw ech %q for %q", kind.description, response.Header.Get("X-Test-Ech-Accepted"), response.Header.Get("X-Test-Server-Name"))
		}

		conn := testTlsHelloWebSocket(t, dialer, server.authority())
		state := testTlsConnectionState(t, conn)
		if !state.ECHAccepted || state.NegotiatedProtocol != "http/1.1" {
			t.Fatalf("%s: websocket ech = %t over %q, want ech over http/1.1", kind.description, state.ECHAccepted, state.NegotiatedProtocol)
		}

		assertTestEchHellosHideEdgeName(t, server, 2)
		if accepted := settings.EchConfigStore.Stats().AcceptedCount; accepted != 2 {
			t.Fatalf("%s: %d accepted handshakes counted, want 2", kind.description, accepted)
		}
	}
}

// A strategy whose store holds a working config never presents the edge
// name: an api request raced over every dialer and a websocket dial leave
// only hellos with the public name at the edge.
func TestEchStrategyWithConfigNeverPresentsEdgeName(t *testing.T) {
	key := newTestEchKey(t, 2)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
		publicNameCertificate: true,
	})
	settings := server.clientStrategySettings(t)
	settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, key))
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()

	for range 3 {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.authority()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		result, err := strategy.HttpParallel(request)
		if err != nil {
			t.Fatalf("api request: %s", err)
		}
		if string(result.bodyBytes) != "ok" || result.response.Header.Get("X-Test-Ech-Accepted") != "true" {
			t.Fatalf("api response %q, ech %q", result.bodyBytes, result.response.Header.Get("X-Test-Ech-Accepted"))
		}
		strategy.CloseIdleConnections()
	}
	ws, response, err := strategy.WsDialContext(t.Context(), "wss://"+server.authority()+"/ws", nil)
	if response != nil && response.Body != nil {
		response.Body.Close()
	}
	if err != nil {
		t.Fatalf("websocket dial: %s", err)
	}
	ws.Close()

	serverNames := testEchHelloServerNames(t, server)
	if len(serverNames) == 0 {
		t.Fatal("no hello reached the edge")
	}
	if slices.Contains(serverNames, testTlsHelloServerName) {
		t.Fatalf("a hello presented the edge name in the clear: %q", serverNames)
	}
	assertTestEchHellosHideEdgeName(t, server, len(serverNames))
}

// The no-config path is today's: a strategy without a store, one whose store
// holds no list, and one whose store is for other names dial the same
// dialers with the same hello, the edge name in the clear, and the store
// counts nothing.
func TestEchWithoutConfigDialsAsBefore(t *testing.T) {
	type outcome struct {
		dialers  []string
		hellos   []*testClientHello
		protocol int
	}
	run := func(store *EchConfigStore) outcome {
		server := newTestEchServer(t, testEchHandler(), testEchEdge{
			keys:                  []tls.EncryptedClientHelloKey{newTestEchKey(t, 3).serverKey(true)},
			publicNameCertificate: true,
		})
		settings := server.clientStrategySettings(t)
		settings.EchConfigStore = store
		strategy := NewClientStrategy(t.Context(), settings)
		defer strategy.Close()
		dialers := []string{}
		for dialer := range strategy.dialerWeights(false) {
			dialers = append(dialers, dialer.description)
		}
		slices.Sort(dialers)

		dialer := testTlsHelloDialers[0].echClientDialer(settings)
		client := dialer.HttpClient()
		response := testTlsHelloApiRequest(t, client, server.authority())
		client.CloseIdleConnections()
		if response.TLS.ECHAccepted {
			t.Fatal("a dial without a config used ech")
		}
		testTlsHelloWebSocket(t, dialer, server.authority())
		hellos := []*testClientHello{}
		for _, hello := range server.capturedHellos() {
			hellos = append(hellos, parseTestClientHello(t, hello.message))
		}
		return outcome{dialers: dialers, hellos: hellos, protocol: response.ProtoMajor}
	}

	baseline := run(nil)
	emptyStore := newTestEchStore(t, nil)
	otherNamesStore := NewEchConfigStore(t.Context(), []string{"api.other.example"}, DefaultEchSettings())
	if _, err := otherNamesStore.SetConfigList(testEchConfigList(t, newTestEchKey(t, 4)), EchConfigSourceEdge); err != nil {
		t.Fatal(err)
	}
	for _, store := range []*EchConfigStore{emptyStore, otherNamesStore} {
		got := run(store)
		if !slices.Equal(got.dialers, baseline.dialers) {
			t.Fatalf("dialers %q, want %q", got.dialers, baseline.dialers)
		}
		if got.protocol != baseline.protocol || len(got.hellos) != 2 || len(baseline.hellos) != 2 {
			t.Fatalf("HTTP/%d with %d hellos, want HTTP/%d with %d", got.protocol, len(got.hellos), baseline.protocol, len(baseline.hellos))
		}
		assertTestDefaultClientHello(t, got.hellos[0], clientHttpNextProtos)
		assertTestChromeClientHello(t, got.hellos[1], clientWebSocketNextProtos)
		if store.Stats() != (EchStats{UpdateCount: store.Stats().UpdateCount}) {
			t.Fatalf("a store without a plan counted %+v", store.Stats())
		}
	}
	assertTestDefaultClientHello(t, baseline.hellos[0], clientHttpNextProtos)
	assertTestChromeClientHello(t, baseline.hellos[1], clientWebSocketNextProtos)
}

// An edge whose keys rotated rejects the old config with its current one as
// retry configs: the dial retries once with them and is accepted, the store
// keeps them for the next dial, and no hello presents the edge name.
func TestEchRejectionRetriesOnceWithRetryConfigs(t *testing.T) {
	oldKey := newTestEchKey(t, 5)
	currentKey := newTestEchKey(t, 6)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{currentKey.serverKey(true)},
		publicNameCertificate: true,
	})
	settings := server.clientStrategySettings(t)
	settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, oldKey))
	dialer := testTlsHelloDialers[0].echClientDialer(settings)
	client := dialer.HttpClient()
	response := testTlsHelloApiRequest(t, client, server.authority())
	client.CloseIdleConnections()
	if !response.TLS.ECHAccepted {
		t.Fatal("the retry did not use ech")
	}
	assertTestEchHellosHideEdgeName(t, server, 2)
	state := settings.EchConfigStore.State()
	if !slices.Equal(state.ConfigList, testEchConfigList(t, currentKey)) || state.Source != EchConfigSourceEdge {
		t.Fatalf("the store holds %x from %s, want the retry configs from the edge", state.ConfigList, state.Source)
	}
	stats := settings.EchConfigStore.Stats()
	if stats.RetryCount != 1 || stats.AcceptedCount != 1 {
		t.Fatalf("stats %+v, want one retry and one acceptance", stats)
	}

	// the next dial offers the current config at once
	response = testTlsHelloApiRequest(t, client, server.authority())
	client.CloseIdleConnections()
	if !response.TLS.ECHAccepted {
		t.Fatal("the next dial did not use ech")
	}
	assertTestEchHellosHideEdgeName(t, server, 3)
}

// A tls dialer that never reaches the edge: it stands in for an extender,
// counting its dials and handing them to a local plain https server.
type testEchStandInDialer struct {
	dialCount atomic.Int64
	server    *httptest.Server
}

// The stand-in's dial: a tls connection to its own server, whatever address
// was asked for.
func (self *testEchStandInDialer) dialTls(ctx context.Context, network string, addr string) (net.Conn, error) {
	self.dialCount.Add(1)
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", self.server.Listener.Addr().String())
	if err != nil {
		return nil, err
	}
	// the stand-in server's certificate is httptest's, for example.com
	tlsConn := tls.Client(conn, &tls.Config{
		ServerName: "example.com",
		RootCAs:    self.server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		NextProtos: []string{"http/1.1"},
	})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		tlsConn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// An edge that rejects the config it advertises as retry configs fails the
// ECH dials after one retry each, and the strategy's race moves on to its
// other dialers: the request completes over the stand-in extender while
// every hello that reached the edge presented the public name, never the
// edge name.
func TestEchSecondRejectionMovesOnWithoutPlainSni(t *testing.T) {
	staleKey := newTestEchKey(t, 7)
	advertisedKey := newTestEchKey(t, 8)
	// the edge advertises a config whose private key it does not hold, so it
	// can open neither the stale config nor its own retry configs
	strayKey := newTestEchKey(t, 8)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys: []tls.EncryptedClientHelloKey{{
			Config:      advertisedKey.config,
			PrivateKey:  strayKey.privateKey,
			SendAsRetry: true,
		}},
		publicNameCertificate: true,
	})
	settings := server.clientStrategySettings(t)
	settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, staleKey))

	// every edge dialer alone fails after its retry
	dialer := testTlsHelloDialers[0].echClientDialer(settings)
	_, err := dialer.httpDialTlsContext(t.Context(), "tcp", server.authority())
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) {
		t.Fatalf("dial err = %v, want an ech rejection", err)
	}
	assertTestEchHellosHideEdgeName(t, server, 2)

	standInServer := httptest.NewUnstartedServer(testTlsHelloHandler())
	standInServer.StartTLS()
	t.Cleanup(standInServer.Close)
	standIn := &testEchStandInDialer{server: standInServer}
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()
	func() {
		strategy.mutex.Lock()
		defer strategy.mutex.Unlock()
		standInDialer := &clientDialer{
			description:        "stand-in extender",
			createTime:         time.Now(),
			minimumWeight:      0.1,
			priority:           100,
			dialTlsContext:     standIn.dialTls,
			httpDialTlsContext: standIn.dialTls,
			extenderConfig:     &ExtenderConfig{},
			settings:           settings,
		}
		strategy.dialers[standInDialer] = true
		strategy.dialerGeneration += 1
	}()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.authority()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := strategy.HttpParallel(request)
	if err != nil {
		t.Fatalf("api request: %s", err)
	}
	if string(result.bodyBytes) != "ok" || standIn.dialCount.Load() == 0 {
		t.Fatalf("api response %q after %d stand-in dials, want ok over the stand-in", result.bodyBytes, standIn.dialCount.Load())
	}
	// captured once: the race's losing dialers may still send hellos
	serverNames := testEchHelloServerNames(t, server)
	if slices.Contains(serverNames, testTlsHelloServerName) {
		t.Fatalf("a hello presented the edge name in the clear: %q", serverNames)
	}
	for _, serverName := range serverNames {
		if serverName != testEchPublicName {
			t.Fatalf("a hello presented %q in the clear, want only the public name: %q", serverName, serverNames)
		}
	}
	if stats := settings.EchConfigStore.Stats(); stats.RejectedCount == 0 || stats.BlockedCount != 0 {
		t.Fatalf("stats %+v, want rejections and no blocked judgment", stats)
	}
}

// During a rotation's overlap the edge accepts the outgoing key and the new
// one, and advertises only the new one: a client with either config is
// accepted at once, and a client with a retired config is retried onto the
// new one alone.
func TestEchKeyRotationAcceptsOldAndNewKeysInOverlap(t *testing.T) {
	retiredKey := newTestEchKey(t, 9)
	outgoingKey := newTestEchKey(t, 10)
	newKey := newTestEchKey(t, 11)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys: []tls.EncryptedClientHelloKey{
			newKey.serverKey(true),
			outgoingKey.serverKey(false),
		},
		publicNameCertificate: true,
	})
	for _, c := range []struct {
		description string
		key         *testEchKey
		wantHellos  int
	}{
		{description: "outgoing", key: outgoingKey, wantHellos: 1},
		{description: "new", key: newKey, wantHellos: 1},
		{description: "retired", key: retiredKey, wantHellos: 2},
	} {
		before := len(server.capturedHellos())
		settings := server.clientStrategySettings(t)
		settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, c.key))
		dialer := testTlsHelloDialers[0].echClientDialer(settings)
		client := dialer.HttpClient()
		response := testTlsHelloApiRequest(t, client, server.authority())
		client.CloseIdleConnections()
		if !response.TLS.ECHAccepted {
			t.Fatalf("%s: the dial did not use ech", c.description)
		}
		if hellos := len(server.capturedHellos()) - before; hellos != c.wantHellos {
			t.Fatalf("%s: %d hellos, want %d", c.description, hellos, c.wantHellos)
		}
		wantConfigList := testEchConfigList(t, c.key)
		if c.key == retiredKey {
			wantConfigList = testEchConfigList(t, newKey)
		}
		if state := settings.EchConfigStore.State(); !slices.Equal(state.ConfigList, wantConfigList) {
			t.Fatalf("%s: the store holds %x, want %x", c.description, state.ConfigList, wantConfigList)
		}
	}
	assertTestEchHellosHideEdgeName(t, server, 4)
}

// An edge with no ECH keys that holds the public name's certificate rejects
// ECH authenticated and with no retry configs: the dial completes without ECH
// in the same call, the store drops its list as the edge's word, and later
// dials go without ECH at once, a bundled list included.
func TestEchEdgeWithoutKeysKeepsTheClientWorking(t *testing.T) {
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		publicNameCertificate: true,
	})
	settings := server.clientStrategySettings(t)
	settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, newTestEchKey(t, 12)))
	dialer := testTlsHelloDialers[0].echClientDialer(settings)
	client := dialer.HttpClient()
	response := testTlsHelloApiRequest(t, client, server.authority())
	client.CloseIdleConnections()
	if response.TLS.ECHAccepted {
		t.Fatal("an edge without keys accepted ech")
	}
	serverNames := testEchHelloServerNames(t, server)
	if !slices.Equal(serverNames, []string{testEchPublicName, testTlsHelloServerName}) {
		t.Fatalf("hellos %q, want the ech attempt and then today's dial", serverNames)
	}
	state := settings.EchConfigStore.State()
	if len(state.ConfigList) != 0 || state.Source != EchConfigSourceEdge {
		t.Fatalf("the store holds %x from %s, want the edge's word that it has none", state.ConfigList, state.Source)
	}
	if changed, err := settings.EchConfigStore.SetConfigList(testEchConfigList(t, newTestEchKey(t, 13)), EchConfigSourceBundle); err != nil || changed {
		t.Fatalf("a bundled list replaced the edge's word: %t %v", changed, err)
	}

	testTlsHelloApiRequest(t, client, server.authority())
	client.CloseIdleConnections()
	serverNames = testEchHelloServerNames(t, server)
	if !slices.Equal(serverNames, []string{testEchPublicName, testTlsHelloServerName, testTlsHelloServerName}) {
		t.Fatalf("hellos %q, want today's dial once the edge said it has no ech", serverNames)
	}
	if stats := settings.EchConfigStore.Stats(); stats.NoEchCount != 1 || stats.FailureCount != 0 {
		t.Fatalf("stats %+v, want one no-ech rejection and no failures", stats)
	}
}

// A connection that a censor resets once it sees a hello with the public
// name: it reads the hello off the writes and, for the public name, closes
// before anything reaches the edge. Writes are from one goroutine.
type testEchCensorConn struct {
	net.Conn
	written  []byte
	decided  bool
	censored *atomic.Int64
}

// See testEchCensorConn.
func (self *testEchCensorConn) Write(b []byte) (int, error) {
	if !self.decided {
		self.written = append(self.written, b...)
		hello := parseTestHelloRecords(self.written)
		if hello == nil {
			// buffered until the hello is whole, as a reassembling censor does
			return len(b), nil
		}
		self.decided = true
		written := self.written
		self.written = nil
		if testEchHelloServerName(hello.message) == testEchPublicName {
			self.censored.Add(1)
			self.Conn.Close()
			return 0, errors.New("connection reset by the censor")
		}
		if _, err := self.Conn.Write(written); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	return self.Conn.Write(b)
}

// The outer server name of a hello message, "" for none or a malformed
// hello.
func testEchHelloServerName(message []byte) string {
	input := cryptobyte.String(message)
	var messageType uint8
	var body, sessionId, cipherSuites, compressionMethods, extensions cryptobyte.String
	if !input.ReadUint8(&messageType) || messageType != 1 || !input.ReadUint24LengthPrefixed(&body) ||
		!body.Skip(2+32) ||
		!body.ReadUint8LengthPrefixed(&sessionId) ||
		!body.ReadUint16LengthPrefixed(&cipherSuites) ||
		!body.ReadUint8LengthPrefixed(&compressionMethods) ||
		!body.ReadUint16LengthPrefixed(&extensions) {
		return ""
	}
	for !extensions.Empty() {
		var extensionType uint16
		var data cryptobyte.String
		if !extensions.ReadUint16(&extensionType) || !extensions.ReadUint16LengthPrefixed(&data) {
			return ""
		}
		if extensionType != testTlsExtensionServerName {
			continue
		}
		var names, name cryptobyte.String
		var nameType uint8
		if !data.ReadUint16LengthPrefixed(&names) || !names.ReadUint8(&nameType) || nameType != 0 || !names.ReadUint16LengthPrefixed(&name) {
			return ""
		}
		return string(name)
	}
	return ""
}

// Where a censor resets every hello with the public name, an ECH dial fails
// after its tcp connect. Until BlockedFailureCount such failures run, no dial
// presents the edge name; once they have, ECH counts as blocked and the
// dials go without ECH, as before, until the judgment lapses or the network
// changes, when ECH is tried again.
func TestEchBlockedAfterHandshakeFailuresDialsAsBefore(t *testing.T) {
	key := newTestEchKey(t, 14)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
		publicNameCertificate: true,
	})
	settings := server.clientStrategySettings(t)
	echSettings := DefaultEchSettings()
	echSettings.BlockedFailureCount = 2
	echSettings.BlockedTimeout = time.Hour
	store := NewEchConfigStore(t.Context(), []string{testTlsHelloServerName}, echSettings)
	if _, err := store.SetConfigList(testEchConfigList(t, key), EchConfigSourceEdge); err != nil {
		t.Fatal(err)
	}
	var nowLock sync.Mutex
	now := time.Now()
	store.now = func() time.Time {
		nowLock.Lock()
		defer nowLock.Unlock()
		return now
	}
	settings.EchConfigStore = store
	var censored atomic.Int64
	listenerAddress := server.server.Listener.Addr().String()
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", listenerAddress)
			if err != nil {
				return nil, err
			}
			return &testEchCensorConn{Conn: conn, censored: &censored}, nil
		},
	}
	dialer := testTlsHelloDialers[0].echClientDialer(settings)
	dial := func() error {
		conn, err := dialer.httpDialTlsContext(t.Context(), "tcp", server.authority())
		if err == nil {
			conn.Close()
		}
		return err
	}

	for i := range 2 {
		if err := dial(); err == nil {
			t.Fatalf("censored dial %d succeeded", i)
		}
		if 0 < len(server.capturedHellos()) {
			t.Fatal("a censored hello reached the edge")
		}
	}
	if censored.Load() != 2 {
		t.Fatalf("the censor reset %d hellos, want 2", censored.Load())
	}
	// blocked: today's dial
	if err := dial(); err != nil {
		t.Fatalf("dial once blocked: %s", err)
	}
	if serverNames := testEchHelloServerNames(t, server); !slices.Equal(serverNames, []string{testTlsHelloServerName}) {
		t.Fatalf("hellos %q, want today's dial", serverNames)
	}
	if stats := store.Stats(); stats.BlockedCount != 1 || stats.FailureCount != 2 || stats.PlainCount != 1 {
		t.Fatalf("stats %+v, want one blocked judgment after two failures and one plain dial", stats)
	}

	// the judgment lapses: ech is tried again
	func() {
		nowLock.Lock()
		defer nowLock.Unlock()
		now = now.Add(time.Hour)
	}()
	if err := dial(); err == nil {
		t.Fatal("the censored ech dial after the judgment lapsed succeeded")
	}
	if censored.Load() != 3 {
		t.Fatalf("the censor reset %d hellos, want 3", censored.Load())
	}

	// a network change starts over too, and a working network keeps ech
	store.networkChanged()
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", listenerAddress)
		},
	}
	dialer = testTlsHelloDialers[0].echClientDialer(settings)
	conn, err := dialer.httpDialTlsContext(t.Context(), "tcp", server.authority())
	if err != nil {
		t.Fatalf("dial on the new network: %s", err)
	}
	defer conn.Close()
	if !testTlsConnectionState(t, conn).ECHAccepted {
		t.Fatal("the dial on the new network did not use ech")
	}
}

// A tcp connect that fails, and a dial canceled during its handshake, say
// nothing about ECH: neither counts toward the blocked judgment.
func TestEchConnectFailureAndCancelCountNothing(t *testing.T) {
	key := newTestEchKey(t, 15)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
		publicNameCertificate: true,
	})
	settings := server.clientStrategySettings(t)
	settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, key))
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		},
	}
	dialer := testTlsHelloDialers[0].echClientDialer(settings)
	for range 5 {
		if _, err := dialer.httpDialTlsContext(t.Context(), "tcp", server.authority()); err == nil {
			t.Fatal("a refused connect succeeded")
		}
	}

	// a stalled edge: the handshake waits until the dial is canceled
	stalledListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stalledListener.Close()
	go func() {
		for {
			conn, err := stalledListener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", stalledListener.Addr().String())
		},
	}
	dialer = testTlsHelloDialers[0].echClientDialer(settings)
	for range 5 {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)
		if _, err := dialer.httpDialTlsContext(ctx, "tcp", server.authority()); err == nil {
			t.Fatal("a canceled dial succeeded")
		}
		cancel()
	}
	if stats := settings.EchConfigStore.Stats(); stats.FailureCount != 0 || stats.BlockedCount != 0 {
		t.Fatalf("stats %+v, want no failures counted", stats)
	}
}

// A verified response from an edge name that carries the edge's config list
// gives the store the list; the same header from a name that is not an edge
// name, or over a connection whose chain did not verify, gives it nothing.
func TestEchStoreTakesConfigListFromVerifiedEdgeResponse(t *testing.T) {
	key := newTestEchKey(t, 16)
	configList := testEchConfigList(t, key)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(EchConfigListHeader, EncodeEchConfigList(configList))
		_, _ = io.WriteString(w, "ok")
	})
	server := newTestEchServer(t, handler, testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
		publicNameCertificate: true,
	})

	for _, c := range []struct {
		description string
		edgeHosts   []string
		insecure    bool
		want        bool
	}{
		{description: "edge name", edgeHosts: []string{testTlsHelloServerName}, want: true},
		{description: "other name", edgeHosts: []string{"api.other.example"}, want: false},
		{description: "unverified", edgeHosts: []string{testTlsHelloServerName}, insecure: true, want: false},
	} {
		settings := server.clientStrategySettings(t)
		if c.insecure {
			settings.TlsConfig.InsecureSkipVerify = true
			settings.TlsClientHelloFingerprint = TlsClientHelloFingerprintGo
		}
		store := NewEchConfigStore(t.Context(), c.edgeHosts, DefaultEchSettings())
		settings.EchConfigStore = store
		strategy := NewClientStrategy(t.Context(), settings)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.authority()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := strategy.HttpParallel(request); err != nil {
			t.Fatalf("%s: api request: %s", c.description, err)
		}
		strategy.Close()
		state := store.State()
		if got := slices.Equal(state.ConfigList, configList); got != c.want {
			t.Fatalf("%s: the store holds %x from %q, want the list %t", c.description, state.ConfigList, state.Source, c.want)
		}
		if c.want && state.Source != EchConfigSourceEdge {
			t.Fatalf("%s: source %q, want edge", c.description, state.Source)
		}
	}
}

// Wire values of the hybrid kem the edge's keys use, spelled out so the
// tests pin them rather than read them back from the code under test.
const (
	// the ECH extension's type in a client hello (RFC 9849 §5)
	testTlsExtensionEncryptedClientHello = 0xfe0d
	// the hpke kem id of MLKEM768-X25519
	testEchKemMlkem768X25519 = 0x647a
	// its encapsulation key: ML-KEM-768's, 1,184 bytes, and an X25519 point
	testEchMlkem768X25519PublicKeyByteCount = 1216
	// its encapsulation: the ML-KEM-768 ciphertext, 1,088 bytes, and an
	// X25519 point
	testEchMlkem768X25519EncByteCount = 1120
	// an X25519 encapsulation, the size of the Chrome hello's grease
	testEchX25519EncByteCount = 32
)

// Fails unless key is of the hybrid kem, as the edge's keys are.
func assertTestEchHybridKey(t *testing.T, key *testEchKey) {
	t.Helper()
	config, err := ParseEchConfig(key.config)
	if err != nil {
		t.Fatal(err)
	}
	if config.KemId != testEchKemMlkem768X25519 || len(config.PublicKey) != testEchMlkem768X25519PublicKeyByteCount {
		t.Fatalf("the key's kem is %#04x with a %d byte public key, want MLKEM768-X25519 (%#04x) with %d bytes", config.KemId, len(config.PublicKey), testEchKemMlkem768X25519, testEchMlkem768X25519PublicKeyByteCount)
	}
}

// The ECH extension of a client hello (RFC 9849 §5).
type testEchHelloExtension struct {
	present bool
	// 0 for an outer hello's, 1 for an inner hello's
	helloType uint8
	kdfId     uint16
	aeadId    uint16
	configId  uint8
	enc       []byte
	payload   []byte
}

// The ECH extension of a client hello message, present false for none. A
// malformed hello or extension fails the test.
func parseTestEchHelloExtension(t *testing.T, message []byte) testEchHelloExtension {
	t.Helper()
	input := cryptobyte.String(message)
	var messageType uint8
	var body, sessionId, cipherSuites, compressionMethods, extensions cryptobyte.String
	if !input.ReadUint8(&messageType) || messageType != 1 || !input.ReadUint24LengthPrefixed(&body) ||
		!body.Skip(2+32) ||
		!body.ReadUint8LengthPrefixed(&sessionId) ||
		!body.ReadUint16LengthPrefixed(&cipherSuites) ||
		!body.ReadUint8LengthPrefixed(&compressionMethods) ||
		!body.ReadUint16LengthPrefixed(&extensions) {
		t.Fatal("malformed client hello")
	}
	for !extensions.Empty() {
		var extensionType uint16
		var data cryptobyte.String
		if !extensions.ReadUint16(&extensionType) || !extensions.ReadUint16LengthPrefixed(&data) {
			t.Fatal("malformed client hello extension")
		}
		if extensionType != testTlsExtensionEncryptedClientHello {
			continue
		}
		extension := testEchHelloExtension{present: true}
		if !data.ReadUint8(&extension.helloType) {
			t.Fatal("malformed ech extension")
		}
		if extension.helloType != 0 {
			return extension
		}
		var enc, payload cryptobyte.String
		if !data.ReadUint16(&extension.kdfId) || !data.ReadUint16(&extension.aeadId) || !data.ReadUint8(&extension.configId) ||
			!data.ReadUint16LengthPrefixed(&enc) || !data.ReadUint16LengthPrefixed(&payload) || !data.Empty() {
			t.Fatal("malformed outer ech extension")
		}
		extension.enc = []byte(enc)
		extension.payload = []byte(payload)
		return extension
	}
	return testEchHelloExtension{}
}

// A dial with the hybrid key's config, as echctl generates the edge's keys,
// is accepted by an edge that holds it: the edge serves the edge name inside,
// and the hello that crossed the wire carries only the public name in the
// clear and an MLKEM768-X25519 encapsulation, so a recording of it hides the
// edge name unless ML-KEM-768 falls too. The edge name appears nowhere in it.
func TestEchHybridKemDialAcceptedAndHidesTheEdgeName(t *testing.T) {
	key := newTestEchKey(t, 21)
	assertTestEchHybridKey(t, key)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
		publicNameCertificate: true,
	})
	settings := server.clientStrategySettings(t)
	settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, key))
	dialer := testTlsHelloDialers[0].echClientDialer(settings)
	client := dialer.HttpClient()
	response := testTlsHelloApiRequest(t, client, server.authority())
	client.CloseIdleConnections()
	if !response.TLS.ECHAccepted || response.Header.Get("X-Test-Ech-Accepted") != "true" || response.Header.Get("X-Test-Server-Name") != testTlsHelloServerName {
		t.Fatalf("ech %t, the edge saw ech %q for %q, want accepted for the edge name", response.TLS.ECHAccepted, response.Header.Get("X-Test-Ech-Accepted"), response.Header.Get("X-Test-Server-Name"))
	}

	hellos := server.capturedHellos()
	if len(hellos) != 1 {
		t.Fatalf("%d hellos, want 1", len(hellos))
	}
	if serverName := parseTestClientHello(t, hellos[0].message).serverName; serverName != testEchPublicName {
		t.Fatalf("the hello presented %q, want the public name", serverName)
	}
	extension := parseTestEchHelloExtension(t, hellos[0].message)
	if !extension.present || extension.helloType != 0 || extension.configId != 21 || extension.kdfId != EchKdfHkdfSha256 || extension.aeadId != EchAeadAes128Gcm {
		t.Fatalf("ech extension %+v, want an outer one for config 21 with HKDF-SHA256 and AES-128-GCM", extension)
	}
	if len(extension.enc) != testEchMlkem768X25519EncByteCount {
		t.Fatalf("encapsulation of %d bytes, want the hybrid's %d", len(extension.enc), testEchMlkem768X25519EncByteCount)
	}
	t.Logf("the hello is %d bytes, its encapsulation %d and its encrypted inner hello %d", len(hellos[0].message), len(extension.enc), len(extension.payload))
	if bytes.Contains(hellos[0].message, []byte(testTlsHelloServerName)) {
		t.Fatal("the edge name is in the hello in the clear")
	}
	if stats := settings.EchConfigStore.Stats(); stats.AcceptedCount != 1 || stats.RetryCount != 0 || stats.FailureCount != 0 {
		t.Fatalf("stats %+v, want one acceptance", stats)
	}
}

// A client that can't use the hybrid key is served by an edge that holds only
// it, advertised, as it was before ECH: Go's hello with no ECH, which an app
// before the ECH client and any client without a list send, and the Chrome
// hello, whose ECH extension is grease with an X25519-sized encapsulation, as
// a browser with no config it can use sends. Each handshake completes for the
// edge name in the clear, without ECH, and is served.
func TestEchHybridEdgeServesClientsWithoutEch(t *testing.T) {
	key := newTestEchKey(t, 22)
	assertTestEchHybridKey(t, key)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
		publicNameCertificate: true,
	})

	// Go's hello, without ECH
	goConfig := &tls.Config{
		ServerName: testTlsHelloServerName,
		RootCAs:    server.rootCertPool,
		NextProtos: []string{"http/1.1"},
	}
	goConn, err := (&tls.Dialer{Config: goConfig}).DialContext(t.Context(), "tcp", server.server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("Go's hello without ech: %s", err)
	}
	goState := goConn.(*tls.Conn).ConnectionState()
	goConn.Close()
	if goState.ECHAccepted || goState.ServerName != testTlsHelloServerName {
		t.Fatalf("Go's hello: ech %t for %q, want a handshake without ech for the edge name", goState.ECHAccepted, goState.ServerName)
	}

	// the Chrome hello, over the strategy's dialer without a store
	settings := server.clientStrategySettings(t)
	dialer := testTlsHelloDialers[0].echClientDialer(settings)
	conn := testTlsHelloWebSocket(t, dialer, server.authority())
	if state := testTlsConnectionState(t, conn); state.ECHAccepted || state.ServerName != testTlsHelloServerName {
		t.Fatalf("the Chrome hello: ech %t for %q, want a handshake without ech for the edge name", state.ECHAccepted, state.ServerName)
	}

	hellos := server.capturedHellos()
	if len(hellos) != 2 {
		t.Fatalf("%d hellos, want 2", len(hellos))
	}
	if extension := parseTestEchHelloExtension(t, hellos[0].message); extension.present {
		t.Fatalf("Go's hello without a list carries ech %+v", extension)
	}
	chromeHello := parseTestClientHello(t, hellos[1].message)
	assertTestChromeClientHello(t, chromeHello, clientWebSocketNextProtos)
	extension := parseTestEchHelloExtension(t, hellos[1].message)
	if !extension.present || extension.helloType != 0 || len(extension.enc) != testEchX25519EncByteCount {
		t.Fatalf("the Chrome hello's ech extension %+v, want outer grease with an X25519 encapsulation", extension)
	}
	for i, hello := range hellos {
		if serverName := parseTestClientHello(t, hello.message).serverName; serverName != testTlsHelloServerName {
			t.Fatalf("hello %d presented %q, want the edge name in the clear", i, serverName)
		}
	}
}

// A change of the edge's kem, from X25519 to the hybrid or back, is a
// rotation like any other. While the edge holds both keys, the new one
// advertised, a client with either config is accepted at once. Once the old
// kem's key is retired, a client still holding its config is rejected with
// the new key's config as retry configs, its retry is accepted, and its
// store keeps the new list. No hello presents the edge name.
func TestEchKemSwitchIsARotation(t *testing.T) {
	x25519Key := newTestEchKeyWithKem(t, EchKemX25519HkdfSha256, 23)
	hybridKey := newTestEchKey(t, 24)
	assertTestEchHybridKey(t, hybridKey)
	for _, c := range []struct {
		description string
		oldKey      *testEchKey
		newKey      *testEchKey
	}{
		{description: "x25519 to the hybrid", oldKey: x25519Key, newKey: hybridKey},
		{description: "the hybrid back to x25519", oldKey: hybridKey, newKey: x25519Key},
	} {
		dial := func(server *testTlsHelloServer, key *testEchKey) *EchConfigStore {
			t.Helper()
			settings := server.clientStrategySettings(t)
			settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, key))
			client := testTlsHelloDialers[0].echClientDialer(settings).HttpClient()
			response := testTlsHelloApiRequest(t, client, server.authority())
			client.CloseIdleConnections()
			if !response.TLS.ECHAccepted || response.Header.Get("X-Test-Server-Name") != testTlsHelloServerName {
				t.Fatalf("%s: ech %t for %q, want accepted for the edge name", c.description, response.TLS.ECHAccepted, response.Header.Get("X-Test-Server-Name"))
			}
			return settings.EchConfigStore
		}

		overlap := newTestEchServer(t, testEchHandler(), testEchEdge{
			keys:                  []tls.EncryptedClientHelloKey{c.newKey.serverKey(true), c.oldKey.serverKey(false)},
			publicNameCertificate: true,
		})
		for _, key := range []*testEchKey{c.oldKey, c.newKey} {
			store := dial(overlap, key)
			if stats := store.Stats(); stats.AcceptedCount != 1 || stats.RetryCount != 0 {
				t.Fatalf("%s: in the overlap %+v, want an acceptance at once", c.description, stats)
			}
		}
		assertTestEchHellosHideEdgeName(t, overlap, 2)

		retired := newTestEchServer(t, testEchHandler(), testEchEdge{
			keys:                  []tls.EncryptedClientHelloKey{c.newKey.serverKey(true)},
			publicNameCertificate: true,
		})
		store := dial(retired, c.oldKey)
		if stats := store.Stats(); stats.AcceptedCount != 1 || stats.RetryCount != 1 || stats.RejectedCount != 0 {
			t.Fatalf("%s: after the retirement %+v, want one retry and an acceptance", c.description, stats)
		}
		if state := store.State(); !slices.Equal(state.ConfigList, testEchConfigList(t, c.newKey)) || state.Source != EchConfigSourceEdge {
			t.Fatalf("%s: the store holds %x from %q, want the new key's list from the edge", c.description, state.ConfigList, state.Source)
		}
		assertTestEchHellosHideEdgeName(t, retired, 2)
	}
}

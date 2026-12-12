package connect

// The key exchange policy (net_key_exchange.go): its rules on a fake clock, and
// every dial path against real servers that settle on a plain key exchange.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go/v2026"
)

// A policy with a clock the test moves.
func newTestKeyExchangePolicy(hosts ...string) (*KeyExchangePolicy, func(time.Duration)) {
	policy := NewKeyExchangePolicy(hosts, DefaultKeyExchangeSettings())
	var stateLock sync.Mutex
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	policy.now = func() time.Time {
		stateLock.Lock()
		defer stateLock.Unlock()
		return now
	}
	return policy, func(elapsed time.Duration) {
		stateLock.Lock()
		defer stateLock.Unlock()
		now = now.Add(elapsed)
	}
}

// Only a group with an ML-KEM part passes, and only the policy's own hosts are
// held to it.
func TestKeyExchangePolicyHoldsItsHostsToAHybrid(t *testing.T) {
	policy, _ := newTestKeyExchangePolicy("API.platform.example", " connect.platform.example. ", "")
	for _, c := range []struct {
		group  tls.CurveID
		passes bool
	}{
		{group: tls.X25519MLKEM768, passes: true},
		{group: tls.SecP256r1MLKEM768, passes: true},
		{group: tls.SecP384r1MLKEM1024, passes: true},
		{group: tls.X25519, passes: false},
		{group: tls.CurveP256, passes: false},
		{group: tls.CurveP384, passes: false},
		{group: tls.CurveP521, passes: false},
		// tls 1.2 without a group, and an unknown one
		{group: 0, passes: false},
		{group: 0x9999, passes: false},
	} {
		err := policy.Check("api.platform.example", c.group)
		if (err == nil) != c.passes {
			t.Errorf("%s: err = %v, want passes %t", KeyExchangeName(c.group), err, c.passes)
		}
		if err != nil {
			var keyExchangeErr *KeyExchangeError
			if !errors.Is(err, ErrKeyExchangeNotPostQuantum) || !errors.As(err, &keyExchangeErr) || keyExchangeErr.Group != c.group {
				t.Errorf("%s: the refusal is %T %v", KeyExchangeName(c.group), err, err)
			}
			if isPathTimeout(err) {
				t.Errorf("%s: the refusal reads as a timeout, which would blame the network path", KeyExchangeName(c.group))
			}
		}
	}
	for _, host := range []string{"api.platform.example", "API.PLATFORM.EXAMPLE.", "connect.platform.example"} {
		if !policy.Applies(host) || policy.Check(host, tls.X25519) == nil {
			t.Errorf("%s is not held", host)
		}
	}
	for _, host := range []string{"", "platform.example", "other.example", "x.api.platform.example"} {
		if policy.Applies(host) || policy.Check(host, tls.X25519) != nil {
			t.Errorf("%s is held", host)
		}
	}
	var none *KeyExchangePolicy
	if none.Applies("api.platform.example") || none.Check("api.platform.example", tls.X25519) != nil || none.Stats() != (KeyExchangeStats{}) {
		t.Error("no policy holds a host")
	}
	none.noteHello(t.Context(), "api.platform.example", false, true, nil)
}

// After a minute of nothing but plain answers they are allowed, until a hybrid
// one comes, or the platform refuses one, which starts the minute over.
func TestKeyExchangePolicyNeverLocksOut(t *testing.T) {
	policy, advance := newTestKeyExchangePolicy("api.platform.example")
	plain := func() error { return policy.Check("api.platform.example", tls.X25519) }
	refuseAMinute := func(what string) {
		t.Helper()
		for elapsed := time.Duration(0); elapsed < time.Minute; elapsed += 10 * time.Second {
			if plain() == nil {
				t.Fatalf("%s: allowed after %s", what, elapsed)
			}
			advance(10 * time.Second)
		}
		if err := plain(); err != nil {
			t.Fatalf("%s: still refused after a minute: %v", what, err)
		}
	}
	refuseAMinute("at first")
	if stats := policy.Stats(); stats.PlainRefusedCount != 6 || stats.PlainAllowedCount != 1 || stats.HybridCount != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	// allowed as long as nothing else comes
	advance(time.Hour)
	if err := plain(); err != nil {
		t.Fatal(err)
	}

	if err := policy.Check("api.platform.example", tls.X25519MLKEM768); err != nil {
		t.Fatal(err)
	}
	refuseAMinute("after a hybrid answer")
	policy.notePlatformRefusal()
	refuseAMinute("after the platform refused one")
	if stats := policy.Stats(); stats.PlatformRefusedCount != 1 {
		t.Fatalf("stats = %+v", stats)
	}

	// a hybrid answer in between keeps the minute from ever passing
	for range 60 {
		if err := policy.Check("api.platform.example", tls.X25519MLKEM768); err != nil {
			t.Fatal(err)
		}
		if plain() == nil {
			t.Fatal("allowed although some answers are hybrid")
		}
		advance(30 * time.Second)
	}
	// a client that dials rarely is not locked out either
	advance(time.Hour)
	if err := plain(); err != nil {
		t.Fatalf("an hour after the first plain answer: %v", err)
	}
	// another host's plain answers are nothing to it
	if err := policy.Check("other.example", tls.X25519); err != nil {
		t.Fatal(err)
	}

	never, advance := newTestKeyExchangePolicy("api.platform.example")
	never.settings.PlainFallbackTimeout = 0
	for range 100 {
		if never.Check("api.platform.example", tls.X25519) == nil {
			t.Fatal("a zero timeout allows")
		}
		advance(time.Minute)
	}
	var none *KeyExchangePolicy
	none.notePlatformRefusal()
}

// The policy holds its hosts to TLS 1.3 as well, whatever the fallback: a TLS
// 1.2 answer is refused even once plain key exchanges are allowed, is counted on
// its own, and starts no fallback minute; another host's TLS 1.2 is nothing to
// it. Before the change a TLS 1.2 answer was judged by its group alone, and let
// through once the fallback had opened.
func TestKeyExchangePolicyHoldsItsHostsToTls13(t *testing.T) {
	policy, advance := newTestKeyExchangePolicy("api.platform.example")
	tls12 := tls.ConnectionState{Version: tls.VersionTLS12, CurveID: tls.X25519}
	tls13Plain := tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519}

	if policy.checkState("api.platform.example", tls12) == nil {
		t.Fatal("a TLS 1.2 answer was allowed")
	}
	// a TLS 1.2 answer starts no fallback minute
	advance(time.Hour)
	if policy.checkState("api.platform.example", tls13Plain) == nil {
		t.Fatal("a TLS 1.2 answer an hour before opened the fallback")
	}
	// the fallback opens for plain TLS 1.3 answers, never for TLS 1.2
	advance(2 * time.Minute)
	if err := policy.checkState("api.platform.example", tls13Plain); err != nil {
		t.Fatalf("a plain TLS 1.3 answer after the fallback minute: %v", err)
	}
	err := policy.checkState("api.platform.example", tls12)
	var keyExchangeErr *KeyExchangeError
	if !errors.Is(err, ErrKeyExchangeNotPostQuantum) || !errors.As(err, &keyExchangeErr) || keyExchangeErr.Version != tls.VersionTLS12 {
		t.Fatalf("a TLS 1.2 answer with the fallback open: %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "TLS 1.2") {
		t.Errorf("the refusal %q doesn't name the version", err)
	}
	if isPathTimeout(err) {
		t.Error("the refusal reads as a timeout, which would blame the network path")
	}
	if stats := policy.Stats(); stats.OldVersionRefusedCount != 2 || stats.PlainRefusedCount != 1 || stats.PlainAllowedCount != 1 {
		t.Errorf("stats = %+v", stats)
	}

	// another host's TLS 1.2, and no policy's, is let through
	if err := policy.checkState("other.example", tls12); err != nil {
		t.Errorf("another host: %v", err)
	}
	var none *KeyExchangePolicy
	if err := none.checkState("api.platform.example", tls12); err != nil {
		t.Errorf("no policy: %v", err)
	}
	// a state without a version is judged by its group alone, as before
	if err := policy.checkState("api.platform.example", tls.ConnectionState{CurveID: tls.X25519MLKEM768}); err != nil {
		t.Errorf("a hybrid state without a version: %v", err)
	}
}

// A tls server of TLS 1.2 at most, and how many requests reached it.
func newTestTls12Server(t *testing.T) *testPlainServer {
	t.Helper()
	tls12Server := &testPlainServer{}
	tls12Server.testTlsHelloServer = newTestTlsHelloServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tls12Server.stateLock.Lock()
			tls12Server.requestCount += 1
			tls12Server.stateLock.Unlock()
			_, _ = io.WriteString(w, "ok")
		}),
		func(config *tls.Config) {
			config.MaxVersion = tls.VersionTLS12
		},
	)
	return tls12Server
}

// A policy of host whose fallback is open: plain TLS 1.3 answers are let
// through.
func newTestOpenKeyExchangePolicy(t *testing.T, host string) *KeyExchangePolicy {
	t.Helper()
	policy, advance := newTestKeyExchangePolicy(host)
	_ = policy.Check(host, tls.X25519)
	advance(2 * time.Minute)
	if err := policy.Check(host, tls.X25519); err != nil {
		t.Fatalf("the fallback is not open: %v", err)
	}
	return policy
}

// Every normal and resilient dialer, with the Chrome hello and with Go's,
// refuses a TLS 1.2 server under a name of the policy, the platform's own,
// before a request goes out, even with the policy's fallback open; under a
// name that is not the policy's the same dialers complete TLS 1.2, as a host
// of another operator or company may need. Before the change the held name's
// TLS 1.2 went through once the fallback had opened.
func TestDialersHoldThePolicysHostsToTls13(t *testing.T) {
	for _, fingerprint := range []string{TlsClientHelloFingerprintChrome, TlsClientHelloFingerprintGo} {
		for _, dialerKind := range testTlsHelloDialers {
			name := fmt.Sprintf("%s %s", fingerprint, dialerKind.description)
			tls12Server := newTestTls12Server(t)
			settings := tls12Server.clientStrategySettings(t)
			settings.TlsClientHelloFingerprint = fingerprint
			policy := newTestOpenKeyExchangePolicy(t, testTlsHelloServerName)
			settings.KeyExchangePolicy = policy
			dialer := dialerKind.clientDialer(settings)

			for pathName, dial := range map[string]DialTlsContextFunction{
				"websocket": dialer.dialTlsContext,
				"api":       dialer.httpDialTlsContext,
			} {
				conn, err := dial(t.Context(), "tcp", tls12Server.authority())
				var keyExchangeErr *KeyExchangeError
				if !errors.As(err, &keyExchangeErr) || keyExchangeErr.Version != tls.VersionTLS12 {
					t.Errorf("%s %s: err = %v, want the TLS 1.2 refusal", name, pathName, err)
				}
				if conn != nil {
					t.Errorf("%s %s: the refusal returned a connection", name, pathName)
					conn.Close()
				}
			}
			if count := tls12Server.requests(); count != 0 {
				t.Errorf("%s: %d requests reached the TLS 1.2 server", name, count)
			}
			if stats := policy.Stats(); stats.OldVersionRefusedCount != 2 {
				t.Errorf("%s: stats = %+v", name, stats)
			}

			// another name of the same server is not held
			settings.KeyExchangePolicy = newTestOpenKeyExchangePolicy(t, "other.example")
			conn, err := dialerKind.clientDialer(settings).dialTlsContext(t.Context(), "tcp", tls12Server.authority())
			if err != nil {
				t.Errorf("%s: a TLS 1.2 server that is not held is refused: %v", name, err)
				continue
			}
			if state := testTlsConnectionState(t, conn); state.Version != tls.VersionTLS12 {
				t.Errorf("%s: the connection is of %#x, want TLS 1.2", name, state.Version)
			}
			conn.Close()
		}
	}
}

// A held name whose server still offers TLS 1.2 beside TLS 1.3, as the
// platform's api and hosted proxies do for now, is reached over TLS 1.3 by
// every dialer with either hello, and nothing is refused: the client offers
// TLS 1.3 and the server picks the newest version both speak. So the policy
// can't refuse a server of the platform's that keeps TLS 1.2 for older
// clients.
func TestDialersReachAHeldServerThatStillOffersTls12OverTls13(t *testing.T) {
	for _, fingerprint := range []string{TlsClientHelloFingerprintChrome, TlsClientHelloFingerprintGo} {
		for _, dialerKind := range testTlsHelloDialers {
			name := fmt.Sprintf("%s %s", fingerprint, dialerKind.description)
			// the server's default floor, TLS 1.2, beside TLS 1.3
			server := newTestPlainServer(t, tls.X25519MLKEM768, tls.X25519)
			settings := server.clientStrategySettings(t)
			settings.TlsClientHelloFingerprint = fingerprint
			policy := newTestOpenKeyExchangePolicy(t, testTlsHelloServerName)
			settings.KeyExchangePolicy = policy
			conn, err := dialerKind.clientDialer(settings).dialTlsContext(t.Context(), "tcp", server.authority())
			if err != nil {
				t.Errorf("%s: a held server that still offers TLS 1.2 is refused: %v", name, err)
				continue
			}
			if state := testTlsConnectionState(t, conn); state.Version != tls.VersionTLS13 {
				t.Errorf("%s: the connection is of %#x, want TLS 1.3", name, state.Version)
			}
			conn.Close()
			if stats := policy.Stats(); stats.OldVersionRefusedCount != 0 {
				t.Errorf("%s: stats = %+v", name, stats)
			}
		}
	}
}

// The tls inside a VLESS stream is held to TLS 1.3 under a name of the policy,
// even with its fallback open, and not under another name. Before the change
// it went through once the fallback had opened.
func TestVlessInnerTlsHoldsThePolicysHostsToTls13(t *testing.T) {
	destinationServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	destinationServer.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	destinationServer.StartTLS()
	t.Cleanup(destinationServer.Close)
	rootCas := x509.NewCertPool()
	rootCas.AddCert(destinationServer.Certificate())
	destination := &testVlessDestination{
		server:    destinationServer,
		tlsConfig: &tls.Config{RootCAs: rootCas},
	}
	server := newTestVlessServer(t, VlessSecurityNone, VlessNetworkTcp)
	host, _, err := net.SplitHostPort(destinationServer.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dial := func(policyHost string) (net.Conn, error) {
		connectSettings := testVlessConnectSettings(destination)
		connectSettings.KeyExchangePolicy = newTestOpenKeyExchangePolicy(t, policyHost)
		dialTls := newVlessDialTlsContext(connectSettings, server.config(VlessFlowNone), []string{"http/1.1"})
		return dialTls(t.Context(), "tcp", destinationServer.Listener.Addr().String())
	}

	conn, err := dial(host)
	var keyExchangeErr *KeyExchangeError
	if !errors.As(err, &keyExchangeErr) || keyExchangeErr.Version != tls.VersionTLS12 {
		t.Errorf("held: err = %v, want the TLS 1.2 refusal", err)
	}
	if conn != nil {
		conn.Close()
	}
	conn, err = dial("other.example")
	if err != nil {
		t.Fatalf("not held: %v", err)
	}
	conn.Close()
}

// A tls server that settles on a plain key exchange, and how many requests
// reached it.
type testPlainServer struct {
	*testTlsHelloServer
	stateLock    sync.Mutex
	requestCount int
}

func newTestPlainServer(t *testing.T, groups ...tls.CurveID) *testPlainServer {
	t.Helper()
	plainServer := &testPlainServer{}
	plainServer.testTlsHelloServer = newTestTlsHelloServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			plainServer.stateLock.Lock()
			plainServer.requestCount += 1
			plainServer.stateLock.Unlock()
			_, _ = io.WriteString(w, "ok")
		}),
		func(config *tls.Config) {
			config.CurvePreferences = groups
		},
	)
	return plainServer
}

func (self *testPlainServer) requests() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requestCount
}

// Every normal and resilient dialer, with the Chrome hello and with Go's,
// refuses a server that picks X25519, before a request goes out. The same
// dialers reach it under a name that is not the policy's, and reach a hybrid
// server under one that is. The hello offers both groups either way.
func TestDialersRefuseAPlainKeyExchange(t *testing.T) {
	for _, fingerprint := range []string{TlsClientHelloFingerprintChrome, TlsClientHelloFingerprintGo} {
		for _, dialerKind := range testTlsHelloDialers {
			name := fmt.Sprintf("%s %s", fingerprint, dialerKind.description)
			plainServer := newTestPlainServer(t, tls.X25519)
			settings := plainServer.clientStrategySettings(t)
			settings.TlsClientHelloFingerprint = fingerprint
			policy, _ := newTestKeyExchangePolicy(testTlsHelloServerName)
			settings.KeyExchangePolicy = policy
			dialer := dialerKind.clientDialer(settings)

			for pathName, dial := range map[string]DialTlsContextFunction{
				"websocket": dialer.dialTlsContext,
				"api":       dialer.httpDialTlsContext,
			} {
				conn, err := dial(t.Context(), "tcp", plainServer.authority())
				if !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
					t.Errorf("%s %s: err = %v, want the refusal", name, pathName, err)
				}
				if conn != nil {
					t.Errorf("%s %s: the refusal returned a connection", name, pathName)
					conn.Close()
				}
			}
			if count := plainServer.requests(); count != 0 {
				t.Errorf("%s: %d requests reached the plain server", name, count)
			}
			if stats := policy.Stats(); stats.PlainRefusedCount != 2 || stats.HybridCount != 0 {
				t.Errorf("%s: stats = %+v", name, stats)
			}
			for _, hello := range plainServer.capturedHellos() {
				groups := testWithoutGrease(parseTestClientHello(t, hello.message).supportedGroups)
				hybrid, plain := false, false
				for _, group := range groups {
					hybrid = hybrid || group == uint16(tls.X25519MLKEM768)
					plain = plain || group == uint16(tls.X25519)
				}
				if !hybrid || !plain {
					t.Errorf("%s: the hello offers %v; it must stay what it was", name, groups)
				}
			}

			// another name of the same server is not held
			otherPolicy, _ := newTestKeyExchangePolicy("other.example")
			settings.KeyExchangePolicy = otherPolicy
			conn, err := dialerKind.clientDialer(settings).dialTlsContext(t.Context(), "tcp", plainServer.authority())
			if err != nil {
				t.Errorf("%s: a server that is not held is refused: %v", name, err)
			} else {
				if state := testTlsConnectionState(t, conn); state.CurveID != tls.X25519 {
					t.Errorf("%s: the state's group is %s, want X25519", name, state.CurveID)
				}
				conn.Close()
			}

			hybridServer := newTestPlainServer(t, tls.X25519MLKEM768, tls.X25519)
			hybridSettings := hybridServer.clientStrategySettings(t)
			hybridSettings.TlsClientHelloFingerprint = fingerprint
			hybridPolicy, _ := newTestKeyExchangePolicy(testTlsHelloServerName)
			hybridSettings.KeyExchangePolicy = hybridPolicy
			conn, err = dialerKind.clientDialer(hybridSettings).dialTlsContext(t.Context(), "tcp", hybridServer.authority())
			if err != nil {
				t.Errorf("%s: a hybrid server is refused: %v", name, err)
				continue
			}
			if state := testTlsConnectionState(t, conn); state.CurveID != tls.X25519MLKEM768 {
				t.Errorf("%s: the state's group is %s, want X25519MLKEM768", name, state.CurveID)
			}
			conn.Close()
			if stats := hybridPolicy.Stats(); stats.HybridCount != 1 || stats.PlainRefusedCount != 0 {
				t.Errorf("%s: stats = %+v", name, stats)
			}
		}
	}
}

// A tls 1.2 server and one that asks for a plain group by a hello retry are
// refused as well, and so is one that resumes a session.
func TestDialersRefuseOtherPlainKeyExchanges(t *testing.T) {
	for _, c := range []struct {
		name      string
		configure func(*tls.Config)
	}{
		{name: "tls 1.2", configure: func(config *tls.Config) { config.MaxVersion = tls.VersionTLS12 }},
		{name: "a hello retry for P-256", configure: func(config *tls.Config) { config.CurvePreferences = []tls.CurveID{tls.CurveP256} }},
	} {
		server := newTestTlsHelloServer(t, testTlsHelloHandler(), c.configure)
		settings := server.clientStrategySettings(t)
		policy, _ := newTestKeyExchangePolicy(testTlsHelloServerName)
		settings.KeyExchangePolicy = policy
		dial := newNormalDialTlsContext(settings, clientWebSocketNextProtos)
		for range 2 {
			if conn, err := dial(t.Context(), "tcp", server.authority()); !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
				t.Errorf("%s: err = %v, want the refusal", c.name, err)
				if conn != nil {
					conn.Close()
				}
			}
		}
	}
}

// Every dialer refuses a plain key exchange under ECH too, and the refusal is no
// failure of ECH: the store counts each dial as the acceptance it was, and judges
// nothing of the network.
func TestKeyExchangeRefusalIsNoEchFailure(t *testing.T) {
	key := newTestEchKey(t, 7)
	for _, kind := range testTlsHelloDialers {
		requestCount := 0
		server := newTestEchServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCount += 1
		}), testEchEdge{
			keys:                  []tls.EncryptedClientHelloKey{key.serverKey(true)},
			publicNameCertificate: true,
			groups:                []tls.CurveID{tls.X25519},
		})
		settings := server.clientStrategySettings(t)
		settings.EchConfigStore = newTestEchStore(t, testEchConfigList(t, key))
		policy, _ := newTestKeyExchangePolicy(testTlsHelloServerName)
		settings.KeyExchangePolicy = policy
		dialer := kind.echClientDialer(settings)
		const dials = 5
		for range dials {
			conn, err := dialer.dialTlsContext(t.Context(), "tcp", server.authority())
			if !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
				t.Fatalf("%s: err = %v, want the refusal", kind.description, err)
			}
			if conn != nil {
				t.Fatalf("%s: the refusal returned a connection", kind.description)
			}
		}
		assertTestEchHellosHideEdgeName(t, server, dials)
		if stats := settings.EchConfigStore.Stats(); stats.AcceptedCount != dials || stats.FailureCount != 0 || stats.BlockedCount != 0 || stats.PlainCount != 0 {
			t.Errorf("%s: the ech store counted %+v", kind.description, stats)
		}
		if stats := policy.Stats(); stats.PlainRefusedCount != dials {
			t.Errorf("%s: stats %+v", kind.description, stats)
		}
		server.server.Close()
		if requestCount != 0 {
			t.Errorf("%s: %d requests reached the plain edge", kind.description, requestCount)
		}
	}
}

// The tls inside a VLESS stream is held; the VLESS server's own is not.
func TestVlessInnerTlsRefusesAPlainKeyExchange(t *testing.T) {
	destination := newTestVlessDestination(t)
	server := newTestVlessServer(t, VlessSecurityNone, VlessNetworkTcp)
	host, _, err := net.SplitHostPort(destination.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dial := func(groups []tls.CurveID, policyHost string) (net.Conn, error) {
		connectSettings := testVlessConnectSettings(destination)
		connectSettings.TlsConfig = connectSettings.TlsConfig.Clone()
		connectSettings.TlsConfig.CurvePreferences = groups
		connectSettings.KeyExchangePolicy, _ = newTestKeyExchangePolicy(policyHost)
		dialTls := newVlessDialTlsContext(connectSettings, server.config(VlessFlowNone), []string{"http/1.1"})
		return dialTls(t.Context(), "tcp", destination.server.Listener.Addr().String())
	}
	if conn, err := dial([]tls.CurveID{tls.X25519}, host); !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
		t.Errorf("err = %v, want the refusal", err)
		if conn != nil {
			conn.Close()
		}
	}
	for name, c := range map[string]struct {
		groups     []tls.CurveID
		policyHost string
	}{
		"hybrid":   {groups: nil, policyHost: host},
		"not held": {groups: []tls.CurveID{tls.X25519}, policyHost: "other.example"},
	} {
		conn, err := dial(c.groups, c.policyHost)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		conn.Close()
	}
}

// The api's alt dialers, h3 and dns, refuse a plain key exchange before the
// request goes out.
func TestAltDialersRefuseAPlainKeyExchange(t *testing.T) {
	for _, whodis := range []bool{false, true} {
		description := "alt h3"
		if whodis {
			description = "alt whodis"
		}
		altServer := newTestAltServer(t, whodis)
		get := func(groups []tls.CurveID, policyHost string) (*KeyExchangePolicy, error) {
			policy, _ := newTestKeyExchangePolicy(policyHost)
			clientStrategy := newTestAltStrategyWithSettings(t, altServer, func(settings *ClientStrategySettings) {
				settings.TlsConfig.CurvePreferences = groups
				settings.KeyExchangePolicy = policy
			})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://%s/hello", testAltApiHost), nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := testAltDialer(t, clientStrategy, description).HttpClient().Do(request)
			if err == nil {
				response.Body.Close()
			}
			return policy, err
		}
		policy, err := get([]tls.CurveID{tls.X25519}, testAltApiHost)
		if !errors.Is(err, ErrKeyExchangeNotPostQuantum) || policy.Stats().PlainRefusedCount == 0 {
			t.Errorf("%s: err = %v, stats %+v, want the refusal", description, err, policy.Stats())
		}
		policy, err = get(nil, testAltApiHost)
		if err != nil || policy.Stats().HybridCount == 0 {
			t.Errorf("%s: a hybrid alt is refused: %v, stats %+v", description, err, policy.Stats())
		}
		if _, err = get([]tls.CurveID{tls.X25519}, "other.example"); err != nil {
			t.Errorf("%s: an alt that is not held is refused: %v", description, err)
		}
	}
}

// An h3 platform that settles on the given groups and records each auth frame
// that reached it.
func newTestKeyExchangeH3Platform(t *testing.T, groups []tls.CurveID) (port int, nextProto string, framerSettings *FramerSettings, authCount func() int) {
	t.Helper()
	host := testLoopbackIp(4)
	certPem, keyPem, err := selfSign([]string{host}, host, 24*time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	nextProto = "urnetwork-platform-key-exchange-test"
	listener, err := quic.ListenAddrEarly(
		testLoopbackHostPort(4, 0),
		&tls.Config{
			Certificates:     []tls.Certificate{cert},
			NextProtos:       []string{nextProto},
			CurvePreferences: groups,
		},
		&quic.Config{MaxIdleTimeout: 30 * time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	framerSettings = DefaultFramerSettings(int(DefaultClientSettings().MinimumMessageLenLimit()))
	serverCtx, cancel := context.WithCancel(context.Background())
	var stateLock sync.Mutex
	count := 0
	authCount = func() int {
		stateLock.Lock()
		defer stateLock.Unlock()
		return count
	}
	var handlers sync.WaitGroup
	handlers.Add(1)
	go func() {
		defer handlers.Done()
		for {
			conn, err := listener.Accept(serverCtx)
			if err != nil {
				return
			}
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				stream, err := conn.AcceptStream(serverCtx)
				if err != nil {
					return
				}
				framer := NewFramer(framerSettings)
				authBytes, err := framer.Read(stream)
				if err != nil {
					return
				}
				defer MessagePoolReturn(authBytes)
				stateLock.Lock()
				count += 1
				stateLock.Unlock()
				if err := framer.Write(stream, authBytes); err != nil {
					return
				}
				for {
					message, err := framer.Read(stream)
					if err != nil {
						return
					}
					MessagePoolReturn(message)
				}
			}()
		}
	}()
	t.Cleanup(func() {
		cancel()
		listener.Close()
		handlers.Wait()
	})
	return listener.Addr().(*net.UDPAddr).Port, nextProto, framerSettings, authCount
}

// The platform's h3 carrier never sends its auth frame, which holds the sign-in
// token, to a held platform that picks X25519, and connects to a hybrid one and
// to one that is not held.
func TestPlatformH3RefusesAPlainKeyExchange(t *testing.T) {
	platformHost := testLoopbackHost(4)
	for _, c := range []struct {
		name       string
		groups     []tls.CurveID
		policyHost string
		connects   bool
	}{
		{name: "plain", groups: []tls.CurveID{tls.X25519}, policyHost: platformHost, connects: false},
		{name: "hybrid", groups: nil, policyHost: platformHost, connects: true},
		{name: "plain, not held", groups: []tls.CurveID{tls.X25519}, policyHost: "other.example", connects: true},
	} {
		port, nextProto, framerSettings, authCount := newTestKeyExchangeH3Platform(t, c.groups)
		settings := testingFamilyTransportSettings()
		settings.H3Port = port
		settings.QuicConnectTimeout = 2 * time.Second
		settings.QuicHandshakeTimeout = 2 * time.Second
		settings.QuicTlsConfig = &tls.Config{
			InsecureSkipVerify: true, // test-only self-signed endpoint
			NextProtos:         []string{nextProto},
		}
		settings.FramerSettings = framerSettings

		policy, _ := newTestKeyExchangePolicy(c.policyHost)
		clientSettings := DefaultClientStrategySettings()
		clientSettings.KeyExchangePolicy = policy
		ctx, cancel := context.WithCancel(t.Context())
		strategy := NewDirectClientStrategy(ctx, clientSettings, 4)
		transport := NewPlatformTransportWithTargetMode(
			ctx,
			strategy,
			NewRouteManager(ctx, "key-exchange"),
			"https://"+platformHost,
			testingFamilyAuth(),
			TransportModeH3,
			settings,
		)
		if c.connects {
			if !waitForCondition(15*time.Second, transport.IsConnected) {
				t.Errorf("%s: never connected, stats %+v", c.name, policy.Stats())
			}
		} else {
			// several dials in a row, each refused
			if !waitForCondition(15*time.Second, func() bool { return 2 <= policy.Stats().PlainRefusedCount }) {
				t.Errorf("%s: stats %+v, want refusals", c.name, policy.Stats())
			}
			if transport.IsConnected() {
				t.Errorf("%s: connected", c.name)
			}
			if count := authCount(); count != 0 {
				t.Errorf("%s: %d auth frames reached the platform", c.name, count)
			}
		}
		transport.Close()
		strategy.Close()
		cancel()
	}
}

// Counts the hellos a network leaves unanswered, whole ones apart from those cut
// into pieces, and not those that ended for another reason.
func TestKeyExchangePolicyCountsUnansweredHellos(t *testing.T) {
	// accepts, reads the hello and never answers, then ends as the test says
	newSilentServer := func(end func(net.Conn)) string {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					_, _ = conn.Read(make([]byte, 4096))
					end(conn)
				}()
			}
		}()
		return listener.Addr().String()
	}
	dial := func(ctx context.Context, address string, dialerKind testTlsHelloDialer) (*KeyExchangePolicy, error) {
		policy, _ := newTestKeyExchangePolicy(testTlsHelloServerName)
		settings := DefaultClientStrategySettings()
		settings.KeyExchangePolicy = policy
		settings.TlsTimeout = 500 * time.Millisecond
		settings.ConnectSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp4", address)
			},
		}
		conn, err := dialerKind.clientDialer(settings).dialTlsContext(ctx, "tcp", net.JoinHostPort(testTlsHelloServerName, "443"))
		if conn != nil {
			conn.Close()
		}
		return policy, err
	}
	direct, fragmented := testTlsHelloDialers[0], testTlsHelloDialers[1]
	for name, end := range map[string]func(net.Conn){
		"dropped": func(net.Conn) { time.Sleep(2 * time.Second) },
		"reset":   func(conn net.Conn) { _ = conn.(*net.TCPConn).SetLinger(0) },
		"closed":  func(net.Conn) {},
	} {
		address := newSilentServer(end)
		policy, err := dial(t.Context(), address, direct)
		if stats := policy.Stats(); err == nil || stats.DirectUnansweredCount == 0 || stats.FragmentedUnansweredCount != 0 || stats.DirectAnsweredCount != 0 {
			t.Errorf("%s, whole: err = %v, stats %+v", name, err, stats)
		}
		policy, err = dial(t.Context(), address, fragmented)
		if stats := policy.Stats(); err == nil || stats.FragmentedUnansweredCount == 0 || stats.DirectUnansweredCount != 0 {
			t.Errorf("%s, in pieces: err = %v, stats %+v", name, err, stats)
		}
	}

	// another route won the race: nothing to learn
	canceledCtx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	policy, err := dial(canceledCtx, newSilentServer(func(net.Conn) { time.Sleep(2 * time.Second) }), direct)
	if stats := policy.Stats(); err == nil || stats != (KeyExchangeStats{}) {
		t.Errorf("canceled: err = %v, stats %+v", err, stats)
	}

	// an answered hello, and one that ended in an alert after its answer
	server := newTestPlainServer(t, tls.X25519MLKEM768)
	settings := server.clientStrategySettings(t)
	answered, _ := newTestKeyExchangePolicy(testTlsHelloServerName)
	settings.KeyExchangePolicy = answered
	conn, err := newNormalDialTlsContext(settings, clientWebSocketNextProtos)(t.Context(), "tcp", server.authority())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	settings.TlsConfig = settings.TlsConfig.Clone()
	settings.TlsConfig.RootCAs = nil
	if _, err := newNormalDialTlsContext(settings, clientWebSocketNextProtos)(t.Context(), "tcp", server.authority()); err == nil {
		t.Fatal("an unverified certificate connected")
	}
	if stats := answered.Stats(); stats.DirectAnsweredCount != 2 || stats.DirectUnansweredCount != 0 || stats.HybridCount != 1 {
		t.Errorf("answered: stats %+v", stats)
	}

	for _, c := range []struct {
		err        error
		unanswered bool
	}{
		{err: syscall.ECONNRESET, unanswered: true},
		{err: io.EOF, unanswered: true},
		{err: context.DeadlineExceeded, unanswered: true},
		{err: errors.New("tls: handshake failure"), unanswered: false},
		{err: &tls.CertificateVerificationError{}, unanswered: false},
	} {
		if got := helloUnansweredError(c.err); got != c.unanswered {
			t.Errorf("%v: unanswered %t, want %t", c.err, got, c.unanswered)
		}
	}
}

// An upgrade the platform answered 426 with the close code.
func writeTestKeyExchangeRefusal(w http.ResponseWriter) {
	w.Header().Set(HeaderCloseCode, "4007")
	http.Error(w, "key exchange not post-quantum", http.StatusUpgradeRequired)
}

// The platform's refusal, however the dial's error wraps it, and nothing else.
func TestKeyExchangeRefused(t *testing.T) {
	header := func(closeCode string) http.Header {
		header := http.Header{}
		header.Set(HeaderCloseCode, closeCode)
		return header
	}
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "no error", err: nil},
		{name: "a timeout", err: context.DeadlineExceeded},
		{name: "our own refusal", err: &KeyExchangeError{Group: tls.X25519}},
		{name: "a 426 with the close code", err: newHTTPUpgradeRejection(426, header("4007"), false), want: true},
		{name: "a 426 without one", err: newHTTPUpgradeRejection(426, nil, false)},
		{name: "a 426 with another", err: newHTTPUpgradeRejection(426, header("4006"), false)},
		{name: "a 403 with the close code", err: newHTTPUpgradeRejection(403, header("4007"), true)},
		{name: "beside the handshake's error", err: errors.Join(websocket.ErrBadHandshake, newHTTPUpgradeRejection(426, header("4007"), false)), want: true},
		{name: "an exhausted dial", err: &HttpRequestExhaustedError{causes: []error{io.EOF, newHTTPUpgradeRejection(426, header("4007"), false), context.DeadlineExceeded}}, want: true},
		{name: "a websocket close", err: fmt.Errorf("auth: %w", &websocket.CloseError{Code: KeyExchangeCloseCode}), want: true},
		{name: "another websocket close", err: &websocket.CloseError{Code: ClientLimitCloseCode}},
		{name: "a quic close", err: fmt.Errorf("auth: %w", &quic.ApplicationError{Remote: true, ErrorCode: KeyExchangeCloseCode}), want: true},
		{name: "our own quic close", err: &quic.ApplicationError{Remote: false, ErrorCode: KeyExchangeCloseCode}},
	} {
		if got := keyExchangeRefused(c.err); got != c.want {
			t.Errorf("%s: refused %t, want %t", c.name, got, c.want)
		}
		// the next dial waits half a minute to a minute, and no credential is
		// blamed
		wait := platformDialRefusalWait(c.err, nil)
		if c.want && (wait < 30*time.Second || time.Minute <= wait) {
			t.Errorf("%s: the next dial waits %s", c.name, wait)
		} else if !c.want && wait != 0 {
			t.Errorf("%s: the next dial waits %s for no refusal", c.name, wait)
		}
		if c.want && credentialRefusalCause(c.err) != 0 {
			t.Errorf("%s: the credential is refused", c.name)
		}
	}
	if rejection := newHTTPUpgradeRejection(426, header("4007"), false); !rejection.Terminal || !rejection.KeyExchange {
		t.Errorf("the refusal is not terminal: %+v", rejection)
	}
	if rejection := newHTTPUpgradeRejection(426, nil, false); rejection.Terminal || rejection.KeyExchange {
		t.Errorf("h1+ being unavailable became terminal: %+v", rejection)
	}
}

// An h1 dial the platform refuses for its key exchange ends at once, on h1+
// without a WebSocket negotiation after it, and on WebSocket; the strategy makes
// no further round. A 426 without the close code falls back as before.
func TestH1DialEndsOnARefusedKeyExchange(t *testing.T) {
	for _, framed := range []bool{true, false} {
		resetH1UpgradeTestState(t)
		upgrades := make(chan string, 64)
		server := newTestingLoopbackHttpServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case upgrades <- r.Header.Get("Upgrade"):
			default:
			}
			writeTestKeyExchangeRefusal(w)
		}), false)
		ctx, cancel := context.WithCancel(t.Context())
		settings := DefaultClientStrategySettings()
		settings.EnableResilient = false
		settings.ReconnectTimeout = 20 * time.Millisecond
		settings.RequestTimeout = 5 * time.Second
		strategy := NewClientStrategy(ctx, settings)
		start := time.Now()
		conn, _, err := strategy.H1DialContextWithDialer(testingWithoutH1UpgradeProbe(ctx), "ws"+server.URL[len("http"):], http.Header{}, 65535, framed, nil)
		if conn != nil {
			conn.Close()
			t.Errorf("framed %t: dialed", framed)
		}
		if !keyExchangeRefused(err) {
			t.Errorf("framed %t: err = %v, want the refusal", framed, err)
		}
		if count := len(upgrades); count != 1 || settings.RequestTimeout <= time.Since(start) {
			t.Errorf("framed %t: %d upgrades in %s, want one and the refusal at once", framed, count, time.Since(start))
		}
		strategy.Close()
		cancel()
		server.CloseClientConnections()
		server.Close()
	}
}

// A platform that closes each h3 connection with the close code in place of the
// auth's answer.
func TestPlatformH3NotesARefusedKeyExchange(t *testing.T) {
	resetBackendDegraded()
	defer resetBackendDegraded()
	host := testLoopbackIp(4)
	certPem, keyPem, err := selfSign([]string{host}, host, 24*time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	const nextProto = "urnetwork-platform-key-exchange-refusal-test"
	listener, err := quic.ListenAddrEarly(
		testLoopbackHostPort(4, 0),
		&tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{nextProto}},
		&quic.Config{MaxIdleTimeout: 30 * time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	framerSettings := DefaultFramerSettings(int(DefaultClientSettings().MinimumMessageLenLimit()))
	ctx, cancel := context.WithCancel(t.Context())
	var handlers sync.WaitGroup
	handlers.Go(func() {
		for {
			conn, err := listener.Accept(ctx)
			if err != nil {
				return
			}
			handlers.Go(func() {
				stream, err := conn.AcceptStream(ctx)
				if err != nil {
					return
				}
				message, err := NewFramer(framerSettings).Read(stream)
				if err != nil {
					return
				}
				MessagePoolReturn(message)
				conn.CloseWithError(KeyExchangeCloseCode, "key exchange not post-quantum")
			})
		}
	})
	settings := testingFamilyTransportSettings()
	settings.H3Port = listener.Addr().(*net.UDPAddr).Port
	settings.QuicConnectTimeout = 2 * time.Second
	settings.QuicHandshakeTimeout = 2 * time.Second
	settings.QuicTlsConfig = &tls.Config{
		InsecureSkipVerify: true, // test-only self-signed endpoint
		NextProtos:         []string{nextProto},
	}
	settings.FramerSettings = framerSettings
	policy, _ := newTestKeyExchangePolicy("other.example")
	clientSettings := DefaultClientStrategySettings()
	clientSettings.KeyExchangePolicy = policy
	strategy := NewDirectClientStrategy(ctx, clientSettings, 4)
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		NewRouteManager(ctx, "key-exchange-refusal"),
		"https://"+testLoopbackHost(4),
		testingFamilyAuth(),
		TransportModeH3,
		settings,
	)
	if !waitForCondition(15*time.Second, func() bool { return 1 <= policy.Stats().PlatformRefusedCount }) {
		t.Errorf("the refusal was not noted: %+v", policy.Stats())
	}
	if transport.IsConnected() {
		t.Error("connected")
	}
	// the next dial waits at least half a minute
	time.Sleep(3 * time.Second)
	if count := policy.Stats().PlatformRefusedCount; count != 1 {
		t.Errorf("%d refusals within seconds, want one", count)
	}
	transport.Close()
	strategy.Close()
	cancel()
	listener.Close()
	handlers.Wait()
}

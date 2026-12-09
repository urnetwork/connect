package extender

// The tls inside an extender's stream is held to the platform's key exchange
// policy (connect net_key_exchange.go). The extender's own outer tls is not.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// Dials target.test through a real extender to an https server that accepts only
// groups, and returns what the server was asked.
func dialExtenderKeyExchange(t *testing.T, groups []tls.CurveID, policyHost string) (conn net.Conn, policy *connect.KeyExchangePolicy, requestCount *atomic.Int64, err error) {
	t.Helper()
	return dialExtenderKeyExchangeTo(t, &tls.Config{CurvePreferences: groups}, policyHost)
}

// As dialExtenderKeyExchange, to an https server of destinationTlsConfig.
func dialExtenderKeyExchangeTo(t *testing.T, destinationTlsConfig *tls.Config, policyHost string) (conn net.Conn, policy *connect.KeyExchangePolicy, requestCount *atomic.Int64, err error) {
	t.Helper()
	requestCount = &atomic.Int64{}
	destination := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
	}))
	destination.TLS = destinationTlsConfig
	destination.StartTLS()
	t.Cleanup(destination.Close)

	settings := DefaultExtenderSettings()
	settings.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", destination.Listener.Addr().String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	clientConn, serverConn := net.Pipe()
	server := NewExtenderServer(
		ctx,
		[]string{"seam-secret"},
		[]string{"target.test"},
		map[int][]connect.ExtenderConnectMode{},
		&net.Dialer{},
		settings,
	)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		server.HandleExtenderConnection(ctx, serverConn)
	}()
	t.Cleanup(func() {
		server.Close()
		cancel()
		clientConn.Close()
		select {
		case <-serverDone:
		case <-time.After(10 * time.Second):
			t.Error("extender pipe handler did not stop")
		}
	})

	roots := x509.NewCertPool()
	roots.AddCert(destination.Certificate())
	connectSettings := connect.DefaultConnectSettings()
	connectSettings.TlsTimeout = 10 * time.Second
	connectSettings.TlsConfig = &tls.Config{
		RootCAs: roots,
		// the test server's own certificate
		ServerName: "example.com",
		MinVersion: tls.VersionTLS12,
	}
	policy = connect.NewKeyExchangePolicy([]string{policyHost}, connect.DefaultKeyExchangeSettings())
	connectSettings.KeyExchangePolicy = policy
	connectSettings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(dialCtx context.Context, network string, address string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	dial := connect.NewExtenderDialTlsContext(
		connectSettings,
		&connect.ExtenderConfig{
			Profile: connect.ExtenderProfile{
				ConnectMode: connect.ExtenderConnectModeTcpTls,
				ServerName:  "front.test",
				Port:        18443,
			},
			Ip:     netip.MustParseAddr("192.0.2.44"),
			Secret: "seam-secret",
		},
	)
	dialCtx, dialCancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer dialCancel()
	conn, err = dial(dialCtx, "tcp", "target.test:443")
	return conn, policy, requestCount, err
}

// A plain platform behind an extender is refused before a request reaches it; a
// hybrid one is dialed, and so is a plain one that is not held.
func TestExtenderInnerTlsRefusesAPlainKeyExchange(t *testing.T) {
	conn, policy, requestCount, err := dialExtenderKeyExchange(t, []tls.CurveID{tls.X25519}, "example.com")
	if !errors.Is(err, connect.ErrKeyExchangeNotPostQuantum) || conn != nil {
		t.Fatalf("plain: dialed %t, err = %v, want the refusal", conn != nil, err)
	}
	if stats := policy.Stats(); stats.PlainRefusedCount != 1 || requestCount.Load() != 0 {
		t.Errorf("plain: stats %+v, %d requests", stats, requestCount.Load())
	}

	conn, policy, _, err = dialExtenderKeyExchange(t, nil, "example.com")
	if err != nil {
		t.Fatalf("hybrid: %v", err)
	}
	conn.Close()
	if stats := policy.Stats(); stats.HybridCount != 1 {
		t.Errorf("hybrid: stats %+v", stats)
	}

	conn, _, _, err = dialExtenderKeyExchange(t, []tls.CurveID{tls.X25519}, "other.example")
	if err != nil {
		t.Fatalf("not held: %v", err)
	}
	conn.Close()
}

// A platform of TLS 1.2 behind an extender is refused for its version, counted
// as such, before a request reaches it; one that is not held is dialed. Before
// the change the extender's inner tls judged it by its group alone.
func TestExtenderInnerTlsHoldsThePolicysHostsToTls13(t *testing.T) {
	conn, policy, requestCount, err := dialExtenderKeyExchangeTo(t, &tls.Config{MaxVersion: tls.VersionTLS12}, "example.com")
	var keyExchangeErr *connect.KeyExchangeError
	if !errors.As(err, &keyExchangeErr) || keyExchangeErr.Version != tls.VersionTLS12 || conn != nil {
		t.Fatalf("held: dialed %t, err = %v, want the TLS 1.2 refusal", conn != nil, err)
	}
	if stats := policy.Stats(); stats.OldVersionRefusedCount != 1 || stats.PlainRefusedCount != 0 || requestCount.Load() != 0 {
		t.Errorf("held: stats %+v, %d requests", stats, requestCount.Load())
	}

	conn, _, _, err = dialExtenderKeyExchangeTo(t, &tls.Config{MaxVersion: tls.VersionTLS12}, "other.example")
	if err != nil {
		t.Fatalf("not held: %v", err)
	}
	conn.Close()
}

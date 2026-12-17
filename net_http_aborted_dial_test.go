package connect

// net_http_aborted_dial_test.go -- a control dial this host aborted, as a
// phone's vpn establishing does, is dialed again (control_dial_abort.go).
//
// The field case: six api and platform tls dials ended "software caused
// connection abort" within two seconds of the vpn's establish, and the request
// or the transport's dial failed with each; one was a jwt refresh, which then
// waited twelve minutes to retry. The dials here meet one such abort, at the
// connect or in the tls handshake's read, then reach a loopback server.

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// What a connect returns on a socket this host aborted.
func abortedConnectError(network string) error {
	return &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connect", syscall.ECONNABORTED)}
}

// A connection whose first read fails as a read on a socket this host aborted
// fails: the tls handshake's read of a dial the vpn's establish cut.
type abortedReadConn struct {
	net.Conn
	aborted atomic.Bool
}

func (self *abortedReadConn) Read(b []byte) (int, error) {
	if self.aborted.CompareAndSwap(false, true) {
		self.Conn.Close()
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNABORTED)}
	}
	return self.Conn.Read(b)
}

// A strategy whose one dialer's dials go to `serverAddr`, the first of them
// aborted at `abortAt` ("connect" or "handshake"); each dial is counted.
func newAbortedDialTestStrategy(
	t *testing.T,
	ctx context.Context,
	tlsConfig *tls.Config,
	serverAddr string,
	abortAt string,
	dialCount *atomic.Int32,
) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	// one dialer, so no other dialer's attempt can stand in for the aborted one
	settings.EnableResilient = false
	settings.ExpandExtenderProfileCount = 0
	settings.ConnectSettings.TlsConfig = tlsConfig
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			first := dialCount.Add(1) == 1
			if first && abortAt == "connect" {
				return nil, abortedConnectError(network)
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", serverAddr)
			if err != nil {
				return nil, err
			}
			if first {
				return &abortedReadConn{Conn: conn}, nil
			}
			return conn, nil
		},
	}
	strategy := NewClientStrategy(ctx, settings)
	t.Cleanup(strategy.Close)
	return strategy
}

// An api request whose control dial this host aborts once still gets its
// answer, from the one dial: the dial is dialed again once the vpn would be up.
// Before, the request failed with the abort.
func TestApiRequestGetsItsAnswerAfterThisHostAbortsTheDial(t *testing.T) {
	server := newTestingLoopbackHttpServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "answered")
	}), true)
	t.Cleanup(server.Close)
	tlsConfig := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

	for _, abortAt := range []string{"connect", "handshake"} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var dialCount atomic.Int32
		strategy := newAbortedDialTestStrategy(t, ctx, tlsConfig, server.Listener.Addr().String(), abortAt, &dialCount)
		client := testAltDialer(t, strategy, "normal").HttpClient()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Errorf("abort at the %s: the request failed: %v", abortAt, err)
			continue
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || string(body) != "answered" {
			t.Errorf("abort at the %s: body %q, %v", abortAt, body, err)
		}
		if n := dialCount.Load(); n != 2 {
			t.Errorf("abort at the %s: %d dials, want the aborted one and its redial", abortAt, n)
		}
	}
}

// A platform transport's websocket dial that this host aborts once still
// connects, from the one dial.
func TestPlatformDialConnectsAfterThisHostAbortsIt(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := newTestingLoopbackHttpServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conn.Close()
	}), true)
	t.Cleanup(server.Close)
	tlsConfig := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	platformUrl := "wss://" + strings.TrimPrefix(server.URL, "https://") + "/"

	for _, abortAt := range []string{"connect", "handshake"} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var dialCount atomic.Int32
		strategy := newAbortedDialTestStrategy(t, ctx, tlsConfig, server.Listener.Addr().String(), abortAt, &dialCount)
		dialer := testAltDialer(t, strategy, "normal").WsDialer(strategy.settings)
		conn, _, err := dialer.DialContext(ctx, platformUrl, nil)
		if err != nil {
			t.Errorf("abort at the %s: the platform dial failed: %v", abortAt, err)
			continue
		}
		conn.Close()
		if n := dialCount.Load(); n != 2 {
			t.Errorf("abort at the %s: %d dials, want the aborted one and its redial", abortAt, n)
		}
	}
}

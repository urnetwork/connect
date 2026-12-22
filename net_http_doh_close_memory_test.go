package connect

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A connection whose path takes nothing more once stalled is set: a write
// waits until the connection closes.
type testDohStalledConn struct {
	net.Conn
	stalled   *atomic.Bool
	closed    chan struct{}
	closeOnce sync.Once
}

func (self *testDohStalledConn) Write(b []byte) (int, error) {
	if self.stalled.Load() {
		<-self.closed
		return 0, net.ErrClosed
	}
	return self.Conn.Write(b)
}

func (self *testDohStalledConn) Close() error {
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return self.Conn.Close()
}

// A DoH cache that closes while a lookup waits on a silent resolver, in the
// connection's tls handshake or for the answer, gives back all it holds in its
// owner's dns memory target as it closes, and not at the end of the
// handshake's or the request's timeout: the connection's, the request's and the
// lookup's.
//
// Root cause, of the stalled answer: the close closed only the idle
// connections, and an HTTP/2 connection whose request the close canceled is
// not idle until its stream has cleaned up, which writes to the path. One the
// sweep passed over kept its 48 KiB and its socket for the pool's 15-minute
// IdleConnTimeout. On a path that takes writes the sweep lost that race in 3
// runs of 20.
func TestDohCacheClosedWithASilentResolverGivesItsMemoryBack(t *testing.T) {
	const ipVersion = 4
	for _, phase := range []string{"handshake", "answer", "stalled answer"} {
		t.Run(phase, func(t *testing.T) {
			reached := make(chan struct{}, 16)
			var stalled atomic.Bool
			settings := DefaultDohSettings()
			settings.Log = NewNoopLogger()
			settings.RequestTimeout = time.Hour
			settings.TlsTimeout = time.Hour
			target := NewMemoryTarget(mib(1))
			settings.MemoryTarget = target
			var serverAddress string
			if phase != "handshake" {
				server := newFamilyHttptestUnstartedServer(t, ipVersion, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reached <- struct{}{}
					<-r.Context().Done()
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				// a connection the cache left open would hold the server's close
				defer server.CloseClientConnections()
				settings.DnsResolverSettings = remoteDohResolverSettings(ipVersion, server.URL+"/dns-query")
				settings.DnsResolverSettings.TlsConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
				serverAddress = server.Listener.Addr().String()
			} else {
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				go func() {
					for {
						conn, err := listener.Accept()
						if err != nil {
							return
						}
						defer conn.Close()
						if _, err := conn.Read(make([]byte, 1)); err == nil {
							reached <- struct{}{}
						}
					}
				}()
				serverAddress = listener.Addr().String()
				settings.DnsResolverSettings = remoteDohResolverSettings(ipVersion, "https://"+serverAddress+"/dns-query")
			}
			settings.DialContextSettings = &DialContextSettings{
				DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
					if address != serverAddress {
						return nil, &net.AddrError{Err: "unexpected DoH address", Addr: address}
					}
					conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
					if err != nil {
						return nil, err
					}
					return &testDohStalledConn{Conn: conn, stalled: &stalled, closed: make(chan struct{})}, nil
				},
			}
			cache := NewDohCache(settings)
			defer cache.Close()
			looked := make(chan struct{})
			go func() {
				defer close(looked)
				cache.QueryResult(context.Background(), "A", "silent.example")
			}()
			select {
			case <-reached:
			case <-time.After(30 * time.Second):
				t.Fatal("the resolver read nothing")
			}
			if used := target.Used(); used <= 0 {
				t.Fatalf("the lookup holds %d in the dns memory target", used)
			}
			stalled.Store(phase == "stalled answer")
			closed := make(chan struct{})
			go func() {
				defer close(closed)
				cache.Close()
			}()
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatalf("CLOSED_DNS_HELD: the close still waits after 5 s, with %d held", target.Used())
			}
			<-looked
			// a handshake's connection closes on the dial's own goroutine, which
			// the close canceled
			closeTime := time.Now()
			first := target.Used()
			if !waitForCondition(time.Second, func() bool { return target.Used() == 0 }) {
				t.Fatalf("CLOSED_DNS_HELD: the closed cache holds %d in the dns memory target after 1 s", target.Used())
			}
			t.Logf("the closed cache held %d, and nothing after %s", first, time.Since(closeTime).Round(time.Microsecond))
		})
	}
}

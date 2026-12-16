// Memory-bound tests of a client strategy's HTTP/2 connections (hot spot 6 of
// the 2026-12-16 phone storm profile: 13 HTTP/2 read loops at idle, about ±13
// read loops, health checks and request streams across an underlay switch).
// A strategy's dialer keeps one cached HTTP client whose transport speaks
// HTTP/2; a network change retires that client's pool, which closes its
// sockets once the requests that hold it end (net_http_pool.go).
//
// The server is in memory: each TLS dial of the dialer is a net.Pipe whose far
// end completes a TLS handshake for a synthetic name and serves HTTP/2, so the
// tests run in a synctest bubble without host sockets or real time. Counts are
// the far end's open connections and the bubble's HTTP/2 read loops.
//
// Already covered elsewhere: a retired pool keeps another active response's
// socket and closes it after (TestClientStrategyRetirementPreservesOtherActiveResponse),
// a silent-route copy goes to one more route at most (TestSilentRouteGetCopiesOneRouteAtATime),
// and the DoH clients' own dial cap (TestDohCanceledQueriesBoundDetachedDials).
package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"

	"golang.org/x/net/http2"
)

// The frame of a live HTTP/2 client connection's reader.
const memoryBoundHttp2ReadLoopFrame = "http2.(*ClientConn).readLoop"

// An in-memory HTTP/2 server for one synthetic name. "/parked" answers only
// once the round's park is released. Safe for concurrent use.
type memoryBoundHttp2Server struct {
	serverName  string
	roots       *x509.CertPool
	certificate tls.Certificate

	stateLock sync.Mutex
	// when set, a dial waits on it before its handshake: a handshake in flight
	gate chan struct{}
	// releases the parked requests
	park chan struct{}
	// dials between their start and the end of their client handshake
	handshakingCount int
	// connections served past their handshake
	liveCount int
}

// A server with a private root and a leaf for serverName.
func newMemoryBoundHttp2Server(t *testing.T, serverName string) *memoryBoundHttp2Server {
	t.Helper()
	roots, certificate := newTestTlsHelloCertificates(t, serverName)
	return &memoryBoundHttp2Server{
		serverName:  serverName,
		roots:       roots,
		certificate: certificate,
	}
}

// The dialer's TLS dial: a fresh pipe to a new far end, registered with the
// dialer's pool below its TLS layer, as the native dialers register.
func (self *memoryBoundHttp2Server) dialTlsContext(ctx context.Context, network string, address string) (net.Conn, error) {
	client, peer := net.Pipe()
	ownedClient, err := ownClientHttpPoolConn(ctx, client)
	if err != nil {
		peer.Close()
		return nil, err
	}
	gate := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.handshakingCount += 1
		return self.gate
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.handshakingCount -= 1
	}()
	go self.serve(peer)
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			ownedClient.Close()
			return nil, ctx.Err()
		}
	}
	tlsConn := tls.Client(ownedClient, &tls.Config{
		RootCAs:    self.roots,
		ServerName: self.serverName,
		NextProtos: []string{"h2"},
	})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		tlsConn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// One far end, until its connection closes.
func (self *memoryBoundHttp2Server) serve(peer net.Conn) {
	defer peer.Close()
	tlsConn := tls.Server(peer, &tls.Config{
		Certificates: []tls.Certificate{self.certificate},
		NextProtos:   []string{"h2"},
	})
	if err := tlsConn.Handshake(); err != nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.liveCount += 1
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.liveCount -= 1
	}()
	(&http2.Server{}).ServeConn(tlsConn, &http2.ServeConnOpts{Handler: self})
}

// Answers "ok", a parked request once its park is released.
func (self *memoryBoundHttp2Server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/parked" {
		park := func() chan struct{} {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.park
		}()
		select {
		case <-park:
		case <-request.Context().Done():
			return
		}
	}
	writer.Header().Set("Content-Length", "2")
	io.WriteString(writer, "ok")
}

// Holds the next dials before their handshakes; nil lets them through.
func (self *memoryBoundHttp2Server) setGate(gate chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.gate = gate
}

// The release of the next parked requests.
func (self *memoryBoundHttp2Server) setPark(park chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.park = park
}

// The dials in their handshakes and the connections being served, now.
func (self *memoryBoundHttp2Server) counts() (handshaking int, live int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.handshakingCount, self.liveCount
}

// A one-dialer strategy whose dialer's HTTP client dials server.
func newMemoryBoundHttp2Strategy(t *testing.T, server *memoryBoundHttp2Server) *ClientStrategy {
	t.Helper()
	strategy, dialer := newRetirementTestStrategy(t)
	dialer.httpDialTlsContext = server.dialTlsContext
	return strategy
}

// One GET through the strategy's public entry, answered over HTTP/2.
func memoryBoundHttp2Get(t *testing.T, strategy *ClientStrategy, serverName string, path string) error {
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+serverName+path, nil)
	if err != nil {
		return err
	}
	result, err := strategy.HttpParallel(request)
	if err != nil {
		return err
	}
	if result.response.ProtoMajor != 2 || string(result.bodyBytes) != "ok" {
		return errors.New("the answer did not come over HTTP/2")
	}
	return nil
}

// Rounds of a growing number of requests, each round across a network change
// with one request parked on the old pool. The dialer's HTTP/2 transport keeps
// one connection per host, and a network change leaves the old pool's
// connection only to the request that holds it, so however many requests and
// changes: at most two connections and read loops while a request holds the
// old pool, one once it ends, and none after the last change.
func TestMemoryBoundHttp2ConnectionsPerDialerAcrossRequestsAndNetworkChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const serverName = "api.example"
		const roundCount = 12
		server := newMemoryBoundHttp2Server(t, serverName)
		strategy := newMemoryBoundHttp2Strategy(t, server)

		check := func(phase string, bound int) {
			t.Helper()
			readLoopCount := memoryBoundBubbleGoroutines(memoryBoundHttp2ReadLoopFrame)
			_, liveCount := server.counts()
			if bound < readLoopCount || bound < liveCount {
				t.Fatalf("%s: %d HTTP/2 read loops and %d open server connections, want at most %d", phase, readLoopCount, liveCount, bound)
			}
		}

		requestTotal := 0
		for round := 1; round <= roundCount; round += 1 {
			phase := fmt.Sprintf("round %d", round)
			park := make(chan struct{})
			server.setPark(park)
			parkedDone := make(chan error, 1)
			go func() {
				parkedDone <- memoryBoundHttp2Get(t, strategy, serverName, "/parked")
			}()
			synctest.Wait()
			if readLoopCount := memoryBoundBubbleGoroutines(memoryBoundHttp2ReadLoopFrame); readLoopCount != 1 {
				t.Fatalf("%s: %d HTTP/2 read loops under the parked request, want its one connection; the frame may no longer match", phase, readLoopCount)
			}

			strategy.networkChanged()
			synctest.Wait()
			requestCount := round
			done := make(chan error, requestCount)
			for range requestCount {
				go func() {
					done <- memoryBoundHttp2Get(t, strategy, serverName, "/")
				}()
			}
			for range requestCount {
				if err := <-done; err != nil {
					t.Fatalf("%s: %v", phase, err)
				}
			}
			requestTotal += requestCount
			synctest.Wait()
			check(phase+" with a request still on the old pool", 2)

			close(park)
			if err := <-parkedDone; err != nil {
				t.Fatalf("%s: parked request: %v", phase, err)
			}
			synctest.Wait()
			check(phase, 1)
		}
		strategy.networkChanged()
		synctest.Wait()
		phase := fmt.Sprintf("after %d requests and %d network changes", requestTotal+roundCount, roundCount+1)
		check(phase, 0)
		t.Logf("%s: at most 2 connections while a request held the old pool, 1 after, 0 at the end", phase)
	})
}

// A growing burst of concurrent requests on a cold pool, as right after a
// network change retired it. One HTTP/2 connection carries every request, and
// the dialer's transport caps its connections to the host
// (HttpMaxConnsPerHost), so however many requests arrive it holds at most the
// cap's TLS handshakes in flight and the other requests wait for a
// connection; the connections it keeps are bounded either way (above).
func TestMemoryBoundHttp2ColdBurstHandshakesPerDialer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const serverName = "api.example"
		server := newMemoryBoundHttp2Server(t, serverName)
		strategy := newMemoryBoundHttp2Strategy(t, server)
		handshakeBound := strategy.settings.HttpMaxConnsPerHost
		if handshakeBound < 1 {
			t.Fatalf("HttpMaxConnsPerHost is %d, which caps nothing", handshakeBound)
		}

		for _, requestCount := range []int{1, 2, 4, 8, 16} {
			strategy.networkChanged()
			synctest.Wait()
			gate := make(chan struct{})
			server.setGate(gate)
			done := make(chan error, requestCount)
			for range requestCount {
				go func() {
					done <- memoryBoundHttp2Get(t, strategy, serverName, "/")
				}()
			}
			synctest.Wait()
			handshakingCount, _ := server.counts()
			server.setGate(nil)
			close(gate)
			for range requestCount {
				if err := <-done; err != nil {
					t.Fatalf("%d requests: %v", requestCount, err)
				}
			}
			synctest.Wait()
			if handshakeBound < handshakingCount {
				t.Errorf("%d concurrent requests on a cold pool held %d TLS handshakes in flight at once, want at most %d (HttpMaxConnsPerHost)", requestCount, handshakingCount, handshakeBound)
			} else if handshakingCount < min(requestCount, handshakeBound) {
				t.Errorf("%d concurrent requests on a cold pool held %d TLS handshakes at the gate, want %d; the gate may no longer hold them", requestCount, handshakingCount, min(requestCount, handshakeBound))
			}
			readLoopCount := memoryBoundBubbleGoroutines(memoryBoundHttp2ReadLoopFrame)
			if _, liveCount := server.counts(); 1 < readLoopCount || 1 < liveCount {
				t.Fatalf("%d requests: %d HTTP/2 read loops and %d open server connections kept, want at most 1", requestCount, readLoopCount, liveCount)
			}
		}
		strategy.networkChanged()
		synctest.Wait()
	})
}

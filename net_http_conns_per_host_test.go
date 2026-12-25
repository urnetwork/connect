// Tests of the cap on each api client's connections to a host
// (ClientStrategySettings.HttpMaxConnsPerHost). The cold-burst bound itself is
// TestMemoryBoundHttp2ColdBurstHandshakesPerDialer
// (memory_bound_dial_http2_test.go); these show that the requests past the cap
// still complete, that a network change starts a cap of its own, and that
// every client the strategy builds over net/http carries the cap. The server
// is the in-memory HTTP/2 server of that file.
package connect

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// The frame of a request the in-memory server is answering.
const httpConnsPerHostHandlerFrame = "(*memoryBoundHttp2Server).ServeHTTP"

// A one-dialer strategy whose dialer dials server, and the count of its dials.
func newHttpConnsPerHostStrategy(t *testing.T, server *memoryBoundHttp2Server) (*ClientStrategy, *atomic.Int64) {
	t.Helper()
	strategy, dialer := newRetirementTestStrategy(t)
	dialCount := &atomic.Int64{}
	dialer.httpDialTlsContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		dialCount.Add(1)
		return server.dialTlsContext(ctx, network, address)
	}
	return strategy, dialCount
}

// A burst of four times the cap on a cold pool: the cap's dials start and the
// other requests wait without dialing. Once a connection is up, HTTP/2 carries
// every request on it at once, so the cap bounds the dialer's connections, not
// its requests in flight, and the whole burst completes on the cap's dials.
func TestHttpMaxConnsPerHostBurstCompletesOnTheCappedConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const serverName = "api.example"
		server := newMemoryBoundHttp2Server(t, serverName)
		strategy, dialCount := newHttpConnsPerHostStrategy(t, server)
		connBound := strategy.settings.HttpMaxConnsPerHost
		if connBound < 1 {
			t.Fatalf("HttpMaxConnsPerHost is %d, which caps nothing", connBound)
		}
		requestCount := 4 * connBound

		gate := make(chan struct{})
		server.setGate(gate)
		park := make(chan struct{})
		server.setPark(park)
		done := make(chan error, requestCount)
		for range requestCount {
			go func() {
				done <- memoryBoundHttp2Get(t, strategy, serverName, "/parked")
			}()
		}
		synctest.Wait()
		if handshakingCount, _ := server.counts(); handshakingCount != connBound || dialCount.Load() != int64(connBound) {
			t.Fatalf("%d requests on a cold pool started %d dials, %d of them in their handshakes, want %d of each", requestCount, dialCount.Load(), handshakingCount, connBound)
		}

		server.setGate(nil)
		close(gate)
		synctest.Wait()
		answeringCount := memoryBoundBubbleGoroutines(httpConnsPerHostHandlerFrame)
		readLoopCount := memoryBoundBubbleGoroutines(memoryBoundHttp2ReadLoopFrame)
		if _, liveCount := server.counts(); answeringCount != requestCount || connBound < liveCount || connBound < readLoopCount {
			t.Fatalf("once the dials were through, the server answered %d of %d requests at once over %d connections and %d HTTP/2 read loops, want all of them over at most %d", answeringCount, requestCount, liveCount, readLoopCount, connBound)
		}

		close(park)
		for range requestCount {
			if err := <-done; err != nil {
				t.Fatalf("%d requests: %v", requestCount, err)
			}
		}
		if dialCount.Load() != int64(connBound) {
			t.Fatalf("%d requests completed after %d dials, want %d", requestCount, dialCount.Load(), connBound)
		}
		strategy.networkChanged()
		synctest.Wait()
		t.Logf("%d requests on a cold pool: %d dials, all %d answered at once, all completed", requestCount, connBound, requestCount)
	})
}

// A network change while the cap's dials hang on the old path, as on a path
// that went dark: the requests after it dial within a cap of their own, on the
// dialer's new client, and complete while the old dials still hang, so the old
// path's dials never hold the new path's requests. The old requests finish on
// the old client once their dials are through.
func TestHttpMaxConnsPerHostNetworkChangeStartsAFreshCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const serverName = "api.example"
		server := newMemoryBoundHttp2Server(t, serverName)
		strategy, dialCount := newHttpConnsPerHostStrategy(t, server)
		connBound := strategy.settings.HttpMaxConnsPerHost
		if connBound < 1 {
			t.Fatalf("HttpMaxConnsPerHost is %d, which caps nothing", connBound)
		}
		requestCount := 2 * connBound
		launch := func() chan error {
			done := make(chan error, requestCount)
			for range requestCount {
				go func() {
					done <- memoryBoundHttp2Get(t, strategy, serverName, "/")
				}()
			}
			return done
		}

		oldGate := make(chan struct{})
		server.setGate(oldGate)
		oldDone := launch()
		synctest.Wait()
		if handshakingCount, _ := server.counts(); handshakingCount != connBound {
			t.Fatalf("%d requests on the old path held %d handshakes, want %d", requestCount, handshakingCount, connBound)
		}

		strategy.networkChanged()
		synctest.Wait()
		newGate := make(chan struct{})
		server.setGate(newGate)
		newDone := launch()
		synctest.Wait()
		if handshakingCount, _ := server.counts(); handshakingCount != 2*connBound || dialCount.Load() != int64(2*connBound) {
			t.Fatalf("after the network change %d dials were started and %d were in their handshakes, want %d of each: the old client's cap and the new one's", dialCount.Load(), handshakingCount, 2*connBound)
		}

		server.setGate(nil)
		close(newGate)
		for range requestCount {
			if err := <-newDone; err != nil {
				t.Fatalf("a request after the network change: %v", err)
			}
		}
		synctest.Wait()
		if handshakingCount, _ := server.counts(); handshakingCount != connBound {
			t.Fatalf("the new path's requests completed with %d handshakes in flight, want the old path's %d still held", handshakingCount, connBound)
		}

		close(oldGate)
		for range requestCount {
			if err := <-oldDone; err != nil {
				t.Fatalf("a request before the network change: %v", err)
			}
		}
		strategy.networkChanged()
		synctest.Wait()
	})
}

// Every api client the strategy builds over net/http caps its connections to a
// host at HttpMaxConnsPerHost: each dialer's cached client, its one-request
// client (acquireOneRequestHttpClient), and the clients rebuilt when the body
// share changes and after a network change. Non-positive leaves them uncapped.
// The alt dialers build their HTTP/3 clients through a factory and keep their
// own one connection a host (altQuicBoundedTransport).
func TestClientStrategyApiTransportsCapConnectionsPerHost(t *testing.T) {
	if connBound := DefaultClientStrategySettings().HttpMaxConnsPerHost; connBound != 2 {
		t.Fatalf("the default HttpMaxConnsPerHost is %d, want 2", connBound)
	}
	for _, connBound := range []int{2, 5, 0, -1} {
		func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			settings := DefaultClientStrategySettings()
			settings.Log = NewNoopLogger()
			settings.ExtenderConfigs = nil
			settings.DnsTlds = nil
			settings.InternalDohDomains = nil
			settings.AltUrl = "https://alt.space.example"
			settings.HttpMaxConnsPerHost = connBound
			strategy := NewClientStrategy(ctx, settings)
			defer strategy.Close()

			check := func(phase string, dialer *clientDialer, client *http.Client) {
				t.Helper()
				transport, ok := client.Transport.(*http.Transport)
				if !ok {
					t.Fatalf("HttpMaxConnsPerHost %d: the %s dialer's %s client is a %T, want an *http.Transport", connBound, dialer.description, phase, client.Transport)
				}
				// net/http reads a non-positive MaxConnsPerHost as no cap
				if max(0, transport.MaxConnsPerHost) != max(0, connBound) {
					t.Fatalf("HttpMaxConnsPerHost %d: the %s dialer's %s client caps its connections a host at %d", connBound, dialer.description, phase, transport.MaxConnsPerHost)
				}
			}
			dialers := []*clientDialer{}
			for dialer := range strategy.dialers {
				if dialer.httpClientFactory == nil {
					dialers = append(dialers, dialer)
				}
			}
			if len(dialers) == 0 {
				t.Fatalf("HttpMaxConnsPerHost %d: the strategy has no dialer whose client it builds", connBound)
			}
			for _, dialer := range dialers {
				check("cached", dialer, dialer.HttpClient())
				oneRequestClient, oneRequestPool := dialer.acquireOneRequestHttpClient(2*settings.RequestTimeout, 2*settings.RequestTimeout)
				check("one-request", dialer, oneRequestClient)
				oneRequestPool.release()
			}

			ledger := NewTransferMemoryBudget(1024 * 1024)
			strategy.SetResponseBodyBudget(ledger)
			for _, dialer := range dialers {
				check("body share", dialer, dialer.HttpClient())
			}
			strategy.networkChanged()
			for _, dialer := range dialers {
				check("network change", dialer, dialer.HttpClient())
			}
			strategy.ReleaseResponseBodyBudget(ledger)
		}()
	}
}

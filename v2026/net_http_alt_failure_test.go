// What the api's alt h3 dialer does when its path or the platform fails: a
// path that carries only small datagrams, TLS the two ends don't share, the
// loss of any datagram, an answer that never comes or stalls, a GOAWAY, an idle
// close, a crash, a reset request, an error status, and a cancel in each phase.
// Every test runs on the in-memory network and virtual clock of
// h3_failure_fixture_test.go.
package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// The api name the fixture's platform certificate holds.
const altFailureApiHost = "api.example"

// The platform's api over h3 on the fake network.
type altFailureApi struct {
	peer *h3FakePeer
	// serves the connections accepted from now on
	server atomic.Pointer[http3.Server]
}

// An api peer. A nil handler answers every request with a body; configure
// adjusts the peer before it listens.
func newAltFailureApi(
	t *testing.T,
	network *h3FakeNetwork,
	authority *h3FailureAuthority,
	handler http.Handler,
	configure ...func(config *h3FakePeerConfig),
) *altFailureApi {
	t.Helper()
	if handler == nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "answer")
		})
	}
	api := &altFailureApi{}
	api.server.Store(&http3.Server{Handler: handler, IdleTimeout: time.Minute})
	config := h3FakePeerConfig{
		tlsConfig: http3.ConfigureTLSConfig(&tls.Config{
			Certificates: []tls.Certificate{authority.leaf(altFailureApiHost, -time.Hour, 24*time.Hour)},
		}),
		serve: func(peer *h3FakePeer, conn *quic.Conn) {
			api.server.Load().ServeQUICConn(conn)
		},
	}
	for _, apply := range configure {
		apply(&config)
	}
	api.peer = newH3FakePeer(t, network, authority, config)
	t.Cleanup(func() { api.server.Load().Close() })
	return api
}

// The alt h3 client of a strategy on the fake network, which dials the
// platform address.
func newAltFailureClient(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) *http.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.EnableNormal = false
	settings.EnableResilient = false
	settings.ExtenderConfigs = nil
	settings.DnsTlds = nil
	settings.InternalDohDomains = nil
	settings.AltUrl = "https://" + h3FailurePlatformV4.Addr().String()
	settings.TlsConfig = &tls.Config{RootCAs: authority.rootCas}
	settings.DialContextSettings = &DialContextSettings{
		PacketConnFactory: func(context.Context) (net.PacketConn, error) {
			return network.newClientSocket(), nil
		},
	}
	strategy := NewClientStrategy(ctx, settings)
	client := newAltHttpClient(strategy, settings, false)
	t.Cleanup(func() {
		client.Transport.(*altQuicBoundedTransport).Close()
		strategy.Close()
		cancel()
		// quic-go keeps a closed connection's timers for a few round trips
		time.Sleep(time.Minute)
		synctest.Wait()
	})
	return client
}

// One GET with a timeout of its own. Reports the status, the body and how long
// it took.
func altFailureGet(client *http.Client, timeout time.Duration) (status int, body string, took time.Duration, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
	if err != nil {
		return 0, "", 0, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, "", time.Since(start), err
	}
	defer response.Body.Close()
	bodyBytes, err := io.ReadAll(response.Body)
	return response.StatusCode, string(bodyBytes), time.Since(start), err
}

// Runs one bubble with an api and a client of it.
func altFailureTest(
	t *testing.T,
	handler http.Handler,
	run func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client),
) {
	t.Helper()
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		api := newAltFailureApi(t, network, authority, handler)
		run(t, network, api, newAltFailureClient(t, network, authority))
	})
}

// The control: the first request takes two round trips, the handshake's and
// its own, and the next one, on the same connection.
func TestAltH3GetsOnAHealthyPath(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		for i, want := range []time.Duration{4 * h3FailureLatency, 2 * h3FailureLatency} {
			status, body, took, err := altFailureGet(client, 10*time.Second)
			if err != nil || status != http.StatusOK || body != "answer" || took != want {
				t.Fatalf("request %d: %d %q after %s, err %v, want %s", i, status, body, took, err, want)
			}
		}
		if sockets, _ := network.clientSocketsMade(); len(sockets) != 1 {
			t.Fatalf("sockets = %d, want one", len(sockets))
		}
	})
}

// A path that carries only the smallest QUIC datagrams, as one with IPv6's
// least MTU of 1280 does, carries an alt h3 request: nothing the client sends
// first is larger.
func TestAltH3GetsOverASmallMtu(t *testing.T) {
	for _, mtu := range []int{H3InitialPacketByteCount, 1232, 1252, 1472} {
		altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
			network.setRule(func(packet h3FakePacket) bool { return packet.byteCount <= mtu })
			status, _, took, err := altFailureGet(client, 10*time.Second)
			if err != nil || status != http.StatusOK || took != 4*h3FailureLatency {
				t.Errorf("mtu %d: %d after %s, err %v", mtu, status, took, err)
			}
		})
	}
}

// No lost datagram costs the request more than its retransmission.
func TestAltH3SurvivesTheLossOfAnyDatagram(t *testing.T) {
	for _, fromPlatform := range []bool{false, true} {
		for index := 1; index <= 8; index += 1 {
			altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
				network.setRule(func(packet h3FakePacket) bool {
					return packet.fromPlatform != fromPlatform || packet.index != index
				})
				status, _, took, err := altFailureGet(client, 10*time.Second)
				sockets, _ := network.clientSocketsMade()
				if err != nil || status != http.StatusOK || time.Second < took || len(sockets) != 1 {
					t.Errorf("without datagram %d from platform %t: %d after %s over %d sockets, err %v", index, fromPlatform, status, took, len(sockets), err)
				}
			})
		}
	}
}

// A platform whose TLS the client must not accept, or that doesn't speak h3,
// fails the request within two round trips, and reads none of it.
func TestAltH3FailsAtOnceOnTlsTheClientRefuses(t *testing.T) {
	for _, c := range []struct {
		what string
		tls  func(authority *h3FailureAuthority) *tls.Config
	}{
		{what: "another name", tls: func(authority *h3FailureAuthority) *tls.Config {
			return http3.ConfigureTLSConfig(&tls.Config{Certificates: []tls.Certificate{authority.leaf("other.example", -time.Hour, time.Hour)}})
		}},
		{what: "expired", tls: func(authority *h3FailureAuthority) *tls.Config {
			return http3.ConfigureTLSConfig(&tls.Config{Certificates: []tls.Certificate{authority.leaf(altFailureApiHost, -2*time.Hour, -time.Hour)}})
		}},
		{what: "an unknown authority", tls: func(authority *h3FailureAuthority) *tls.Config {
			return http3.ConfigureTLSConfig(&tls.Config{Certificates: []tls.Certificate{newH3FailureAuthority(authority.t).leaf(altFailureApiHost, -time.Hour, time.Hour)}})
		}},
		{what: "another alpn", tls: func(authority *h3FailureAuthority) *tls.Config {
			return &tls.Config{
				Certificates: []tls.Certificate{authority.leaf(altFailureApiHost, -time.Hour, time.Hour)},
				NextProtos:   []string{"other-protocol"},
			}
		}},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			requestCount := atomic.Int64{}
			newAltFailureApi(t, network, authority, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				requestCount.Add(1)
			}), func(config *h3FakePeerConfig) { config.tlsConfig = c.tls(authority) })
			client := newAltFailureClient(t, network, authority)
			status, _, took, err := altFailureGet(client, 10*time.Second)
			if err == nil || 4*h3FailureLatency < took || requestCount.Load() != 0 {
				t.Errorf("%s: %d after %s, err %v, %d requests read", c.what, status, took, err, requestCount.Load())
			}
			for i, socket := range network.clientSockets {
				if !socket.isClosed() {
					t.Errorf("%s: socket %d is open", c.what, i)
				}
			}
		})
	}
}

// A host that can't send, as one without a route, fails the request at once.
func TestAltH3FailsARefusedSendAtOnce(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		network.setWriteErr(func(netip.AddrPort) error { return &net.OpError{Op: "write", Net: "udp", Err: errors.New("no route")} })
		if _, _, took, err := altFailureGet(client, 10*time.Second); err == nil || took != 0 {
			t.Fatalf("failed after %s, err %v", took, err)
		}
		network.setWriteErr(nil)
		if status, _, _, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK {
			t.Fatalf("after the route came back: %d, err %v", status, err)
		}
	})
}

// A platform that answers nothing costs the request its own deadline, and the
// next request dials again.
func TestAltH3UnansweredEndsAtItsDeadline(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		network.setRule(func(h3FakePacket) bool { return false })
		if _, _, took, err := altFailureGet(client, 3*time.Second); !errors.Is(err, context.DeadlineExceeded) || 3*time.Second+100*time.Millisecond < took {
			t.Fatalf("failed after %s, err %v", took, err)
		}
		network.setRule(nil)
		if status, _, took, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || 4*h3FailureLatency < took {
			t.Fatalf("after the path answered: %d after %s, err %v", status, took, err)
		}
	})
}

// A pooled connection the platform said GOAWAY on takes no new request; the
// next request is served all the same, on a connection of its own.
func TestAltH3GoawayCostsNoRequest(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		if status, _, _, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK {
			t.Fatalf("first request: %d, err %v", status, err)
		}
		draining := api.server.Load()
		// the platform's next generation serves what is accepted from here
		api.server.Store(&http3.Server{Handler: draining.Handler, IdleTimeout: time.Minute})
		go func() {
			drainCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			draining.Shutdown(drainCtx)
		}()
		time.Sleep(h3FailureLatency + time.Millisecond)
		if status, _, took, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || 6*h3FailureLatency < took {
			t.Fatalf("after the GOAWAY: %d after %s, err %v", status, took, err)
		}
	})
}

// A pooled connection that ended, by the platform's idle close or a crash it
// could still tell of, costs the next request nothing.
func TestAltH3EndedPooledConnectionCostsNoRequest(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		for i, end := range []func(){
			func() { time.Sleep(2 * time.Minute) },
			func() {
				conn, _ := api.peer.last()
				conn.CloseWithError(0, "")
				time.Sleep(h3FailureLatency + time.Millisecond)
			},
		} {
			if status, _, _, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK {
				t.Fatalf("request before end %d: %d, err %v", i, status, err)
			}
			end()
			if status, _, took, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || took != 4*h3FailureLatency {
				t.Fatalf("request after end %d: %d after %s, err %v", i, status, took, err)
			}
		}
	})
}

// A response that stalls until its request's deadline, as one on a path whose
// MTU shrank does, ends the pooled connection with it: what stalled one
// response would stall the next, while small packets keep the connection up.
func TestAltH3StalledResponseDropsItsConnection(t *testing.T) {
	large := strings.Repeat("x", 64*1024)
	altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, large)
	}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		for range 20 {
			if status, body, _, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || len(body) != len(large) {
				t.Fatalf("request on the whole path: %d, %d bytes, err %v", status, len(body), err)
			}
			time.Sleep(time.Second)
		}
		if fromPlatform, _ := network.maxByteCounts(); fromPlatform < 1400 {
			t.Fatalf("the platform's largest datagram was %d, its path MTU discovery did not run", fromPlatform)
		}
		network.setRule(func(packet h3FakePacket) bool { return packet.byteCount <= 1250 })
		if _, _, _, err := altFailureGet(client, 5*time.Second); err == nil {
			t.Fatalf("a response larger than the path crossed it")
		}
		if status, body, took, err := altFailureGet(client, 5*time.Second); err != nil || status != http.StatusOK || len(body) != len(large) {
			t.Fatalf("the request after it: %d, %d bytes after %s, err %v", status, len(body), took, err)
		}
	})
}

// A request context that reports its deadline but ends only when the test ends
// it. A real context ends on a timer goroutine of its own, so the stream read
// deadline set to the same instant can end a stalled read before or after it;
// this one lets a test put either first.
type altOrderedDeadlineContext struct {
	deadline  time.Time
	done      chan struct{}
	stateLock sync.Mutex
	err       error
}

func newAltOrderedDeadlineContext(deadline time.Time) *altOrderedDeadlineContext {
	return &altOrderedDeadlineContext{deadline: deadline, done: make(chan struct{})}
}

func (self *altOrderedDeadlineContext) Deadline() (time.Time, bool) { return self.deadline, true }
func (self *altOrderedDeadlineContext) Done() <-chan struct{}       { return self.done }
func (self *altOrderedDeadlineContext) Value(any) any               { return nil }

func (self *altOrderedDeadlineContext) Err() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.err
}

// Ends the context as its deadline timer would. Later calls do nothing.
func (self *altOrderedDeadlineContext) expire() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err == nil {
		self.err = context.DeadlineExceeded
		close(self.done)
	}
}

// A stalled response drops its connection whichever ends its read first: the
// stream read deadline, which RoundTrip sets to the request deadline's instant,
// or the request context's deadline timer, which runs on a goroutine of its
// own. The request context here ends when the test ends it, so each order is
// forced instead of left to the scheduler.
func TestAltH3StalledResponseDropsItsConnectionInEitherDeadlineOrder(t *testing.T) {
	large := strings.Repeat("x", 64*1024)
	for _, contextFirst := range []bool{false, true} {
		altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// the headers cross alone, in a datagram any path carries, before
			// the body fills the largest datagrams the path took
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(h3FailureLatency)
			io.WriteString(w, large)
		}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
			for range 20 {
				if status, body, _, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || len(body) != len(large) {
					t.Fatalf("context first %t: request on the whole path: %d, %d bytes, err %v", contextFirst, status, len(body), err)
				}
				time.Sleep(time.Second)
			}
			if fromPlatform, _ := network.maxByteCounts(); fromPlatform < 1400 {
				t.Fatalf("context first %t: the platform's largest datagram was %d, its path MTU discovery did not run", contextFirst, fromPlatform)
			}
			stalled := client.Transport.(*altQuicBoundedTransport).connection(altFailureApiHost + ":443")
			if stalled == nil {
				t.Fatalf("context first %t: no pooled connection", contextFirst)
			}
			network.setRule(func(packet h3FakePacket) bool { return packet.byteCount <= 1250 })

			timeout := 5 * time.Second
			ctx := newAltOrderedDeadlineContext(time.Now().Add(timeout))
			if contextFirst {
				// the context's timer runs just before the stream's deadline
				time.AfterFunc(timeout-time.Millisecond, ctx.expire)
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("context first %t: the headers did not cross: %v", contextFirst, err)
			}
			_, err = io.ReadAll(response.Body)
			// the deadline that ended the read is the one this order put first
			if contextFirst && !errors.Is(err, context.DeadlineExceeded) ||
				!contextFirst && (!errors.Is(err, os.ErrDeadlineExceeded) || ctx.Err() != nil) {
				t.Fatalf("context first %t: the stalled read ended with %v", contextFirst, err)
			}
			response.Body.Close()
			// the context's timer, late when the stream's deadline came first
			ctx.expire()
			if stalled.Context().Err() == nil {
				t.Fatalf("context first %t: the stalled connection stayed open", contextFirst)
			}
			if status, body, took, err := altFailureGet(client, 5*time.Second); err != nil || status != http.StatusOK || len(body) != len(large) {
				t.Fatalf("context first %t: the request after it: %d, %d bytes after %s, err %v", contextFirst, status, len(body), took, err)
			}
		})
	}
}

// A crash in the middle of an exchange costs that request, at its deadline,
// and no other.
func TestAltH3CrashCostsOneRequest(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		api := newAltFailureApi(t, network, authority, nil)
		client := newAltFailureClient(t, network, authority)
		if status, _, _, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK {
			t.Fatalf("first request: %d, err %v", status, err)
		}
		// The client has had the acknowledgment of that request. While it waits
		// for it, for a second, a crash costs the connection and no request.
		time.Sleep(time.Second)
		synctest.Wait()
		api.peer.crash()
		newAltFailureApi(t, network, authority, nil)
		if _, _, took, err := altFailureGet(client, 3*time.Second); err == nil || 3*time.Second+100*time.Millisecond < took {
			t.Fatalf("the request on the crashed connection: after %s, err %v", took, err)
		}
		if status, _, took, err := altFailureGet(client, 3*time.Second); err != nil || status != http.StatusOK || took != 4*h3FailureLatency {
			t.Fatalf("the request after it: %d after %s, err %v", status, took, err)
		}
	})
}

// An error status is an answer: it reaches the caller with its headers, and
// the connection serves the next request.
func TestAltH3ErrorStatusKeepsTheConnection(t *testing.T) {
	status := atomic.Int64{}
	altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(int(status.Load()))
	}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		for _, want := range []int{400, 401, 403, 404, 429, 500, 502, 503, 200} {
			status.Store(int64(want))
			request, err := http.NewRequest(http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("%d: %v", want, err)
			}
			response.Body.Close()
			if response.StatusCode != want || response.Header.Get("Retry-After") != "7" {
				t.Errorf("%d: status %d, Retry-After %q", want, response.StatusCode, response.Header.Get("Retry-After"))
			}
			time.Sleep(time.Second)
		}
		if sockets, _ := network.clientSocketsMade(); len(sockets) != 1 {
			t.Errorf("sockets = %d, want one for every answer", len(sockets))
		}
	})
}

// A connection the platform closes right after the handshake, as one over its
// address's connection cap or one that drains, fails its request at once and
// not at its deadline, and the next request is served.
func TestAltH3RefusedConnectionFailsItsRequestAtOnce(t *testing.T) {
	for _, code := range []quic.ApplicationErrorCode{0, quicConnectionCapCloseCode, 0x1000} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			refuse := atomic.Bool{}
			refuse.Store(true)
			newAltFailureApi(t, network, authority, nil, func(config *h3FakePeerConfig) {
				serve := config.serve
				config.serve = func(peer *h3FakePeer, conn *quic.Conn) {
					if refuse.Load() {
						<-conn.HandshakeComplete()
						conn.CloseWithError(code, "refused")
						return
					}
					serve(peer, conn)
				}
			})
			client := newAltFailureClient(t, network, authority)
			if _, _, took, err := altFailureGet(client, 10*time.Second); err == nil || 4*h3FailureLatency < took {
				t.Errorf("code %#x: failed after %s, err %v", uint64(code), took, err)
			}
			refuse.Store(false)
			if status, _, took, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || took != 4*h3FailureLatency {
				t.Errorf("code %#x: the next request: %d after %s, err %v", uint64(code), status, took, err)
			}
		})
	}
}

// A request the platform resets, before or inside its response, fails, and the
// next is served.
func TestAltH3ResetRequestCostsOneRequest(t *testing.T) {
	reset := atomic.Int64{}
	altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reset.Load() == 2 {
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "part")
			w.(http.Flusher).Flush()
		}
		if reset.Load() != 0 {
			panic(http.ErrAbortHandler)
		}
		io.WriteString(w, "answer")
	}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		for _, what := range []int64{1, 2} {
			reset.Store(what)
			if _, _, took, err := altFailureGet(client, 10*time.Second); err == nil || time.Second < took {
				t.Errorf("reset %d: after %s, err %v", what, took, err)
			}
			reset.Store(0)
			if status, body, _, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || body != "answer" {
				t.Errorf("after reset %d: %d %q, err %v", what, status, body, err)
			}
		}
	})
}

// A caller that gives up in any phase is let go at once, and its connection
// does not hold up the next request.
func TestAltH3CancelInEachPhase(t *testing.T) {
	for _, c := range []struct {
		what  string
		dead  bool
		after time.Duration
		// what the platform's handler does before its answer
		handler func(w http.ResponseWriter, r *http.Request)
	}{
		{what: "a dead path", dead: true, after: time.Second},
		{what: "the platform's flight on its way", after: h3FailureLatency + time.Millisecond},
		{what: "the answer pending", after: time.Second, handler: func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}},
		{what: "the body pending", after: time.Second, handler: func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "part")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}},
	} {
		slow := atomic.Bool{}
		slow.Store(true)
		altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slow.Load() && c.handler != nil {
				c.handler(w, r)
				return
			}
			io.WriteString(w, "answer")
		}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
			network.setRule(func(h3FakePacket) bool { return !(slow.Load() && c.dead) })
			ctx, cancel := context.WithCancel(context.Background())
			ended := make(chan time.Time, 1)
			go func() {
				request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
				if response, err := client.Do(request); err == nil {
					io.ReadAll(response.Body)
					response.Body.Close()
				}
				ended <- time.Now()
			}()
			time.Sleep(c.after)
			synctest.Wait()
			canceled := time.Now()
			cancel()
			if took := (<-ended).Sub(canceled); 100*time.Millisecond < took {
				t.Errorf("%s: let go %s after the cancel", c.what, took)
			}
			slow.Store(false)
			if status, body, took, err := altFailureGet(client, 10*time.Second); err != nil || status != http.StatusOK || body != "answer" || 2*time.Second < took {
				t.Errorf("%s: the next request: %d %q after %s, err %v", c.what, status, body, took, err)
			}
		})
	}
}

package connect

// The silent-route hedge over the production strategy and a loopback api
// over tls and HTTP/2, whose server can make a client's pooled socket dark:
// the composed path a request takes when the socket a route pooled went
// dark while idle.

import (
	"context"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A loopback api whose accepted sockets can go dark. A dark socket loses what
// the server writes to it, so a request written to it runs and its answer is
// lost; with its reads lost as well, the server never sees the request.
// POSTs deduplicate by their idempotency key as the api servers do: the first
// copy of a key runs, and later copies are answered with what it did.
type silentRouteDarkApi struct {
	server *httptest.Server
	// the api's answers say that it runs each idempotency key once
	statesIdempotency atomic.Bool

	stateLock     sync.Mutex
	remoteSockets map[string]*silentRouteDarkSocket
	setupRemotes  []string
	keyAnswers    map[string]string
	runCount      int
}

// One accepted socket, below the server's tls.
type silentRouteDarkSocket struct {
	net.Conn
	writesLost atomic.Bool
	readsLost  atomic.Bool
}

// Drops what the client sends once the socket's reads are lost.
func (self *silentRouteDarkSocket) Read(b []byte) (int, error) {
	for {
		n, err := self.Conn.Read(b)
		if err != nil || !self.readsLost.Load() {
			return n, err
		}
	}
}

// Drops what the server sends once the socket's writes are lost.
func (self *silentRouteDarkSocket) Write(b []byte) (int, error) {
	if self.writesLost.Load() {
		return len(b), nil
	}
	return self.Conn.Write(b)
}

// Records each accepted socket by its remote address, the request's
// RemoteAddr at the handler.
type silentRouteDarkListener struct {
	net.Listener
	api *silentRouteDarkApi
}

// Wraps and records each accepted socket.
func (self *silentRouteDarkListener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err != nil {
		return nil, err
	}
	socket := &silentRouteDarkSocket{Conn: conn}
	self.api.stateLock.Lock()
	defer self.api.stateLock.Unlock()
	self.api.remoteSockets[conn.RemoteAddr().String()] = socket
	return socket, nil
}

// Starts the api; the test's cleanup closes it.
func newSilentRouteDarkApi(t *testing.T) *silentRouteDarkApi {
	t.Helper()
	api := &silentRouteDarkApi{
		remoteSockets: map[string]*silentRouteDarkSocket{},
		keyAnswers:    map[string]string{},
	}
	api.server = httptest.NewUnstartedServer(http.HandlerFunc(api.serveHttp))
	api.server.Listener = &silentRouteDarkListener{Listener: api.server.Listener, api: api}
	api.server.EnableHTTP2 = true
	api.server.StartTLS()
	t.Cleanup(func() {
		api.server.CloseClientConnections()
		api.server.Close()
	})
	return api
}

// POST /setup records the socket it came over; GET /resource answers with
// the socket it came over; POST /keyed runs once per key.
func (self *silentRouteDarkApi) serveHttp(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	if self.statesIdempotency.Load() {
		w.Header().Set("X-UR-Idempotency", "1")
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/setup":
		self.stateLock.Lock()
		self.setupRemotes = append(self.setupRemotes, r.RemoteAddr)
		self.stateLock.Unlock()
		_, _ = io.WriteString(w, "{}")
	case r.Method == http.MethodGet && r.URL.Path == "/resource":
		_, _ = fmt.Fprintf(w, "answered over %s", r.RemoteAddr)
	case r.Method == http.MethodPost && r.URL.Path == "/keyed":
		key := r.Header.Get("X-UR-Idempotency-Key")
		answer := func() string {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if answer, ok := self.keyAnswers[key]; ok {
				return answer
			}
			self.runCount += 1
			answer := fmt.Sprintf("ran over %s", r.RemoteAddr)
			self.keyAnswers[key] = answer
			return answer
		}()
		_, _ = io.WriteString(w, answer)
	default:
		http.NotFound(w, r)
	}
}

// Makes the socket the client's first setup POST came over dark, and returns
// its remote address.
func (self *silentRouteDarkApi) darkenSetupSocket(t *testing.T, readsLost bool) string {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.setupRemotes) != 1 {
		t.Fatalf("setup posts came over %v, want one socket", self.setupRemotes)
	}
	remote := self.setupRemotes[0]
	socket := self.remoteSockets[remote]
	if socket == nil {
		t.Fatalf("no socket from %s", remote)
	}
	socket.readsLost.Store(readsLost)
	socket.writesLost.Store(true)
	return remote
}

// How many keyed POSTs ran.
func (self *silentRouteDarkApi) runs() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.runCount
}

// The production strategy (five tls dialers, delivery scoring) over the api,
// with delivery evidence for its "normal" dialer, as a dialer that carried
// earlier requests has, and its pooled socket made by one POST. The hedge
// watches every request on a pooled socket here (a silence of zero), so a
// test need not wait out the default silence. The HTTP/2 health check is
// off, so the dark socket stays pooled as it does through the 10 to 15 s
// before the check closes it, and no transport bound ends a wait on it.
func newSilentRouteDarkStrategy(t *testing.T, api *silentRouteDarkApi) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.TlsConfig = api.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	settings.Http2SendPingTimeout = 0
	settings.RequestTimeout = time.Hour
	settings.ConnectTimeout = time.Hour
	setSilentRouteTestSettings(settings, time.Second, 0)
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)
	// a fixed draw, so the routes' order is the same in every run
	strategy.dialerShuffleRandom = mathrand.New(mathrand.NewPCG(1210, 7))
	var delivered *clientDialer
	for dialer := range strategy.dialerWeights(false) {
		if dialer.description == "normal" {
			delivered = dialer
		}
	}
	if delivered == nil || len(strategy.dialerWeights(false)) < 2 {
		t.Fatalf("want a normal dialer and others, got %d dialers", len(strategy.dialerWeights(false)))
	}
	strategy.scores.recordVerdict(strategy.networkIdSnapshot(), delivered.dialerKey(), verdictDelivered)
	// a POST without a key goes to the delivered dialer alone, which pools
	// its socket
	setup, err := http.NewRequestWithContext(t.Context(), http.MethodPost, api.server.URL+"/setup", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	hello, err := HelloRequestFromUrl(t.Context(), api.server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strategy.HttpSerial(setup, hello); err != nil {
		t.Fatal(err)
	}
	return strategy
}

// How long a test waits for a request on the dark socket: well past the head
// start and one dial, and short of the request's own deadline, so a request
// that waits on the dark socket fails.
const silentRouteDarkTestTimeout = 10 * time.Second

// A GET written to the dark pooled socket of the route with delivery
// evidence is answered through one copy on the next route after the head
// start, whether the server reads nothing from the socket or answers into
// it. Before, the GET waited on the dark socket until the health check
// closed it, 10 to 15 s, or here until the test's timeout.
func TestSilentRouteDarkPooledSocketGetIsAnsweredThroughTheHedge(t *testing.T) {
	for _, readsLost := range []bool{false, true} {
		func() {
			api := newSilentRouteDarkApi(t)
			strategy := newSilentRouteDarkStrategy(t, api)
			dark := api.darkenSetupSocket(t, readsLost)
			ctx, cancel := context.WithTimeout(t.Context(), silentRouteDarkTestTimeout)
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, api.server.URL+"/resource", nil)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			result, err := strategy.HttpParallel(request)
			if err != nil {
				t.Fatalf("readsLost=%t: the GET on the dark socket was not answered through the hedge: %v after %s", readsLost, err, time.Since(began))
			}
			body := string(result.bodyBytes)
			if !strings.HasPrefix(body, "answered over ") || body == "answered over "+dark {
				t.Fatalf("readsLost=%t: answered %q, want an answer over another socket than the dark %s", readsLost, body, dark)
			}
		}()
	}
}

// A POST that carries an idempotency key, written to the dark pooled socket
// of the route with delivery evidence, is answered through one copy on the
// next route after the head start, and runs once. The api said in the setup
// POST's answer, over the production transport, that it runs each key once.
// When the server answered into the dark socket, the copy gets what the first
// copy did; when the server never saw the first copy, the copy runs. Before,
// the POST waited on the dark socket.
func TestSilentRouteDarkPooledSocketKeyedPostRunsOnce(t *testing.T) {
	for _, readsLost := range []bool{false, true} {
		func() {
			api := newSilentRouteDarkApi(t)
			api.statesIdempotency.Store(true)
			strategy := newSilentRouteDarkStrategy(t, api)
			dark := api.darkenSetupSocket(t, readsLost)
			ctx, cancel := context.WithTimeout(t.Context(), silentRouteDarkTestTimeout)
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, api.server.URL+"/keyed", strings.NewReader(`{"description":"synthetic"}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("X-UR-Idempotency-Key", "synthetic-key-0002")
			hello, err := HelloRequestFromUrl(ctx, api.server.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			result, err := strategy.HttpSerial(request, hello)
			if err != nil {
				t.Fatalf("readsLost=%t: the keyed POST on the dark socket was not answered through the hedge: %v after %s", readsLost, err, time.Since(began))
			}
			body := string(result.bodyBytes)
			ranOverDark := body == "ran over "+dark
			if api.runs() != 1 || !strings.HasPrefix(body, "ran over ") || ranOverDark == readsLost {
				t.Fatalf("readsLost=%t: answered %q after %d runs, want one run, over the dark %s unless its reads were lost",
					readsLost, body, api.runs(), dark)
			}
		}()
	}
}

// Over the production transport, tls and HTTP/2, the watch learns the pooled
// socket net/http gives a request, beneath the tls layer: the socket the
// setup POST pooled, which the request reuses.
func TestSilentRouteWatchLearnsTheProductionTransportsPooledSocket(t *testing.T) {
	api := newSilentRouteDarkApi(t)
	strategy := newSilentRouteDarkStrategy(t, api)
	var delivered *clientDialer
	for dialer := range strategy.dialerWeights(false) {
		if dialer.description == "normal" {
			delivered = dialer
		}
	}
	watch := strategy.watchSilentRoute(delivered)
	if watch == nil || len(watch.silentConnStamps) != 1 {
		t.Fatalf("the delivered route's pooled socket is not watched: %v", watch)
	}
	httpClient, httpPool := delivered.acquireHttpClient()
	if httpClient == nil {
		t.Fatal("no client")
	}
	defer httpPool.release()
	request, err := http.NewRequestWithContext(watch.trace(t.Context()), http.MethodGet, api.server.URL+"/resource", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.ProtoMajor != 2 || watch.conn.Load() == nil || watch.conn.Load() != watch.silentConnStamps[0].conn {
		t.Fatalf("over HTTP/%d the watch learned %p, want the pooled socket %p",
			response.ProtoMajor, watch.conn.Load(), watch.silentConnStamps[0].conn)
	}
}

// Over the production transport with an HTTP/1.1 api (tls, no h2), the watch
// learns the pooled socket a request reuses, as over HTTP/2.
func TestSilentRouteWatchLearnsTheProductionTransportsHttp1PooledSocket(t *testing.T) {
	api := &silentRouteDarkApi{
		remoteSockets: map[string]*silentRouteDarkSocket{},
		keyAnswers:    map[string]string{},
	}
	api.server = httptest.NewUnstartedServer(http.HandlerFunc(api.serveHttp))
	api.server.Listener = &silentRouteDarkListener{Listener: api.server.Listener, api: api}
	api.server.EnableHTTP2 = false
	api.server.StartTLS()
	t.Cleanup(func() {
		api.server.CloseClientConnections()
		api.server.Close()
	})
	strategy := newSilentRouteDarkStrategy(t, api)
	var delivered *clientDialer
	for dialer := range strategy.dialerWeights(false) {
		if dialer.description == "normal" {
			delivered = dialer
		}
	}
	watch := strategy.watchSilentRoute(delivered)
	if watch == nil || len(watch.silentConnStamps) != 1 {
		t.Fatalf("the delivered route's pooled socket is not watched: %v", watch)
	}
	httpClient, httpPool := delivered.acquireHttpClient()
	if httpClient == nil {
		t.Fatal("no client")
	}
	defer httpPool.release()
	request, err := http.NewRequestWithContext(watch.trace(t.Context()), http.MethodGet, api.server.URL+"/resource", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.ProtoMajor != 1 || watch.conn.Load() == nil || watch.conn.Load() != watch.silentConnStamps[0].conn {
		t.Fatalf("over HTTP/%d the watch learned %p, want the pooled socket %p",
			response.ProtoMajor, watch.conn.Load(), watch.silentConnStamps[0].conn)
	}
}

// The same keyed POST to an api whose answers do not say that it runs each
// key once: no copy goes out, so an api that ignores the key runs it once. The
// POST waits on the dark socket until its caller's deadline, well past the
// head start. The same holds once the api's last answer stopped saying it.
func TestSilentRouteDarkPooledSocketKeyedPostIsNotCopiedToAnApiThatDoesNotSayItRunsAKeyOnce(t *testing.T) {
	for _, withdrawn := range []bool{false, true} {
		func() {
			api := newSilentRouteDarkApi(t)
			api.statesIdempotency.Store(withdrawn)
			strategy := newSilentRouteDarkStrategy(t, api)
			if withdrawn {
				api.statesIdempotency.Store(false)
				resource, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.server.URL+"/resource", nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := strategy.HttpParallel(resource); err != nil {
					t.Fatal(err)
				}
			}
			api.darkenSetupSocket(t, false)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, api.server.URL+"/keyed", strings.NewReader(`{"description":"synthetic"}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("X-UR-Idempotency-Key", "synthetic-key-0003")
			hello, err := HelloRequestFromUrl(ctx, api.server.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			result, err := strategy.HttpSerial(request, hello)
			if err == nil || result != nil || api.runs() != 1 {
				t.Fatalf("withdrawn=%t: result=%v err=%v after %d runs, want the one POST to wait on the dark socket", withdrawn, result, err, api.runs())
			}
		}()
	}
}

package connect

// The parts of the silent-route hedge below the strategy: the pooled
// sockets' receive stamps, the silence they show on two clocks, the socket a
// request is given, which requests may be copied, and which answers are no
// answer. Also the seams the hedge's other tests set its settings and stamps
// through.

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	utls "github.com/refraction-networking/utls"
)

// Sets the silent-route hedge's head start, silence and keyed POST switch.
func setSilentRouteTestSettings(settings *ClientStrategySettings, headStart time.Duration, silence time.Duration, keyedPosts bool) {
	settings.SilentRouteHedgeDelay = headStart
	settings.SilentRouteTimeout = silence
	settings.HedgeKeyedPosts = keyedPosts
}

// Stamps the pooled socket as having received data now.
func stampSilentRouteTestSocket(socket *clientHttpPoolConn) {
	socket.stampReceive()
}

// A pool's sockets, as a pool holds them, each stamped as having received
// `age` before the reading (monotonic, wall).
func silentRouteTestPool(monotonic time.Duration, wall int64, ages ...time.Duration) (*clientHttpPool, []*clientHttpPoolConn) {
	pool := newClientHttpPool()
	pool.conns = map[*clientHttpPoolConn]bool{}
	sockets := []*clientHttpPoolConn{}
	for _, age := range ages {
		socket := &clientHttpPoolConn{pool: pool}
		socket.receiveMonotonic.Store(int64(monotonic - age))
		socket.receiveWall.Store(wall - int64(age))
		pool.conns[socket] = true
		sockets = append(sockets, socket)
	}
	return pool, sockets
}

// A socket is silent once it has received nothing for the timeout on either
// clock: the monotonic clock stops while a device sleeps, and the wall clock
// can be set back. Data received after the reading counts as received within
// it, and a socket never stamped is silent.
func TestClientHttpPoolConnSilentOnEitherClock(t *testing.T) {
	timeout := 2 * time.Second
	monotonic := 3 * time.Hour
	// a synthetic wall clock reading
	wall := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	for _, c := range []struct {
		name         string
		monotonicAge time.Duration
		wallAge      time.Duration
		never        bool
		silent       bool
	}{
		{name: "received a second ago", monotonicAge: time.Second, wallAge: time.Second, silent: false},
		{name: "received just within the timeout", monotonicAge: timeout - 1, wallAge: timeout - 1, silent: false},
		{name: "received the timeout ago", monotonicAge: timeout, wallAge: timeout, silent: true},
		{name: "never stamped", never: true, silent: true},
		{name: "device slept: only the wall clock moved", monotonicAge: time.Second, wallAge: time.Hour, silent: true},
		{name: "wall clock set back across the silence", monotonicAge: time.Minute, wallAge: time.Second, silent: true},
		{name: "wall clock set back past a recent stamp", monotonicAge: time.Second, wallAge: -time.Minute, silent: false},
		{name: "received after the reading", monotonicAge: -time.Second, wallAge: -time.Second, silent: false},
	} {
		socket := &clientHttpPoolConn{}
		if !c.never {
			socket.receiveMonotonic.Store(int64(monotonic - c.monotonicAge))
			socket.receiveWall.Store(wall - int64(c.wallAge))
		}
		if silent := socket.stamp().silentAt(monotonic, wall, timeout); silent != c.silent {
			t.Errorf("%s: silent=%t, want %t", c.name, silent, c.silent)
		}
	}
}

// A pool lists the sockets that are silent at a reading, with their stamps
// then, since a request may go to any of them; none when every socket
// received within the timeout, or when it holds none: a request on it dials.
func TestClientHttpPoolSilentConnStampsListTheSilentSockets(t *testing.T) {
	timeout := 2 * time.Second
	monotonic, wall := 3*time.Hour, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	empty, _ := silentRouteTestPool(monotonic, wall)
	live, _ := silentRouteTestPool(monotonic, wall, time.Second, time.Millisecond)
	mixed, mixedSockets := silentRouteTestPool(monotonic, wall, time.Second, time.Minute)
	for _, c := range []struct {
		name   string
		pool   *clientHttpPool
		silent []*clientHttpPoolConn
	}{
		{name: "no socket", pool: empty},
		{name: "every socket received within the timeout", pool: live},
		{name: "one of two sockets silent", pool: mixed, silent: mixedSockets[1:]},
	} {
		stamps := c.pool.silentConnStamps(monotonic, wall, timeout)
		if len(stamps) != len(c.silent) {
			t.Errorf("%s: %d silent sockets, want %d", c.name, len(stamps), len(c.silent))
			continue
		}
		for i, stamp := range stamps {
			if stamp.conn != c.silent[i] || stamp != stamp.conn.stamp() {
				t.Errorf("%s: silent socket %d is not the socket with its stamps", c.name, i)
			}
		}
	}
}

// A socket's stamps tell whether it received since they were read by
// comparison, not by age: a receive after the wall clock was set back an
// hour stamps a wall time an hour before the reading, and is still a receive.
func TestClientHttpPoolConnStampSeesAReceiveAfterTheWallClockWasSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := &clientHttpPoolConn{}
		socket.stampReceive()
		time.Sleep(time.Minute)
		stamp := socket.stamp()
		if stamp.receivedSince() {
			t.Fatal("a socket that received nothing since its stamps were read received")
		}
		time.Sleep(time.Second)
		monotonic, wall := httpPoolClock()
		socket.receiveMonotonic.Store(int64(monotonic))
		socket.receiveWall.Store(wall - int64(time.Hour))
		if !stamp.receivedSince() {
			t.Fatal("a receive after the wall clock was set back was not seen")
		}
	})
}

// A pooled socket is stamped at its connect and by every read that receives
// data, on the bubble's clock here; a read that receives nothing leaves its
// stamp as it was.
func TestClientHttpPoolConnStampsReceivedData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		timeout := 2 * time.Second
		pool := newClientHttpPool()
		local, remote := net.Pipe()
		defer remote.Close()
		conn, err := pool.register(local)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		silent := func() bool {
			monotonic, wall := httpPoolClock()
			return 0 < len(pool.silentConnStamps(monotonic, wall, timeout))
		}
		if silent() {
			t.Fatal("a socket that just connected is silent")
		}
		time.Sleep(timeout - 1)
		if silent() {
			t.Fatal("a socket that connected within the timeout is silent")
		}
		time.Sleep(1)
		if !silent() {
			t.Fatal("a socket that received nothing for the timeout is not silent")
		}
		stamp := conn.(*clientHttpPoolConn).stamp()
		if err := conn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
			t.Fatalf("expired read n=%d err=%v", n, err)
		}
		if !silent() || stamp.receivedSince() {
			t.Fatal("a read that received nothing stamped the socket")
		}
		if err := conn.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		go func() {
			_, _ = remote.Write([]byte("x"))
		}()
		time.Sleep(time.Millisecond)
		if n, err := conn.Read(make([]byte, 1)); n != 1 || err != nil {
			t.Fatalf("read n=%d err=%v", n, err)
		}
		if silent() || !stamp.receivedSince() {
			t.Fatal("a socket that just received data is silent")
		}
	})
}

// The watch learns the pooled socket net/http gives the request, beneath a
// tls layer as on the native dial (tls.Conn.NetConn), and a later socket
// replaces it; a connection that is not a pooled socket leaves none.
func TestSilentRouteWatchTraceLearnsTheSocketBelowTls(t *testing.T) {
	watch := &silentRouteWatch{}
	trace := httptrace.ContextClientTrace(watch.trace(t.Context()))
	if trace == nil || trace.GotConn == nil {
		t.Fatal("the watch's context has no GotConn trace")
	}
	first, second := &clientHttpPoolConn{}, &clientHttpPoolConn{}
	trace.GotConn(httptrace.GotConnInfo{Conn: tls.Client(first, &tls.Config{})})
	if watch.conn.Load() != first {
		t.Fatal("the socket under the tls connection was not learned")
	}
	trace.GotConn(httptrace.GotConnInfo{Conn: second})
	if watch.conn.Load() != second {
		t.Fatal("a later socket did not replace the first")
	}
	other, _ := net.Pipe()
	defer other.Close()
	trace.GotConn(httptrace.GotConnInfo{Conn: other})
	if watch.conn.Load() != nil {
		t.Fatal("a connection that is no pooled socket left a socket")
	}
}

// The connection of the Chrome hello (chromeTlsConn over uTLS), as the
// normal and resilient dialers return it, gives the watch the pooled socket
// below it too.
func TestSilentRouteWatchTraceLearnsTheSocketBelowTheChromeHello(t *testing.T) {
	watch := &silentRouteWatch{}
	trace := httptrace.ContextClientTrace(watch.trace(t.Context()))
	socket := &clientHttpPoolConn{}
	uconn := utls.UClient(socket, &utls.Config{ServerName: "api.example"}, utls.HelloCustom)
	trace.GotConn(httptrace.GotConnInfo{Conn: &chromeTlsConn{UConn: uconn}})
	if watch.conn.Load() != socket {
		t.Fatalf("learned %p, want the pooled socket %p", watch.conn.Load(), socket)
	}
}

// The head start judges the socket the request was given: silent when it
// had been silent and has received nothing since, whatever the pool's other
// sockets do; before the request is given one, any socket that had been
// silent and still is stands for the route.
func TestSilentRouteWatchJudgesTheSocketTheRequestWasGiven(t *testing.T) {
	timeout := 2 * time.Second
	monotonic, wall := 3*time.Hour, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	pool, sockets := silentRouteTestPool(monotonic, wall, time.Minute, time.Minute, time.Second)
	quiet, received, live := sockets[0], sockets[1], sockets[2]
	watch := &silentRouteWatch{silentConnStamps: pool.silentConnStamps(monotonic, wall, timeout)}
	received.stampReceive()
	for _, c := range []struct {
		name   string
		conn   *clientHttpPoolConn
		silent bool
	}{
		{name: "no socket yet, one still silent", conn: nil, silent: true},
		{name: "on the silent socket", conn: quiet, silent: true},
		{name: "on a silent socket that received since", conn: received, silent: false},
		{name: "on a socket live at the start", conn: live, silent: false},
		{name: "on a socket that connected since", conn: &clientHttpPoolConn{pool: pool}, silent: false},
	} {
		watch.conn.Store(c.conn)
		if silent := watch.silent(); silent != c.silent {
			t.Errorf("%s: silent=%t, want %t", c.name, silent, c.silent)
		}
	}
	quiet.stampReceive()
	watch.conn.Store(nil)
	if watch.silent() {
		t.Error("no socket yet, every silent one received since: silent")
	}
}

// Which requests another route may send after an attempt may have written
// them: GETs, and POSTs that carry an idempotency key the servers
// deduplicate on once the switch is on. Nothing else.
func TestHttpRequestHedgeable(t *testing.T) {
	for _, c := range []struct {
		name       string
		method     string
		header     string
		value      string
		keyedPosts bool
		hedgeable  bool
	}{
		{name: "GET", method: http.MethodGet, hedgeable: true},
		{name: "HEAD", method: http.MethodHead, hedgeable: true},
		{name: "POST without a key", method: http.MethodPost, keyedPosts: true, hedgeable: false},
		{name: "keyed POST, switch off", method: http.MethodPost, header: "X-UR-Idempotency-Key", value: "synthetic", hedgeable: false},
		{name: "keyed POST", method: http.MethodPost, header: "X-UR-Idempotency-Key", value: "synthetic", keyedPosts: true, hedgeable: true},
		{name: "POST with the standard key", method: http.MethodPost, header: "Idempotency-Key", value: "synthetic", keyedPosts: true, hedgeable: true},
		{name: "POST with an empty key", method: http.MethodPost, header: "X-UR-Idempotency-Key", value: "", keyedPosts: true, hedgeable: false},
		{name: "POST with a key the servers ignore", method: http.MethodPost, header: "X-Idempotency-Key", value: "synthetic", keyedPosts: true, hedgeable: false},
		{name: "keyed PUT", method: http.MethodPut, header: "X-UR-Idempotency-Key", value: "synthetic", keyedPosts: true, hedgeable: false},
	} {
		request, err := http.NewRequest(c.method, "https://api.example/network/auth-client", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if c.header != "" {
			request.Header.Set(c.header, c.value)
		}
		if hedgeable := httpRequestHedgeable(request, c.keyedPosts); hedgeable != c.hedgeable {
			t.Errorf("%s: hedgeable=%t, want %t", c.name, hedgeable, c.hedgeable)
		}
	}
}

// Only a deduplicating server's 409 with the code idempotency_in_progress is
// the in-progress answer. Its final 409s, idempotency_answer_not_retained and
// idempotency_outcome_unknown, are answers, as is a 409 with no code or no
// JSON (a handler's own conflict), and any other status.
func TestHttpIdempotencyInProgress(t *testing.T) {
	for _, c := range []struct {
		name       string
		statusCode int
		body       string
		inProgress bool
	}{
		{name: "in progress", statusCode: http.StatusConflict, body: `{"error":"A request with this idempotency key is in progress.","code":"idempotency_in_progress"}` + "\n", inProgress: true},
		{name: "answer not retained", statusCode: http.StatusConflict, body: `{"error":"The request with this idempotency key ran, and its answer was too large to keep.","code":"idempotency_answer_not_retained"}` + "\n", inProgress: false},
		{name: "outcome unknown", statusCode: http.StatusConflict, body: `{"error":"A request with this idempotency key ended without an answer, and may have completed. Check before trying again with a new key.","code":"idempotency_outcome_unknown"}` + "\n", inProgress: false},
		{name: "the handler's conflict", statusCode: http.StatusConflict, body: `{"error":"network name not available"}`, inProgress: false},
		{name: "not json", statusCode: http.StatusConflict, body: "idempotency_in_progress", inProgress: false},
		{name: "another status", statusCode: http.StatusServiceUnavailable, body: `{"code":"idempotency_in_progress"}`, inProgress: false},
	} {
		response := &http.Response{StatusCode: c.statusCode, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(c.body))}
		result := newEvalResultFromHttpResponse(response, nil, 0).Selected()
		if inProgress := httpIdempotencyInProgress(result); inProgress != c.inProgress {
			t.Errorf("%s: in progress=%t, want %t", c.name, inProgress, c.inProgress)
		}
	}
	if httpIdempotencyInProgress(&evalResult{err: io.ErrUnexpectedEOF}) {
		t.Error("a failed attempt is in progress")
	}
}

// The defaults: a one second head start, two seconds of silence, a 15 s
// holdoff after a lost copy doubling to 4 minutes, and keyed POSTs off until
// every api server deduplicates.
func TestSilentRouteHedgeDefaults(t *testing.T) {
	settings := DefaultClientStrategySettings()
	if settings.SilentRouteHedgeDelay != time.Second || settings.SilentRouteTimeout != 2*time.Second ||
		settings.SilentRouteCopyHoldoff != 15*time.Second || settings.SilentRouteCopyMaxHoldoff != 4*time.Minute ||
		settings.HedgeKeyedPosts {
		t.Fatalf("head start=%s silence=%s holdoff=%s max holdoff=%s keyed posts=%t", settings.SilentRouteHedgeDelay,
			settings.SilentRouteTimeout, settings.SilentRouteCopyHoldoff, settings.SilentRouteCopyMaxHoldoff, settings.HedgeKeyedPosts)
	}
}

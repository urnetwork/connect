package connect

// net_http_silent_route.go -- the silent-route hedge
// (ClientStrategySettings.SilentRouteHedgeDelay).
//
// A request goes straight to the pooled socket of a route with delivery
// evidence (serialEvalWithAttemptContext, parallelEvalWithRouteHedge). When
// that socket went silent at rest -- a black-holed path, a rebound NAT, a
// flow a censor froze, a device that slept -- the request is written into it
// and waits for the HTTP/2 health check to close it, 10 to 15 s after the
// socket's last frame (Http2SendPingTimeout, Http2PingTimeout); on an alt
// route, which has no health check, it waits out its deadline.
//
// A request that is safe to send again (httpRequestHedgeable) -- a GET, or a
// POST that carries an idempotency key to a server that says it runs each key
// once (idempotentApiServers) -- still goes out at once on its preferred
// route. When that route has been silent (watchSilentRoute) and the request
// has no answer at the head start (SilentRouteHedgeDelay), one copy goes out
// on the next route, if the socket the request went to stayed silent through the head
// start (silentRouteWatch.silent). The first answer wins and the other
// attempt is canceled and joined. A copy that fails while the preferred
// attempt is out gives way to the next route, so the request is out on two
// routes at most; once the preferred attempt fails, or the caller ends the
// request, no copy starts, and the request goes on as before. A GET's round
// then tries again the routes whose copy failed: under a darkness that took
// every path at rest, the copy was written into the next route's dark socket
// too, and that route's next request, on a fresh socket, answers as it would
// have without the copy. (The serial path leaves a route its copy went to
// for the round's hello race, which finds a fresh socket as fast.) A copy
// never goes to a last-resort route (alt whodis), which only a race starts.
//
// A contract request that carries its request id is safe to send again to such
// a server too, and is watched on every route (net_http_contract_copy.go).
//
// Any other POST without a key is never copied, since a copy could run it
// twice: it goes out as before, as does a POST with a key, or a contract
// request with its id, to a server that does not say it runs each key once,
// such as an operator's that ignores the key. A deduplicating server answers a
// copy of a keyed POST that arrives while another copy of its key runs with 409
// idempotency_in_progress
// (httpIdempotencyInProgress) once it stops waiting for that copy. While the
// other attempt is out, that answer is no answer: the server holds the key
// for the other attempt, and answers it. From a copy, no further copy goes
// out and the preferred attempt's answer is waited for; from the preferred
// attempt, whose request reached the server after its copy's, the copy's
// answer is, and the in-progress answer stands only if the copy gets none.
// Every other answer wins as it comes, as does an in-progress answer once
// nothing else is out, and a copy's other 409s: a handler's own conflict, and
// the record's final codes idempotency_answer_not_retained (it ran, and its
// answer was too large to keep) and idempotency_outcome_unknown (a holder
// ended without an answer, and the key never runs again). That is how an
// operation's client reads them too: in progress is retried with the same
// key, and the other two end the operation.
//
// A copy's non-final answer -- a 503 (idempotency_unavailable, the record's
// store down), a 429, another 5xx -- also wins over a preferred attempt that
// is still out, as an unhedged attempt's would: the server answered, and its
// answer carries what the caller acts on (Retry-After, the operation's retry
// with its key, a rate limit's wait). Holding it for the preferred attempt,
// whose route went silent and may be dark, would make the caller wait up to
// the request's deadline for an answer it already has, which is the wait the
// hedge exists to end. Only the in-progress answer says that another
// attempt's answer is on its way.
//
// A copy is spent on a route that was slow rather than dark when the route's
// own answer beats it. After such a loss the route is not watched for
// SilentRouteCopyHoldoff, doubled for every further loss in a row up to
// SilentRouteCopyMaxHoldoff, and a copy that wins ends the holdoff
// (noteSilentRouteCopies). One slow moment counts once, however many copies
// lost in it, and a holdoff over for as long again with no loss starts the
// count over. The holdoff ends on either clock, so a device's sleep ends it,
// and with the route's sockets on a network change (clientDialer.Close). That
// bounds what a slow server costs in copies (CODESTYLE.md, "Load and
// recovery"): a server slow for everyone is copied about once per holdoff by
// each client, not on every request.
//
// Over tcp, each pooled socket stamps when it last received data, on the
// monotonic and the wall clock (clientHttpPoolConn.Read). A request on a
// route whose pool holds a socket silent for SilentRouteTimeout is watched,
// and the head start looks at the socket net/http gave the request (GotConn,
// below its tls layer): a copy goes out when that socket had been silent and
// has received nothing since. Before the request is given a socket (it
// dials), any socket that was silent and still is stands for the route. The
// stamps are compared at the head start, not aged, so a clock set back
// cannot hide a receive.
//
// A socket that received within SilentRouteTimeout before the request is
// trusted and the request is not watched, so a socket that went dark less
// than SilentRouteTimeout after its last receive -- such as the answer just
// before the path went dark -- still costs a request written into it the
// health check's wait. That window is the price of not watching the calls of
// a burst on a socket that just answered.
//
// An alt route's QUIC sockets stamp nothing. Stamping alt h3 would take a
// wrapper on its UDP socket, which costs QUIC its batched and ECN reads
// (quic_dial_race.go), or a per-packet tracer on every alt api connection.
// Alt is taken as unknown instead, and silent while it holds a connection.
// That costs nothing unless the request misses its head start, and a stamp
// would say the same of an idle alt connection: alt sends no keep-alives
// (newAltHttpClient), so an idle connection receives nothing. Through the
// head start, quic-go's own count of the packets each connection processed
// (quic.Conn.ConnectionStats) shows the route: any packet, an answer or the
// acknowledgment of the request, shows that the path delivers, as does a
// connection made since, and the copy goes out only when neither happened. A
// dark alt connection needs the hedge most, since with no health check, and
// an idle timer that the request's own packets restart, the request waits out
// its deadline.
//
// The hedge reads no write report: a written request is copied as an
// unwritten one is. Alt reports its writes (altQuicBoundedTransport) as tcp
// does, so the GET hedge keeps a written alt GET on its route and this hedge
// copies it when its route went silent, as it does a written tcp GET.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	quic "github.com/urnetwork/quic-go"
)

// The idempotency key headers the api servers deduplicate a POST on: the
// URnetwork clients' own, and the IETF draft's, which the servers also
// accept.
const (
	urIdempotencyKeyHeader       = "X-UR-Idempotency-Key"
	standardIdempotencyKeyHeader = "Idempotency-Key"
)

// The JSON code of the 409 a deduplicating server answers a keyed request
// while another copy of its key runs (the server's router/idempotency.go).
const idempotencyInProgressCode = "idempotency_in_progress"

// Whether another route may send a request that an attempt may already have
// written, so the silent-route hedge may copy it: a GET or HEAD, which the api
// serves without side effects, or, where the server runs each key once
// (`runsKeysOnce`, idempotentApiServers), a POST that carries an idempotency
// key or a contract request that carries its request id
// (net_http_contract_copy.go). Any other request, such as a POST without a key,
// is applied as often as it arrives.
func httpRequestHedgeable(request *http.Request, runsKeysOnce bool) bool {
	switch request.Method {
	case "", http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		return runsKeysOnce && (isIdentifiedControlPost(request.Context()) ||
			request.Header.Get(urIdempotencyKeyHeader) != "" ||
			request.Header.Get(standardIdempotencyKeyHeader) != "")
	default:
		return false
	}
}

// Whether a selected result is a deduplicating server's in-progress answer:
// 409 with the JSON code idempotencyInProgressCode. Its body was read
// (evalResult.Selected). A 409 with any other body is an answer: a handler's
// own conflict, and the record's final idempotency_answer_not_retained and
// idempotency_outcome_unknown.
func httpIdempotencyInProgress(result *evalResult) bool {
	if result.err != nil || result.response == nil || result.response.StatusCode != http.StatusConflict {
		return false
	}
	var refusal struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(result.bodyBytes, &refusal) == nil && refusal.Code == idempotencyInProgressCode
}

// What an attempt saw of its route's silence as it started, by which the
// head start judges whether the route stayed silent (silent). Nil for an
// attempt on a route that was not silent, which runs unhedged. Safe for the
// attempt's trace to write while the head start reads.
type silentRouteWatch struct {
	// a route over tcp: the pooled sockets that were silent as the attempt
	// started, with their stamps then, and the socket net/http gave the
	// attempt's request (trace), nil until it gives one
	silentConnStamps []clientHttpPoolConnStamp
	conn             atomic.Pointer[clientHttpPoolConn]
	// Of an identified control POST, whose route is watched whatever it
	// received before (watchControlRoute): the stamps of the socket that
	// net/http gave the request, read as it was given, nil until then.
	anySocket bool
	connStamp atomic.Pointer[clientHttpPoolConnStamp]
	// an alt route: its transport, and the packets each of its live
	// connections had received as the attempt started
	altTransport    *altQuicBoundedTransport
	altPacketCounts []altQuicPacketCount
}

// The watch of an attempt about to start on dialer, or nil when the dialer's
// route is not silent. A route over tcp is silent when one of its pooled
// sockets has received nothing for SilentRouteTimeout, on the monotonic or
// the wall clock (clientHttpPool.silentConnStamps). An alt route is unknown,
// and silent while its transport holds a live connection. A dialer with no
// client yet, or no socket or connection in its pool, is not silent: its
// attempt dials, and a dial that stalls is bounded as before, by the GET
// hedge's head start or the attempt's share of the deadline. Neither is a
// route held off after its copies lost (noteSilentRouteCopies). This spares
// such a route the hedge's timer, and a POST its goroutines.
func (self *ClientStrategy) watchSilentRoute(dialer *clientDialer) *silentRouteWatch {
	httpPool, httpClient, copyHold := func() (*clientHttpPool, *http.Client, silentRouteCopyHold) {
		dialer.mutex.Lock()
		defer dialer.mutex.Unlock()
		return dialer.httpPool, dialer.httpClient, dialer.silentCopyHold
	}()
	if httpPool == nil || httpClient == nil || copyHold.heldAt(httpPoolClock()) {
		return nil
	}
	if altTransport, ok := httpClient.Transport.(*altQuicBoundedTransport); ok {
		altPacketCounts := altTransport.packetCounts()
		if len(altPacketCounts) == 0 {
			return nil
		}
		return &silentRouteWatch{altTransport: altTransport, altPacketCounts: altPacketCounts}
	}
	monotonic, wall := httpPoolClock()
	silentConnStamps := httpPool.silentConnStamps(monotonic, wall, self.settings.SilentRouteTimeout)
	if len(silentConnStamps) == 0 {
		return nil
	}
	return &silentRouteWatch{silentConnStamps: silentConnStamps}
}

// The watch of an attempt of an identified control POST about to start on
// dialer (net_http_contract_copy.go), nil when the dialer is held off after its
// copies lost, or is an alt route that has no client yet. The route counts as
// silent until the socket that the request is given receives something: what it
// received before says nothing about this request, and a socket still being
// dialed has none.
func (self *ClientStrategy) watchControlRoute(dialer *clientDialer) *silentRouteWatch {
	httpClient, copyHold := func() (*http.Client, silentRouteCopyHold) {
		dialer.mutex.Lock()
		defer dialer.mutex.Unlock()
		return dialer.httpClient, dialer.silentCopyHold
	}()
	if httpClient == nil && dialer.httpClientFactory != nil || copyHold.heldAt(httpPoolClock()) {
		return nil
	}
	watch := &silentRouteWatch{anySocket: true}
	if httpClient != nil {
		if altTransport, ok := httpClient.Transport.(*altQuicBoundedTransport); ok {
			watch.altTransport = altTransport
			watch.altPacketCounts = altTransport.packetCounts()
		}
	}
	return watch
}

// The attempt's context, traced so that the watch learns the pooled socket
// net/http gives the request, below its tls layer, as
// verifiedHttpOperation.begin reads it. A later socket, such as an HTTP/2
// retry's, replaces it, and a connection that is not a pooled socket leaves
// none. An alt route's watch needs no trace.
func (self *silentRouteWatch) trace(ctx context.Context) context.Context {
	if self.altTransport != nil {
		return ctx
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			conn := clientHttpPoolConnOf(info.Conn)
			if self.anySocket && conn != nil {
				stamp := conn.stamp()
				self.connStamp.Store(&stamp)
			}
			self.conn.Store(conn)
		},
	})
}

// Whether the route has stayed silent since the attempt started. Over tcp,
// the socket the request was given had been silent and has received nothing
// since; before the request is given one, a socket of the pool that had been
// silent has received nothing since. A socket that was not silent then, or
// that connected since, shows the path delivers. Over alt, no connection the
// transport held then has processed a packet since, and none has connected
// since.
func (self *silentRouteWatch) silent() bool {
	if self.anySocket && self.altTransport == nil {
		connStamp := self.connStamp.Load()
		return connStamp == nil || !connStamp.receivedSince()
	}
	if self.altTransport == nil {
		conn := self.conn.Load()
		for _, stamp := range self.silentConnStamps {
			if (conn == nil || stamp.conn == conn) && !stamp.receivedSince() {
				return true
			}
		}
		return false
	}
	for _, count := range self.altTransport.packetCounts() {
		started := false
		for _, startCount := range self.altPacketCounts {
			if startCount.conn == count.conn {
				started = true
				if startCount.packetsReceived != count.packetsReceived {
					return false
				}
			}
		}
		if !started {
			// a handshake answered since
			return false
		}
	}
	return true
}

// A route's holdoff from the silent-route hedge after its copies lost to its
// own answer (noteSilentRouteCopies): the losses counted in a row, and the
// length and the end of the last holdoff, on the monotonic and the wall clock
// of httpPoolClock (an end of zero for none). Its dialer's mutex guards it.
type silentRouteCopyHold struct {
	lossCount    int
	holdoff      time.Duration
	endMonotonic time.Duration
	endWall      int64
}

// Whether the holdoff runs at the reading (monotonic, wall) of httpPoolClock:
// until either clock reaches its end. The monotonic clock misses a device's
// sleep on some platforms, so a holdoff from before a sleep ends with the
// sleep on the wall clock; one that the wall clock was set back across ends
// on the monotonic.
func (self silentRouteCopyHold) heldAt(monotonic time.Duration, wall int64) bool {
	return self.endWall != 0 && monotonic < self.endMonotonic && wall < self.endWall
}

// Accounts a request on dialer whose silent-route copies went out. A copy's
// answer won, so the route had gone dark: its holdoff ends. Or the route's
// own answer won, so the copies were spent on a route that was only slow: it
// is not watched for SilentRouteCopyHoldoff (watchSilentRoute), doubled for
// each loss in a row up to SilentRouteCopyMaxHoldoff. At most one loss counts
// per holdoff: the losses of copies that went out together, before the
// holdoff began, are one slow moment. A loss counts in a row only if it comes
// before the last holdoff has been over for as long again; after such a
// stretch with no loss, the route was healthy, and the count starts over.
func (self *ClientStrategy) noteSilentRouteCopies(dialer *clientDialer, copyWon bool) {
	holdoff := self.settings.SilentRouteCopyHoldoff
	maxHoldoff := self.settings.SilentRouteCopyMaxHoldoff
	monotonic, wall := httpPoolClock()
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	hold := &dialer.silentCopyHold
	if copyWon || holdoff <= 0 {
		*hold = silentRouteCopyHold{}
		return
	}
	if hold.heldAt(monotonic, wall) {
		// a copy that went out before this holdoff began
		return
	}
	if hold.endWall != 0 && (hold.endMonotonic+hold.holdoff <= monotonic || hold.endWall+int64(hold.holdoff) <= wall) {
		// healthy since the last holdoff ended
		hold.lossCount = 0
	}
	hold.lossCount += 1
	for i := 1; i < hold.lossCount && holdoff < maxHoldoff; i += 1 {
		holdoff = min(2*holdoff, maxHoldoff)
	}
	hold.holdoff = holdoff
	hold.endMonotonic = monotonic + holdoff
	hold.endWall = wall + int64(holdoff)
}

// One live connection of an alt transport, and the packets it had processed.
type altQuicPacketCount struct {
	conn            *quic.Conn
	packetsReceived uint64
}

// The packets each live connection of the transport has processed so far,
// none when it holds no live connection. quic-go counts every packet it
// decrypts (ConnectionStats), whether it carries an answer or only
// acknowledges what this end sent.
func (self *altQuicBoundedTransport) packetCounts() []altQuicPacketCount {
	conns := func() []*quic.Conn {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		conns := []*quic.Conn{}
		for _, entry := range self.connections {
			if entry != nil {
				conns = append(conns, entry.conn)
			}
		}
		return conns
	}()
	counts := []altQuicPacketCount{}
	for _, conn := range conns {
		if conn.Context().Err() == nil {
			counts = append(counts, altQuicPacketCount{conn: conn, packetsReceived: conn.ConnectionStats().PacketsReceived})
		}
	}
	return counts
}

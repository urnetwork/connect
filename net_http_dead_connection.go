package connect

// A GET whose pooled connection died dials its route again at once.
//
// A pooled connection can be dead before anything shows it: its other end went,
// a NAT forgot it, or the device slept, and the reset arrives as the next
// request is written. net/http does not send a request again that it wrote to
// an HTTP/2 connection. The route then counted as tried for the round, although
// a new connection on it answered at once. Where no other route answered, the
// GET kept waiting: for the pause between rounds, random up to ReconnectTimeout,
// or, while other routes gave no answer at all, until its own timeout.
//
// The failure says nothing of the route, only that the connection was dead. So
// the route goes back among the round's untried ones, first in line, and takes
// the place that the attempt left. Once a request, whatever fails after it, and
// within the request's timeout, place, slot and copies' bounds.
//
// The GETs of one dead connection share their new ones: HttpMaxConnsPerHost
// dials at once, and none after one of them failed (redialDeadConn). Then each
// waits out the pause, as after any other failure.
//
// Only an attempt whose own connection died counts (died): not a dial that
// failed, not a stream reset on a connection that lives, and not an attempt that
// was canceled or timed out. A POST goes again at once after its hello already
// (serialEvalWithAttemptContext). An alt route reports no connection
// (altQuicBoundedTransport), so its GETs keep the pause.

import (
	"context"
	"net"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
)

// The connection net/http gave one GET attempt, the last one when it sent the
// request again itself.
type httpAttemptConn struct {
	conn     atomic.Pointer[clientHttpPoolConn]
	reused   atomic.Bool
	answered atomic.Bool
}

// ctx for the attempt, traced so that it learns its connection.
func (self *httpAttemptConn) trace(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			self.conn.Store(clientHttpPoolConnOf(info.Conn))
			self.reused.Store(info.Reused)
		},
		GotFirstResponseByte: func() { self.answered.Store(true) },
	})
}

// The attempt's connection when the attempt, which returned err, failed because
// that connection, a reused one, was dead, before any byte of an answer; else
// nil. net/http takes such a connection out of its pool before it fails the
// requests on it, so the next attempt cannot be given it again.
func (self *httpAttemptConn) died(err error) *clientHttpPoolConn {
	if err == nil || !self.reused.Load() || self.answered.Load() {
		return nil
	}
	conn := self.conn.Load()
	// the health check fails the requests just before it closes the socket, and
	// net/http has no type for its error
	if conn != nil && (conn.ended.Load() || strings.Contains(err.Error(), "http2: client connection lost")) {
		return conn
	}
	return nil
}

type deadConnContextKey struct{}

// ctx for the attempt that goes again at once because conn was dead.
func withDeadConn(ctx context.Context, conn *clientHttpPoolConn) context.Context {
	return context.WithValue(ctx, deadConnContextKey{}, conn)
}

// dialTlsContext, except that an attempt that goes again at once (withDeadConn)
// gets the error of the first such dial that failed for its dead connection in
// place of a dial of its own.
func redialDeadConn(dialTlsContext DialTlsContextFunction) DialTlsContextFunction {
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		deadConn, _ := ctx.Value(deadConnContextKey{}).(*clientHttpPoolConn)
		if deadConn == nil {
			return dialTlsContext(ctx, network, address)
		}
		if err := deadConn.redialErr.Load(); err != nil {
			return nil, *err
		}
		conn, err := dialTlsContext(ctx, network, address)
		if err != nil && ctx.Err() == nil {
			deadConn.redialErr.CompareAndSwap(nil, &err)
		}
		return conn, err
	}
}

// The pooled socket below conn, a connection net/http gave a request, or nil
// when it is not one.
func clientHttpPoolConnOf(conn net.Conn) *clientHttpPoolConn {
	if secure, ok := conn.(interface{ NetConn() net.Conn }); ok {
		conn = secure.NetConn()
	}
	owned, _ := conn.(*clientHttpPoolConn)
	return owned
}

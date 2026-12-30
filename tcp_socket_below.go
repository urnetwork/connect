package connect

import (
	"net"
)

// The system's TCP connection that conn writes to, below everything a dial of
// this package or a server puts on one, or nil when there is none: a stream over
// QUIC, or a connection of a userspace network. The pooled connections of api
// requests carry no transport and are not among them.
func tcpConnBelow(conn net.Conn) *net.TCPConn {
	for conn != nil {
		switch above := conn.(type) {
		case *net.TCPConn:
			return above
		case *FramedMessageConn:
			conn = above.Conn
		case *WebSocketWriteBatchConn:
			conn = above.conn
		case *httpUpgradeConn:
			conn = above.Conn
		case *httpUpgradeCloseConn:
			conn = above.Conn
		case *moveDialConn:
			conn = above.Conn
		case *ResilientTlsConn:
			conn = above.conn
		case *extenderBudgetConn:
			conn = above.Conn
		case *bufferedConn:
			conn = above.Conn
		case *vlessConn:
			conn = above.Conn
		case *vlessBufferedConn:
			conn = above.Conn
		case *vlessRecordConn:
			conn = above.Conn
		case *vlessVisionConn:
			conn = above.tlsConn
		case *vlessWebSocketConn:
			conn = above.wsConn.NetConn()
		case *proxiedConn:
			conn = above.forwardConn
		case interface{ NetConn() net.Conn }:
			// tls connections, and a server's own
			conn = above.NetConn()
		default:
			return nil
		}
	}
	return nil
}

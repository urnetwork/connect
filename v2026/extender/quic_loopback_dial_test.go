package extender

import (
	"context"
	"crypto/tls"
	"net"

	"github.com/urnetwork/quic-go/v2026"
)

// Dials a QUIC server of the test on loopback from a socket of the server's own
// address, which closes with the connection.
//
// quic.DialAddr opens a socket on every address of both families. macOS gives
// such a socket a port that another program already holds on 127.0.0.1, and the
// server's answers then go to that program: about one dial in 130 timed out on
// a machine with many loopback sockets open.
func dialLoopbackQuic(ctx context.Context, address string, tlsConfig *tls.Config, config *quic.Config) (*quic.Conn, error) {
	serverAddress, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return nil, err
	}
	packetConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: serverAddress.IP})
	if err != nil {
		return nil, err
	}
	conn, err := quic.Dial(ctx, packetConn, serverAddress, tlsConfig, config)
	if err != nil {
		packetConn.Close()
		return nil, err
	}
	context.AfterFunc(conn.Context(), func() { packetConn.Close() })
	return conn, nil
}

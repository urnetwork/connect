// The buffers of a transport's own TCP sockets, set on the socket itself so
// that a transport queues alike on every system, whatever each system's
// automatic sizing would do.
//
// A transport's dial carries its settings in its context, and the dialer
// applies them to each socket the dial opens, before the socket connects
// (tcpSocketBufferDialer): the platform's, an extender's, a proxy's, a VLESS
// server's, and each socket of a race or a redial alike. A host-supplied dial
// opens its sockets itself, so they are set once it returns them
// (ConnectSettings.DialContext). The sockets a strategy opens for anything else,
// its api requests and the lookups a transport's dial waits for among them,
// keep the system's sizes.
//
// The accepting end sets each connection it accepts (Listen, Listener). A listener
// does not pass every size on: a Go listener is a multipath TCP socket on Linux,
// and an ordinary connection it accepts there does not have the listener's
// UnsentByteCount.
package connect

import (
	"context"
	"math"
	"net"
	"strings"
	"syscall"
)

// The buffers of one transport's TCP sockets. Zero, and so the zero value,
// leaves a size to the system. The sizes are requests: a system that adjusts or
// refuses one keeps the connection.
type TcpSocketBufferSettings struct {
	// How much a socket holds of what it has not sent yet: with half as much
	// unsent, an h1 writer takes no further message (TcpSocketRoom), and with
	// all of it any write waits on Linux and Android. What is sent and not yet
	// acknowledged does not count, so it does not bound the speed of a long
	// path, and the system's automatic send size goes on. A known gap: Windows
	// has no such option, and there this does nothing until a wait of our own
	// has been measured on it.
	UnsentByteCount ByteCount
	// The socket's send buffer: what it holds unsent and unacknowledged
	// together. Turns the system's automatic size off, and so bounds a
	// connection's speed to one buffer each round trip.
	SendByteCount ByteCount
	// The socket's receive buffer, which turns the system's automatic size off
	// and bounds the speed as SendByteCount does. Applied before a socket
	// connects or listens and never later, since some kernels then keep the
	// window of the handshake.
	ReceiveByteCount ByteCount
}

// Whether any size is set.
func (self TcpSocketBufferSettings) enabled() bool {
	return 0 < self.UnsentByteCount || 0 < self.SendByteCount || 0 < self.ReceiveByteCount
}

// Applies the unsent and send sizes to a connected TCP socket, a dialed or an
// accepted one, also below a tls connection. A connection that is not over the
// system's own TCP socket is left as it is.
func (self TcpSocketBufferSettings) Apply(conn net.Conn) {
	if !self.enabled() {
		return
	}
	for range tcpSocketBufferMaxConnDepth {
		switch socket := conn.(type) {
		case *net.TCPConn:
			if raw, err := socket.SyscallConn(); err == nil {
				self.applyRaw(raw, false)
			}
			return
		case interface{ NetConn() net.Conn }:
			conn = socket.NetConn()
		default:
			return
		}
	}
}

// How many connections Apply looks through for the socket: tls over a wrapped
// connection over a wrapped socket, and one to spare.
const tcpSocketBufferMaxConnDepth = 4

// Opens a TCP listener whose connections take the settings, the receive size
// among them, which the listener passes on. Without any size set this is
// listenConfig.Listen.
func (self TcpSocketBufferSettings) Listen(
	ctx context.Context,
	listenConfig net.ListenConfig,
	network string,
	address string,
) (net.Listener, error) {
	if !self.enabled() {
		return listenConfig.Listen(ctx, network, address)
	}
	previous := listenConfig.Control
	listenConfig.Control = func(network string, address string, raw syscall.RawConn) error {
		if previous != nil {
			if err := previous(network, address, raw); err != nil {
				return err
			}
		}
		self.applyRaw(raw, true)
		return nil
	}
	listener, err := listenConfig.Listen(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return self.Listener(listener), nil
}

// The listener with the unsent and send sizes set on each connection it
// accepts, for a listener that is open already. Without any size set, or
// without a listener, this is what it was given.
func (self TcpSocketBufferSettings) Listener(listener net.Listener) net.Listener {
	if listener == nil || !self.enabled() {
		return listener
	}
	return &tcpSocketBufferListener{Listener: listener, settings: self}
}

// Sets each connection it accepts.
type tcpSocketBufferListener struct {
	net.Listener
	settings TcpSocketBufferSettings
}

func (self *tcpSocketBufferListener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err == nil {
		self.settings.Apply(conn)
	}
	return conn, err
}

// Best effort: what the system refuses keeps the system's own size.
func (self TcpSocketBufferSettings) applyRaw(raw syscall.RawConn, connecting bool) {
	_ = raw.Control(func(fd uintptr) {
		if 0 < self.UnsentByteCount {
			setSocketUnsentByteCount(fd, socketOptionByteCount(self.UnsentByteCount))
		}
		if 0 < self.SendByteCount {
			setSocketBufferByteCounts(fd, true, false, socketOptionByteCount(self.SendByteCount))
		}
		if connecting && 0 < self.ReceiveByteCount {
			setSocketBufferByteCounts(fd, false, true, socketOptionByteCount(self.ReceiveByteCount))
		}
	})
}

// A socket option is a 32 bit signed integer on every system.
func socketOptionByteCount(byteCount ByteCount) int {
	return int(min(byteCount, math.MaxInt32))
}

// Carries the TcpSocketBufferSettings of a transport's dial.
type tcpSocketBufferContextKey struct{}

// The sockets of the dials made with the returned context take settings, in
// place of any ctx already carries.
func withTcpSocketBuffer(ctx context.Context, settings TcpSocketBufferSettings) context.Context {
	if tcpSocketBufferFromContext(ctx) == settings {
		return ctx
	}
	return context.WithValue(ctx, tcpSocketBufferContextKey{}, settings)
}

// The settings ctx carries, or the zero value, which leaves every size to the
// system.
func tcpSocketBufferFromContext(ctx context.Context) TcpSocketBufferSettings {
	settings, _ := ctx.Value(tcpSocketBufferContextKey{}).(TcpSocketBufferSettings)
	return settings
}

// Applies the settings a dial's context carries to each TCP socket the dialer
// opens, after the dialer's own controls. Never fails a dial.
func tcpSocketBufferDialer(dialer *net.Dialer) *net.Dialer {
	previous := dialer.ControlContext
	dialer.ControlContext = func(ctx context.Context, network string, address string, raw syscall.RawConn) error {
		if previous != nil {
			if err := previous(ctx, network, address, raw); err != nil {
				return err
			}
		}
		if settings := tcpSocketBufferFromContext(ctx); settings.enabled() && strings.HasPrefix(network, "tcp") {
			settings.applyRaw(raw, true)
		}
		return nil
	}
	return dialer
}

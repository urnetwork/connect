// The room in the socket of an H1 connection. A writer that takes a message
// before the socket can hold it ties the message to that connection for as long
// as the line needs. So the writer first waits for room and takes the message
// only then: until it does, a more urgent message can still go first.
package connect

import (
	"context"
	"net"
	"syscall"
	"time"
)

// TcpSocketRoom tells when a TCP socket holds less than half of UnsentByteCount of
// what it has not sent yet. It is for the one writer of the connection: the room it
// found is there until that writer writes. A nil TcpSocketRoom always has room.
type TcpSocketRoom struct {
	conn net.Conn
	raw  syscall.RawConn
	// what the last question found, and the question as raw takes it, kept so
	// that asking allocates nothing
	found   bool
	ask     func(fd uintptr) bool
	askOnce func(fd uintptr)
}

// The room in the socket below conn, which takes the UnsentByteCount: nil, which
// always has room, without one, on a system that has none, and for a connection
// that is not over the system's own TCP socket.
func (self TcpSocketBufferSettings) Room(conn net.Conn) *TcpSocketRoom {
	if !socketTakesUnsentByteCount || self.UnsentByteCount <= 0 {
		return nil
	}
	tcpConn := tcpConnBelow(conn)
	if tcpConn == nil {
		return nil
	}
	raw, err := tcpConn.SyscallConn()
	if err != nil {
		return nil
	}
	TcpSocketBufferSettings{UnsentByteCount: self.UnsentByteCount}.applyRaw(raw, false)
	room := &TcpSocketRoom{conn: tcpConn, raw: raw}
	room.ask = func(fd uintptr) bool {
		room.found = socketWritable(fd)
		return room.found
	}
	room.askOnce = func(fd uintptr) { room.ask(fd) }
	return room
}

// Waits until the socket has room. Returns false when it has none for maxWait,
// or ctx ended. A socket that failed has room: the write reports the failure.
//
// A wait leaves its own deadline on the connection, so each write sets one. It
// also holds back whatever else writes to the connection, as a write under way
// does: the answer to a websocket ping or close, and a tls notice. Our own
// connections send no such ping, and one that is closing ends ctx first.
func (self *TcpSocketRoom) Wait(ctx context.Context, maxWait time.Duration) bool {
	if self == nil {
		return true
	}
	if err := self.raw.Control(self.askOnce); err != nil {
		return false
	}
	return self.found || self.waitForRoom(ctx, maxWait)
}

func (self *TcpSocketRoom) waitForRoom(ctx context.Context, maxWait time.Duration) bool {
	if err := self.conn.SetWriteDeadline(time.Now().Add(maxWait)); err != nil {
		return false
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		self.conn.SetWriteDeadline(time.Unix(1, 0))
	})
	err := self.raw.Write(self.ask)
	if !stop() {
		// it would otherwise end the caller's next write, such as the reason of
		// a close
		<-interrupted
	}
	return err == nil
}

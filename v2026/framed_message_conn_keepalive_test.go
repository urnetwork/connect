// A framed connection that only keeps alive holds no writer scratch. The
// writer took its 16 KiB scratch at its first write, and an idle connection's
// first write is its keepalive, a zero-length message whose frame is the 4-byte
// length prefix (and the delay header, when negotiated). So every idle device
// rpc session held 16 KiB from its first keepalive, 5 s after it was accepted,
// for frames of at most 16 bytes.
package connect

import (
	"bytes"
	"net"
	"runtime"
	"testing"

	"github.com/gorilla/websocket"
)

// A connection that keeps nothing it is sent: it counts the writes and keeps
// the last write's bytes, up to a header-only frame, so a framed connection's
// held heap is its own.
type framedKeepaliveTestConn struct {
	net.Conn
	writes    int
	last      [32]byte
	lastBytes int
}

func (self *framedKeepaliveTestConn) Write(p []byte) (int, error) {
	self.writes++
	self.lastBytes = len(p)
	copy(self.last[:], p)
	return len(p), nil
}

// The live heap after two collections.
func framedKeepaliveTestHeapByteCount() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// Connections that have only written keepalives, in each of the ways a
// keepalive is written (the transport's empty message, the device rpc mux's
// nil one, and a batch of one), hold no writer scratch: each connection's whole
// heap stays under the scratch's 16 KiB, and every keepalive is still one
// physical write of its header-only frame. The live heap is the process's, so
// the test runs in a fresh one (allocationsInFreshProcess).
func TestFramedMessageConnKeepalivesHoldNoWriterScratch(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const scratchByteCount = 16 * 1024
	const connCount = 8
	for _, variant := range []struct {
		name     string
		protocol string
		delay    bool
		// the frame's length prefix
		prefix []byte
	}{
		{name: "framer", protocol: H1FramerProtocol, prefix: []byte{0, 0, 0, 0}},
		{name: "framerxl", protocol: H1FramerXlProtocol, prefix: []byte{0, 0, 0, 0}},
		{name: "framer-delay", protocol: H1FramerProtocol, delay: true, prefix: []byte{0, transportDelayHeaderByteCount, 0, 0}},
	} {
		t.Run(variant.name, func(t *testing.T) {
			frameByteCount := len(variant.prefix)
			if variant.delay {
				frameByteCount += transportDelayHeaderByteCount
			}
			keepalives := []func(*FramedMessageConn) error{
				func(conn *FramedMessageConn) error {
					return conn.WriteMessage(websocket.BinaryMessage, make([]byte, 0))
				},
				func(conn *FramedMessageConn) error { return conn.WriteMessage(websocket.BinaryMessage, nil) },
				func(conn *FramedMessageConn) error { return conn.WriteMessages([][]byte{nil}) },
			}

			before := framedKeepaliveTestHeapByteCount()
			raws := make([]*framedKeepaliveTestConn, connCount)
			conns := make([]*FramedMessageConn, connCount)
			statses := make([]*H1PlusStats, connCount)
			for i := range conns {
				raws[i] = &framedKeepaliveTestConn{}
				statses[i] = &H1PlusStats{}
				conn, err := NewFramedMessageConn(raws[i], variant.protocol, 1024, statses[i])
				if err != nil {
					t.Fatal(err)
				}
				if variant.delay {
					if _, ok := conn.enableTransportDelay(newTransportDelay(nil, NewId(), TransportTypeH1, nil)); !ok {
						t.Fatal("the delay header was not enabled")
					}
				}
				conns[i] = conn
				for j, keepalive := range keepalives {
					if err := keepalive(conn); err != nil {
						t.Fatal(err)
					}
					raw := raws[i]
					if raw.writes != j+1 || raw.lastBytes != frameByteCount || !bytes.Equal(raw.last[:len(variant.prefix)], variant.prefix) {
						t.Fatalf("keepalive %d is not one write of its header-only frame: writes=%d bytes=%d prefix=%x", j, raw.writes, raw.lastBytes, raw.last[:len(variant.prefix)])
					}
				}
			}
			held := framedKeepaliveTestHeapByteCount() - before

			for i, conn := range conns {
				if conn.storage != nil {
					t.Errorf("connection %d took %d B of writer scratch for keepalives alone", i, len(conn.storage))
				}
				if got := statses[i].Snapshot(); got.Writes != uint64(len(keepalives)) || got.Flushes != uint64(len(keepalives)) || got.Messages != uint64(len(keepalives)) || got.Bytes != 0 || got.WriteErrors != 0 {
					t.Errorf("connection %d keepalive accounting: %+v", i, got)
				}
			}
			t.Logf("%d connections that only kept alive hold %d B, %d B each", connCount, held, held/connCount)
			if connCount*scratchByteCount <= held {
				t.Errorf("%d connections that only kept alive hold %d B, %d B each, at least the writer's %d B scratch each", connCount, held, held/connCount, scratchByteCount)
			}
			runtime.KeepAlive(raws)
			runtime.KeepAlive(conns)
			runtime.KeepAlive(statses)
		})
	}
}

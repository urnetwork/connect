package connect

// What a closed DoH connection is counted for: the part of its socket
// (dohClosedConnByteCount), for as long as the tun's stack holds it
// (TunTcpConn.AfterRelease). The stack of these tests runs on a clock of their
// own, so its timers end at the step that reaches them, and the count can be
// compared with the stack's sockets after each.

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/faketime"
)

// Connections of one cache through a tun whose tunnel stalls, and the cache's
// memory target.
type testDohCountedConns struct {
	peer         *testDohSilentPeer
	clock        *faketime.ManualClock
	memoryTarget *MemoryTarget
	conns        []net.Conn
}

// Opens count connections as the cache's http client does, up to the end of a
// handshake that had an answer.
func newTestDohCountedConns(t *testing.T, count int) *testDohCountedConns {
	t.Helper()
	clock := faketime.NewManualClock()
	counted := &testDohCountedConns{
		peer:         newTestDohSilentPeerWithClock(t, time.Hour, clock),
		clock:        clock,
		memoryTarget: NewMemoryTarget(mib(4)),
	}
	settings := testDohNetworkChangeSettings(counted.peer.tun.DialContext)
	settings.MemoryTarget = counted.memoryTarget
	cache := NewDohCache(settings)
	t.Cleanup(cache.Close)
	dial := cache.lifecycle.connDialContext(counted.peer.tun.DialContext)
	for range count {
		conn, err := dial(t.Context(), "tcp4", "192.0.2.53:443")
		if err != nil {
			t.Fatal(err)
		}
		dohConnOpened(conn)
		counted.conns = append(counted.conns, conn)
	}
	counted.expect(t, "open", count, 0)
	return counted
}

// The sockets the tun's stack holds.
func (self *testDohCountedConns) socketCount() int {
	stack := self.peer.tun.stack
	return len(stack.RegisteredEndpoints()) + len(stack.CleanupEndpoints())
}

// The count is that of openCount open connections and of closedCount closed
// ones the stack holds.
func (self *testDohCountedConns) expect(t *testing.T, label string, openCount int, closedCount int) {
	t.Helper()
	if socketCount := self.socketCount(); socketCount != openCount+closedCount {
		t.Fatalf("%s: the stack holds %d sockets, expected %d", label, socketCount, openCount+closedCount)
	}
	expected := ByteCount(openCount*dohConnReserveByteCount + closedCount*dohClosedConnByteCount)
	if used := self.memoryTarget.Used(); used != expected {
		t.Fatalf("%s: %d bytes are counted for %d open connections and %d closed ones the stack holds, expected %d", label, used, openCount, closedCount, expected)
	}
}

// Waits until the stack holds count sockets and the count followed: for what a
// packet of the other side ends, which the stack's own workers handle.
func (self *testDohCountedConns) waitClosed(t *testing.T, label string, closedCount int) {
	t.Helper()
	expected := ByteCount(closedCount * dohClosedConnByteCount)
	for deadline := time.Now().Add(testDohResetGuard); self.socketCount() != closedCount || self.memoryTarget.Used() != expected; time.Sleep(time.Millisecond) {
		if deadline.Before(time.Now()) {
			break
		}
	}
	self.expect(t, label, 0, closedCount)
}

// The other side's FIN, which acknowledges fin.
func testDohPeerFin(fin *parsedTcp) []byte {
	packet := orphanRstSynAck(fin, fin.ackNumber)
	path := &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        fin.destinationIp,
		SourcePort:      int(fin.destinationPort),
		DestinationIp:   fin.sourceIp,
		DestinationPort: int(fin.sourcePort),
	}
	tcpHeader := packet[Ipv4HeaderSizeWithoutExtensions:]
	tcpHeader[13] = tcpFlagFin | tcpFlagAck
	binary.BigEndian.PutUint16(tcpHeader[16:18], 0)
	binary.BigEndian.PutUint16(tcpHeader[16:18], ipPathTransportChecksum(path, ipProtocolNumberTcp, tcpHeader))
	return packet
}

// Root cause: the count let go of a connection when it was closed, while the
// tun's stack kept its socket until the other side answered the FIN or the
// retries for it ran out. What the app held between the two was in no count.
// Pinned: at every second until the stack gives up, the count is exactly that
// of the sockets it holds, and no more than that.
func TestDohClosedConnectionsAreCountedUntilTheStackLetsGo(t *testing.T) {
	const connCount = 8
	counted := newTestDohCountedConns(t, connCount)
	for i, conn := range counted.conns {
		conn.Close()
		// a second close of the same connection gives nothing back twice
		conn.Close()
		counted.expect(t, "closed", connCount-1-i, 1+i)
	}
	const step = time.Second
	elapsed := time.Duration(0)
	for ; 0 < counted.socketCount(); elapsed += step {
		if 10*time.Minute < elapsed {
			t.Fatalf("the stack still holds %d sockets after %v", counted.socketCount(), elapsed)
		}
		counted.expect(t, elapsed.String(), 0, counted.socketCount())
		counted.clock.Advance(step)
	}
	if elapsed < 10*time.Second {
		t.Fatalf("the stack gave up after %v, before the count could be compared", elapsed)
	}
	counted.expect(t, "gone", 0, 0)
	t.Logf("the stack gave up on a FIN no one answered within %v", elapsed)
}

// The other side's answer to the FIN starts the socket's last wait, through
// which the stack still holds it, and the count too.
func TestDohClosedConnectionIsCountedThroughTheSocketsLastWait(t *testing.T) {
	counted := newTestDohCountedConns(t, 1)
	counted.conns[0].Close()
	end := counted.peer.firstEnd(t)
	if !end.fin || end.rst {
		t.Fatalf("a connection that answered ended with fin %t rst %t, expected the usual close", end.fin, end.rst)
	}
	fin := testDohPeerFin(end)
	counted.peer.tun.Write(fin)
	MessagePoolReturn(fin)
	counted.expect(t, "answered", 0, 1)
	for elapsed := time.Duration(0); 0 < counted.socketCount(); elapsed += time.Second {
		if 10*time.Minute < elapsed {
			t.Fatalf("the stack still holds the socket after %v", elapsed)
		}
		counted.expect(t, elapsed.String(), 0, 1)
		counted.clock.Advance(time.Second)
	}
	counted.expect(t, "gone", 0, 0)
}

// The other side ends a closed connection with a reset.
func TestDohClosedConnectionIsNotCountedAfterTheOtherSidesReset(t *testing.T) {
	counted := newTestDohCountedConns(t, 1)
	counted.conns[0].Close()
	reset := tcpRstForOrphan(4, counted.peer.firstEnd(t))
	counted.expect(t, "closed", 0, 1)
	counted.peer.tun.Write(reset)
	MessagePoolReturn(reset)
	counted.waitClosed(t, "reset by the other side", 0)
}

// A connection given up before it answered is reset: the stack lets go of it
// at its close, and so does the count.
func TestDohConnectionGivenUpIsNotCountedAfterItsReset(t *testing.T) {
	counted := newTestDohCountedConns(t, 2)
	dohPathConnOf(counted.conns[0]).opened.Store(false)
	counted.conns[0].Close()
	counted.expect(t, "one given up", 1, 0)
	counted.conns[1].Close()
	counted.expect(t, "one closed", 0, 1)
}

// The count ends with the tun, so a tunnel that is set up again starts from
// none.
func TestDohClosedConnectionIsNotCountedAfterItsTunCloses(t *testing.T) {
	counted := newTestDohCountedConns(t, 2)
	for _, conn := range counted.conns {
		conn.Close()
	}
	counted.expect(t, "closed", 0, 2)
	counted.peer.tun.Close()
	if used := counted.memoryTarget.Used(); used != 0 {
		t.Fatalf("%d bytes are still counted after the tun closed", used)
	}
}

// A network change closes every connection at once, just when the answers saved
// before it are worth most: the page asks its new names over new connections.
// The closed ones are counted, but not in the answers' room. Pinned, in a full
// target: new connections take exactly the room the closed ones gave back, and
// no saved answer gives way.
func TestDohClosedConnectionsLeaveTheSavedAnswersTheirRoom(t *testing.T) {
	const connCount = 8
	const answerCount = 120
	counted := newTestDohCountedConns(t, connCount)
	target := counted.memoryTarget
	addressCount := &atomic.Int32{}
	addressCount.Store(2)
	cache := newDohCacheTargetTestCache(t, target, addressCount, func(settings *DohSettings) {
		settings.CacheMaxEntries = 4096
		// three eighths of it stay in any case, the rest gives way
		settings.CacheMaxByteCount = 64 * 1024
	})
	t.Cleanup(cache.Close)
	// stored as a lookup stores them, but with no lookup: one gives its charge
	// back a moment after its answer, and the room is read below
	func() {
		cache.stateLock.Lock()
		defer cache.stateLock.Unlock()
		now := time.Now()
		for index := range answerCount {
			cache.storeLocked(NewDohKey("A", fmt.Sprintf("saved-%03d.example", index)), &DohResult{
				Time: now,
				AddrExpirations: map[netip.Addr]time.Time{
					netip.AddrFrom4([4]byte{198, 18, 0, byte(index)}): now.Add(time.Hour),
					netip.AddrFrom4([4]byte{198, 18, 1, byte(index)}): now.Add(time.Hour),
				},
			}, now)
		}
	}()
	savedCount, savedByteCount := dohCacheTargetTestCached(cache)
	if keptByteCount := dohCacheKeptByteCount(64*1024, target.Capacity()); savedCount != answerCount || savedByteCount <= keptByteCount {
		t.Fatalf("%d answers of %d bytes are saved, expected %d answers and more than the %d bytes that stay in any case", savedCount, savedByteCount, answerCount, keptByteCount)
	}
	if used, expected := target.Used(), connCount*dohConnReserveByteCount+savedByteCount; used != expected {
		t.Fatalf("%d bytes are counted, expected the open connections and the saved answers alone, %d", used, expected)
	}
	otherByteCount := target.Available()
	target.Charge(otherByteCount)
	defer target.Release(otherByteCount)

	for _, conn := range counted.conns {
		conn.Close()
	}
	newByteCount := ByteCount(connCount * dohConnReserveByteCount)
	target.Charge(newByteCount)
	defer target.Release(newByteCount)

	if count, byteCount := dohCacheTargetTestCached(cache); count != savedCount || byteCount != savedByteCount {
		t.Errorf("%d of the %d saved answers are left after %d connections closed", count, savedCount, connCount)
	}
	if used, expected := target.Used(), target.Capacity()+connCount*dohClosedConnByteCount; used != expected {
		t.Errorf("%d bytes are counted, expected the full target and the closed connections, %d", used, expected)
	}
	for elapsed := time.Duration(0); 0 < counted.socketCount(); elapsed += time.Second {
		if 10*time.Minute < elapsed {
			t.Fatalf("the stack still holds %d sockets after %v", counted.socketCount(), elapsed)
		}
		counted.clock.Advance(time.Second)
	}
	if used := target.Used(); used != target.Capacity() {
		t.Errorf("%d bytes are counted after the stack let go of the closed connections, expected the full target's %d", used, target.Capacity())
	}
}

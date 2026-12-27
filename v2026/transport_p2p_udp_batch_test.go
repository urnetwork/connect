//go:build !js

// This file verifies the native WebRTC UDP queue's ownership, batching,
// backpressure, deadline, and failure behavior without relying on scheduler
// timing or a particular operating system's batch syscall.
package connect

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/transport/v5/stdnet"
)

// p2pUdpBatchTestWriter copies each observed batch before releasing the
// production queue's pooled owners.
type p2pUdpBatchTestWriter struct {
	calls   chan []p2pUdpQueuedWrite
	entered chan struct{}
	release chan struct{}
	err     error
	once    sync.Once
}

// writeBatch records exact values and can hold the kernel-write stage to make
// queue backpressure deterministic.
func (self *p2pUdpBatchTestWriter) writeBatch(
	writes []p2pUdpQueuedWrite,
) (int, error) {
	self.once.Do(func() {
		if self.entered != nil {
			close(self.entered)
		}
	})
	if self.release != nil {
		<-self.release
	}
	copiedWrites := make([]p2pUdpQueuedWrite, len(writes))
	for writeIndex, write := range writes {
		copiedWrites[writeIndex] = p2pUdpQueuedWrite{
			packet:  bytes.Clone(write.packet),
			address: write.address,
		}
	}
	if self.calls != nil {
		self.calls <- copiedWrites
	}
	if self.err != nil {
		return 0, self.err
	}
	return len(writes), nil
}

// newP2pUdpBatchTestConn constructs the production worker around a controlled
// writer and a real closeable UDP socket.
func newP2pUdpBatchTestConn(
	t *testing.T,
	ipVersion int,
	queueSize int,
	batchSize int,
	writer p2pUdpBatchWriter,
	start bool,
) *p2pUdpBatchConn {
	t.Helper()
	udpConnection, err := net.ListenUDP(testUdpNetwork(ipVersion), testLoopbackUdpAddr(ipVersion))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	connection := &p2pUdpBatchConn{
		UDPConn:      udpConnection,
		ctx:          ctx,
		cancel:       cancel,
		writes:       make(chan p2pUdpQueuedWrite, queueSize),
		batchSize:    batchSize,
		writer:       writer,
		spaceMonitor: NewMonitor(),
	}
	if start {
		connection.workerWaitGroup.Add(1)
		go HandleError(connection.run)
	}
	t.Cleanup(func() {
		connection.Close()
	})
	return connection
}

// startP2pUdpBatchTestConn starts a worker after a test has deliberately
// prefetched several queue entries.
func startP2pUdpBatchTestConn(connection *p2pUdpBatchConn) {
	connection.workerWaitGroup.Add(1)
	go HandleError(connection.run)
}

// TestP2pUdpBatchConnCopiesAndDrainsReadyBurst proves Write does not retain a
// caller buffer and one worker turn gathers every already-ready datagram.
func TestP2pUdpBatchConnCopiesAndDrainsReadyBurst(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		writes := make(chan []p2pUdpQueuedWrite, 1)
		writer := &p2pUdpBatchTestWriter{calls: writes}
		connection := newP2pUdpBatchTestConn(t, ipVersion, 8, 4, writer, false)
		destination := netip.MustParseAddrPort(testLoopbackHostPort(ipVersion, 32123))
		expected := make([][]byte, 4)
		for packetIndex := range len(expected) {
			packet := []byte{0x80, byte(packetIndex + 1), 0x42}
			expected[packetIndex] = bytes.Clone(packet)
			if byteCount, err := connection.WriteToAddrPort(
				packet,
				destination,
			); err != nil || byteCount != len(packet) {
				t.Fatalf("queue packet %d bytes=%d err=%v", packetIndex, byteCount, err)
			}
			clear(packet)
		}
		startP2pUdpBatchTestConn(connection)

		select {
		case batch := <-writes:
			if len(batch) != len(expected) {
				t.Fatalf("ready batch count=%d want=%d", len(batch), len(expected))
			}
			for packetIndex, write := range batch {
				if !bytes.Equal(write.packet, expected[packetIndex]) {
					t.Fatalf("packet %d changed: %x", packetIndex, write.packet)
				}
				if write.address != destination {
					t.Fatalf("packet %d address=%s", packetIndex, write.address)
				}
			}
		case <-time.After(time.Second):
			t.Fatal("ready UDP batch was not written")
		}
	})
}

// TestP2pUdpBatchConnLeavesControlWritesSynchronous verifies that DTLS/SCTP
// and STUN packets retain the legacy socket path instead of entering the
// media queue used by negotiated SRTP data.
func TestP2pUdpBatchConnLeavesControlWritesSynchronous(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		writes := make(chan []p2pUdpQueuedWrite, 1)
		connection := newP2pUdpBatchTestConn(
			t,
			ipVersion,
			8,
			4,
			&p2pUdpBatchTestWriter{calls: writes},
			true,
		)
		receiver, err := net.ListenUDP(testUdpNetwork(ipVersion), testLoopbackUdpAddr(ipVersion))
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()
		controlPacket := []byte{0x16, 0xfe, 0xfd, 1}
		destination := receiver.LocalAddr().(*net.UDPAddr).AddrPort()
		if _, err := connection.WriteToAddrPort(controlPacket, destination); err != nil {
			t.Fatal(err)
		}
		if err := receiver.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		readPacket := make([]byte, 32)
		byteCount, _, err := receiver.ReadFromUDPAddrPort(readPacket)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(readPacket[:byteCount], controlPacket) {
			t.Fatalf("control packet changed: %x", readPacket[:byteCount])
		}
		select {
		case batch := <-writes:
			t.Fatalf("control packet entered media batch: %+v", batch)
		default:
		}
	})
}

// TestP2pUdpBatchConnHonorsQueueDeadline makes the writer and one queued item
// occupy all bounded capacity, then verifies the next enqueue times out.
func TestP2pUdpBatchConnHonorsQueueDeadline(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		entered := make(chan struct{})
		release := make(chan struct{})
		writer := &p2pUdpBatchTestWriter{
			entered: entered,
			release: release,
		}
		connection := newP2pUdpBatchTestConn(t, ipVersion, 1, 1, writer, true)
		destination := netip.MustParseAddrPort(testLoopbackHostPort(ipVersion, 32124))
		if _, err := connection.WriteToAddrPort([]byte{0x80, 1}, destination); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("UDP writer did not enter")
		}
		if _, err := connection.WriteToAddrPort([]byte{0x80, 2}, destination); err != nil {
			t.Fatal(err)
		}
		if err := connection.SetWriteDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if _, err := connection.WriteToAddrPort([]byte{0x80, 3}, destination); !errors.Is(
			err,
			os.ErrDeadlineExceeded,
		) {
			t.Fatalf("full queue error=%v", err)
		}
		close(release)
	})
}

// TestP2pUdpBatchConnPublishesWriterFailure checks that an asynchronous socket
// error closes the queue and becomes the deterministic error of later writes.
func TestP2pUdpBatchConnPublishesWriterFailure(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		writeErr := errors.New("injected UDP write failure")
		writes := make(chan []p2pUdpQueuedWrite, 1)
		writer := &p2pUdpBatchTestWriter{
			calls: writes,
			err:   writeErr,
		}
		connection := newP2pUdpBatchTestConn(t, ipVersion, 1, 1, writer, true)
		destination := netip.MustParseAddrPort(testLoopbackHostPort(ipVersion, 32125))
		if _, err := connection.WriteToAddrPort([]byte{0x80, 1}, destination); err != nil {
			t.Fatal(err)
		}
		select {
		case <-writes:
		case <-time.After(time.Second):
			t.Fatal("failing UDP writer was not called")
		}
		select {
		case <-connection.ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("failing UDP writer did not close the queue")
		}
		if _, err := connection.WriteToAddrPort([]byte{0x80, 2}, destination); !errors.Is(
			err,
			writeErr,
		) {
			t.Fatalf("future write error=%v", err)
		}
	})
}

// p2pUdpBatchNoRoomWriter has no room for every datagram whose second byte is
// odd, as macOS and iOS refuse one while the interface's queue is full, and
// reports the rest.
type p2pUdpBatchNoRoomWriter struct {
	written chan byte
	refused atomic.Int64
}

func (self *p2pUdpBatchNoRoomWriter) writeBatch(writes []p2pUdpQueuedWrite) (int, error) {
	for writeIndex, write := range writes {
		if write.packet[1]%2 == 1 {
			self.refused.Add(1)
			return writeIndex, natWriteRoomTestNoRoom()
		}
		self.written <- write.packet[1]
	}
	return len(writes), nil
}

// A datagram the system has no room for is lost, tried once, and the ones
// queued around it go out in order on the same socket. Before, the refusal
// closed the socket under the whole peer connection.
func TestP2pUdpBatchConnGoesOnWithoutRoom(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		writer := &p2pUdpBatchNoRoomWriter{written: make(chan byte, 8)}
		connection := newP2pUdpBatchTestConn(t, ipVersion, 8, 4, writer, false)
		destination := netip.MustParseAddrPort(testLoopbackHostPort(ipVersion, 32126))
		for _, packetId := range []byte{1, 2, 3, 5, 4, 6, 7, 8} {
			if _, err := connection.WriteToAddrPort([]byte{0x80, packetId}, destination); err != nil {
				t.Fatal(err)
			}
		}
		startP2pUdpBatchTestConn(connection)
		for _, want := range []byte{2, 4, 6, 8} {
			select {
			case packetId := <-writer.written:
				if packetId != want {
					t.Fatalf("wrote packet %d, want %d", packetId, want)
				}
			case <-connection.ctx.Done():
				t.Fatal("a full queue closed the socket")
			case <-time.After(10 * time.Second):
				t.Fatalf("packet %d was not written", want)
			}
		}
		if refused := writer.refused.Load(); refused != 4 {
			t.Fatalf("%d writes were refused, want each of the 4 once", refused)
		}
		if _, err := connection.WriteToAddrPort([]byte{0x80, 10}, destination); err != nil {
			t.Fatalf("the next write: %v", err)
		}
	})
}

// A socket that finds no room for any datagram for the limit closes, and gives
// later writes the refusal's error.
func TestP2pUdpBatchConnEndsOnAQueueThatStaysFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer := &p2pUdpBatchNoRoomWriter{written: make(chan byte, 8)}
		connection := newP2pUdpBatchTestConn(t, 4, 8, 4, writer, true)
		destination := netip.MustParseAddrPort("127.0.0.1:32127")
		started := time.Now()
		write := func(packetId byte) error {
			_, err := connection.WriteToAddrPort([]byte{0x80, packetId}, destination)
			return err
		}
		if err := write(1); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		if err := write(3); err != nil {
			t.Fatal(err)
		}
		<-connection.ctx.Done()
		if elapsed := time.Since(started); elapsed != datagramRoomLimit {
			t.Fatalf("the socket closed after %s, want %s", elapsed, datagramRoomLimit)
		}
		if refused := writer.refused.Load(); refused != 3 {
			t.Fatalf("%d writes were refused, want the two and the last try", refused)
		}
		if err := write(5); !errors.Is(err, syscall.ENOBUFS) {
			t.Fatalf("a later write = %v, want ENOBUFS", err)
		}
	})
}

// A peer socket counts the refused datagram it keeps in the ledger its network
// was made with, until one gets through or the socket closes: the reservation of
// its peer connection is the SCTP receive window alone.
func TestP2pUdpBatchConnCountsTheRefusedDatagramItKeeps(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		publicBudget, networkBudget := NewTransferMemoryBudget(1), NewTransferMemoryBudget(1)
		if (&WebRtcSettings{MemoryBudget: publicBudget, NetworkPeerMemoryBudget: networkBudget}).socketMemoryBudget() != publicBudget ||
			(&WebRtcSettings{NetworkPeerMemoryBudget: networkBudget}).socketMemoryBudget() != networkBudget {
			t.Fatal("a peer socket counts in neither of its manager's ledgers")
		}
		standardNet, err := stdnet.NewNet()
		if err != nil {
			t.Fatal(err)
		}
		udpConnection, err := newP2pUdpBatchNet(standardNet, 8, 4, 0, publicBudget).ListenUDP(testUdpNetwork(ipVersion), testLoopbackUdpAddr(ipVersion))
		if err != nil {
			t.Fatal(err)
		}
		listened := udpConnection.(*p2pUdpBatchConn)
		defer listened.Close()

		writer := &p2pUdpBatchNoRoomWriter{written: make(chan byte, 8)}
		connection := newP2pUdpBatchTestConn(t, ipVersion, 8, 4, writer, false)
		connection.memoryBudget = listened.memoryBudget
		startP2pUdpBatchTestConn(connection)
		destination := netip.MustParseAddrPort(testLoopbackHostPort(ipVersion, 32127))
		send := func(packetId byte, want bool) {
			t.Helper()
			if _, err := connection.WriteToAddrPort([]byte{0x80, packetId}, destination); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); (datagramRefusalByteCount <= publicBudget.CountedByteCount()) != want; time.Sleep(time.Millisecond) {
				if deadline.Before(time.Now()) {
					t.Fatalf("REFUSED_DATAGRAM_NOT_COUNTED: after packet %d the ledger counts %d bytes, want a kept datagram's: %t", packetId, publicBudget.CountedByteCount(), want)
				}
			}
		}
		send(1, true)
		send(2, false)
		send(3, true)
		connection.Close()
		if counted := publicBudget.CountedByteCount(); counted != 0 {
			t.Fatalf("the closed socket left %d bytes counted", counted)
		}
	})
}

// A batch that a refusal cuts short counts every datagram that went out before
// it, also when they went out in earlier calls: the first datagram of a call
// refused counts -1 for that call. Before, that took one off the calls before it,
// and a batch of one written and one refused passed for one that wrote nothing.
func TestWriteP2pUdpBatchCountsWhatWentOutBeforeARefusal(t *testing.T) {
	noRoomErr := natWriteRoomTestNoRoom()
	for _, writtenCount := range []int{0, 1, 3} {
		calls := []int{}
		count, err := writeP2pUdpBatch(5, func(callCount int) (int, error) {
			calls = append(calls, callCount)
			if callCount < writtenCount {
				return writtenCount - callCount, nil
			}
			return -1, noRoomErr
		})
		if count != writtenCount || err != noRoomErr {
			t.Fatalf("%d written before the refusal: writeP2pUdpBatch = %d, %v", writtenCount, count, err)
		}
		if last := calls[len(calls)-1]; last != writtenCount {
			t.Fatalf("the last call began at %d, want %d", last, writtenCount)
		}
	}
}

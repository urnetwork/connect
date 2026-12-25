package connect

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

// A datagram socket whose kernel send buffer is full: one end of a unix
// datagram pair, filled until the kernel takes no more, since its peer reads
// nothing. Linux makes a full one's write wait (EAGAIN); loopback UDP never
// fills, and Darwin refuses a full unix datagram socket's write (ENOBUFS).
func natUdpShardTestSocketPair(t *testing.T) (local net.Conn, peer net.Conn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) net.Conn {
		file := os.NewFile(uintptr(fd), "udp-shard-test")
		defer file.Close()
		conn, err := net.FileConn(file)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	local = conn(fds[0])
	peer = conn(fds[1])
	t.Cleanup(func() {
		local.Close()
		peer.Close()
	})
	return local, peer
}

// Writes datagrams to socket until its kernel send buffer takes no more,
// returning how many it took.
func natUdpShardTestFill(t *testing.T, socket net.Conn) int {
	t.Helper()
	rawConn, err := socket.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	datagram := make([]byte, 1024)
	filled := 0
	var fillErr error
	if err := rawConn.Write(func(fd uintptr) bool {
		for {
			_, err := syscall.Write(int(fd), datagram)
			if errors.Is(err, syscall.EAGAIN) {
				return true
			}
			if err != nil && !errors.Is(err, syscall.EINTR) {
				fillErr = err
				return true
			}
			if err == nil {
				filled += 1
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if fillErr != nil || filled == 0 {
		t.Fatalf("could not fill the socket's send buffer: %d datagrams, %v", filled, fillErr)
	}
	return filled
}

// A datagram whose flow's socket the kernel cannot take now is dropped and
// counted at once, its charges given back, and the flow stays open: the
// healthy flow on the same shard and readiness reader keeps its echoes moving,
// and once the stalled upstream reads again the stalled flow's next datagram
// reaches it. Before, the shard waited out WriteTimeout inside the stalled
// flow's write (15 s by default, here an hour), and every other flow's
// packets waited behind it.
func TestNatUdpFullSocketBufferNeverHoldsTheShard(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	local, peer := natUdpShardTestSocketPair(t)
	dialed := false
	f := newNatUdpShardTest(t, ctx, func(context.Context) (net.Conn, error) {
		if dialed {
			return nil, errors.New("the stalled flow dialed twice")
		}
		dialed = true
		return local, nil
	})

	f.roundTrip("before")
	f.sendStalled("open")
	natUdpShardTestReceive(t, peer, "open")
	filled := natUdpShardTestFill(t, local)
	dropsBefore := f.nat.FlowStats().FlowQueueFullDropCount
	f.sendStalled("full")
	f.roundTrip("during")
	// the shard has handed on the stalled datagram, sent before the echo
	if drops := f.nat.FlowStats().FlowQueueFullDropCount - dropsBefore; drops != 1 {
		t.Fatalf("%d datagrams dropped at the full socket, want 1", drops)
	}
	if flows := f.nat.FlowStats().UdpFlowCount; flows != 2 {
		t.Fatalf("%d UDP flows open after the drop, want both", flows)
	}

	// the stalled upstream reads again
	buffer := make([]byte, 2048)
	peer.SetReadDeadline(time.Now().Add(natUdpShardTestBound))
	for range filled {
		if _, err := peer.Read(buffer); err != nil {
			t.Fatalf("could not drain the stalled upstream: %v", err)
		}
	}
	f.sendStalled("after")
	natUdpShardTestReceive(t, peer, "after")
	f.roundTrip("end")
}

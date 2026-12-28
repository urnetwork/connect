//go:build linux || darwin

package connect

import (
	"net"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// The share of what a socket is told below which each system calls it writable.
var testingGoosRoomDivisors = map[string]int{"linux": 2, "android": 2, "darwin": 1, "ios": 1}

func readTestingUnsentByteCount(t *testing.T, conn *net.TCPConn) (byteCount int) {
	t.Helper()
	controlTestingSocket(t, conn, func(fd uintptr) {
		var err error
		if byteCount, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT); err != nil {
			t.Error(err)
		}
	})
	return byteCount
}

func controlTestingSocket(t *testing.T, conn *net.TCPConn, control func(fd uintptr)) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Control(control); err != nil {
		t.Fatal(err)
	}
}

// A phone's line has the same amount waiting ahead of a call or a page on every
// system. Darwin calls a socket writable below what it is told and Linux below half of
// it, so with one number for both, twice as much waited on an iPhone as on Android. What
// each system is told is read from a socket of this one.
func TestEverySystemHasRoomWithTheSameAmountUnsent(t *testing.T) {
	conn, _ := newTestingTcpPair(t)
	for goos, divisor := range testingGoosRoomDivisors {
		for _, byteCount := range []int{16 * 1024, 32 * 1024} {
			controlTestingSocket(t, conn, func(fd uintptr) { setSystemSocketUnsentByteCount(goos, fd, byteCount) })
			if room := readTestingUnsentByteCount(t, conn) / divisor; room != byteCount/2 {
				t.Errorf("on %s a socket has room below %d bytes unsent for a limit of %d, want %d", goos, room, byteCount, byteCount/2)
			}
		}
		controlTestingSocket(t, conn, func(fd uintptr) { setSystemSocketUnsentByteCount(goos, fd, 1) })
		if told := readTestingUnsentByteCount(t, conn); told != 1 {
			t.Errorf("on %s a socket is told %d for a limit of 1, and 0 would turn the limit off", goos, told)
		}
	}

	// and this system's own, from the settings
	TcpSocketBufferSettings{UnsentByteCount: kib(16)}.Apply(conn)
	if room := readTestingUnsentByteCount(t, conn) / testingGoosRoomDivisors[runtime.GOOS]; room != 8*1024 {
		t.Errorf("a socket of this system has room below %d bytes unsent, want 8192", room)
	}
}

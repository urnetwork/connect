//go:build linux || darwin

package connect

import "golang.org/x/sys/unix"

const socketTakesUnsentByteCount = true

// Sets how much a socket holds of what it has not sent yet. The system calls the
// socket writable below it. Linux also makes a write wait at it, and Darwin lets
// a write fill the send buffer.
func setSocketUnsentByteCount(fd uintptr, byteCount int) {
	_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, byteCount)
}

// Whether the system calls the socket writable, or the socket or the question
// failed, which is for a write to report. Asked with poll, since select takes
// only small descriptors.
func socketWritable(fd uintptr) bool {
	question := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
	for {
		count, err := unix.Poll(question[:], 0)
		if err != unix.EINTR {
			return err != nil || 0 < count
		}
	}
}

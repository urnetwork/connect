//go:build linux || darwin

package connect

import "golang.org/x/sys/unix"

// Sets how much a socket holds of what it has not sent yet. Linux makes a write
// wait at it. Darwin reports the socket writable below it, and lets a write
// fill the send buffer.
func setSocketUnsentByteCount(fd uintptr, byteCount int) {
	_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, byteCount)
}

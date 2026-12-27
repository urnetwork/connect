//go:build !linux && !darwin

package connect

// This system has no option for what a socket holds unsent, which on Windows is
// a known gap (TcpSocketBufferSettings.UnsentByteCount).
const socketTakesUnsentByteCount = false

func setSocketUnsentByteCount(fd uintptr, byteCount int) {}

func socketWritable(fd uintptr) bool { return true }

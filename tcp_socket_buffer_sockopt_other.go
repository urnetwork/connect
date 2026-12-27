//go:build !linux && !darwin

package connect

// This system has no option for what a socket holds unsent, which on Windows is
// a known gap (TcpSocketBufferSettings.UnsentByteCount).
func setSocketUnsentByteCount(fd uintptr, byteCount int) {}

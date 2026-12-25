//go:build linux && !android

package connect

import (
	"syscall"
)

// One dump of the addresses of every interface.
func hostAddressRib() ([]byte, error) {
	return syscall.NetlinkRIB(syscall.RTM_GETADDR, syscall.AF_UNSPEC)
}

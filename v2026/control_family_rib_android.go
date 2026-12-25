package connect

import (
	"syscall"

	"github.com/wlynxg/anet"
)

// One dump of the addresses of every interface, through anet: android 11 and
// later refuse the bind that syscall.NetlinkRIB makes.
func hostAddressRib() ([]byte, error) {
	return anet.NetlinkRIB(syscall.RTM_GETADDR, syscall.AF_UNSPEC)
}

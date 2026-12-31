//go:build linux && !android

// The Linux egress binding: the egress mark (SetEgressMark) as SO_MARK, or the
// interface indexes (SetEgressInterfaceIndex) as SO_BINDTOIFINDEX.
//
// The tag carries `!android` for the reason egress_resolver_linux.go's does: Go
// builds `_linux.go` files for GOOS=android too, and Android keeps its own
// self-exclusion (VpnService.protect), so it keeps egress_other.go's no-op.
package connect

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// applyEgressInterface marks a Linux socket with the egress mark, and binds it to
// the interface index of its family, each where it is set. Its callers set
// it at creation, before connect() and the first send, which is where the
// kernel routes a socket and so the only point a mark steers it: a mark set on a
// socket the kernel already routed moves its later packets and keeps a source
// address taken from the tunnel (egress_resolver_linux.go's egressMarkControl
// says the same). A policy rule that sends every unmarked socket into a tunnel
// this process provides, `not fwmark <mark> lookup <table>` as ur tun installs
// it under exits, then passes the socket by, and it keeps the host's own route.
//
// A bound socket's lookup skips every route that leaves by another interface, a
// tunnel's default route among them. Since Linux 5.7 a socket that isn't bound
// yet may be bound without any right. An older kernel refuses it, and a socket
// that can't be bound would follow the tunnel's route as well: that is an error
// too.
//
// Setting the mark needs CAP_NET_ADMIN, or CAP_NET_RAW on a kernel that admits
// it. A socket that cannot carry the mark would follow the tunnel's route back
// into this process, so the error travels back through egressControl to the
// dial, which fails and retries, as egress_windows.go's pin does.
func applyEgressInterface(fd uintptr, index4 uint32, index6 uint32, mark uint32) error {
	if index4 != 0 || index6 != 0 {
		index := index4
		if domain, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_DOMAIN); err != nil {
			return fmt.Errorf("connect: could not read the socket's family: %w", err)
		} else if domain == unix.AF_INET6 {
			index = index6
		}
		if index != 0 {
			if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BINDTOIFINDEX, int(index)); err != nil {
				return fmt.Errorf(
					"connect: could not bind the socket to the egress interface: %w; the socket would follow the tunnel's route",
					err,
				)
			}
		}
	}
	if mark == 0 {
		return nil
	}
	if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(mark)); err != nil {
		return fmt.Errorf(
			"connect: could not mark the socket with the egress mark %#x: %w; the socket would follow the tunnel's route",
			mark,
			err,
		)
	}
	return nil
}

//go:build linux

package connect

import (
	"encoding/binary"
	"net"
	"os"
	"syscall"

	"github.com/wlynxg/anet"
)

// hostControlFamilyInterfaces enumerates this device's interfaces, on linux
// and android. An error from either half is returned rather than swallowed --
// the probe fails CLOSED, and it can only do that if it is told enumeration
// failed.
//
// One dump of the interfaces and one of the addresses, whatever the number of
// interfaces. net.Interface.Addrs, and anet's form of it on android, dumps the
// addresses of every interface and keeps one interface's, so asking each
// interface for its own cost a dump per interface, each as large as the whole
// table: quadratic on a host with an interface per proxy
// (urnetwork/connect#227).
//
// anet, not net. Android 11 restricted the netlink socket that Go's
// net.Interfaces() uses, so it returns an error there, and this repo already
// depends on wlynxg/anet for exactly that and already primes it
// (transport_p2p_webrtc_android.go calls anet.SetAndroidVersion). Off android
// anet.Interfaces is literally net.Interfaces. It matters more now than it
// would have before: a probe that fails closed on an enumeration error would
// otherwise refuse every demotion on modern android, disabling the feature on
// one of the two platforms it exists for.
func hostControlFamilyInterfaces() ([]controlFamilyInterface, error) {
	ifaces, err := anet.Interfaces()
	if err != nil {
		return nil, err
	}
	rib, err := hostAddressRib()
	if err != nil {
		return nil, os.NewSyscallError("netlinkrib", err)
	}
	interfaceIndexAddrs, err := ribInterfaceIndexAddrs(rib)
	if err != nil {
		return nil, os.NewSyscallError("parsenetlink", err)
	}
	probed := make([]controlFamilyInterface, 0, len(ifaces))
	for _, iface := range ifaces {
		// an interface that went away between the two dumps has no addresses,
		// and contributes no evidence
		probed = append(probed, controlFamilyInterface{
			name:  iface.Name,
			flags: iface.Flags,
			addrs: interfaceIndexAddrs[iface.Index],
		})
	}
	return probed, nil
}

// The addresses of an address dump (RTM_GETADDR) by interface index, each as
// net.Interface.Addrs gives it and in the dump's order.
func ribInterfaceIndexAddrs(rib []byte) (map[int][]net.Addr, error) {
	messages, err := syscall.ParseNetlinkMessage(rib)
	if err != nil {
		return nil, err
	}
	interfaceIndexAddrs := map[int][]net.Addr{}
	for i := range messages {
		message := &messages[i]
		if message.Header.Type == syscall.NLMSG_DONE {
			break
		}
		if message.Header.Type != syscall.RTM_NEWADDR {
			continue
		}
		if len(message.Data) < syscall.SizeofIfAddrmsg {
			return nil, syscall.EINVAL
		}
		attrs, err := syscall.ParseNetlinkRouteAttr(message)
		if err != nil {
			return nil, err
		}
		// struct ifaddrmsg: family, prefix length, flags, scope, index
		family := message.Data[0]
		prefixBitCount := int(message.Data[1])
		interfaceIndex := int(binary.NativeEndian.Uint32(message.Data[4:8]))

		// on a point to point interface IFA_ADDRESS is the peer's address and
		// IFA_LOCAL this device's; with no IFA_LOCAL, IFA_ADDRESS is
		var ip net.IP
		for _, attr := range attrs {
			if attr.Attr.Type == syscall.IFA_LOCAL || attr.Attr.Type == syscall.IFA_ADDRESS && ip == nil {
				ip = attr.Value
			}
		}
		var addr net.Addr
		switch {
		case family == syscall.AF_INET && len(ip) == net.IPv4len:
			addr = &net.IPNet{IP: net.IPv4(ip[0], ip[1], ip[2], ip[3]), Mask: net.CIDRMask(prefixBitCount, 8*net.IPv4len)}
		case family == syscall.AF_INET6 && len(ip) == net.IPv6len:
			// copied, so the address does not keep the dump
			addr = &net.IPNet{IP: append(net.IP(nil), ip...), Mask: net.CIDRMask(prefixBitCount, 8*net.IPv6len)}
		default:
			continue
		}
		interfaceIndexAddrs[interfaceIndex] = append(interfaceIndexAddrs[interfaceIndex], addr)
	}
	return interfaceIndexAddrs, nil
}

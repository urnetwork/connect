//go:build !linux

package connect

import (
	"github.com/wlynxg/anet"
)

// hostControlFamilyInterfaces enumerates this device's interfaces. An error
// from either half is returned rather than swallowed -- the probe fails
// CLOSED, and it can only do that if it is told enumeration failed.
//
// Linux and android read every interface's addresses in one dump instead
// (control_family_interfaces_linux.go); here the system answers each
// interface's own.
func hostControlFamilyInterfaces() ([]controlFamilyInterface, error) {
	ifaces, err := anet.Interfaces()
	if err != nil {
		return nil, err
	}
	probed := make([]controlFamilyInterface, 0, len(ifaces))
	for _, iface := range ifaces {
		// A per-interface Addrs() error is not fatal: an interface can go away
		// between the enumeration and the read. It contributes no evidence,
		// which leaves the probe short of a reason to say yes -- the safe
		// direction.
		addrs, err := anet.InterfaceAddrsByInterface(&iface)
		if err != nil {
			continue
		}
		probed = append(probed, controlFamilyInterface{
			name:  iface.Name,
			flags: iface.Flags,
			addrs: addrs,
		})
	}
	return probed, nil
}

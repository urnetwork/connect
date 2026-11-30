package connect

// sidecar's views of the rules a public exit applies to a public-rule egress (sidecar's DESIGN-COMPUTE §22.4,
// FETCH-M13-01). sidecar's own way out through the network checks every address and port with these before a packet
// leaves, so it refuses exactly what an exit would: an address the exit judges non-public is an Incident, which reports
// the person behind the flow, the shared address space among them unless the exit drops it under
// DropSharedAddressSpace, and one on a port the static rule drops would only stall.
//
// Generic, additive and read-only: nothing in connect calls these, and no verdict changes.

import (
	"net"
	"net/netip"
)

// Whether a public-rule egress may reach addr: public unicast as isPublicUnicast judges it, since anything else is an
// Incident (SecurityPolicyReasonNotPublic), or a drop for the shared address space under DropSharedAddressSpace. A v4-mapped v6 address is judged as the v4 address it carries. An invalid
// or zoned address is never public.
func SidecarEgressPublic(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	return !egressPrivateAddress(net.IP(addr.AsSlice()))
}

// Whether a public exit's static port policy passes TCP to port (cfaaPortVerdict): its drops, the bittorrent ports,
// plain dns over tcp and every privileged port but 80, 443, 465, 587, 853, 993 and 995, are refused. The policy's
// endpoint exception, which names addresses, is no part of it. A port outside 1-65535 is refused.
func SidecarEgressPortAllowed(port int) bool {
	if port <= 0 || 65535 < port {
		return false
	}
	verdict, _ := cfaaPortVerdict(port, IpProtocolTcp)
	return verdict != cfaaDrop
}

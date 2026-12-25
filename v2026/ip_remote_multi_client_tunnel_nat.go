package connect

import (
	"github.com/urnetwork/connect/v2026/protocol"
)

// The tunnel nat (tunnel_nat.go) at the multi client, the boundary every
// provider-bound packet of a device crosses. MultiClientSettings.TunnelNat is
// the device's, shared by every multi client it builds.
//
// Each packet crosses exactly one egress transform, TunnelNat.Egress, and each
// delivered packet exactly one ingress transform, TunnelNat.Return, whether
// or not a TunnelNat is set (both take a nil receiver):
//   - egress runs at the top of sendPacketWithPolicy (tunnelNatEgress) and in
//     sendPacketGroup after its prepared re-offer shortcut
//     (tunnelNatEgressGroup). Every device packet enters through
//     one of the two: SendPacket and the upgrade mux's singular and pump sends
//     enter sendPacketWithPolicy; the IpMux and native groups enter
//     sendPacketGroup; the batch funnels group complete flows into
//     sendPacketGroup and pass fragments and ordered SMTP packets singly to
//     sendPacketWithPolicy. A fragment is the exception: no fragment but the
//     first names its flow, so sendPacketWithPolicy admits a fragment from a
//     held source to the fragment gate, and when the gate completes the
//     datagram rewrites all its fragments at once
//     (tunnelNatEgressFragments). Neither runs twice for a packet: the
//     reassembled fragments, a prepared group's re-offer and the native
//     follow-ups reuse the transformed bytes.
//   - ingress runs at the two delivery points, deliverReceivePacket
//     (tunnelNatIngress) and the batch flush of clientReceivePackets
//     (tunnelNatIngressPackets), and a packet is delivered once, by one of
//     them. A fragment is restored by the path of the datagram the ingress
//     fragment gate reassembled it into, which names its flow; in a batch it
//     is restored as it joins the batch (tunnelNatIngressFragment), since the
//     flush has no paths, and passes the flush untouched.
//
// Everything between runs on the entries: flow keys, races, the security
// policy, syn retry, the local user nat (its returns reach
// deliverReceivePacket through localReceivePacket), SMTP, and the resets and
// unreachables the multi client synthesizes for delivery. Provider flow state
// stays keyed by the sending client as well as the addresses (BufferId4), so
// devices sharing an entry never collide. Paths the multi client hands out
// carry the entries too: the flow owner lookup's (FlowOwnerLookupFunc), which
// a host restores with TunnelNat.ReturnPath before a platform call that knows
// the tun's own address (sdk applyFlowOwnerLookup).
//
// A packet the nat drops because no tun mapped its source is counted in the
// multi client's packet stats by family (countTunnelNatUnheldDrops), each
// packet of a refused group or datagram, so the device's stats show a tun
// that skipped its Map as drops at the nat, not as a provider that never
// answered; the nat itself logs them (TunnelNat.dropUnheld).

// The device's tunnel nat, or nil for a multi client built without settings
// (a bare fixture), which, like one without a TunnelNat, sends and delivers
// every packet unchanged.
func (self *RemoteUserNatMultiClient) tunnelNat() *TunnelNat {
	if self.settings == nil {
		return nil
	}
	return self.settings.TunnelNat
}

// Egress for one packet the caller owns; false drops it (see TunnelNat.Egress).
// A TCP segment of a connection the nat no longer holds is answered with a
// reset to its socket (tunnelNatResetNoConnection).
func (self *RemoteUserNatMultiClient) tunnelNatEgress(source TransferPath, provideMode protocol.ProvideMode, packet []byte) bool {
	switch self.tunnelNat().egress(packet) {
	case tunnelNatEgressLeft:
		return true
	case tunnelNatEgressNoConnection:
		self.tunnelNatResetNoConnection(source, provideMode, packet)
	case tunnelNatEgressUnheld:
		self.countTunnelNatUnheldDrops(tunnelNatUnheldFamily(packet), 1)
	}
	return false
}

// The admission of a fragment the caller owns to the fragment gate; false
// drops it, counted, from a source the nat does not hold (see
// TunnelNat.admitFragment).
func (self *RemoteUserNatMultiClient) tunnelNatAdmitFragment(packet []byte) (*tunnelNatMapping, bool) {
	if mapping, held := self.tunnelNat().admitFragment(packet); held {
		return mapping, true
	}
	self.countTunnelNatUnheldDrops(tunnelNatUnheldFamily(packet), 1)
	return nil, false
}

// Counts count packets of an unheld family (tunnelNatUnheldFamily) the nat
// dropped, and wakes the event epoch to report them.
func (self *RemoteUserNatMultiClient) countTunnelNatUnheldDrops(family int, count int) {
	self.packetStatsCounters.tunnelNatUnheldDropPacketCounts[family].Add(int64(count))
	self.eventEpochChange()
}

// Delivers to the device the reset a provider sends for a segment of a
// connection it does not hold (ip.go tcpRstForOrphan, PROXYDRAIN1.md section
// 3.5): from the segment's remote to its socket, which fails at once rather
// than retransmitting into silence, as a connection idle past its flow's life
// would. The segment is the device's own, untouched by the nat, and stays the
// caller's.
func (self *RemoteUserNatMultiClient) tunnelNatResetNoConnection(source TransferPath, provideMode protocol.ProvideMode, packet []byte) {
	ipPath, err := ParseIpPath(packet)
	if err != nil {
		return
	}
	deliverTcpPolicyReset(self.deliverReceivePacket, source, provideMode, ipPath, packet)
}

// Egress for a parsed group the caller owns. The member paths alias their
// packets' addresses, so those follow the rewrite, but hold their ports as
// fields of their own: each takes its rewritten packet's port, the flow's
// (tunnel_nat_ports.go), so the multi client keys the flow as its provider
// replies to it. The group's canonical path owns its addresses and is rewritten
// in place. False refuses the whole group; a group of a connection the nat no
// longer holds is answered with a reset to its socket, as tunnelNatEgress
// answers one segment, and a group from a source the nat does not hold counts
// each of its packets, since a group is one flow, from one source.
func (self *RemoteUserNatMultiClient) tunnelNatEgressGroup(source TransferPath, provideMode protocol.ProvideMode, group *ipPacketGroup) bool {
	tunnelNat := self.tunnelNat()
	if tunnelNat == nil {
		return true
	}
	for _, packet := range group.packets {
		switch tunnelNat.egress(packet) {
		case tunnelNatEgressLeft:
		case tunnelNatEgressNoConnection:
			self.tunnelNatResetNoConnection(source, provideMode, packet)
			return false
		case tunnelNatEgressUnheld:
			// the nat counted this packet, and the rest go with it
			family := tunnelNatUnheldFamily(packet)
			tunnelNat.dropUnheld(family, len(group.packets)-1)
			self.countTunnelNatUnheldDrops(family, len(group.packets))
			return false
		default:
			return false
		}
	}
	// The canonical path's flow is looked up by the device's own address and
	// port, so it is mapped before any packet's port is written: a one-packet
	// group's packet has no other path (ipPacketGroup.ownsPacketPath).
	tunnelNat.egressPathInPlace(group.ipPath)
	for index, packet := range group.packets {
		if port, ok := tunnelNatPacketSourcePort(packet); ok {
			group.ipPaths[index].SourcePort = port
		}
	}
	return true
}

// Egress for the fragments of one datagram the fragment gate completed, which
// the caller owns, with the reassembled datagram; false drops them all (see
// TunnelNat.egressFragments). A TCP segment of a connection the nat no longer
// holds, fragmented, is answered with a reset to its socket, as
// tunnelNatEgress answers a whole one, and a datagram from a source the nat no
// longer holds counts each of its fragments.
func (self *RemoteUserNatMultiClient) tunnelNatEgressFragments(mapping *tunnelNatMapping, source TransferPath, provideMode protocol.ProvideMode, reassembled []byte, fragments [][]byte) bool {
	switch self.tunnelNat().egressMappedFragments(mapping, reassembled, fragments) {
	case tunnelNatEgressLeft:
		return true
	case tunnelNatEgressNoConnection:
		self.tunnelNatResetNoConnection(source, provideMode, reassembled)
	case tunnelNatEgressUnheld:
		self.countTunnelNatUnheldDrops(tunnelNatUnheldFamily(reassembled), len(fragments))
	}
	return false
}

// Ingress for one borrowed packet, restored in place, with its delivered path
// (a copy when it changes); false drops the packet (see TunnelNat.Return, and
// TunnelNat.returnFragment for a fragment, which its datagram's path names).
func (self *RemoteUserNatMultiClient) tunnelNatIngress(ipPath *IpPath, packet []byte) (*IpPath, bool) {
	tunnelNat := self.tunnelNat()
	if !tunnelNat.returnFragment(packet, ipPath) {
		return nil, false
	}
	return tunnelNat.ReturnPath(ipPath), true
}

// Ingress for a borrowed batch, restored in place. Returns the batch without
// the packets that could not be restored whole, compacted in its own array. A
// fragment was restored as it joined the batch (tunnelNatIngressFragment): its
// destination is the tun's own address, which is not listed, so it passes
// untouched.
func (self *RemoteUserNatMultiClient) tunnelNatIngressPackets(packets [][]byte) [][]byte {
	tunnelNat := self.tunnelNat()
	delivered := packets[:0]
	for _, packet := range packets {
		if tunnelNat.Return(packet) {
			delivered = append(delivered, packet)
		}
	}
	return delivered
}

// Restores a borrowed fragment in place as it joins a batch, by the path of
// the datagram the ingress fragment gate reassembled it into, which the
// batch's flush does not have; false drops it. Any other packet is left to the
// flush (tunnelNatIngressPackets). Allocation free.
func (self *RemoteUserNatMultiClient) tunnelNatIngressFragment(ipPath *IpPath, packet []byte) bool {
	if !isIpFragmentPacket(packet) {
		return true
	}
	return self.tunnelNat().returnFragment(packet, ipPath)
}

// A path from the device side (the upgrade mux's DNS binding) on the entries
// the multi client keys its flows by.
func (self *RemoteUserNatMultiClient) tunnelNatEgressPath(ipPath *IpPath) *IpPath {
	return self.tunnelNat().EgressPath(ipPath)
}

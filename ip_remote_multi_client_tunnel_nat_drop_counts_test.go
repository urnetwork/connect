package connect

// The unheld drop counts of packet stats: IPv4, IPv6, and neither. The one
// place the tunnel nat drop tests read the fields, so that the proof that the
// tests fail without them can stand a bridge with zero counts in for this
// file and run them on a tree that has no such fields.
func tunnelNatDropTestStatsCounts(stats *PacketStats) [3]int64 {
	return [3]int64{
		stats.TunnelNatUnheldIpv4DropPacketCount,
		stats.TunnelNatUnheldIpv6DropPacketCount,
		stats.TunnelNatUnheldOtherDropPacketCount,
	}
}

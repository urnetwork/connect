package connect

// A connection the tunnel nat no longer holds fails at once: the multi client
// answers its socket's next segment with a reset, as a provider holding no
// such connection does (ip.go tcpRstForOrphan, PROXYDRAIN1.md §3.5).

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A connection through a real multi client and its tunnel nat idles past its
// flow's life, 15 minutes. The socket's next segment reaches no provider: the
// device reads a reset for the connection at once, from the remote's address
// and port to the socket's, taking its sequence number from the segment's
// acknowledgement (RFC 9293 section 3.10.7.1), which a stack that checks a
// reset's sequence number exactly (RFC 5961) accepts. (The multi client's own
// reset of a sequence idle 10 minutes carries sequence number 0, which such a
// stack ignores.) The segment is sent alone, and in a batch, whose groups
// cross the nat by its group hook.
func TestTunnelNatResetsAnExpiredIdleConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("ipv%d batch %t", version, batch), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					testTunnelNatResetsAnExpiredIdleConnection(t, version, batch, false)
				})
			})
		}
	}
}

// The same connection's next segment, larger than its path's MTU and without
// DF, which the device's stack fragments: the multi client's fragment gate
// reassembles it, the nat holds no connection for it, and the device reads the
// same reset at once, rather than retransmitting fragments into silence.
func TestTunnelNatResetsAFragmentedSegmentOfAnExpiredConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		t.Run(fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testTunnelNatResetsAnExpiredIdleConnection(t, version, false, true)
			})
		})
	}
}

func testTunnelNatResetsAnExpiredIdleConnection(t *testing.T, version int, batch bool, fragmented bool) {
	path := reraceFlow(version, 0, tunnelNatTestLocalPort)
	local, _ := netip.AddrFromSlice(path.SourceIp)
	nat := NewTunnelNat()
	unmap, err := nat.Map([]netip.Addr{local.Unmap()})
	if err != nil {
		t.Fatalf("map the tun: %s", err)
	}
	defer unmap()
	harness := newReraceHarness(t, []reraceExitSpec{{name: "a", tier: 0}}, func(settings *MultiClientSettings) {
		settings.TunnelNat = nat
	})
	if _, _, ok := harness.connect(path); !ok {
		t.Fatal("the connection did not open")
	}
	// the resets the device read since a time
	resets := func(since time.Time) []*IpPath {
		found := []*IpPath{}
		for _, delivered := range harness.delivered(path) {
			received, err := ParseIpPath(delivered.packet)
			if err == nil && received.Protocol == IpProtocolTcp && received.Rst && !delivered.at.Before(since) {
				found = append(found, received)
			}
		}
		return found
	}
	if 0 < len(resets(time.Time{})) {
		t.Fatal("the open connection was reset")
	}

	time.Sleep(DefaultTunnelNatSettings().TcpIdleTimeout + time.Minute)
	acknowledged := uint32(reraceServerIsn + 1)
	sendTime := time.Now()
	payload := []byte("after a long idle")
	if fragmented {
		payload = bytes.Repeat([]byte{0x3c}, 1400)
	}
	segment := tunnelScrubTestPathSegment(path, tcpFlagAck|tcpFlagPsh, path.SequenceNumber+1, acknowledged, nil, payload, 0, 0)
	switch {
	case fragmented:
		first, later := tunnelNatTestFragments(t, segment, 1024, 0x5151)
		harness.send(first)
		harness.send(later)
	case batch:
		harness.multiClient.SendPacketBatch(harness.source, protocol.ProvideMode_Network, [][]byte{segment}, reraceSendTimeout)
		harness.settle()
	default:
		harness.send(segment)
	}
	harness.sleep(10 * time.Millisecond)

	found := resets(sendTime)
	if len(found) != 1 {
		t.Fatalf("the device read %d resets for a connection the nat no longer holds, want 1", len(found))
	}
	reset := found[0]
	if !reset.SourceIp.Equal(path.DestinationIp) || reset.SourcePort != path.DestinationPort ||
		!reset.DestinationIp.Equal(path.SourceIp) || reset.DestinationPort != path.SourcePort {
		t.Fatalf("the reset went from %s to %s, want from the remote %s to the socket %s",
			net.JoinHostPort(reset.SourceIp.String(), fmt.Sprint(reset.SourcePort)),
			net.JoinHostPort(reset.DestinationIp.String(), fmt.Sprint(reset.DestinationPort)),
			net.JoinHostPort(path.DestinationIp.String(), fmt.Sprint(path.DestinationPort)),
			net.JoinHostPort(path.SourceIp.String(), fmt.Sprint(path.SourcePort)))
	}
	if reset.SequenceNumber != acknowledged {
		t.Fatalf("the reset's sequence number is %d, want the segment's acknowledgement %d", reset.SequenceNumber, acknowledged)
	}
}

// Which dropped segments are owed a reset: one of a connection the nat does
// not hold is; a reset never is, nor a segment from a source the nat does not
// hold. A SYN past a share that live connections fill is not dropped: it
// takes the place of the least recently active connection.
func TestTunnelNatOwesAResetOnlyForASegmentOfNoConnection(t *testing.T) {
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat := NewTunnelNatWithMaxFlowCount(16)
	if _, err := tunnelNat.Map([]netip.Addr{local}); err != nil {
		t.Fatal(err)
	}
	entryOf := func(packet []byte) netip.Addr {
		return tunnelNatTestLeftAddr(t, packet)
	}
	for what, test := range map[string]struct {
		packet []byte
		want   tunnelNatEgressResult
	}{
		"a segment of no connection":      {tunnelNatPortsTestSegment(t, local, 40000, remote, 443, tcpFlagAck|tcpFlagPsh, 5000), tunnelNatEgressNoConnection},
		"a fin of no connection":          {tunnelNatPortsTestSegment(t, local, 40000, remote, 443, tcpFlagAck|tcpFlagFin, 5000), tunnelNatEgressNoConnection},
		"a reset of no connection":        {tunnelNatPortsTestSegment(t, local, 40000, remote, 443, tcpFlagRst|tcpFlagAck, 5000), tunnelNatEgressDropped},
		"a segment from an unheld source": {tunnelNatPortsTestSegment(t, netip.MustParseAddr("192.0.2.99"), 40000, remote, 443, tcpFlagAck, 5000), tunnelNatEgressUnheld},
	} {
		if got := tunnelNat.egress(test.packet); got != test.want {
			t.Errorf("%s: egress %d, want %d", what, got, test.want)
		}
	}
	// live connections fill the share of a table of 16, 15 of them
	for i := range 15 {
		syn := tunnelNatPortsTestSegment(t, local, uint16(41000+i), remote, 443, tcpFlagSyn, 1)
		if !tunnelNat.Egress(syn) {
			t.Fatalf("connection %d was refused", i)
		}
		synAck := tunnelNatPortsTestSegment(t, remote, 443, entryOf(syn), tunnelNatTestSourcePort(t, syn), tcpFlagSyn|tcpFlagAck, 7000)
		if !tunnelNat.Return(synAck) {
			t.Fatalf("connection %d's SYN-ACK was refused", i)
		}
	}
	if got := tunnelNat.egress(tunnelNatPortsTestSegment(t, local, 42000, remote, 443, tcpFlagSyn, 1)); got != tunnelNatEgressLeft {
		t.Errorf("a SYN past a share of live connections: egress %d, want %d", got, tunnelNatEgressLeft)
	}
}

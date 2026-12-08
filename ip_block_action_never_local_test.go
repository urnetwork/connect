package connect

// A client with no local route (MultiClientSettings.NeverRouteLocally, a hosted
// device). With the client role's default security policy, through the real
// send entry points (SendPacket, SendNativePacketBatch, and the fragment gate
// behind SendPacket), and a local nat that dials in the process and records
// every address it is asked to dial:
//
//   - a destination the safety rules drop (here the port policy) stays blocked
//     under an allow override, a catch-all allow, the local security bypass and
//     a local route override, and nothing reaches the local nat;
//   - SMTP's port 25, which a client otherwise always routes locally, is
//     blocked and refused with a reset, to a public or a private address;
//   - a client that keeps its local route (the default) routes the same
//     allowed drop and port 25 locally, as before, so the test harness does
//     reach the local nat when a rule routes there.

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The test's tunnel-side source and destinations. The documentation addresses
// are public to the security policy (ip_security_public.go) and are never sent
// to: the local nat dials in the process.
var (
	neverLocalTestSourceIp = net.ParseIP("10.0.0.20")
	// tcp/22 is a privileged port the port policy drops (cfaaDropPort)
	neverLocalTestDroppedIp   = net.ParseIP("203.0.113.22")
	neverLocalTestDroppedPort = 22
	// smtp to a public and to a private address
	neverLocalTestSmtpPublicIp  = net.ParseIP("198.51.100.25")
	neverLocalTestSmtpPrivateIp = net.ParseIP("10.0.0.25")
	// udp/80 is dropped by the port policy too, for the fragment gate
	neverLocalTestDroppedUdpIp   = net.ParseIP("203.0.113.80")
	neverLocalTestDroppedUdpPort = 80
)

type neverLocalTestClient struct {
	multi *RemoteUserNatMultiClient
	// the addresses the local nat was asked to dial
	localDials <-chan string
	// copies of the packets delivered back to the tunnel (the resets)
	received chan []byte
}

// A multi client with the client role's default security policy and an empty
// generator, so nothing egresses to a provider. Its local nat dials in the
// process and records each address.
func newNeverLocalTestClient(t *testing.T, neverLocal bool) *neverLocalTestClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultMultiClientSettings()
	settings.EventEpoch = 20 * time.Millisecond
	settings.ProviderProbe = false
	settings.NeverRouteLocally = neverLocal
	settings.SecurityPolicyGenerator = func(ctx context.Context, stats *SecurityPolicyStatsCollector) SecurityPolicy {
		return DefaultSecurityPolicyWithStats(ctx, stats)
	}
	localDialContextSettings, localDials := testRefusingLocalDialContextSettings()
	settings.LocalDialContextSettings = localDialContextSettings

	received := make(chan []byte, 64)
	multi := NewRemoteUserNatMultiClient(
		ctx,
		&testingEmptyMultiClientGenerator{},
		func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
			// borrowed for the call
			select {
			case received <- append([]byte(nil), packet...):
			default:
			}
		},
		protocol.ProvideMode_Public,
		settings,
	)
	t.Cleanup(func() {
		multi.Close()
		cancel()
	})
	return &neverLocalTestClient{
		multi:      multi,
		localDials: localDials,
		received:   received,
	}
}

// Sends one packet through SendPacket, as the device does (provide mode
// Network from the tunnel, public relationship with the exits), and returns
// whether it was taken. A refused packet is returned to the pool.
func (self *neverLocalTestClient) send(packet []byte) bool {
	packet = MessagePoolCopy(packet)
	if self.multi.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, 0) {
		return true
	}
	MessagePoolReturn(packet)
	return false
}

func neverLocalTestSyn(destinationIp net.IP, destinationPort int) []byte {
	return craftSecurityPacket(IpProtocolTcp, neverLocalTestSourceIp, 43122, destinationIp, destinationPort, true, nil)
}

// Waits for the local nat to dial the address.
func requireNeverLocalTestDial(t *testing.T, localDials <-chan string, address string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case dialed := <-localDials:
			if dialed == address {
				return
			}
		case <-deadline:
			t.Fatalf("the local nat did not dial %s", address)
		}
	}
}

// Takes the next packet delivered back to the tunnel, which must be a TCP
// reset from the destination to the source.
func requireNeverLocalTestReset(t *testing.T, received <-chan []byte, destinationIp net.IP, destinationPort int) {
	t.Helper()
	select {
	case packet := <-received:
		ipPath, err := ParseIpPath(packet)
		if err != nil {
			t.Fatalf("delivered packet: %v", err)
		}
		if ipPath.Protocol != IpProtocolTcp || !ipPath.Rst ||
			!ipPath.SourceIp.Equal(destinationIp) || ipPath.SourcePort != destinationPort ||
			!ipPath.DestinationIp.Equal(neverLocalTestSourceIp) {
			t.Fatalf("delivered %+v, want a tcp reset from %s:%d", ipPath, destinationIp, destinationPort)
		}
	default:
		t.Fatalf("no reset was delivered for %s:%d", destinationIp, destinationPort)
	}
}

func TestMultiClientNeverRouteLocallyKeepsAllowedSafetyDropBlocked(t *testing.T) {
	client := newNeverLocalTestClient(t, true)
	multi := client.multi
	syn := neverLocalTestSyn(neverLocalTestDroppedIp, neverLocalTestDroppedPort)

	// each way a rule routes a safety drop locally elsewhere
	allow := &BlockActionOverride{
		OverrideId:    NewId(),
		Hosts:         []string{neverLocalTestDroppedIp.String()},
		BlockOverride: &BlockOverride{Block: false},
	}
	allowAll := &BlockActionOverride{
		OverrideId:    NewId(),
		Hosts:         []string{"0.0.0.0/0", "::/0"},
		BlockOverride: &BlockOverride{Block: false},
	}
	allowLocal := &BlockActionOverride{
		OverrideId:    NewId(),
		Hosts:         []string{neverLocalTestDroppedIp.String()},
		BlockOverride: &BlockOverride{Block: false},
		RouteOverride: &RouteOverride{Local: true},
	}
	local := &BlockActionOverride{
		OverrideId:    NewId(),
		Hosts:         []string{neverLocalTestDroppedIp.String()},
		RouteOverride: &RouteOverride{Local: true},
	}
	type sendCase struct {
		name      string
		bypass    bool
		overrides []*BlockActionOverride
	}
	cases := []sendCase{
		{name: "no override", overrides: nil},
		{name: "allow", overrides: []*BlockActionOverride{allow}},
		{name: "catch-all allow", overrides: []*BlockActionOverride{allowAll}},
		{name: "allow with a local route", overrides: []*BlockActionOverride{allowLocal}},
		{name: "local route", overrides: []*BlockActionOverride{local}},
		{name: "bypass", bypass: true, overrides: nil},
		{name: "bypass and allow", bypass: true, overrides: []*BlockActionOverride{allow, allowAll}},
	}
	for i, c := range cases {
		multi.SetLocalSecurityBypass(c.bypass)
		multi.SetBlockActionOverrides(c.overrides)
		before := multi.PacketStats()
		if client.send(syn) {
			t.Fatalf("%s: the dropped destination was taken", c.name)
		}
		after := multi.PacketStats()
		if after.BlockEgressPacketCount != before.BlockEgressPacketCount+1 {
			t.Fatalf("%s: block count %d -> %d, want blocked", c.name, before.BlockEgressPacketCount, after.BlockEgressPacketCount)
		}
		if after.LocalEgressPacketCount != 0 || after.RemoteEgressPacketCount != 0 {
			t.Fatalf("%s (case %d): local %d remote %d, want neither", c.name, i, after.LocalEgressPacketCount, after.RemoteEgressPacketCount)
		}
	}

	// the batch entry, as a hosted device's tun sends
	multi.SetLocalSecurityBypass(true)
	multi.SetBlockActionOverrides([]*BlockActionOverride{allow, allowAll})
	before := multi.PacketStats()
	if sent := multi.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network, [][]byte{MessagePoolCopy(syn)}, 0); sent != 0 {
		t.Fatalf("the batch entry took %d packets to the dropped destination", sent)
	}
	after := multi.PacketStats()
	if after.BlockEgressPacketCount != before.BlockEgressPacketCount+1 || after.LocalEgressPacketCount != 0 {
		t.Fatalf("batch: block %d -> %d, local %d; want blocked and nothing local", before.BlockEgressPacketCount, after.BlockEgressPacketCount, after.LocalEgressPacketCount)
	}

	select {
	case dialed := <-client.localDials:
		t.Fatalf("the local nat dialed %s", dialed)
	default:
	}
}

// The fragment gate decides a fragmented datagram once it is complete, through
// its own route; an allow does not move the dropped datagram local either.
func TestMultiClientNeverRouteLocallyKeepsAllowedFragmentedDropBlocked(t *testing.T) {
	client := newNeverLocalTestClient(t, true)
	multi := client.multi
	multi.SetLocalSecurityBypass(true)
	multi.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{neverLocalTestDroppedUdpIp.String()},
		BlockOverride: &BlockOverride{Block: false},
	}})

	// one byte over the mtu, so two fragments
	payload := make([]byte, DefaultMtu-Ipv4HeaderSizeWithoutExtensions-UdpHeaderSize+1)
	complete := MessagePoolCopy(testingUdp4Packet(
		neverLocalTestSourceIp.String(),
		neverLocalTestDroppedUdpIp.String(),
		neverLocalTestDroppedUdpPort,
		payload,
	))
	fragments, err := fragmentIpv4Packet(complete, DefaultMtu)
	if err != nil || len(fragments) != 2 {
		t.Fatalf("fragments %d err %v, want two", len(fragments), err)
	}
	// the gate reassembles the fragments of one source and takes each
	source := SourceId(NewId())
	for _, fragment := range fragments {
		if !multi.SendPacket(source, protocol.ProvideMode_Network, fragment, 0) {
			MessagePoolReturn(fragment)
		}
	}
	stats := multi.PacketStats()
	if stats.BlockEgressPacketCount != 2 || stats.LocalEgressPacketCount != 0 || stats.RemoteEgressPacketCount != 0 {
		t.Fatalf("block %d local %d remote %d, want the two fragments blocked", stats.BlockEgressPacketCount, stats.LocalEgressPacketCount, stats.RemoteEgressPacketCount)
	}
	select {
	case dialed := <-client.localDials:
		t.Fatalf("the local nat dialed %s", dialed)
	default:
	}
}

func TestMultiClientNeverRouteLocallyBlocksSmtpWithReset(t *testing.T) {
	client := newNeverLocalTestClient(t, true)
	multi := client.multi
	// an allow and the bypass change nothing for port 25
	multi.SetLocalSecurityBypass(true)
	multi.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{"0.0.0.0/0", "::/0"},
		BlockOverride: &BlockOverride{Block: false},
	}})

	for i, destinationIp := range []net.IP{neverLocalTestSmtpPublicIp, neverLocalTestSmtpPrivateIp} {
		if client.send(neverLocalTestSyn(destinationIp, smtpLocalPort)) {
			t.Fatalf("smtp to %s was taken", destinationIp)
		}
		stats := multi.PacketStats()
		if stats.BlockEgressPacketCount != int64(i+1) || stats.LocalEgressPacketCount != 0 {
			t.Fatalf("smtp to %s: block %d local %d, want blocked", destinationIp, stats.BlockEgressPacketCount, stats.LocalEgressPacketCount)
		}
		requireNeverLocalTestReset(t, client.received, destinationIp, smtpLocalPort)
	}

	// the batch entry hands smtp to the same ordered per-packet path
	if sent := multi.SendNativePacketBatch(SourceId(NewId()), protocol.ProvideMode_Network, [][]byte{
		MessagePoolCopy(neverLocalTestSyn(neverLocalTestSmtpPublicIp, smtpLocalPort)),
	}, 0); sent != 0 {
		t.Fatalf("the batch entry took %d smtp packets", sent)
	}
	stats := multi.PacketStats()
	if stats.BlockEgressPacketCount != 3 || stats.LocalEgressPacketCount != 0 {
		t.Fatalf("batch smtp: block %d local %d, want blocked", stats.BlockEgressPacketCount, stats.LocalEgressPacketCount)
	}
	requireNeverLocalTestReset(t, client.received, neverLocalTestSmtpPublicIp, smtpLocalPort)

	select {
	case dialed := <-client.localDials:
		t.Fatalf("the local nat dialed %s", dialed)
	default:
	}
}

// A client that keeps its local route (the default) is unchanged: an allowed
// safety drop and port 25 go to the local nat, which dials them.
func TestMultiClientLocalRouteKeepsAllowedSafetyDropAndSmtpLocal(t *testing.T) {
	client := newNeverLocalTestClient(t, false)
	multi := client.multi
	multi.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{neverLocalTestDroppedIp.String()},
		BlockOverride: &BlockOverride{Block: false},
	}})

	if !client.send(neverLocalTestSyn(neverLocalTestDroppedIp, neverLocalTestDroppedPort)) {
		t.Fatal("the allowed drop was not taken by the local route")
	}
	if stats := multi.PacketStats(); stats.LocalEgressPacketCount != 1 || stats.BlockEgressPacketCount != 0 {
		t.Fatalf("allowed drop: local %d block %d, want routed locally", stats.LocalEgressPacketCount, stats.BlockEgressPacketCount)
	}
	requireNeverLocalTestDial(t, client.localDials, net.JoinHostPort(neverLocalTestDroppedIp.String(), "22"))

	// without the allow, the kill switch (bypass off) blocks it
	multi.SetBlockActionOverrides(nil)
	if client.send(neverLocalTestSyn(neverLocalTestDroppedIp, neverLocalTestDroppedPort)) {
		t.Fatal("the dropped destination was taken without the allow")
	}

	if !client.send(neverLocalTestSyn(neverLocalTestSmtpPublicIp, smtpLocalPort)) {
		t.Fatal("smtp was not taken by the local route")
	}
	if stats := multi.PacketStats(); stats.LocalEgressPacketCount != 2 || stats.BlockEgressPacketCount != 1 {
		t.Fatalf("smtp: local %d block %d, want routed locally", stats.LocalEgressPacketCount, stats.BlockEgressPacketCount)
	}
	requireNeverLocalTestDial(t, client.localDials, net.JoinHostPort(neverLocalTestSmtpPublicIp.String(), "25"))
}

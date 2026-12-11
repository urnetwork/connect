package connect

// The provider-local guard at the provider's real entry point:
// RemoteUserNatProvider.ClientReceive with crafted IpPacketToProvider frames,
// as TestRemoteUserNatProviderEnforcesReversedPolicy drives it. The provider's
// policy is the one DefaultProviderSecurityPolicyWithStats builds, over an
// injected snapshot of the provider host's addresses. The NAT admission hook
// runs synchronously inside ClientReceive, so whether a frame reached the exit
// LocalUserNat is known when ClientReceive returns; the exit's dialer records
// what it would have dialed and refuses, so nothing leaves this host.

import (
	"context"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

type providerLocalEntryRig struct {
	provider *RemoteUserNatProvider
	networks *providerLocalNetworks
	// every packet handed to the exit LocalUserNat, parsed
	admitted []IpPath
	// every upstream address the exit dialed
	dialed chan string
}

func newProviderLocalEntryRig(t *testing.T, cidrs ...string) *providerLocalEntryRig {
	return newProviderLocalEntryRigWithClient(t, NewNoContractClientOob(), nil, cidrs...)
}

// newProviderLocalEntryRig with the provider client's out-of-band control
// `oob`, and `configure`, when set, applied to its settings.
func newProviderLocalEntryRigWithClient(t *testing.T, oob OutOfBandControl, configure func(*ClientSettings), cidrs ...string) *providerLocalEntryRig {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	clientSettings := DefaultClientSettings()
	// Admit every diagnostics frame before its worker runs. A zero-sized
	// channel can still admit when the worker is ready, so it cannot keep
	// providerDiagnosticsMessage readable after ClientReceive publishes.
	clientSettings.SendBufferSettings.SequenceBufferSize = 16
	clientSettings.SendBufferSettings.beforeRunSendSequenceForTest = func(sendSequenceId) {
		<-ctx.Done()
	}
	clientSettings.SendBufferSettings.AckBufferSize = 0
	clientSettings.ReceiveBufferSettings.SequenceBufferSize = 0
	clientSettings.ForwardBufferSettings.SequenceBufferSize = 0
	if configure != nil {
		configure(clientSettings)
	}
	providerClient := NewClient(ctx, NewId(), oob, clientSettings)
	t.Cleanup(func() {
		cancel()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		if err := providerClient.CloseAndWait(closeCtx); err != nil {
			t.Error(err)
		}
	})

	rig := &providerLocalEntryRig{
		dialed: make(chan string, 64),
	}
	natSettings := DefaultLocalUserNatSettings()
	refuse := &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			select {
			case rig.dialed <- address:
			default:
			}
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		},
	}
	natSettings.TcpBufferSettings.DialContextSettings = refuse
	natSettings.UdpBufferSettings.DialContextSettings = refuse
	localUserNat := NewLocalUserNat(ctx, "test-exit", natSettings)
	t.Cleanup(localUserNat.Close)

	read := newTestProviderLocalRead(t, cidrs...)
	rig.networks, _ = newTestProviderLocalNetworks(t, read)
	settings := DefaultRemoteUserNatProviderSettings()
	settings.SecurityPolicyGenerator = func(ctx context.Context, stats *SecurityPolicyStatsCollector) SecurityPolicy {
		return newTestProviderSecurityPolicy(ctx, rig.networks, stats)
	}
	rig.provider = NewRemoteUserNatProvider(providerClient, localUserNat, settings)
	t.Cleanup(rig.provider.Close)
	rig.provider.beforeLocalUserNatAdmissionForTest = func(sourceId Id, packets [][]byte) {
		for _, packet := range packets {
			if ipPath, err := ParseIpPath(packet); err == nil {
				rig.admitted = append(rig.admitted, *ipPath)
			}
		}
	}
	return rig
}

// Reads retained counters after the real callback has published them. The
// publication helper returns nil for an unchanged, already-published sequence.
func (self *providerLocalEntryRig) diagnosticsSnapshot(t *testing.T, sourceId Id) providerSourceDiagnostics {
	t.Helper()
	self.provider.stateLock.Lock()
	defer self.provider.stateLock.Unlock()
	diagnostics := self.provider.sourceDiagnostics[sourceId]
	if diagnostics == nil {
		t.Fatal("provider diagnostics missing")
	}
	if diagnostics.publishedSequence != diagnostics.sequence {
		t.Fatalf("provider diagnostics not published: %+v", diagnostics)
	}
	return *diagnostics
}

// receive hands the provider one consumer packet, a tcp syn or a udp
// datagram, as a public peer's IpPacketToProvider frame.
func (self *providerLocalEntryRig) receive(t *testing.T, source TransferPath, flow *IpPath) {
	t.Helper()
	var packet []byte
	if flow.Protocol == IpProtocolTcp {
		packet = ipOosTcpPacketSequence(flow, tcpFlagSyn, 0x5eed, nil)
	} else {
		packet = ipOosUdpPacket(flow, []byte("query"))
	}
	frame, err := ToFrame(&protocol.IpPacketToProvider{
		IpPacket: &protocol.IpPacket{PacketBytes: packet},
	}, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	self.provider.ClientReceive(source, []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Public})
}

func (self *providerLocalEntryRig) admittedTo(destination string) bool {
	ip := net.ParseIP(destination)
	for _, ipPath := range self.admitted {
		if ipPath.DestinationIp.Equal(ip) {
			return true
		}
	}
	return false
}

// awaitDial waits for the exit to dial address. The timeout only bounds a
// hang: the admission hook has already shown the packet reached the exit.
func (self *providerLocalEntryRig) awaitDial(t *testing.T, address string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case dialed := <-self.dialed:
			if dialed == address {
				return
			}
		case <-deadline:
			t.Fatalf("the exit never dialed %s", address)
		}
	}
}

func providerLocalEntryFlow(protocol IpProtocol, destination string, port int) *IpPath {
	destinationIp := net.ParseIP(destination)
	flow := &IpPath{
		Version:         6,
		Protocol:        protocol,
		SourceIp:        net.ParseIP("fd00::9"),
		SourcePort:      42001,
		DestinationIp:   destinationIp,
		DestinationPort: port,
	}
	if ip4 := destinationIp.To4(); ip4 != nil {
		flow.Version = 4
		flow.SourceIp = net.ParseIP("10.0.0.9").To4()
		flow.DestinationIp = ip4
	}
	return flow
}

// A consumer's frame to the provider's own global IPv6 address, its router
// or its other subnets never reaches the exit LocalUserNat, over tcp or udp,
// and is counted as a provider-local drop, not an incident; an ordinary
// public destination of the same family still egresses.
func TestRemoteUserNatProviderRefusesProviderHostAtClientReceive(t *testing.T) {
	rig := newProviderLocalEntryRig(t, "2001:20:0:1234::10/64", "203.0.113.10/32")
	source := SourceId(NewId())

	blocked := []*IpPath{
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:1234::10", 8080),
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:1234::10", 443),
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:1234::1", 80),
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:12ab::5", 2375),
		providerLocalEntryFlow(IpProtocolUdp, "2001:20:0:1234::1", 53),
		providerLocalEntryFlow(IpProtocolTcp, "203.0.113.10", 8080),
	}
	for i, flow := range blocked {
		flow.SourcePort = 43000 + i
		rig.receive(t, source, flow)
		if rig.admittedTo(flow.DestinationIp.String()) {
			t.Fatalf("%s %s: reached the exit LocalUserNat", flow.Protocol, flow.DestinationHostPort())
		}
	}

	public := providerLocalEntryFlow(IpProtocolTcp, "2001:20::7", 443)
	public.SourcePort = 44000
	rig.receive(t, source, public)
	if !rig.admittedTo("2001:20::7") {
		t.Fatalf("an ordinary public destination did not reach the exit: admitted %v", rig.admitted)
	}
	rig.awaitDial(t, "[2001:20::7]:443")
	if len(rig.admitted) != 1 {
		t.Fatalf("admitted %d packets, want only the public one: %v", len(rig.admitted), rig.admitted)
	}

	reasons := rig.provider.SecurityPolicyReasons(false)
	for _, flow := range blocked {
		if count := reasons[SecurityPolicyReasonProviderLocal][newSecurityDestinationPort(flow)]; count == 0 {
			t.Errorf("%s %s: no provider-local count; reasons = %v", flow.Protocol, flow.DestinationHostPort(), reasons)
		}
	}
	stats := rig.provider.SecurityPolicyStats(false)
	if count := stats[SecurityPolicyResultDrop][newSecurityDestinationPort(blocked[0])]; count == 0 {
		t.Errorf("no drop for the provider's own address: stats = %v", stats)
	}
	if count := stats[SecurityPolicyResultIncident][newSecurityDestinationPort(blocked[0])]; count != 0 {
		t.Errorf("the provider's own address is an incident: stats = %v", stats)
	}
	if diagnostics := rig.diagnosticsSnapshot(t, source.SourceId); diagnostics.blockIngressPacketCount != uint64(len(blocked)) {
		t.Errorf("provider diagnostics = %+v, want %d blocked ingress packets", diagnostics, len(blocked))
	}
}

// With audits on, a provider-local or service anycast destination at the
// provider's real entry point is still a drop that reports no one: a consumer
// cannot know the provider's addresses or the network in front of it, so the
// refusal sends no abuse audit of its source. A non-public destination stays
// an incident, one abuse audit of its source. Every refused packet is counted
// in the source's diagnostics either way.
func TestRemoteUserNatProviderProviderLocalDropReportsNoAbuse(t *testing.T) {
	oob := &peerAuditRecordingOob{}
	rig := newProviderLocalEntryRigWithClient(t, oob, func(settings *ClientSettings) {
		settings.SendPeerAudits = true
		// keep the client key registration out of the recorded control
		settings.beforeClientKeyPublishForTest = func() { <-t.Context().Done() }
	}, "2001:20:0:1234::10/64", "203.0.113.10/32")
	source := SourceId(NewId())

	blocked := []*IpPath{
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:1234::10", 8080),
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:1234::1", 80),
		providerLocalEntryFlow(IpProtocolTcp, "203.0.113.10", 8080),
		// port control and turn anycast, answered by the network in front of
		// the provider
		providerLocalEntryFlow(IpProtocolUdp, "192.0.0.9", 5351),
		providerLocalEntryFlow(IpProtocolUdp, "2001:1::2", 3478),
	}
	for i, flow := range blocked {
		flow.SourcePort = 50000 + i
		rig.receive(t, source, flow)
		if rig.admittedTo(flow.DestinationIp.String()) {
			t.Fatalf("%s %s: reached the exit LocalUserNat", flow.Protocol, flow.DestinationHostPort())
		}
	}
	if packs := oob.recordedPacks(); len(packs) != 0 {
		t.Fatalf("provider-local refusals sent %d abuse audit packs, want none: %+v", len(packs), packs)
	}
	stats := rig.provider.SecurityPolicyStats(false)
	reasons := rig.provider.SecurityPolicyReasons(false)
	for _, flow := range blocked {
		destination := newSecurityDestinationPort(flow)
		if count := reasons[SecurityPolicyReasonProviderLocal][destination]; count == 0 {
			t.Errorf("%s %s: no provider-local count; reasons = %v", flow.Protocol, flow.DestinationHostPort(), reasons)
		}
		if count := stats[SecurityPolicyResultDrop][destination]; count == 0 {
			t.Errorf("%s %s: no drop; stats = %v", flow.Protocol, flow.DestinationHostPort(), stats)
		}
		if count := stats[SecurityPolicyResultIncident][destination]; count != 0 {
			t.Errorf("%s %s: an incident; stats = %v", flow.Protocol, flow.DestinationHostPort(), stats)
		}
	}

	private := providerLocalEntryFlow(IpProtocolTcp, "10.0.0.5", 8081)
	private.SourcePort = 50100
	rig.receive(t, source, private)
	if rig.admittedTo("10.0.0.5") {
		t.Fatal("a private destination reached the exit LocalUserNat")
	}
	packs := oob.recordedPacks()
	if len(packs) != 1 || packs[0].frameCount != 1 || len(packs[0].audits) != 1 {
		t.Fatalf("a not-public incident sent %+v, want one abuse audit alone", packs)
	}
	audit := packs[0].audits[0]
	if reportedId, err := IdFromBytes(audit.PeerId); err != nil || !audit.Abuse || reportedId != source.SourceId {
		t.Fatalf("not-public audit = %v, want an abuse audit of the source", audit)
	}
	if count := rig.provider.SecurityPolicyStats(false)[SecurityPolicyResultIncident][newSecurityDestinationPort(private)]; count == 0 {
		t.Errorf("no incident for the private destination")
	}
	if diagnostics := rig.diagnosticsSnapshot(t, source.SourceId); diagnostics.blockIngressPacketCount != uint64(len(blocked)+1) {
		t.Errorf("provider diagnostics = %+v, want %d blocked ingress packets", diagnostics, len(blocked)+1)
	}
}

// At the provider's real entry point the guard admits what is only next to
// the provider host: a neighbor and the gateway on its shared IPv4 /24, the
// first address past a /28 static block, and a host inside a /40 interface
// prefix but outside the /56 around the provider's address each reach the
// exit LocalUserNat and are dialed, while the host's own addresses, the /28
// block and the /56 stay refused.
func TestRemoteUserNatProviderEgressesInterfaceSubnetNeighbors(t *testing.T) {
	rig := newProviderLocalEntryRig(t, "203.0.113.10/24", "198.51.100.20/28", "2001:20:0:1234::10/40")
	source := SourceId(NewId())

	blocked := []*IpPath{
		providerLocalEntryFlow(IpProtocolTcp, "203.0.113.10", 443),
		providerLocalEntryFlow(IpProtocolTcp, "198.51.100.16", 443),
		providerLocalEntryFlow(IpProtocolTcp, "198.51.100.31", 443),
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:1234::10", 443),
		providerLocalEntryFlow(IpProtocolTcp, "2001:20:0:12ab::5", 443),
	}
	for i, flow := range blocked {
		flow.SourcePort = 51000 + i
		rig.receive(t, source, flow)
		if rig.admittedTo(flow.DestinationIp.String()) {
			t.Fatalf("%s %s: reached the exit LocalUserNat", flow.Protocol, flow.DestinationHostPort())
		}
	}

	neighbors := []struct {
		destination string
		address     string
	}{
		{"203.0.113.11", "203.0.113.11:443"},
		{"203.0.113.1", "203.0.113.1:443"},
		{"198.51.100.32", "198.51.100.32:443"},
		{"2001:20:0:5678::1", "[2001:20:0:5678::1]:443"},
	}
	for i, c := range neighbors {
		flow := providerLocalEntryFlow(IpProtocolTcp, c.destination, 443)
		flow.SourcePort = 51100 + i
		rig.receive(t, source, flow)
		if !rig.admittedTo(c.destination) {
			t.Fatalf("%s did not reach the exit: admitted %v", c.destination, rig.admitted)
		}
		rig.awaitDial(t, c.address)
	}
	if len(rig.admitted) != len(neighbors) {
		t.Fatalf("admitted %d packets, want only the %d neighbors: %v", len(rig.admitted), len(neighbors), rig.admitted)
	}
}

// An observed public address is refused at the entry point as soon as it is
// set, without a new read: the provider's router's public IPv4 address,
// reached by hairpin NAT.
func TestRemoteUserNatProviderRefusesObservedAddressAtClientReceive(t *testing.T) {
	rig := newProviderLocalEntryRig(t, "192.168.1.20/24")
	source := SourceId(NewId())

	before := providerLocalEntryFlow(IpProtocolTcp, "198.51.100.77", 8443)
	before.SourcePort = 45000
	rig.receive(t, source, before)
	if !rig.admittedTo("198.51.100.77") {
		t.Fatal("the router's public address reached nothing before it was observed")
	}
	rig.awaitDial(t, "198.51.100.77:8443")

	rig.networks.setObservedAddresses([]netip.Addr{netip.MustParseAddr("198.51.100.77")})
	after := providerLocalEntryFlow(IpProtocolTcp, "198.51.100.77", 8443)
	after.SourcePort = 45001
	rig.receive(t, source, after)
	if len(rig.admitted) != 1 {
		t.Fatalf("the observed address reached the exit: admitted %v", rig.admitted)
	}
	if count := rig.provider.SecurityPolicyReasons(false)[SecurityPolicyReasonProviderLocal][newSecurityDestinationPort(after)]; count != 1 {
		t.Fatalf("provider-local count = %d, want 1", count)
	}
}

// receivePacket hands the provider one crafted consumer packet.
func (self *providerLocalEntryRig) receivePacket(t *testing.T, source TransferPath, packet []byte) {
	t.Helper()
	frame, err := ToFrame(&protocol.IpPacketToProvider{
		IpPacket: &protocol.IpPacket{PacketBytes: packet},
	}, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	self.provider.ClientReceive(source, []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Public})
}

// ICMP echo and UDP reach the provider host no more than TCP does: echo
// requests to its own addresses of both families, and DNS to its router and
// to tailscale's MagicDNS, never reach the exit LocalUserNat, while an echo to
// an ordinary public destination does.
func TestRemoteUserNatProviderRefusesProviderHostIcmpAndUdp(t *testing.T) {
	rig := newProviderLocalEntryRig(t, "2a01:4f8:c17:1234::10/64", "203.0.113.10/32")
	source := SourceId(NewId())

	rig.receivePacket(t, source, testingIcmp6EchoPacket("fd00::9", "2a01:4f8:c17:1234::10", 1, 1, []byte("ping")))
	rig.receivePacket(t, source, testingIcmp6EchoPacket("fd00::9", "2a01:4f8:c17:1234::1", 2, 1, []byte("ping")))
	rig.receivePacket(t, source, testingIcmp4EchoPacket("10.0.0.9", "203.0.113.10", 3, 1, []byte("ping")))
	for i, destination := range []string{"2a01:4f8:c17:1234::1", "100.100.100.100", "203.0.113.10"} {
		flow := providerLocalEntryFlow(IpProtocolUdp, destination, 53)
		flow.SourcePort = 48000 + i
		rig.receive(t, source, flow)
	}
	if len(rig.admitted) != 0 {
		t.Fatalf("packets to the provider host reached the exit: %v", rig.admitted)
	}

	rig.receivePacket(t, source, testingIcmp4EchoPacket("10.0.0.9", "198.51.100.77", 4, 1, []byte("ping")))
	if !rig.admittedTo("198.51.100.77") || len(rig.admitted) != 1 {
		t.Fatalf("an echo to an ordinary public destination did not reach the exit: admitted %v", rig.admitted)
	}
	if diagnostics := rig.diagnosticsSnapshot(t, source.SourceId); diagnostics.blockIngressPacketCount != 6 {
		t.Fatalf("provider diagnostics = %+v, want 6 blocked ingress packets", diagnostics)
	}
}

// Every kind of interface the provider host has counts, up to the same
// widths: a physical link's global prefix, a vpn tun or utun with a public
// address, a wireguard interface's address and a docker bridge with a public
// IPv6 prefix are refused as provider-local drops, while the rest of the
// wireguard interface's public /24 stays public, as any interface's wider
// IPv4 subnet does. tailscale's, docker's default bridge and loopback are in
// blocks the public rule refuses as incidents for every relationship but a
// same-network one. A same-network peer still reaches all of them.
func TestProviderRefusesEveryInterfaceKind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	read := newTestProviderLocalRead(t,
		// en0: slaac on the provider's /64
		"2001:20:0:1234::10/64",
		// utun3: a vpn with a public address on a point-to-point /32
		"198.51.100.77/32",
		// wg0: a wireguard interface on a public /24
		"203.0.113.1/24",
		// docker: a bridge with a routed public IPv6 prefix
		"2001:20:0:2000::1/80",
		// tailscale0, docker0, lo
		"100.64.0.5/32",
		"fd00:5::5/128",
		"172.17.0.1/16",
		"127.0.0.1/8",
		"::1/128",
	)
	networks, _ := newTestProviderLocalNetworks(t, read)
	stats := DefaultSecurityPolicyStatsCollector()
	policy := newTestProviderSecurityPolicy(ctx, networks, stats)

	sourcePort := 49000
	for _, c := range []struct {
		destination string
		result      SecurityPolicyResult
		reason      SecurityPolicyReason
	}{
		{"2001:20:0:1234::10", SecurityPolicyResultDrop, SecurityPolicyReasonProviderLocal},
		{"2001:20:0:1234::1", SecurityPolicyResultDrop, SecurityPolicyReasonProviderLocal},
		{"198.51.100.77", SecurityPolicyResultDrop, SecurityPolicyReasonProviderLocal},
		{"203.0.113.1", SecurityPolicyResultDrop, SecurityPolicyReasonProviderLocal},
		{"2001:20:0:2000::2", SecurityPolicyResultDrop, SecurityPolicyReasonProviderLocal},
		{"203.0.113.200", SecurityPolicyResultAllow, SecurityPolicyReasonUnknown},
		{"100.64.0.6", SecurityPolicyResultIncident, SecurityPolicyReasonNotPublic},
		{"fd00:5::6", SecurityPolicyResultIncident, SecurityPolicyReasonNotPublic},
		{"172.17.0.2", SecurityPolicyResultIncident, SecurityPolicyReasonNotPublic},
		{"127.0.0.1", SecurityPolicyResultIncident, SecurityPolicyReasonNotPublic},
		{"::1", SecurityPolicyResultIncident, SecurityPolicyReasonNotPublic},
	} {
		version := 6
		if net.ParseIP(c.destination).To4() != nil {
			version = 4
		}
		path := testEgressPath(version, c.destination)
		sourcePort += 1
		path.SourcePort = sourcePort
		path.DestinationPort = 8080
		if r, _ := policy.InspectIngress(protocol.ProvideMode_Public, path, nil); r != c.result {
			t.Errorf("%s = %s, want %s", c.destination, r, c.result)
		}
		if c.result != SecurityPolicyResultAllow {
			if count := stats.Reasons(false)[c.reason][newSecurityDestinationPort(path)]; count == 0 {
				t.Errorf("%s: no %s count", c.destination, c.reason)
			}
		}
		path.SourcePort += 1000
		if r, _ := policy.InspectIngress(protocol.ProvideMode_Network, path, nil); r != SecurityPolicyResultAllow {
			t.Errorf("%s from a same-network peer = %s, want allow", c.destination, r)
		}
	}
}

// A relayed client never reaches link-local through a provider, over either
// family: the cloud metadata endpoint 169.254.169.254 and the rest of
// 169.254.0.0/16, IPv6 link-local fe80::/10 and the metadata endpoint's IPv6
// identity fd00:ec2::254 (unique local) are not public, so ClientReceive
// refuses them as not-public incidents before the exit LocalUserNat, over tcp
// and udp, while public destinations of both families still egress. This is
// the provider side of the owner's decision of 2026-12-05 that the apps'
// own traffic to 169.254.169.254 follows the rest of link-local around the
// tunnel: a provider on a cloud host is held here whatever the host's
// firewall allows.
func TestRemoteUserNatProviderRefusesLinkLocalAndMetadataAtClientReceive(t *testing.T) {
	rig := newProviderLocalEntryRig(t, "203.0.113.10/32")
	source := SourceId(NewId())

	blocked := []*IpPath{
		providerLocalEntryFlow(IpProtocolTcp, "169.254.169.254", 80),
		providerLocalEntryFlow(IpProtocolUdp, "169.254.169.254", 80),
		providerLocalEntryFlow(IpProtocolTcp, "169.254.1.1", 443),
		providerLocalEntryFlow(IpProtocolTcp, "fe80::1", 80),
		providerLocalEntryFlow(IpProtocolUdp, "fe80::1", 5353),
		providerLocalEntryFlow(IpProtocolTcp, "fd00:ec2::254", 80),
		providerLocalEntryFlow(IpProtocolUdp, "fd00:ec2::254", 80),
	}
	for i, flow := range blocked {
		flow.SourcePort = 46000 + i
		rig.receive(t, source, flow)
		if rig.admittedTo(flow.DestinationIp.String()) {
			t.Fatalf("%s %s: reached the exit LocalUserNat", flow.Protocol, flow.DestinationHostPort())
		}
	}
	if len(rig.admitted) != 0 {
		t.Fatalf("link-local reached the exit: admitted %v", rig.admitted)
	}

	for i, c := range []struct {
		destination string
		address     string
	}{
		{destination: "198.51.100.7", address: "198.51.100.7:443"},
		{destination: "2001:20::7", address: "[2001:20::7]:443"},
	} {
		public := providerLocalEntryFlow(IpProtocolTcp, c.destination, 443)
		public.SourcePort = 47000 + i
		rig.receive(t, source, public)
		if !rig.admittedTo(c.destination) {
			t.Fatalf("the public %s did not reach the exit: admitted %v", c.destination, rig.admitted)
		}
		rig.awaitDial(t, c.address)
	}

	reasons := rig.provider.SecurityPolicyReasons(false)
	stats := rig.provider.SecurityPolicyStats(false)
	for _, flow := range blocked {
		destination := newSecurityDestinationPort(flow)
		if count := reasons[SecurityPolicyReasonNotPublic][destination]; count == 0 {
			t.Errorf("%s %s: no not-public count; reasons = %v", flow.Protocol, flow.DestinationHostPort(), reasons)
		}
		if count := stats[SecurityPolicyResultIncident][destination]; count == 0 {
			t.Errorf("%s %s: no incident; stats = %v", flow.Protocol, flow.DestinationHostPort(), stats)
		}
	}
}

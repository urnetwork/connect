package connect

// A hosted device's multi client (MultiClientSettings.NeverRouteLocally) sends
// no traffic of its own from the host: no port, protocol, destination or rule
// moves a flow onto the local route, and its local nat has no egress, so even
// a path that reached the nat would dial nothing (LocalUserNatSettings.NoEgress).
// Every flow is either blocked or offered to the provider network.
//
// The tests drive the real send entry points (SendPacket and the native batch
// entry a hosted device's tun uses) with the client role's default security
// policy and an empty generator, so nothing reaches a provider. The local nat's
// configured dialer is a spy: it records every address it is asked to dial and
// refuses it, so a dial is counted and sent nowhere. A client that keeps its
// local route (the default) is pinned unchanged beside them.

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The tunnel-side sources of the crafted packets.
var (
	neverLocalSweepSourceIp4 = net.ParseIP("10.0.0.20")
	neverLocalSweepSourceIp6 = net.ParseIP("fd00::20")
)

type neverLocalSweepDestination struct {
	name string
	ip   net.IP
	// public to the security policy (ip_security_public.go)
	public bool
}

// Public addresses (the documentation block 203.0.113.0/24 and the globally
// reachable 2001:3::/32), then loopback, private, link-local, the metadata
// address, shared address space, unique-local and v6 link-local.
var neverLocalSweepDestinations = []neverLocalSweepDestination{
	{name: "public v4", ip: net.ParseIP("203.0.113.10"), public: true},
	{name: "public v6", ip: net.ParseIP("2001:3::10"), public: true},
	{name: "loopback v4", ip: net.ParseIP("127.0.0.1")},
	{name: "loopback v6", ip: net.ParseIP("::1")},
	{name: "private 10/8", ip: net.ParseIP("10.0.0.10")},
	{name: "private 172.16/12", ip: net.ParseIP("172.16.0.10")},
	{name: "private 192.168/16", ip: net.ParseIP("192.168.1.10")},
	{name: "link local v4", ip: net.ParseIP("169.254.0.10")},
	{name: "link local metadata", ip: net.ParseIP("169.254.169.254")},
	{name: "shared address space", ip: net.ParseIP("100.64.0.10")},
	{name: "unique local v6", ip: net.ParseIP("fd00::10")},
	{name: "link local v6", ip: net.ParseIP("fe80::10")},
}

// SMTP, the ports the port policy passes (80/tcp, 443, 853, 53/udp), and the
// ports it drops: privileged ports outside its allow list, dns over tcp,
// http over udp and the bittorrent ports.
var neverLocalSweepPorts = []int{25, 22, 53, 80, 443, 445, 853, 6881, 21, 23, 110, 135, 139, 143, 389, 1337, 2710, 6969, 9337}

// Whether the client role's policy lets a flow to a public destination go to a
// provider. Everything else in the sweep is dropped, or is SMTP's port 25.
func neverLocalSweepPublicAllowed(ipProtocol IpProtocol, port int) bool {
	switch ipProtocol {
	case IpProtocolTcp:
		return port == 80 || port == 443 || port == 853
	case IpProtocolUdp:
		return port == 53 || port == 443 || port == 853
	default:
		return false
	}
}

// The override shapes a device can hold, over one destination or every
// destination.
type neverLocalSweepOverrides struct {
	name      string
	overrides func(destination net.IP) []*BlockActionOverride
}

var neverLocalSweepOverrideSets = []neverLocalSweepOverrides{
	{name: "no override", overrides: func(net.IP) []*BlockActionOverride { return nil }},
	{name: "allow", overrides: func(destination net.IP) []*BlockActionOverride {
		return []*BlockActionOverride{{
			OverrideId:    NewId(),
			Hosts:         []string{destination.String()},
			BlockOverride: &BlockOverride{Block: false},
		}}
	}},
	{name: "local route", overrides: func(destination net.IP) []*BlockActionOverride {
		return []*BlockActionOverride{{
			OverrideId:    NewId(),
			Hosts:         []string{destination.String()},
			RouteOverride: &RouteOverride{Local: true},
		}}
	}},
	{name: "allow and local route", overrides: func(destination net.IP) []*BlockActionOverride {
		return []*BlockActionOverride{{
			OverrideId:    NewId(),
			Hosts:         []string{destination.String()},
			BlockOverride: &BlockOverride{Block: false},
			RouteOverride: &RouteOverride{Local: true},
		}}
	}},
	{name: "allow every destination", overrides: func(net.IP) []*BlockActionOverride {
		return []*BlockActionOverride{{
			OverrideId:    NewId(),
			Hosts:         []string{"0.0.0.0/0", "::/0"},
			BlockOverride: &BlockOverride{Block: false},
		}}
	}},
	{name: "allow and route every destination locally", overrides: func(net.IP) []*BlockActionOverride {
		return []*BlockActionOverride{{
			OverrideId:    NewId(),
			Hosts:         []string{"0.0.0.0/0", "::/0"},
			BlockOverride: &BlockOverride{Block: false},
			RouteOverride: &RouteOverride{Local: true},
		}}
	}},
}

type neverLocalSweepClient struct {
	multi *RemoteUserNatMultiClient
	// every address the configured local dialer was asked to dial
	dialCount atomic.Int64
	dials     chan string
	// copies of the packets delivered back to the tunnel
	received chan []byte
	source   TransferPath
}

// A multi client with the client role's default security policy and an empty
// generator. The configured local dialer is the spy.
func newNeverLocalSweepClient(t *testing.T, neverLocal bool, configure ...func(*MultiClientSettings)) *neverLocalSweepClient {
	t.Helper()
	client := &neverLocalSweepClient{
		dials:    make(chan string, 1024),
		received: make(chan []byte, 1024),
		source:   SourceId(NewId()),
	}
	settings := DefaultMultiClientSettings()
	settings.EventEpoch = 10 * time.Millisecond
	settings.HeartbeatInterval = 0
	settings.ProviderProbe = false
	settings.IpAssocSettings = nil
	settings.NeverRouteLocally = neverLocal
	settings.SecurityPolicyGenerator = DefaultSecurityPolicyWithStats
	settings.LocalDialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			client.dialCount.Add(1)
			select {
			case client.dials <- address:
			default:
			}
			return nil, errors.New("the test dials nothing")
		},
	}
	for _, apply := range configure {
		apply(settings)
	}
	client.multi = NewRemoteUserNatMultiClient(
		context.Background(),
		&testingEmptyMultiClientGenerator{},
		func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
			// borrowed for the call
			select {
			case client.received <- append([]byte(nil), packet...):
			default:
			}
		},
		protocol.ProvideMode_Public,
		settings,
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := client.multi.CloseAndWait(ctx); err != nil {
			t.Errorf("join the multi client: %v", err)
		}
	})
	return client
}

// One crafted packet from the tunnel to the destination, v4 or v6 by the
// destination: a tcp syn, or a short plaintext udp datagram.
func neverLocalSweepPacket(ipProtocol IpProtocol, destination net.IP, destinationPort int, sourcePort int, syn bool, payload []byte) []byte {
	var network gopacket.NetworkLayer
	var serializable gopacket.SerializableLayer
	if destination.To4() != nil {
		ip := &layers.IPv4{
			Version: 4,
			TTL:     64,
			SrcIP:   neverLocalSweepSourceIp4.To4(),
			DstIP:   destination.To4(),
		}
		if ipProtocol == IpProtocolTcp {
			ip.Protocol = layers.IPProtocolTCP
		} else {
			ip.Protocol = layers.IPProtocolUDP
		}
		network, serializable = ip, ip
	} else {
		ip := &layers.IPv6{
			Version:  6,
			HopLimit: 64,
			SrcIP:    neverLocalSweepSourceIp6.To16(),
			DstIP:    destination.To16(),
		}
		if ipProtocol == IpProtocolTcp {
			ip.NextHeader = layers.IPProtocolTCP
		} else {
			ip.NextHeader = layers.IPProtocolUDP
		}
		network, serializable = ip, ip
	}
	var transport gopacket.SerializableLayer
	if ipProtocol == IpProtocolTcp {
		tcp := &layers.TCP{
			SrcPort: layers.TCPPort(sourcePort),
			DstPort: layers.TCPPort(destinationPort),
			SYN:     syn,
			Seq:     1,
			Window:  65535,
		}
		tcp.SetNetworkLayerForChecksum(network)
		transport = tcp
	} else {
		udp := &layers.UDP{
			SrcPort: layers.UDPPort(sourcePort),
			DstPort: layers.UDPPort(destinationPort),
		}
		udp.SetNetworkLayerForChecksum(network)
		transport = udp
	}
	buffer := gopacket.NewSerializeBuffer()
	if err := gopacket.SerializeLayers(
		buffer,
		gopacket.SerializeOptions{ComputeChecksums: true, FixLengths: true},
		serializable,
		transport,
		gopacket.Payload(payload),
	); err != nil {
		panic(err)
	}
	return append([]byte(nil), buffer.Bytes()...)
}

// Sends one packet through SendPacket, or through the native batch entry, and
// returns the change of the local and block counters.
func (self *neverLocalSweepClient) send(packet []byte, batch bool) (localCount int64, blockCount int64) {
	before := self.multi.PacketStats()
	pooled := MessagePoolCopy(packet)
	if batch {
		// takes every packet, accepted or not
		self.multi.SendNativePacketBatch(self.source, protocol.ProvideMode_Network, [][]byte{pooled}, 0)
	} else if !self.multi.SendPacket(self.source, protocol.ProvideMode_Network, pooled, 0) {
		MessagePoolReturn(pooled)
	}
	after := self.multi.PacketStats()
	return after.LocalEgressPacketCount - before.LocalEgressPacketCount,
		after.BlockEgressPacketCount - before.BlockEgressPacketCount
}

func (self *neverLocalSweepClient) requireNoDial(t *testing.T) {
	t.Helper()
	if count := self.dialCount.Load(); count != 0 {
		select {
		case address := <-self.dials:
			t.Fatalf("the local nat dialed %d times, first %s", count, address)
		default:
			t.Fatalf("the local nat dialed %d times", count)
		}
	}
}

// Takes the packets delivered back to the tunnel so far, which must hold a tcp
// reset from the destination. A reset is delivered within the send call.
func (self *neverLocalSweepClient) requireReset(t *testing.T, name string, destination net.IP, destinationPort int, sourcePort int) {
	t.Helper()
	for {
		select {
		case packet := <-self.received:
			ipPath, err := ParseIpPath(packet)
			if err == nil && ipPath.Protocol == IpProtocolTcp && ipPath.Rst &&
				ipPath.SourceIp.Equal(destination) && ipPath.SourcePort == destinationPort &&
				ipPath.DestinationPort == sourcePort {
				return
			}
		default:
			t.Fatalf("%s: no tcp reset from %s port %d to port %d was delivered", name, destination, destinationPort, sourcePort)
		}
	}
}

// The invariant: across every destination class, tcp and udp, the sweep's
// ports, every override shape and the local security bypass on and off,
// through both send entries, a client with no local route never sends a packet
// to its local route and never dials, and each flow is blocked or offered to the
// provider network: blocked when the destination is not public, when it is
// SMTP's port 25, or when the port policy drops it, and offered to a provider
// otherwise.
func TestMultiClientNeverRouteLocallyHasNoLocalTraffic(t *testing.T) {
	client := newNeverLocalSweepClient(t, true)
	multi := client.multi

	sourcePort := 20000
	sendCount := 0
	for _, batch := range []bool{false, true} {
		for _, bypass := range []bool{false, true} {
			multi.SetLocalSecurityBypass(bypass)
			for _, overrideSet := range neverLocalSweepOverrideSets {
				for _, destination := range neverLocalSweepDestinations {
					multi.SetBlockActionOverrides(overrideSet.overrides(destination.ip))
					for _, ipProtocol := range []IpProtocol{IpProtocolTcp, IpProtocolUdp} {
						for _, port := range neverLocalSweepPorts {
							sourcePort += 1
							var packet []byte
							if ipProtocol == IpProtocolTcp {
								packet = neverLocalSweepPacket(ipProtocol, destination.ip, port, sourcePort, true, nil)
							} else {
								packet = neverLocalSweepPacket(ipProtocol, destination.ip, port, sourcePort, false, []byte("hello"))
							}
							localCount, blockCount := client.send(packet, batch)
							sendCount += 1
							allowed := destination.public && neverLocalSweepPublicAllowed(ipProtocol, port)
							if localCount != 0 || (allowed && blockCount != 0) || (!allowed && blockCount != 1) {
								t.Fatalf(
									"batch %t bypass %t %s, %s %v port %d: local %d block %d, want no local and %s",
									batch, bypass, overrideSet.name, destination.name, ipProtocol, port, localCount, blockCount,
									map[bool]string{true: "offered to a provider", false: "blocked"}[allowed],
								)
							}
						}
					}
				}
			}
		}
	}
	if stats := multi.PacketStats(); stats.LocalEgressPacketCount != 0 {
		t.Fatalf("%d packets went to the local route", stats.LocalEgressPacketCount)
	}
	client.requireNoDial(t)
	if sendCount != 2*2*len(neverLocalSweepOverrideSets)*len(neverLocalSweepDestinations)*2*len(neverLocalSweepPorts) {
		t.Fatalf("the sweep sent %d packets", sendCount)
	}
}

// The policy hint path: once a flow to a destination looked like unsanctioned
// encrypted traffic, later flows to it are handled as that drop from their first
// packet. With no local route they are blocked and refused, under the bypass
// and an allow and local route for every destination, and never sent locally.
func TestMultiClientNeverRouteLocallyHasNoLocalTrafficAfterPolicyHint(t *testing.T) {
	client := newNeverLocalSweepClient(t, true)
	multi := client.multi
	multi.SetLocalSecurityBypass(true)
	multi.SetBlockActionOverrides(neverLocalSweepOverrideSets[len(neverLocalSweepOverrideSets)-1].overrides(nil))

	destination := net.ParseIP("203.0.113.60")
	const destinationPort = 50000
	// the policy inspects the first segments and decides the flow on the third
	// encrypted one, which is refused
	client.send(neverLocalSweepPacket(IpProtocolTcp, destination, destinationPort, 46001, true, nil), false)
	client.send(neverLocalSweepPacket(IpProtocolTcp, destination, destinationPort, 46001, false, encryptedPayload(512)), false)
	client.send(neverLocalSweepPacket(IpProtocolTcp, destination, destinationPort, 46001, false, encryptedPayload(512)), false)
	if localCount, blockCount := client.send(neverLocalSweepPacket(IpProtocolTcp, destination, destinationPort, 46001, false, encryptedPayload(512)), false); localCount != 0 || blockCount != 1 {
		t.Fatalf("deciding segment: local %d block %d, want blocked", localCount, blockCount)
	}
	client.requireReset(t, "deciding segment", destination, destinationPort, 46001)

	// the app's later flows to the destination, through both entries
	for i, batch := range []bool{false, true, false, true} {
		localCount, blockCount := client.send(neverLocalSweepPacket(IpProtocolTcp, destination, destinationPort, 46002+i, true, nil), batch)
		if localCount != 0 || blockCount != 1 {
			t.Fatalf("later flow %d: local %d block %d, want blocked", i, localCount, blockCount)
		}
		client.requireReset(t, "later flow", destination, destinationPort, 46002+i)
	}
	if stats := multi.PacketStats(); stats.LocalEgressPacketCount != 0 {
		t.Fatalf("%d packets went to the local route", stats.LocalEgressPacketCount)
	}
	client.requireNoDial(t)
}

// SMTP's port 25, which a client otherwise always routes locally, has no route
// on a client with no local route: to every destination class, under the bypass
// and an allow and local route for every destination, through both entries, it
// is blocked and refused with a reset, and nothing is dialed.
func TestMultiClientNeverRouteLocallyBlocksSmtpToEveryDestination(t *testing.T) {
	client := newNeverLocalSweepClient(t, true)
	multi := client.multi
	multi.SetLocalSecurityBypass(true)
	multi.SetBlockActionOverrides(neverLocalSweepOverrideSets[len(neverLocalSweepOverrideSets)-1].overrides(nil))

	sourcePort := 47000
	for _, batch := range []bool{false, true} {
		for _, destination := range neverLocalSweepDestinations {
			sourcePort += 1
			localCount, blockCount := client.send(neverLocalSweepPacket(IpProtocolTcp, destination.ip, smtpLocalPort, sourcePort, true, nil), batch)
			if localCount != 0 || blockCount != 1 {
				t.Fatalf("batch %t smtp to %s: local %d block %d, want blocked", batch, destination.name, localCount, blockCount)
			}
			client.requireReset(t, "smtp to "+destination.name, destination.ip, smtpLocalPort, sourcePort)
		}
	}
	if stats := multi.PacketStats(); stats.LocalEgressPacketCount != 0 {
		t.Fatalf("%d packets went to the local route", stats.LocalEgressPacketCount)
	}
	client.requireNoDial(t)
}

// A client that keeps its local route is unchanged: SMTP's port 25 goes to the
// local route for every destination class, with the kill switch on (bypass off)
// and no override, and its local nat dials each destination.
func TestMultiClientLocalRouteKeepsSmtpLocalToEveryDestination(t *testing.T) {
	client := newNeverLocalSweepClient(t, false)

	sourcePort := 48000
	for i, destination := range neverLocalSweepDestinations {
		sourcePort += 1
		localCount, blockCount := client.send(neverLocalSweepPacket(IpProtocolTcp, destination.ip, smtpLocalPort, sourcePort, true, nil), false)
		if localCount != 1 || blockCount != 0 {
			t.Fatalf("smtp to %s: local %d block %d, want routed locally", destination.name, localCount, blockCount)
		}
		want := net.JoinHostPort(destination.ip.String(), "25")
		deadline := time.After(5 * time.Second)
		for dialed := ""; dialed != want; {
			select {
			case dialed = <-client.dials:
			case <-deadline:
				t.Fatalf("smtp %d to %s: the local nat did not dial %s", i, destination.name, want)
			}
		}
	}
}

// Construction: a client with no local route builds its local nat with no
// egress, whose tcp and udp dials refuse with ErrNatNoEgress and never reach the
// configured dialer, and whose echo flows open no socket. A client that keeps
// its local route dials through the configured dialer, as before.
func TestMultiClientNeverRouteLocallyBuildsNatWithNoEgress(t *testing.T) {
	for _, neverLocal := range []bool{true, false} {
		client := newNeverLocalSweepClient(t, neverLocal)
		natSettings := client.multi.localUserNat.settings
		if natSettings.NoEgress != neverLocal || natSettings.IcmpBufferSettings.noEgress != neverLocal {
			t.Fatalf("never local %t: nat no egress %t, echo no egress %t", neverLocal, natSettings.NoEgress, natSettings.IcmpBufferSettings.noEgress)
		}
		for _, dial := range []func(context.Context, string, string) (net.Conn, error){
			natSettings.TcpBufferSettings.DialContext,
			natSettings.UdpBufferSettings.DialContext,
		} {
			for _, network := range []string{"tcp", "udp"} {
				before := client.dialCount.Load()
				conn, err := dial(context.Background(), network, "198.51.100.3:25")
				if conn != nil {
					conn.Close()
					t.Fatalf("never local %t: a %s dial connected", neverLocal, network)
				}
				reached := client.dialCount.Load() != before
				if neverLocal && (!errors.Is(err, ErrNatNoEgress) || reached) {
					t.Fatalf("a %s dial of the nat with no egress: err %v, reached the configured dialer %t", network, err, reached)
				}
				if !neverLocal && !reached {
					t.Fatalf("a %s dial of a client with a local route did not reach the configured dialer", network)
				}
			}
		}
	}
}

// A nat with no egress refuses every tcp and udp dial, whatever dialer and proxy
// its buffer settings name, without calling them.
func TestLocalUserNatNoEgressRefusesEveryDial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dialCount := atomic.Int64{}
	spy := &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCount.Add(1)
			return nil, errors.New("the test dials nothing")
		},
	}
	settings := DefaultLocalUserNatSettings()
	udpSettings, tcpSettings := *settings.UdpBufferSettings, *settings.TcpBufferSettings
	udpSettings.DialContextSettings, tcpSettings.DialContextSettings = spy, spy
	udpSettings.ProxySettings, tcpSettings.ProxySettings = testProxySettings(), testProxySettings()
	settings.UdpBufferSettings, settings.TcpBufferSettings = &udpSettings, &tcpSettings
	settings.NoEgress = true
	localUserNat := NewLocalUserNat(ctx, "no egress", settings)
	defer localUserNat.Close()

	natSettings := localUserNat.settings
	if natSettings.TcpBufferSettings.ProxySettings != nil || natSettings.UdpBufferSettings.ProxySettings != nil {
		t.Fatal("the nat with no egress kept a proxy")
	}
	for _, address := range []string{"198.51.100.3:443", "127.0.0.1:25", "[fd00::10]:53", "169.254.169.254:80"} {
		for _, network := range []string{"tcp", "udp"} {
			for _, connectSettings := range []*ConnectSettings{&natSettings.TcpBufferSettings.ConnectSettings, &natSettings.UdpBufferSettings.ConnectSettings} {
				conn, err := connectSettings.DialContext(ctx, network, address)
				if conn != nil {
					conn.Close()
				}
				if !errors.Is(err, ErrNatNoEgress) {
					t.Fatalf("%s %s: err %v, want the nat's refusal", network, address, err)
				}
			}
		}
	}
	if count := dialCount.Load(); count != 0 {
		t.Fatalf("the configured dialer was called %d times", count)
	}
	// the caller's settings are its own
	if settings.UdpBufferSettings.DialContextSettings != spy || settings.TcpBufferSettings.ProxySettings == nil {
		t.Fatal("the nat changed the caller's settings")
	}
}

// A nat with no egress opens no echo socket: its echo flows end without asking
// the platform for one. A nat with egress asks, as before.
func TestLocalUserNatNoEgressOpensNoEchoSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	natIcmpSettings := func(noEgress bool) *IcmpBufferSettings {
		settings := DefaultLocalUserNatSettings()
		settings.NoEgress = noEgress
		localUserNat := NewLocalUserNat(ctx, "echo", settings)
		defer localUserNat.Close()
		return localUserNat.settings.IcmpBufferSettings
	}
	runEchoFlow := func(icmpSettings *IcmpBufferSettings) int64 {
		askedCount := atomic.Int64{}
		settings := *icmpSettings
		settings.Log = NewNoopLogger()
		settings.newEgressForTest = func(context.Context, int, net.IP, *IcmpBufferSettings) (icmpEgress, error) {
			askedCount.Add(1)
			// fail soft, so the flow ends here either way
			return nil, errors.New("the test backend opens nothing")
		}
		sequence := NewIcmpSequence(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {},
			SourceId(NewId()), protocol.ProvideMode_Public, 4,
			net.IPv4(10, 0, 0, 1).To4(), 7, net.IPv4(198, 51, 100, 3).To4(), &settings)
		if sequence == nil {
			t.Fatal("could not admit an echo flow")
		}
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			sequence.Run()
		}()
		select {
		case <-runDone:
		case <-ctx.Done():
			t.Fatal("the echo flow did not end")
		}
		return askedCount.Load()
	}
	if count := runEchoFlow(natIcmpSettings(true)); count != 0 {
		t.Fatalf("a nat with no egress asked for an echo socket %d times", count)
	}
	if count := runEchoFlow(natIcmpSettings(false)); count != 1 {
		t.Fatalf("a nat with egress asked for an echo socket %d times, expected once", count)
	}
}

// The first port 25 packet a client with no local route refuses calls
// NeverLocalSmtpAttempt once, with nothing of the packet. Later port 25
// packets within its interval, to any destination and through either entry,
// are blocked as before and call nothing more.
func TestMultiClientNeverRouteLocallySmtpAttemptCallsOnce(t *testing.T) {
	attemptCount := atomic.Int64{}
	client := newNeverLocalSweepClient(t, true, func(settings *MultiClientSettings) {
		settings.NeverLocalSmtpAttempt = func() {
			attemptCount.Add(1)
		}
	})

	sourcePort := 49000
	for i, destination := range neverLocalSweepDestinations {
		for _, batch := range []bool{false, true} {
			sourcePort += 1
			localCount, blockCount := client.send(neverLocalSweepPacket(IpProtocolTcp, destination.ip, smtpLocalPort, sourcePort, true, nil), batch)
			if localCount != 0 || blockCount != 1 {
				t.Fatalf("smtp %d to %s: local %d block %d, want blocked", i, destination.name, localCount, blockCount)
			}
			if count := attemptCount.Load(); count != 1 {
				t.Fatalf("smtp %d to %s: the attempt was called %d times, want once", i, destination.name, count)
			}
		}
	}
	client.requireNoDial(t)
}

// A client with no local route that lives on reports a repeated port 25
// attempt: the first refused packet NeverLocalSmtpAttemptInterval or more
// after the last call calls NeverLocalSmtpAttempt again, and every packet is
// blocked throughout. Before, a client called it once in its life, so its host
// never learned of an attempt that repeated on it (a hosted proxy warns its
// network first and bans it on a repeat).
func TestMultiClientNeverRouteLocallySmtpAttemptRepeatsAfterInterval(t *testing.T) {
	attemptCount := atomic.Int64{}
	client := newNeverLocalSweepClient(t, true, func(settings *MultiClientSettings) {
		settings.NeverLocalSmtpAttempt = func() {
			attemptCount.Add(1)
		}
		settings.NeverLocalSmtpAttemptInterval = time.Hour
	})
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := atomic.Pointer[time.Time]{}
	now.Store(&start)
	client.multi.neverLocalSmtpAttemptNowForTest = func() time.Time {
		return *now.Load()
	}

	destination := neverLocalSweepDestinations[0]
	sourcePort := 52000
	sendAt := func(offset time.Duration, wantCount int64) {
		t.Helper()
		at := start.Add(offset)
		now.Store(&at)
		for _, batch := range []bool{false, true} {
			sourcePort += 1
			localCount, blockCount := client.send(neverLocalSweepPacket(IpProtocolTcp, destination.ip, smtpLocalPort, sourcePort, true, nil), batch)
			if localCount != 0 || blockCount != 1 {
				t.Fatalf("smtp at +%s: local %d block %d, want blocked", offset, localCount, blockCount)
			}
		}
		if count := attemptCount.Load(); count != wantCount {
			t.Fatalf("smtp at +%s: the attempt was called %d times, want %d", offset, count, wantCount)
		}
	}
	sendAt(0, 1)
	sendAt(59*time.Minute, 1)
	sendAt(time.Hour, 2)
	sendAt(time.Hour+time.Minute, 2)
	sendAt(3*time.Hour, 3)
	client.requireNoDial(t)
}

// A nonpositive NeverLocalSmtpAttemptInterval calls NeverLocalSmtpAttempt
// once per client, however long after it a port 25 packet is refused.
func TestMultiClientNeverRouteLocallySmtpAttemptNonpositiveIntervalCallsOnce(t *testing.T) {
	attemptCount := atomic.Int64{}
	client := newNeverLocalSweepClient(t, true, func(settings *MultiClientSettings) {
		settings.NeverLocalSmtpAttempt = func() {
			attemptCount.Add(1)
		}
		settings.NeverLocalSmtpAttemptInterval = 0
	})
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := atomic.Pointer[time.Time]{}
	now.Store(&start)
	client.multi.neverLocalSmtpAttemptNowForTest = func() time.Time {
		return *now.Load()
	}

	destination := neverLocalSweepDestinations[0]
	for i, offset := range []time.Duration{0, time.Hour, 24 * time.Hour, 365 * 24 * time.Hour} {
		at := start.Add(offset)
		now.Store(&at)
		if localCount, blockCount := client.send(neverLocalSweepPacket(IpProtocolTcp, destination.ip, smtpLocalPort, 53000+i, true, nil), false); localCount != 0 || blockCount != 1 {
			t.Fatalf("smtp at +%s: local %d block %d, want blocked", offset, localCount, blockCount)
		}
	}
	if count := attemptCount.Load(); count != 1 {
		t.Fatalf("the attempt was called %d times, want once", count)
	}
}

// Nothing but port 25 over tcp calls NeverLocalSmtpAttempt: blocked and allowed
// flows of every other port, and udp to port 25, call nothing.
func TestMultiClientNeverRouteLocallyOtherTrafficCallsNoSmtpAttempt(t *testing.T) {
	attemptCount := atomic.Int64{}
	client := newNeverLocalSweepClient(t, true, func(settings *MultiClientSettings) {
		settings.NeverLocalSmtpAttempt = func() {
			attemptCount.Add(1)
		}
	})
	client.multi.SetBlockActionOverrides(neverLocalSweepOverrideSets[len(neverLocalSweepOverrideSets)-1].overrides(nil))

	sourcePort := 50000
	for _, destination := range neverLocalSweepDestinations {
		for _, port := range neverLocalSweepPorts {
			sourcePort += 1
			if port != smtpLocalPort {
				client.send(neverLocalSweepPacket(IpProtocolTcp, destination.ip, port, sourcePort, true, nil), false)
			}
			client.send(neverLocalSweepPacket(IpProtocolUdp, destination.ip, port, sourcePort, false, []byte("hello")), false)
		}
	}
	if count := attemptCount.Load(); count != 0 {
		t.Fatalf("other traffic called the smtp attempt %d times", count)
	}
}

// A client that keeps its local route routes port 25 locally and never calls
// NeverLocalSmtpAttempt.
func TestMultiClientLocalRouteSmtpCallsNoAttempt(t *testing.T) {
	attemptCount := atomic.Int64{}
	client := newNeverLocalSweepClient(t, false, func(settings *MultiClientSettings) {
		settings.NeverLocalSmtpAttempt = func() {
			attemptCount.Add(1)
		}
	})
	sourcePort := 51000
	for _, destination := range neverLocalSweepDestinations {
		sourcePort += 1
		if localCount, _ := client.send(neverLocalSweepPacket(IpProtocolTcp, destination.ip, smtpLocalPort, sourcePort, true, nil), false); localCount != 1 {
			t.Fatalf("smtp to %s was not routed locally", destination.name)
		}
	}
	if count := attemptCount.Load(); count != 0 {
		t.Fatalf("a client with a local route called the smtp attempt %d times", count)
	}
}

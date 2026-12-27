package connect

// With the local security bypass on (the kill switch off), what the port and
// address rules refuse stays inside the tunnel's rules, except a program's own
// protocol on its tcp port (ip_security_local_route.go).
//
// The tests drive the real send entries (SendPacket, its fragment gate and the
// native batch entry a device's tun uses) with the client role's default
// security policy and an empty generator, so nothing reaches a provider. The
// local nat's dialer and echo egress are spies that open nothing, so a listed
// address is never sent to: its flows end in this process.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The Fetch standard's bad ports (fetch.spec.whatwg.org/#port-blocking, read
// 2026-12-26), the independent source the table is checked against. Chromium's
// list lacks 4190 and 6679, and no list differs below 1024.
var fetchBadPorts = []int{
	0, 1, 7, 9, 11, 13, 15, 17, 19, 20, 21, 22, 23, 25, 37, 42, 43, 53, 69, 77,
	79, 87, 95, 101, 102, 103, 104, 109, 110, 111, 113, 115, 117, 119, 123, 135,
	137, 139, 143, 161, 179, 389, 427, 465, 512, 513, 514, 515, 526, 530, 531,
	532, 540, 548, 554, 556, 563, 587, 601, 636, 989, 990, 993, 995, 1719, 1720,
	1723, 2049, 3659, 4045, 4190, 5060, 5061, 6000, 6566, 6665, 6666, 6667, 6668,
	6669, 6679, 6697, 10080,
}

func TestLocalRouteTcpPortsMatchTheFetchStandard(t *testing.T) {
	want := []int{}
	for _, port := range fetchBadPorts {
		// 0 is no port, 25 has its own rule, 53 is dns, and any program may
		// use 1024 and above for anything
		if 0 < port && port < 1024 && port != smtpLocalPort && port != 53 {
			want = append(want, port)
		}
	}
	if !slices.Equal(localRouteTcpPorts, want) {
		t.Fatalf("ports %v, want %v", localRouteTcpPorts, want)
	}
}

type localRouteTestDestination struct {
	name string
	ip   net.IP
	// on the address list, so every flow to it is refused
	listed bool
}

// A public address the port rule alone judges, and an address of the generated
// list, in both families.
func localRouteTestDestinations(t *testing.T) []localRouteTestDestination {
	t.Helper()
	destinations := []localRouteTestDestination{
		{name: "public v4", ip: net.ParseIP("203.0.113.10")},
		{name: "public v6", ip: net.ParseIP("2001:3::10")},
	}
	for i := range cfaaBlockedPrefixCount {
		lo, _ := cfaaRangeAt(i)
		ip := net.IPv4(byte(lo>>24), byte(lo>>16), byte(lo>>8), byte(lo))
		if isPublicUnicast(ip) {
			destinations = append(destinations, localRouteTestDestination{name: "listed v4", ip: ip, listed: true})
			break
		}
	}
	for i := range cfaaBlockedPrefix6Count {
		ip := net.IP(cfaaBlockedPrefix6Data[i*32 : i*32+16])
		if cfaaBlockedIp6([16]byte(ip)) && isPublicUnicast(ip) {
			destinations = append(destinations, localRouteTestDestination{name: "listed v6", ip: ip, listed: true})
			break
		}
	}
	if len(destinations) != 4 {
		t.Fatalf("the generated list gave %d destinations", len(destinations))
	}
	return destinations
}

// A client that keeps its local route, as on the user's own device. Neither its
// dialer nor its echo egress opens a socket.
func newLocalRouteTestClient(t *testing.T, bypass bool, configure ...func(*MultiClientSettings)) *neverLocalSweepClient {
	t.Helper()
	client := newNeverLocalSweepClient(t, false, append([]func(*MultiClientSettings){func(settings *MultiClientSettings) {
		settings.EnableIcmp = true
	}}, configure...)...)
	client.multi.localUserNat.settings.IcmpBufferSettings.newEgressForTest = func(context.Context, int, net.IP, *IcmpBufferSettings) (icmpEgress, error) {
		return nil, errors.New("the test opens nothing")
	}
	client.multi.SetLocalSecurityBypass(bypass)
	return client
}

func localRouteTestPacket(ipProtocol IpProtocol, destination net.IP, port int, sourcePort int) []byte {
	if ipProtocol == IpProtocolTcp {
		return neverLocalSweepPacket(ipProtocol, destination, port, sourcePort, true, nil)
	}
	return neverLocalSweepPacket(ipProtocol, destination, port, sourcePort, false, []byte("hello"))
}

// Takes the packets delivered back to the tunnel so far. A refusal is delivered
// within the send call.
func (self *neverLocalSweepClient) takeReceived() [][]byte {
	packets := [][]byte{}
	for {
		select {
		case packet := <-self.received:
			packets = append(packets, packet)
		default:
			return packets
		}
	}
}

// Requires an icmp port unreachable from the destination to the app.
func (self *neverLocalSweepClient) requireUnreachable(t *testing.T, name string, destination net.IP) {
	t.Helper()
	packets := self.takeReceived()
	if len(packets) != 1 {
		t.Fatalf("%s: %d packets were delivered, want one icmp unreachable", name, len(packets))
	}
	packet := packets[0]
	if destination.To4() != nil {
		ipProtocol, sourceIp, _, transport, ok := parseIpv4(packet)
		if !ok || ipProtocol != ipProtocolNumberIcmp4 || !sourceIp.Equal(destination) || transport[0] != 3 || transport[1] != 3 {
			t.Fatalf("%s: the delivered packet is no icmp port unreachable", name)
		}
	} else if packet[6] != byte(ipProtocolNumberIcmp6) || !net.IP(packet[8:24]).Equal(destination) ||
		packet[Ipv6HeaderSize] != 1 || packet[Ipv6HeaderSize+1] != 4 {
		t.Fatalf("%s: the delivered packet is no icmpv6 port unreachable", name)
	}
}

// Waits for the local nat's dial of the destination.
func (self *neverLocalSweepClient) requireDial(t *testing.T, name string, destination net.IP, port int) {
	t.Helper()
	want := netip.AddrPortFrom(netip.MustParseAddr(destination.String()), uint16(port)).String()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case dialed := <-self.dials:
			if dialed == want {
				return
			}
		case <-deadline:
			t.Fatalf("%s: the local nat did not dial %s", name, want)
		}
	}
}

type localRouteTestFlow struct {
	ipProtocol IpProtocol
	port       int
}

// Flows the port rule refuses that are no program's own protocol: tcp on a port
// that is not in the table, dns over tcp, and udp whatever its port.
var localRouteTestRefusedFlows = []localRouteTestFlow{
	{IpProtocolTcp, 53}, {IpProtocolTcp, 81}, {IpProtocolTcp, 88}, {IpProtocolTcp, 444},
	{IpProtocolTcp, 445}, {IpProtocolTcp, 631}, {IpProtocolTcp, 873}, {IpProtocolTcp, 1023},
	{IpProtocolTcp, 1337}, {IpProtocolTcp, 2710}, {IpProtocolTcp, 6881}, {IpProtocolTcp, 6969},
	{IpProtocolTcp, 9337},
	{IpProtocolUdp, 21}, {IpProtocolUdp, 22}, {IpProtocolUdp, 25}, {IpProtocolUdp, 80},
	{IpProtocolUdp, 81}, {IpProtocolUdp, 88}, {IpProtocolUdp, 161}, {IpProtocolUdp, 587},
	{IpProtocolUdp, 6881}, {IpProtocolUdp, 6969},
}

// Flows only the address rule refuses, to a listed address: on ports the port
// rule lets through, and on the ports above 1023 of the table's sources.
var localRouteTestListedFlows = []localRouteTestFlow{
	{IpProtocolTcp, 80}, {IpProtocolTcp, 443}, {IpProtocolTcp, 853}, {IpProtocolTcp, 3478},
	{IpProtocolTcp, 5060}, {IpProtocolTcp, 6667}, {IpProtocolTcp, 8443}, {IpProtocolTcp, 10080},
	{IpProtocolUdp, 53}, {IpProtocolUdp, 123}, {IpProtocolUdp, 443}, {IpProtocolUdp, 500},
	{IpProtocolUdp, 3478}, {IpProtocolUdp, 19302}, {IpProtocolUdp, 50000},
}

func localRouteTestFlowsRefused(destination localRouteTestDestination) []localRouteTestFlow {
	if destination.listed {
		return slices.Concat(localRouteTestRefusedFlows, localRouteTestListedFlows)
	}
	return localRouteTestRefusedFlows
}

// With the bypass on, each refused flow that is no program's own protocol is
// blocked and refused to the app at once, in both families, through both send
// entries, and dials nothing.
func TestLocalRouteBlocksRefusedFlowsWithBypass(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	sourcePort := 20000
	for _, batch := range []bool{false, true} {
		for _, destination := range localRouteTestDestinations(t) {
			for _, flow := range localRouteTestFlowsRefused(destination) {
				sourcePort += 1
				localCount, blockCount := client.send(localRouteTestPacket(flow.ipProtocol, destination.ip, flow.port, sourcePort), batch)
				if localCount != 0 || blockCount != 1 {
					t.Errorf("batch %t %s %v port %d: local %d block %d, want blocked", batch, destination.name, flow.ipProtocol, flow.port, localCount, blockCount)
					client.takeReceived()
				} else if flow.ipProtocol == IpProtocolTcp {
					client.requireReset(t, destination.name, destination.ip, flow.port, sourcePort)
				} else {
					client.requireUnreachable(t, destination.name, destination.ip)
				}
			}
		}
	}
	if !t.Failed() {
		client.requireNoDial(t)
	}
}

// A fragmented datagram takes its route once it is complete, on its own path.
func TestLocalRouteBlocksRefusedFragmentsWithBypass(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	for _, destination := range localRouteTestDestinations(t) {
		for _, port := range []int{80, 6881} {
			complete := MessagePoolCopy(neverLocalSweepPacket(IpProtocolUdp, destination.ip, port, 30000+port, false, make([]byte, DefaultMtu)))
			var fragments [][]byte
			var err error
			if destination.ip.To4() != nil {
				fragments, err = fragmentIpv4Packet(complete, DefaultMtu)
			} else {
				fragments, err = fragmentIpv6Packet(complete, DefaultMtu)
			}
			if err != nil || len(fragments) != 2 {
				t.Fatalf("%s port %d: %d fragments, err %v, want two", destination.name, port, len(fragments), err)
			}
			before := client.multi.PacketStats()
			for _, fragment := range fragments {
				if !client.multi.SendPacket(client.source, protocol.ProvideMode_Network, fragment, 0) {
					MessagePoolReturn(fragment)
				}
			}
			after := client.multi.PacketStats()
			localCount := after.LocalEgressPacketCount - before.LocalEgressPacketCount
			blockCount := after.BlockEgressPacketCount - before.BlockEgressPacketCount
			if localCount != 0 || blockCount != 2 {
				t.Errorf("%s port %d: local %d block %d, want the two fragments blocked", destination.name, port, localCount, blockCount)
				client.takeReceived()
				continue
			}
			client.requireUnreachable(t, destination.name, destination.ip)
		}
	}
}

// An echo request has no port. To a listed address it is blocked; to any other
// address it is offered to a provider, as before.
func TestLocalRouteBlocksEchoToListedAddressWithBypass(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	for i, destination := range localRouteTestDestinations(t) {
		var packet []byte
		if destination.ip.To4() != nil {
			packet = testingIcmp4EchoPacket(neverLocalSweepSourceIp4.String(), destination.ip.String(), 100+i, 1, []byte("hello"))
		} else {
			packet = testingIcmp6EchoPacket(neverLocalSweepSourceIp6.String(), destination.ip.String(), 100+i, 1, []byte("hello"))
		}
		for _, batch := range []bool{false, true} {
			localCount, blockCount := client.send(packet, batch)
			if localCount != 0 || (blockCount == 1) != destination.listed {
				t.Errorf("batch %t echo to %s: local %d block %d", batch, destination.name, localCount, blockCount)
			}
		}
	}
}

// Every port of both transports, against the real rules: what they refuse takes
// the local route only on the table's tcp ports, to any address.
func TestRefusedPortsTakeLocalRouteOnlyFromTheTable(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	detector := newCfaaDetector(DefaultCfaaSecurityPolicySettings())
	for _, destination := range localRouteTestDestinations(t) {
		ip, version := destination.ip, 6
		if ip4 := ip.To4(); ip4 != nil {
			ip, version = ip4, 4
		}
		localPorts := []int{}
		for _, ipProtocol := range []IpProtocol{IpProtocolTcp, IpProtocolUdp} {
			for port := range 65536 {
				verdict, reason := detector.inspectReason(ip, port, ipProtocol, version)
				if verdict != cfaaDrop {
					continue
				}
				_, _, block, local, reject, _ := client.multi.securityRoute(
					SecurityPolicyResultDrop,
					securityDecision{reason: reason},
					&IpPath{Version: version, Protocol: ipProtocol, SourceIp: neverLocalSweepSourceIp4, SourcePort: 40000, DestinationIp: ip, DestinationPort: port},
					true,
					false,
					nil,
				)
				if local == block || block != reject {
					t.Fatalf("%s %v port %d: block %t local %t reject %t", destination.name, ipProtocol, port, block, local, reject)
				}
				if local {
					if ipProtocol != IpProtocolTcp {
						t.Fatalf("%s: %v port %d took the local route", destination.name, ipProtocol, port)
					}
					localPorts = append(localPorts, port)
				}
			}
		}
		want := []int{}
		for _, port := range localRouteTcpPorts {
			// these the port rule lets through, so only a listed address refuses them
			if destination.listed || !slices.Contains([]int{123, 465, 587, 993, 995}, port) {
				want = append(want, port)
			}
		}
		if !slices.Equal(localPorts, want) {
			t.Fatalf("%s: tcp ports %v took the local route, want %v", destination.name, localPorts, want)
		}
	}
}

// Unchanged with the bypass on: a program's own protocol leaves from the device,
// to a listed address too, and so does smtp's port 25.
func TestLocalRouteKeepsProgramsOwnProtocols(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	sourcePort := 20000
	for _, batch := range []bool{false, true} {
		for _, destination := range localRouteTestDestinations(t) {
			ports := []int{20, 21, 22, 23, smtpLocalPort, 43, 110, 119, 143, 179, 389, 554, 636, 989, 990}
			if destination.listed {
				ports = append(ports, 465, 587, 993, 995)
			}
			for _, port := range ports {
				sourcePort += 1
				localCount, blockCount := client.send(localRouteTestPacket(IpProtocolTcp, destination.ip, port, sourcePort), batch)
				if localCount != 1 || blockCount != 0 {
					t.Fatalf("batch %t %s tcp port %d: local %d block %d, want routed locally", batch, destination.name, port, localCount, blockCount)
				}
				client.requireDial(t, destination.name, destination.ip, port)
			}
		}
	}
}

// Unchanged with the bypass on: what the rules let through is offered to a
// provider, neither blocked nor sent from the device: web, dns, mail, calls and
// common udp services.
func TestLocalRouteLeavesAllowedFlowsToProviders(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	flows := []localRouteTestFlow{
		{IpProtocolTcp, 80}, {IpProtocolTcp, 443}, {IpProtocolTcp, 465}, {IpProtocolTcp, 587},
		{IpProtocolTcp, 853}, {IpProtocolTcp, 993}, {IpProtocolTcp, 995}, {IpProtocolTcp, 5060},
		{IpProtocolTcp, 8080}, {IpProtocolTcp, 8443},
		{IpProtocolUdp, 53}, {IpProtocolUdp, 123}, {IpProtocolUdp, 443}, {IpProtocolUdp, 500},
		{IpProtocolUdp, 3074}, {IpProtocolUdp, 3478}, {IpProtocolUdp, 4500}, {IpProtocolUdp, 5060},
		{IpProtocolUdp, 19302}, {IpProtocolUdp, 51820},
	}
	sourcePort := 20000
	for _, batch := range []bool{false, true} {
		for _, destination := range localRouteTestDestinations(t)[:2] {
			for _, flow := range flows {
				sourcePort += 1
				localCount, blockCount := client.send(localRouteTestPacket(flow.ipProtocol, destination.ip, flow.port, sourcePort), batch)
				if localCount != 0 || blockCount != 0 {
					t.Fatalf("batch %t %s %v port %d: local %d block %d, want offered to a provider", batch, destination.name, flow.ipProtocol, flow.port, localCount, blockCount)
				}
			}
		}
	}
	client.requireNoDial(t)
}

// Unchanged with the bypass on: the user's own rule decides. A local route or an
// allow of the destination, by address or by subnet, sends a refused flow from
// the device, and a block keeps it blocked.
func TestLocalRouteRuleOfTheUserRoutesRefusedFlows(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	sourcePort := 20000
	for _, batch := range []bool{false, true} {
		for _, destination := range localRouteTestDestinations(t) {
			for _, overrideSet := range neverLocalSweepOverrideSets[1:] {
				client.multi.SetBlockActionOverrides(overrideSet.overrides(destination.ip))
				for _, flow := range []localRouteTestFlow{{IpProtocolTcp, 81}, {IpProtocolTcp, 6969}, {IpProtocolUdp, 80}} {
					sourcePort += 1
					localCount, blockCount := client.send(localRouteTestPacket(flow.ipProtocol, destination.ip, flow.port, sourcePort), batch)
					if localCount != 1 || blockCount != 0 {
						t.Fatalf("batch %t %s %s %v port %d: local %d block %d, want routed locally", batch, overrideSet.name, destination.name, flow.ipProtocol, flow.port, localCount, blockCount)
					}
					client.requireDial(t, destination.name, destination.ip, flow.port)
				}
			}
			client.multi.SetBlockActionOverrides([]*BlockActionOverride{{
				OverrideId:    NewId(),
				Hosts:         []string{destination.ip.String()},
				BlockOverride: &BlockOverride{Block: true},
			}})
			for _, port := range []int{22, 81, 443} {
				sourcePort += 1
				if localCount, blockCount := client.send(localRouteTestPacket(IpProtocolTcp, destination.ip, port, sourcePort), batch); localCount != 0 || blockCount != 1 {
					t.Fatalf("batch %t block rule %s port %d: local %d block %d, want blocked", batch, destination.name, port, localCount, blockCount)
				}
			}
		}
	}
}

// Unchanged with the bypass off (the kill switch on): every refused flow is
// blocked, a program's own protocol too, and nothing is delivered to the app.
// Port 25 keeps its own route.
func TestLocalRouteBypassOffBlocksEveryRefusedFlow(t *testing.T) {
	client := newLocalRouteTestClient(t, false)
	sourcePort := 20000
	for _, batch := range []bool{false, true} {
		for _, destination := range localRouteTestDestinations(t) {
			flows := append(localRouteTestFlowsRefused(destination),
				localRouteTestFlow{IpProtocolTcp, 21}, localRouteTestFlow{IpProtocolTcp, 22}, localRouteTestFlow{IpProtocolTcp, 143})
			for _, flow := range flows {
				sourcePort += 1
				localCount, blockCount := client.send(localRouteTestPacket(flow.ipProtocol, destination.ip, flow.port, sourcePort), batch)
				if localCount != 0 || blockCount != 1 {
					t.Fatalf("batch %t %s %v port %d: local %d block %d, want blocked", batch, destination.name, flow.ipProtocol, flow.port, localCount, blockCount)
				}
			}
			if packets := client.takeReceived(); len(packets) != 0 {
				t.Fatalf("batch %t %s: %d packets were delivered to the app", batch, destination.name, len(packets))
			}
		}
	}
	client.requireNoDial(t)
}

// Unchanged: a destination that is not public never leaves from here, on any
// port, with the bypass on. A platform keeps the local network out of the tunnel.
func TestLocalRouteNeverTakesLocalNetworkDestinations(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	sourcePort := 20000
	for _, destination := range neverLocalSweepDestinations {
		if destination.public {
			continue
		}
		for _, port := range []int{22, 80, 81, 443, 445, 631} {
			for _, ipProtocol := range []IpProtocol{IpProtocolTcp, IpProtocolUdp} {
				sourcePort += 1
				localCount, blockCount := client.send(localRouteTestPacket(ipProtocol, destination.ip, port, sourcePort), false)
				if localCount != 0 || blockCount != 1 {
					t.Fatalf("%s %v port %d: local %d block %d, want blocked", destination.name, ipProtocol, port, localCount, blockCount)
				}
			}
		}
	}
	client.requireNoDial(t)
}

// The activity names a refused flow as blocked by the port or the address rule,
// so an app can offer the user a rule for it.
func TestRefusedFlowIsReportedBlocked(t *testing.T) {
	client := newLocalRouteTestClient(t, true)
	actions := make(chan []*BlockAction, 64)
	unsub := client.multi.AddBlockActionCallback(func(blockActions []*BlockAction) {
		actions <- blockActions
	})
	defer unsub()

	for i, destination := range localRouteTestDestinations(t) {
		client.send(localRouteTestPacket(IpProtocolTcp, destination.ip, 81, 20000+i), false)
		want := BlockActionReasonSecurityPort
		if destination.listed {
			want = BlockActionReasonSecurityIp
		}
		addr, _ := ipAssocAddr(destination.ip)
		deadline := time.After(5 * time.Second)
		for reported := false; !reported; {
			select {
			case blockActions := <-actions:
				for _, action := range blockActions {
					if !slices.Contains(action.Ips, addr) {
						continue
					}
					reported = true
					if !action.Block || action.Local || action.Reason != want {
						t.Fatalf("%s: block %t local %t reason %q, want blocked by %q", destination.name, action.Block, action.Local, action.Reason, want)
					}
				}
			case <-deadline:
				t.Fatalf("%s: no action was reported", destination.name)
			}
		}
	}
}

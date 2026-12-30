// Address lifetime and activity across whole and fragmented tunnel datagrams.
package connect

import (
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The final unmap retires a pending send even if the address is immediately
// mapped again. A new send under the new holder still gets a working flow.
func TestTunnelNatLastUnmapDuringEgress(t *testing.T) {
	for _, fragments := range []bool{false, true} {
		for _, remap := range []bool{false, true} {
			local, remote, _ := tunnelNatPortsTestAddrs(false)
			nat := NewTunnelNat()
			nat.ports.random = &tunnelNatPortsTestDraws{}
			hold := func() func() {
				t.Helper()
				unmap, err := nat.Map([]netip.Addr{local})
				if err != nil {
					t.Fatal(err)
				}
				return unmap
			}
			release := hold()
			datagram := func() []byte {
				return tunnelNatTestPacketWithPorts(t, "udp", local, 40000, remote, 443, make([]byte, 1200))
			}
			reply := func(packet []byte) []byte {
				return tunnelNatTestPacketWithPorts(t, "udp", remote, 443, tunnelNatTestLeftAddr(t, packet), tunnelNatTestSourcePort(t, packet), nil)
			}
			initial := datagram()
			if !nat.Egress(initial) {
				t.Fatal("opening send refused")
			}
			oldReply := reply(initial)
			entered, resume := make(chan struct{}), make(chan struct{})
			nat.ports.beforeEgressLockForTest = func() {
				close(entered)
				<-resume
			}
			pending := datagram()
			first, last := tunnelNatTestIpv4Fragments(t, pending, 1024, 1)
			sent := make(chan bool, 1)
			go func() {
				if fragments {
					sent <- nat.egressFragments(pending, [][]byte{first, last}) == tunnelNatEgressLeft
				} else {
					sent <- nat.Egress(pending)
				}
			}()
			<-entered
			release()
			if remap {
				release = hold()
			}
			close(resume)
			if <-sent || len(nat.ports.flows) != 0 || len(nat.ports.returns) != 0 || nat.Return(oldReply) {
				t.Fatalf("retired send survived, fragments %v, remap %v", fragments, remap)
			}
			nat.ports.beforeEgressLockForTest = nil
			if !remap {
				release = hold()
			}
			fresh := datagram()
			if !nat.Egress(fresh) || !nat.Return(reply(fresh)) || nat.Return(oldReply) {
				t.Fatal("new mapping did not isolate its flow")
			}
			release()
		}
	}
}

// A pending fragment may never be joined to a fragment of the next holder.
func TestTunnelNatFragmentGeneration(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
		nat := NewTunnelNat()
		firstOwner, err := nat.Map([]netip.Addr{local})
		if err != nil {
			t.Fatal(err)
		}
		whole := tunnelNatTestPacketWithPorts(t, "udp", local, 40000, remote, 443, make([]byte, 1200))
		var first, last []byte
		if ipv6 {
			first, last = tunnelNatTestIpv6Fragments(whole, 1024)
		} else {
			first, last = tunnelNatTestIpv4Fragments(t, whole, 1024, 1)
		}
		gate := &ipFragmentGate{}
		submit := func(packet []byte) bool {
			t.Helper()
			mapping, ok := nat.admitFragment(packet)
			if !ok {
				t.Fatal("unheld fragment")
			}
			result := gate.processMapped(mapping, TransferPath{}, TransferKey{}, protocol.ProvideMode_Network, MessagePoolCopy(packet))
			defer returnIpFragmentProcessResult(result)
			return result.packet != nil
		}
		if submit(first) {
			t.Fatal("first fragment completed alone")
		}
		firstOwner()
		secondOwner, err := nat.Map([]netip.Addr{local})
		if err != nil {
			t.Fatal(err)
		}
		if submit(last) || !submit(first) {
			t.Fatalf("fragments crossed holders for ipv6 %v", ipv6)
		}
		secondOwner()
		gate.close()
	}
}

// A completed fragment group counts like one whole return. Only the first
// fragment updates activity, even across a batch flush and path lookups.
func TestTunnelNatFragmentReturnActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, batch := range []bool{false, true} {
			for _, ipv6 := range []bool{false, true} {
				local, remote, _ := tunnelNatPortsTestAddrs(ipv6)
				nat, entry := tunnelNatPortsTestScriptedNat(t, local)
				client := &RemoteUserNatMultiClient{settings: &MultiClientSettings{TunnelNat: nat}}
				flow := func(port uint16) (*tunnelNatPortFlow, []byte) {
					t.Helper()
					out := tunnelNatTestPacketWithPorts(t, "udp", local, port, remote, 443, nil)
					if !nat.Egress(out) {
						t.Fatal("opening send refused")
					}
					for _, f := range nat.ports.flows {
						if f.key.local.port == port {
							return f, tunnelNatTestPacketWithPorts(t, "udp", remote, 443, entry, f.port, make([]byte, 1200))
						}
					}
					t.Fatal("missing flow")
					return nil, nil
				}
				fragmented, datagram := flow(40001)
				whole, control := flow(40002)
				path, err := ParseIpPath(datagram)
				if err != nil {
					t.Fatal(err)
				}
				deliver := func(packet []byte) bool {
					if batch {
						return client.tunnelNatIngressFragment(path, packet) && len(client.tunnelNatIngressPackets([][]byte{packet})) == 1
					}
					_, ok := client.tunnelNatIngress(path.Reverse(), packet)
					return ok
				}
				split := func() ([]byte, []byte) {
					if ipv6 {
						return tunnelNatTestIpv6Fragments(datagram, 1024)
					}
					return tunnelNatTestIpv4Fragments(t, datagram, 1024, 1)
				}
				for range 2 {
					time.Sleep(3 * time.Minute)
					first, last := split()
					now := time.Now()
					if !deliver(first) || !nat.Return(append([]byte(nil), control...)) {
						t.Fatalf("active reply refused, batch %v ipv6 %v", batch, ipv6)
					}
					if !fragmented.replied || fragmented.activeTime != now || fragmented.evictionRank(now, &nat.ports.settings) != whole.evictionRank(now, &nat.ports.settings) {
						t.Fatal("fragment group did not keep the flow active")
					}
					time.Sleep(time.Second)
					if !deliver(last) || nat.ReturnPath(path) == path || fragmented.activeTime != now {
						t.Fatal("later fragment or path lookup changed activity")
					}
				}
				time.Sleep(nat.ports.settings.UdpIdleTimeout)
				first, _ := split()
				if deliver(first) || nat.Return(control) {
					t.Fatal("idle return survived")
				}
			}
		}
	})
}

// Distinct idle timers, eviction policy and sweep frequency follow the owner.
func TestTunnelNatOwnerLifetimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, remote, _ := tunnelNatPortsTestAddrs(false)
		config := DefaultTunnelNatSettings()
		config.TcpIdleTimeout, config.TcpCloseTimeout = time.Second, time.Second
		config.UdpIdleTimeout, config.DnsAnsweredTimeout = time.Second, time.Second
		config.SweepInterval, config.TcpReapTimeout = time.Second, time.Second
		short := NewTunnelNatWithSettings(config)
		normal := NewTunnelNatWithSettings(&TunnelNatSettings{})
		owners := []*TunnelNat{short, normal}
		for _, nat := range owners {
			if _, err := nat.Map([]netip.Addr{local}); err != nil {
				t.Fatal(err)
			}
			for _, port := range []uint16{53, 443} {
				udp := tunnelNatTestPacketWithPorts(t, "udp", local, 30001, remote, port, nil)
				if !nat.Egress(udp) || !nat.Return(tunnelNatTestPacketWithPorts(t, "udp", remote, port, tunnelNatTestLeftAddr(t, udp), tunnelNatTestSourcePort(t, udp), nil)) {
					t.Fatal("datagram refused")
				}
				tcp := tunnelNatPortsTestSegment(t, local, 30002, remote, port, tcpFlagSyn, 1)
				if !nat.Egress(tcp) {
					t.Fatal("connection refused")
				}
				if port == 53 && !nat.Egress(tunnelNatPortsTestSegment(t, local, 30002, remote, port, tcpFlagRst, 2)) {
					t.Fatal("reset refused")
				}
			}
		}
		time.Sleep(time.Second)
		for _, nat := range owners {
			for _, flow := range nat.ports.flows {
				if flow.expired(time.Now(), &nat.ports.settings) != (nat == short) {
					t.Fatal("wrong idle lifetime")
				}
				if flow.replied && (flow.evictionRank(time.Now(), &nat.ports.settings) == tunnelNatPortLiveRank) != (nat == normal) {
					t.Fatal("wrong idle rank")
				}
			}
			if !nat.Egress(tunnelNatTestPacketWithPorts(t, "udp", local, 30003, remote, 443, nil)) {
				t.Fatal("sweep refused")
			}
		}
		if len(short.ports.flows) != 1 || len(normal.ports.flows) != 5 {
			t.Fatalf("after sweeps, short %d normal %d", len(short.ports.flows), len(normal.ports.flows))
		}
	})
}

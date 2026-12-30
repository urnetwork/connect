package connect

// An IPv6 atomic fragment, a Fragment header with offset 0 and no more
// fragments (RFC 6946), leaves the tunnel nat as a whole packet with an
// identification drawn from the keyed permutation of the fragment generator
// (ip_tunnel_scrub.go), never the one its stack wrote.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// A packet with a stack's atomic Fragment header, identification id, after
// its base header.
func tunnelNatTestAtomicFragment(packet []byte, id uint32) []byte {
	header := make([]byte, ipv6FragmentHeaderSize)
	binary.BigEndian.PutUint32(header[4:8], id)
	return tunnelNatTestWithIpv6Header(packet, ipv6NextHeaderFragment, header)
}

// Whether two identifications are alike or neighbours, as a counter's are.
func tunnelNatTestIdsRelated(a uint32, b uint32) bool {
	return a == b || a+1 == b || b+1 == a
}

// Two atomic fragments, from flows with the stack's neighbouring
// identifications, leave from their flows' addresses and ports byte for byte
// as a stack builds them but for their identifications, which are drawn:
// unrelated to each other and to the stack's. The flows' replies come back.
func TestTunnelNatAtomicFragmentsDrawTheirIdentification(t *testing.T) {
	local, remote, _ := tunnelNatPortsTestAddrs(true)
	tunnelNat := tunnelNatPortsTestNat(t, local)
	stackIds := []uint32{0x01020304, 0x01020305}
	ids := []uint32{}
	for i, stackId := range stackIds {
		localPort := uint16(tunnelNatTestLocalPort + i)
		packet := tunnelNatTestAtomicFragment(tunnelNatTestPacketWithPorts(t, "udp", local, localPort, remote, 53, nil), stackId)
		if !tunnelNat.Egress(packet) {
			t.Fatalf("atomic fragment %d: egress refused", i)
		}
		entry := tunnelNatTestLeftAddr(t, packet)
		udpAt := Ipv6HeaderSize + ipv6FragmentHeaderSize
		port := binary.BigEndian.Uint16(packet[udpAt : udpAt+2])
		if port < tunnelNatTestPortFirst {
			t.Fatalf("atomic fragment %d left from port %d, outside the dynamic range", i, port)
		}
		id := tunnelNatTestFragmentId(packet)
		assertTunnelNatPacket(t, packet, tunnelNatTestAtomicFragment(tunnelNatTestPacketWithPorts(t, "udp", entry, port, remote, 53, nil), id), "atomic fragment out")
		ids = append(ids, id)

		reply := tunnelNatTestPacketWithPorts(t, "udp", remote, 53, entry, port, nil)
		if !tunnelNat.Return(reply) || tunnelNatTestDestinationPort(t, reply) != localPort {
			t.Fatalf("the reply to atomic fragment %d did not reach port %d", i, localPort)
		}
	}
	// a drawn id is a given value with a probability of 2^-32
	for i := range ids {
		if tunnelNatTestIdsRelated(ids[i], stackIds[i]) {
			t.Errorf("atomic fragment %d left with %#x, its stack's %#x or a neighbour", i, ids[i], stackIds[i])
		}
	}
	if tunnelNatTestIdsRelated(ids[0], ids[1]) {
		t.Errorf("two atomic fragments left with related identifications %#x and %#x", ids[0], ids[1])
	}
}

// Two atomic fragments a device sends one after another to one remote, with
// its stack's neighbouring identifications, each carried by a provider of its
// own (the device's two windows share its nat): the providers read unrelated
// identifications, neither the stack's.
func TestTunnelNatAtomicFragmentsUnlinkTwoProviders(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		flow := reraceUdpFlow(6, 0, tunnelNatTestLocalPort)
		local, _ := netip.AddrFromSlice(flow.SourceIp)
		remote, _ := netip.AddrFromSlice(flow.DestinationIp)
		nat := NewTunnelNat()
		unmap, err := nat.Map([]netip.Addr{local})
		if err != nil {
			t.Fatalf("map the tun: %s", err)
		}
		defer unmap()

		names := []string{"a", "b"}
		harnesses := map[string]*reraceHarness{}
		captures := map[string]*tunnelScrubTestCapture{}
		for _, name := range names {
			harness := newReraceHarness(t, []reraceExitSpec{{name: name, tier: 0}}, func(settings *MultiClientSettings) {
				settings.TunnelNat = nat
			})
			capture := &tunnelScrubTestCapture{}
			harness.exit(name).provider.AddReceiveCallback(capture.receive)
			harnesses[name] = harness
			captures[name] = capture
		}

		stackIds := []uint32{0x01020304, 0x01020305}
		for i, name := range names {
			payload := []byte(fmt.Sprintf("atomic datagram %d", i))
			packet := tunnelNatTestAtomicFragment(tunnelNatTestPacketWithPorts(t, "udp", local, uint16(tunnelNatTestLocalPort+i), remote, 53, payload), stackIds[i])
			harnesses[name].send(packet)
		}
		for _, harness := range harnesses {
			harness.sleep(10 * time.Millisecond)
		}

		ids := make([]uint32, len(names))
		for i, name := range names {
			found := false
			captures[name].mutex.Lock()
			for _, packet := range captures[name].packets {
				if bytes.HasSuffix(packet, []byte(fmt.Sprintf("atomic datagram %d", i))) {
					if packet[6] != ipv6NextHeaderFragment {
						t.Errorf("provider %s read datagram %d without its Fragment header", name, i)
					}
					ids[i] = tunnelNatTestFragmentId(packet)
					found = true
				}
			}
			captures[name].mutex.Unlock()
			if !found {
				t.Fatalf("provider %s read no datagram %d", name, i)
			}
		}
		for i := range ids {
			if tunnelNatTestIdsRelated(ids[i], stackIds[i]) {
				t.Errorf("provider %s read %#x, the stack's %#x or a neighbour", names[i], ids[i], stackIds[i])
			}
		}
		if tunnelNatTestIdsRelated(ids[0], ids[1]) {
			t.Errorf("providers a and b read related identifications %#x and %#x", ids[0], ids[1])
		}
	})
}

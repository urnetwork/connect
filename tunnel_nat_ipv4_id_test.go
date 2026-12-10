package connect

// The IPv4 identification of a datagram sent without DF comes from its flow's
// own keyed permutation (tunnel_nat_ports.go), never from a counter the
// device's flows share.

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"
)

// A UDP datagram from local's port to remote's port 53 as a stack sends one
// without DF, with the stack's identification id.
func tunnelNatTestDatagramWithoutDf(t *testing.T, local netip.Addr, localPort uint16, remote netip.Addr, id uint16, payload []byte) []byte {
	t.Helper()
	packet := tunnelNatTestPacketWithPorts(t, "udp", local, localPort, remote, 53, payload)
	binary.BigEndian.PutUint16(packet[4:6], id)
	binary.BigEndian.PutUint16(packet[6:8], 0)
	writeIpv4HeaderChecksum(packet[:Ipv4HeaderSizeWithoutExtensions])
	return packet
}

// Two flows of one tun to one remote each send 1,000 datagrams without DF,
// with the stack's identifications in sequence. Each flow's ids are unique
// within it and nonzero, as reassembly needs, and in no sequence. The two
// flows' ids share about as many values as independent draws of 1,000 from
// 65,535 do, about 15: one counter behind one permutation for both flows
// shares none, so two providers that each carry one could tell the flows are
// one device's. A datagram the device fragments leaves with one id for all
// its fragments, the next of its flow's, unique within it too.
func TestTunnelNatNumbersEachFlowsDatagramsOnItsOwn(t *testing.T) {
	local, remote, _ := tunnelNatPortsTestAddrs(false)
	tunnelNat := tunnelNatPortsTestNat(t, local)
	const datagramCount = 1000
	localPorts := []uint16{40000, 40001}
	ids := map[uint16][]uint16{}
	for i := range datagramCount {
		for j, localPort := range localPorts {
			packet := tunnelNatTestDatagramWithoutDf(t, local, localPort, remote, uint16(0x1000+2*i+j), nil)
			if !tunnelNat.Egress(packet) {
				t.Fatalf("datagram %d of flow %d was refused", i, j)
			}
			if flags := binary.BigEndian.Uint16(packet[6:8]); flags != 0 {
				t.Fatalf("a datagram without DF left with flags %#x", flags)
			}
			ids[localPort] = append(ids[localPort], binary.BigEndian.Uint16(packet[4:6]))
		}
	}
	sets := map[uint16]map[uint16]bool{}
	for _, localPort := range localPorts {
		set := map[uint16]bool{}
		neighbours := 0
		for i, id := range ids[localPort] {
			if id == 0 || set[id] {
				t.Fatalf("flow from %d sent id %#x again, or zero", localPort, id)
			}
			set[id] = true
			if 0 < i && id == ids[localPort][i-1]+1 {
				neighbours += 1
			}
		}
		// a sequence makes 999; random ids more than 2 with a probability
		// under 1e-4
		if 2 < neighbours {
			t.Errorf("flow from %d numbered %d of its datagrams in sequence", localPort, neighbours)
		}
		sets[localPort] = set
	}
	shared := 0
	for id := range sets[localPorts[0]] {
		if sets[localPorts[1]][id] {
			shared += 1
		}
	}
	// independent draws share none with a probability under 1e-6, and more
	// than 45 with one under 1e-9
	if shared == 0 || 45 < shared {
		t.Errorf("the two flows' ids share %d values, want about 15", shared)
	}

	payload := bytes.Repeat([]byte{0x5a}, 1400)
	whole := tunnelNatTestDatagramWithoutDf(t, local, localPorts[0], remote, 0x4321, payload)
	first, later := tunnelNatTestIpv4Fragments(t, whole, 1024, 0x4321)
	if tunnelNat.egressFragments(whole, [][]byte{first, later}) != tunnelNatEgressLeft {
		t.Fatal("the fragments were refused")
	}
	id := binary.BigEndian.Uint16(first[4:6])
	if binary.BigEndian.Uint16(later[4:6]) != id {
		t.Fatalf("the fragments left with ids %#x and %#x", id, binary.BigEndian.Uint16(later[4:6]))
	}
	if id == 0 || sets[localPorts[0]][id] {
		t.Errorf("the fragments left with id %#x, which their flow sent before, or zero", id)
	}
	for _, fragment := range [][]byte{first, later} {
		if checksumFinish(checksumAdd(0, fragment[:Ipv4HeaderSizeWithoutExtensions])) != 0 {
			t.Fatal("a fragment's header checksum does not verify")
		}
	}
}

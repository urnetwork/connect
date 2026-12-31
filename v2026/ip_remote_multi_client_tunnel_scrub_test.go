package connect

// The scrub end to end (ip_tunnel_scrub.go): two connections from one tun of a
// device to one destination, carried by two providers of its window, through
// a real multi client and its tunnel nat.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Every packet one test provider was sent, as it read it.
type tunnelScrubTestCapture struct {
	mutex   sync.Mutex
	packets [][]byte
}

func (self *tunnelScrubTestCapture) receive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	for _, frame := range frames {
		if frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
			continue
		}
		packet, err := ipPacketToProviderBytes(frame)
		if err != nil {
			continue
		}
		self.mutex.Lock()
		self.packets = append(self.packets, slices.Clone(packet))
		self.mutex.Unlock()
	}
}

// The source address and port of the SYN that carried isn, as the provider
// read them: the entry and port the tunnel nat drew for the flow
// (tunnel_nat_ports.go).
func (self *tunnelScrubTestCapture) synSource(t *testing.T, isn uint32) (netip.Addr, int, bool) {
	t.Helper()
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for _, packet := range self.packets {
		path, err := ParseIpPath(packet)
		if err == nil && path.Protocol == IpProtocolTcp && path.Syn && !path.Ack && path.SequenceNumber == isn {
			source, _ := netip.AddrFromSlice(path.SourceIp)
			return source.Unmap(), path.SourcePort, true
		}
	}
	return netip.Addr{}, 0, false
}

// The segments of the TCP flow from `source` and `port`, as the provider read
// it, in the order the provider read them: its SYNs, or its segments that
// carry data.
func (self *tunnelScrubTestCapture) segments(t *testing.T, source netip.Addr, port int, syn bool) [][]byte {
	t.Helper()
	self.mutex.Lock()
	defer self.mutex.Unlock()
	segments := [][]byte{}
	for _, packet := range self.packets {
		path, payload, err := ParseIpPathWithPayload(packet)
		if err != nil || path.Protocol != IpProtocolTcp || path.SourcePort != port || !path.SourceIp.Equal(net.IP(source.AsSlice())) {
			continue
		}
		if syn && path.Syn && !path.Ack || !syn && 0 < len(payload) {
			segments = append(segments, packet)
		}
	}
	return segments
}

// A segment of the flow `path` as the device's stack writes it.
func tunnelScrubTestPathSegment(
	path *IpPath,
	flags byte,
	seq uint32,
	ack uint32,
	options []byte,
	payload []byte,
	identification uint16,
	flowLabel uint32,
) []byte {
	packet, tcp := ipTransportPacket(path, ipProtocolNumberTcp, TcpHeaderSizeWithoutExtensions+len(options)+len(payload))
	binary.BigEndian.PutUint16(tcp[0:2], uint16(path.SourcePort))
	binary.BigEndian.PutUint16(tcp[2:4], uint16(path.DestinationPort))
	binary.BigEndian.PutUint32(tcp[4:8], seq)
	binary.BigEndian.PutUint32(tcp[8:12], ack)
	tcp[12] = byte((TcpHeaderSizeWithoutExtensions+len(options))/4) << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	copy(tcp[TcpHeaderSizeWithoutExtensions:], options)
	copy(tcp[TcpHeaderSizeWithoutExtensions+len(options):], payload)
	binary.BigEndian.PutUint16(tcp[16:18], ipPathTransportChecksum(path, ipProtocolNumberTcp, tcp))
	switch path.Version {
	case 4:
		binary.BigEndian.PutUint16(packet[4:6], identification)
		binary.BigEndian.PutUint16(packet[6:8], ipv4FlagDontFragment)
		writeIpv4HeaderChecksum(packet[:Ipv4HeaderSizeWithoutExtensions])
	default:
		packet[1] |= byte(flowLabel >> 16 & 0x0f)
		packet[2] = byte(flowLabel >> 8)
		packet[3] = byte(flowLabel)
	}
	return packet
}

// The stack of the device under test keys its timestamp offset on the address
// pair, as Linux and gVisor do, and counts IPv4 ids across all its
// connections. Two connections to one destination, the first bound to provider
// a and the second, which a refuses, re-raced to provider b. Each provider must see
// a clock and ids that say nothing about the other connection; within each
// connection the offset holds from the SYN on and TSval stays monotonic, the
// SYN the multi client re-races reaches b as the bytes a read, and the
// provider's echo restores to the stack's own clock.
func TestTunnelScrubUnlinksTwoProvidersConnectionsToOneDestination(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		t.Run(fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testTunnelScrubUnlinksTwoProviders(t, version)
			})
		})
	}
}

func testTunnelScrubUnlinksTwoProviders(t *testing.T, version int) {
	pathA := reraceFlow(version, 0, 40000)
	pathB := reraceFlow(version, 0, 40001)
	local, ok := netip.AddrFromSlice(pathA.SourceIp)
	if !ok {
		t.Fatal("bad source")
	}
	nat := NewTunnelNat()
	unmap, err := nat.Map([]netip.Addr{local.Unmap()})
	if err != nil {
		t.Fatalf("map the tun: %s", err)
	}
	defer unmap()

	harness := newReraceHarness(t, []reraceExitSpec{
		// a provider reads the flow's port, so a refuses B by its ISN
		{name: "a", tier: 0, answer: func(path *IpPath) reraceAnswer {
			if path.SequenceNumber == pathB.SequenceNumber {
				return reraceSignal
			}
			return reraceAccept
		}},
		{name: "b", tier: 1},
	}, func(settings *MultiClientSettings) {
		settings.TunnelNat = nat
	})
	captures := map[string]*tunnelScrubTestCapture{}
	for _, name := range []string{"a", "b"} {
		capture := &tunnelScrubTestCapture{}
		harness.exit(name).provider.AddReceiveCallback(capture.receive)
		captures[name] = capture
	}

	// one clock, with one offset for the address pair, and one id counter
	const stackOffset = uint32(0x5ca1ab1e)
	stackClock := func() uint32 {
		return stackOffset + uint32(time.Since(harness.start)/time.Millisecond)
	}
	stackId := uint16(100)
	nextId := func() uint16 {
		stackId += 1
		return stackId
	}
	const flowLabel = 0x5eed1

	synValue := stackClock()
	harness.send(tunnelScrubTestPathSegment(pathA, tcpFlagSyn, pathA.SequenceNumber, 0, tunnelScrubTestSynOptions(synValue), nil, nextId(), flowLabel))
	harness.send(tunnelScrubTestPathSegment(pathB, tcpFlagSyn, pathB.SequenceNumber, 0, tunnelScrubTestSynOptions(synValue), nil, nextId(), flowLabel))
	harness.sleep(10 * time.Millisecond)

	payload := []byte("8 bytes!")
	stackValues := []uint32{}
	for i := range 4 {
		value := stackClock()
		stackValues = append(stackValues, value)
		for _, path := range []*IpPath{pathA, pathB} {
			harness.send(tunnelScrubTestPathSegment(path, tcpFlagAck|tcpFlagPsh, path.SequenceNumber+1+uint32(len(payload)*i), reraceServerIsn+1, tunnelScrubTestTimestamp(value, 1), payload, nextId(), flowLabel))
		}
		harness.sleep(5 * time.Millisecond)
	}

	// each flow leaves from the address and port the nat drew for it
	entryA, portA, okA := captures["a"].synSource(t, pathA.SequenceNumber)
	entryB, portB, okB := captures["b"].synSource(t, pathB.SequenceNumber)
	if !okA || !okB {
		t.Fatalf("provider a read A's SYN %t, provider b B's %t, want both", okA, okB)
	}
	if !IsTunnelNatAddress(entryA) || !IsTunnelNatAddress(entryB) {
		t.Fatalf("the providers read sources %s and %s, which are not both listed", entryA, entryB)
	}
	synsA := captures["a"].segments(t, entryA, portA, true)
	refusedSynsB := captures["a"].segments(t, entryB, portB, true)
	synsB := captures["b"].segments(t, entryB, portB, true)
	if len(synsA) != 1 || len(refusedSynsB) != 1 || len(synsB) != 1 {
		t.Fatalf("provider a read %d SYNs of A and %d of B, provider b %d of B, want one each", len(synsA), len(refusedSynsB), len(synsB))
	}
	if !bytes.Equal(synsB[0], refusedSynsB[0]) {
		t.Fatal("the SYN re-raced to provider b is not the SYN provider a read")
	}
	dataA := captures["a"].segments(t, entryA, portA, false)
	dataB := captures["b"].segments(t, entryB, portB, false)
	if len(dataA) != 4 || len(dataB) != 4 {
		t.Fatalf("provider a read %d segments of A, provider b %d of B, want 4 each", len(dataA), len(dataB))
	}
	if n := len(captures["a"].segments(t, entryB, portB, false)) + len(captures["b"].segments(t, entryA, portA, false)); n != 0 {
		t.Fatalf("%d segments reached the other connection's provider", n)
	}

	// each property is reported once, so a run without the scrub shows all
	// that link the two connections
	synA, _ := tunnelScrubTestTimestamps(t, synsA[0])
	synB, _ := tunnelScrubTestTimestamps(t, synsB[0])
	if synA == synB {
		t.Errorf("providers a and b read one clock: both SYNs carry TSval %d", synA)
	}
	offsetA, offsetB := synA-synValue, synB-synValue
	sharedValues := 0
	offsetChanges := 0
	backward := 0
	ids := []uint16{}
	labels := []uint32{}
	for i := range 4 {
		valueA, _ := tunnelScrubTestTimestamps(t, dataA[i])
		valueB, _ := tunnelScrubTestTimestamps(t, dataB[i])
		if valueA == valueB {
			sharedValues += 1
		}
		if valueA-stackValues[i] != offsetA || valueB-stackValues[i] != offsetB {
			offsetChanges += 1
		}
		if 0 < i {
			previousA, _ := tunnelScrubTestTimestamps(t, dataA[i-1])
			previousB, _ := tunnelScrubTestTimestamps(t, dataB[i-1])
			if int32(valueA-previousA) <= 0 || int32(valueB-previousB) <= 0 {
				backward += 1
			}
		}
		for _, segment := range [][]byte{dataA[i], dataB[i]} {
			switch version {
			case 4:
				if id := binary.BigEndian.Uint16(segment[4:6]); id != 0 {
					ids = append(ids, id)
				}
			default:
				if label := uint32(segment[1]&0x0f)<<16 | uint32(segment[2])<<8 | uint32(segment[3]); label != 0 {
					labels = append(labels, label)
				}
			}
		}
	}
	if 0 < sharedValues {
		t.Errorf("providers a and b read one clock: %d of 4 pairs of data segments carry one TSval", sharedValues)
	}
	if 0 < offsetChanges {
		t.Errorf("a connection's offset changed in %d of 4 data segments", offsetChanges)
	}
	if 0 < backward {
		t.Errorf("TSval went backward in %d of 3 steps", backward)
	}
	if 0 < len(ids) {
		t.Errorf("providers read the stack's ids %v", ids)
	}
	if 0 < len(labels) {
		t.Errorf("providers read the stack's flow label %#x in %d of 8 data segments", labels[0], len(labels))
	}

	// provider a echoes A's last TSval; the device reads its own clock
	lastA, _ := tunnelScrubTestTimestamps(t, dataA[3])
	echoPath := &IpPath{
		Version:         version,
		Protocol:        IpProtocolTcp,
		SourceIp:        pathA.DestinationIp,
		SourcePort:      pathA.DestinationPort,
		DestinationIp:   entryA.AsSlice(),
		DestinationPort: portA,
	}
	harness.inject("a", tunnelScrubTestPathSegment(echoPath, tcpFlagAck, reraceServerIsn+1, pathA.SequenceNumber+1+uint32(4*len(payload)), tunnelScrubTestTimestamp(4242, lastA), nil, 0, 0))
	echoed := false
	for _, delivered := range harness.delivered(pathA) {
		tcp := tunnelScrubTestTcpOf(t, delivered.packet)
		index := tcpTimestampOptionIndex(tcp, int(tcp[12]>>4)*4, 0)
		if index < 0 || binary.BigEndian.Uint32(tcp[index+2:index+6]) != 4242 {
			continue
		}
		if echo := binary.BigEndian.Uint32(tcp[index+6 : index+10]); echo != stackValues[3] {
			t.Errorf("the device read the echo %d, not its own %d", echo, stackValues[3])
		}
		echoed = true
	}
	if !echoed {
		t.Error("the provider's echo was not delivered")
	}
}

// C5's Deliver (ip_egress_deliver.go; DESIGN-COMPUTE §26.7): a flow the hook
// answers Deliver reaches a fake deliverer as its packets came, or with its
// source rewritten to the decision's `DeliverSource` and a port the NAT draws,
// and the host's replies come back onto it. Every address is a documentation
// range: 192.0.2.0/24 for clients, 198.51.100.0/24 for the host and the source
// it gives a client that may not speak from its own.
package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

var (
	egressDeliverTestClient = net.IPv4(192, 0, 2, 2).To4()
	// a client the hook will not let speak from its own address, as every
	// client a translator serves shares one
	egressDeliverTestShared = net.IPv4(192, 0, 2, 46).To4()
	egressDeliverTestHost   = net.IPv4(198, 51, 100, 10).To4()
	egressDeliverTestSource = netip.MustParseAddr("198.51.100.1")
)

// A deliverer that keeps a copy of each packet written, in order, and can hold
// its writes at a barrier.
type egressDeliverTestDeliverer struct {
	written chan []byte
	// signaled as each write starts
	writing chan struct{}
	// when set, each write waits until it closes
	hold chan struct{}
}

func newEgressDeliverTestDeliverer() *egressDeliverTestDeliverer {
	return &egressDeliverTestDeliverer{
		written: make(chan []byte, 256),
		writing: make(chan struct{}, 256),
	}
}

func (self *egressDeliverTestDeliverer) WritePacket(packet []byte) error {
	select {
	case self.writing <- struct{}{}:
	default:
	}
	if self.hold != nil {
		<-self.hold
	}
	select {
	case self.written <- slices.Clone(packet):
	default:
		return errors.New("the test deliverer is full")
	}
	return nil
}

// The next packet written into the host.
func (self *egressDeliverTestDeliverer) take(t *testing.T) []byte {
	t.Helper()
	select {
	case packet := <-self.written:
		return packet
	case <-time.After(egressTestTimeout):
		t.Fatal("nothing was written into the host")
		return nil
	}
}

// Fails on any packet written and not yet taken. Called once what could have
// written has ended.
func (self *egressDeliverTestDeliverer) none(t *testing.T) {
	t.Helper()
	select {
	case packet := <-self.written:
		t.Fatalf("the host was written %x", packet)
	default:
	}
}

// What the deliver settings let a test observe: each offer to the writer's
// queue and each delivered flow's end.
type egressDeliverTestObserver struct {
	offers   chan bool
	finished chan struct{}
}

func newEgressDeliverTestObserver() *egressDeliverTestObserver {
	return &egressDeliverTestObserver{
		offers:   make(chan bool, 256),
		finished: make(chan struct{}, 64),
	}
}

// Deliver settings drawing from 50000 to 50003, observed.
func (self *egressDeliverTestObserver) settings() *EgressDeliverSettings {
	settings := DefaultEgressDeliverSettings()
	settings.SourcePortFirst = 50000
	settings.SourcePortLast = 50003
	settings.afterOfferForTest = func(accepted bool) {
		self.offers <- accepted
	}
	settings.afterFlowFinishForTest = func() {
		self.finished <- struct{}{}
	}
	return settings
}

func (self *egressDeliverTestObserver) awaitFinish(t *testing.T) {
	t.Helper()
	select {
	case <-self.finished:
	case <-time.After(egressTestTimeout):
		t.Fatal("the delivered flow never ended")
	}
}

func (self *egressDeliverTestObserver) awaitOffer(t *testing.T) bool {
	t.Helper()
	select {
	case accepted := <-self.offers:
		return accepted
	case <-time.After(egressTestTimeout):
		t.Fatal("nothing was offered to the writer's queue")
		return false
	}
}

// A hook that delivers every flow under one rule tag at its published
// generation, from `deliverSource` when that is valid.
func newEgressDeliverTestHook(ruleTag uint64, deliverSource netip.Addr) *egressTestHook {
	hook := newEgressTestHook()
	hook.generation.Store(1)
	hook.setResolver(func(*EgressFlow) EgressDecision {
		return EgressDecision{
			Verdict:          EgressVerdictDeliver,
			RuleTag:          ruleTag,
			PolicyGeneration: hook.generation.Load(),
			DeliverSource:    deliverSource,
		}
	})
	return hook
}

// A NAT with the hook and a test deliverer installed, its deliver settings
// observed.
func newEgressDeliverTestRig(
	t *testing.T,
	hook EgressHook,
	configure func(*LocalUserNatSettings),
) (*egressTestNat, *egressDeliverTestDeliverer, *egressDeliverTestObserver) {
	t.Helper()
	observer := newEgressDeliverTestObserver()
	rig := newEgressTestNat(t, hook, func(settings *LocalUserNatSettings) {
		settings.EgressDeliverSettings = observer.settings()
		if configure != nil {
			configure(settings)
		}
	})
	deliverer := newEgressDeliverTestDeliverer()
	rig.nat.SetEgressDeliverer(deliverer)
	return rig, deliverer, observer
}

// A flow from `sourceIp` to the host.
func egressDeliverTestPath(ipProtocol IpProtocol, sourceIp net.IP, sourcePort int, destinationPort int) *IpPath {
	return &IpPath{
		Version:         4,
		Protocol:        ipProtocol,
		SourceIp:        sourceIp,
		SourcePort:      sourcePort,
		DestinationIp:   egressDeliverTestHost,
		DestinationPort: destinationPort,
	}
}

// Hands the NAT a packet the host produced, as its tun's reader does.
func egressDeliverTestReply(rig *egressTestNat, packet []byte) bool {
	var took bool
	withBorrowedMessage(MessagePoolCopy(packet), func(message []byte) {
		took = rig.nat.DeliverReply(message)
	})
	return took
}

// Checks a packet's IPv4 header checksum and its transport checksum, and
// returns its path.
func egressDeliverTestCheck(t *testing.T, packet []byte) *IpPath {
	t.Helper()
	ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
	if !ok {
		t.Fatalf("not a whole ipv4 packet: %x", packet)
	}
	if checksumFinish(checksumAdd(0, packet[:Ipv4HeaderSizeWithoutExtensions])) != 0 {
		t.Fatalf("a bad ipv4 header checksum: %x", packet)
	}
	checksum := transportChecksum(ipProtocol, sourceIp, destinationIp, transport)
	if ipProtocol == ipProtocolNumberIcmp4 {
		// icmpv4 checksums the message alone
		checksum = checksumFinish(checksumAdd(0, transport))
	}
	if checksum != 0 {
		t.Fatalf("a bad transport checksum: %x", packet)
	}
	path, err := ParseIpPath(packet)
	if err != nil {
		t.Fatalf("does not parse: %v", err)
	}
	return path
}

// A transport's payload: what follows its header.
func egressDeliverTestPayload(t *testing.T, packet []byte) []byte {
	t.Helper()
	_, payload, err := ParseIpPathWithPayload(packet)
	if err != nil {
		t.Fatalf("does not parse: %v", err)
	}
	return payload
}

// A TCP flow's segments reach the host exactly as the source sent them, the
// NAT dials nothing and answers nothing itself, and the host's segments reach
// the source exactly as the host sent them.
func TestEgressDeliverTcpWritesSegmentsAsSentAndTakesReplies(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(9, netip.Addr{})
	rig, deliverer, _ := newEgressDeliverTestRig(t, hook, nil)
	path := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080)

	syn := egressTestTcpPacket(path, tcpFlagSyn, 1000, 0, nil)
	rig.send(syn)
	if written := deliverer.take(t); !bytes.Equal(written, syn) {
		t.Fatalf("the host got %x, not the SYN as sent %x", written, syn)
	}
	synAck := egressTestTcpPacket(path.Reverse(), tcpFlagSyn|tcpFlagAck, 5000, 1001, nil)
	if !egressDeliverTestReply(rig, synAck) {
		t.Fatal("the host's SYN-ACK was not taken")
	}
	if received := rig.receive(); !bytes.Equal(received, synAck) {
		t.Fatalf("the source got %x, not the host's SYN-ACK %x", received, synAck)
	}
	data := egressTestTcpPacket(path, tcpFlagAck|tcpFlagPsh, 1001, 5001, []byte("hello"))
	rig.send(data)
	if written := deliverer.take(t); !bytes.Equal(written, data) {
		t.Fatalf("the host got %x, not the segment as sent %x", written, data)
	}
	// a pure ACK is the host's to read too
	ack := egressTestTcpPacket(path, tcpFlagAck, 1006, 5001, nil)
	rig.send(ack)
	if written := deliverer.take(t); !bytes.Equal(written, ack) {
		t.Fatalf("the host got %x, not the pure ACK as sent %x", written, ack)
	}
	answer := egressTestTcpPacket(path.Reverse(), tcpFlagAck|tcpFlagPsh, 5001, 1006, []byte("world"))
	if !egressDeliverTestReply(rig, answer) {
		t.Fatal("the host's segment was not taken")
	}
	if received := rig.receive(); !bytes.Equal(received, answer) {
		t.Fatalf("the source got %x, not the host's segment %x", received, answer)
	}
	if dials := rig.dials.Load(); dials != 0 {
		t.Fatalf("a delivered flow dialed %d times", dials)
	}
	stats := rig.nat.EgressDeliverStats()
	if stats.FlowCount != 1 || stats.ActiveFlowCount != 1 || stats.ReplyCount != 2 || stats.QueuedPacketCount != 3 {
		t.Fatalf("stats %+v", stats)
	}
}

// A UDP flow's datagrams reach the host as sent and the host's come back.
func TestEgressDeliverUdpWritesDatagramsAsSentAndTakesReplies(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(9, netip.Addr{})
	rig, deliverer, _ := newEgressDeliverTestRig(t, hook, nil)
	path := egressDeliverTestPath(IpProtocolUdp, egressDeliverTestClient, 42001, 5353)

	for _, payload := range []string{"query one", "query two"} {
		datagram := ipOosUdpPacket(path, []byte(payload))
		rig.send(datagram)
		if written := deliverer.take(t); !bytes.Equal(written, datagram) {
			t.Fatalf("the host got %x, not the datagram as sent %x", written, datagram)
		}
	}
	answer := ipOosUdpPacket(path.Reverse(), []byte("answer"))
	if !egressDeliverTestReply(rig, answer) {
		t.Fatal("the host's datagram was not taken")
	}
	if received := rig.receive(); !bytes.Equal(received, answer) {
		t.Fatalf("the source got %x, not the host's datagram %x", received, answer)
	}
	if dials := rig.dials.Load(); dials != 0 {
		t.Fatalf("a delivered flow dialed %d times", dials)
	}
}

// An echo reaches the host as sent and the host's echo reply comes back; the
// NAT opens no echo backend.
func TestEgressDeliverIcmpEchoWritesAsSentAndTakesReplies(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(9, netip.Addr{})
	var backends atomic.Int64
	rig, deliverer, _ := newEgressDeliverTestRig(t, hook, func(settings *LocalUserNatSettings) {
		settings.IcmpBufferSettings.newEgressForTest = func(ctx context.Context, ipVersion int, destinationIp net.IP, settings *IcmpBufferSettings) (icmpEgress, error) {
			backends.Add(1)
			return nil, errors.New("a delivered echo opens no backend")
		}
	})
	echo := testingIcmp4EchoPacket("192.0.2.2", "198.51.100.10", 77, 1, []byte("ping"))
	rig.send(echo)
	if written := deliverer.take(t); !bytes.Equal(written, echo) {
		t.Fatalf("the host got %x, not the echo as sent %x", written, echo)
	}
	reply := testingIcmp4Packet("198.51.100.10", "192.0.2.2", 0, 0, 77, 1, []byte("ping"))
	if !egressDeliverTestReply(rig, reply) {
		t.Fatal("the host's echo reply was not taken")
	}
	if received := rig.receive(); !bytes.Equal(received, reply) {
		t.Fatalf("the source got %x, not the host's echo reply %x", received, reply)
	}
	if count := backends.Load(); count != 0 {
		t.Fatalf("a delivered echo opened %d backends", count)
	}
}

// One protocol's packets for the rewrite tests: what the shared client sends,
// the host's answer to the source it saw, and where that source's port is in
// each path.
type egressDeliverTestRewriteCase struct {
	ipProtocol IpProtocol
	// the client's packet and its own port: the echo identifier for ICMP
	send       []byte
	clientPort int
	// the host's answer to `drawn` at the rewritten source
	answer func(drawn int) []byte
	// the port in a path toward the host, and in one toward the source
	sentPort     func(path *IpPath) int
	receivedPort func(path *IpPath) int
}

func egressDeliverTestRewriteCases() []egressDeliverTestRewriteCase {
	sourcePort := func(path *IpPath) int { return path.SourcePort }
	destinationPort := func(path *IpPath) int { return path.DestinationPort }
	tcpPath := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestShared, 42000, 8080)
	udpPath := egressDeliverTestPath(IpProtocolUdp, egressDeliverTestShared, 42000, 5353)
	rewritten := func(path *IpPath, drawn int) *IpPath {
		answer := path.Reverse()
		answer.DestinationIp = net.IP(egressDeliverTestSource.AsSlice())
		answer.DestinationPort = drawn
		return answer
	}
	return []egressDeliverTestRewriteCase{
		{
			ipProtocol: IpProtocolTcp,
			send:       egressTestTcpPacket(tcpPath, tcpFlagSyn, 1000, 0, []byte("fast open")),
			clientPort: 42000,
			answer: func(drawn int) []byte {
				return egressTestTcpPacket(rewritten(tcpPath, drawn), tcpFlagSyn|tcpFlagAck, 5000, 1010, []byte("hi"))
			},
			sentPort:     sourcePort,
			receivedPort: destinationPort,
		},
		{
			ipProtocol: IpProtocolUdp,
			send:       ipOosUdpPacket(udpPath, []byte("query")),
			clientPort: 42000,
			answer: func(drawn int) []byte {
				return ipOosUdpPacket(rewritten(udpPath, drawn), []byte("answer"))
			},
			sentPort:     sourcePort,
			receivedPort: destinationPort,
		},
		{
			ipProtocol: IpProtocolIcmp,
			send:       testingIcmp4EchoPacket("192.0.2.46", "198.51.100.10", 77, 1, []byte("ping")),
			clientPort: 77,
			answer: func(drawn int) []byte {
				return testingIcmp4Packet("198.51.100.10", "198.51.100.1", 0, 0, drawn, 1, []byte("ping"))
			},
			// a request's identifier is its source port, a reply's its
			// destination's (ParseIpPath)
			sentPort:     sourcePort,
			receivedPort: destinationPort,
		},
	}
}

// A decision naming a `DeliverSource` has the host see that address and a port
// drawn from the range, checksums valid and payload untouched. The host's
// answer reaches the source restored to its own address and port, and the
// flow's end gives the port back, after which an answer to it is not taken.
func TestEgressDeliverRewritesASourceAndRestoresItsReplies(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, c := range egressDeliverTestRewriteCases() {
		hook := newEgressDeliverTestHook(11, egressDeliverTestSource)
		rig, deliverer, observer := newEgressDeliverTestRig(t, hook, nil)
		rig.send(c.send)

		written := deliverer.take(t)
		sent := egressDeliverTestCheck(t, written)
		drawn := c.sentPort(sent)
		if !sent.SourceIp.Equal(net.IP(egressDeliverTestSource.AsSlice())) || drawn < 50000 || 50003 < drawn ||
			!sent.DestinationIp.Equal(egressDeliverTestHost) {
			t.Fatalf("%s: the host saw %+v, not the deliver source and a drawn port", c.ipProtocol, sent)
		}
		if !bytes.Equal(egressDeliverTestPayload(t, written), egressDeliverTestPayload(t, c.send)) {
			t.Fatalf("%s: the host saw another payload", c.ipProtocol)
		}
		scope := egressDeliverPortScope{protocol: c.ipProtocol, source: egressDeliverTestSource}
		if !rig.nat.egress.deliver.portDrawn(scope, uint16(drawn)) {
			t.Fatalf("%s: port %d is not drawn", c.ipProtocol, drawn)
		}

		answer := c.answer(drawn)
		if !egressDeliverTestReply(rig, answer) {
			t.Fatalf("%s: the host's answer was not taken", c.ipProtocol)
		}
		received := rig.receive()
		restored := egressDeliverTestCheck(t, received)
		if !restored.DestinationIp.Equal(egressDeliverTestShared) || c.receivedPort(restored) != c.clientPort ||
			!restored.SourceIp.Equal(egressDeliverTestHost) {
			t.Fatalf("%s: the source got %+v, not the answer restored to its own address and port", c.ipProtocol, restored)
		}
		if !bytes.Equal(egressDeliverTestPayload(t, received), egressDeliverTestPayload(t, answer)) {
			t.Fatalf("%s: the source got another payload", c.ipProtocol)
		}

		revokeEgressFenceRule(t, rig, hook, 11, 1)
		observer.awaitFinish(t)
		if rig.nat.egress.deliver.portDrawn(scope, uint16(drawn)) {
			t.Fatalf("%s: port %d is still drawn after its flow ended", c.ipProtocol, drawn)
		}
		if egressDeliverTestReply(rig, answer) {
			t.Fatalf("%s: an answer for an ended flow was taken", c.ipProtocol)
		}
		rig.close()
	}
}

// Two sources the hook gives one `DeliverSource`, sending from the same
// address and port, draw two ports, and each answer reaches its own source.
func TestEgressDeliverSharedSourcesDrawDistinctPorts(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(11, egressDeliverTestSource)
	rig, deliverer, _ := newEgressDeliverTestRig(t, hook, nil)
	type reply struct {
		source TransferPath
		packet []byte
	}
	replies := make(chan reply, 16)
	rig.nat.AddReceivePacketCallback(func(source TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		replies <- reply{source: source, packet: slices.Clone(packet)}
	})
	other := SourceId(NewId())
	path := egressDeliverTestPath(IpProtocolUdp, egressDeliverTestShared, 42000, 5353)
	datagram := ipOosUdpPacket(path, []byte("query"))
	rig.send(datagram)
	firstPort := egressDeliverTestCheck(t, deliverer.take(t)).SourcePort
	if owned := MessagePoolCopy(datagram); !rig.nat.SendPacket(other, protocol.ProvideMode_Network, owned, -1) {
		MessagePoolReturn(owned)
		t.Fatal("the NAT refused the other source's datagram")
	}
	secondPort := egressDeliverTestCheck(t, deliverer.take(t)).SourcePort
	if firstPort == secondPort {
		t.Fatalf("two sources sharing an address drew one port, %d", firstPort)
	}
	for _, c := range []struct {
		port   int
		source TransferPath
	}{
		{port: secondPort, source: other.LocalMask()},
		{port: firstPort, source: rig.source.LocalMask()},
	} {
		answer := path.Reverse()
		answer.DestinationIp = net.IP(egressDeliverTestSource.AsSlice())
		answer.DestinationPort = c.port
		if !egressDeliverTestReply(rig, ipOosUdpPacket(answer, []byte("answer"))) {
			t.Fatalf("the answer to port %d was not taken", c.port)
		}
		select {
		case got := <-replies:
			if got.source != c.source || egressDeliverTestCheck(t, got.packet).DestinationPort != 42000 {
				t.Fatalf("the answer to port %d went to %v, not %v", c.port, got.source, c.source)
			}
		case <-time.After(egressTestTimeout):
			t.Fatalf("the answer to port %d reached no source", c.port)
		}
		// the rig's own callback saw it too
		rig.receive()
	}
}

// `CloseFlows` ends the delivered flows of its tag alone. A TCP source is reset
// at the host's next sequence number and the host at the source's, a UDP source
// gets an unreachable, and neither flow takes an answer again; a flow of
// another tag goes on.
func TestEgressDeliverCloseFlowsEndsDeliveredFlowsByTag(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressTestHook()
	hook.generation.Store(1)
	hook.setResolver(func(flow *EgressFlow) EgressDecision {
		ruleTag := uint64(9)
		if flow.To.Port() == 9090 {
			ruleTag = 10
		}
		return EgressDecision{Verdict: EgressVerdictDeliver, RuleTag: ruleTag, PolicyGeneration: hook.generation.Load()}
	})
	rig, deliverer, observer := newEgressDeliverTestRig(t, hook, nil)
	tcpPath := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080)
	udpPath := egressDeliverTestPath(IpProtocolUdp, egressDeliverTestClient, 42001, 5353)
	sparedPath := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42002, 9090)

	rig.send(egressTestTcpPacket(tcpPath, tcpFlagSyn, 1000, 0, nil))
	deliverer.take(t)
	if !egressDeliverTestReply(rig, egressTestTcpPacket(tcpPath.Reverse(), tcpFlagSyn|tcpFlagAck, 5000, 1001, nil)) {
		t.Fatal("the SYN-ACK was not taken")
	}
	rig.receive()
	rig.send(egressTestTcpPacket(tcpPath, tcpFlagAck|tcpFlagPsh, 1001, 5001, []byte("hello")))
	deliverer.take(t)
	rig.send(ipOosUdpPacket(udpPath, []byte("query")))
	deliverer.take(t)
	rig.send(egressTestTcpPacket(sparedPath, tcpFlagSyn, 3000, 0, nil))
	deliverer.take(t)

	revokeEgressFenceRule(t, rig, hook, 9, 2)
	observer.awaitFinish(t)
	observer.awaitFinish(t)

	var tcpReset, udpUnreachable bool
	for range 2 {
		packet := rig.receive()
		switch {
		case packet[9] == byte(ipProtocolNumberTcp):
			reset := egressDeliverTestCheck(t, packet)
			if !reset.Rst || reset.SequenceNumber != 5001 || reset.AckSequenceNumber != 1006 ||
				!reset.SourceIp.Equal(egressDeliverTestHost) || reset.DestinationPort != 42000 {
				t.Fatalf("the TCP source was answered %+v, not a reset at the host's next sequence number", reset)
			}
			tcpReset = true
		case packet[9] == byte(ipProtocolNumberIcmp4):
			icmp := packet[Ipv4HeaderSizeWithoutExtensions:]
			if icmp[0] != 3 || icmp[1] != 3 {
				t.Fatalf("the UDP source was answered type %d code %d, not a port unreachable", icmp[0], icmp[1])
			}
			udpUnreachable = true
		}
	}
	if !tcpReset || !udpUnreachable {
		t.Fatalf("answers: reset %t, unreachable %t", tcpReset, udpUnreachable)
	}
	hostReset := egressDeliverTestCheck(t, deliverer.take(t))
	if !hostReset.Rst || hostReset.SequenceNumber != 1006 || !hostReset.SourceIp.Equal(egressDeliverTestClient) ||
		hostReset.SourcePort != 42000 || hostReset.DestinationPort != 8080 {
		t.Fatalf("the host got %+v, not a reset at the source's next sequence number", hostReset)
	}
	if egressDeliverTestReply(rig, egressTestTcpPacket(tcpPath.Reverse(), tcpFlagAck, 5001, 1006, []byte("late"))) ||
		egressDeliverTestReply(rig, ipOosUdpPacket(udpPath.Reverse(), []byte("late"))) {
		t.Fatal("a closed flow took an answer")
	}
	// the other tag's flow goes on
	spared := egressTestTcpPacket(sparedPath, tcpFlagAck, 3001, 1, []byte("still here"))
	rig.send(spared)
	if written := deliverer.take(t); !bytes.Equal(written, spared) {
		t.Fatalf("the spared flow wrote %x", written)
	}
	if stats := rig.nat.EgressDeliverStats(); stats.ActiveFlowCount != 1 {
		t.Fatalf("stats %+v after the close", stats)
	}
}

// The fence: the published generation moves between a delivered flow's
// decision and its first packet, so the flow is decided again before that
// packet reaches the host, and only the same verdict and `DeliverSource` keep
// it.
func TestEgressDeliverRechecksAGenerationChangeBeforeItsFirstByte(t *testing.T) {
	for _, c := range []struct {
		again EgressDecision
		keep  bool
	}{
		{again: EgressDecision{Verdict: EgressVerdictDeliver, RuleTag: 6, PolicyGeneration: 2}, keep: true},
		{again: EgressDecision{Verdict: EgressVerdictDeny, PolicyGeneration: 2}, keep: false},
		{again: EgressDecision{Verdict: EgressVerdictPass, PolicyGeneration: 2}, keep: false},
		{again: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: egressDeliverTestSource, PolicyGeneration: 2}, keep: false},
	} {
		func() {
			assertMessagePoolOwnership(t)
			hook := newEgressTestHook()
			hook.generation.Store(1)
			var resolves atomic.Int64
			hook.setResolver(func(*EgressFlow) EgressDecision {
				if resolves.Add(1) == 1 {
					decision := EgressDecision{Verdict: EgressVerdictDeliver, RuleTag: 5, PolicyGeneration: 1}
					hook.generation.Store(2)
					return decision
				}
				return c.again
			})
			rig, deliverer, _ := newEgressDeliverTestRig(t, hook, nil)
			path := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080)
			syn := egressTestTcpPacket(path, tcpFlagSyn, 1000, 0, nil)
			rig.send(syn)
			if c.keep {
				if written := deliverer.take(t); !bytes.Equal(written, syn) {
					t.Fatalf("a kept flow wrote %x", written)
				}
				if registration := rig.nat.egress.flows(func(*egressFlowState) bool { return true }); len(registration) != 1 ||
					registration[0].egressState().registration.Load().decision.RuleTag != 6 {
					t.Fatal("the kept flow did not register its new decision")
				}
			} else {
				reset := egressTestParse(t, rig.receive())
				if !reset.Rst {
					t.Fatalf("a flow the recheck ended answered %+v, want a reset", reset)
				}
			}
			rig.close()
			if !c.keep {
				deliverer.none(t)
			}
			if resolves.Load() != 2 {
				t.Fatalf("the hook resolved %d times, want 2", resolves.Load())
			}
		}()
	}
}

// A Deliver on a NAT with no deliverer installed is a deny: a reset, an
// unreachable, nothing dialed, and the refusal counted.
func TestEgressDeliverWithNoDelivererIsADeny(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(9, netip.Addr{})
	rig := newEgressTestNat(t, hook, nil)
	rig.send(egressTestTcpPacket(egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080), tcpFlagSyn, 1000, 0, nil))
	if reset := egressTestParse(t, rig.receive()); !reset.Rst {
		t.Fatalf("a TCP flow was answered %+v, want a reset", reset)
	}
	rig.send(ipOosUdpPacket(egressDeliverTestPath(IpProtocolUdp, egressDeliverTestClient, 42001, 5353), []byte("query")))
	if unreachable := rig.receive(); unreachable[9] != byte(ipProtocolNumberIcmp4) {
		t.Fatalf("a UDP flow was answered %x, want an unreachable", unreachable)
	}
	if dials := rig.dials.Load(); dials != 0 {
		t.Fatalf("a refused deliver dialed %d times", dials)
	}
	if stats := rig.nat.EgressDeliverStats(); stats.RefusedFlowCount != 2 || stats.FlowCount != 0 {
		t.Fatalf("stats %+v", stats)
	}
}

// A packet the host produced that answers no delivered flow is not taken, so
// its caller routes it as before: with no flow at all, another port, the
// source's own address for a rewritten flow, an ICMP error, a fragment, and
// anything malformed.
func TestEgressDeliverReplyForNoFlowIsNotTaken(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(9, netip.Addr{})
	rig, deliverer, _ := newEgressDeliverTestRig(t, hook, nil)
	path := egressDeliverTestPath(IpProtocolUdp, egressDeliverTestClient, 42001, 5353)
	answer := ipOosUdpPacket(path.Reverse(), []byte("answer"))
	if egressDeliverTestReply(rig, answer) {
		t.Fatal("an answer was taken with no delivered flow")
	}
	rig.send(ipOosUdpPacket(path, []byte("query")))
	deliverer.take(t)

	otherPort := path.Reverse()
	otherPort.DestinationPort = 42002
	fragment := ipOosUdpPacket(path.Reverse(), []byte("fragment"))
	binary.BigEndian.PutUint16(fragment[6:8], 0x2000)
	unreachable, _ := ipOosUnreachable(path)
	for name, packet := range map[string][]byte{
		"another port":    ipOosUdpPacket(otherPort, []byte("answer")),
		"an icmp error":   unreachable,
		"a fragment":      fragment,
		"truncated":       answer[:10],
		"empty":           nil,
		"unknown version": {0x15, 0, 0, 0},
		"an echo request": testingIcmp4EchoPacket("198.51.100.10", "192.0.2.2", 77, 1, nil),
	} {
		if egressDeliverTestReply(rig, packet) {
			t.Fatalf("%s was taken", name)
		}
	}
	if !egressDeliverTestReply(rig, answer) {
		t.Fatal("the flow's own answer was not taken")
	}
	rig.receive()
}

// The writer's queue drops what it cannot take and counts it, while the
// deliverer is held: one packet waits, the rest drop, and the flow's goroutine
// never waits on the deliverer.
func TestEgressDeliverQueueOverflowDropsAndCounts(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(9, netip.Addr{})
	rig, deliverer, observer := newEgressDeliverTestRig(t, hook, func(settings *LocalUserNatSettings) {
		settings.EgressDeliverSettings.WriteQueuePacketCount = 1
	})
	// installed again with a hold: the first deliverer had written nothing
	held := newEgressDeliverTestDeliverer()
	held.hold = make(chan struct{})
	rig.nat.SetEgressDeliverer(held)
	released := false
	release := func() {
		if !released {
			released = true
			close(held.hold)
		}
	}
	t.Cleanup(release)
	path := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080)
	rig.send(egressTestTcpPacket(path, tcpFlagSyn, 1000, 0, nil))
	if !observer.awaitOffer(t) {
		t.Fatal("the SYN was not queued")
	}
	select {
	case <-held.writing:
	case <-time.After(egressTestTimeout):
		t.Fatal("the writer never took the SYN")
	}
	for i := range 3 {
		rig.send(egressTestTcpPacket(path, tcpFlagAck|tcpFlagPsh, 1001+uint32(i), 1, []byte{byte(i)}))
	}
	var accepted []bool
	for range 3 {
		accepted = append(accepted, observer.awaitOffer(t))
	}
	if !slices.Equal(accepted, []bool{true, false, false}) {
		t.Fatalf("offers past the held write were %v, want one queued and two dropped", accepted)
	}
	if stats := rig.nat.EgressDeliverStats(); stats.QueuedPacketCount != 2 || stats.DroppedPacketCount != 2 {
		t.Fatalf("stats %+v", stats)
	}
	release()
	if syn := egressDeliverTestCheck(t, held.take(t)); !syn.Syn {
		t.Fatalf("the first write was %+v", syn)
	}
	if queued := held.take(t); !bytes.Equal(egressDeliverTestPayload(t, queued), []byte{0}) {
		t.Fatalf("the queued write carried %x", queued)
	}
	deliverer.none(t)
}

// Removing the deliverer ends every flow delivered to it, its source answered,
// and a new flow is then refused.
func TestEgressDeliverRemovingTheDelivererClosesDeliveredFlows(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressDeliverTestHook(9, netip.Addr{})
	rig, deliverer, observer := newEgressDeliverTestRig(t, hook, nil)
	path := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080)
	rig.send(egressTestTcpPacket(path, tcpFlagSyn, 1000, 0, nil))
	deliverer.take(t)
	synAck := egressTestTcpPacket(path.Reverse(), tcpFlagSyn|tcpFlagAck, 5000, 1001, nil)
	if !egressDeliverTestReply(rig, synAck) {
		t.Fatal("the SYN-ACK was not taken")
	}
	rig.receive()

	rig.nat.SetEgressDeliverer(nil)
	observer.awaitFinish(t)
	if reset := egressDeliverTestCheck(t, rig.receive()); !reset.Rst || reset.SequenceNumber != 5001 {
		t.Fatalf("the source was answered %+v, want a reset", reset)
	}
	if egressDeliverTestReply(rig, synAck) {
		t.Fatal("a flow whose deliverer was removed took an answer")
	}
	rig.send(egressTestTcpPacket(egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42003, 8080), tcpFlagSyn, 7000, 0, nil))
	if reset := egressTestParse(t, rig.receive()); !reset.Rst {
		t.Fatalf("a flow with no deliverer was answered %+v, want a reset", reset)
	}
	rig.close()
	// the host's reset went nowhere: its deliverer was gone
	deliverer.none(t)
}

// A reset from either end passes and ends the flow, its port back, and the NAT
// resets nothing more in the host.
func TestEgressDeliverTcpResetEndsTheFlowAndReleasesItsPort(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, fromHost := range []bool{false, true} {
		hook := newEgressDeliverTestHook(9, egressDeliverTestSource)
		rig, deliverer, observer := newEgressDeliverTestRig(t, hook, nil)
		path := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestShared, 42000, 8080)
		rig.send(egressTestTcpPacket(path, tcpFlagSyn, 1000, 0, nil))
		drawn := egressDeliverTestCheck(t, deliverer.take(t)).SourcePort
		answer := path.Reverse()
		answer.DestinationIp = net.IP(egressDeliverTestSource.AsSlice())
		answer.DestinationPort = drawn
		if !egressDeliverTestReply(rig, egressTestTcpPacket(answer, tcpFlagSyn|tcpFlagAck, 5000, 1001, nil)) {
			t.Fatal("the SYN-ACK was not taken")
		}
		rig.receive()
		if fromHost {
			if !egressDeliverTestReply(rig, egressTestTcpPacket(answer, tcpFlagRst, 5001, 0, nil)) {
				t.Fatal("the host's reset was not taken")
			}
			if reset := egressDeliverTestCheck(t, rig.receive()); !reset.Rst || reset.DestinationPort != 42000 {
				t.Fatalf("the source got %+v, not the host's reset", reset)
			}
		} else {
			rig.send(egressTestTcpPacket(path, tcpFlagRst, 1001, 0, nil))
			if reset := egressDeliverTestCheck(t, deliverer.take(t)); !reset.Rst || reset.SourcePort != drawn {
				t.Fatalf("the host got %+v, not the source's reset", reset)
			}
		}
		observer.awaitFinish(t)
		scope := egressDeliverPortScope{protocol: IpProtocolTcp, source: egressDeliverTestSource}
		if rig.nat.egress.deliver.portDrawn(scope, uint16(drawn)) {
			t.Fatal("a reset flow kept its port")
		}
		rig.close()
		deliverer.none(t)
	}
}

// An idle flow ends by itself, and a TCP connection it left open in the host is
// reset there at the source's next sequence number.
func TestEgressDeliverIdleEndsTheFlowAndResetsTheHost(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressTestHook()
	hook.setResolver(func(*EgressFlow) EgressDecision {
		return EgressDecision{Verdict: EgressVerdictDeliver, RuleTag: 9, IdleTimeout: time.Millisecond}
	})
	rig, deliverer, observer := newEgressDeliverTestRig(t, hook, nil)
	path := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080)
	rig.send(egressTestTcpPacket(path, tcpFlagSyn, 1000, 0, nil))
	observer.awaitFinish(t)
	if syn := egressDeliverTestCheck(t, deliverer.take(t)); !syn.Syn {
		t.Fatalf("the host's first packet was %+v", syn)
	}
	if reset := egressDeliverTestCheck(t, deliverer.take(t)); !reset.Rst || reset.SequenceNumber != 1001 {
		t.Fatalf("the host's last packet was %+v, not a reset at the source's next sequence number", reset)
	}
	if stats := rig.nat.EgressDeliverStats(); stats.ActiveFlowCount != 0 {
		t.Fatalf("stats %+v", stats)
	}
}

// Each side's FIN shortens a delivered TCP flow's idle to the closed timeout,
// after which it ends with no reset to the host.
func TestEgressDeliverTcpClosedFlowEndsAtTheClosedTimeout(t *testing.T) {
	assertMessagePoolOwnership(t)
	hook := newEgressTestHook()
	hook.setResolver(func(*EgressFlow) EgressDecision {
		return EgressDecision{Verdict: EgressVerdictDeliver, RuleTag: 9, IdleTimeout: time.Hour}
	})
	rig, deliverer, observer := newEgressDeliverTestRig(t, hook, func(settings *LocalUserNatSettings) {
		settings.EgressDeliverSettings.TcpClosedIdleTimeout = time.Millisecond
	})
	path := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestClient, 42000, 8080)
	rig.send(egressTestTcpPacket(path, tcpFlagSyn, 1000, 0, nil))
	deliverer.take(t)
	if !egressDeliverTestReply(rig, egressTestTcpPacket(path.Reverse(), tcpFlagSyn|tcpFlagAck, 5000, 1001, nil)) {
		t.Fatal("the SYN-ACK was not taken")
	}
	rig.receive()
	rig.send(egressTestTcpPacket(path, tcpFlagFin|tcpFlagAck, 1001, 5001, nil))
	deliverer.take(t)
	if !egressDeliverTestReply(rig, egressTestTcpPacket(path.Reverse(), tcpFlagFin|tcpFlagAck, 5001, 1002, nil)) {
		t.Fatal("the host's FIN was not taken")
	}
	rig.receive()
	observer.awaitFinish(t)
	rig.close()
	deliverer.none(t)
}

// What a deliver decision dials, or its refusal: the destination as sent, and
// never a target, a source of the other family, or one no host holds.
func TestEgressDialDeliverKeepsTheDestination(t *testing.T) {
	flow4 := &EgressFlow{Protocol: IpProtocolTcp, To: netip.MustParseAddrPort("198.51.100.10:8080")}
	flow6 := &EgressFlow{Protocol: IpProtocolTcp, To: netip.MustParseAddrPort("[2001:db8::10]:8080")}
	for _, c := range []struct {
		flow      *EgressFlow
		ipVersion int
		decision  EgressDecision
		ok        bool
	}{
		{flow: flow4, ipVersion: 4, decision: EgressDecision{Verdict: EgressVerdictDeliver}, ok: true},
		{flow: flow4, ipVersion: 4, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: egressDeliverTestSource}, ok: true},
		{flow: flow4, ipVersion: 4, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: netip.MustParseAddr("::ffff:198.51.100.1")}, ok: true},
		{flow: flow4, ipVersion: 4, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: netip.MustParseAddr("2001:db8::1")}, ok: false},
		{flow: flow4, ipVersion: 4, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: netip.MustParseAddr("0.0.0.0")}, ok: false},
		{flow: flow4, ipVersion: 4, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: netip.MustParseAddr("224.0.0.9")}, ok: false},
		{flow: flow4, ipVersion: 4, decision: EgressDecision{Verdict: EgressVerdictDeliver, Target: netip.MustParseAddrPort("127.0.0.1:8080")}, ok: false},
		{flow: flow6, ipVersion: 6, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: netip.MustParseAddr("2001:db8::1")}, ok: true},
		{flow: flow6, ipVersion: 6, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: egressDeliverTestSource}, ok: false},
		{flow: flow6, ipVersion: 6, decision: EgressDecision{Verdict: EgressVerdictDeliver, DeliverSource: netip.MustParseAddr("::ffff:198.51.100.1")}, ok: false},
	} {
		dial, ok := egressDial(c.flow, c.decision, c.ipVersion)
		if ok != c.ok || ok && dial != c.flow.To {
			t.Errorf("%+v on v%d dialed %s ok=%t, want ok=%t", c.decision, c.ipVersion, dial, ok, c.ok)
		}
	}
}

// A rewrite of either end keeps every checksum valid, matching a packet built
// with the new end, for TCP, UDP and ICMP echoes on both families; an IPv4
// datagram sent with no checksum keeps none.
func TestEgressDeliverRewriteKeepsChecksumsValid(t *testing.T) {
	source4 := netip.MustParseAddrPort("198.51.100.1:50001")
	source6 := netip.MustParseAddrPort("[2001:db8::1]:50001")
	tcp4 := egressDeliverTestPath(IpProtocolTcp, egressDeliverTestShared, 42000, 8080)
	udp6 := &IpPath{
		Version: 6, Protocol: IpProtocolUdp,
		SourceIp: net.ParseIP("2001:db8::46"), SourcePort: 42000,
		DestinationIp: net.ParseIP("2001:db8::10"), DestinationPort: 5353,
	}
	withSource := func(path *IpPath, end netip.AddrPort) *IpPath {
		rewritten := *path
		rewritten.SourceIp = net.IP(end.Addr().AsSlice())
		rewritten.SourcePort = int(end.Port())
		return &rewritten
	}
	for name, c := range map[string]struct {
		packet []byte
		end    netip.AddrPort
		want   []byte
	}{
		"tcp4": {
			packet: egressTestTcpPacket(tcp4, tcpFlagAck|tcpFlagPsh, 1001, 5001, []byte("payload")),
			end:    source4,
			want:   egressTestTcpPacket(withSource(tcp4, source4), tcpFlagAck|tcpFlagPsh, 1001, 5001, []byte("payload")),
		},
		"udp6": {
			packet: ipOosUdpPacket(udp6, []byte("query")),
			end:    source6,
			want:   ipOosUdpPacket(withSource(udp6, source6), []byte("query")),
		},
		"icmp4": {
			packet: testingIcmp4EchoPacket("192.0.2.46", "198.51.100.10", 77, 1, []byte("ping")),
			end:    source4,
			want:   testingIcmp4EchoPacket("198.51.100.1", "198.51.100.10", 50001, 1, []byte("ping")),
		},
		"icmp6": {
			packet: testingIcmp6EchoPacket("2001:db8::46", "2001:db8::10", 77, 1, []byte("ping")),
			end:    source6,
			want:   testingIcmp6EchoPacket("2001:db8::1", "2001:db8::10", 50001, 1, []byte("ping")),
		},
	} {
		packet := slices.Clone(c.packet)
		if !egressDeliverRewrite(packet, true, c.end) {
			t.Fatalf("%s: not rewritten", name)
		}
		if !bytes.Equal(packet, c.want) {
			t.Fatalf("%s: rewrote\n%x, want\n%x", name, packet, c.want)
		}
		back := c.packet
		restored := slices.Clone(packet)
		path, _ := ParseIpPath(back)
		original := netip.AddrPortFrom(egressDeliverAddr(path.SourceIp, path.Version), uint16(path.SourcePort))
		if !egressDeliverRewrite(restored, true, original) || !bytes.Equal(restored, back) {
			t.Fatalf("%s: rewriting back did not restore the packet", name)
		}
	}

	noChecksum := ipOosUdpPacket(egressDeliverTestPath(IpProtocolUdp, egressDeliverTestShared, 42000, 5353), []byte("query"))
	noChecksum[Ipv4HeaderSizeWithoutExtensions+6] = 0
	noChecksum[Ipv4HeaderSizeWithoutExtensions+7] = 0
	if !egressDeliverRewrite(noChecksum, true, source4) ||
		binary.BigEndian.Uint16(noChecksum[Ipv4HeaderSizeWithoutExtensions+6:]) != 0 ||
		checksumFinish(checksumAdd(0, noChecksum[:Ipv4HeaderSizeWithoutExtensions])) != 0 {
		t.Fatal("an ipv4 datagram sent with no checksum gained one, or its header checksum broke")
	}
	if egressDeliverRewrite(egressTestTcpPacket(tcp4, tcpFlagSyn, 1, 0, nil), true, source6) {
		t.Fatal("an ipv4 packet took an ipv6 source")
	}
}

// Ports come back to a range only after the rest of it, and a full range
// refuses.
func TestEgressDeliverPortsComeBackAfterTheRestOfTheRange(t *testing.T) {
	settings := DefaultEgressDeliverSettings()
	settings.SourcePortFirst = 50000
	settings.SourcePortLast = 50002
	deliver := newLocalUserNatDeliver(settings, nil, NewNoopLogger())
	scope := egressDeliverPortScope{protocol: IpProtocolTcp, source: egressDeliverTestSource}
	draw := func() (uint16, bool) {
		deliver.stateLock.Lock()
		defer deliver.stateLock.Unlock()
		return deliver.drawPortWithLock(scope)
	}
	release := func(port uint16) {
		deliver.releasePort(&egressDeliverFlow{protocol: IpProtocolTcp, deliverSource: egressDeliverTestSource, deliverPort: port, portDrawn: true})
	}
	first, _ := draw()
	second, _ := draw()
	release(first)
	third, _ := draw()
	if first != 50000 || second != 50001 || third != 50002 {
		t.Fatalf("drew %d, %d, %d", first, second, third)
	}
	if again, _ := draw(); again != 50000 {
		t.Fatalf("drew %d after the range went round, want the released 50000", again)
	}
	if port, ok := draw(); ok {
		t.Fatalf("a full range drew %d", port)
	}
	settings.SourcePortLast = 49999
	empty := newLocalUserNatDeliver(settings, nil, NewNoopLogger())
	empty.stateLock.Lock()
	_, ok := empty.drawPortWithLock(scope)
	empty.stateLock.Unlock()
	if ok {
		t.Fatal("an empty range drew a port")
	}
}

// Each queued packet is charged to the NAT's budget until it is written: a
// packet the budget cannot take drops, and the charge goes back once the writer
// has written what it took.
func TestEgressDeliverQueueChargesTheNatBudget(t *testing.T) {
	assertMessagePoolOwnership(t)
	packet := MessagePoolCopy(make([]byte, 100))
	cost := natPacketMemoryByteCount(packet)
	budget := NewTransferMemoryBudget(cost)
	deliverer := newEgressDeliverTestDeliverer()
	deliverer.hold = make(chan struct{})
	deliver := newLocalUserNatDeliver(DefaultEgressDeliverSettings(), budget, NewNoopLogger())
	if !deliver.install(deliverer) {
		t.Fatal("the deliverer was not installed")
	}
	box := deliver.current()
	if !box.offer(packet) {
		MessagePoolReturn(packet)
		t.Fatal("a packet within the budget was refused")
	}
	select {
	case <-deliverer.writing:
	case <-time.After(egressTestTimeout):
		t.Fatal("the writer never took the packet")
	}
	second := MessagePoolCopy(make([]byte, 100))
	if box.offer(second) {
		t.Fatal("a packet past the budget was queued")
	}
	MessagePoolReturn(second)
	if used := budget.UsedByteCount(); used != cost {
		t.Fatalf("the budget holds %d bytes for the packet being written, want %d", used, cost)
	}
	close(deliverer.hold)
	deliverer.take(t)
	deliver.close()
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the budget still holds %d bytes after the write", used)
	}
}

// A replaced deliverer is written nothing offered after its replacement, and
// what waited in its queue drops, counted; the write already under way
// finishes.
func TestEgressDeliverReplacedDelivererIsWrittenNothingMore(t *testing.T) {
	assertMessagePoolOwnership(t)
	deliverer := newEgressDeliverTestDeliverer()
	deliverer.hold = make(chan struct{})
	deliver := newLocalUserNatDeliver(DefaultEgressDeliverSettings(), nil, NewNoopLogger())
	if !deliver.install(deliverer) {
		t.Fatal("the deliverer was not installed")
	}
	box := deliver.current()
	offer := func(payload string) bool {
		packet := MessagePoolCopy([]byte(payload))
		if box.offer(packet) {
			return true
		}
		MessagePoolReturn(packet)
		return false
	}
	if !offer("first") {
		t.Fatal("the first packet was refused")
	}
	select {
	case <-deliverer.writing:
	case <-time.After(egressTestTimeout):
		t.Fatal("the writer never took the first packet")
	}
	if !offer("queued") {
		t.Fatal("a packet behind the held write was refused")
	}
	if !deliver.install(nil) {
		t.Fatal("the deliverer was not removed")
	}
	if offer("late") {
		t.Fatal("a packet offered after the removal was queued")
	}
	close(deliverer.hold)
	if written := deliverer.take(t); string(written) != "first" {
		t.Fatalf("the write under way wrote %q", written)
	}
	deliver.close()
	deliverer.none(t)
	if dropped := deliver.droppedPacketCount.Load(); dropped != 1 {
		t.Fatalf("%d queued packets dropped, want 1", dropped)
	}
}

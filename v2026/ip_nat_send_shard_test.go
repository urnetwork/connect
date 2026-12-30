package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The local nat's send shard hands a packet to its flow without waiting
// (runSendShard). One flow whose upstream stopped reading fills its send
// queue; the next packet for it is dropped, counted, and its charges given
// back at once, and another flow's request and download, with the ACKs the
// download needs, move while the stalled flow still holds its full queue. The
// stalled flow is TCP, UDP or ICMP in turn; the other is a TCP download.
// Before, the shard waited out the stalled flow's WriteTimeout (60 s for TCP,
// 15 s for UDP and ICMP) inside that flow's send, and every other flow's
// packets waited behind it: on a 4 MiB ledger another flow's download timed
// out after 20 s with 3.2 MB free. Runs in virtual time over in-memory
// upstreams.
func TestNatSendShardNeverWaitsOnAFullFlow(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, stalledProtocol := range []IpProtocol{IpProtocolTcp, IpProtocolUdp, IpProtocolIcmp} {
		t.Run(stalledProtocol.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testNatSendShardNeverWaitsOnAFullFlow(t, stalledProtocol)
			})
		})
	}
}

// An echo backend whose writes never finish, so its flow's sender stalls in
// the first one. Both calls end with the flow.
type natSendShardStalledEcho struct {
	ctx context.Context
}

func (self *natSendShardStalledEcho) WriteEcho(time.Time, int, uint16, []byte) error {
	<-self.ctx.Done()
	return net.ErrClosed
}

func (self *natSendShardStalledEcho) ReadEcho(time.Time) (uint16, []byte, error) {
	<-self.ctx.Done()
	return 0, nil, net.ErrClosed
}

func (self *natSendShardStalledEcho) Close() {}

func testNatSendShardNeverWaitsOnAFullFlow(t *testing.T, stalledProtocol IpProtocol) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	budget := NewTransferMemoryBudget(mib(4))
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	settings.Log = NewNoopLogger()

	sourceIp := net.IPv4(192, 0, 2, 1).To4()
	stalledIp := net.IPv4(198, 51, 100, 1).To4()
	healthyIp := net.IPv4(203, 0, 113, 1).To4()
	const sourcePort, stalledPort, healthyPort = 40000, 1001, 1002
	const icmpIdentifier = 7

	// in-memory upstreams; the stalled flow's is never read
	stalledLocal, stalledUpstream := net.Pipe()
	healthyLocal, healthyUpstream := net.Pipe()
	dial := &DialContextSettings{DialContext: func(_ context.Context, network string, address string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(address)
		if strings.HasPrefix(network, "tcp") && port == strconv.Itoa(healthyPort) {
			return healthyLocal, nil
		}
		if port == strconv.Itoa(stalledPort) {
			return stalledLocal, nil
		}
		return nil, errors.New("unexpected dial")
	}}
	settings.TcpBufferSettings.DialContextSettings = dial
	settings.UdpBufferSettings.DialContextSettings = dial
	settings.IcmpBufferSettings.newEgressForTest = func(ctx context.Context, _ int, _ net.IP, _ *IcmpBufferSettings) (icmpEgress, error) {
		return &natSendShardStalledEcho{ctx: ctx}, nil
	}

	// the stalled flow's send queue, as the shard last handed it a packet
	var stalledQueueFull, stalledAlive atomic.Pointer[func() bool]
	settings.TcpBufferSettings.beforeSequenceSendForTest = func(sequence *TcpSequence) {
		if sequence.destinationPort == stalledPort {
			full := func() bool { return len(sequence.sendItems) == cap(sequence.sendItems) }
			alive := func() bool { return sequence.ctx.Err() == nil }
			stalledQueueFull.Store(&full)
			stalledAlive.Store(&alive)
		}
	}
	settings.UdpBufferSettings.beforeSequenceSendForTest = func(sequence *UdpSequence) {
		full := func() bool { return len(sequence.sendItems) == cap(sequence.sendItems) }
		alive := func() bool { return sequence.ctx.Err() == nil }
		stalledQueueFull.Store(&full)
		stalledAlive.Store(&alive)
	}
	settings.IcmpBufferSettings.beforeSequenceSendForTest = func(sequence *IcmpSequence) {
		full := func() bool { return len(sequence.sendItems) == cap(sequence.sendItems) }
		alive := func() bool { return sequence.ctx.Err() == nil }
		stalledQueueFull.Store(&full)
		stalledAlive.Store(&alive)
	}

	nat, err := TryNewLocalUserNat(ctx, "send-shard", settings)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		stalledUpstream.Close()
		healthyUpstream.Close()
		nat.CloseAndWait(context.Background())
		if used := budget.UsedByteCount(); used != 0 {
			t.Errorf("the closed nat left %d bytes charged", used)
		}
	}()
	source := SourceId(NewId())
	send := func(packet []byte) {
		if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, 0) {
			MessagePoolReturn(packet)
			t.Errorf("the nat's dispatch queue refused a packet")
		}
	}

	// the device's side of each TCP flow, keyed by the remote port
	type tcpPeer struct {
		sendNext    uint32
		receiveNext uint32
		synAcked    bool
		received    int
	}
	var peerLock sync.Mutex
	peers := map[int]*tcpPeer{stalledPort: {sendNext: 101}, healthyPort: {sendNext: 101}}
	tcpPacket := func(remoteIp net.IP, remotePort int, flags byte, seq uint32, ack uint32, payload []byte) []byte {
		// a ConnectionState builds the packets a nat returns; swapped, it
		// builds the device's
		state := ConnectionState{ipVersion: 4, sourceIp: remoteIp, sourcePort: uint16(remotePort),
			destinationIp: sourceIp, destinationPort: sourcePort, sendSeq: ack, windowSize: 8 * 1024}
		return state.tcpPacket(flags, seq, payload)
	}
	download := bytes.Repeat([]byte{7}, 64*1024)
	complete := make(chan struct{})
	var completeOnce sync.Once
	nat.AddReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		ipProtocol, remoteIp, deviceIp, transport, ok := parseIpv4(packet)
		var tcp parsedTcp
		if !ok || ipProtocol != ipProtocolNumberTcp || !parseTcpPacket(remoteIp, deviceIp, transport, &tcp) {
			return
		}
		peerLock.Lock()
		peer := peers[int(tcp.sourcePort)]
		if peer == nil || !tcp.syn && len(tcp.payload) == 0 {
			peerLock.Unlock()
			return
		}
		if tcp.syn {
			peer.receiveNext = tcp.seq + 1
			peer.synAcked = true
		} else if tcp.seq == peer.receiveNext {
			peer.receiveNext += uint32(len(tcp.payload))
			peer.received += len(tcp.payload)
		}
		ack := tcpPacket(remoteIp, int(tcp.sourcePort), tcpFlagAck, peer.sendNext, peer.receiveNext, nil)
		done := int(tcp.sourcePort) == healthyPort && peer.received == len(download)
		peerLock.Unlock()
		// a shared callback: never wait
		if !nat.SendPacket(source, protocol.ProvideMode_Network, ack, 0) {
			MessagePoolReturn(ack)
		}
		if done {
			completeOnce.Do(func() { close(complete) })
		}
	})

	// the healthy flow's upstream answers a one-byte request with the download
	upstreamDone := make(chan error, 1)
	go func() {
		request := make([]byte, 1)
		if _, err := io.ReadFull(healthyUpstream, request); err != nil {
			upstreamDone <- err
			return
		}
		_, err := healthyUpstream.Write(download)
		upstreamDone <- err
	}()

	// open both flows
	send(tcpPacket(healthyIp, healthyPort, tcpFlagSyn, 100, 0, nil))
	if stalledProtocol == IpProtocolTcp {
		send(tcpPacket(stalledIp, stalledPort, tcpFlagSyn, 100, 0, nil))
	}
	synctest.Wait()
	peerLock.Lock()
	opened := peers[healthyPort].synAcked && (stalledProtocol != IpProtocolTcp || peers[stalledPort].synAcked)
	peerLock.Unlock()
	if !opened {
		t.Fatal("the TCP handshakes did not complete")
	}

	// fill the stalled flow's send queue, one packet at a time
	payload := bytes.Repeat([]byte{3}, 1000)
	stalledSequenceNumber := 0
	sendStalled := func() {
		switch stalledProtocol {
		case IpProtocolTcp:
			peerLock.Lock()
			peer := peers[stalledPort]
			packet := tcpPacket(stalledIp, stalledPort, tcpFlagAck|tcpFlagPsh, peer.sendNext, peer.receiveNext, payload)
			peer.sendNext += uint32(len(payload))
			peerLock.Unlock()
			send(packet)
		case IpProtocolUdp:
			send(MessagePoolCopy(ipOosUdpPacket(&IpPath{Version: 4, Protocol: IpProtocolUdp,
				SourceIp: sourceIp, SourcePort: sourcePort, DestinationIp: stalledIp, DestinationPort: stalledPort}, payload)))
		case IpProtocolIcmp:
			send(MessagePoolCopy(testingIcmp4EchoPacket(sourceIp.String(), stalledIp.String(), icmpIdentifier, stalledSequenceNumber, payload[:56])))
		}
		stalledSequenceNumber += 1
	}
	queueFull := func() bool {
		full := stalledQueueFull.Load()
		return full != nil && (*full)()
	}
	alive := func() bool {
		alive := stalledAlive.Load()
		return alive != nil && (*alive)()
	}
	for range 256 {
		sendStalled()
		synctest.Wait()
		if queueFull() {
			break
		}
	}
	if !queueFull() || !alive() {
		t.Fatalf("the stalled flow's send queue did not fill (full %t, alive %t)", queueFull(), alive())
	}
	if drops := nat.FlowStats().FlowQueueFullDropCount; drops != 0 {
		t.Fatalf("%d packets dropped before the queue filled", drops)
	}

	// one more packet for the full flow: dropped at once and counted, with
	// its charges given back
	usedBefore := budget.UsedByteCount()
	sendStalled()
	synctest.Wait()
	if drops := nat.FlowStats().FlowQueueFullDropCount; drops != 1 {
		t.Errorf("%d packets dropped for the full flow, want the one that found it full", drops)
	}
	if used := budget.UsedByteCount(); used != usedBefore {
		t.Errorf("the ledger holds %d bytes after the drop, want the %d it held before the packet", used, usedBefore)
	}

	// the healthy flow's request and download move while the stalled flow
	// holds its full queue
	start := time.Now()
	peerLock.Lock()
	request := tcpPacket(healthyIp, healthyPort, tcpFlagAck|tcpFlagPsh, peers[healthyPort].sendNext, peers[healthyPort].receiveNext, []byte{1})
	peers[healthyPort].sendNext += 1
	peerLock.Unlock()
	send(request)
	select {
	case <-complete:
	case <-ctx.Done():
		t.Fatalf("the healthy flow's download did not finish: %v", ctx.Err())
	}
	elapsed := time.Since(start)
	writeTimeout := map[IpProtocol]time.Duration{
		IpProtocolTcp:  nat.settings.TcpBufferSettings.WriteTimeout,
		IpProtocolUdp:  nat.settings.UdpBufferSettings.WriteTimeout,
		IpProtocolIcmp: nat.settings.IcmpBufferSettings.WriteTimeout,
	}[stalledProtocol]
	t.Logf("the %d-byte download took %v of virtual time", len(download), elapsed)
	if writeTimeout <= elapsed {
		t.Errorf("the download took %v, waiting out the stalled flow's write timeout %v", elapsed, writeTimeout)
	}
	if !queueFull() || !alive() {
		t.Errorf("the stalled flow let go of its queue before the download finished (full %t, alive %t)", queueFull(), alive())
	}
	if drops := nat.FlowStats().FlowQueueFullDropCount; drops != 1 {
		t.Errorf("%d packets dropped, want only the stalled flow's one", drops)
	}
	if err := <-upstreamDone; err != nil {
		t.Errorf("the healthy upstream: %v", err)
	}
}

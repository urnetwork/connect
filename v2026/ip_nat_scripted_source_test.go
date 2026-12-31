package connect

// A nat in a synctest bubble whose flows' upstreams are pipes and whose source
// is scripted. Time stands still: a test's waits end with each goroutine
// blocked, so what a flow has not received by then it receives only once
// something times out.

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A scripted source of TCP flows through one nat, each flow's upstream a
// pipe. The source's app reads all it receives and acknowledges it.
type natScriptedTcpSource struct {
	t      *testing.T
	ctx    context.Context
	budget *TransferMemoryBudget
	nat    *LocalUserNat
	source TransferPath
	// a flow's two ends of its upstream, the nat's first
	newPipe func() (net.Conn, net.Conn)

	stateLock sync.Mutex
	// by the flow's source port
	flows map[int]*natScriptedTcpFlow
}

// One flow: its path, its upstream's end of the pipe, and what its source
// has received.
type natScriptedTcpFlow struct {
	path        *IpPath
	local       net.Conn
	origin      net.Conn
	established chan struct{}

	// guarded by the source's stateLock
	receiveNext uint32
	synAcked    bool
	received    []byte
	// it acknowledges nothing
	silent bool
}

func newNatScriptedTcpSource(t *testing.T, ctx context.Context, budget *TransferMemoryBudget) *natScriptedTcpSource {
	t.Helper()
	self := &natScriptedTcpSource{t: t, ctx: ctx, budget: budget, source: SourceId(NewId()), newPipe: net.Pipe, flows: map[int]*natScriptedTcpFlow{}}
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	settings.Log = NewNoopLogger()
	settings.TcpBufferSettings.Log = NewNoopLogger()
	settings.TcpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: func(_ context.Context, _ string, address string) (net.Conn, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, flow := range self.flows {
			if flow.path.DestinationHostPort() == address {
				return flow.local, nil
			}
		}
		return nil, net.ErrClosed
	}}
	nat, err := TryNewLocalUserNat(ctx, "scripted-source", settings)
	if err != nil {
		t.Fatal(err)
	}
	self.nat = nat
	nat.AddReceivePacketCallback(self.receive)
	return self
}

// The nat's packets to the source: the handshake's SYN-ACK and data, each
// acknowledged at once.
func (self *natScriptedTcpSource) receive(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
	_, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
	var tcp parsedTcp
	if !ok || !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) || (!tcp.syn && len(tcp.payload) == 0) {
		return
	}
	flow, ack := func() (*natScriptedTcpFlow, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		flow := self.flows[int(tcp.destinationPort)]
		if flow == nil {
			return nil, false
		}
		if tcp.syn {
			if flow.synAcked {
				return flow, false
			}
			flow.synAcked = true
			flow.receiveNext = tcp.seq + 1
			return flow, true
		}
		if tcp.seq == flow.receiveNext {
			flow.received = append(flow.received, tcp.payload...)
			flow.receiveNext += uint32(len(tcp.payload))
		}
		return flow, true
	}()
	if flow == nil || !ack {
		return
	}
	// a pure acknowledgement takes no packet bytes of the ledger
	self.send(flow.packet(tcpFlagAck, 101, self.receiveNext(flow), nil))
	if tcp.syn {
		close(flow.established)
	}
}

func (self *natScriptedTcpSource) receiveNext(flow *natScriptedTcpFlow) uint32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return flow.receiveNext
}

func (self *natScriptedTcpSource) receivedBytes(flow *natScriptedTcpFlow) []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return bytes.Clone(flow.received)
}

// Hands a packet to the nat; false when the nat refused it.
func (self *natScriptedTcpSource) send(packet []byte) bool {
	if self.nat.SendPacket(self.source, protocol.ProvideMode_Network, packet, 0) {
		return true
	}
	MessagePoolReturn(packet)
	return false
}

// Opens a flow to destinationIp and waits for its handshake.
func (self *natScriptedTcpSource) open(destinationIp net.IP, sourcePort int) *natScriptedTcpFlow {
	self.t.Helper()
	flow, opened := self.tryOpen(destinationIp, sourcePort)
	if !opened {
		self.t.Fatal("a flow's handshake did not complete")
	}
	return flow
}

// As open; false when the handshake did not complete, as for a flow that the
// nat refused.
func (self *natScriptedTcpSource) tryOpen(destinationIp net.IP, sourcePort int) (*natScriptedTcpFlow, bool) {
	self.t.Helper()
	local, origin := self.newPipe()
	flow := &natScriptedTcpFlow{
		path: &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1).To4(), SourcePort: sourcePort,
			DestinationIp: destinationIp.To4(), DestinationPort: 443},
		local: local, origin: origin, established: make(chan struct{}),
	}
	self.stateLock.Lock()
	self.flows[sourcePort] = flow
	self.stateLock.Unlock()
	if !self.send(MessagePoolCopy(ipOosTcpPacketSequence(flow.path, tcpFlagSyn, 100, nil))) {
		self.t.Fatal("the nat refused a SYN")
	}
	synctest.Wait()
	select {
	case <-flow.established:
		return flow, true
	default:
		return flow, false
	}
}

// The source's packet of flow, its window open.
func (self *natScriptedTcpFlow) packet(flags byte, seq uint32, ack uint32, payload []byte) []byte {
	state := ConnectionState{ipVersion: 4, sourceIp: self.path.DestinationIp, sourcePort: uint16(self.path.DestinationPort),
		destinationIp: self.path.SourceIp, destinationPort: uint16(self.path.SourcePort), sendSeq: ack, windowSize: 65535}
	return state.tcpPacket(flags, seq, payload)
}

// A call beside an upload of the same device, whose messages wait for the exit's
// answers. A call's packets need no answer.
package connect

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	ownUploadPort               = 41000
	ownCallPort                 = 42000
	ownStreamPort               = 42001
	ownCallPayloadByteCount     = 172
	ownDatagramPayloadByteCount = 1200
	ownUploadGroupByteCount     = 4 * 1240
)

// A computer, which bounds no memory, and its exit. The test carries what they send.
type ownUploadFixture struct {
	*windowRoundFixture
	channel *multiClientChannel
	flows   map[int]*ownUploadFlow
}

type ownUploadFlow struct {
	path   *IpPath
	update *multiClientChannelUpdate
}

func newOwnUploadFixture(t *testing.T, windowByteCount ByteCount) *ownUploadFixture {
	t.Helper()
	self := &ownUploadFixture{flows: map[int]*ownUploadFlow{}}
	self.windowRoundFixture = newWindowRoundFixture(t, func(settings *SendBufferSettings) {
		settings.SequenceBufferSize = DefaultSendBufferSettings().SequenceBufferSize
		settings.ResendQueueMaxByteCount = windowByteCount
	}, nil, TransportTypeH1)
	self.channel = newPacketTransferTestChannel()
	self.channel.ctx, self.channel.client = self.ctx, self.sender
	self.channel.args = &multiClientChannelArgs{Destination: RequireMultiHopId(self.receiver.ClientId())}
	for port, ipProtocol := range map[int]IpProtocol{
		ownUploadPort: IpProtocolTcp, ownCallPort: IpProtocolUdp, ownStreamPort: IpProtocolUdp,
	} {
		path := &IpPath{Version: 4, Protocol: ipProtocol,
			SourceIp: net.IPv4(192, 0, 2, 10).To4(), SourcePort: port,
			DestinationIp: net.IPv4(203, 0, 113, 7).To4(), DestinationPort: 443}
		update := newMultiClientChannelUpdate(self.ctx, path)
		update.client.Store(self.channel)
		t.Cleanup(update.Close)
		self.flows[port] = &ownUploadFlow{path: path, update: update}
	}
	// the upload began through this exit, and its site answered
	update := self.flows[ownUploadPort].update
	update.synGenerationSeen, update.sequenceClient = true, self.channel
	update.sequenceRecovery = tcpCollapseRecovery{client: self.channel, seen: true, peerSeen: true}
	return self
}

// An app sends packets that belong together. Returns whether the device took them.
func (self *ownUploadFixture) offer(port int, timeout time.Duration, packets ...[]byte) bool {
	flow := self.flows[port]
	group := &parsedPacketGroup{ipPath: flow.path}
	for _, packet := range packets {
		packet = MessagePoolCopy(packet)
		path, payload, err := ParseIpPathWithPayload(packet)
		if err != nil {
			self.t.Errorf("parse a packet of the test: %v", err)
			return false
		}
		group.packets = append(group.packets, parsedPacket{packet: packet, ipPath: path, payload: payload})
		group.byteCount += ByteCount(len(packet))
	}
	group.prepareCollapseAdmission(flow.update)
	accepted, _ := self.channel.SendGroupDetailedWithAck(group, timeout, flow.path.Protocol == IpProtocolTcp)
	if !accepted {
		for _, packet := range group.packets {
			MessagePoolReturn(packet.packet)
		}
	}
	return accepted
}

// Uploads as fast as the device takes it, and byteCount in all.
func (self *ownUploadFixture) upload(byteCount int) {
	done := make(chan struct{})
	self.workerDones = append(self.workerDones, done)
	go func() {
		defer close(done)
		payload := bytes.Repeat([]byte{0x5c}, 1240)
		for sent := 0; sent < byteCount && self.ctx.Err() == nil; {
			packets := [][]byte{}
			for range ownUploadGroupByteCount / len(payload) {
				packets = append(packets, ipOosTcpPacketSequence(self.flows[ownUploadPort].path, tcpFlagAck, uint32(1+sent), payload))
				sent += len(payload)
			}
			if !self.offer(ownUploadPort, time.Hour, packets...) && self.ctx.Err() == nil {
				self.t.Error("the device refused the upload")
				return
			}
		}
	}()
}

func (self *ownUploadFixture) datagram(port int, number uint32, payloadByteCount int) bool {
	payload := make([]byte, payloadByteCount)
	binary.BigEndian.PutUint32(payload, number)
	return self.offer(port, 0, ipOosUdpPacket(self.flows[port].path, payload))
}

// While the upload waits for the exit's answers, each packet of the call leaves at once.
func TestACallGoesOnBesideOnesOwnUploadThatWaits(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newOwnUploadFixture(t, kib(128))
		f.upload(1 << 30)
		// what left since the last call, and whether that packet was among it
		left := func(number uint32) (datagram bool) {
			synctest.Wait()
			for len(f.senderOut) != 0 {
				frame := f.take(f.senderOut)
				for _, message := range frame.pack.Frames {
					if frame.pack.Nack && binary.BigEndian.Uint32(message.MessageBytes[28:]) == number {
						datagram = true
					}
				}
				f.drop(frame)
			}
			return
		}
		left(0)
		if sequence := f.sequence(); !sequence.resendCapacityUnavailable.Load() || sequence.resendQueue.lifetimeBudget {
			t.Fatal("premise: the upload of a computer waits for answers")
		}
		if !f.flows[ownUploadPort].update.uploads(time.Now()) {
			t.Fatal("premise: the device knows the connection for an upload")
		}
		const packetCount = 1000
		late, first := 0, -1
		for number := range uint32(packetCount) {
			taken := f.datagram(ownCallPort, number, ownCallPayloadByteCount)
			if !left(number) || !taken {
				late++
				if first < 0 {
					first = int(number)
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if late != 0 {
			t.Errorf("%d of %d packets of the call didn't leave at once, the first of them packet %d", late, packetCount, first)
		}
	})
}

// Beside datagrams that would fill the line twice, an upload keeps the share of the
// line that it has a right to, also once it goes on after waiting for answers.
func TestAnUploadKeepsItsShareBesideItsOwnDevicesDatagrams(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const (
			lineBitRate     = 10_000_000
			streamBitRate   = 2 * lineBitRate
			uploadByteCount = 4 << 20
			pause           = 5 * time.Second
		)
		f := newOwnUploadFixture(t, kib(128))
		answers := make(chan struct{})
		uploaded := f.connect(lineBitRate, 10*time.Millisecond, answers)
		streamed := make(chan struct{})
		f.workerDones = append(f.workerDones, streamed)
		go func() {
			defer close(streamed)
			for number := uint32(0); f.ctx.Err() == nil; number++ {
				f.datagram(ownStreamPort, number, ownDatagramPayloadByteCount)
				time.Sleep(ownDatagramPayloadByteCount * 8 * time.Second / streamBitRate)
			}
		}()
		f.upload(uploadByteCount)
		time.Sleep(pause)
		close(answers)
		start := time.Now()
		// its turns' share of the line, and a fifth more for headers and the start
		limit := (datagramTurnShare + 1) * uploadByteCount * 8 * time.Second / lineBitRate * 6 / 5
		deadline := time.After(limit)
		for received := 0; received < uploadByteCount; {
			select {
			case byteCount := <-uploaded:
				received += byteCount
			case <-deadline:
				t.Fatalf("%d of %d bytes of the upload arrived in %v", received, uploadByteCount, limit)
			}
		}
		t.Logf("the upload took %v of at most %v", time.Since(start), limit)
	})
}

// A line between the device and its exit, whose answers wait until answers is closed.
// Returns the byte counts of the upload's packets as they arrive.
func (self *ownUploadFixture) connect(bitRate int, delay time.Duration, answers <-chan struct{}) <-chan int {
	var workers sync.WaitGroup
	deliver := func(to Route, frame []byte) {
		select {
		case to <- frame:
		case <-self.ctx.Done():
			MessagePoolReturn(frame)
		}
	}
	forwardFlightGateTestLane(self.ctx, &workers, self.senderOut, flightGateTestLaneSettings{
		latency: delay, queueFrames: 4096,
		prepare: func(frame []byte) (bool, <-chan struct{}) {
			time.Sleep(time.Duration(len(frame)*8) * time.Second / time.Duration(bitRate))
			return true, nil
		},
		deliver: func(frame []byte, _ uint64) { deliver(self.receiverIn, frame) },
	})
	forwardFlightGateTestLane(self.ctx, &workers, self.receiverOut, flightGateTestLaneSettings{
		latency: delay, queueFrames: 4096,
		deliver: func(frame []byte, _ uint64) {
			select {
			case <-answers:
			case <-self.ctx.Done():
			}
			deliver(self.senderIn, frame)
		},
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		workers.Wait()
	}()
	self.workerDones = append(self.workerDones, done)
	uploaded := make(chan int, 1<<14)
	self.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if path, payload, err := ParseIpPathWithPayload(frame.MessageBytes); err == nil && path.Protocol == IpProtocolTcp {
				uploaded <- len(payload)
			}
		}
	})
	return uploaded
}

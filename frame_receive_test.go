package connect

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/urnetwork/connect/protocol"
)

// Encodes a Pack of frameCount distinct tunnel-MTU packet frames.
func decodeTestPack(frameCount int) ([]*protocol.Frame, *sendPackFrame) {
	frames := make([]*protocol.Frame, frameCount)
	for i := range frames {
		frames[i] = &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider, MessageBytes: bytes.Repeat([]byte{byte(i + 1)}, DefaultMtu-i), Raw: true}
	}
	return frames, &sendPackFrame{path: TransferPath{DestinationId: NewId(), SourceId: NewId()}, messageId: NewId(), sequenceId: NewId(), frames: frames, tagSendTime: 1}
}

// A Pack failing to decode returns the frames it copied, with either decoder,
// for an inline or block frame truncated or of a wrong wire type.
func TestPackDecodeFailureReturnsTheFramesAlreadyCopied(t *testing.T) {
	assertMessagePoolOwnership(t)
	_, m := decodeTestPack(6)
	packBytes := m.appendPack(nil)
	var fields, frames []int
	for offset := 0; offset < len(packBytes); {
		num, typ, n := protowire.ConsumeTag(packBytes[offset:])
		fieldBytes := protowire.ConsumeFieldValue(num, typ, packBytes[offset+n:])
		if n < 0 || fieldBytes < 0 {
			t.Fatal(offset)
		}
		if num == 5 && typ == protowire.BytesType {
			_, lengthBytes := protowire.ConsumeVarint(packBytes[offset+n:])
			fields, frames = append(fields, offset), append(frames, offset+n+lengthBytes)
		}
		offset += n + fieldBytes
	}
	var inputs [][]byte
	// the second frame is inline, the fifth in a block
	for _, i := range []int{1, 4} {
		corrupt := bytes.Clone(packBytes)
		corrupt[frames[i]] = byte(1<<3 | protowire.BytesType)
		inputs = append(inputs, packBytes[:frames[i]+40], packBytes[:fields[i]+1], corrupt)
	}
	for i, input := range inputs {
		owner, ownedOk := decodePackOwned(input)
		pack, ok := decodePack(input)
		if len(fields) != 6 || ownedOk || owner != nil || ok || pack != nil {
			t.Fatal(i, len(fields))
		}
	}
}

// Owned decode takes frames past the inline two from blocks of at most one H1
// group.
func TestOwnedPackDecodeTakesFramesFromBlocks(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, n := range []int{6, len(decodedPackOwner{}.frames) + decodedPackOwnerOverflowFrames + 3} {
		frames, m := decodeTestPack(n)
		encoded := marshalSendPackTransferFrame(m)
		decoded := inboundDecodedTransferFrames.take()
		if !unmarshalOwnedTransferFrame(encoded, decoded, true) {
			t.Fatal(n)
		}
		pack := decoded.frame.Pack
		if len(pack.Frames) != len(frames) || n == 6 && cap(pack.Frames) != 6 {
			t.Fatal(n, len(pack.Frames), cap(pack.Frames))
		}
		for i, frame := range pack.Frames {
			if frame.MessageType != frames[i].MessageType || frame.Raw != frames[i].Raw || !bytes.Equal(frame.MessageBytes, frames[i].MessageBytes) {
				t.Fatal(i)
			}
		}
		inboundDecodedTransferFrames.put(decoded)
		MessagePoolReturn(encoded)
	}
}

// A Pack of thousands of empty frame fields decodes in linear work and memory:
// four times the fields allocate about four times the bytes.
func TestOwnedPackDecodeIsLinearInTheFrameCount(t *testing.T) {
	pack := func(n int) []byte {
		var b []byte
		for range n {
			b = protowire.AppendBytes(protowire.AppendTag(b, 5, protowire.BytesType), nil)
		}
		return b
	}
	if n := countPackFrames(pack(100), decodedPackOwnerOverflowFrames-1); n != decodedPackOwnerOverflowFrames-1 {
		t.Fatal(n)
	}
	bytesPerFrame := func(n int) float64 {
		b := pack(n)
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range 4 {
			owner, ok := decodePackOwned(b)
			if !ok || len(owner.pack.Frames) != n {
				t.Fatal(n)
			}
			owner.release()
		}
		runtime.ReadMemStats(&after)
		return float64(after.TotalAlloc-before.TotalAlloc) / float64(4*n)
	}
	if small, large := bytesPerFrame(4096), bytesPerFrame(4*4096); 1.5*small < large {
		t.Fatal(small, large)
	}
}

// A heartbeat reads as an empty message without a pooled buffer.
func TestFramedReadHeartbeatHoldsNoPooledBuffer(t *testing.T) {
	first, second := bytes.Repeat([]byte{0x51}, 1200), []byte("the frame after the heartbeat")
	wire := framedMessageTestWire(H1FramerProtocol, first, nil, second)
	newConn := func(wire []byte) *FramedMessageConn {
		conn, err := NewFramedMessageConn(newH1UpgradeScriptConn(wire), H1FramerProtocol, 16*1024, nil)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	conn := newConn(wire)
	framer, reader := NewFramer(DefaultFramerSettings(16*1024)), bufio.NewReader(bytes.NewReader(wire))
	before := MessagePoolOutstandingCount()
	for _, read := range []func() ([]byte, error){
		func() ([]byte, error) { _, message, err := ReadH1PooledMessage(conn, 16*1024); return message, err },
		func() ([]byte, error) { return framer.Read(reader) },
	} {
		for i, want := range [][]byte{first, {}, second} {
			got, err := read()
			pooled, _ := MessagePoolCheck(got)
			if err != nil || got == nil || !bytes.Equal(got, want) || pooled != (0 < len(want)) || len(want) == 0 && cap(got) != 0 || MessagePoolReturn(got) != pooled {
				t.Fatal(i, len(got), cap(got), pooled, err)
			}
		}
	}
	if _, err := framer.Read(reader); err != io.EOF || MessagePoolOutstandingCount() != before {
		t.Fatal(err)
	}
}

type receiveRun struct {
	parent  *RemoteUserNatMultiClient
	client  *multiClientChannel
	updates []*multiClientChannelUpdate
	batches [][][]byte
	observe func()
}

func newReceiveRun(t *testing.T, flows int) *receiveRun {
	t.Helper()
	assertMessagePoolOwnership(t)
	self := &receiveRun{}
	self.parent, self.client, self.updates, _, _ = committedBatchLeaseFixture(t, 4, slices.Repeat([]IpProtocol{IpProtocolTcp}, flows)...)
	self.client.log, self.client.packetStats = NewNoopLogger(), &clientWindowStats{log: NewNoopLogger()}
	self.client.args = &multiClientChannelArgs{ReceivePackets: self.parent.clientReceivePackets}
	self.parent.SetReceivePacketsCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packets [][]byte) {
		if self.observe != nil {
			self.observe()
		}
		batch := make([][]byte, len(packets))
		for i, packet := range packets {
			batch[i] = slices.Clone(packet)
		}
		self.batches = append(self.batches, batch)
	})
	return self
}

func (self *receiveRun) data(flow int, count int) [][]byte {
	packets := make([][]byte, count)
	for i := range packets {
		packets[i] = tcpAckBenchPacket(self.updates[flow].ipPath.Reverse(), uint32(1000*i), 7777, tcpFlagAck, 1000)
	}
	return packets
}

func (self *receiveRun) receive(t *testing.T, packets ...[]byte) {
	t.Helper()
	frames := make([]*protocol.Frame, len(packets))
	for i, packet := range packets {
		var err error
		if frames[i], err = ipPacketFromProviderFrame(packet, DefaultProtocolVersion); err != nil {
			t.Fatal(err)
		}
	}
	self.client.clientReceive(TransferPath{}, frames, Peer{ProvideMode: protocol.ProvideMode_Network})
}

// Each flow's delivery leases, then the parent's.
func (self *receiveRun) leases() []int64 {
	self.parent.stateLock.Lock()
	defer self.parent.stateLock.Unlock()
	var leases []int64
	for _, update := range self.updates {
		leases = append(leases, update.affinityDelivery.Load())
	}
	return append(leases, int64(len(self.parent.affinityDeliveries)))
}

func (self *receiveRun) requireDelivered(t *testing.T, want [][][]byte, leases ...int64) {
	t.Helper()
	if !reflect.DeepEqual(self.batches, want) || !slices.Equal(self.leases(), leases) {
		t.Fatal(len(self.batches), self.leases())
	}
}

// A flow's consecutive packets share one lease; their ingress and receive
// accounting is recorded before the delivery.
func TestReceiveRunSharesOneLeaseAcrossAFlowsConsecutivePackets(t *testing.T) {
	self := newReceiveRun(t, 1)
	packets := self.data(0, 6)
	packetBytes := int64(6 * len(packets[0]))
	// ingress, receive and event-bucket packets and bytes
	check := func(when string) {
		self.client.stateLock.Lock()
		defer self.client.stateLock.Unlock()
		counts := [6]int64{self.parent.packetStatsCounters.remoteIngressPacketCount.Load(), self.parent.packetStatsCounters.remoteIngressByteCount.Load(), int64(self.client.packetStats.receiveAckCount), int64(self.client.packetStats.receiveAckByteCount)}
		for _, bucket := range self.client.eventBuckets {
			counts[4] += int64(bucket.receiveAckCount)
			counts[5] += int64(bucket.receiveAckByteCount)
		}
		if counts != [6]int64{6, packetBytes, 6, packetBytes, 6, packetBytes} {
			t.Error(when, counts)
		}
	}
	self.observe = func() {
		if leases := self.leases(); !slices.Equal(leases, []int64{1, 1}) {
			t.Error(leases)
		}
		check("during the delivery")
	}
	self.receive(t, packets...)
	check("after the dispatch")
	self.requireDelivered(t, [][][]byte{packets}, 0, 0)
	update := self.updates[0]
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if !update.ingressAckSeen || update.ingressAckSequence != 7777 {
		t.Fatal(update.ingressAckSequence)
	}
}

// A run ends at another flow's packet and, delivered, before an unestablished
// one, in order.
func TestReceiveRunEndsAtAnotherFlowAndBeforeAnUnestablishedFlow(t *testing.T) {
	self := newReceiveRun(t, 2)
	a, b := self.data(0, 4), self.data(1, 2)
	stray := tcpAckBenchPacket(affinityTimeTestPath(4, 44199).Reverse(), 1, 1, tcpFlagAck, 1000)
	wantLeases := [][]int64{{2, 1, 2}, {1, 0, 1}}
	self.observe = func() {
		if leases := self.leases(); len(wantLeases) <= len(self.batches) || !slices.Equal(leases, wantLeases[len(self.batches)]) {
			t.Error(len(self.batches), leases)
		}
	}
	self.receive(t, a[0], a[1], b[0], b[1], a[2], stray, a[3])
	self.requireDelivered(t, [][][]byte{{a[0], a[1], b[0], b[1], a[2]}, a[3:]}, 0, 0, 0)
}

// A refused packet starts no run and holds up no other flow.
func TestReceiveRunAdmitsEveryPacketOfARefusedFlow(t *testing.T) {
	self := newReceiveRun(t, 2)
	refused, open := self.data(0, 3), self.data(1, 2)
	if !self.updates[0].closeAffinityDelivery() {
		t.Fatal()
	}
	self.receive(t, refused[0], refused[1], open[0], refused[2], open[1])
	self.requireDelivered(t, [][][]byte{open}, -1, 0, 0)
	self.updates[0].affinityDelivery.Store(0)
	self.receive(t, refused...)
	self.requireDelivered(t, [][][]byte{open, refused}, 0, 0, 0)
}

// A run checks every packet's flow: one unbound during its run (here by the
// first packet's answer mark) gets no later packet delivered.
func TestReceiveRunChecksTheFlowOfEveryPacket(t *testing.T) {
	self := newReceiveRun(t, 1)
	update := self.updates[0]
	first := tcpAckBenchPacket(update.ipPath.Reverse(), 0, 7777, tcpFlagSyn|tcpFlagAck, 0)
	second := self.data(0, 2)[1]
	self.client.beforeFirstAnswerMarkForTest = func(marked *multiClientChannelUpdate) {
		if marked == update {
			update.client.Store(nil)
		}
	}
	self.receive(t, first, second)
	for _, batch := range self.batches {
		if slices.ContainsFunc(batch, func(packet []byte) bool { return bytes.Equal(packet, second) }) {
			t.Fatal(batch)
		}
	}
}

// A block parses as ParseIpPath, into owned capped addresses.
func TestIpPathBlockParsesOwnedPathsLikeParseIpPath(t *testing.T) {
	packets := [][]byte{
		ipOosTcpPacketSequence(&IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(198, 51, 100, 7), DestinationIp: net.IPv4(192, 0, 2, 9), SourcePort: 443, DestinationPort: 40001}, tcpFlagAck, 1000, []byte("payload")),
		ipOosTcpPacketSequence(&IpPath{Version: 6, Protocol: IpProtocolTcp, SourceIp: net.ParseIP("2001:db8::7"), DestinationIp: net.ParseIP("2001:db8::9"), SourcePort: 443, DestinationPort: 40002}, tcpFlagAck|tcpFlagPsh, 2000, []byte("payload six")),
	}
	block := newIpPathBlock(1)
	var parsed, want []*IpPath
	for range 3 {
		for _, packet := range packets {
			packet = slices.Clone(packet)
			path, err := block.parse(packet)
			expected, _ := ParseIpPath(packet)
			if err != nil {
				t.Fatal(err)
			}
			for i := range packet {
				packet[i] = 0xa5
			}
			parsed, want = append(parsed, path), append(want, expected)
		}
	}
	for i := range parsed {
		got, expected := *parsed[i], *want[i]
		if !bytes.Equal(got.SourceIp, expected.SourceIp) || !bytes.Equal(got.DestinationIp, expected.DestinationIp) ||
			cap(got.SourceIp) != len(got.SourceIp) || cap(got.DestinationIp) != len(got.DestinationIp) {
			t.Fatal(i, got, expected)
		}
		got.SourceIp, got.DestinationIp, expected.SourceIp, expected.DestinationIp = nil, nil, nil, nil
		if !reflect.DeepEqual(got, expected) {
			t.Fatal(i, got, expected)
		}
	}
	if _, err := block.parse([]byte{0x45}); err == nil {
		t.Fatal()
	}
}

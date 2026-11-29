package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"runtime"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/seqnum"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// A real gVisor TCP connection of a Tun, driven through WriteBatch and Write.

const (
	tunAckPeerIsn = 1_000_000
	tunAckWait    = 10 * time.Second
)

var tunAckRemoteAddr = tcpip.AddrFrom4([4]byte{198, 51, 100, 10})

type tunSeg struct {
	flags        header.TCPFlags
	seq, ack     uint32
	window       uint16
	payloadLen   int
	ts           bool
	tsVal, tsEcr uint32
	sack         []header.SACKBlock
	// SYN only
	src         tcpip.Address
	srcPort     uint16
	windowShift int
}

func (self tunSeg) pureAck() bool {
	return self.flags == header.TCPFlagAck && self.payloadLen == 0
}

type tunAckPeer struct {
	t         *testing.T
	tun       *Tun
	endpoint  *tcp.Endpoint
	wq        waiter.Queue
	readable  chan struct{}
	segs      chan tunSeg
	localAddr tcpip.Address
	localPort uint16
	clientIsn uint32
	// echoed by the peer
	clientTsVal      uint32
	advertisedWindow int
	windowShift      int
	// next to send; seq counts from base; read is the next to be read
	next, base, read uint32
}

// Connects and opens the window to window bytes.
func newTunAckPeer(t *testing.T, batchAck bool, window int, configure func(*TunSettings)) *tunAckPeer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultTunSettings()
	settings.TcpBatchAck = batchAck
	if configure != nil {
		configure(settings)
	}
	tun, err := CreateTun(ctx, settings)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	self := &tunAckPeer{t: t, tun: tun, segs: make(chan tunSeg, 4096), next: tunAckPeerIsn + 1, read: tunAckPeerIsn + 1}
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(self.segs)
		for {
			packet, err := tun.Read()
			if err != nil {
				return
			}
			seg, ok := parseTunAckSegment(packet)
			MessagePoolReturn(packet)
			if ok {
				self.segs <- seg
			}
		}
	}()
	t.Cleanup(func() {
		if self.endpoint != nil {
			self.endpoint.Abort()
		}
		cancel()
		tun.Close()
		tun.stack.Wait()
		<-readerDone
	})
	raw, tcpErr := tun.stack.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &self.wq)
	if tcpErr != nil {
		t.Fatal(tcpErr)
	}
	self.endpoint = raw.(*tcp.Endpoint)
	writable, writableCh := waiter.NewChannelEntry(waiter.WritableEvents)
	self.wq.EventRegister(&writable)
	defer self.wq.EventUnregister(&writable)
	self.endpoint.Connect(tcpip.FullAddress{Addr: tunAckRemoteAddr, Port: 443})
	syn := self.last(self.collect(func(s tunSeg) bool { return s.flags&header.TCPFlagSyn != 0 }))
	if !syn.ts {
		t.Fatal("no timestamps")
	}
	self.clientIsn = syn.seq
	self.tun.Write(self.packet(tunAckPeerIsn, self.clientIsn+1, header.TCPFlagSyn|header.TCPFlagAck, nil, 1, true))
	handshakeAck := self.last(self.collect(ackOf(tunAckPeerIsn + 1)))
	select {
	case <-writableCh:
	case <-time.After(tunAckWait):
		t.Fatal("never writable")
	}
	self.windowShift = max(0, syn.windowShift)
	self.advertisedWindow = int(handshakeAck.window) << self.windowShift
	self.base = self.next
	for i := 0; 0 < window; i++ {
		if i == 256 {
			t.Fatal("window")
		}
		self.tun.WriteBatch(self.data(8, 1))
		self.advertisedWindow = int(self.last(self.collect(ackOf(self.next))).window) << self.windowShift
		self.drain()
		self.base = self.next
		if window <= self.advertisedWindow {
			break
		}
	}
	readable, readableCh := waiter.NewChannelEntry(waiter.ReadableEvents)
	self.wq.EventRegister(&readable)
	self.readable = readableCh
	return self
}

// Reads what the endpoint holds; each byte numbers its sequence.
func (self *tunAckPeer) drain() {
	self.t.Helper()
	var sink bytes.Buffer
	self.endpoint.Read(&sink, tcpip.ReadOptions{})
	for i, b := range sink.Bytes() {
		if b != byte((self.read+uint32(i))%251) {
			self.t.Fatalf("byte %d is %d", self.read+uint32(i)-tunAckPeerIsn, b)
		}
	}
	self.read += uint32(sink.Len())
}

// Returns once data is readable and its turn has finished.
func (self *tunAckPeer) waitProcessed() {
	self.t.Helper()
	select {
	case <-self.readable:
	case <-time.After(tunAckWait):
		self.t.Fatal("never readable")
	}
	self.endpoint.LockUser()
	self.endpoint.UnlockUser()
}

// One IPv4 TCP segment of the peer.
func (self *tunAckPeer) packet(seq, ack uint32, flags header.TCPFlags, payload []byte, tsVal uint32, synOptions bool) []byte {
	var options [40]byte
	n := 0
	if synOptions {
		n += header.EncodeMSSOption(1460, options[n:])
		n += header.EncodeWSOption(7, options[n:])
		n += header.EncodeSACKPermittedOption(options[n:])
	} else {
		n += header.EncodeNOP(options[n:])
		n += header.EncodeNOP(options[n:])
	}
	n += header.EncodeTSOption(tsVal, self.clientTsVal, options[n:])
	n += header.AddTCPOptionPadding(options[:], n)
	tcpLen := header.TCPMinimumSize + n
	packet := make([]byte, header.IPv4MinimumSize+tcpLen+len(payload))
	ip := header.IPv4(packet)
	ip.Encode(&header.IPv4Fields{TotalLength: uint16(len(packet)), TTL: 64, Protocol: uint8(header.TCPProtocolNumber), SrcAddr: tunAckRemoteAddr, DstAddr: self.localAddr})
	ip.SetChecksum(^ip.CalculateChecksum())
	seg := header.TCP(packet[header.IPv4MinimumSize:])
	seg.Encode(&header.TCPFields{SrcPort: 443, DstPort: self.localPort, SeqNum: seq, AckNum: ack, DataOffset: uint8(tcpLen), Flags: flags, WindowSize: 65535})
	copy(seg[header.TCPMinimumSize:], options[:n])
	copy(seg[tcpLen:], payload)
	xsum := header.PseudoHeaderChecksum(header.TCPProtocolNumber, tunAckRemoteAddr, self.localAddr, uint16(tcpLen+len(payload)))
	seg.SetChecksum(^seg.CalculateChecksum(checksum.Checksum(payload, xsum)))
	return packet
}

// Builds count 1000-byte data segments.
func (self *tunAckPeer) data(count int, tsVal uint32) [][]byte {
	packets := make([][]byte, count)
	for i := range packets {
		payload := make([]byte, 1000)
		for j := range payload {
			payload[j] = byte((self.next + uint32(j)) % 251)
		}
		packets[i] = self.packet(self.next, self.clientIsn+1, header.TCPFlagAck, payload, tsVal, false)
		self.next += 1000
	}
	return packets
}

// The segments up to the first match, which must come.
func (self *tunAckPeer) collect(match func(tunSeg) bool) []tunSeg {
	self.t.Helper()
	var segs []tunSeg
	deadline := time.After(tunAckWait)
	for {
		select {
		case seg, ok := <-self.segs:
			if !ok {
				self.t.Fatal("closed")
			}
			segs = append(segs, seg)
			if seg.ts {
				self.clientTsVal = seg.tsVal
			}
			if self.localPort == 0 && seg.flags&header.TCPFlagSyn != 0 {
				self.localPort, self.localAddr = seg.srcPort, seg.src
			}
			if match(seg) {
				return segs
			}
		case <-deadline:
			self.t.Fatal(segs)
		}
	}
}

func (self *tunAckPeer) last(segs []tunSeg) tunSeg {
	return segs[len(segs)-1]
}

// Delivers a packet with a batch remainder, bypassing GRO.
func (self *tunAckPeer) inject(packet []byte, remainder stack.TCPBatchRemainder) {
	pkb := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(packet)})
	pkb.RXChecksumValidated = true
	pkb.TCPBatch = remainder
	self.tun.ep.InjectInbound(ipv4.ProtocolNumber, pkb)
	pkb.DecRef()
}

func (self *tunAckPeer) seq(n int) uint32 {
	return self.base + uint32(n*1000)
}

// A pure acknowledgement of ack (ackFrom: or more).
func ackOf(ack uint32) func(tunSeg) bool {
	return func(s tunSeg) bool { return s.pureAck() && s.ack == ack }
}

func ackFrom(ack uint32) func(tunSeg) bool {
	return func(s tunSeg) bool { return s.pureAck() && 0 <= int32(s.ack-ack) }
}

func pureAcksOf(segs []tunSeg, ack uint32) []tunSeg {
	var acks []tunSeg
	for _, seg := range segs {
		if ackOf(ack)(seg) {
			acks = append(acks, seg)
		}
	}
	return acks
}

func tunBatchRem(packets uint32, bytes uint32) stack.TCPBatchRemainder {
	return stack.TCPBatchRemainder{Injected: true, Packets: packets, Bytes: bytes}
}

func parseTunAckSegment(packet []byte) (tunSeg, bool) {
	ip := header.IPv4(packet)
	if len(packet) < header.IPv4MinimumSize || packet[0]>>4 != 4 || ip.TransportProtocol() != header.TCPProtocolNumber {
		return tunSeg{}, false
	}
	seg := header.TCP(ip.Payload())
	parsed := tunSeg{flags: seg.Flags(), seq: seg.SequenceNumber(), ack: seg.AckNumber(), window: seg.WindowSize(), payloadLen: len(seg) - int(seg.DataOffset())}
	if parsed.flags&header.TCPFlagSyn != 0 {
		options := header.ParseSynOptions(seg.Options(), false)
		parsed.ts, parsed.tsVal, parsed.windowShift = options.TS, options.TSVal, options.WS
		parsed.src, parsed.srcPort = ip.SourceAddress(), seg.SourcePort()
		return parsed, true
	}
	options := header.ParseTCPOptions(seg.Options())
	parsed.ts, parsed.tsVal, parsed.tsEcr = options.TS, options.TSVal, options.TSEcr
	parsed.sack = append([]header.SACKBlock(nil), options.SACKBlocks...)
	return parsed, true
}

// A batch of one flow is acknowledged once, echoing its earliest timestamp (RFC
// 7323); the window known before it keeps the floor beyond it.
func TestTunBatchAckAcknowledgesBatchOfOneFlowOnce(t *testing.T) {
	p := newTunAckPeer(t, true, 1024*1024, nil)
	knownEnd := p.base + uint32(p.advertisedWindow)
	floor := int32(p.endpoint.SocketOptions().GetReceiveBufferSize() / 8)
	for b := range 4 {
		start := p.next
		var packets [][]byte
		for burst := range 4 {
			packets = append(packets, p.data(16, uint32(1000*(b+1)+burst))...)
		}
		p.tun.WriteBatch(packets)
		segs := p.collect(ackOf(p.next))
		count := 0
		for _, s := range segs {
			if s.pureAck() && 0 < int32(s.ack-start) {
				count += 1
			}
		}
		if echo := p.last(segs).tsEcr; count != 1 || echo != uint32(1000*(b+1)) || 0 < b && len(pureAcksOf(segs, start)) != 0 {
			t.Error(b, count, echo, segs)
		}
		if b == 0 && int32(knownEnd-p.next) < max(floor, 64*1000) {
			t.Fatal(knownEnd-tunAckPeerIsn, floor)
		}
	}
	p.drain()
}

// Duplicate acknowledgements of a gap and their SACK blocks are unchanged, also
// when the in-order and first out-of-order bursts share a turn. The sender gets
// one a burst after the gap: one for a 64-packet batch where bursts of 16 gave three.
func TestTunBatchAckKeepsDuplicateAcknowledgementsAndSack(t *testing.T) {
	dups := (47 + tunTcpInboundBurstPacketCount - 1) / tunTcpInboundBurstPacketCount
	for _, oneTurn := range []bool{false, true} {
		// each answer's SACK blocks relative to the gap
		var answers [2][][]seqnum.Size
		for i, batchAck := range []bool{true, false} {
			p := newTunAckPeer(t, batchAck, 1024*1024, nil)
			packets := p.data(64, 7)
			if oneTurn {
				p.endpoint.StopWork()
			}
			p.tun.WriteBatch(append(append([][]byte{}, packets[:16]...), packets[17:]...))
			if oneTurn {
				p.endpoint.ResumeWork()
			}
			gap := p.seq(16)
			var segs []tunSeg
			for len(pureAcksOf(segs, gap)) < dups {
				segs = append(segs, p.collect(ackOf(gap))...)
			}
			p.tun.Write(packets[16])
			segs = append(segs, p.collect(ackOf(p.next))...)
			p.drain()
			for _, ack := range pureAcksOf(segs, gap) {
				var blocks []seqnum.Size
				for _, block := range ack.sack {
					blocks = append(blocks, seqnum.Value(gap).Size(block.Start), seqnum.Value(gap).Size(block.End))
				}
				answers[i] = append(answers[i], blocks)
			}
		}
		batched, original := answers[0], answers[1]
		n, limit := len(batched), dups+1
		if oneTurn {
			// its own turn may also reach the first answer
			limit = dups
		}
		for j, blocks := range batched {
			if j < n-dups && len(blocks) != 0 || n-dups <= j && (len(blocks) != 2 || blocks[0] != 1000 || n-dups < j && blocks[1] <= batched[j-1][1]) {
				t.Fatal(oneTurn, batched)
			}
		}
		if limit < n || limit < len(original) || fmt.Sprint(batched[n-dups:]) != fmt.Sprint(original[len(original)-dups:]) || batched[n-1][1] != 48*1000 {
			t.Fatal(oneTurn, batched, original)
		}
	}
}

// A deferred acknowledgement precedes the next segment without data that
// repeats its number, or is superseded, as unhinted.
func TestTunBatchAckSendsTheDeferredAcknowledgementFirstOrSupersedesIt(t *testing.T) {
	var p *tunAckPeer
	var packets [][]byte
	var rem func(uint32) stack.TCPBatchRemainder
	withSack := func(s tunSeg) bool { return s.pureAck() && len(s.sack) != 0 }
	answer := func(segs []tunSeg, ack uint32) []tunSeg {
		if answer := p.last(segs); answer.ack != ack || len(answer.sack) != 1 {
			t.Fatal(answer.ack-tunAckPeerIsn, answer.sack)
		}
		return segs
	}
	for _, row := range []struct {
		name  string
		count int
		// after the first segment's turn; its acknowledgements
		act                func() []tunSeg
		deferred, original int
	}{
		{"out-of-order answer", 6, func() []tunSeg {
			// packets 1 to 4 are lost
			p.inject(packets[5], rem(0))
			return answer(p.collect(withSack), p.seq(1))
		}, 2, 2},
		{"more in-order data", 4, func() []tunSeg {
			// one turn: in-order data, then data after a gap
			p.endpoint.StopWork()
			p.inject(packets[1], rem(2))
			p.inject(packets[3], rem(0))
			p.endpoint.ResumeWork()
			segs := answer(p.collect(withSack), p.seq(2))
			if n := len(pureAcksOf(segs, p.seq(2))); n != 1 {
				t.Fatal(n)
			}
			p.tun.Write(packets[2])
			return append(segs, p.collect(ackOf(p.seq(4)))...)
		}, 0, 1},
		{"empty FIN", 4, func() []tunSeg {
			p.endpoint.Shutdown(tcpip.ShutdownWrite)
			return p.collect(func(s tunSeg) bool { return s.flags&header.TCPFlagFin != 0 && s.ack == p.seq(1) })
		}, 1, 1},
		{"data", 2, func() []tunSeg {
			p.endpoint.Write(bytes.NewReader([]byte("request")), tcpip.WriteOptions{})
			segs := p.collect(func(s tunSeg) bool { return s.payloadLen != 0 && s.ack == p.seq(1) })
			p.inject(packets[1], rem(0))
			p.collect(ackOf(p.seq(2)))
			return segs
		}, 0, 1},
		{"peer FIN", 4, func() []tunSeg {
			p.tun.Write(p.packet(p.seq(1), p.clientIsn+1, header.TCPFlagAck|header.TCPFlagFin, nil, 3, false))
			return p.collect(ackOf(p.seq(1) + 1))
		}, 0, 1},
	} {
		for _, hinted := range []bool{true, false} {
			rem = func(packets uint32) stack.TCPBatchRemainder {
				if !hinted {
					return stack.TCPBatchRemainder{}
				}
				return tunBatchRem(packets, packets*1100)
			}
			p = newTunAckPeer(t, true, 1024*1024, nil)
			packets = p.data(row.count, 3)
			p.inject(packets[0], rem(uint32(row.count-1)))
			p.waitProcessed()
			segs := row.act()
			want := row.original
			if hinted {
				want = row.deferred
			}
			if got := len(pureAcksOf(segs, p.seq(1))); got != want {
				t.Fatal(row.name, hinted, got, want, segs)
			}
		}
	}
}

// A deferral ends with its WriteBatch, also at a trailing pure ACK; packets
// not taken as the flow's segments are not counted.
func TestTunBatchAckDeferralEndsWithItsBatch(t *testing.T) {
	for _, shape := range []string{"pure ACK", "pure ACK in one turn", "upload ACK", "malformed", "fragment", "mixed"} {
		for _, batchAck := range []bool{true, false} {
			p := newTunAckPeer(t, batchAck, 1024*1024, nil)
			ack, tsVal := p.clientIsn+1, uint32(8)
			if shape == "upload ACK" {
				p.endpoint.Write(bytes.NewReader(make([]byte, 100)), tcpip.WriteOptions{})
				p.collect(func(s tunSeg) bool { return s.payloadLen == 100 })
				ack, tsVal = ack+100, 7
			}
			packets := p.data(8, 7)
			end := p.next
			last := p.packet(p.next, ack, header.TCPFlagAck, nil, tsVal, false)
			switch shape {
			case "malformed":
				last[header.IPv4MinimumSize+12] = 15 << 4
			case "fragment":
				binary.BigEndian.PutUint16(packets[7][6:8], 0x2000)
				last, end = nil, p.seq(7)
			case "mixed":
				udp := make([]byte, header.IPv4MinimumSize+header.UDPMinimumSize)
				header.IPv4(udp).Encode(&header.IPv4Fields{TotalLength: uint16(len(udp)), TTL: 64, Protocol: uint8(header.UDPProtocolNumber), SrcAddr: tunAckRemoteAddr, DstAddr: p.localAddr})
				packets = append(append([][]byte{{}, packets[0], {0x70}, udp}, packets[1:]...), []byte{}, udp)
				last = nil
			}
			if last != nil {
				packets = append(packets, last)
			}
			oneTurn := shape == "pure ACK in one turn"
			if oneTurn {
				p.endpoint.StopWork()
			}
			p.tun.WriteBatch(packets)
			if oneTurn {
				p.endpoint.ResumeWork()
			}
			p.collect(ackFrom(end))
		}
	}
}

// Data filling a gap, partly or fully, is acknowledged at once (RFC 5681).
func TestTunBatchAckAcknowledgesAGapFillAtOnce(t *testing.T) {
	for _, partial := range []bool{true, false} {
		p := newTunAckPeer(t, true, 1024*1024, nil)
		packets := p.data(4, 3)
		queued, want := 2, p.seq(3)
		if partial {
			queued, want = 3, p.seq(2)
		}
		p.tun.Write(packets[0])
		p.tun.Write(packets[queued])
		p.collect(func(s tunSeg) bool { return s.pureAck() && s.ack == p.seq(1) && len(s.sack) != 0 })
		p.inject(packets[1], tunBatchRem(1, 1100))
		p.collect(ackOf(want))
		p.drain()
	}
}

// The guards refuse a deferral whose remainder might not be admitted or would
// leave the peer under the window floor.
func TestTunBatchAckGuardsRefuseDeferral(t *testing.T) {
	for _, row := range []struct {
		name      string
		window    int
		configure func(*TunSettings)
		remainder func(p *tunAckPeer) stack.TCPBatchRemainder
		separate  bool
	}{
		{"allowed", 1024 * 1024, nil, func(*tunAckPeer) stack.TCPBatchRemainder { return tunBatchRem(1, 1100) }, false},
		{"admission", 1024 * 1024, nil, func(*tunAckPeer) stack.TCPBatchRemainder { return tunBatchRem(1<<30, 1100) }, true},
		{"window", 1024 * 1024, nil, func(p *tunAckPeer) stack.TCPBatchRemainder {
			if size := p.endpoint.SocketOptions().GetReceiveBufferSize(); size < int64(p.advertisedWindow)+64*1024 {
				t.Fatal(size, p.advertisedWindow)
			}
			return tunBatchRem(1, uint32(p.advertisedWindow))
		}, true},
		{"small buffer", 0, func(settings *TunSettings) {
			settings.TcpReceiveBuffer = TcpBufferRange{Min: 48 * 1024, Default: 48 * 1024, Max: 48 * 1024}
		}, func(p *tunAckPeer) stack.TCPBatchRemainder {
			rest := uint32(p.advertisedWindow/1100 - 1)
			if rest < 8 {
				t.Fatal(p.advertisedWindow)
			}
			return tunBatchRem(rest, rest*1100)
		}, true},
	} {
		p := newTunAckPeer(t, true, row.window, row.configure)
		packets := p.data(2, 3)
		p.inject(packets[0], row.remainder(p))
		p.waitProcessed()
		p.inject(packets[1], tunBatchRem(0, 0))
		segs := p.collect(ackOf(p.seq(2)))
		if separate := len(pureAcksOf(segs, p.seq(1))) == 1; separate != row.separate {
			t.Fatal(row.name, separate, segs)
		}
	}
}

// No deferral chains across batches: a turn with a batch's tail and the next
// batch's first burst acknowledges the tail.
func TestTunBatchAckDeferralDoesNotChainAcrossBatches(t *testing.T) {
	for _, batchAck := range []bool{true, false} {
		p := newTunAckPeer(t, batchAck, 1024*1024, nil)
		received := p.endpoint.Stats().(*tcp.Stats).SegmentsReceived.Value()
		waitReceived := func() {
			deadline := time.Now().Add(tunAckWait)
			for p.endpoint.Stats().(*tcp.Stats).SegmentsReceived.Value() < received {
				if time.Now().After(deadline) {
					// the cleanup needs the endpoint's lock
					p.endpoint.ResumeWork()
					t.Fatal(received)
				}
				time.Sleep(time.Millisecond)
			}
		}
		const burst = tunTcpInboundBurstPacketCount
		p.endpoint.StopWork()
		p.tun.WriteBatch(p.data(4*burst, 30))
		received += 4
		for step := range 4 {
			endK := p.next
			next := p.data(4*burst, uint32(31+step))
			// another flow in another shard
			other := bytes.Clone(next[0])
			_, flowShard, _ := tcpInboundFlow(other)
			otherShard := flowShard
			for port := uint16(20000); otherShard == flowShard; port += 1 {
				binary.BigEndian.PutUint16(other[header.IPv4MinimumSize:], port)
				_, otherShard, _ = tcpInboundFlow(other)
			}
			shard := &p.tun.tcpInboundShards[otherShard]
			shard.writeLock.Lock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.tun.WriteBatch(append(append(append([][]byte{}, next[:burst]...), other), next[burst:]...))
			}()
			received += 1
			waitReceived()
			p.endpoint.ResumeWork()
			p.collect(ackFrom(endK))
			p.drain()
			p.endpoint.StopWork()
			shard.writeLock.Unlock()
			<-done
			received += 3
		}
		p.endpoint.ResumeWork()
		p.collect(ackOf(p.next))
	}
}

// A turn with a batch's last segment (data, or a pure ACK after deferred data)
// acknowledges it although the next batch begins in the turn.
func TestTunBatchAckAcknowledgesTheBatchThatEndsInATurn(t *testing.T) {
	for _, pureAckEnds := range []bool{false, true} {
		p := newTunAckPeer(t, true, 1024*1024, nil)
		ending := p.data(1, 7)[0]
		end := p.next
		if pureAckEnds {
			pureAck := p.packet(p.next, p.clientIsn+1, header.TCPFlagAck, nil, 8, false)
			p.inject(ending, tunBatchRem(1, uint32(len(pureAck))))
			p.waitProcessed()
			ending = pureAck
		}
		next := p.data(4, 9)
		p.endpoint.StopWork()
		p.inject(ending, tunBatchRem(0, 0))
		p.inject(next[0], tunBatchRem(3, 3*uint32(len(next[1]))))
		p.endpoint.ResumeWork()
		p.collect(ackFrom(end))
	}
}

// Data released by in-order data reopening the peer's window carries the
// acknowledgement, with no pure one in front.
func TestTunBatchAckAddsNoPureAckInFrontOfPiggybackedData(t *testing.T) {
	for _, batchAck := range []bool{true, false} {
		p := newTunAckPeer(t, batchAck, 256*1024, nil)
		closing := p.data(1, 50)[0]
		binary.BigEndian.PutUint16(closing[header.IPv4MinimumSize+14:], 0)
		p.tun.Write(closing)
		p.collect(ackOf(p.next))
		p.endpoint.Write(bytes.NewReader([]byte("request")), tcpip.WriteOptions{})
		p.tun.Write(p.data(1, 51)[0])
		segs := p.collect(func(s tunSeg) bool { return s.payloadLen != 0 && s.ack == p.next })
		if pure := len(pureAcksOf(segs, p.next)); pure != 0 {
			t.Fatal(batchAck, pure, segs)
		}
	}
}

// Remainders count the flow's later countable packets, for at most
// TcpBatchAckMaxFlows flows.
func TestTunBatchAckRemaindersCountLaterPacketsOfTheFlow(t *testing.T) {
	flowPacket := func(port uint16, payload int) []byte {
		packet := append(newTunTcpInboundTestPacket(port, 443), make([]byte, payload)...)
		packet[header.IPv4MinimumSize+12] = 5 << 4
		binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
		return packet
	}
	maxFlows := DefaultTunSettings().TcpBatchAckMaxFlows
	assign := func(packets [][]byte) []tunBatchPacket {
		batch := make([]tunBatchPacket, len(packets))
		for i, packet := range packets {
			batch[i].endpointId, batch[i].shardIndex, batch[i].tcpInbound = tcpInboundFlow(packet)
		}
		assignTcpBatchRemainders(packets, batch, make([]tunBatchFlow, maxFlows))
		return batch
	}
	bad := flowPacket(1, 10)
	bad[header.IPv4MinimumSize+12] = 15 << 4
	packets := [][]byte{flowPacket(1, 10), flowPacket(2, 20), flowPacket(1, 30), bad, flowPacket(2, 40), flowPacket(1, 50)}
	size := func(i int) uint32 { return uint32(len(packets[i])) }
	want := [][2]uint32{{2, size(2) + size(5)}, {1, size(4)}, {1, size(5)}, {1, size(5)}, {}, {}}
	for i, p := range assign(packets) {
		if p.remainder != tunBatchRem(want[i][0], want[i][1]) {
			t.Error(i, p.remainder, want[i])
		}
	}
	var many [][]byte
	for i := range 2 * (maxFlows + 2) {
		many = append(many, flowPacket(uint16(100+i%(maxFlows+2)), 10))
	}
	tracked := 0
	for _, p := range assign(many) {
		tracked += int(p.remainder.Packets)
	}
	if tracked != maxFlows {
		t.Error(tracked)
	}
}

// WriteBatch keeps at most WriteBatchScratchPackets of scratch between calls.
func TestTunWriteBatchKeepsOnlyABoundedScratch(t *testing.T) {
	tun := newTunAckPeer(t, true, 0, nil).tun
	limit := tun.settings.WriteBatchScratchPackets
	for _, count := range []int{limit + 1, 2} {
		packets := make([][]byte, count)
		for i := range packets {
			packets[i] = []byte{0x70}
		}
		tun.WriteBatch(packets)
		slot := tun.groSlots[0]
		if len(tun.groSlots) != 1 || (slot.batchPackets != nil) != (count <= limit) || limit < cap(slot.batchPackets) {
			t.Fatal(count, cap(slot.batchPackets))
		}
	}
}

// A batch waiting for a busy flow's shard holds only its own GRO slot: a batch
// of another flow injects through a second slot meanwhile.
func TestTunWriteBatchOfAnotherFlowPassesABlockedBatch(t *testing.T) {
	tun := newTunAckPeer(t, true, 0, nil).tun
	a, b := newTunTcpInboundTestPacket(40000, 443), []byte(nil)
	_, shardA, _ := tcpInboundFlow(a)
	for port := uint16(40001); b == nil; port++ {
		if _, shard, _ := tcpInboundFlow(newTunTcpInboundTestPacket(port, 443)); shard != shardA {
			b = newTunTcpInboundTestPacket(port, 443)
		}
	}
	busy := &tun.tcpInboundShards[shardA].writeLock
	busy.Lock()
	done := make(chan int, 2)
	write := func(i int, p []byte) {
		tun.WriteBatch([][]byte{p, p})
		done <- i
	}
	go write(0, a)
	// batch a holds the first slot until its shard is free
	for slots := 0; slots == 0; runtime.Gosched() {
		tun.groSlotsLock.Lock()
		slots = len(tun.groSlots)
		tun.groSlotsLock.Unlock()
	}
	go write(1, b)
	select {
	case i := <-done:
		if i != 1 {
			t.Fatal("passed a busy shard")
		}
	case <-time.After(tunAckWait):
		t.Fatal("waited behind the blocked batch")
	}
	busy.Unlock()
	if <-done != 0 || len(tun.groSlots) != 2 {
		t.Fatal(len(tun.groSlots))
	}
}

// The stack keeps the packet a Tun delivers, not a copy, until its data is read.
func TestTunStackKeepsTheDeliveredPacketUntilRead(t *testing.T) {
	p, released := newTunAckPeer(t, true, 1, nil), make(chan struct{})
	p.tun.write(p.data(1, 2)[0], func() { close(released) })
	p.waitProcessed()
	select {
	case <-released:
		t.Fatal("released unread")
	default:
	}
	p.drain()
	select {
	case <-released:
	case <-time.After(tunAckWait):
		t.Fatal("not released")
	}
}

// ipv4's HandlePacket copies no chunk: the transport layer gets the header
// where the Tun injected it.
func TestTunStackReadsAnInjectedHeaderInPlace(t *testing.T) {
	p := newTunAckPeer(t, true, 0, nil)
	var delivered *byte
	p.tun.stack.SetTransportProtocolHandler(udp.ProtocolNumber, func(_ stack.TransportEndpointID, pkb *stack.PacketBuffer) bool {
		delivered = &pkb.NetworkHeader().Slice()[0]
		return true
	})
	packet := make([]byte, header.IPv4MinimumSize+header.UDPMinimumSize)
	header.IPv4(packet).Encode(&header.IPv4Fields{TotalLength: uint16(len(packet)), TTL: 64, Protocol: uint8(udp.ProtocolNumber), SrcAddr: tunAckRemoteAddr, DstAddr: p.localAddr})
	header.UDP(packet[header.IPv4MinimumSize:]).Encode(&header.UDPFields{SrcPort: 1, DstPort: 2, Length: header.UDPMinimumSize})
	view := buffer.NewViewWithData(packet)
	injected, pkb := &view.AsSlice()[0], stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithView(view)})
	p.tun.ep.InjectInbound(ipv4.ProtocolNumber, pkb)
	pkb.DecRef()
	if delivered != injected {
		t.Error(delivered != nil)
	}
}

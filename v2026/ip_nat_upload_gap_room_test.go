package connect

// An upload goes on after a lost packet, however busy the device is
// (natFlowUploads, TcpSequence.isNextUpload). It could stand still until the
// app gave up.
//
// The nats run in synctest bubbles: what an upstream has not received by the
// end of a wait, it never receives without a further packet.

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
)

// Reads a flow's upstream to its end.
type natGapUpstream struct {
	stateLock sync.Mutex
	received  []byte
}

func (self *natGapUpstream) read(origin io.Reader) {
	buffer := make([]byte, 64*1024)
	for {
		n, err := origin.Read(buffer)
		self.stateLock.Lock()
		self.received = append(self.received, buffer[:n]...)
		self.stateLock.Unlock()
		if err != nil {
			return
		}
	}
}

func (self *natGapUpstream) bytes() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return bytes.Clone(self.received)
}

func (self *natGapUpstream) byteCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.received)
}

func closeNatScriptedSource(source *natScriptedTcpSource, cancel context.CancelFunc) {
	cancel()
	source.stateLock.Lock()
	for _, flow := range source.flows {
		flow.origin.Close()
	}
	source.stateLock.Unlock()
	source.nat.CloseAndWait(context.Background())
}

// Several uploads get their first segment last, with the ledger short. Each app
// repeats what is not acknowledged, as its tcp does, and every upload arrives
// whole.
func TestNatTcpUploadsGoOnWhenTheirNextSegmentComesLate(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		budget := NewTransferMemoryBudget(mib(2))
		source := newNatScriptedTcpSource(t, ctx, budget)
		defer closeNatScriptedSource(source, cancel)
		const flowCount, segmentCount = 4, 12
		flows, upstreams := []*natScriptedTcpFlow{}, []*natGapUpstream{}
		for i := range flowCount {
			flow, upstream := source.open(net.IPv4(203, 0, 113, byte(1+i)), 40001+i), &natGapUpstream{}
			go upstream.read(flow.origin)
			flows, upstreams = append(flows, flow), append(upstreams, upstream)
		}
		synctest.Wait()
		// other owners leave the flows the room that a full ledger keeps for
		// them (reserveNatFlowMemory)
		other, ok := reserveNatMemory(budget, budget.Available()-natFlowProgressByteCount(source.nat.settings.TcpBufferSettings.Mtu))
		if !ok {
			t.Fatal("the other claims were refused")
		}
		defer other.release()
		idleByteCount := budget.UsedByteCount()

		segment := func(flowIndex int, segmentIndex int) []byte {
			return bytes.Repeat([]byte{byte(16*flowIndex + segmentIndex)}, 1200)
		}
		send := func(flowIndex int, segmentIndex int) {
			flow, payload := flows[flowIndex], segment(flowIndex, segmentIndex)
			source.send(flow.packet(tcpFlagAck, 101+uint32(segmentIndex*len(payload)), source.receiveNext(flow), payload))
			synctest.Wait()
		}
		for segmentIndex := 1; segmentIndex < segmentCount; segmentIndex++ {
			for flowIndex := range flows {
				send(flowIndex, segmentIndex)
			}
		}
		heldByteCount := budget.UsedByteCount() - idleByteCount
		if heldByteCount == 0 || source.nat.FlowStats().PacketLedgerRefusalCount == 0 {
			t.Fatalf("the segments behind the gaps hold %d bytes and the ledger refused %d packets, want a ledger with no more room", heldByteCount, source.nat.FlowStats().PacketLedgerRefusalCount)
		}

		// each round an app repeats its first unacknowledged segment, and then
		// what follows it
		for range segmentCount {
			for flowIndex, upstream := range upstreams {
				for segmentIndex := len(upstream.bytes()) / 1200; segmentIndex < segmentCount; segmentIndex++ {
					send(flowIndex, segmentIndex)
				}
			}
		}
		for flowIndex, upstream := range upstreams {
			want := []byte{}
			for segmentIndex := range segmentCount {
				want = append(want, segment(flowIndex, segmentIndex)...)
			}
			if received := upstream.bytes(); !bytes.Equal(received, want) {
				t.Errorf("upload %d: its upstream got %d of %d bytes, with %d bytes held behind gaps and %d of the ledger free",
					flowIndex, len(received), len(want), budget.UsedByteCount()-idleByteCount, budget.Available())
			}
		}
		if used := budget.UsedByteCount(); used != idleByteCount {
			t.Errorf("with every upload through, the ledger holds %d bytes of them", used-idleByteCount)
		}
	})
}

func TestNatTcpNextSegmentTakesTheLastRoom(t *testing.T) {
	testNatTcpNextSegmentTakesTheLastRoom(t, false)
}

func TestNatTcpNextSegmentTakesTheLastRoomBeforeHeldOnes(t *testing.T) {
	testNatTcpNextSegmentTakesTheLastRoom(t, true)
}

// The segment a flow waits for may take the ledger's last room, whether or not
// the flow holds others behind the gap. A segment behind a gap leaves a return
// chunk, also as the only one its flow holds: it would keep the room for as
// long as the gap is open.
func testNatTcpNextSegmentTakesTheLastRoom(t *testing.T, held bool) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		budget := NewTransferMemoryBudget(mib(2))
		source := newNatScriptedTcpSource(t, ctx, budget)
		defer closeNatScriptedSource(source, cancel)
		flow, upstream := source.open(net.IPv4(203, 0, 113, 1), 40001), &natGapUpstream{}
		go upstream.read(flow.origin)
		synctest.Wait()
		payload := testingEgressPayload(3, 1200)
		// the i-th segment, the first one missing
		send := func(i int) {
			source.send(flow.packet(tcpFlagAck, 101+uint32(i*len(payload)), source.receiveNext(flow), payload))
			synctest.Wait()
		}
		if held {
			send(1)
		}
		packet := flow.packet(tcpFlagAck, 101, 0, payload)
		packetByteCount := natPacketMemoryByteCount(packet)
		MessagePoolReturn(packet)
		// room for one packet beside the batch that brings it, and one byte
		// less than a return chunk beside that
		free := ByteCount(256+64) + 2*packetByteCount + natReturnChunkByteCount(source.nat.settings.TcpBufferSettings.Mtu) - 1
		other, ok := reserveNatMemory(budget, budget.Available()-free)
		if !ok {
			t.Fatal("the other claims were refused")
		}
		defer other.release()

		send(2)
		if available := budget.Available(); available != free {
			t.Errorf("held %t: a segment behind the gap took %d of the last %d bytes", held, free-available, free)
		}
		send(0)
		want := payload
		if held {
			want = bytes.Repeat(payload, 2)
		}
		if received := upstream.bytes(); !bytes.Equal(received, want) {
			t.Errorf("held %t: with %d bytes free the segment the flow waits for was refused: its upstream got %d bytes, want %d", held, free, len(received), len(want))
		}
	})
}

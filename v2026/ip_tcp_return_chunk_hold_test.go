package connect

// A nat TCP flow's socket reader waits before it returns a chunk: for room in
// its source's window, and for the ledger every flow of its nat shares, whose
// flows' lifetime claims leave it only the flows' progress room
// (natFlowProgressByteCount). It must hold nothing on that ledger while it
// waits for either. A reader held its chunk's packets while it waited for its
// source's window and then for its replay copy, so two flows whose apps
// stopped reading kept 8,240 of the 14,136 bytes for as long as they did not
// read, or three readers between their packets and their replay copies kept
// all of it, and every other flow of the nat stopped. A reader that panicked
// in between kept its chunk's packets for the life of the ledger.
//
// Each flow runs its own TcpSequence in a synctest bubble, its upstream a
// pipe and its source scripted. Time stands still: every wait of these tests
// ends with each goroutine blocked, so what a flow has not received by then it
// never receives.

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One nat ledger filled by its flows' lifetime claims but for their progress
// room, and the flows on it.
type tcpReturnHoldNat struct {
	ctx      context.Context
	cancel   context.CancelFunc
	budget   *TransferMemoryBudget
	settings *TcpBufferSettings
	// one flow's lifetime claim
	claimByteCount ByteCount
	flows          []*tcpReturnHoldFlow
}

// A nat for flowCount flows. configure changes the flows' settings.
func newTcpReturnHoldNat(t *testing.T, flowCount int, configure func(*TcpBufferSettings)) *tcpReturnHoldNat {
	t.Helper()
	sized := tcpWorkingSetSettings(NewTransferMemoryBudget(mib(1)))
	claimByteCount := natTcpFlowMemoryByteCount(sized)
	budget := NewTransferMemoryBudget(ByteCount(flowCount)*claimByteCount + natFlowProgressByteCount(sized.Mtu))
	settings := tcpWorkingSetSettings(budget)
	settings.Log = NewNoopLogger()
	// as when the flows' data holds the room their claims leave for it
	// (natFlowDataRoomBytes)
	settings.flowDataRoomByteCount = 0
	if configure != nil {
		configure(settings)
	}
	ctx, cancel := context.WithCancel(t.Context())
	return &tcpReturnHoldNat{ctx: ctx, cancel: cancel, budget: budget, settings: settings, claimByteCount: claimByteCount}
}

// One flow: its sequence, its upstream's end of the pipe, and its source,
// whose window is windowByteCount for as long as its app reads, else shrinks
// as the source's buffer fills.
type tcpReturnHoldFlow struct {
	sequence        *TcpSequence
	origin          net.Conn
	done            chan struct{}
	windowByteCount int
	reading         bool

	stateLock sync.Mutex
	next      uint32
	received  []byte
}

// Opens a flow and answers its handshake.
func (self *tcpReturnHoldNat) open(t *testing.T, windowByteCount int, reading bool) *tcpReturnHoldFlow {
	t.Helper()
	local, origin := net.Pipe()
	settings := *self.settings
	settings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return local, nil
	}}
	flow := &tcpReturnHoldFlow{origin: origin, done: make(chan struct{}), windowByteCount: windowByteCount, reading: reading, next: 101}
	source := SourceId(NewId())
	handshake := make(chan struct{})
	acknowledge := func(number uint32, window int) {
		item := zeroWindowSourcePacket(101, number, tcpFlagAck, uint16(window), nil)
		if !flow.sequence.applyEstablishedPureAck(source, TransferKey{}, &item.tcp, item.ipPacket) {
			MessagePoolReturn(item.ipPacket)
		}
	}
	flow.sequence = NewTcpSequence(self.ctx, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		_, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
		var tcp parsedTcp
		if !ok || !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) {
			t.Error("the nat returned a packet that does not parse")
			return
		}
		if tcp.syn {
			acknowledge(101, windowByteCount)
			close(handshake)
			return
		}
		if tcp.rst || len(tcp.payload) == 0 && !tcp.fin {
			return
		}
		number, window := func() (uint32, int) {
			flow.stateLock.Lock()
			defer flow.stateLock.Unlock()
			if tcp.seq == flow.next {
				flow.received = append(flow.received, tcp.payload...)
				flow.next += uint32(len(tcp.payload))
				if tcp.fin {
					flow.next += 1
				}
			}
			if reading {
				return flow.next, windowByteCount
			}
			return flow.next, max(0, windowByteCount-len(flow.received))
		}()
		acknowledge(number, window)
	}, source, protocol.ProvideMode_Network, 4,
		net.IPv4(192, 0, 2, 17).To4(), 41005,
		net.IPv4(198, 51, 100, 17).To4(), 80, 100, &settings)
	if flow.sequence == nil {
		t.Fatal("the ledger refused a flow's lifetime claim")
	}
	self.flows = append(self.flows, flow)
	go func() {
		defer close(flow.done)
		flow.sequence.Run()
	}()
	syn := zeroWindowSourcePacket(100, 0, tcpFlagSyn, uint16(windowByteCount), nil)
	// an mss of 1240, what the device's mtu of 1280 carries
	syn.tcp.options = []byte{2, 4, 0x04, 0xd8}
	if accepted, err := flow.sequence.send(syn, -1); !accepted {
		MessagePoolReturn(syn.ipPacket)
		t.Fatalf("the flow refused its SYN: %v", err)
	}
	<-handshake
	return flow
}

// The flow's upstream answers with payload, as fast as the flow reads it.
func (self *tcpReturnHoldFlow) respond(payload []byte) {
	go func() {
		self.origin.Write(payload)
	}()
}

// What the source has received, in order.
func (self *tcpReturnHoldFlow) receivedBytes() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return bytes.Clone(self.received)
}

// What the ledger holds beyond the flows' lifetime claims.
func (self *tcpReturnHoldNat) heldByteCount() ByteCount {
	return self.budget.UsedByteCount() - ByteCount(len(self.flows))*self.claimByteCount
}

// Ends every flow and checks that each returned all it took.
func (self *tcpReturnHoldNat) close(t *testing.T) {
	t.Helper()
	self.cancel()
	for _, flow := range self.flows {
		flow.origin.Close()
	}
	for _, flow := range self.flows {
		<-flow.done
	}
	if used := self.budget.UsedByteCount(); used != 0 {
		t.Errorf("the ended flows left %d bytes in the ledger", used)
	}
}

// Two flows whose sources' apps stopped reading fill their windows and wait
// for them with their upstreams' data read; a third, beside them on a ledger
// whose claims leave only the progress room, gets its upstream's response.
// Its reader had 5,512 bytes of the room, took its chunk's packets and then
// waited for a replay copy of 4,428 the two stalled readers never gave back.
func TestTcpReturnReadersWaitingForTheirWindowsHoldNothing(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		nat := newTcpReturnHoldNat(t, 3, nil)
		defer nat.close(t)
		windowByteCount := 4096
		stalled := []*tcpReturnHoldFlow{nat.open(t, windowByteCount, false), nat.open(t, windowByteCount, false)}
		answered := nat.open(t, 65535, true)
		for index, flow := range stalled {
			flow.respond(testingEgressPayload(index+1, 64*1024))
		}
		synctest.Wait()
		for index, flow := range stalled {
			if received := len(flow.receivedBytes()); received != windowByteCount {
				t.Fatalf("stalled flow %d received %d bytes, want its window's %d", index, received, windowByteCount)
			}
		}
		if held := nat.heldByteCount(); held != 0 {
			t.Errorf("readers waiting for shut windows hold %d of the %d bytes of the progress room",
				held, natFlowProgressByteCount(nat.settings.Mtu))
		}

		response := testingEgressPayload(5, 16*1024)
		answered.respond(response)
		synctest.Wait()
		if received := answered.receivedBytes(); !bytes.Equal(received, response) {
			t.Fatalf("the flow beside them received %d of its %d-byte response, with %d bytes of the ledger free",
				len(received), len(response), nat.budget.Available())
		}
	})
}

// Three flows whose sources keep reading each read their upstream's response
// at once. Each reader is held once the ledger has given it its next chunk, or
// waits in the ledger's line for it, and then all go on: each response
// arrives. Each reader held its chunk's packets, 4,120 bytes, and waited for
// its replay copy's 4,428 with 1,776 bytes left for all three.
func TestTcpReturnReadersTakeChunksWithTheirReplayCopies(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		goOn := make(chan struct{})
		var nat *tcpReturnHoldNat
		nat = newTcpReturnHoldNat(t, 3, func(settings *TcpBufferSettings) {
			settings.afterChunkReservedForTest = func() {
				select {
				case <-goOn:
				case <-nat.ctx.Done():
				}
			}
		})
		defer nat.close(t)
		for range 3 {
			nat.open(t, 65535, true)
		}
		responses := [][]byte{}
		for index, flow := range nat.flows {
			response := testingEgressPayload(index+1, 16*1024)
			responses = append(responses, response)
			flow.respond(response)
		}
		synctest.Wait()
		close(goOn)
		synctest.Wait()
		for index, flow := range nat.flows {
			if received := flow.receivedBytes(); !bytes.Equal(received, responses[index]) {
				t.Errorf("flow %d received %d of its %d-byte response, with %d bytes of the ledger free",
					index, len(received), len(responses[index]), nat.budget.Available())
			}
		}
	})
}

// A flow whose ledger has room for one packet's chunk with its replay copy,
// not for its cold batch's, returns its response a packet at a time. Its
// reader took the cold batch's packets, 4,120 of the 4,440 bytes, and waited
// for their replay copy.
func TestTcpReturnReaderMovesOnOnePacketsRoom(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		nat := newTcpReturnHoldNat(t, 1, nil)
		defer nat.close(t)
		flow := nat.open(t, 65535, true)
		// a packet's root, its replay copy's and the first chunk rows
		singleByteCount := natTcpReturnPacketChargeByteCount(nat.settings) +
			128 + retainedMessageCapacity(1240) + 4*ByteCount(unsafe.Sizeof(tcpReturnChunk{}))
		other, ok := reserveNatMemory(nat.budget, nat.budget.Available()-singleByteCount)
		if !ok {
			t.Fatal("the other owner was refused")
		}
		defer other.release()
		response := testingEgressPayload(3, 16*1024)
		flow.respond(response)
		synctest.Wait()
		if received := flow.receivedBytes(); !bytes.Equal(received, response) {
			t.Fatalf("the flow received %d of its %d-byte response, with %d bytes of the ledger free",
				len(received), len(response), nat.budget.Available())
		}
		if held := nat.heldByteCount(); held != other.bytes {
			t.Errorf("the idle flow and the other owner hold %d bytes beyond the flow's claim, want the other owner's %d", held, other.bytes)
		}
	})
}

// Flows that moved data and went idle hold their lifetime claims alone, so
// however many there are the next one's response arrives. Each kept the rows of
// its return chunks, 192 bytes or more, out of the room its nat's flows share:
// with 51 of them idle the next flow had 4,344 bytes for a chunk of 4,440.
func TestTcpIdleFlowsHoldTheirClaimsAlone(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		nat := newTcpReturnHoldNat(t, 64, nil)
		defer nat.close(t)
		for range 64 {
			nat.open(t, 65535, true)
		}
		for index, flow := range nat.flows {
			response := testingEgressPayload(index+1, 16*1024)
			flow.respond(response)
			synctest.Wait()
			if received := flow.receivedBytes(); !bytes.Equal(received, response) {
				t.Fatalf("beside %d idle flows a flow received %d of its %d-byte response, with %d bytes of the ledger free",
					index, len(received), len(response), nat.budget.Available())
			}
			if held := nat.heldByteCount(); held != 0 {
				t.Errorf("%d idle flows hold %d bytes beyond their lifetime claims", index+1, held)
			}
		}
	})
}

// A reader that panics once its chunk's charges are reserved ends its flow
// (HandleError), and the ledger gets every byte back.
func TestTcpReturnReaderPanicGivesBackItsChunk(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		var panicked atomic.Bool
		nat := newTcpReturnHoldNat(t, 1, func(settings *TcpBufferSettings) {
			settings.afterChunkReservedForTest = func() {
				if panicked.CompareAndSwap(false, true) {
					panic("a reader fails once its chunk is reserved")
				}
			}
		})
		flow := nat.open(t, 65535, true)
		flow.respond(testingEgressPayload(1, 4*1024))
		<-flow.done
		if !panicked.Load() {
			t.Fatal("the reader reserved no chunk")
		}
		nat.close(t)
	})
}

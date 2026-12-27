package connect

// Reliable immediate delivery keeps one receipt history per receive head
// (source path, encryption role and companion, force stream, companion
// contract, logical lane) in the client's ReceiveBuffer, beside the receive
// sequences rather than in them: a history outlives its sequence, so a
// retransmit after a worker's idle or gap exit can still be answered
// (transfer_immediate_receive.go). Only ReceiveBufferSettings.
// ImmediateHistoryMaxCount bounds how many a client keeps, and nothing charges
// them. At the cap a new history takes the place only of one with no pending
// receipt that never secured a receipt, whose contract has expired, or whose
// head has run no sequence for the receive IdleTimeout; otherwise the new
// head's Packs wait for their order. Each history holds up to
// min(receiveImmediateRangeCapacity, SequenceBufferSize) receipt ranges, and a
// range once allocated stays.
//
// Honest senders set DeliverImmediately only on pure IP acks (a window's multi
// client toward its exit), so an iOS device that provides receives them from
// every client that uses it, and each new window client is a new source. Any
// peer that can send to the client can set it on any Pack.

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The receive SequenceBufferSize of the iOS device's own client (which is also
// its provider client) and of its window clients. The sdk's iOS policy leaves
// the device client's at connect's 256 and lowers a window client's to
// mobileTargetScaledCount(mobileClientSequenceBufferMaxCount = 16, 28 MiB) = 18
// (sdk applyMobileLowMemoryClientSettingsForPlatform).
const memoryBoundIosImmediateDeviceSequenceBufferSize = 256
const memoryBoundIosImmediateWindowSequenceBufferSize = 18

// The cap a client's settings give its immediate histories.
func memoryBoundIosImmediateHistoryLimit(settings *ClientSettings) int {
	return settings.ReceiveBufferSettings.immediateHistoryLimit()
}

// One round's measures, taken in its bubble and judged outside it, so a round
// past the bound does not hide the rounds after it.
type memoryBoundIosImmediateRound struct {
	owner          string
	peerCount      int
	limit          int
	maxRangeCount  int
	historyCount   int
	rangeCount     int
	receiveWorkers int64
	// the histories and their range objects, from their struct sizes: a
	// lower bound that leaves out the map storage. This is what the rounds
	// are judged by.
	structuralByteCount int64
	// logged only: it also moves with the message pool's free buffers and
	// the other state each peer leaves (network quality, peer audit)
	retained memoryBoundIosRetained
}

func (self memoryBoundIosImmediateRound) perHistoryByteCount() int64 {
	return self.structuralByteCount / int64(max(1, self.historyCount))
}

// One client on in-memory routes, owned by a synctest bubble. Peers write
// Packs to its receive route the way the platform delivers them; the test
// drains what the client writes back.
type memoryBoundIosImmediateFixture struct {
	t      *testing.T
	client *Client
	in     Route
	out    Route
	frame  *protocol.Frame
}

func newMemoryBoundIosImmediateFixture(t *testing.T, settings *ClientSettings) *memoryBoundIosImmediateFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	fixture := &memoryBoundIosImmediateFixture{
		t:      t,
		client: NewClient(ctx, NewId(), NewNoContractClientOob(), settings),
		in:     make(Route, 1),
		out:    make(Route, 64),
		frame:  RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "ack"}),
	}
	fixture.client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{fixture.out})
	fixture.client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{fixture.in})
	t.Cleanup(func() {
		cancel()
		if err := fixture.client.CloseAndWait(context.Background()); err != nil {
			t.Errorf("close client: %v", err)
		}
		fixture.drain()
		MessagePoolReturn(fixture.frame.MessageBytes)
	})
	synctest.Wait()
	fixture.drain()
	return fixture
}

func (self *memoryBoundIosImmediateFixture) drain() {
	for _, route := range []Route{self.in, self.out} {
		for len(route) != 0 {
			MessagePoolReturn(<-route)
		}
	}
}

func (self *memoryBoundIosImmediateFixture) write(peer Id, pack *protocol.Pack) {
	self.t.Helper()
	wire, err := ProtoMarshal(&protocol.TransferFrame{
		TransferPath: TransferPath{SourceId: peer, DestinationId: self.client.ClientId()}.ToProtobuf(),
		Pack:         pack,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	self.in <- wire
	// the shared receive pump hands a Pack to its sequence without waiting
	// (ReceiveBuffer.Pack with a zero timeout) and drops it when the
	// sequence's queue is full; let the sequence take each one
	synctest.Wait()
	self.drain()
}

// Each peer, a client the platform forwards (no contract needed here), opens
// one sequence with its head, then sends rangeCount reliable immediate Packs
// at every second ordinal past a held ordinal, so no two receipts merge and
// the ordered floor never reaches them, as a sender holding its head would.
func (self *memoryBoundIosImmediateFixture) offerImmediate(peers []Id, rangeCount int) {
	self.t.Helper()
	for _, peer := range peers {
		self.client.ContractManager().AddNoContractPeer(peer)
		sequenceId := NewId()
		self.write(peer, &protocol.Pack{
			MessageId:  NewId().Bytes(),
			SequenceId: sequenceId.Bytes(),
			Head:       true,
			Frames:     []*protocol.Frame{self.frame},
		})
		for i := range rangeCount {
			sequenceNumber := uint64(2 + 2*i)
			self.write(peer, &protocol.Pack{
				MessageId:          immediateMessageId(peer, sequenceId, sequenceNumber).Bytes(),
				SequenceId:         sequenceId.Bytes(),
				SequenceNumber:     sequenceNumber,
				Frames:             []*protocol.Frame{self.frame},
				DeliverImmediately: true,
			})
		}
	}
	synctest.Wait()
	self.drain()
}

// The histories the client's ReceiveBuffer keeps, their allocated range
// objects, and the bytes those structs take.
func (self *memoryBoundIosImmediateFixture) immediateHistories() (historyCount int, rangeCount int, structuralByteCount int64) {
	buffer := self.client.receiveBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for _, history := range buffer.immediateHistories {
		historyCount += 1
		structuralByteCount += int64(unsafe.Sizeof(*history))
		history.stateLock.Lock()
		for _, span := range history.ranges {
			if span != nil {
				rangeCount += 1
				structuralByteCount += int64(unsafe.Sizeof(*span))
			}
		}
		history.stateLock.Unlock()
	}
	return
}

// The iOS device's client (which its provider client copies) and a window
// client each keep one immediate receipt history per sending peer's head, up
// to their ImmediateHistoryMaxCount, with
// min(receiveImmediateRangeCapacity, SequenceBufferSize) ranges each, and keep
// them after the peers' sequences retire. Rounds of 16, 256 and 1536 peers
// hold exactly min(peers, cap) histories; what they retain must fit
// memoryBoundIosUnledgeredByteCount, as must the cap times what one history
// retains. Before a phone's memory target took its own count, both kept 1024:
// 3.6 MB on the device client and 2.2 MB on a window client.
func TestMemoryBoundIosImmediateHistoriesFitTheUnledgeredAllowance(t *testing.T) {
	GetMessagePoolAggregateStats()
	owners := []struct {
		owner              string
		sequenceBufferSize int
	}{
		{owner: "device client", sequenceBufferSize: memoryBoundIosImmediateDeviceSequenceBufferSize},
		{owner: "window client", sequenceBufferSize: memoryBoundIosImmediateWindowSequenceBufferSize},
	}
	rounds := []memoryBoundIosImmediateRound{}
	for _, owner := range owners {
		for _, peerCount := range []int{16, 256, 1536} {
			synctest.Test(t, func(t *testing.T) {
				settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(owner.sequenceBufferSize, memoryBoundIosTargetByteCount)
				// The receive sequence count bounds the live heads, but heads
				// turn over at their gap and idle exits and their histories
				// stay, so over time a client's histories reach their own cap;
				// lifting the sequence count reaches it in one pass.
				settings.ReceiveBufferSettings.MaxPeerSequenceCount = 2 * 1024
				// sessions have their own bound; keep them out of the bytes
				settings.EncryptionSettings.Mode = EncryptionModeOff
				settings.Log = NewNoopLogger()
				maxRangeCount := min(receiveImmediateRangeCapacity, max(1, settings.ReceiveBufferSettings.SequenceBufferSize))
				fixture := newMemoryBoundIosImmediateFixture(t, settings)
				peers := make([]Id, peerCount)
				for i := range peers {
					peers[i] = NewId()
				}
				before := readMemoryBoundIosRetained()
				fixture.offerImmediate(peers, maxRangeCount)
				// the peers' sequences retire, the held ordinal never arriving;
				// their histories stay
				time.Sleep(2*settings.ReceiveBufferSettings.IdleTimeout + time.Second)
				synctest.Wait()
				fixture.drain()
				after := readMemoryBoundIosRetained()
				historyCount, rangeCount, structuralByteCount := fixture.immediateHistories()
				rounds = append(rounds, memoryBoundIosImmediateRound{
					owner:               owner.owner,
					peerCount:           peerCount,
					limit:               memoryBoundIosImmediateHistoryLimit(settings),
					maxRangeCount:       maxRangeCount,
					historyCount:        historyCount,
					rangeCount:          rangeCount,
					receiveWorkers:      fixture.client.MemoryOwnerCensus().ReceiveWorkers,
					structuralByteCount: structuralByteCount,
					retained:            after.since(before),
				})
			})
		}
	}
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] immediate histories owner=%q peers=%d limit=%d ranges_per_history=%d histories=%d ranges=%d receive_workers=%d structural=%d per_history=%d limit_bound=%d heap=%d stack=%d allowance=%d",
			round.owner, round.peerCount, round.limit, round.maxRangeCount, round.historyCount, round.rangeCount,
			round.receiveWorkers, round.structuralByteCount, round.perHistoryByteCount(),
			int64(round.limit)*round.perHistoryByteCount(), round.retained.heapByteCount, round.retained.stackByteCount,
			memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.receiveWorkers != 0 {
			t.Errorf("%s: %d receive sequences outlived their idle timeout", round.owner, round.receiveWorkers)
		}
		if round.historyCount != min(round.peerCount, round.limit) {
			t.Errorf("%s: %d immediate histories for %d peers under a cap of %d", round.owner, round.historyCount, round.peerCount, round.limit)
		}
		if round.rangeCount != round.historyCount*round.maxRangeCount {
			t.Errorf("%s: %d receipt ranges for %d histories of %d ranges", round.owner, round.rangeCount, round.historyCount, round.maxRangeCount)
		}
		if memoryBoundIosUnledgeredByteCount < round.structuralByteCount {
			t.Errorf("%s: %d peers' immediate histories retain %d bytes, past the %d an unledgered count may hold on iOS",
				round.owner, round.peerCount, round.structuralByteCount, memoryBoundIosUnledgeredByteCount)
		}
		if bound := int64(round.limit) * round.perHistoryByteCount(); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("%s: ImmediateHistoryMaxCount %d allows %d bytes of immediate histories (%d each), past the %d an unledgered count may hold on iOS",
				round.owner, round.limit, bound, round.perHistoryByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

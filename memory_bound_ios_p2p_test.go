//go:build !js

package connect

// Count caps of a p2p connection's receive path that the sdk's iOS policy
// leaves at connect's defaults. A p2p connection is admitted against a device
// pool by its SCTP receive window alone (WebRtcSettings.ReceiveBufferSize,
// 128 KiB on the iOS device); what the native datagram lane and the receive
// route hold besides is charged to no ledger. Each test reads one connection's
// structure (queue lengths, the capacity of the pooled buffers it holds, its
// own byte counters), and judges it against memoryBoundIosUnledgeredByteCount
// both for one connection and for every connection the iOS pools admit
// (memoryBoundIosP2pDeviceConnectionCount).
//
// The far peer is the window's provider for a window client in direct mode,
// and any direct-mode client for a providing device: it chooses each
// message's length, up to WebRtcSettings.MaxMessageSize.

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/rtp"
)

// The sdk's p2p admission on the iOS device (sdk device_local.go): every
// connection reserves deviceLocalP2pReceiveBufferByteCount from a pool of
// max(share/8, deviceLocalP2pMinPeerConnectionCount connections); a selected
// Network peer has its own pool of two 512-KiB windows.
const memoryBoundIosP2pConnectionReceiveBufferByteCount = 128 * 1024

const memoryBoundIosP2pMinPeerConnectionCount = 8

const memoryBoundIosP2pNetworkPeerReceiveBufferByteCount = 512 * 1024

const memoryBoundIosP2pNetworkPeerConnectionCount = 2

// The sdk's deviceMemoryShares at the packet tunnel's 28-MiB target, after the
// runtime reserve it runs under (14 MiB beside its 32-MiB soft limit): the
// client and provider shares of a providing device, and the client share of a
// device that does not provide, which folds the provider share into it.
const memoryBoundIosP2pClientShareByteCount = 6920600

const memoryBoundIosP2pProviderShareByteCount = 3075822

const memoryBoundIosP2pFoldedClientShareByteCount = 9996422

// How many p2p connections the iOS device's pools admit at once, each pool
// admitting connections of its window until it refuses, as WebRtcManager admits
// them (tryReservePeerConnectionOwner). A providing device has the window
// clients' pool, the Network peer pool and the provider client's pool; a
// device that does not provide has a larger window pool and the Network peer
// pool. The larger of the two is the device's bound.
func memoryBoundIosP2pDeviceConnectionCount(t *testing.T) int {
	t.Helper()
	admit := func(poolByteCount ByteCount, connectionByteCount ByteCount) int {
		pool := NewTransferMemoryBudget(poolByteCount)
		count := 0
		for pool.tryReservePeerConnectionOwner(
			&peerConnectionAdmissionOwner{
				peerId:    NewId(),
				createdAt: time.Now(),
			},
			connectionByteCount,
		) {
			count += 1
		}
		return count
	}
	windowPool := func(shareByteCount ByteCount) ByteCount {
		return max(
			shareByteCount/8,
			memoryBoundIosP2pMinPeerConnectionCount*memoryBoundIosP2pConnectionReceiveBufferByteCount,
		)
	}
	networkPeerCount := admit(
		memoryBoundIosP2pNetworkPeerConnectionCount*memoryBoundIosP2pNetworkPeerReceiveBufferByteCount,
		memoryBoundIosP2pNetworkPeerReceiveBufferByteCount,
	)
	providingWindowCount := admit(windowPool(memoryBoundIosP2pClientShareByteCount), memoryBoundIosP2pConnectionReceiveBufferByteCount)
	providerCount := admit(windowPool(memoryBoundIosP2pProviderShareByteCount), memoryBoundIosP2pConnectionReceiveBufferByteCount)
	notProvidingWindowCount := admit(windowPool(memoryBoundIosP2pFoldedClientShareByteCount), memoryBoundIosP2pConnectionReceiveBufferByteCount)
	providingCount := providingWindowCount + networkPeerCount + providerCount
	notProvidingCount := notProvidingWindowCount + networkPeerCount
	t.Logf("[memory-bound-ios] p2p connections: providing=%d (window=%d network_peer=%d provider=%d) not_providing=%d (window=%d network_peer=%d)",
		providingCount, providingWindowCount, networkPeerCount, providerCount,
		notProvidingCount, notProvidingWindowCount, networkPeerCount)
	return max(providingCount, notProvidingCount)
}

// One round's structural measures, taken in its bubble and judged outside it,
// so a round past the bound does not hide the rounds after it.
type memoryBoundIosP2pRound struct {
	offeredCount  int
	limit         int
	heldCount     int
	heldByteCount int64
}

func (self memoryBoundIosP2pRound) perItemByteCount() int64 {
	return self.heldByteCount / int64(max(1, self.heldCount))
}

// Judges the rounds: one connection holds exactly min(offered, limit) items,
// so nothing bounds them earlier, and both what one connection holds and what
// the limit allows every admitted connection to hold fit the unledgered
// allowance.
func memoryBoundIosP2pJudgeRounds(
	t *testing.T,
	owner string,
	setting string,
	connectionCount int,
	rounds []memoryBoundIosP2pRound,
) {
	t.Helper()
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] %s offered=%d limit=%d held=%d held_bytes=%d per_item=%d connections=%d limit_bound=%d allowance=%d",
			owner, round.offeredCount, round.limit, round.heldCount, round.heldByteCount, round.perItemByteCount(),
			connectionCount, int64(round.limit)*round.perItemByteCount()*int64(connectionCount), memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.heldCount != min(round.offeredCount, round.limit) {
			t.Errorf("%d %s held for %d offered under a cap of %d", round.heldCount, owner, round.offeredCount, round.limit)
		}
		if memoryBoundIosUnledgeredByteCount < round.heldByteCount {
			t.Errorf("%d offered %s hold %d bytes on one connection, past the %d an unledgered count may hold on iOS",
				round.offeredCount, owner, round.heldByteCount, memoryBoundIosUnledgeredByteCount)
		}
		if bound := int64(round.limit) * round.perItemByteCount() * int64(connectionCount); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("%s (%d) allows %d bytes of %s on the %d connections an iOS device admits (%d each), past the %d an unledgered count may hold on iOS",
				setting, round.limit, bound, owner, connectionCount, round.perItemByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

// Writes the fast-path fragment fragmentIndex of message messageId, which is
// messageByteCount long, into packet: the carrier header, then zero payload.
// Returns the fragment's length.
func memoryBoundIosP2pWriteFragment(
	t *testing.T,
	packet []byte,
	messageId uint32,
	messageByteCount int,
	fragmentIndex int,
) int {
	t.Helper()
	fragmentByteCount := min(
		p2pFastPathFragmentPayloadByteCount,
		messageByteCount-fragmentIndex*p2pFastPathFragmentPayloadByteCount,
	)
	err := writeP2pFastPathFragmentHeader(packet, p2pFastPathFragmentHeader{
		messageId:     messageId,
		messageLength: messageByteCount,
		fragmentIndex: fragmentIndex,
		fragmentCount: p2pFastPathFragmentCount(messageByteCount),
	})
	if err != nil {
		t.Fatal(err)
	}
	clear(packet[p2pFastPathFragmentHeaderByteCount : p2pFastPathFragmentHeaderByteCount+fragmentByteCount])
	return p2pFastPathFragmentHeaderByteCount + fragmentByteCount
}

// The far peer's SRTP track as the native receive worker reads it: every
// fragment of messageCount messages of messageByteCount bytes, then a read
// that blocks until the worker's read deadline is set.
type memoryBoundIosP2pPeerTrack struct {
	t                *testing.T
	messageByteCount int
	messageCount     int
	messageIndex     int
	fragmentIndex    int
	sequenceNumber   uint16
	readDeadline     chan struct{}
	readDeadlineOnce sync.Once
}

func (self *memoryBoundIosP2pPeerTrack) Read(packet []byte) (int, error) {
	if self.messageCount <= self.messageIndex {
		<-self.readDeadline
		return 0, os.ErrDeadlineExceeded
	}
	messageId := uint32(self.messageIndex + 1)
	self.sequenceNumber += 1
	header := rtp.Header{
		Version:        2,
		PayloadType:    p2pFastPathRtpPayloadType,
		SequenceNumber: self.sequenceNumber,
		Timestamp:      messageId,
	}
	headerByteCount, err := header.MarshalTo(packet)
	if err != nil {
		return 0, err
	}
	fragmentByteCount := memoryBoundIosP2pWriteFragment(
		self.t,
		packet[headerByteCount:],
		messageId,
		self.messageByteCount,
		self.fragmentIndex,
	)
	self.fragmentIndex += 1
	if p2pFastPathFragmentCount(self.messageByteCount) <= self.fragmentIndex {
		self.fragmentIndex = 0
		self.messageIndex += 1
	}
	return headerByteCount + fragmentByteCount, nil
}

func (self *memoryBoundIosP2pPeerTrack) SetReadDeadline(time.Time) error {
	self.readDeadlineOnce.Do(func() {
		close(self.readDeadline)
	})
	return nil
}

// The native datagram lane queues complete messages for the P2P receive
// route's fast worker (P2pReceiveTransport.runFast), which P2pTransport starts
// only once it has read the peer's ready header on the data channel
// (readP2pReadyHeader, ConnectTimeout). The receive worker starts with the
// SRTP track, earlier, so a peer that withholds the header leaves the queue
// with no consumer until the deadline closes the connection, and the p2p
// transport then reconnects. WebRtcSettings.DatagramFastPathReceiveBufferSize
// counts the queue's messages, DatagramFastPathReceiveQueueByteCount bounds
// their pooled bytes and DatagramFastPathReceiveBeforeRouteMessageCount their
// count before the route: rounds of 16, 1024 and 2048 messages of
// MaxMessageSize hold exactly min(messages, the bounds' limit), and what they
// hold must fit memoryBoundIosUnledgeredByteCount, as must the limit times one
// message on every connection an iOS device admits.
func TestMemoryBoundIosP2pFastPathQueueBeforeTheReceiveRoute(t *testing.T) {
	connectionCount := memoryBoundIosP2pDeviceConnectionCount(t)
	GetMessagePoolAggregateStats()
	rounds := []memoryBoundIosP2pRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, messageCount := range []int{16, 1024, 2048} {
			synctest.Test(t, func(t *testing.T) {
				settings := DefaultWebRtcSettings()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// the fields configureFastPath gives the lane
				fastPath := &webRtcFastPath{
					ctx:                     ctx,
					log:                     NewNoopLogger(),
					maximumMessageByteCount: int(settings.MaxMessageSize),
					dataPlaneStats:          settings.DataPlaneStats,
					messages: make(
						chan p2pFastPathReceivedMessage,
						max(1, settings.DatagramFastPathReceiveBufferSize),
					),
					receiveQueueByteLimit:   int64(settings.DatagramFastPathReceiveQueueByteCount),
					beforeRouteMessageLimit: settings.DatagramFastPathReceiveBeforeRouteMessageCount,
					receiveDone:             make(chan struct{}),
					ready:                   make(chan struct{}),
					warmupVersion:           p2pFastPathWarmupVersionForSettings(settings),
					warmupInterval:          settings.DatagramFastPathWarmupInterval,
					warmupTimeout:           settings.DatagramFastPathWarmupTimeout,
					warmupRequests:          make(chan struct{}, 1),
				}
				fastPath.startReceive(&memoryBoundIosP2pPeerTrack{
					t:                t,
					messageByteCount: int(settings.MaxMessageSize),
					messageCount:     messageCount,
					readDeadline:     make(chan struct{}),
				})
				synctest.Wait()
				// a message's pooled capacity, as the lane charges it
				message := MessagePoolGet(int(settings.MaxMessageSize))
				messageByteCount := cap(message)
				MessagePoolReturn(message)
				round := memoryBoundIosP2pRound{
					offeredCount: messageCount,
					limit: min(
						settings.DatagramFastPathReceiveBufferSize,
						settings.DatagramFastPathReceiveBeforeRouteMessageCount,
						max(1, int(settings.DatagramFastPathReceiveQueueByteCount)/messageByteCount),
					),
					heldCount: len(fastPath.messages),
				}
				for range round.heldCount {
					received := <-fastPath.messages
					round.heldByteCount += int64(cap(received.message))
					MessagePoolReturn(received.message)
				}
				cancel()
				fastPath.closeAndWait()
				rounds = append(rounds, round)
			})
		}
	})
	memoryBoundIosP2pJudgeRounds(t, "fast-path messages", "the fast-path queue's bounds before the route", connectionCount, rounds)
}

// The native datagram lane reassembles a message in one of
// p2pFastPathReassemblySlotCount (64) slots, and allocates the slot's whole
// message, up to MaxMessageSize, at the first fragment it sees, so what its
// incomplete messages hold is bounded in bytes
// (WebRtcSettings.DatagramFastPathReassemblyByteCount), oldest evicted first,
// and every accept frees the messages past
// WebRtcSettings.DatagramFastPathReassemblyTimeout. Rounds of 8, 64 and 128
// messages, one first fragment each, of the full MaxMessageSize and of two
// fragments: one connection holds exactly as many as the slots and the byte
// bound admit, min(messages, 64, bound / one message's pooled capacity), what
// they hold must fit memoryBoundIosUnledgeredByteCount, and so must the byte
// bound on every connection an iOS device admits, which the small messages
// fill. Past the timeout, a complete message on slot 0 must leave no expired
// incomplete message held.
func TestMemoryBoundIosP2pFastPathIncompleteReassembly(t *testing.T) {
	connectionCount := memoryBoundIosP2pDeviceConnectionCount(t)
	rounds := []memoryBoundIosP2pRound{}
	var reassemblyByteCount ByteCount
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		settings := DefaultWebRtcSettings()
		reassemblyByteCount = settings.DatagramFastPathReassemblyByteCount
		for _, messageByteCount := range []int{int(settings.MaxMessageSize), 2 * p2pFastPathFragmentPayloadByteCount} {
			// the pooled capacity one incomplete message of this size holds
			probe := MessagePoolGet(messageByteCount)
			messageCapacity := cap(probe)
			MessagePoolReturn(probe)
			limit := min(p2pFastPathReassemblySlotCount, max(1, int(settings.DatagramFastPathReassemblyByteCount)/messageCapacity))
			for _, messageCount := range []int{8, 64, 128} {
				reassembler := newP2pFastPathReassembler(
					int(settings.MaxMessageSize),
					int(settings.DatagramFastPathReassemblyByteCount),
					settings.DatagramFastPathReassemblyTimeout,
				)
				packet := make([]byte, p2pFastPathFragmentHeaderByteCount+p2pFastPathFragmentPayloadByteCount)
				receiveTime := time.Unix(0, 0)
				for messageIndex := range messageCount {
					fragmentByteCount := memoryBoundIosP2pWriteFragment(
						t,
						packet,
						uint32(messageIndex+1),
						messageByteCount,
						0,
					)
					message, err := reassembler.accept(packet[:fragmentByteCount], receiveTime)
					if err != nil || message != nil {
						t.Fatalf("first fragment %d: complete=%t err=%v", messageIndex, message != nil, err)
					}
				}
				held := func() (int, int64) {
					heldCount := 0
					heldByteCount := int64(0)
					for slotIndex := range reassembler.slots {
						if message := reassembler.slots[slotIndex].message; message != nil {
							heldCount += 1
							heldByteCount += int64(cap(message))
						}
					}
					return heldCount, heldByteCount
				}
				round := memoryBoundIosP2pRound{
					offeredCount: messageCount,
					limit:        limit,
				}
				round.heldCount, round.heldByteCount = held()
				// a complete one-fragment message on slot 0, past every slot's timeout
				fragmentByteCount := memoryBoundIosP2pWriteFragment(
					t,
					packet,
					uint32(p2pFastPathReassemblySlotCount*1024),
					p2pFastPathFragmentPayloadByteCount,
					0,
				)
				message, err := reassembler.accept(
					packet[:fragmentByteCount],
					receiveTime.Add(2*settings.DatagramFastPathReassemblyTimeout),
				)
				if err != nil || message == nil {
					t.Fatalf("complete message past the timeout: complete=%t err=%v", message != nil, err)
				}
				MessagePoolReturn(message)
				expiredHeldCount, expiredHeldByteCount := held()
				t.Logf("[memory-bound-ios] fast-path reassembly message_bytes=%d offered=%d past_timeout_held=%d past_timeout_held_bytes=%d",
					messageByteCount, messageCount, expiredHeldCount, expiredHeldByteCount)
				if expiredHeldCount != 0 {
					t.Errorf("%d incomplete messages (%d bytes) are still held past DatagramFastPathReassemblyTimeout",
						expiredHeldCount, expiredHeldByteCount)
				}
				reassembler.close()
				rounds = append(rounds, round)
			}
		}
	})
	memoryBoundIosP2pJudgeRounds(t, "incomplete fast-path messages", "DatagramFastPathReassemblyByteCount", connectionCount, rounds)
	if bound := int64(reassemblyByteCount) * int64(connectionCount); memoryBoundIosUnledgeredByteCount < bound {
		t.Errorf("DatagramFastPathReassemblyByteCount %d allows %d bytes of incomplete fast-path messages on the %d connections an iOS device admits, past the %d an unledgered count may hold on iOS",
			reassemblyByteCount, bound, connectionCount, memoryBoundIosUnledgeredByteCount)
	}
}

// A p2p connection's data channel and native datagram lane, as the receive
// route reads them: the data channel blocks until its read deadline is set,
// and the datagram lane has a fixed set of complete messages ready.
type memoryBoundIosP2pPeerConn struct {
	messages     chan p2pFastPathReceivedMessage
	readDeadline chan struct{}
	deadlineOnce sync.Once
}

func newMemoryBoundIosP2pPeerConn(messageCount int, messageByteCount int) *memoryBoundIosP2pPeerConn {
	conn := &memoryBoundIosP2pPeerConn{
		messages:     make(chan p2pFastPathReceivedMessage, messageCount),
		readDeadline: make(chan struct{}),
	}
	for range messageCount {
		message := MessagePoolGet(messageByteCount)
		clear(message)
		conn.messages <- p2pFastPathReceivedMessage{
			message:       message,
			fragmentCount: p2pFastPathFragmentCount(messageByteCount),
		}
	}
	return conn
}

func (self *memoryBoundIosP2pPeerConn) Read([]byte) (int, error) {
	<-self.readDeadline
	return 0, io.EOF
}

func (self *memoryBoundIosP2pPeerConn) Write(b []byte) (int, error) {
	return len(b), nil
}

func (self *memoryBoundIosP2pPeerConn) Close() error {
	return self.SetReadDeadline(time.Now())
}

func (self *memoryBoundIosP2pPeerConn) LocalAddr() net.Addr {
	return &net.UDPAddr{}
}

func (self *memoryBoundIosP2pPeerConn) RemoteAddr() net.Addr {
	return &net.UDPAddr{}
}

func (self *memoryBoundIosP2pPeerConn) SetDeadline(deadline time.Time) error {
	return self.SetReadDeadline(deadline)
}

// A zero deadline clears it, as the receive route does before its first read.
func (self *memoryBoundIosP2pPeerConn) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		self.deadlineOnce.Do(func() {
			close(self.readDeadline)
		})
	}
	return nil
}

func (self *memoryBoundIosP2pPeerConn) SetWriteDeadline(time.Time) error {
	return nil
}

func (self *memoryBoundIosP2pPeerConn) FastPathReady() bool {
	return true
}

func (self *memoryBoundIosP2pPeerConn) WaitFastPathReady(context.Context, time.Duration) bool {
	return true
}

func (self *memoryBoundIosP2pPeerConn) WriteFastPathMessage(message []byte) (int, error) {
	return p2pFastPathFragmentCount(len(message)), nil
}

func (self *memoryBoundIosP2pPeerConn) FastPathMessages() <-chan p2pFastPathReceivedMessage {
	return self.messages
}

// The iOS client's Pack handoff ledger (sdk mobilePackQueueBudgetForPlatform):
// the 1.5-MiB calibrated floor scaled from the sdk's 24-MiB steady target to
// the packet tunnel's 28 MiB, since a tenth of either client share is less.
const memoryBoundIosP2pPackQueueBudgetByteCount = 1536 * 1024 * 28 / 24

// One receive route round's measures: what the route holds, what it charges
// to the client's Pack ledger while it holds it, and what that ledger still
// carries once the route is closed.
type memoryBoundIosP2pReceiveQueueRound struct {
	offeredCount           int
	limit                  int
	heldCount              int
	heldByteCount          int64
	chargedByteCount       int64
	closedHeldByteCount    int64
	closedChargedByteCount int64
}

// What the route holds that no ledger charges.
func (self memoryBoundIosP2pReceiveQueueRound) unledgeredByteCount() int64 {
	return self.heldByteCount - self.chargedByteCount
}

// The P2P receive route hands each complete datagram-lane message to the
// client's shared reader through its own queue (pendingReceive), bounded by
// P2pTransportSettings.ReceiveQueueMessageCount (256) and
// ReceiveQueueByteCount (256 KiB), and charges every byte it holds to the
// client's Pack handoff ledger (ReceiveBufferSettings.PackQueueBudget) until
// the shared reader takes it. On main the route charged nothing: only the
// receive buffer's handoff charged that ledger, after the shared reader took
// a message, so a message that waited here was charged to nothing. It waits
// whenever the shared reader is behind the connection (a collection, a busy
// core), and a peer's unreliable flight (p2pUnreliableFlightByteLimit, 240
// KiB) keeps that much outstanding. The iOS client's StreamManagerSettings
// carry connect's default P2pTransportSettings unchanged, and the route takes
// the iOS client's Pack ledger. Rounds of 16, 64 and 256 messages of the
// 4-KiB pooled class that transfer batches fit in, with the route's lane
// unread, hold exactly min(messages, the bytes' limit) on one connection; the
// ledger must carry every byte held and none once the route closes, and what
// no ledger charges must fit memoryBoundIosUnledgeredByteCount, as must the
// queue's limit of it on every connection an iOS device admits.
func TestMemoryBoundIosP2pReceiveQueueOutsideThePackLedger(t *testing.T) {
	connectionCount := memoryBoundIosP2pDeviceConnectionCount(t)
	GetMessagePoolAggregateStats()
	rounds := []memoryBoundIosP2pReceiveQueueRound{}
	for _, messageCount := range []int{16, 64, 256} {
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultP2pTransportSettings()
			messageByteCount := settings.InitialReadBufferByteCount
			packQueueBudget := NewTransferMemoryBudget(memoryBoundIosP2pPackQueueBudgetByteCount)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn := newMemoryBoundIosP2pPeerConn(messageCount, messageByteCount)
			transport, lanes := newP2pReceiveTransportWithLanesAndBudget(
				ctx,
				cancel,
				conn,
				NewId(),
				settings,
				nil,
				nil,
				nil,
				packQueueBudget,
			)
			// no reader on the lanes: the client's shared reader is behind
			synctest.Wait()
			if len(lanes) != 2 {
				t.Errorf("%d receive lanes, want the reliable and the unreliable", len(lanes))
			}
			round := memoryBoundIosP2pReceiveQueueRound{
				offeredCount: messageCount,
				limit: min(
					p2pReceiveQueueMessageCount(settings),
					int(p2pReceiveQueueByteCount(settings))/messageByteCount,
				),
				heldCount:        int(transport.pendingReceiveMessageCount.Load()),
				heldByteCount:    transport.pendingReceiveByteCount.Load(),
				chargedByteCount: int64(packQueueBudget.UsedByteCount()),
			}
			if err := transport.CloseAndWait(context.Background()); err != nil {
				t.Errorf("close the receive route: %v", err)
			}
			round.closedHeldByteCount = transport.pendingReceiveByteCount.Load()
			round.closedChargedByteCount = int64(packQueueBudget.UsedByteCount())
			rounds = append(rounds, round)
		})
	}

	for _, round := range rounds {
		perItemByteCount := round.unledgeredByteCount() / int64(max(1, round.heldCount))
		t.Logf("[memory-bound-ios] p2p receive queue messages offered=%d limit=%d held=%d held_bytes=%d charged=%d unledgered=%d closed_held=%d closed_charged=%d connections=%d limit_bound=%d allowance=%d",
			round.offeredCount, round.limit, round.heldCount, round.heldByteCount, round.chargedByteCount,
			round.unledgeredByteCount(), round.closedHeldByteCount, round.closedChargedByteCount, connectionCount,
			int64(round.limit)*perItemByteCount*int64(connectionCount), memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.heldCount != min(round.offeredCount, round.limit) {
			t.Errorf("%d p2p receive queue messages held for %d offered under a cap of %d", round.heldCount, round.offeredCount, round.limit)
		}
		if round.chargedByteCount != round.heldByteCount {
			t.Errorf("%d offered: the route holds %d bytes and charges %d to the Pack ledger, want every byte held charged",
				round.offeredCount, round.heldByteCount, round.chargedByteCount)
		}
		if round.closedHeldByteCount != 0 || round.closedChargedByteCount != 0 {
			t.Errorf("%d offered: the closed route holds %d bytes and the Pack ledger still carries %d, want none",
				round.offeredCount, round.closedHeldByteCount, round.closedChargedByteCount)
		}
		if memoryBoundIosUnledgeredByteCount < round.unledgeredByteCount() {
			t.Errorf("%d offered p2p receive queue messages hold %d bytes on one connection that no ledger charges, past the %d an unledgered count may hold on iOS",
				round.offeredCount, round.unledgeredByteCount(), memoryBoundIosUnledgeredByteCount)
		}
		perItemByteCount := round.unledgeredByteCount() / int64(max(1, round.heldCount))
		if bound := int64(round.limit) * perItemByteCount * int64(connectionCount); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("ReceiveQueueByteCount in 4-KiB messages (%d) allows %d bytes that no ledger charges on the %d connections an iOS device admits (%d each), past the %d an unledgered count may hold on iOS",
				round.limit, bound, connectionCount, perItemByteCount, memoryBoundIosUnledgeredByteCount)
		}
	}
}

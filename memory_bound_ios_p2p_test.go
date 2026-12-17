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
// (1024) counts the queue's messages and nothing bounds their bytes: rounds of
// 16, 1024 and 2048 messages of MaxMessageSize hold exactly min(messages,
// 1024), and what they hold must fit memoryBoundIosUnledgeredByteCount, as
// must the cap times one message on every connection an iOS device admits.
func TestMemoryBoundIosP2pFastPathQueueBeforeTheReceiveRoute(t *testing.T) {
	t.Skip("UNBOUNDED on main: DatagramFastPathReceiveBufferSize counts the native lane's messages but not their bytes, " +
		"and nothing drains the queue until the peer's ready header: 2048 messages of 64 KiB hold 1024, 67 MB on one connection")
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
					receiveDone:    make(chan struct{}),
					ready:          make(chan struct{}),
					warmupVersion:  p2pFastPathWarmupVersionForSettings(settings),
					warmupInterval: settings.DatagramFastPathWarmupInterval,
					warmupTimeout:  settings.DatagramFastPathWarmupTimeout,
					warmupRequests: make(chan struct{}, 1),
				}
				fastPath.startReceive(&memoryBoundIosP2pPeerTrack{
					t:                t,
					messageByteCount: int(settings.MaxMessageSize),
					messageCount:     messageCount,
					readDeadline:     make(chan struct{}),
				})
				synctest.Wait()
				round := memoryBoundIosP2pRound{
					offeredCount: messageCount,
					limit:        settings.DatagramFastPathReceiveBufferSize,
					heldCount:    len(fastPath.messages),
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
	memoryBoundIosP2pJudgeRounds(t, "fast-path messages", "DatagramFastPathReceiveBufferSize", connectionCount, rounds)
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

// The P2P receive route hands each complete datagram-lane message to the
// client's shared reader through its own queue (pendingReceive), bounded by
// P2pTransportSettings.ReceiveQueueMessageCount (256) and
// ReceiveQueueByteCount (256 KiB). Only the receive buffer's handoff charges
// the client's pack ledger (ReceiveBufferSettings.PackQueueBudget), after the
// shared reader takes a message, and the route holds no ledger of its own: a
// message that waits here is charged to nothing. It waits whenever the shared
// reader is behind the connection (a collection, a busy core), and a peer's
// unreliable flight (p2pUnreliableFlightByteLimit, 240 KiB) keeps that much
// outstanding. The iOS client's StreamManagerSettings carry connect's default
// P2pTransportSettings unchanged. Rounds of 16, 64 and 256 messages of the
// 4-KiB pooled class that transfer batches fit in, with the route's lane
// unread, hold exactly min(messages, the bytes' limit) on one connection, and
// what they hold must fit memoryBoundIosUnledgeredByteCount, as must the
// queue's limit on every connection an iOS device admits.
func TestMemoryBoundIosP2pReceiveQueueOutsideThePackLedger(t *testing.T) {
	t.Skip("UNBOUNDED on main: every p2p receive route holds up to ReceiveQueueByteCount (256 KiB) that no ledger charges, " +
		"and the iOS pools admit 18 connections: 4.5 MB")
	connectionCount := memoryBoundIosP2pDeviceConnectionCount(t)
	GetMessagePoolAggregateStats()
	rounds := []memoryBoundIosP2pRound{}
	for _, messageCount := range []int{16, 64, 256} {
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultP2pTransportSettings()
			messageByteCount := settings.InitialReadBufferByteCount
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn := newMemoryBoundIosP2pPeerConn(messageCount, messageByteCount)
			transport, lanes := newP2pReceiveTransportWithLanes(
				ctx,
				cancel,
				conn,
				NewId(),
				settings,
				nil,
				nil,
				nil,
			)
			// no reader on the lanes: the client's shared reader is behind
			synctest.Wait()
			if len(lanes) != 2 {
				t.Errorf("%d receive lanes, want the reliable and the unreliable", len(lanes))
			}
			rounds = append(rounds, memoryBoundIosP2pRound{
				offeredCount: messageCount,
				limit: min(
					p2pReceiveQueueMessageCount(settings),
					int(p2pReceiveQueueByteCount(settings))/messageByteCount,
				),
				heldCount:     int(transport.pendingReceiveMessageCount.Load()),
				heldByteCount: transport.pendingReceiveByteCount.Load(),
			})
			if err := transport.CloseAndWait(context.Background()); err != nil {
				t.Errorf("close the receive route: %v", err)
			}
		})
	}
	memoryBoundIosP2pJudgeRounds(t, "p2p receive queue messages", "ReceiveQueueByteCount in 4-KiB messages", connectionCount, rounds)
}

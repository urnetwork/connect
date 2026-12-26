package connect

// FLIGHTGATEFIX §14: the PERFVAR mixed route showed our tree raising
// selective-gap resends far above the merged PRs on clean-lan, where there
// is no loss at all. The only thing that differs between the two arms on a
// clean link is which lane each acknowledgement rides, so the rise must be
// reproducible in process from lane latency alone.
//
// The harness is two real Clients wired through four routes the test owns:
// a fast direct lane and a slow relay lane in each direction, no drops, no
// reordering of its own. The receiver's own code chooses the ack lane, so
// the reply policy is under test; the sender's scoreboard is what counts.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// laneBurstLoss is the campaign's two-state loss model (server/connect/perfvar
// mixed-direct-burst-loss): a good state with a small background loss that
// enters a bad state, where most packets are lost, and leaves it again a few
// packets later. Bursts arrive about every hundred packets, so the model is
// clustered loss, not long clean stretches between bursts.
type laneBurstLoss struct {
	goodToBad float64
	badToGood float64
	goodLoss  float64
	badLoss   float64
}

// campaignBurstLoss are the campaign's parameters verbatim.
var campaignBurstLoss = laneBurstLoss{
	goodToBad: 0.01,
	badToGood: 0.35,
	goodLoss:  0.002,
	badLoss:   0.65,
}

// laneLossProcess is a seeded per-packet loss process, independent with one
// probability or the two-state burst chain, so a classification test is
// deterministic and repeatable.
type laneLossProcess struct {
	random      *rand.Rand
	independent float64
	burst       *laneBurstLoss
	bad         bool
}

func newLaneLossProcess(seed int64, independent float64, burst *laneBurstLoss) *laneLossProcess {
	return &laneLossProcess{
		random:      rand.New(rand.NewPCG(uint64(seed), 0)),
		independent: independent,
		burst:       burst,
	}
}

// lost reports whether the next packet is lost.
func (self *laneLossProcess) lost() bool {
	if self.burst == nil {
		return self.random.Float64() < self.independent
	}
	if self.bad {
		if self.random.Float64() < self.burst.badToGood {
			self.bad = false
		}
	} else if self.random.Float64() < self.burst.goodToBad {
		self.bad = true
	}
	probability := self.burst.goodLoss
	if self.bad {
		probability = self.burst.badLoss
	}
	return self.random.Float64() < probability
}

type mixedLaneGapHarness struct {
	sender     *Client
	receiver   *Client
	senderId   Id
	receiverId Id
	received   chan int
	forwarders sync.WaitGroup
	ctx        context.Context
	// deliveries records when each frame reached the receiver, so a run can
	// be read as a rate over time rather than only as a total.
	deliveryLock  sync.Mutex
	deliveryTimes []time.Time
	// per-lane carriage, so a run can say which lane actually carried the
	// payload and how much of it the lane lost
	fastCarried atomic.Uint64
	slowCarried atomic.Uint64
	fastDropped atomic.Uint64
	slowDropped atomic.Uint64
	// laneRoutes are the seven routes by name, so a stalled run can say
	// whether a route is full, which is the harness wedging, or empty,
	// which is the transfer layer stalling.
	laneRoutes []mixedLaneRoute
	// runDeadline bounds a multi-flow run; past it the run is reported as
	// stalled rather than failing the test, so a stall can be compared.
	runDeadline time.Duration
	// holdReleasedCount is how many frames the holdAfterFastDrop barrier
	// withheld and released together. A row that relies on the barrier reads
	// it to prove the barrier fired, rather than inferring that from the drops
	// it was meant to force.
	holdReleasedCount atomic.Int64
}

type mixedLaneRoute struct {
	name  string
	route Route
}

// decodeFlightGatePackIsData reports whether this frame carries an
// application Pack, so a test can drop a numbered data frame without
// counting control traffic. It never consumes the buffer.
// decodeFlightGatePackSequenceNumber reports a data Pack's sequence number,
// so a test can drop a named run of positions once each rather than a count
// of frames, which would also catch their rewrites.
func decodeFlightGatePackSequenceNumber(transferFrameBytes []byte) (uint64, bool) {
	if transferFrameBytes == nil {
		return 0, false
	}
	var transferFrame protocol.TransferFrame
	if err := ProtoUnmarshal(transferFrameBytes, &transferFrame); err != nil {
		return 0, false
	}
	pack := transferFrame.Pack
	if pack == nil {
		frame := transferFrame.GetFrame()
		if frame == nil || frame.GetMessageType() != protocol.MessageType_TransferPack {
			return 0, false
		}
		pack = &protocol.Pack{}
		if err := ProtoUnmarshal(frame.MessageBytes, pack); err != nil {
			return 0, false
		}
	}
	for _, frame := range pack.Frames {
		if frame.GetMessageType() == protocol.MessageType_TransferClientKey {
			return 0, false
		}
	}
	if len(pack.Frames) == 0 {
		return 0, false
	}
	return pack.SequenceNumber, true
}

func decodeFlightGatePackIsData(transferFrameBytes []byte) bool {
	if transferFrameBytes == nil {
		return false
	}
	var transferFrame protocol.TransferFrame
	if err := ProtoUnmarshal(transferFrameBytes, &transferFrame); err != nil {
		return false
	}
	pack := transferFrame.Pack
	if pack == nil {
		frame := transferFrame.GetFrame()
		if frame == nil || frame.GetMessageType() != protocol.MessageType_TransferPack {
			return false
		}
		pack = &protocol.Pack{}
		if err := ProtoUnmarshal(frame.MessageBytes, pack); err != nil {
			return false
		}
	}
	for _, frame := range pack.Frames {
		if frame.GetMessageType() == protocol.MessageType_TransferClientKey {
			return false
		}
	}
	return 0 < len(pack.Frames)
}

// mixedLaneOptions describes the two lanes. A lane has a latency and,
// optionally, a bandwidth: one frame per serialization interval. A lane
// with a bandwidth genuinely backs up when it is offered more than it
// carries, which is what a phone's uplink does and what puts a real queue
// in front of the sender's retransmit timer.
type mixedLaneOptions struct {
	fastLatency        time.Duration
	slowLatency        time.Duration
	fastSerialization  time.Duration
	slowSerialization  time.Duration
	replySerialization time.Duration
	blockFastReplies   bool
	directLaneDisabled bool
	// Position-counting rows require one application frame per Transfer Pack.
	singleFramePacks bool
	// Historical load rows may fix the logical H1 Pack byte ceiling without
	// changing the current IP MTU or any transport/receive queue.
	h1EstablishedMessageByteCount ByteCount
	deferTimeoutResend            bool
	// Borrows the slow-lane frame before delivery; deterministic ordering
	// tests may hold the first handoff while later frames become ready.
	beforeSlowDelivery func([]byte)
	// fastDropFraction drops that share of the direct lane's frames, from a
	// seeded source so a run repeats. The relay never drops.
	fastDropFraction float64
	// fastBurstLoss replaces the independent drop on the direct lane with a
	// two-state chain, each direction with its own state, the campaign's
	// burst-loss shape.
	fastBurstLoss *laneBurstLoss
	// slowStepAfter and slowSerializationAfterStep model the campaign's
	// mixed-relay-queue-inflation schedule: at slowStepAfter the relay's
	// drain rate drops to slowSerializationAfterStep and stays there. The
	// queue in front of it is slowQueueFrames deep, so the sender can push
	// far past what the lane drains before any write blocks, which is the
	// condition the accidental throttle of merged's rewrites hid
	// (FLIGHTGATEFIX §21).
	slowStepAfter              time.Duration
	slowSerializationAfterStep time.Duration
	slowQueueFrames            int
	// reliableAdmissionUnbounded turns off FLIGHTGATEFIX §22's delivery
	// bound, which is the arm the reproduction measured before it existed.
	reliableAdmissionUnbounded bool
	// Historical queue-depth controls need a constant send window and no H1
	// service pacing, independently of the process's shipping default.
	constantSendWindow bool
	// Explicitly exercise the optional Transfer pacer on reliable-only paths.
	applicationPacing bool
	// resendBudget overrides ResendQueueMaxByteCount; zero keeps the default.
	resendBudget ByteCount
	// deferredItemIsLateForTheScoreboard turns on FLIGHTGATEFIX §23.2's
	// narrowing, which is off in the landed tree.
	deferredItemIsLateForTheScoreboard bool
	// deferTimeoutResendBackoffOff turns off FLIGHTGATEFIX §24.3's deferral
	// backoff, which is the shape the campaign's storm runs measured.
	deferTimeoutResendBackoffOff bool
	// slowStallAfter and slowStallFor hold the relay entirely for a stretch
	// mid-transfer, the in-flight stall the campaign's gap export measures
	// (2.75 to 2.9 s without a cumulative advance) (FLIGHTGATEFIX §25.1).
	slowStallAfter time.Duration
	slowStallFor   time.Duration
	// slowStallAfterFrames starts the stall behind that many frames of the
	// slow lane instead of at a time since the harness began, so it falls in
	// the same place of a transfer however loaded the machine is.
	slowStallAfterFrames int64
	// reliableTimerUsesDeviation turns on FLIGHTGATEFIX §25.2's RFC 6298
	// timer, off in the landed tree.
	reliableTimerUsesDeviation bool
	// reliableLaneProvenRecovery turns on FLIGHTGATEFIX §26.2's lane rule,
	// off in the landed tree.
	reliableLaneProvenRecovery bool
	// fastFlightMessageLimit bounds what the direct lane's unreliable flight
	// admits, so a test can vary the healing rate the flight allows
	// (FLIGHTGATEFIX §29.4). Zero keeps the carrier's own limit.
	fastFlightMessageLimit int
	// receiveQueueMaxByteCount bounds the receiver's own queue, so a receiver
	// blocked at a hole fills it and then drops what arrives, which is what
	// destroys the acknowledgements the lane rule's proof depends on
	// (FLIGHTGATEFIX §34.2). Zero keeps the default.
	receiveQueueMaxByteCount ByteCount
	// fastDropOnce drops one direct-lane data frame, the nth, exactly once,
	// so a hole is created at a known point rather than by a seeded
	// fraction. Zero drops nothing.
	fastDropOnce int
	// holdAfterFastDrop forces the receiver's queue past its cap
	// deterministically. Once the hole exists, the next this many data frames
	// are withheld at the point they would enter the receiver's inbound route
	// and released together, so the arrivals pile up behind the missing head
	// by construction rather than because the sender happened to outpace the
	// receiver. Without it the overflow is a race between two goroutines and
	// the proof rests on scheduling luck: the same row reads zero drops on one
	// arm and nineteen on another for no reason the test controls.
	holdAfterFastDrop int
	// dataDropOnce drops the nth data frame to arrive on either inbound lane,
	// exactly once, and opens the hole the hold keys off. Unlike fastDropOnce
	// it does not depend on which lane the flight gate routes the data onto:
	// measured, the fast lane carried 24 frames against a fast-lane drop index
	// of 25 while the slow lane carried 144, so a fast-lane hole at 25 was
	// unreachable by one frame and the barrier keyed off it never fired.
	dataDropOnce int
	// slowDropFraction drops that share of the relay's frames, from a seeded
	// source. A reliable carrier retransmits below Transfer, so this models
	// a drop at an endpoint rather than on the wire: the only reliable-lane
	// loss Transfer's own recovery is responsible for (FLIGHTGATEFIX §26.2).
	slowDropFraction float64
	// slowDropRunAt and slowDropRunCount drop a run of consecutive relay
	// sequence positions, once each, starting at that sequence number. That
	// is the wedge's shape made deterministic: a batch the receiver never
	// acknowledges, whose later same-lane items went with it, so nothing can
	// prove any of them (FLIGHTGATEFIX §34.2). The rewrite of a dropped
	// position gets through, so what the row measures is the drain's pace
	// and not a lane that keeps losing. Zero drops nothing.
	slowDropRunAt    int
	slowDropRunCount int
}

// newMixedLaneGapHarness connects a sender to a receiver over a fast
// unreliable lane and a slow reliable lane in both directions. When
// blockFastReplies is set the receiver's fast reply route is left full, the
// shape the merged blanket rule produced: every ack takes the relay.
func newMixedLaneGapHarness(
	t testing.TB,
	fastDelay time.Duration,
	slowDelay time.Duration,
	blockFastReplies bool,
) *mixedLaneGapHarness {
	t.Helper()
	return newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
		fastLatency:      fastDelay,
		slowLatency:      slowDelay,
		blockFastReplies: blockFastReplies,
	})
}

// fastCarrierProperties is the direct lane's carrier, with the flight limit
// a test may set.
func fastCarrierProperties(options mixedLaneOptions) TransferCarrierProperties {
	properties := TransferCarrierProperties{Unreliable: true}
	if 0 < options.fastFlightMessageLimit {
		properties.unreliableFlightMessageLimit = options.fastFlightMessageLimit
	}
	return properties
}

// Pins only logical Pack geometry; H1 transport carriage remains unchanged.
func mixedLaneChunkSettings(singleFramePacks bool) SendBufferChunkSettings {
	settings := DefaultSendBufferChunkSettings()
	if singleFramePacks {
		settings.SharedMaxFrames = 1
		settings.H1UnknownMaxFrames = 1
		settings.H1KnownMaxFrames = 1
	}
	return settings
}

func newMixedLaneHarnessWithOptions(
	t testing.TB,
	options mixedLaneOptions,
) *mixedLaneGapHarness {
	t.Helper()
	fastDelay := options.fastLatency
	slowDelay := options.slowLatency
	blockFastReplies := options.blockFastReplies
	ctx, cancel := context.WithCancel(context.Background())
	newSettings := func() *ClientSettings {
		settings := DefaultClientSettings()
		settings.SendBufferSettings.ChunkSettings = mixedLaneChunkSettings(options.singleFramePacks)
		if options.h1EstablishedMessageByteCount > 0 {
			settings.SendBufferSettings.ChunkSettings.H1EstablishedMaxMessageByteCount = options.h1EstablishedMessageByteCount
		}
		settings.SendBufferSettings.ApplicationPacing = options.applicationPacing
		if options.constantSendWindow {
			settings.SendBufferSettings.WindowSizing = WindowSizingConstant
			settings.SendBufferSettings.ApplyWindowSizing()
		}
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.SendBufferSettings.AckTimeout = 120 * time.Second
		settings.SendBufferSettings.IdleTimeout = 120 * time.Second
		settings.ReceiveBufferSettings.GapTimeout = 120 * time.Second
		settings.ReceiveBufferSettings.IdleTimeout = 120 * time.Second
		settings.SendBufferSettings.DeferTimeoutResendWhileCumulativeProgress =
			options.deferTimeoutResend
		settings.SendBufferSettings.ReliableAdmissionBoundedByDelivery =
			!options.reliableAdmissionUnbounded
		settings.SendBufferSettings.DeferredItemIsLateForTheScoreboard =
			options.deferredItemIsLateForTheScoreboard
		settings.SendBufferSettings.DeferTimeoutResendBackoff =
			!options.deferTimeoutResendBackoffOff
		settings.SendBufferSettings.ReliableTimerUsesDeviation =
			options.reliableTimerUsesDeviation
		settings.SendBufferSettings.ReliableLaneProvenRecovery =
			options.reliableLaneProvenRecovery
		if 0 < options.receiveQueueMaxByteCount {
			settings.ReceiveBufferSettings.ReceiveQueueMaxByteCount =
				options.receiveQueueMaxByteCount
			// These cells were written against the receive policy that
			// evicted a held item to admit an earlier one, and the shape they
			// need is a receiver that fills its hold and then refuses.
			// THROUGHPUTFIX §37.20's committed-prefix acknowledgement changes
			// that: at a hold this small the commit boundary commits nothing —
			// one item plus the gap below it already exceeds the capacity, so
			// no held item can be acknowledged without the lie the policy
			// exists to remove — and the sender is throttled for want of
			// selective acknowledgements instead of the receiver dropping. The
			// arms then complete in a second and a half with nothing dropped
			// on either, which is the policy behaving and the cell no longer
			// reaching its precondition. Pin the old policy so these keep
			// testing the flight gate rather than the hold.
			settings.ReceiveBufferSettings.ReceiveHoldPolicy = ReceiveHoldEvict
		}
		if 0 < options.resendBudget {
			settings.SendBufferSettings.ResendQueueMaxByteCount = options.resendBudget
		}
		return settings
	}
	harness := &mixedLaneGapHarness{
		senderId:    NewId(),
		receiverId:  NewId(),
		received:    make(chan int, 4096),
		runDeadline: 180 * time.Second,
	}
	harness.ctx = ctx
	harness.sender = NewClient(ctx, harness.senderId, NewNoContractClientOob(), newSettings())
	harness.receiver = NewClient(ctx, harness.receiverId, NewNoContractClientOob(), newSettings())
	harness.sender.ContractManager().AddNoContractPeer(harness.receiverId)
	harness.receiver.ContractManager().AddNoContractPeer(harness.senderId)

	// sender out: the direct lane is a small bounded channel like the
	// production p2p route, so the flight overflow reaches the relay
	senderOutFast := make(Route, 4)
	slowQueueFrames := options.slowQueueFrames
	if slowQueueFrames <= 0 {
		slowQueueFrames = 64
	}
	senderOutSlow := make(Route, slowQueueFrames)
	senderIn := make(Route, 64)
	receiverInFast := make(Route, 64)
	receiverInSlow := make(Route, 64)
	receiverOutFast := make(Route, 4)
	receiverOutSlow := make(Route, 64)
	harness.laneRoutes = []mixedLaneRoute{
		{"senderOutFast", senderOutFast},
		{"senderOutSlow", senderOutSlow},
		{"senderIn", senderIn},
		{"receiverInFast", receiverInFast},
		{"receiverInSlow", receiverInSlow},
		{"receiverOutFast", receiverOutFast},
		{"receiverOutSlow", receiverOutSlow},
	}

	if !options.directLaneDisabled {
		harness.sender.RouteManager().UpdateTransportWithProperties(
			NewSendGatewayTransportWithType(TransportTypeP2p),
			[]Route{senderOutFast},
			fastCarrierProperties(options),
		)
	}
	harness.sender.RouteManager().UpdateTransport(
		NewSendGatewayTransportWithType(TransportTypeH1),
		[]Route{senderOutSlow},
	)
	harness.sender.RouteManager().UpdateTransport(
		NewReceiveGatewayTransport(),
		[]Route{senderIn},
	)
	if !options.directLaneDisabled {
		harness.receiver.RouteManager().UpdateTransportWithProperties(
			NewReceiveGatewayTransportWithType(TransportTypeP2p),
			[]Route{receiverInFast},
			TransferCarrierProperties{Unreliable: true}.WithAuthenticatedSource(harness.senderId),
		)
	}
	harness.receiver.RouteManager().UpdateTransportWithProperties(
		NewReceiveGatewayTransportWithType(TransportTypeH1),
		[]Route{receiverInSlow},
		TransferCarrierProperties{},
	)
	if !options.directLaneDisabled {
		harness.receiver.RouteManager().UpdateTransportWithProperties(
			NewSendGatewayTransportWithType(TransportTypeP2p),
			[]Route{receiverOutFast},
			TransferCarrierProperties{Unreliable: true},
		)
	}
	harness.receiver.RouteManager().UpdateTransport(
		NewSendGatewayTransportWithType(TransportTypeH1),
		[]Route{receiverOutSlow},
	)
	if blockFastReplies {
		for len(receiverOutFast) < cap(receiverOutFast) {
			receiverOutFast <- nil
		}
	}

	harness.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		now := time.Now()
		harness.deliveryLock.Lock()
		for range frames {
			harness.deliveryTimes = append(harness.deliveryTimes, now)
		}
		harness.deliveryLock.Unlock()
		select {
		case harness.received <- len(frames):
		default:
		}
	})
	harness.sender.AddReceiveCallback(func(TransferPath, []*protocol.Frame, Peer) {})

	// One pipeline per physical lane: a latency, and optionally a bandwidth
	// of one frame per serialization interval. Order within a lane is kept
	// and nothing is dropped.
	var slowLoss *laneLossProcess
	if 0 < options.slowDropFraction {
		slowLoss = newLaneLossProcess(20260913, options.slowDropFraction, nil)
	}
	// one direct-lane frame is dropped at a known point, so the hole is
	// deterministic rather than seeded
	var fastDataSeen atomic.Int64
	// Set when the induced drop actually happens. The hold must not key off
	// fastDataSeen: that counter is advanced only by the fast lane's own
	// predicate, so on a run the slow lane carries, it never passes the drop
	// index and the hold never engages — which is a precondition that depends
	// on which path happened to carry the frames, the very fault this seam
	// exists to remove.
	var holeOpened atomic.Bool
	dropOnce := func(frameBytes []byte) bool {
		if options.fastDropOnce <= 0 {
			return false
		}
		if !decodeFlightGatePackIsData(frameBytes) {
			return false
		}
		if fastDataSeen.Add(1) != int64(options.fastDropOnce) {
			return false
		}
		// the hole now exists; the hold below engages on whichever lane
		// carries what follows, rather than on this lane's own counter
		holeOpened.Store(true)
		return true
	}
	// the lane-agnostic hole: counted over data frames on both inbound lanes
	var anyDataSeen atomic.Int64
	dropDataOnce := func(frameBytes []byte) bool {
		if options.dataDropOnce <= 0 {
			return false
		}
		if !decodeFlightGatePackIsData(frameBytes) {
			return false
		}
		if anyDataSeen.Add(1) != int64(options.dataDropOnce) {
			return false
		}
		holeOpened.Store(true)
		return true
	}
	// Each lane retains its own ordered frames behind a shared counted hold.
	// Once full, the batch propagates concurrently across lanes, once per
	// lane's latency. No same-lane delivery may overtake the held prefix.
	var holdLock sync.Mutex
	heldCount := 0
	holdReleased := false
	holdReleases := map[time.Duration]chan struct{}{}
	holdFrame := func(frameBytes []byte, latency time.Duration) <-chan struct{} {
		if options.holdAfterFastDrop <= 0 ||
			(options.fastDropOnce <= 0 && options.dataDropOnce <= 0) {
			return nil
		}
		if !decodeFlightGatePackIsData(frameBytes) {
			return nil
		}
		holdLock.Lock()
		defer holdLock.Unlock()
		if holdReleased {
			return nil
		}
		// only after the hole exists, so the held frames are the ones that
		// cannot be delivered and must queue
		if !holeOpened.Load() {
			return nil
		}
		release := holdReleases[latency]
		if release == nil {
			release = make(chan struct{})
			holdReleases[latency] = release
		}
		heldCount += 1
		if heldCount == options.holdAfterFastDrop {
			holdReleased = true
			harness.holdReleasedCount.Store(int64(heldCount))
			for delay, released := range holdReleases {
				harness.forwarders.Add(1)
				go func() {
					defer harness.forwarders.Done()
					select {
					case <-ctx.Done():
					case <-time.After(delay):
					}
					close(released)
				}()
			}
		}
		return release
	}

	// a run of consecutive relay sequence positions is dropped, once each:
	// the batch nothing can prove. Dropping by position rather than by a
	// count of frames is what makes the rewrite get through, which is the
	// whole of what the row measures.
	var slowRunLock sync.Mutex
	slowRunDropped := map[uint64]bool{}
	dropRun := func(frameBytes []byte) bool {
		if options.slowDropRunAt <= 0 || options.slowDropRunCount <= 0 {
			return false
		}
		sequenceNumber, ok := decodeFlightGatePackSequenceNumber(frameBytes)
		if !ok {
			return false
		}
		if sequenceNumber < uint64(options.slowDropRunAt) ||
			uint64(options.slowDropRunAt+options.slowDropRunCount) <= sequenceNumber {
			return false
		}
		slowRunLock.Lock()
		defer slowRunLock.Unlock()
		if slowRunDropped[sequenceNumber] {
			return false
		}
		slowRunDropped[sequenceNumber] = true
		return true
	}
	var fastLoss, fastReplyLoss *laneLossProcess
	if options.fastBurstLoss != nil {
		fastLoss = newLaneLossProcess(20260911, 0, options.fastBurstLoss)
		fastReplyLoss = newLaneLossProcess(20260912, 0, options.fastBurstLoss)
	} else if 0 < options.fastDropFraction {
		fastLoss = newLaneLossProcess(20260911, options.fastDropFraction, nil)
		fastReplyLoss = newLaneLossProcess(20260912, options.fastDropFraction, nil)
	}
	var dropLock sync.Mutex
	// the relay's drain rate steps down once, at a known time
	harnessStart := time.Now()
	slowSerializationNow := func() time.Duration {
		if 0 < options.slowStepAfter && 0 < options.slowSerializationAfterStep &&
			options.slowStepAfter <= time.Since(harnessStart) {
			return options.slowSerializationAfterStep
		}
		return options.slowSerialization
	}
	forward := func(
		from Route,
		to Route,
		latency time.Duration,
		serialization time.Duration,
		loss *laneLossProcess,
		carried *atomic.Uint64,
	) {
		prepare := func(b []byte) (bool, <-chan struct{}) {
			if to == receiverInFast && dropOnce(b) {
				harness.fastDropped.Add(1)
				return false, nil
			}
			if (to == receiverInFast || to == receiverInSlow) && dropDataOnce(b) {
				if to == receiverInFast {
					harness.fastDropped.Add(1)
				} else {
					harness.slowDropped.Add(1)
				}
				return false, nil
			}
			if to == receiverInSlow && dropRun(b) {
				harness.slowDropped.Add(1)
				return false, nil
			}
			if loss != nil {
				dropLock.Lock()
				dropIt := loss.lost()
				dropLock.Unlock()
				if dropIt {
					if to == receiverInSlow {
						harness.slowDropped.Add(1)
					} else {
						harness.fastDropped.Add(1)
					}
					return false, nil
				}
			}
			if carried != nil {
				carried.Add(1)
			}
			if to == receiverInFast || to == receiverInSlow {
				return true, holdFrame(b, latency)
			}
			return true, nil
		}
		settings := flightGateTestLaneSettings{
			latency:     latency,
			queueFrames: max(256, options.holdAfterFastDrop),
			prepare:     prepare,
			deliver: func(b []byte, _ uint64) {
				if to == receiverInSlow && options.beforeSlowDelivery != nil {
					options.beforeSlowDelivery(b)
				}
				select {
				case <-ctx.Done():
					MessagePoolReturn(b)
				case to <- b:
				}
			},
		}
		if 0 < serialization {
			slowFrames := int64(0)
			settings.serialization = func() time.Duration {
				pace := serialization
				if stepped := slowSerializationNow(); to == receiverInSlow && 0 < stepped {
					pace = stepped
				}
				if to == receiverInSlow && 0 < options.slowStallAfterFrames {
					// the lane sends one frame at a time, so all behind this one wait with it
					if slowFrames += 1; slowFrames == options.slowStallAfterFrames {
						pace += options.slowStallFor
					}
				} else if to == receiverInSlow && 0 < options.slowStallFor {
					since := time.Since(harnessStart)
					if options.slowStallAfter <= since &&
						since < options.slowStallAfter+options.slowStallFor {
						pace += options.slowStallAfter + options.slowStallFor - since
					}
				}
				return pace
			}
		}
		forwardFlightGateTestLane(ctx, &harness.forwarders, from, settings)
	}
	forward(senderOutFast, receiverInFast, fastDelay, options.fastSerialization, fastLoss, &harness.fastCarried)
	forward(senderOutSlow, receiverInSlow, slowDelay, options.slowSerialization, slowLoss, &harness.slowCarried)
	forward(receiverOutFast, senderIn, fastDelay, options.replySerialization, fastReplyLoss, nil)
	forward(receiverOutSlow, senderIn, slowDelay, 0, nil, nil)

	t.Cleanup(func() {
		cancel()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		if err := harness.sender.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close mixed-lane sender: %v", err)
		}
		if err := harness.receiver.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close mixed-lane receiver: %v", err)
		}
		harness.forwarders.Wait()
		for _, route := range []Route{
			senderOutFast, senderOutSlow, senderIn,
			receiverInFast, receiverInSlow, receiverOutFast, receiverOutSlow,
		} {
			for {
				select {
				case message := <-route:
					if message != nil {
						MessagePoolReturn(message)
					}
				default:
					goto next
				}
			}
		next:
		}
	})
	return harness
}

// startReverseLoad models the uplink of a download: the receiver sends its
// own small frames back over the same routes its acknowledgements use, so
// the bounded direct lane is contended and the reply lane choice is made
// under real pressure rather than on an idle channel.
func (self *mixedLaneGapHarness) startReverseLoad(interval time.Duration) {
	self.forwarders.Add(1)
	go func() {
		defer self.forwarders.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		index := 0
		for {
			select {
			case <-self.ctx.Done():
				return
			case <-ticker.C:
			}
			frame, err := ToFrame(
				&protocol.SimpleMessage{Content: fmt.Sprintf("uplink-%d", index)},
				DefaultProtocolVersion,
			)
			if err != nil {
				return
			}
			index += 1
			if !self.receiver.SendWithTimeout(frame, self.senderId, nil, time.Second) {
				MessagePoolReturn(frame.MessageBytes)
			}
		}
	}()
}

// Shares the exact application payload shape with the Pack-geometry control.
func mixedLaneMessageContent() string {
	content := ""
	for len(content) < 900 {
		content += "mixed-lane-gap-"
	}
	return content
}

// run sends messageCount application frames and waits for the receiver to
// deliver every one, then returns the sender's recovery counters.
func (self *mixedLaneGapHarness) run(
	t testing.TB,
	messageCount int,
) ClientSendRecoveryStatsSnapshot {
	t.Helper()
	content := mixedLaneMessageContent()
	for index := 0; index < messageCount; index += 1 {
		frame, err := ToFrame(
			&protocol.SimpleMessage{Content: fmt.Sprintf("%s%d", content, index)},
			DefaultProtocolVersion,
		)
		if err != nil {
			t.Fatal(err)
		}
		if !self.sender.SendWithTimeout(frame, self.receiverId, nil, 30*time.Second) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatalf("message %d was not admitted", index)
		}
	}
	// The wait for delivery is derived rather than flat: whatever the suite
	// has left, less a margin to report in, and never below the two minutes
	// this harness waited before. A flat two minutes is smaller than the
	// ceiling some rows derive for themselves — the receiver-budget rows bound
	// a rule arm at the resend cap plus two lane round trips per dropped
	// arrival, which reaches several minutes — so the harness would fail the
	// row before the row's own bound could decide, and which of the two spoke
	// first depended on machine load rather than on the transfer.
	deliveryTimeout := 120 * time.Second
	if deadliner, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if suiteDeadline, hasDeadline := deadliner.Deadline(); hasDeadline {
			if remaining := time.Until(suiteDeadline) - 30*time.Second; deliveryTimeout < remaining {
				deliveryTimeout = remaining
			}
		}
	}
	delivered := 0
	deadline := time.After(deliveryTimeout)
	for delivered < messageCount {
		select {
		case frames := <-self.received:
			delivered += frames
		case <-deadline:
			t.Fatalf(
				"only %d of %d messages were delivered within %s, the suite's remaining time less a reporting margin",
				delivered, messageCount, deliveryTimeout,
			)
		}
	}
	// let the last acknowledgements and any scheduled recovery settle
	time.Sleep(500 * time.Millisecond)
	return self.sender.SendRecoveryStats()
}

// FLIGHTGATEFIX §15. The device runs show a retransmit storm that has
// nothing to do with the flight gate: thirteen to nineteen thousand timeout
// resends in three minutes on builds where the flight never waited once,
// including runs carried entirely by the reliable peer lane. A lane with a
// bandwidth reproduces it: the sender writes a window into a route that
// drains at link rate, so an item's acknowledgement cannot come back inside
// the retransmit timer that started when the item was queued, and the whole
// window is rewritten every interval.
func TestSingleReliableLaneQueueInflatedRttDoesNotStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("single-lane retransmit storm reproduction")
	}
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const messageCount = 300
		measure := func(deferTimeoutResend bool) ClientSendRecoveryStatsSnapshot {
			// Keep the original queued-window precondition for both defer arms.
			// The delivery-sized pacer independently prevents this backlog.
			harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
				constantSendWindow: true,
				slowLatency:        20 * time.Millisecond,
				slowSerialization:  12 * time.Millisecond,
				directLaneDisabled: true,
				deferTimeoutResend: deferTimeoutResend,
			})
			// Virtual time uses the fixed delivery bound, not a wall-clock deadline.
			return harness.run(struct{ testing.TB }{TB: t}, messageCount)
		}
		report := func(name string, stats ClientSendRecoveryStatsSnapshot) {
			t.Logf(
				"%s: initial=%d rto=%d deferred=%d recent-progress=%d gap=%d tail-probe=%d cumulative-probe=%d",
				name,
				stats.InitialWriteCount,
				stats.TimeoutResendWriteCount,
				stats.TimeoutResendDeferCount,
				stats.TimeoutResendWithRecentCumulativeProgress,
				stats.SelectiveGapWriteCount,
				stats.AckTailProbeWriteCount,
				stats.CumulativeProbeWriteCount,
			)
		}
		// the mechanism: without the defer the whole window is rewritten against
		// a lane that is still delivering, and every one of those timeouts fires
		// while the cumulative ack is advancing
		off := measure(false)
		report("defer off", off)
		if off.TimeoutResendWriteCount == 0 {
			t.Fatal("the harness no longer reproduces the retransmit storm")
		}
		// the tail of a run can time out after the last ack, so the claim is
		// that the storm is overwhelmingly against a live lane, not every one
		if live := 4 * off.TimeoutResendWithRecentCumulativeProgress; live < 3*off.TimeoutResendWriteCount {
			t.Fatalf(
				"only %d of %d timeout resends fired against a live cumulative ack, so the storm has another cause here",
				off.TimeoutResendWithRecentCumulativeProgress,
				off.TimeoutResendWriteCount,
			)
		}
		// the contract: the shipped default keeps the storm to a rounding error
		on := measure(true)
		report("defer on ", on)
		if bound := off.TimeoutResendWriteCount / 4; bound < on.TimeoutResendWriteCount {
			t.Fatalf(
				"the default settings still storm: %d timeout resends against %d with the defer off, over %d messages",
				on.TimeoutResendWriteCount,
				off.TimeoutResendWriteCount,
				messageCount,
			)
		}
		if on.SelectiveGapWriteCount > off.SelectiveGapWriteCount ||
			on.AckTailProbeWriteCount > off.AckTailProbeWriteCount {
			t.Fatalf("the defer moved recovery onto another mechanism: %+v against %+v", on, off)
		}
	})
}

// The optional pacer bounds a slow reliable lane even with the older timeout
// defer disabled. The queued-window control above separately tests that defer.
func TestWindowPacingPreventsReliableLaneQueueStorm(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
			slowLatency:        20 * time.Millisecond,
			slowSerialization:  12 * time.Millisecond,
			directLaneDisabled: true,
			deferTimeoutResend: false,
			applicationPacing:  true,
		})
		// Keep the harness's fixed delivery bound inside virtual time.
		stats := harness.run(struct{ testing.TB }{TB: t}, 300)
		t.Logf("explicit pacing: initial=%d retries=%d deferred=%d", stats.InitialWriteCount, stats.TimeoutResendWriteCount, stats.TimeoutResendDeferCount)
		if stats.InitialWriteCount == 0 || stats.TimeoutResendWriteCount != 0 || stats.TimeoutResendDeferCount != 0 {
			t.Fatalf("paced reliable delivery needed timeout recovery or hidden deferral: %+v", stats)
		}
	})
}

// The shipped defaults must carry the contract above, not only the
// explicitly enabled configuration.
func TestDefaultSendBufferSettingsDeferTimeoutResendWhileProgressing(t *testing.T) {
	settings := DefaultSendBufferSettings()
	if !settings.DeferTimeoutResendWhileCumulativeProgress {
		t.Fatal("the retransmit defer is off by default")
	}
	if settings.TimeoutResendDeferLimit <= 0 {
		t.Fatalf("the defer limit is %d, so a stalled lane would never resend", settings.TimeoutResendDeferLimit)
	}
}

// Exercise the shared FIFO through the actual mixed-lane fixture: a blocked
// reliable handoff must keep every later frame out of the delivery callback.
func TestMixedLaneReliableForwarderKeepsBlockedHeadAheadOfLaterDelivery(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		releaseHead := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseHead) }) }
		defer release()
		var headEntered atomic.Bool
		laterDeliveries := make(chan uint64, 2)
		harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
			directLaneDisabled: true,
			slowLatency:        time.Second,
			beforeSlowDelivery: func(frameBytes []byte) {
				sequenceNumber, data := decodeFlightGatePackSequenceNumber(frameBytes)
				if !data {
					return
				}
				if headEntered.CompareAndSwap(false, true) {
					<-releaseHead
					return
				}
				laterDeliveries <- sequenceNumber
			},
		})
		for index := range 2 {
			sendTransferFlightTestMessage(t, harness.sender, harness.receiverId, index)
			synctest.Wait()
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !headEntered.Load() {
			t.Error("the reliable lane never reached its held head")
		}
		select {
		case position := <-laterDeliveries:
			t.Errorf("reliable lane attempted position %d while its head delivery was blocked", position)
		default:
		}
		release()
		synctest.Wait()
		select {
		case <-laterDeliveries:
		default:
			t.Error("releasing the head did not admit the later delivery")
		}
	})
}

// The shared admission predicate must retain exact lane attribution when it
// drops at the reliable endpoint; this is not a direct-lane loss.
func TestMixedLaneReliableEndpointLossIsAttributedToSlowLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		harness := newMixedLaneHarnessWithOptions(t, mixedLaneOptions{
			directLaneDisabled: true,
			slowDropFraction:   1,
		})
		sendTransferFlightTestMessage(t, harness.sender, harness.receiverId, 0)
		synctest.Wait()
		if harness.slowDropped.Load() == 0 || harness.fastDropped.Load() != 0 {
			t.Errorf("reliable endpoint loss: slow=%d fast=%d, want loss only on the slow lane",
				harness.slowDropped.Load(), harness.fastDropped.Load())
		}
	})
}

// FLIGHTGATEFIX §19.6 pre-flight. A lossy direct lane at the campaign's
// two loss rates must still carry the payload to completion, and the run
// records what it cost. The grace is no longer a setting to compare
// against: D3 deleted MixedLaneAckReorderGrace because the deferral is a
// sound rule rather than optional insurance, so this is a single arm.

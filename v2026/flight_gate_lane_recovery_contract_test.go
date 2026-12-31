package connect

// FLIGHTGATEFIX §27.4. The root-cause contract for the lane-recovery
// metrics, in the seven-row shape. Each row states a regime and a
// behaviour, is built from API that predates this program, and is written
// so it runs unchanged against merged 89e1633 as well as against this
// tree.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// laneRecoveryArm is one tree's configuration. A tree without this
// program's settings offers one arm and the file records what that tree
// does, which is how merged's column is filled.
type laneRecoveryArm struct {
	name      string
	configure func(*SendBufferSettings)
}

// laneRecoveryArmsForTree is replaced by a tree that has the candidate
// settings. Left alone it reports the tree's own defaults under one name.
var laneRecoveryArmsForTree = func() []laneRecoveryArm {
	return []laneRecoveryArm{{name: "this tree"}}
}

func laneRecoveryArms() []laneRecoveryArm { return laneRecoveryArmsForTree() }

// laneRecoveryRecordAcksForTree lets a tree that keeps a per-route
// acknowledgement history populate it; a tree without one does nothing,
// which is merged's case.
var laneRecoveryRecordAcksForTree = func(*SendSequence, []*sendItem) {}

// metricDeferredGapForTree reports the deferred-item gap split where the
// tree keeps one; a tree with no deferral reports unsupported.
var metricDeferredGapForTree = func(
	ClientSendRecoveryStatsSnapshot,
) (uint64, uint64, bool, bool) {
	return 0, 0, false, false
}

// metricRouteGenerationsForTree reports the route generation change count
// where the tree keeps one.
var metricRouteGenerationsForTree = func(ClientSendRecoveryStatsSnapshot) (uint64, bool) {
	return 0, false
}

// deadRouteExposureForTree reports the route's unacknowledged duration and
// retained item count where the tree exposes them.
var deadRouteExposureForTree = func(
	ClientSendRecoveryStatsSnapshot,
) (time.Duration, uint64, bool) {
	return 0, 0, false
}

func laneRecoveryRecordAcks(sequence *SendSequence, items []*sendItem) {
	laneRecoveryRecordAcksForTree(sequence, items)
}

// laneRecoveryLongestGapForTree reports the longest stretch a reliable lane
// went without acknowledging, where the tree exports it. Without it the
// rows cannot check that a stall actually bit, and say so.
var laneRecoveryLongestGapForTree = func(ClientSendRecoveryStatsSnapshot) (time.Duration, bool) {
	return 0, false
}

// laneRecoveryDetailForTree adds the tree's own recovery counters to a row's
// log line.
var laneRecoveryDetailForTree = func(ClientSendRecoveryStatsSnapshot) string { return "" }

// ---- a single reliable lane between two real clients, with a stall ----

type laneRecoveryLink struct {
	sender     *Client
	receiver   *Client
	receiverId Id
	received   chan int
	// deliveries records when each frame reached the receiver, so a row can
	// ask what was delivered during a stall rather than only in total.
	deliveryLock  sync.Mutex
	deliveryTimes []time.Time
	start         time.Time
	// relayInversions counts frames the relay delivered ahead of a frame it
	// took earlier: a reliable lane must never do this, and the rows'
	// verdicts rest on it (diagnostic).
	relayInversions atomic.Uint64
	// Successful data handoffs prove the optional direct lane was exercised.
	directDelivered atomic.Uint64
}

// newLaneRecoveryLink connects a sender to a receiver over one reliable
// route in each direction, with a forwarder between them so the test owns
// the lane: one frame per serialization, a fixed latency, and one stretch
// where the lane carries nothing, which is the in-flight stall the
// campaign's gap export measures.
func newLaneRecoveryLink(
	t testing.TB,
	latency time.Duration,
	serialization time.Duration,
	stallAfter time.Duration,
	stallFor time.Duration,
	queueFrames int,
	stepAfter time.Duration,
	stepSerialization time.Duration,
	directFlightMessageLimit int,
	configure func(*SendBufferSettings),
) *laneRecoveryLink {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	newSettings := func() *ClientSettings {
		settings := DefaultClientSettings()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.SendBufferSettings.AckTimeout = 120 * time.Second
		settings.SendBufferSettings.IdleTimeout = 120 * time.Second
		settings.ReceiveBufferSettings.GapTimeout = 120 * time.Second
		settings.ReceiveBufferSettings.IdleTimeout = 120 * time.Second
		// There is no platform behind this link, so the client key a client
		// publishes to the control destination at start would sit
		// unacknowledged for the whole run and be rewritten on the cold
		// cadence, one write at 2, 6, 14 and 22 s on either arm. That is the
		// control sequence's, not the transfer's, and it would count in
		// every row. Nothing here reads the key, so it is never published:
		// a publication parked until ctx is canceled can run before that
		// cancel reaches the client, and write its ClientKey Pack into the
		// link as it closes.
		settings.SkipClientKeyPublication = true
		if configure != nil {
			configure(settings.SendBufferSettings)
		}
		return settings
	}
	link := &laneRecoveryLink{receiverId: NewId(), received: make(chan int, 8192)}
	senderId := NewId()
	link.sender = NewClient(ctx, senderId, NewNoContractClientOob(), newSettings())
	link.receiver = NewClient(ctx, link.receiverId, NewNoContractClientOob(), newSettings())
	link.sender.ContractManager().AddNoContractPeer(link.receiverId)
	link.receiver.ContractManager().AddNoContractPeer(senderId)

	senderOut := make(Route, queueFrames)
	receiverIn := make(Route, 256)
	receiverOut := make(Route, 256)
	senderIn := make(Route, 256)
	link.sender.RouteManager().UpdateTransport(
		NewSendGatewayTransportWithType(TransportTypeH1), []Route{senderOut})
	link.sender.RouteManager().UpdateTransport(
		NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{senderIn})
	link.receiver.RouteManager().UpdateTransport(
		NewSendGatewayTransportWithType(TransportTypeH1), []Route{receiverOut})
	link.receiver.RouteManager().UpdateTransport(
		NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{receiverIn})
	// an optional direct lane beside the relay, so a row can ask what a
	// healthy unreliable carrier delivers while the relay is stalled
	var directOut, directIn Route
	if 0 < directFlightMessageLimit {
		directOut = make(Route, 64)
		directIn = make(Route, 256)
		properties := TransferCarrierProperties{Unreliable: true}
		properties.unreliableFlightMessageLimit = directFlightMessageLimit
		link.sender.RouteManager().UpdateTransportWithProperties(
			NewSendGatewayTransportWithType(TransportTypeP2p),
			[]Route{directOut},
			properties,
		)
		link.receiver.RouteManager().UpdateTransportWithProperties(
			NewReceiveGatewayTransportWithType(TransportTypeP2p),
			[]Route{directIn},
			properties.WithAuthenticatedSource(senderId),
		)
	}
	link.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		now := time.Now()
		link.deliveryLock.Lock()
		for range frames {
			link.deliveryTimes = append(link.deliveryTimes, now)
		}
		link.deliveryLock.Unlock()
		select {
		case link.received <- len(frames):
		default:
		}
	})

	start := time.Now()
	link.start = start
	var forwarders sync.WaitGroup
	forward := func(from Route, to Route, paced bool) {
		lastDelivered := uint64(0)
		settings := flightGateTestLaneSettings{
			latency: latency,
			deliver: func(b []byte, ticket uint64) {
				if ticket < lastDelivered {
					if paced {
						link.relayInversions.Add(1)
					}
				} else {
					lastDelivered = ticket
				}
				directData := from == directOut && decodeFlightGatePackIsData(b)
				select {
				case <-ctx.Done():
					MessagePoolReturn(b)
				case to <- b:
					if directData {
						link.directDelivered.Add(1)
					}
				}
			},
		}
		if paced {
			settings.serialization = func() time.Duration {
				pace := serialization
				if 0 < stepSerialization && stepAfter <= time.Since(start) {
					pace = stepSerialization
				}
				if 0 < stallFor {
					since := time.Since(start)
					if stallAfter <= since && since < stallAfter+stallFor {
						pace += stallAfter + stallFor - since
					}
				}
				return pace
			}
		}
		forwardFlightGateTestLane(ctx, &forwarders, from, settings)
	}
	forward(senderOut, receiverIn, true)
	forward(receiverOut, senderIn, false)
	if directOut != nil {
		forward(directOut, directIn, false)
	}

	t.Cleanup(func() {
		cancel()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		if err := link.sender.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close lane-recovery sender: %v", err)
		}
		if err := link.receiver.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close lane-recovery receiver: %v", err)
		}
		forwarders.Wait()
		if inversions := link.relayInversions.Load(); inversions != 0 {
			t.Errorf("reliable lane reordered %d frames", inversions)
		}
		for _, route := range []Route{senderOut, receiverIn, receiverOut, senderIn, directOut, directIn} {
			if route == nil {
				continue
			}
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
	return link
}

// ---- hand-built scoreboards, for the rows about the gap rule ----

// laneRecoveryScoreboard is a send sequence with itemCount items on a
// limited mixed-lane policy, built from the helper that predates this
// program.
func laneRecoveryScoreboard(
	t testing.TB,
	itemCount int,
	configure func(*SendBufferSettings),
) (*SendSequence, []*sendItem, time.Time) {
	t.Helper()
	sendTime := time.Unix(1_700_000_000, 0)
	sequence, items := newSelectiveAckRecoveryTestSequence(itemCount, sendTime)
	sequence.client = &Client{}
	if configure != nil {
		configure(sequence.sendBufferSettings)
	}
	sequence.flightController = newSendFlightController(sequence.sendBufferSettings)
	sequence.flightController.applyPolicy(transferFlightPolicySnapshot{
		generation:             1,
		limited:                true,
		reliableRouteAvailable: true,
	})
	sequence.rttWindow.CloseSendTime(uint64(time.Now().Add(-300 * time.Millisecond).UnixMilli()))
	return sequence, items, sendTime
}

// Row 4. A single reliable lane, one endpoint drop, three later
// acknowledgements from that same lane: recovered in one gap round. Every
// tree holds this, and it is the row that proves the others are not
// suppressing real recovery.
func TestLaneRecoveryRow4EndpointDropIsRecovered(t *testing.T) {
	for _, arm := range laneRecoveryArms() {
		sequence, items, sendTime := laneRecoveryScoreboard(t, 8, arm.configure)
		relay := make(Route, 4)
		hole := items[0]
		hole.reliableCarrierObserved = true
		hole.carrierRoute = relay
		for index := 1; index < len(items); index += 1 {
			items[index].selectiveAcked = true
			items[index].carrierRoute = relay
		}
		// the lane's own acknowledgement history, where the tree keeps one
		laneRecoveryRecordAcks(sequence, items[1:])
		sequence.scheduleSelectiveAckRecovery(sendTime.Add(10 * time.Second))
		if !hole.selectiveGapRecovered {
			t.Errorf("%s: row 4: an endpoint drop with three later same-lane acknowledgements was "+
				"not recovered", arm.name)
		}
	}
}

// Row 6. The same mixed route, but the three later acknowledgements are the
// relay's own: that is an endpoint drop on the relay and it is written in
// that round. Every tree holds it.
func TestLaneRecoveryRow6RelayItemProvenByRelayAcks(t *testing.T) {
	for _, arm := range laneRecoveryArms() {
		sequence, items, sendTime := laneRecoveryScoreboard(t, 8, arm.configure)
		relay := make(Route, 4)
		hole := items[0]
		hole.reliableCarrierObserved = true
		hole.carrierRoute = relay
		for index := 1; index < len(items); index += 1 {
			items[index].selectiveAcked = true
			items[index].carrierRoute = relay
		}
		laneRecoveryRecordAcks(sequence, items[1:])
		sequence.scheduleSelectiveAckRecovery(sendTime.Add(10 * time.Second))
		if !hole.selectiveGapRecovered {
			t.Errorf("%s: row 6: a relay item proven by three later relay acknowledgements was "+
				"not written", arm.name)
		}
	}
}

// Row 7. A relay endpoint drop with direct-lane acknowledgements only and no
// later relay item. The bound is that it is scheduled no later than merged's
// own timer would fire, which is its send time plus the scaled round trip.
func TestLaneRecoveryRow7RelayTailDropIsRecoveredNoLaterThanMerged(t *testing.T) {
	for _, arm := range laneRecoveryArms() {
		sequence, items, sendTime := laneRecoveryScoreboard(t, 8, arm.configure)
		relay := make(Route, 4)
		direct := make(Route, 4)
		// the relay carried only the hole, and it is the newest thing the
		// relay carried; everything later took the direct lane, so no later
		// relay acknowledgement will ever prove it
		hole := items[0]
		hole.reliableCarrierObserved = true
		hole.carrierRoute = relay
		for index := 1; index < len(items); index += 1 {
			items[index].selectiveAcked = true
			items[index].carrierRoute = direct
		}
		laneRecoveryRecordAcks(sequence, items[1:])

		// neither tree can act before F11b's grace expires, which is the
		// item's send time plus the scaled round trip
		mergedWouldFire := sendTime.Add(sequence.rttWindow.ScaledRtt())
		sequence.scheduleSelectiveAckRecovery(sendTime.Add(time.Millisecond))
		early := hole.selectiveGapRecovered || hole.ackTailProbeCount != 0
		earlyAt := hole.resendTime
		if !early {
			// past the grace, where every tree acts
			sequence.scheduleSelectiveAckRecovery(mergedWouldFire)
		}
		recovered := hole.selectiveGapRecovered || hole.ackTailProbeCount != 0
		scheduled := hole.resendTime
		if early {
			scheduled = earlyAt
		}
		t.Logf("%s: row 7: relay tail drop scheduled %s after its send (merged's timer at %s), "+
			"acted before the grace=%v, recovered=%v",
			arm.name, scheduled.Sub(sendTime).Truncate(time.Millisecond),
			mergedWouldFire.Sub(sendTime).Truncate(time.Millisecond), early, recovered)
		if !recovered {
			t.Errorf("%s: row 7: a relay tail drop with three later acknowledgements was not "+
				"scheduled for recovery at all", arm.name)
			continue
		}
		if mergedWouldFire.Before(scheduled) {
			t.Errorf(
				"%s: row 7: the tail drop is scheduled %s after its send, later than merged's own "+
					"timer at %s",
				arm.name, scheduled.Sub(sendTime), mergedWouldFire.Sub(sendTime),
			)
		}
	}
}

// The probe round trip never exceeds the scaled round trip, in every state
// of the window.
func TestLaneRecoveryProbeRttNeverExceedsTheScaledRtt(t *testing.T) {
	settings := DefaultSendBufferSettings()
	for _, samples := range [][]time.Duration{
		{},
		{400 * time.Millisecond},
		{50 * time.Millisecond, 3 * time.Second},
		{3 * time.Second, 50 * time.Millisecond},
		{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond},
	} {
		window := NewRttWindow(
			NewNoopLogger(), settings.RttWindowSize, settings.RttWindowTimeout,
			settings.RttScale, settings.MinResendInterval,
			settings.RttMinResendInterval, settings.MaxResendInterval,
		)
		now := time.Now()
		for index, sample := range samples {
			at := now.Add(time.Duration(index) * time.Millisecond)
			window.closeSendTime(uint64(at.Add(-sample).UnixMilli()), at)
		}
		probe := window.ProbeRtt()
		scaled := window.ScaledRtt()
		if scaled < probe {
			t.Errorf("with samples %v the probe round trip is %s, past the scaled round trip %s",
				samples, probe, scaled)
		}
	}
}

// Row 3 is the timer's, measured on a real link: a lane that is draining must
// not be rewritten, however deep its queue.
func TestLaneRecoveryRow3DrainingLaneIsNotRewritten(t *testing.T) {
	if testing.Short() {
		t.Skip("lane recovery contract, live link")
	}
	const messageCount = 1200
	for _, arm := range laneRecoveryArms() {
		link := newLaneRecoveryLink(
			t, 20*time.Millisecond, 12*time.Millisecond, 0, 0, 64, 0, 0, 0, arm.configure)
		stats := laneRecoverySend(t, link, messageCount)
		t.Logf("%s: row 3: draining lane wrote %d whole-window retransmits, %d gap recoveries",
			arm.name, stats.TimeoutResendWriteCount, stats.SelectiveGapWriteCount)
		// a lane whose acknowledgement is still advancing must not be
		// rewritten at all beyond the tail's own timeout, which is §15.1
		const bound = 10
		if bound < int(stats.TimeoutResendWriteCount) {
			t.Errorf(
				"%s: row 3: a lane that is draining was rewritten %d times over %d messages, "+
					"want at most %d; a retransmit while the acknowledgement is still advancing "+
					"is a duplicate",
				arm.name, stats.TimeoutResendWriteCount, messageCount, bound,
			)
		}
	}
}

// laneRecoverySend offers messageCount messages and waits for them.
func laneRecoverySend(
	t testing.TB,
	link *laneRecoveryLink,
	messageCount int,
) ClientSendRecoveryStatsSnapshot {
	t.Helper()
	return laneRecoverySendWithBarrier(t, link, messageCount, nil)
}

// An optional after-offer barrier lets a row await its actual initial write,
// fixing Pack boundaries without changing the other rows' offered workload.
func laneRecoverySendWithBarrier(
	t testing.TB,
	link *laneRecoveryLink,
	messageCount int,
	afterOffer func(),
) ClientSendRecoveryStatsSnapshot {
	t.Helper()
	content := ""
	for len(content) < 900 {
		content += "lane-recovery-"
	}
	for index := range messageCount {
		frame, err := ToFrame(&protocol.SimpleMessage{
			Content: fmt.Sprintf("%s%d", content, index),
		}, DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		if !link.sender.SendWithTimeout(frame, link.receiverId, nil, 60*time.Second) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatal("the sender refused a message")
		}
		if afterOffer != nil {
			afterOffer()
		}
	}
	delivered := 0
	deadline := time.After(180 * time.Second)
	for delivered < messageCount {
		select {
		case count := <-link.received:
			delivered += count
		case <-deadline:
			t.Fatalf("only %d of %d messages were delivered", delivered, messageCount)
		}
	}
	time.Sleep(300 * time.Millisecond)
	return link.sender.SendRecoveryStats()
}

// Row 13, attribution (FLIGHTGATEFIX §32.6). An acknowledgement is credited
// to the lane that delivered it, and the sender only knows that lane when
// the item was written to one lane only. A direct-lane item resent through
// the relay while the direct flight was full is acknowledged by whichever
// copy arrived, usually the direct one; credited to the relay it would prove
// every relay item below it dropped. So an item written to more than one lane
// proves nothing about either, while an item on one lane still proves.
func TestLaneRecoveryRow13AnItemOnTwoLanesProvesNothingAboutEither(t *testing.T) {
	sequence, items, _ := laneRecoveryScoreboard(t, 8, nil)
	relay := make(Route, 4)
	direct := make(Route, 4)
	hole := items[0]
	hole.reliableCarrierObserved = true
	hole.carrierRoute = relay
	hole.sequenceNumber = 1
	// three later items that went direct first, then through the relay
	// when their timers fired with the direct flight full, and were then
	// acknowledged: by the direct copy, but the sender cannot know that
	for index := 1; index < 4; index += 1 {
		item := items[index]
		item.sequenceNumber = uint64(10 + index)
		item.unreliableCarrierObserved = true
		sequence.observeCarrierWrite(item, transferWriteDisposition{route: direct, unreliable: true})
		sequence.observeCarrierWrite(item, transferWriteDisposition{route: relay, reliable: true})
		if !item.carrierChanged {
			t.Fatal("a second lane did not mark the item")
		}
		item.selectiveAcked = true
		sequence.observeLaneAck(item, time.Now())
	}
	// the relay's slot exists from the writes; what it must not hold is
	// an acknowledgement
	if highest, _ := sequence.laneHighestAcked(relay); 0 < highest || sequence.laneAcknowledgedPast(hole) {
		t.Errorf("the relay was credited with acknowledging %d by items that were on two lanes; "+
			"it must be credited with nothing", highest)
	}
	// the control: the same three items on the relay alone do prove it
	for index := 1; index < 4; index += 1 {
		item := items[index]
		item.carrierChanged = false
		item.unreliableCarrierObserved = false
		sequence.observeLaneAck(item, time.Now())
	}
	if !sequence.laneAcknowledgedPast(hole) {
		t.Error("three later relay-only acknowledgements did not prove the relay hole")
	}
}

// Row 10 stalls a lossless relay beside a healthy direct lane. Control
// actual initial writes and virtual time: queued offers can still coalesce,
// and an uncontrolled wall-clock slice counts arbitrary pre-stall transit.
// Whole-window rewrites can sometimes heal a few positions over the direct
// lane; report that separately instead of claiming it can never happen.
func TestLaneRecoveryRow10StallHealingAndWritesIntoTheStalledLane(t *testing.T) {
	if testing.Short() {
		t.Skip("lane recovery contract, live link")
	}
	const (
		messageCount = 2500
		stallAfter   = 1500 * time.Millisecond
		// Exceed the baseline's measured 3.15 s resend interval. With
		// immediate gap evidence, the old 2.75 s stall ended before it fired.
		stallFor = 5 * time.Second
		latency  = 100 * time.Millisecond
	)
	assertMessagePoolOwnership(t)
	// Wait for each actual initial write, not just admission quiescence. Give
	// successive writes distinct virtual instants so equal initial deadlines
	// do not let the resend heap's tie order choose the recovery stimulus.
	for _, flight := range []int{4, 32} {
		for _, arm := range laneRecoveryArms() {
			synctest.Test(t, func(t *testing.T) {
				initialWrites := make(chan uint64, 1)
				configure := func(settings *SendBufferSettings) {
					if arm.configure != nil {
						arm.configure(settings)
					}
					settings.afterInitialWriteQueuedForTest = func(_ sendSequenceId, position uint64) {
						initialWrites <- position
					}
				}
				link := newLaneRecoveryLink(
					t, latency, 2*time.Millisecond,
					stallAfter, stallFor, 2048, 0, 0, flight, configure)
				nextPosition := uint64(0)
				stats := laneRecoverySendWithBarrier(t, link, messageCount, func() {
					select {
					case position := <-initialWrites:
						if position != nextPosition {
							t.Fatalf("initial write position %d, want %d", position, nextPosition)
						}
					case <-time.After(60 * time.Second):
						t.Fatalf("initial position %d was not written", nextPosition)
					}
					nextPosition += 1
					time.Sleep(time.Nanosecond)
					synctest.Wait()
				})
				if stats.InitialWriteCount != messageCount || stats.InitialFrameCount != messageCount {
					t.Fatalf("initial stimulus: %d Packs for %d frames, want %d of each",
						stats.InitialWriteCount, stats.InitialFrameCount, messageCount)
				}
				link.deliveryLock.Lock()
				times := append([]time.Time(nil), link.deliveryTimes...)
				link.deliveryLock.Unlock()
				during := 0
				afterTransit := 0
				for _, at := range times {
					if since := at.Sub(link.start); stallAfter <= since &&
						since < stallAfter+stallFor {
						during += 1
						if stallAfter+latency < since {
							afterTransit += 1
						}
					}
				}
				t.Logf("%s: row 10 at flight %d: delivered %d frames during the stall (%d after transit drained), direct carried %d overall, wrote %d%s, relay inversions %d",
					arm.name, flight, during, afterTransit, link.directDelivered.Load(), stats.TimeoutResendWriteCount,
					laneRecoveryDetailForTree(stats), link.relayInversions.Load())
				if link.directDelivered.Load() == 0 {
					t.Errorf("%s: flight %d did not exercise the direct lane", arm.name, flight)
				}
				if len(times) != messageCount || !times[len(times)-1].After(link.start.Add(stallAfter+stallFor)) {
					t.Errorf("%s: flight %d did not deliver all %d frames across the stall", arm.name, flight, messageCount)
				}
				if stats.TimeoutResendWriteCount == 0 {
					t.Errorf("%s: flight %d did not exercise the baseline rewrite", arm.name, flight)
				}
			})
		}
	}
}

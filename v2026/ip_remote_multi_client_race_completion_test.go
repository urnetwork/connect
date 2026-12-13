package connect

import (
	"context"
	"errors"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The goroutines whose stack is inside a race completion.
func raceCompletionGoroutines() int {
	buf := make([]byte, 1024*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	goroutines := 0
	for _, goroutine := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(goroutine, "(*RemoteUserNatMultiClient).scheduleCompleteRace") {
			goroutines += 1
		}
	}
	return goroutines
}

// A parent that resolves flows by path, as the race completion does.
func newRaceCompletionTestParent(ctx context.Context) *RemoteUserNatMultiClient {
	return &RemoteUserNatMultiClient{
		ctx:                ctx,
		settings:           DefaultMultiClientSettings(),
		log:                NewNoopLogger(),
		ip4PathUpdates:     map[Ip4Path]*multiClientChannelUpdate{},
		ip6PathUpdates:     map[Ip6Path]*multiClientChannelUpdate{},
		clientUpdates:      map[*multiClientChannel]map[*multiClientChannelUpdate]bool{},
		reliabilityMetrics: newReliabilityMetrics(),
	}
}

// A flow racing two candidates, neither of which has answered.
func startRaceCompletionTestRace(ctx context.Context, parent *RemoteUserNatMultiClient, sourcePort int) (*multiClientChannelUpdate, *multiClientChannelUpdateRace) {
	ipPath := &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.ParseIP("192.0.2.10"),
		SourcePort:      sourcePort,
		DestinationIp:   net.ParseIP("198.51.100.1"),
		DestinationPort: 443,
	}
	update := newMultiClientChannelUpdate(ctx, ipPath)
	func() {
		parent.stateLock.Lock()
		defer parent.stateLock.Unlock()
		parent.ip4PathUpdates[update.ipPath.ToIp4Path()] = update
	}()
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	update.initRaceWithLock()
	for range 2 {
		update.race.clientStates[stallTestChannel()] = &multiClientChannelRaceClientState{sendTime: time.Now()}
	}
	return update, update.race
}

// Whether the race's completion has judged it: with no answer to choose, it
// marks the response window elapsed.
func raceCompletionTestCompleted(update *multiClientChannelUpdate, race *multiClientChannelUpdateRace) bool {
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	return race.responseWindowElapsed
}

// A flow racing exits waits out its response window on a timer, not on a
// goroutine parked for the window. The completion still runs when the window
// ends, at once when enough candidates answered early, and never for a race
// that ended first.
func TestRaceCompletionParksNoGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		parent := newRaceCompletionTestParent(ctx)
		window := parent.settings.MultiRaceSetOnResponseTimeout

		before := raceCompletionGoroutines()
		raceCount := 8
		updates := []*multiClientChannelUpdate{}
		races := []*multiClientChannelUpdateRace{}
		for i := range raceCount {
			update, race := startRaceCompletionTestRace(ctx, parent, 40000+i)
			parent.scheduleCompleteRace(update.ipPath, race)
			updates = append(updates, update)
			races = append(races, race)
		}
		synctest.Wait()
		if n := raceCompletionGoroutines() - before; 0 < n {
			t.Fatalf("%d racing flows parked %d goroutines for their completion, want none", raceCount, n)
		}

		// enough candidates answered: the first race completes at once
		races[0].completeEarly()
		synctest.Wait()
		if !raceCompletionTestCompleted(updates[0], races[0]) {
			t.Fatal("an early completion did not complete its race at once")
		}
		// the second race ends before its window does
		func() {
			updates[1].stateLock.Lock()
			defer updates[1].stateLock.Unlock()
			updates[1].clearRaceWithLock()
		}()

		time.Sleep(window - time.Nanosecond)
		synctest.Wait()
		for i := 2; i < raceCount; i += 1 {
			if raceCompletionTestCompleted(updates[i], races[i]) {
				t.Fatalf("race %d completed before its %s response window", i, window)
			}
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		for i := 2; i < raceCount; i += 1 {
			if !raceCompletionTestCompleted(updates[i], races[i]) {
				t.Fatalf("race %d did not complete when its %s response window ended", i, window)
			}
		}
		if raceCompletionTestCompleted(updates[1], races[1]) {
			t.Fatal("a race that ended first was completed")
		}
		if n := raceCompletionGoroutines() - before; 0 < n {
			t.Fatalf("%d goroutines remain in race completion after every window ended", n)
		}
	})
}

// An early completion asked before the race's first send returned, which is
// when the window starts, completes the race as soon as it is scheduled.
func TestRaceCompletionHonorsAnEarlyCompletionBeforeScheduling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		parent := newRaceCompletionTestParent(ctx)
		update, race := startRaceCompletionTestRace(ctx, parent, 40000)
		race.completeEarly()
		parent.scheduleCompleteRace(update.ipPath, race)
		synctest.Wait()
		if !raceCompletionTestCompleted(update, race) {
			t.Fatal("an early completion asked before scheduling was lost")
		}
	})
}

// Use the production constructor so the test also exercises shutdown wiring.
func newRaceCustodyTestParent(ctx context.Context, receive ReceivePacketFunction) *RemoteUserNatMultiClient {
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	settings.HeartbeatInterval = 0
	settings.ProviderProbe = false
	settings.IpAssocSettings = nil
	settings.SchedulerPauseTolerance = 0
	return NewRemoteUserNatMultiClient(ctx, &testingEmptyMultiClientGenerator{}, receive, protocol.ProvideMode_Network, settings)
}

// Close must cancel without waiting for the owner; a canceled waiter must
// leave custody for a later join. Check the actual roots, not pool totals.
func assertRaceCustodyJoins(t *testing.T, parent *RemoteUserNatMultiClient, release chan struct{}, packets ...[]byte) {
	t.Helper()
	parent.Close()
	closedBeforeRelease := parent.ctx.Err() != nil
	waitCtx, cancelWait := context.WithCancel(context.Background())
	cancelWait()
	firstErr := parent.CloseAndWait(waitCtx)
	pooledBeforeRelease := true
	for _, packet := range packets {
		pooled, _ := MessagePoolCheck(packet)
		pooledBeforeRelease = pooledBeforeRelease && pooled
	}
	joined := make(chan error, 1)
	go func() { joined <- parent.CloseAndWait(context.Background()) }()
	synctest.Wait()
	var joinErr error
	joinedBeforeRelease := false
	select {
	case joinErr = <-joined:
		joinedBeforeRelease = true
	default:
	}

	close(release)
	synctest.Wait()
	if !joinedBeforeRelease {
		joinErr = <-joined
	}
	pooledAfterRelease := false
	for _, packet := range packets {
		pooled, _ := MessagePoolCheck(packet)
		pooledAfterRelease = pooledAfterRelease || pooled
	}
	if !closedBeforeRelease || !pooledBeforeRelease || pooledAfterRelease || joinErr != nil {
		t.Fatalf("broken receive-custody fixture: canceled=%t pooled=%t->%t join=%v",
			closedBeforeRelease, pooledBeforeRelease, pooledAfterRelease, joinErr)
	}
	if joinedBeforeRelease {
		t.Fatal("CloseAndWait returned with a pooled race reply still owned")
	}
	if !errors.Is(firstErr, context.Canceled) {
		t.Fatalf("first waiter did not report cancellation: %v", firstErr)
	}
}

// The race winner has detached its packet from the flow's ledger even though
// no application callback has started. Closing the flow cannot release it.
func TestMultiClientCloseJoinsExactRaceReplyCustody(t *testing.T) {
	// Keep the process-owned pool sampler outside the fake-time bubble.
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		parent := newRaceCustodyTestParent(t.Context(), nil)
		defer parent.Close()
		update, race := startRaceCompletionTestRace(parent.ctx, parent, 40000)
		packet := MessagePoolGet(1500)
		if MessagePoolPacketRootByteCount(packet) != 2048 {
			MessagePoolReturn(packet)
			t.Fatal("fixture packet did not use the 2048-byte class")
		}
		clear(race.clientStates)
		client := stallTestChannel()
		client.ctx = parent.ctx
		race.clientStates[client] = &multiClientChannelRaceClientState{
			sendTime:    time.Now(),
			receiveTime: time.Now().Add(time.Millisecond),
			packets: []*receivePacket{{
				IpPath: update.ipPath, Packet: packet, Pooled: true, generation: update,
			}},
		}

		detached, release := make(chan struct{}), make(chan struct{})
		parent.beforeServiceRefreshBindForTest = func(*multiClientChannelUpdate, *multiClientChannel) {
			close(detached)
			<-release
		}
		parent.scheduleCompleteRace(update.ipPath, race)
		race.completeEarly()
		<-detached
		assertRaceCustodyJoins(t, parent, release, packet)
	})
}

// The same shutdown boundary includes the adjacent handoff: one winner is
// already borrowed by the app and another is still owned by the worker queue.
func TestMultiClientCloseJoinsQueuedRaceReplyCustody(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		parent := newRaceCustodyTestParent(t.Context(), func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {
			close(entered)
			<-release
		})
		defer parent.Close()
		first, second := MessagePoolGet(1500), MessagePoolGet(1500)
		parent.deliverRaceCommitPackets(nil, nil, []*receivePacket{{Packet: first}, {Packet: second}})
		<-entered
		assertRaceCustodyJoins(t, parent, release, first, second)
	})
}

// Leaves a real pooled receive copy in a flow's undecided race.
func bufferMultiClientCloseRaceReply(t *testing.T, parent *RemoteUserNatMultiClient) (*multiClientChannelUpdate, []byte) {
	t.Helper()
	update, race := startRaceCompletionTestRace(parent.ctx, parent, 40000)
	var client *multiClientChannel
	for candidate := range race.clientStates {
		client = candidate
		break
	}
	client.ctx = parent.ctx
	parent.clientReceivePacketResolve(client, TransferPath{}, protocol.ProvideMode_Network,
		update.ipPath, make([]byte, 1500), tcpControlObservation{})
	packets := race.clientStates[client].packets
	if len(packets) != 1 || !packets[0].Pooled || MessagePoolPacketRootByteCount(packets[0].Packet) != 2048 {
		parent.Close()
		t.Fatal("the receive did not leave one pooled reply held by the race")
	}
	return update, packets[0].Packet
}

// An ordinary close can own a detached flow that a concurrent waiter cannot
// see in the routing maps. The flow still owns the reply held by its race.
func TestMultiClientCloseJoinsBufferedRaceReplyDuringConcurrentClose(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		parent := newRaceCustodyTestParent(t.Context(), nil)
		update, packet := bufferMultiClientCloseRaceReply(t, parent)
		detached, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		cancel := update.cancel
		update.cancel = func() {
			cancel()
			close(detached)
			<-release
		}
		go func() {
			defer close(closed)
			parent.Close()
		}()
		<-detached
		defer func() { <-closed }()
		assertRaceCustodyJoins(t, parent, release, packet)
	})
}

// A pending SYN offer retains both generations in its reservation after Close
// removes routing ownership. Another Close must leave the detached drain to
// its current owner so a canceled waiter can stop waiting.
func TestMultiClientCloseJoinsPendingAffinityTransitionWithContext(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		parent := newRaceCustodyTestParent(t.Context(), nil)
		defer parent.Close()
		old, client := affinityTimeTestDonor(t, parent, 4)
		client.stateLock.Lock()
		client.healthy = false
		client.stateLock.Unlock()

		reserved := make(chan *multiClientAffinityTransition, 1)
		releaseOffer, offered := make(chan struct{}), make(chan bool, 1)
		parent.beforePacketGroupGateForTest = func(_ *multiClientChannelUpdate, _ *multiClientChannel, group *parsedPacketGroup) {
			reserved <- group.affinityTransition.Load()
			<-releaseOffer
		}
		go func() {
			packet := reraceTcpPacket(old.ipPath, tcpFlagSyn, old.ipPath.SequenceNumber+1, 0, nil)
			offered <- parent.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0)
		}()
		defer func() {
			close(releaseOffer)
			if <-offered {
				t.Error("retired SYN offer was admitted")
			}
			parent.stateLock.Lock()
			defer parent.stateLock.Unlock()
			if parent.affinityTransitions[old] != nil {
				t.Error("the refused SYN offer retained its reservation after returning")
			}
		}()
		synctest.Wait()
		var transition *multiClientAffinityTransition
		select {
		case transition = <-reserved:
		default:
		}
		if transition == nil || transition.previous != old || transition.admitted.Load() {
			t.Fatal("the SYN offer did not hold an uncommitted renewal reservation")
		}

		detached, releaseDrain, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var closeCalls atomic.Int32
		cancel := old.cancel
		old.cancel = func() {
			cancel()
			if closeCalls.Add(1) == 1 {
				close(detached)
			}
			<-releaseDrain
		}
		go func() {
			defer close(closed)
			parent.Close()
		}()
		<-detached
		waitCtx, cancelWait := context.WithCancel(t.Context())
		cancelWait()
		joined := make(chan error, 1)
		go func() { joined <- parent.CloseAndWait(waitCtx) }()
		synctest.Wait()
		callsWhileDraining := closeCalls.Load()
		reservationKept := func() bool {
			parent.stateLock.Lock()
			defer parent.stateLock.Unlock()
			return parent.affinityTransitions[old] == transition && parent.affinityUpdateWithLock(old.ipPath) == nil
		}()
		var err error
		returned := false
		select {
		case err = <-joined:
			returned = true
		default:
		}
		close(releaseDrain)
		<-closed
		if !returned {
			err = <-joined
		}
		if !returned || !errors.Is(err, context.Canceled) || callsWhileDraining != 1 {
			t.Errorf("canceled waiter reentered the drain: returned before release=%t close calls=%d err=%v", returned, callsWhileDraining, err)
		}
		if !reservationKept {
			t.Error("shutdown removed the SYN offer's reservation or retained its old route")
		}
	})
}

// Runs an external owner's unsubscribe on the closing caller.
type closeRaceCustodyServerNameLookup struct {
	unsubscribe func()
}

// The fixture only exercises subscription ownership.
func (self *closeRaceCustodyServerNameLookup) ServerNames(string) []string {
	return nil
}

// The caller borrows the lookup and owns this unsubscribe.
func (self *closeRaceCustodyServerNameLookup) AddServerNamesLearnedCallback(ServerNamesLearnedFunction) func() {
	return self.unsubscribe
}

// The external unsubscribe can join the canceled client before it returns.
// The caller must retire its flow custody before invoking it.
func TestMultiClientCloseReleasesRaceReplyBeforeReentrantUnsubscribe(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		parent := newRaceCustodyTestParent(t.Context(), nil)
		_, packet := bufferMultiClientCloseRaceReply(t, parent)
		waitCtx, cancelWait := context.WithCancel(t.Context())
		defer cancelWait()
		entered, closed := make(chan struct{}), make(chan struct{})
		joined := make(chan error, 1)
		var pooledOnEntry bool
		parent.SetServerNameLookup(&closeRaceCustodyServerNameLookup{unsubscribe: func() {
			pooledOnEntry, _ = MessagePoolCheck(packet)
			close(entered)
			joined <- parent.CloseAndWait(waitCtx)
		}})
		go func() {
			defer close(closed)
			parent.Close()
		}()
		<-entered
		synctest.Wait()
		select {
		case err := <-joined:
			if err != nil {
				t.Errorf("join from unsubscribe failed: %v", err)
			}
		default:
			cancelWait()
			t.Errorf("unsubscribe could not join its client before returning: %v", <-joined)
		}
		<-closed
		if pooledOnEntry {
			t.Error("external cleanup started while the closing caller still owned a pooled race reply")
		}
	})
}

// Later close calls still detach lookup subscriptions and both receive
// handlers supplied after an earlier caller cleared those references.
func TestMultiClientRepeatedCloseDetachesLateOwnerReferences(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := newRaceCustodyTestParent(t.Context(), nil)
		entered, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		parent.SetServerNameLookup(&closeRaceCustodyServerNameLookup{unsubscribe: func() {
			close(entered)
			<-release
		}})
		go func() {
			defer close(closed)
			parent.Close()
		}()
		<-entered

		attachAndClose := func(when string) {
			lookup := &closeDetachesServerNameLookup{}
			parent.SetServerNameLookup(lookup)
			parent.SetReceivePacketCallback(func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {})
			parent.SetReceivePacketsCallback(func(TransferPath, protocol.ProvideMode, *IpPath, [][]byte) {})
			parent.Close()
			if !lookup.unsubscribed.Load() || parent.config.Load().serverNameLookup != nil ||
				parent.receivePacketCallback.Load() != nil || parent.receivePacketsCallback.Load() != nil {
				t.Errorf("repeated close retained owner references attached %s", when)
			}
		}
		attachAndClose("during the first close")
		close(release)
		<-closed
		attachAndClose("after the first close")
	})
}

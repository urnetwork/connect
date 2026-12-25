// Memory-bound tests of the platform transports (hot spot 4 of the 2026-12-16
// phone storm profile: 8 transports, about 54 goroutines at idle, a carrier
// claim of 6.31 MiB of a 7-MiB budget). Real H1 PlatformTransports run in a
// synctest bubble against an in-memory platform: every dial is a fresh
// net.Pipe whose far end accepts the H1+ upgrade, so a network change re-dials
// without host sockets or real time. The tests drive a growing number of
// network changes and policy replacements and hold the carriers, the budget's
// claims and the transports' goroutines to bounds the settings fix:
//   - a kick, the host network change, re-dials inside the transport, so each
//     transport keeps one connection, one claim and its goroutines however
//     many kicks it takes;
//   - a window policy change replaces each window's transport make-before-break,
//     so a window has at most its current transport and one replacement, the
//     budget at most one handoff past its claims, and a replaced transport
//     releases its claim and its goroutines.
//
// Already covered elsewhere: the aggregate byte and carrier-slot ceiling
// (TestSharedPlatformTransportBudgetBlocksTheSeventeenthDeviceCarrier,
// TestPlatformTransportBudgetTransportCountThrottlesCandidates), a claim held
// until the H1 graph is joined (TestPlatformH1MemoryReservationSurvivesNativeCloseJoin),
// one serialized handoff (TestPlatformTransportBudgetExplicitH3HandoffsAreQueuedAndBounded,
// TestPlatformTransportBudgetHierarchySerializesDeviceHandoffsAtRoot), one
// replacement per window with fakes (TestApiWindowTransportMigrationIsMakeBeforeBreakAndDeduplicated),
// and the kick re-dials' dial ledger (TestKickBurstDialsWaitForTheDialLedger).
package connect

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// The frames of a platform transport's own goroutines: those running one of
// its methods or created by one, and its run goroutine.
var memoryBoundPlatformTransportFrames = []string{
	"connect.(*PlatformTransport).",
	"connect.NewPlatformTransportWithTargetMode.",
}

// An in-memory platform: each dial is a new pipe whose far end accepts the
// H1+ (or WebSocket) upgrade and reads until the carrier closes, answering
// each heartbeat. Safe for concurrent use.
type memoryBoundPlatformPeers struct {
	dialCount atomic.Int64
	// far ends still serving a carrier
	liveCount atomic.Int64
}

// A strategy's dial: a fresh carrier to a new far end.
func (self *memoryBoundPlatformPeers) dialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	client, peer := net.Pipe()
	self.dialCount.Add(1)
	self.liveCount.Add(1)
	go self.serve(peer)
	return client, nil
}

// One far end, until its carrier closes.
func (self *memoryBoundPlatformPeers) serve(peer net.Conn) {
	defer self.liveCount.Add(-1)
	defer peer.Close()
	reader := bufio.NewReader(peer)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	var peerConn H1MessageConn
	switch request.Header.Get("Upgrade") {
	case H1FramerProtocol:
		if _, err := fmt.Fprintf(peer, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", H1FramerProtocol); err != nil {
			return
		}
		framed, err := NewFramedMessageConn(&httpUpgradeConn{Conn: peer, reader: reader}, H1FramerProtocol, 65535, nil)
		if err != nil {
			return
		}
		peerConn = framed
	case "websocket":
		upgrader := websocket.Upgrader{}
		ws, err := upgrader.Upgrade(&h1LivenessHijackWriter{header: http.Header{}, conn: peer, reader: reader}, request, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(65535)
		peerConn = ws
	default:
		return
	}
	for {
		_, message, err := peerConn.ReadMessage()
		if err != nil {
			return
		}
		if len(message) == 0 {
			// an inbound heartbeat keeps the carrier's read deadline fresh
			if err := peerConn.WriteMessage(websocket.BinaryMessage, nil); err != nil {
				return
			}
		}
	}
}

// A one-dialer strategy whose every dial goes to peers.
func newMemoryBoundPlatformStrategy(ctx context.Context, peers *memoryBoundPlatformPeers) *ClientStrategy {
	strategySettings := DefaultClientStrategySettings()
	strategySettings.Log = NewNoopLogger()
	strategySettings.EnableNormal = true
	strategySettings.EnableResilient = false
	strategySettings.ParallelBlockSize = 1
	strategySettings.ExpandExtenderProfileCount = 0
	strategySettings.ExtenderConfigs = nil
	strategySettings.DnsTlds = nil
	strategySettings.InternalDohDomains = nil
	strategySettings.MinNextConnectDelay = 0
	strategySettings.MaxNextConnectDelay = 0
	strategySettings.ReconnectFastPathMaxDelay = 0
	strategySettings.DialContextSettings = &DialContextSettings{
		DialContext: peers.dialContext,
	}
	return NewClientStrategy(ctx, strategySettings)
}

// H1+ transport settings whose deadlines stay far beyond the fake time a test
// spends, so a carrier ends only when the test ends it.
func memoryBoundPlatformTransportSettings() *PlatformTransportSettings {
	settings := testingDefaultPlatformTransportSettings()
	settings.Log = NewNoopLogger()
	settings.EnableH1Plus = true
	settings.V2H1Auth = true
	settings.ReadTimeout = time.Hour
	settings.PingTimeout = 30 * time.Minute
	settings.ReconnectTimeout = time.Second
	settings.TransportBufferSize = 1
	return settings
}

// Advances fake time in small steps until ready, failing after a bound far
// past any re-dial pacing the settings allow.
func memoryBoundPlatformSettle(t *testing.T, phase string, ready func() bool) {
	t.Helper()
	for range 240 {
		synctest.Wait()
		if ready() {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s: the transports did not settle", phase)
}

// Kicks every transport over and over, as the host network changes do. Each
// kick closes the live carrier and re-dials it inside the same transport, so
// whatever the number of kicks, the transports hold one connection each,
// their claims stay exactly one H1 claim each with nothing pending, the old
// carriers' far ends are gone, and the transports' goroutines stay at the
// count they had at their first connection.
func TestMemoryBoundPlatformTransportKicksKeepOneCarrierAndItsClaim(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const transportCount = 3
		const kickCount = 24
		settings := memoryBoundPlatformTransportSettings()
		claimByteCount := settings.H1MemoryReservationByteCount()
		budget := NewPlatformTransportBudget(transportCount*claimByteCount, transportCount)
		connectionStats := &H1ConnectionStats{}
		peers := &memoryBoundPlatformPeers{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		transports := []*PlatformTransport{}
		strategies := []*ClientStrategy{}
		defer func() {
			for _, transport := range transports {
				if err := transport.CloseAndWait(context.Background()); err != nil {
					t.Error(err)
				}
			}
			for _, strategy := range strategies {
				strategy.Close()
			}
		}()
		for range transportCount {
			transportSettings := *settings
			transportSettings.PlatformTransportBudget = budget
			transportSettings.H1ConnectionStats = connectionStats
			strategy := newMemoryBoundPlatformStrategy(ctx, peers)
			strategies = append(strategies, strategy)
			transports = append(transports, NewPlatformTransportWithTargetMode(
				ctx,
				strategy,
				NewRouteManagerWithLogger(ctx, "memory-bound-kick", NewNoopLogger()),
				"ws://platform.example/endpoint",
				&ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId()},
				TransportModeH1,
				&transportSettings,
			))
		}

		connectionCount := func() int64 {
			snapshot := connectionStats.Snapshot()
			return snapshot.H1PlusConnectionCount + snapshot.WebSocketConnectionCount
		}
		settled := func(dialCount int64) func() bool {
			return func() bool {
				for _, transport := range transports {
					if !transport.IsConnected() {
						return false
					}
				}
				return dialCount <= peers.dialCount.Load() &&
					peers.liveCount.Load() == transportCount &&
					connectionCount() == transportCount
			}
		}
		memoryBoundPlatformSettle(t, "start", settled(transportCount))
		goroutineBound := memoryBoundBubbleGoroutines(memoryBoundPlatformTransportFrames...)
		if goroutineBound < transportCount {
			t.Fatalf("start: %d transport goroutines for %d transports; the frames no longer match", goroutineBound, transportCount)
		}

		check := func(phase string) {
			t.Helper()
			stats := budget.Stats()
			if stats.UsedTransportCount != transportCount ||
				stats.UsedByteCount != transportCount*claimByteCount ||
				stats.PendingH1Count != 0 || stats.PendingH1ByteCount != 0 ||
				stats.ReservedByteCount-stats.ReleasedByteCount != transportCount*claimByteCount {
				t.Fatalf("%s: budget %+v, want exactly %d claims of %d and nothing pending", phase, stats, transportCount, claimByteCount)
			}
			if count := connectionCount(); count != transportCount {
				t.Fatalf("%s: %d live H1 connections, want one per transport (%d)", phase, count, transportCount)
			}
			if live := peers.liveCount.Load(); live != transportCount {
				t.Fatalf("%s: %d carriers still open at the platform, want %d", phase, live, transportCount)
			}
			if count := memoryBoundBubbleGoroutines(memoryBoundPlatformTransportFrames...); goroutineBound < count {
				t.Fatalf("%s: %d transport goroutines, above the %d they had at their first connection", phase, count, goroutineBound)
			}
		}
		check("start")

		for kick := 1; kick <= kickCount; kick += 1 {
			dialCount := peers.dialCount.Load()
			for _, transport := range transports {
				transport.Kick()
			}
			phase := fmt.Sprintf("kick %d", kick)
			memoryBoundPlatformSettle(t, phase, settled(dialCount+transportCount))
			check(phase)
		}
		dialCount := peers.dialCount.Load()
		if dialCount < transportCount*(kickCount+1) {
			t.Fatalf("%d dials over %d kicks of %d transports; the kicks did not re-dial", dialCount, kickCount, transportCount)
		}
		t.Logf("%d kicks of %d transports: %d dials, one connection and one claim of %d each, at most %d transport goroutines",
			kickCount, transportCount, dialCount, claimByteCount, goroutineBound)
	})
}

// Changes the window transport policy in growing bursts, as a network change
// that moves the device between Wi-Fi and cellular policies does. Each change
// replaces every window's transport make-before-break, and a change racing a
// replacement schedules one follow-up, so however many changes a burst holds:
// a window never has more than its transport and one replacement, the budget
// never more than one handoff past its claims, and once the burst settles each
// window has one transport, the budget one claim per window, and every
// replaced transport has released its claim and its goroutines.
func TestMemoryBoundPlatformTransportPolicyChangesKeepOneReplacementPerWindow(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const windowCount = 2
		burstSizes := []int{1, 2, 4, 8, 16}
		settings := memoryBoundPlatformTransportSettings()
		claimByteCount := settings.H1MemoryReservationByteCount()
		budget := NewPlatformTransportBudget(windowCount*claimByteCount, windowCount)
		settings.PlatformTransportBudget = budget
		peers := &memoryBoundPlatformPeers{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newMemoryBoundPlatformStrategy(ctx, peers)
		defer strategy.Close()

		var stateLock sync.Mutex
		// every transport made, in order; one is live until its Done closes
		createdTransports := []*PlatformTransport{}
		maxLiveCount := 0
		maxUsedTransportCount := 0
		maxUsedByteCount := ByteCount(0)
		// the transports made and not yet done, read at the instant it is
		// called rather than by a watcher that could lag a close
		liveCountWithLock := func() int {
			count := 0
			for _, transport := range createdTransports {
				select {
				case <-transport.Done():
				default:
					count += 1
				}
			}
			return count
		}
		newTransport := func(client *Client, auth *ClientAuth, mode TransportMode, transportSettings *PlatformTransportSettings) apiWindowPlatformTransport {
			transport := NewPlatformTransportWithTargetMode(
				client.Ctx(),
				strategy,
				client.RouteManager(),
				"ws://platform.example/endpoint",
				auth,
				mode,
				transportSettings,
			)
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				createdTransports = append(createdTransports, transport)
				// the most live at once is reached at a creation
				maxLiveCount = max(maxLiveCount, liveCountWithLock())
			}()
			return transport
		}

		// samples the budget at each of its changes
		watchDone := make(chan struct{})
		watchEnded := make(chan struct{})
		go func() {
			defer close(watchEnded)
			for {
				notify := budget.CapacityNotify()
				stats := budget.Stats()
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					maxUsedTransportCount = max(maxUsedTransportCount, stats.UsedTransportCount)
					maxUsedByteCount = max(maxUsedByteCount, stats.UsedByteCount)
				}()
				select {
				case <-notify:
				case <-watchDone:
					return
				}
			}
		}()

		generator := &ApiMultiClientGenerator{
			settings:                   DefaultApiMultiClientGeneratorSettings(),
			platformTransportMode:      TransportModeH1,
			platformTransportPolicyVer: 1,
			transports:                 map[*Client]*apiWindowClientTransport{},
			newPlatformTransport:       newTransport,
		}
		clientSettings := DefaultClientSettings()
		clientSettings.Log = NewNoopLogger()
		clients := []*Client{}
		for range windowCount {
			client := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)
			clients = append(clients, client)
			auth := ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId()}
			generator.transports[client] = &apiWindowClientTransport{
				current:       newTransport(client, &auth, TransportModeH1, settings),
				settings:      settings,
				auth:          auth,
				policyVersion: 1,
			}
		}
		defer func() {
			if err := generator.CloseTransportCreationAndWait(context.Background()); err != nil {
				t.Error(err)
			}
			currents := []apiWindowPlatformTransport{}
			func() {
				generator.transportLock.Lock()
				defer generator.transportLock.Unlock()
				for _, state := range generator.transports {
					currents = append(currents, state.current)
				}
			}()
			for _, current := range currents {
				closeApiWindowPlatformTransportAndWait(current)
			}
			for _, client := range clients {
				client.Close()
			}
			close(watchDone)
			<-watchEnded
		}()

		settled := func() bool {
			_, _, policyVersion := generator.platformTransportPolicy()
			ready := func() bool {
				generator.transportLock.Lock()
				defer generator.transportLock.Unlock()
				for _, state := range generator.transports {
					if state.migrating || state.policyVersion != policyVersion || !state.current.IsConnected() {
						return false
					}
				}
				return true
			}()
			if !ready {
				return false
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			return liveCountWithLock() == windowCount && peers.liveCount.Load() == windowCount
		}
		check := func(phase string) {
			t.Helper()
			stats := budget.Stats()
			if stats.UsedTransportCount != windowCount ||
				stats.UsedByteCount != windowCount*claimByteCount ||
				stats.PendingH1Count != 0 || stats.ActiveHandoffCount != 0 || stats.PendingHandoffCount != 0 ||
				stats.ReservedByteCount-stats.ReleasedByteCount != windowCount*claimByteCount {
				t.Fatalf("%s: budget %+v, want exactly one claim of %d per window (%d) and no handoff", phase, stats, claimByteCount, windowCount)
			}
			if count := memoryBoundBubbleGoroutines("connect.(*PlatformTransport).run("); count != windowCount {
				t.Fatalf("%s: %d transports still running, want one per window (%d)", phase, count, windowCount)
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			if 2*windowCount < maxLiveCount {
				t.Fatalf("%s: %d transports were live at once, above a transport and one replacement per window (%d)", phase, maxLiveCount, 2*windowCount)
			}
			if windowCount+1 < maxUsedTransportCount || (windowCount+1)*claimByteCount < maxUsedByteCount {
				t.Fatalf("%s: the budget held %d carriers and %d bytes at once, above one handoff past its %d claims of %d",
					phase, maxUsedTransportCount, maxUsedByteCount, windowCount, claimByteCount)
			}
		}
		memoryBoundPlatformSettle(t, "start", settled)
		check("start")

		policies := []struct {
			mode        TransportMode
			preferences map[TransportMode]int
		}{
			{mode: TransportModeAuto, preferences: map[TransportMode]int{TransportModeH1: 1}},
			{mode: TransportModeH1, preferences: nil},
		}
		changeCount := 0
		for _, burstSize := range burstSizes {
			for range burstSize {
				policy := policies[changeCount%len(policies)]
				generator.SetPlatformTransportPolicy(policy.mode, policy.preferences)
				changeCount += 1
			}
			phase := fmt.Sprintf("a burst of %d policy changes", burstSize)
			memoryBoundPlatformSettle(t, phase, settled)
			check(phase)
		}
		stateLock.Lock()
		defer stateLock.Unlock()
		if createdCount := len(createdTransports); createdCount < windowCount*(len(burstSizes)+1) {
			t.Fatalf("%d transports created over %d policy changes; the changes did not replace the windows' transports", createdCount, changeCount)
		}
		t.Logf("%d policy changes for %d windows: %d transports created, at most %d live, the budget at most %d carriers and %d bytes (claim %d)",
			changeCount, windowCount, len(createdTransports), maxLiveCount, maxUsedTransportCount, maxUsedByteCount, claimByteCount)
	})
}

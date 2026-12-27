// The byte limit of a connection's send queue (transportSendLane): one more
// message gets in as long as the queue holds less, and writers that wait for it
// get their turn.
package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func sendLaneTestByteCount(lane *transportSendLane) ByteCount {
	lane.stateLock.Lock()
	defer lane.stateLock.Unlock()
	return lane.usedByteCount
}

// The lane of the one connection routes has.
func testSendLane(t testing.TB, routes *RouteManager) *transportSendLane {
	t.Helper()
	routes.mutex.Lock()
	defer routes.mutex.Unlock()
	var lane *transportSendLane
	for _, properties := range routes.writerMatchState.transportProperties {
		if properties.sendLane != nil {
			if lane != nil {
				t.Fatal("more than one connection has a send lane")
			}
			lane = properties.sendLane
		}
	}
	if lane == nil {
		t.Fatal("no connection has a send lane")
	}
	return lane
}

// The depth of the deepest queue for what the connections of routes receive.
func receiveQueueCount(routes *RouteManager) int {
	routes.mutex.Lock()
	defer routes.mutex.Unlock()
	count := 0
	for _, receiveRoutes := range routes.readerMatchState.transportRoutes {
		for _, route := range receiveRoutes {
			count = max(count, cap(route))
		}
	}
	return count
}

// The message is written and returned, as a connection's writer does.
func takeTestSendLaneMessage(t testing.TB, route Route, lane *transportSendLane) []byte {
	t.Helper()
	select {
	case message := <-route:
		returnLaneMessage(message, lane)
		return message
	default:
		t.Fatal("the route has no message")
		return nil
	}
}

// Below the limit one more message gets in, whatever its size, and none at the
// limit. Every message that gets in finds a slot on the route.
func TestTransportSendLaneTakesOneMessagePastItsLimit(t *testing.T) {
	assertMessagePoolOwnership(t)
	const byteLimit = 4096
	for _, byteCount := range []int{1, 200, 1200, 4000, 9000, 16 * 1024} {
		settings := &PlatformTransportSettings{TransportSendBufferByteCount: byteLimit}
		lane := settings.newSendLane()
		route := newSendRoute(lane, 1)
		selector := &routeSnapshot{routeCarrierProperties: map[Route]TransferCarrierProperties{route: {sendLane: lane}}}
		charge := ByteCount(0)
		for {
			message := MessagePoolGet(byteCount)
			charge = ByteCount(cap(message))
			used := lane.usedByteCount
			if taken := selector.tryWrite(route, message); taken != (used < byteLimit) {
				t.Fatalf("%d bytes on top of %d: taken %t", byteCount, used, taken)
			} else if !taken {
				MessagePoolReturn(message)
				break
			}
			if lane.usedByteCount != used+charge {
				t.Fatalf("a message of %d bytes in a buffer of %d counts %d", byteCount, charge, lane.usedByteCount-used)
			}
		}
		if lane.hasRoom() || byteLimit+charge <= lane.usedByteCount {
			t.Errorf("messages of %d bytes: the full queue holds %d", byteCount, lane.usedByteCount)
		}
		if want := int((byteLimit + charge - 1) / charge); len(route) != want {
			t.Errorf("messages of %d bytes: %d got in, want %d", byteCount, len(route), want)
		}
		for 0 < len(route) {
			takeTestSendLaneMessage(t, route, lane)
		}
		if lane.usedByteCount != 0 || !lane.hasRoom() {
			t.Errorf("messages of %d bytes: the empty queue still counts %d", byteCount, lane.usedByteCount)
		}
	}
	// a buffer below the pool's smallest counts as that one, so even these fit
	lane := newTransportSendLane(byteLimit, retainedMessageCapacity(0))
	route := newSendRoute(lane, 1)
	for lane.tryAdmit(make([]byte, 17)) {
		select {
		case route <- nil:
		default:
			t.Fatal("a message that got in has no slot on the route")
		}
	}
}

// A copy in a smaller buffer takes a message's place in the count, and makes
// room for a waiting writer.
func TestTransportSendLaneReplacesAMessage(t *testing.T) {
	lane := newTransportSendLane(4096, 1)
	message, replacement := make([]byte, 5000), make([]byte, 1000)
	if !lane.tryAdmit(message) || lane.hasRoom() {
		t.Fatal("the first message did not fill the queue")
	}
	lane.replaceMessage(message, replacement)
	if lane.usedByteCount != 1000 || len(lane.room) != 1 {
		t.Errorf("the queue counts %d bytes with %d signals, want 1000 and 1", lane.usedByteCount, len(lane.room))
	}
	lane.releaseMessage(replacement)
	if lane.usedByteCount != 0 {
		t.Errorf("the empty queue counts %d bytes", lane.usedByteCount)
	}
}

// Room that a waiting writer was told of is that writer's: a message that comes
// later does not take it first, however long the writer needs to start.
func TestTransportSendLaneKeepsRoomForTheWaitingWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const byteLimit = 1000
		lane := newTransportSendLane(byteLimit, 1)
		filling := make([]byte, byteLimit)
		if !lane.tryAdmit(filling) {
			t.Fatal("an empty queue refused a message")
		}
		start := make(chan struct{})
		admitted := make(chan bool, 1)
		go func() {
			<-lane.room
			<-start
			admitted <- lane.admitSignaled(filling)
			lane.passSignal()
		}()
		synctest.Wait()
		lane.releaseMessage(filling)
		if lane.tryAdmit(filling) {
			t.Error("a later message took the waiting writer's room")
		}
		close(start)
		if !<-admitted {
			t.Error("the waiting writer found no room")
		}
		synctest.Wait()
		// nobody waits now: the room goes to who comes first
		lane.releaseMessage(filling)
		if !lane.tryAdmit(filling) {
			t.Error("a queue with room and no waiting writer refused a message")
		}
	})
}

// Who only asks for room again later leaves it to a writer that waits, and is
// told once that writer has what it needs and there is room left.
func TestTransportSendLaneTellsThoseWhoAskAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const byteLimit = 1000
		lane := newTransportSendLane(byteLimit, 1)
		ask := func(want bool) <-chan struct{} {
			t.Helper()
			held, again := lane.holdOrSubscribe(byteLimit)
			if held != want || held != (again == nil) {
				t.Fatalf("held the room: %t, want %t", held, want)
			}
			return again
		}
		requireTold := func(again <-chan struct{}, want bool) {
			t.Helper()
			select {
			case <-again:
				if !want {
					t.Fatal("told of room that a waiting writer has")
				}
			default:
				if want {
					t.Fatal("not told of the room")
				}
			}
		}
		ask(true)
		again := ask(false)
		requireTold(again, false)

		start := make(chan struct{})
		writer := func(byteCount int) {
			<-lane.room
			<-start
			if !lane.admitSignaled(make([]byte, byteCount)) {
				t.Error("the waiting writer found no room")
			}
			lane.passSignal()
		}
		go writer(byteLimit)
		synctest.Wait()
		lane.release(byteLimit)
		requireTold(again, true)
		again = ask(false)
		start <- struct{}{}
		synctest.Wait()
		// the writer's message fills the queue
		requireTold(again, false)

		go writer(1)
		synctest.Wait()
		lane.release(byteLimit)
		requireTold(again, true)
		again = ask(false)
		start <- struct{}{}
		synctest.Wait()
		requireTold(again, true)
		ask(true)
		lane.release(byteLimit)
		lane.release(1)
	})
}

// A selector over routeCount connections of its own, some of which limit their
// queue in bytes and all of which are full.
type sendLaneSelectorFixture struct {
	selector   *MultiRouteSelector
	transports []Transport
	routes     []Route
	lanes      []*transportSendLane
}

func newSendLaneSelectorFixture(t *testing.T, ctx context.Context, routeCount int, byteLimited func(index int) bool) *sendLaneSelectorFixture {
	t.Helper()
	fixture := &sendLaneSelectorFixture{
		selector: NewMultiRouteSelector(ctx, "synthetic-send-lane", NewNoopLogger(), DestinationId(NewId()), false),
	}
	for index := range routeCount {
		var lane *transportSendLane
		if byteLimited(index) {
			lane = newTransportSendLane(1, 1)
		}
		route := newSendRoute(lane, 1)
		transport := NewSendGatewayTransportWithType(TransportTypeH1)
		message := MessagePoolGet(1200)
		if !lane.tryAdmit(message) {
			t.Fatal("an empty queue refused a message")
		}
		route <- message
		fixture.selector.updateTransportWithProperties(transport, []Route{route}, TransferCarrierProperties{sendLane: lane})
		fixture.transports = append(fixture.transports, transport)
		fixture.routes = append(fixture.routes, route)
		fixture.lanes = append(fixture.lanes, lane)
	}
	return fixture
}

// With every connection full, a message waits, and takes whichever has room
// first, by bytes or by count.
func TestTransportSendLaneWaitTakesTheFirstConnectionWithRoom(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		for _, routeCount := range []int{1, 2, 3, 5} {
			for _, mixed := range []bool{false, true} {
				for freeIndex := range routeCount {
					ctx, cancel := context.WithCancel(context.Background())
					fixture := newSendLaneSelectorFixture(t, ctx, routeCount, func(index int) bool { return !mixed || index%2 == 0 })
					if fixture.selector.reliableRouteHasCapacity() {
						t.Fatal("full connections report room")
					}
					message := MessagePoolGet(9000)
					result := make(chan error, 1)
					go func() { result <- fixture.selector.Write(ctx, message, -1) }()
					synctest.Wait()
					select {
					case err := <-result:
						t.Fatalf("routes=%d: the message did not wait: %v", routeCount, err)
					default:
					}
					takeTestSendLaneMessage(t, fixture.routes[freeIndex], fixture.lanes[freeIndex])
					synctest.Wait()
					select {
					case err := <-result:
						if err != nil {
							t.Fatal(err)
						}
					default:
						t.Fatalf("routes=%d: room on connection %d did not end the wait", routeCount, freeIndex)
					}
					for index, route := range fixture.routes {
						got := takeTestSendLaneMessage(t, route, fixture.lanes[index])
						if taken := &got[0] == &message[0]; taken != (index == freeIndex) {
							t.Errorf("routes=%d: connection %d took the message: %t, want %d", routeCount, index, taken, freeIndex)
						}
						if lane := fixture.lanes[index]; lane != nil && lane.usedByteCount != 0 {
							t.Errorf("routes=%d: connection %d still counts %d bytes", routeCount, index, lane.usedByteCount)
						}
					}
					fixture.selector.Close()
					cancel()
				}
			}
		}
	})
}

// A wait that ends without a connection leaves nothing counted, and the message
// with its sender.
func TestTransportSendLaneWaitEndsWithoutAConnection(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		for _, routeCount := range []int{1, 2, 3} {
			for _, reason := range []string{"cancel", "timeout", "withdrawn"} {
				ctx, cancel := context.WithCancel(context.Background())
				fixture := newSendLaneSelectorFixture(t, ctx, routeCount, func(int) bool { return true })
				message := MessagePoolGet(1200)
				timeout := time.Duration(-1)
				if reason == "timeout" {
					timeout = time.Second
				}
				startTime := time.Now()
				result := make(chan error, 1)
				go func() { result <- fixture.selector.Write(ctx, message, timeout) }()
				synctest.Wait()
				switch reason {
				case "cancel":
					cancel()
				case "timeout":
					time.Sleep(timeout)
				case "withdrawn":
					for _, transport := range fixture.transports {
						fixture.selector.updateTransportWithProperties(transport, nil, TransferCarrierProperties{})
					}
					synctest.Wait()
					select {
					case err := <-result:
						t.Fatalf("routes=%d: the message did not wait for a new connection: %v", routeCount, err)
					default:
					}
					cancel()
				}
				if err := <-result; err == nil {
					t.Errorf("routes=%d %s: the message found a connection", routeCount, reason)
				}
				if reason == "timeout" && time.Since(startTime) != timeout {
					t.Errorf("routes=%d: the wait took %s, want %s", routeCount, time.Since(startTime), timeout)
				}
				MessagePoolReturn(message)
				for index, route := range fixture.routes {
					takeTestSendLaneMessage(t, route, fixture.lanes[index])
					if fixture.lanes[index].usedByteCount != 0 {
						t.Errorf("routes=%d %s: connection %d still counts %d bytes", routeCount, reason, index, fixture.lanes[index].usedByteCount)
					}
				}
				fixture.selector.Close()
				cancel()
			}
		}
	})
}

// Messages that wait for a full connection get in one after the other in the
// order they came, beside an upload that always has one more.
func TestPlatformWaitingMessagesTakeTurns(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const waitingCount = 20
		fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
			settings.TransportSendBufferByteCount = kib(16)
		})
		if err := writeTestSendQueueMessage(fixture.routes, 3, 64); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		// the small message is the first of those waiting
		done := startTestUploadWithSmallMessage(t, fixture.routes)
		waited := make(chan error, waitingCount)
		values := []byte{uploadTestSmallValue}
		for index := range waitingCount {
			value := byte(10 + index)
			values = append(values, value)
			go func() { waited <- writeTestSendQueueMessage(fixture.routes, value, 200) }()
			synctest.Wait()
		}
		close(fixture.peerReadResume)
		for range waitingCount {
			if err := <-waited; err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		got := []byte{}
		largeCount, largeAhead := 0, 0
		for _, value := range messageFirstBytes(fixture.payloadMessagesSnapshot())[1:] {
			if value == uploadTestLargeValue {
				largeCount += 1
				continue
			}
			got = append(got, value)
			largeAhead = largeCount
		}
		if !bytes.Equal(got, values) {
			t.Errorf("the waiting messages arrived as % x, want % x", got, values)
		}
		// what the connection had taken, and the one message that waited before
		if want := int(kib(16)/uploadTestLargeByteCount) + 2; want < largeAhead {
			t.Errorf("%d messages of the upload came before the last waiting one, want at most %d", largeAhead, want)
		}
	})
}

// A message counts to its connection's queue until its write is done, on every
// H1 connection.
func TestPlatformH1MessageCountsUntilItIsWritten(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	assertMessagePoolOwnership(t)
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
				settings.TransportSendBufferByteCount = kib(16)
			})
			lane := testSendLane(t, fixture.routes)
			if err := writeTestSendQueueMessage(fixture.routes, 1, 64); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if got := sendLaneTestByteCount(lane); got != 0 {
				t.Errorf("h1plus=%t: a written message counts %d bytes", h1Plus, got)
			}
			if err := writeTestSendQueueMessage(fixture.routes, 2, 1200); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if fixture.client.writesInProgress.Load() != 1 || len(fixture.send) != 0 {
				t.Fatalf("h1plus=%t: the writer is not on the message", h1Plus)
			}
			if got, want := sendLaneTestByteCount(lane), retainedMessageCapacity(1200); got != want {
				t.Errorf("h1plus=%t: the message being written counts %d bytes, want %d", h1Plus, got, want)
			}
			close(fixture.peerReadResume)
			synctest.Wait()
			if got := sendLaneTestByteCount(lane); got != 0 || fixture.payloads.Load() != 2 {
				t.Errorf("h1plus=%t: %d messages arrived and %d bytes still count", h1Plus, fixture.payloads.Load(), got)
			}
		})
	}
}

// An H3 connection counts what waits for its stream and what its writer is on,
// beyond the queue the route is, and nothing once it ends.
func TestPlatformH3MessagesCountUntilTheyAreWritten(t *testing.T) {
	for _, streamOnly := range []bool{true, false} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{streamOnly: streamOnly})
			release := make(chan struct{})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.TransportSendBufferByteCount = kib(64)
				settings.beforeH3StreamWriteForTest = func() { <-release }
			})
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Fatal("the connection was not made")
			}
			lane := testSendLane(t, fixture.routes)
			want := ByteCount(0)
			for range 5 {
				if err := writeTestSendQueueMessage(fixture.routes, 1, 9000); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				want += retainedMessageCapacity(9000)
				if got := sendLaneTestByteCount(lane); got != want {
					t.Errorf("stream only %t: %d bytes count, want %d", streamOnly, got, want)
				}
			}
			// a datagram is written at once
			if !streamOnly {
				if err := writeTestSendQueueMessage(fixture.routes, 1, 200); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if got := sendLaneTestByteCount(lane); got != want {
					t.Errorf("%d bytes count behind a sent datagram, want %d", got, want)
				}
			}
			close(release)
			if took := fixture.waitFor(time.Minute, func() bool { return sendLaneTestByteCount(lane) == 0 }); took < 0 {
				t.Errorf("stream only %t: %d bytes still count", streamOnly, sendLaneTestByteCount(lane))
			}
		})
	}
}

// A connection that ends drops what it had taken, wherever that was.
func TestPlatformEndedConnectionCountsNothing(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	assertMessagePoolOwnership(t)
	const messageCount = 5
	send := func(t *testing.T, routes *RouteManager) *transportSendLane {
		for range messageCount {
			if err := writeTestSendQueueMessage(routes, 1, 9000); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		lane := testSendLane(t, routes)
		if got := sendLaneTestByteCount(lane); got == 0 {
			t.Fatal("the held connection counts nothing")
		}
		return lane
	}
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
				settings.TransportSendBufferByteCount = kib(64)
			})
			lane := send(t, fixture.routes)
			if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := sendLaneTestByteCount(lane); got != 0 {
				t.Errorf("h1plus=%t: the ended connection counts %d bytes", h1Plus, got)
			}
		})
	}
	for _, streamOnly := range []bool{true, false} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{streamOnly: streamOnly})
			release := make(chan struct{})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.TransportSendBufferByteCount = kib(64)
				// the dispatcher holds one message for a stream queue of one
				settings.H3DatagramSettings.HybridStreamQueueMessageCount = 1
				settings.beforeH3StreamWriteForTest = func() { <-release }
			})
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Fatal("the connection was not made")
			}
			lane := send(t, fixture.routes)
			fixture.cancel()
			close(release)
			if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := sendLaneTestByteCount(lane); got != 0 {
				t.Errorf("stream only %t: the ended connection counts %d bytes", streamOnly, got)
			}
		})
	}
}

// With its connection's send queue full, a message waits without having chosen
// that connection, and takes another one as soon as it has room. Each
// connection delivers what it took in the order it was sent.
func TestPlatformMessagesWaitAheadOfTheChoiceOfAConnection(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		configure := func(settings *PlatformTransportSettings) {
			settings.TransportSendBufferByteCount = kib(1)
		}
		stalled := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, configure)
		offer := func(value byte) bool {
			message := MessagePoolCopy(bytes.Repeat([]byte{value}, 64))
			accepted, err := stalled.writer.WriteDetailed(context.Background(), message, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !accepted {
				MessagePoolReturn(message)
			}
			synctest.Wait()
			return accepted
		}
		last := byte(0)
		for offer(last + 1) {
			last += 1
		}
		if last < 3 {
			t.Fatalf("the stalled connection took %d messages", last)
		}

		waiting := last + 1
		accepted := make(chan error, 1)
		go func() { accepted <- writeTestSendQueueMessage(stalled.routes, waiting, 64) }()
		synctest.Wait()
		select {
		case err := <-accepted:
			t.Fatalf("the message did not wait for a connection with room: %v", err)
		default:
		}

		// the first connection stays stalled: only another one can take it
		other := newH1LivenessFixtureWithRoutes(t, false, 0, stalled.routes, configure)
		synctest.Wait()
		select {
		case err := <-accepted:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("the message stayed with the stalled connection")
		}
		end := waiting + 10
		for value := waiting + 1; value <= end; value += 1 {
			if !offer(value) {
				t.Fatalf("message %d found no room beside an idle connection", value)
			}
		}

		close(stalled.peerReadResume)
		synctest.Wait()
		values := func(first byte, last byte) []byte {
			values := []byte{}
			for value := first; value <= last; value += 1 {
				values = append(values, value)
			}
			return values
		}
		if got, want := messageFirstBytes(stalled.payloadMessagesSnapshot()), values(1, last); !bytes.Equal(got, want) {
			t.Errorf("the stalled connection delivered % x, want % x", got, want)
		}
		if got, want := messageFirstBytes(other.payloadMessagesSnapshot()), values(waiting, end); !bytes.Equal(got, want) {
			t.Errorf("the other connection delivered % x, want % x", got, want)
		}
	})
}

// Packets sent without waiting and without an acknowledgement, as a call's are:
// once the connection's send queue is full they wait in the client's own queue
// ahead of it, in order. Those that find that one full too are refused to the
// sender and counted, and none is lost in between.
func TestPlatformSendQueueKeepsPacketsSentWithoutWaiting(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, byteLimit := range []ByteCount{0, kib(8)} {
		t.Run(fmt.Sprintf("limit=%d", byteLimit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				settings := DefaultClientSettings()
				settings.Log = NewNoopLogger()
				settings.ControlPingTimeout = 0
				settings.EncryptionSettings.Mode = EncryptionModeOff
				settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
				client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
				t.Cleanup(func() {
					cancel()
					if err := client.CloseAndWait(context.Background()); err != nil {
						t.Error(err)
					}
				})
				destinationId := NewId()
				client.ContractManager().AddNoContractPeer(destinationId)
				fixture := newH1LivenessFixtureWithRoutes(t, true, time.Hour, client.RouteManager(), func(settings *PlatformTransportSettings) {
					settings.TransportBufferSize = 32
					settings.TransportSendBufferByteCount = byteLimit
				})

				offeredCount := 4 * settings.SendBufferSettings.SequenceBufferSize
				keptCount := 0
				for index := range offeredCount {
					packet := MessagePoolGet(200)
					clear(packet)
					binary.BigEndian.PutUint16(packet, uint16(index))
					frame := &protocol.Frame{
						MessageType:  protocol.MessageType_IpIpPacketToProvider,
						MessageBytes: packet,
						Raw:          true,
					}
					if !client.SendWithTimeout(frame, destinationId, nil, 0, NoAck()) {
						MessagePoolReturn(packet)
					} else if keptCount != index {
						t.Fatalf("packet %d was taken behind a refused one", index)
					} else {
						keptCount += 1
					}
					synctest.Wait()
				}
				if keptCount <= settings.SendBufferSettings.SequenceBufferSize || keptCount == offeredCount {
					t.Fatalf("%d of %d packets were taken, want more than the client's own queue and not all", keptCount, offeredCount)
				}
				close(fixture.peerReadResume)
				synctest.Wait()

				deliveredCount := 0
				for _, message := range fixture.payloadMessagesSnapshot() {
					for _, frame := range decodeSendPackLifecycleWirePack(t, message).Frames {
						if index := int(binary.BigEndian.Uint16(frame.MessageBytes)); index != deliveredCount {
							t.Fatalf("packet %d arrived in place of %d", index, deliveredCount)
						}
						deliveredCount += 1
					}
				}
				if deliveredCount != keptCount {
					t.Errorf("%d packets arrived, want the %d taken", deliveredCount, keptCount)
				}
				stats := client.ReceiveStats()
				if stats.SendNoAckOfferedCount != uint64(offeredCount) ||
					stats.SendNoAckRefusedCount != uint64(offeredCount-keptCount) ||
					stats.SendNoAckDiscardCount != 0 {
					t.Errorf("counted %d offered, %d refused, %d discarded, want %d, %d and 0",
						stats.SendNoAckOfferedCount, stats.SendNoAckRefusedCount, stats.SendNoAckDiscardCount,
						offeredCount, offeredCount-keptCount)
				}
			})
		})
	}
}

// Only the send queue follows the byte limit. What a connection receives, its
// control answers and its acknowledgements keep TransportBufferSize, and unset
// so does the send queue.
func TestPlatformSendLimitLeavesTheOtherQueues(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	// fewer slots than the other queues have
	const byteLimit = 1024
	limitDepth := int((byteLimit-1)/retainedMessageCapacity(0)) + 1
	for _, accounted := range []bool{false, true} {
		for _, limit := range []ByteCount{0, byteLimit} {
			wantSendCount := 7
			if 0 < limit {
				wantSendCount = limitDepth
			}
			synctest.Test(t, func(t *testing.T) {
				fixture := newH1LivenessFixture(t, func(settings *PlatformTransportSettings) {
					settings.TransportBufferSize = 7
					settings.TransportSendBufferByteCount = limit
					settings.H1AckPriorityBufferSize = 5
					settings.h1RetainedByteAccounting = accounted
				})
				if got := cap(fixture.send); got != wantSendCount {
					t.Errorf("accounted=%t limit=%d: the send queue has %d slots, want %d", accounted, limit, got, wantSendCount)
				}
				if got := receiveQueueCount(fixture.routes); got != 7 {
					t.Errorf("accounted=%t limit=%d: the receive queue has %d slots, want 7", accounted, limit, got)
				}
				if priority, ok := h1AckPriorityRoute(fixture.send); !ok || cap(priority) != 5 {
					t.Errorf("accounted=%t limit=%d: the acknowledgement lane has %d slots, want 5", accounted, limit, cap(priority))
				}
			})
		}
	}
	for _, limit := range []ByteCount{0, byteLimit} {
		wantSendCount := 7
		if 0 < limit {
			wantSendCount = limitDepth
		}
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{streamOnly: true})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.TransportBufferSize = 7
				settings.TransportSendBufferByteCount = limit
			})
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Fatal("the connection was not made")
			}
			if got := cap(fixture.send); got != wantSendCount {
				t.Errorf("limit=%d: the H3 send queue has %d slots, want %d", limit, got, wantSendCount)
			}
			if got := receiveQueueCount(fixture.routes); got != 7 {
				t.Errorf("limit=%d: the H3 receive queue has %d slots, want 7", limit, got)
			}
		})
	}
}

// What a connection claims covers the limit of its send queue, the one message
// past it and the slots for its messages, beside the unchanged rest. On H1 the
// datagrams keep their share.
func TestPlatformClaimsFollowTheSendLimit(t *testing.T) {
	const largestByteCount = 16*1024 + MessagePoolMetaByteCount
	settingsWithLimit := func(byteLimit ByteCount) *PlatformTransportSettings {
		settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(32))
		settings.TransportSendBufferByteCount = byteLimit
		ApplyMobilePlatformTransportMemoryPolicy(settings, mib(32))
		settings.H1AckPriorityBufferSize = 10
		return settings
	}
	unset := settingsWithLimit(0)
	transport := &PlatformTransport{settings: unset}
	h1Rest := unset.H1MemoryReservationByteCount() - unset.h1RetainedQueueByteCount(unset.TransportBufferSize)
	h3Rest := unset.h3Ledger().application -
		ByteCount(transport.h3TransportBufferSize())*retainedMessageCapacity(ByteCount(unset.H3DatagramSettings.MaxMessageByteCount))
	for _, byteLimit := range []ByteCount{kib(8), kib(16), kib(32)} {
		settings := settingsWithLimit(byteLimit)
		send := byteLimit + largestByteCount + 24*ByteCount(settings.newSendLane().routeDepth())
		owner, unsetOwner := newPlatformH1RetainedBudget(settings), newPlatformH1RetainedBudget(unset)
		if got, want := settings.H1MemoryReservationByteCount(), h1Rest+send+owner.datagrams.byteLimit; got != want {
			t.Errorf("limit %d: an H1 connection claims %d bytes, want %d", byteLimit, got, want)
		}
		if got := settings.h3Ledger().application; got != h3Rest+send {
			t.Errorf("limit %d: an H3 connection's queues claim %d bytes, want %d", byteLimit, got, h3Rest+send)
		}
		if owner.datagrams.byteLimit == 0 || owner.datagrams.byteLimit != unsetOwner.datagrams.byteLimit ||
			owner.receive.byteLimit != unsetOwner.receive.byteLimit ||
			owner.control.byteLimit != unsetOwner.control.byteLimit ||
			owner.priority.byteLimit != unsetOwner.priority.byteLimit {
			t.Errorf("limit %d changed another lane", byteLimit)
		}
	}
	// a limit without a bound claims more than any owner has
	settings := settingsWithLimit(0)
	settings.TransportSendBufferByteCount = math.MaxInt64
	if got := settings.H1MemoryReservationByteCount(); got != ByteCount(math.MaxInt64) {
		t.Errorf("an unbounded send queue claims %d bytes", got)
	}
}

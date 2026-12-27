// The byte limit of a connection's send queue
// (PlatformTransportSettings.TransportSendBufferByteCount): a message gets in as
// soon as all of it fits.
package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The lane of the one connection routes has.
func testSendLane(t testing.TB, routes *RouteManager) *platformH1RetainedLane {
	t.Helper()
	routes.mutex.Lock()
	defer routes.mutex.Unlock()
	var lane *platformH1RetainedLane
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

// The message is written and returned, as a connection's writer does.
func takeTestSendLaneMessage(t testing.TB, route Route, lane *platformH1RetainedLane) []byte {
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

// Messages get in as long as all of the next one fits, and a smaller one still
// does beside a large one that has no room. The largest message fits an empty
// queue whatever the limit.
func TestPlatformSendLimitTakesWhatFits(t *testing.T) {
	assertMessagePoolOwnership(t)
	largestByteCount := retainedMessageCapacity(16 * 1024)
	for _, byteLimit := range []ByteCount{1, kib(8), kib(16), kib(32)} {
		settings := &PlatformTransportSettings{TransportSendBufferByteCount: byteLimit, H1MaxMessageByteCount: 16 * 1024}
		lane := settings.newSendLane()
		if want := max(byteLimit, largestByteCount); lane.byteLimit != want {
			t.Errorf("limit %d: the queue takes %d bytes, want %d", byteLimit, lane.byteLimit, want)
		}
		route := make(Route, 64)
		for _, byteCount := range []int{16 * 1024, 9000, 1200, 200} {
			for {
				message := MessagePoolGet(byteCount)
				used, charge := lane.usedByteCount, ByteCount(cap(message))
				if taken := tryWriteH1RetainedRoute(route, lane, message); taken != (used+charge <= lane.byteLimit) {
					t.Fatalf("limit %d: %d bytes beside %d: taken %t", byteLimit, charge, used, taken)
				} else if !taken {
					MessagePoolReturn(message)
					break
				}
				if lane.usedByteCount != used+charge {
					t.Fatalf("a message in a buffer of %d counts %d", charge, lane.usedByteCount-used)
				}
			}
		}
		for 0 < len(route) {
			takeTestSendLaneMessage(t, route, lane)
		}
		if lane.usedByteCount != 0 {
			t.Errorf("limit %d: the empty queue still counts %d", byteLimit, lane.usedByteCount)
		}
	}
}

// A copy in a smaller buffer takes a message's place in the count, and tells
// those who wait for the room.
func TestPlatformSendLaneReplacesAMessage(t *testing.T) {
	lane := &platformH1RetainedLane{byteLimit: 5000}
	message, replacement := make([]byte, 5000), make([]byte, 1000)
	if !lane.tryReserve(ByteCount(cap(message))) {
		t.Fatal("an empty queue refused a message")
	}
	notify := lane.notifyChannel()
	lane.replaceMessage(message, replacement)
	select {
	case <-notify:
	default:
		t.Error("nobody was told of the room")
	}
	if lane.usedByteCount != 1000 {
		t.Errorf("the queue counts %d bytes, want 1000", lane.usedByteCount)
	}
}

// A selector over routeCount connections of its own, some of which limit their
// queue in bytes and all of which are full.
type sendLaneSelectorFixture struct {
	selector   *MultiRouteSelector
	transports []Transport
	routes     []Route
	lanes      []*platformH1RetainedLane
}

func newSendLaneSelectorFixture(t *testing.T, ctx context.Context, routeCount int, byteLimited func(index int) bool) *sendLaneSelectorFixture {
	t.Helper()
	fixture := &sendLaneSelectorFixture{
		selector: NewMultiRouteSelector(ctx, "synthetic-send-lane", NewNoopLogger(), DestinationId(NewId()), false),
	}
	for index := range routeCount {
		var lane *platformH1RetainedLane
		message := MessagePoolGet(1200)
		route := make(Route, 1)
		if byteLimited(index) {
			lane = &platformH1RetainedLane{byteLimit: ByteCount(cap(message))}
			route = make(Route, 2)
		}
		transport := NewSendGatewayTransportWithType(TransportTypeH1)
		if !tryWriteH1RetainedRoute(route, lane, message) {
			t.Fatal("an empty queue refused a message")
		}
		fixture.selector.updateTransportWithProperties(transport, []Route{route}, TransferCarrierProperties{sendLane: lane})
		fixture.transports = append(fixture.transports, transport)
		fixture.routes = append(fixture.routes, route)
		fixture.lanes = append(fixture.lanes, lane)
	}
	return fixture
}

// With every connection full, a message waits, and takes whichever has room
// first, by bytes or by count.
func TestPlatformWaitingMessageTakesTheFirstConnectionWithRoom(t *testing.T) {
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
					message := MessagePoolGet(1200)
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

// While an upload's message waits for room on a full connection, small messages
// that still fit pass it, and leave before it. Once nothing fits any more they
// wait as well, and all of them arrive.
func TestPlatformSmallMessagesPassAWaitingLargeOne(t *testing.T) {
	resetH1UpgradeTestState(t)
	for _, h1Plus := range []bool{true, false} {
		MessagePoolReturn(MessagePoolGet(1))
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
				settings.TransportBufferSize = 32
				settings.TransportSendBufferByteCount = kib(16)
			})
			// the peer stops reading behind the first message
			if err := writeTestSendQueueMessage(fixture.routes, 3, 64); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			write := func(value byte, byteCount int) (done chan error) {
				done = make(chan error, 1)
				go func() { done <- writeTestSendQueueMessage(fixture.routes, value, byteCount) }()
				synctest.Wait()
				return
			}
			taken := write(uploadTestLargeValue, uploadTestLargeByteCount)
			waiting := write(uploadTestLargeValue, uploadTestLargeByteCount)
			if len(taken) != 1 || len(waiting) != 0 {
				t.Fatalf("premise: %d and %d of the upload's messages found room, want the first", len(taken), len(waiting))
			}
			lane := testSendLane(t, fixture.routes)
			room := lane.byteLimit - h1RetainedTestByteCount(lane)
			results, passed := []chan error{taken, waiting}, 0
			for range 1 + room/retainedMessageCapacity(200) {
				small := write(uploadTestSmallValue, 200)
				passed += len(small)
				results = append(results, small)
			}
			if want := int(room / retainedMessageCapacity(200)); want == 0 || passed != want {
				t.Errorf("h1plus=%t: %d small messages passed the large one, want the %d that fit", h1Plus, passed, want)
			}
			close(fixture.peerReadResume)
			for _, done := range results {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
			got := messageFirstBytes(fixture.payloadMessagesSnapshot())[1:]
			ahead := 1 + bytes.IndexByte(got[1:], uploadTestLargeValue)
			if len(got) != len(results) || got[0] != uploadTestLargeValue || ahead <= passed {
				t.Errorf("h1plus=%t: the messages arrived as % x, want %d small ones between the large ones", h1Plus, got, passed)
			}
		})
	}
}

// An upload whose messages need the whole queue keeps going beside a steady
// stream of small messages, which may pass it: it keeps at least 95 % of what
// they leave of the line.
func TestPlatformUploadKeepsGoingBesideSmallMessages(t *testing.T) {
	assertMessagePoolOwnership(t)
	const length, byteTime = 60 * time.Second, 8 * time.Microsecond
	// what the line carries of an upload, and of 50 small messages each second
	carry := func(t *testing.T, smallWriterCount int) (large int, small int) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			settings := DefaultPlatformTransportSettings()
			settings.TransportSendBufferByteCount = kib(16)
			lane, route := settings.newSendLane(), make(Route, settings.TransportBufferSize)
			writers := sync.WaitGroup{}
			write := func(value byte, byteCount int, every time.Duration) {
				selector := NewMultiRouteSelector(ctx, "synthetic-small-messages", NewNoopLogger(), DestinationId(NewId()), false)
				selector.updateTransportWithProperties(NewSendGatewayTransportWithType(TransportTypeH1), []Route{route}, TransferCarrierProperties{sendLane: lane})
				writers.Go(func() {
					defer selector.Close()
					for {
						message := MessagePoolGet(byteCount)
						message[0] = value
						if err := selector.Write(ctx, message, -1); err != nil {
							MessagePoolReturn(message)
							return
						}
						time.Sleep(every)
					}
				})
			}
			write(uploadTestLargeValue, 16*1024, 0)
			for range smallWriterCount {
				write(uploadTestSmallValue, 200, 200*time.Millisecond)
				time.Sleep(20 * time.Millisecond)
			}
			for startTime := time.Now(); time.Since(startTime) < length; {
				message := <-route
				time.Sleep(time.Duration(len(message)) * byteTime)
				if message[0] == uploadTestLargeValue {
					large += len(message)
				} else {
					small += len(message)
				}
				returnLaneMessage(message, lane)
			}
			cancel()
			writers.Wait()
			for 0 < len(route) {
				takeTestSendLaneMessage(t, route, lane)
			}
		})
		return
	}
	alone, _ := carry(t, 0)
	beside, small := carry(t, 10)
	if small == 0 || 20*beside < 19*(alone-small) {
		t.Errorf("the upload got %d bytes through beside %d of small messages, and %d alone", beside, small, alone)
	}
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
			if got := h1RetainedTestByteCount(lane); got != 0 {
				t.Errorf("h1plus=%t: a written message counts %d bytes", h1Plus, got)
			}
			if err := writeTestSendQueueMessage(fixture.routes, 2, 1200); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if fixture.client.writesInProgress.Load() != 1 || len(fixture.send) != 0 {
				t.Fatalf("h1plus=%t: the writer is not on the message", h1Plus)
			}
			if got, want := h1RetainedTestByteCount(lane), retainedMessageCapacity(1200); got != want {
				t.Errorf("h1plus=%t: the message being written counts %d bytes, want %d", h1Plus, got, want)
			}
			close(fixture.peerReadResume)
			synctest.Wait()
			if got := h1RetainedTestByteCount(lane); got != 0 || fixture.payloads.Load() != 2 {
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
				if got := h1RetainedTestByteCount(lane); got != want {
					t.Errorf("stream only %t: %d bytes count, want %d", streamOnly, got, want)
				}
			}
			// a datagram is written at once
			if !streamOnly {
				if err := writeTestSendQueueMessage(fixture.routes, 1, 200); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if got := h1RetainedTestByteCount(lane); got != want {
					t.Errorf("%d bytes count behind a sent datagram, want %d", got, want)
				}
			}
			close(release)
			if took := fixture.waitFor(time.Minute, func() bool { return h1RetainedTestByteCount(lane) == 0 }); took < 0 {
				t.Errorf("stream only %t: %d bytes still count", streamOnly, h1RetainedTestByteCount(lane))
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
	send := func(t *testing.T, routes *RouteManager) *platformH1RetainedLane {
		for range messageCount {
			if err := writeTestSendQueueMessage(routes, 1, 9000); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		lane := testSendLane(t, routes)
		if got := h1RetainedTestByteCount(lane); got == 0 {
			t.Fatal("the held connection counts nothing")
		}
		return lane
	}
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
				settings.TransportBufferSize = 32
				settings.TransportSendBufferByteCount = kib(64)
			})
			lane := send(t, fixture.routes)
			if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := h1RetainedTestByteCount(lane); got != 0 {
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
			if got := h1RetainedTestByteCount(lane); got != 0 {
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
			settings.TransportBufferSize = 32
			settings.TransportSendBufferByteCount = kib(16)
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
	for _, byteLimit := range []ByteCount{0, kib(16)} {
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

// What a connection claims covers the limit of its send queue beside the
// unchanged rest. On H1 the datagrams keep their share.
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
		send := max(byteLimit, largestByteCount)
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

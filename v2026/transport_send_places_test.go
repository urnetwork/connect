// The places of a connection's send queue (sendPlaces): one for a large message, and a few
// for small ones.
package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	uploadTestLargeByteCount = 12000
	uploadTestLargeCount     = 64
	uploadTestLargeValue     = byte(1)
	uploadTestSmallValue     = byte(2)
)

// The places of the one connection routes has.
func testSendPlaces(t testing.TB, routes *RouteManager) *sendPlaces {
	t.Helper()
	routes.mutex.Lock()
	defer routes.mutex.Unlock()
	var places *sendPlaces
	for _, properties := range routes.writerMatchState.transportProperties {
		if properties.sendPlaces != nil {
			if places != nil {
				t.Fatal("more than one connection has places")
			}
			places = properties.sendPlaces
		}
	}
	if places == nil {
		t.Fatal("no connection has places")
	}
	return places
}

// How many small messages have a place at a connection of a phone with 32 MiB, and what an
// H3 connection claims there.
const (
	testPhoneSmallSendPlaceCount = 7
	testPhoneH3ClaimByteCount    = testH3ClaimWithoutSmallPlaces + testPhoneSmallSendPlaceCount*4108
)

const testH3ClaimWithoutSmallPlaces = ByteCount(874296)

// A connection has a place for more small messages the more memory there is.
func TestPlatformSendPlacesFollowTheMemory(t *testing.T) {
	for _, c := range []struct {
		target ByteCount
		phone  bool
		want   int
	}{
		{target: 0, want: 15},
		{target: mib(48), want: 11},
		{target: mib(256), want: 15},
		{target: mib(20), phone: true, want: testPhoneSmallSendPlaceCount},
		{target: mib(32), phone: true, want: testPhoneSmallSendPlaceCount},
		{target: mib(48), phone: true, want: 11},
		{target: mib(64), phone: true, want: 15},
	} {
		settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(c.target)
		if c.phone {
			ApplyMobilePlatformTransportMemoryPolicy(settings, c.target)
		}
		if got := settings.smallSendPlaceCount(); got != c.want {
			t.Errorf("target %d, phone %t: %d small messages have a place, want %d", c.target, c.phone, got, c.want)
		}
		places := newSendPlaces(settings.smallSendPlaceCount())
		if got := [3]int{cap(places.large), cap(places.small), cap(places.newQueue())}; got != [3]int{1, c.want, 1 + c.want} {
			t.Errorf("target %d, phone %t: the places are %v", c.target, c.phone, got)
		}
	}
}

// How many large and small messages have a place.
func (self *sendPlaces) takenForTest() [2]int {
	return [2]int{len(self.large), len(self.small)}
}

// Once everything is written or closed, every place is free.
func (self *sendPlaces) requireFree(t testing.TB) {
	t.Helper()
	if taken := self.takenForTest(); taken != [2]int{} {
		t.Errorf("%v places are taken, and no message has one", taken)
	}
}

// Takes every place. False when a message has one already.
func (self *sendPlaces) takeAllForTest() bool {
	if self.takenForTest() != [2]int{} {
		return false
	}
	for _, places := range []chan struct{}{self.large, self.small} {
		for range cap(places) {
			places <- struct{}{}
		}
	}
	return true
}

func (self *sendPlaces) releaseAllForTest() {
	for _, places := range []chan struct{}{self.large, self.small} {
		for range cap(places) {
			<-places
		}
	}
}

// The message is written and returned, as a connection's writer does.
func takeTestSendMessage(t testing.TB, route Route, places *sendPlaces) []byte {
	t.Helper()
	select {
	case message := <-route:
		returnLaneMessage(message, places)
		return message
	default:
		t.Fatal("the route has no message")
		return nil
	}
}

// Sends one message whose first byte is value to a peer of its own, for as long
// as it takes to find a connection.
func writeTestSendQueueMessage(routes *RouteManager, value byte, byteCount int) error {
	writer := routes.OpenMultiRouteWriter(DestinationId(NewId()))
	defer routes.CloseMultiRouteWriter(writer)
	message := MessagePoolGet(byteCount)
	clear(message)
	message[0] = value
	accepted, err := writer.WriteDetailed(context.Background(), message, -1)
	if err == nil && !accepted {
		err = fmt.Errorf("message %d was refused", value)
	}
	if err != nil {
		MessagePoolReturn(message)
	}
	return err
}

// A selector over routeCount connections of its own, some of which have places and all of
// which have one large message, and no place for another.
type sendPlacesSelectorFixture struct {
	selector *MultiRouteSelector
	routes   []Route
	places   []*sendPlaces
}

func newSendPlacesSelectorFixture(t *testing.T, ctx context.Context, routeCount int, withPlaces func(index int) bool) *sendPlacesSelectorFixture {
	t.Helper()
	fixture := &sendPlacesSelectorFixture{
		selector: NewMultiRouteSelector(ctx, "synthetic-send-places", NewNoopLogger(), DestinationId(NewId()), false),
	}
	for index := range routeCount {
		var places *sendPlaces
		route := make(Route, 1)
		if withPlaces(index) {
			places = newSendPlaces(testPhoneSmallSendPlaceCount)
			route = places.newQueue()
			places.large <- struct{}{}
		}
		route <- MessagePoolGet(uploadTestLargeByteCount)
		fixture.selector.updateTransportWithProperties(NewSendGatewayTransportWithType(TransportTypeH1), []Route{route}, TransferCarrierProperties{sendPlaces: places})
		fixture.routes = append(fixture.routes, route)
		fixture.places = append(fixture.places, places)
	}
	return fixture
}

// The rest is written, and leaves no place taken.
func (self *sendPlacesSelectorFixture) finish(t *testing.T) {
	t.Helper()
	self.selector.Close()
	for index, route := range self.routes {
		for 0 < len(route) {
			takeTestSendMessage(t, route, self.places[index])
		}
		if places := self.places[index]; places != nil {
			places.requireFree(t)
		}
	}
}

// With every connection full, a message waits, and takes whichever has a place first.
func TestPlatformWaitingMessageTakesTheFirstConnectionWithAPlace(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		for _, routeCount := range []int{1, 2, 3, 5} {
			for _, mixed := range []bool{false, true} {
				for freeIndex := range routeCount {
					fixture := newSendPlacesSelectorFixture(t, t.Context(), routeCount, func(index int) bool { return !mixed || index%2 == 0 })
					message := MessagePoolGet(uploadTestLargeByteCount)
					result := make(chan error, 1)
					go func() { result <- fixture.selector.Write(t.Context(), message, -1) }()
					synctest.Wait()
					if len(result) != 0 {
						t.Fatalf("routes=%d: the message did not wait: %v", routeCount, <-result)
					}
					takeTestSendMessage(t, fixture.routes[freeIndex], fixture.places[freeIndex])
					synctest.Wait()
					if len(result) != 1 {
						t.Fatalf("routes=%d: a place on connection %d did not end the wait", routeCount, freeIndex)
					}
					if err := <-result; err != nil {
						t.Fatal(err)
					}
					if got := takeTestSendMessage(t, fixture.routes[freeIndex], fixture.places[freeIndex]); &got[0] != &message[0] {
						t.Errorf("routes=%d: connection %d has another message", routeCount, freeIndex)
					}
					fixture.finish(t)
				}
			}
		}
	})
}

// A message that stops waiting has no place, and is still its sender's.
func TestPlatformMessageThatStopsWaitingHasNoPlace(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		for _, routeCount := range []int{1, 2, 3} {
			for _, reason := range []string{"canceled", "timed out", "the selector closed"} {
				ctx, cancel := context.WithCancel(t.Context())
				fixture := newSendPlacesSelectorFixture(t, t.Context(), routeCount, func(int) bool { return true })
				message := MessagePoolGet(uploadTestLargeByteCount)
				timeout := time.Duration(-1)
				if reason == "timed out" {
					timeout = time.Second
				}
				result := make(chan error, 1)
				go func() { result <- fixture.selector.Write(ctx, message, timeout) }()
				synctest.Wait()
				if len(result) != 0 {
					t.Fatalf("routes=%d: the message did not wait: %v", routeCount, <-result)
				}
				switch reason {
				case "canceled":
					cancel()
				case "the selector closed":
					fixture.selector.Close()
				}
				if err := <-result; err == nil {
					t.Fatalf("routes=%d: %s, and the message was sent", routeCount, reason)
				}
				MessagePoolReturn(message)
				fixture.finish(t)
				cancel()
			}
		}
	})
}

// Messages that wait for the same place get it in the order they came.
func TestPlatformWaitingMessagesTakeTurns(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		fixture := newSendPlacesSelectorFixture(t, t.Context(), 1, func(int) bool { return true })
		route, places := fixture.routes[0], fixture.places[0]
		for value := range byte(5) {
			selector := NewMultiRouteSelector(t.Context(), "synthetic-send-turns", NewNoopLogger(), DestinationId(NewId()), false)
			defer selector.Close()
			selector.updateTransportWithProperties(NewSendGatewayTransportWithType(TransportTypeH1), []Route{route}, TransferCarrierProperties{sendPlaces: places})
			message := MessagePoolGet(uploadTestLargeByteCount)
			message[0] = value
			go func() {
				if err := selector.Write(context.Background(), message, -1); err != nil {
					t.Error(err)
				}
			}()
			synctest.Wait()
		}
		takeTestSendMessage(t, route, places)
		for want := range byte(5) {
			synctest.Wait()
			message := <-route
			if message[0] != want {
				t.Errorf("message %d came in place of %d", message[0], want)
			}
			returnLaneMessage(message, places)
		}
		fixture.finish(t)
	})
}

// While an upload's message waits for its place on a full connection, small messages pass
// it, and leave before it. Once theirs are taken they wait as well, and all of them arrive.
func TestPlatformSmallMessagesPassAWaitingLargeOne(t *testing.T) {
	resetH1UpgradeTestState(t)
	for _, h1Plus := range []bool{true, false} {
		MessagePoolReturn(MessagePoolGet(1))
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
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
				t.Fatalf("premise: %d and %d of the upload's messages found a place, want the first", len(taken), len(waiting))
			}
			results, passed := []chan error{taken, waiting}, 0
			placeCount := cap(testSendPlaces(t, fixture.routes).small)
			for range placeCount + 1 {
				small := write(uploadTestSmallValue, 200)
				passed += len(small)
				results = append(results, small)
			}
			if passed != placeCount {
				t.Errorf("h1plus=%t: %d small messages passed the large one, want %d", h1Plus, passed, placeCount)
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

// An upload of the largest messages keeps going beside a steady stream of small ones, which
// may pass it: it keeps at least 95 % of what they leave of the line.
func TestPlatformUploadKeepsGoingBesideSmallMessages(t *testing.T) {
	assertMessagePoolOwnership(t)
	const length, byteTime = 60 * time.Second, 8 * time.Microsecond
	// what the line carries of an upload, and of 50 small messages each second
	carry := func(t *testing.T, smallWriterCount int) (large int, small int) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			places := newSendPlaces(testPhoneSmallSendPlaceCount)
			route := places.newQueue()
			writers := sync.WaitGroup{}
			write := func(value byte, byteCount int, every time.Duration) {
				selector := NewMultiRouteSelector(ctx, "synthetic-small-messages", NewNoopLogger(), DestinationId(NewId()), false)
				selector.updateTransportWithProperties(NewSendGatewayTransportWithType(TransportTypeH1), []Route{route}, TransferCarrierProperties{sendPlaces: places})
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
				returnLaneMessage(message, places)
			}
			cancel()
			writers.Wait()
			for 0 < len(route) {
				takeTestSendMessage(t, route, places)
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

// Fills the connection of routes with an upload until one more of its messages
// waits, then sends a small message. Returns what both end with. The
// connection's line stands still meanwhile.
func startTestUploadWithSmallMessage(t *testing.T, routes *RouteManager) (done chan error) {
	t.Helper()
	done = make(chan error, 2)
	go func() {
		writer := routes.OpenMultiRouteWriter(DestinationId(NewId()))
		defer routes.CloseMultiRouteWriter(writer)
		for range uploadTestLargeCount {
			message := MessagePoolGet(uploadTestLargeByteCount)
			clear(message)
			message[0] = uploadTestLargeValue
			if accepted, err := writer.WriteDetailed(context.Background(), message, -1); !accepted {
				MessagePoolReturn(message)
				done <- fmt.Errorf("the upload ended early: %v", err)
				return
			}
		}
		done <- nil
	}()
	synctest.Wait()
	if len(done) != 0 {
		t.Fatalf("premise: the connection took the whole upload: %v", <-done)
	}
	go func() { done <- writeTestSendQueueMessage(routes, uploadTestSmallValue, 200) }()
	synctest.Wait()
	return done
}

// Checks that every message arrived once, and the small one behind no more than one of the
// upload's. order has the first byte of each message the line carried after it stood still.
func checkTestUploadOrder(t *testing.T, order []byte) {
	t.Helper()
	smallIndex := bytes.IndexByte(order, uploadTestSmallValue)
	if len(order) != uploadTestLargeCount+1 || smallIndex < 0 {
		t.Fatalf("the line carried %d messages, the small one at %d, want %d", len(order), smallIndex, uploadTestLargeCount+1)
	}
	if 1 < smallIndex {
		t.Errorf("the small message was behind %d of the upload's, want at most 1", smallIndex)
	}
}

// Beside an upload, a small message enters an H1 line behind one of the upload's messages.
func TestPlatformH1SmallMessageBesideAnUpload(t *testing.T) {
	resetH1UpgradeTestState(t)
	for _, h1Plus := range []bool{true, false} {
		MessagePoolReturn(MessagePoolGet(1))
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
			})
			// the peer stops reading behind the first message
			if err := writeTestSendQueueMessage(fixture.routes, 3, 64); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			done := startTestUploadWithSmallMessage(t, fixture.routes)
			close(fixture.peerReadResume)
			for range 2 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
			checkTestUploadOrder(t, messageFirstBytes(fixture.payloadMessagesSnapshot())[1:])
		})
	}
}

// The same on H3, with one stream and with datagrams beside it.
func TestPlatformH3SmallMessageBesideAnUpload(t *testing.T) {
	for _, streamOnly := range []bool{true, false} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{streamOnly: streamOnly})
			release := make(chan struct{})
			// written by one writer at a time, and read once all are done
			sent := make(chan byte, 2*uploadTestLargeCount)
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.beforeH3StreamWriteForTest = func() { <-release }
				settings.H3SendLaneObserver = func(message []byte, _ bool) { sent <- message[0] }
			})
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Fatal("the connection was not made")
			}
			done := startTestUploadWithSmallMessage(t, fixture.routes)
			close(release)
			for range 2 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if took := fixture.waitFor(time.Minute, func() bool { return len(sent) == uploadTestLargeCount+1 }); took < 0 {
				t.Fatalf("the line carried %d messages", len(sent))
			}
			order := []byte{}
			for range len(sent) {
				order = append(order, <-sent)
			}
			checkTestUploadOrder(t, order)
		})
	}
}

// A connection may copy a short message out of a large buffer before it writes it. The copy
// gives back the place that the message took.
func TestCopyOfAShortMessageGivesBackItsPlace(t *testing.T) {
	assertMessagePoolOwnership(t)
	places := newSendPlaces(testPhoneSmallSendPlaceCount)
	message := MessagePoolGet(uploadTestLargeByteCount)[:200]
	places.of(ByteCount(len(message))) <- struct{}{}
	if taken := places.takenForTest(); taken != [2]int{0, 1} {
		t.Errorf("a short message has %v places, want a small one", taken)
	}
	compact := MessagePoolCopy(message)
	MessagePoolReturn(message)
	returnLaneMessage(compact, places)
	places.requireFree(t)
}

// A message that came to the connection without a place is written as every other, and the
// connection goes on.
func TestPlatformMessageWithoutAPlaceIsWritten(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	assertMessagePoolOwnership(t)
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
			})
			close(fixture.peerReadResume)
			byteCounts := []int{64, 9000, 64, 9000, 64, 64}
			for _, byteCount := range byteCounts {
				message := MessagePoolGet(byteCount)
				clear(message)
				fixture.send <- message
			}
			for _, byteCount := range byteCounts {
				if err := writeTestSendQueueMessage(fixture.routes, 1, byteCount); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
			if count := int(fixture.payloads.Load()); count != 2*len(byteCounts) {
				t.Errorf("h1plus=%t: %d messages arrived, want %d", h1Plus, count, 2*len(byteCounts))
			}
			testSendPlaces(t, fixture.routes).requireFree(t)
		})
	}
}

// A message keeps its place until its write is done, on every H1 connection.
func TestPlatformH1MessageKeepsItsPlaceUntilItIsWritten(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	assertMessagePoolOwnership(t)
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
			})
			places := testSendPlaces(t, fixture.routes)
			if err := writeTestSendQueueMessage(fixture.routes, 1, 64); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if got := places.takenForTest(); got != [2]int{} {
				t.Errorf("h1plus=%t: a written message has %v places", h1Plus, got)
			}
			if err := writeTestSendQueueMessage(fixture.routes, 2, uploadTestLargeByteCount); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if fixture.client.writesInProgress.Load() != 1 || len(fixture.send) != 0 {
				t.Fatalf("h1plus=%t: the writer is not on the message", h1Plus)
			}
			if err := writeTestSendQueueMessage(fixture.routes, 3, 200); err != nil {
				t.Fatal(err)
			}
			if got := places.takenForTest(); got != [2]int{1, 1} {
				t.Errorf("h1plus=%t: the message being written and the one behind it have %v places, want one each", h1Plus, got)
			}
			close(fixture.peerReadResume)
			synctest.Wait()
			if got := places.takenForTest(); got != [2]int{} || fixture.payloads.Load() != 3 {
				t.Errorf("h1plus=%t: %d messages arrived and %v places are still taken", h1Plus, fixture.payloads.Load(), got)
			}
		})
	}
}

// On an H3 connection a message keeps its place while it waits for its stream and while the
// writer is on it. A datagram is written at once, however many wait for the stream.
func TestPlatformH3MessagesKeepTheirPlacesUntilTheyAreWritten(t *testing.T) {
	for _, streamOnly := range []bool{true, false} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{streamOnly: streamOnly})
			release := make(chan struct{})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				ApplyMobilePlatformTransportMemoryPolicy(settings, mib(32))
				settings.beforeH3StreamWriteForTest = func() { <-release }
			})
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Fatal("the connection was not made")
			}
			places := testSendPlaces(t, fixture.routes)
			sendOne := func(byteCount int, want [2]int) {
				if err := writeTestSendQueueMessage(fixture.routes, 1, byteCount); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if got := places.takenForTest(); got != want {
					t.Errorf("stream only %t: %v places are taken behind %d bytes, want %v", streamOnly, got, byteCount, want)
				}
			}
			sendOne(9000, [2]int{1, 0})
			placeCount := cap(places.small)
			for i := range placeCount - 1 {
				sendOne(3000, [2]int{1, i + 1})
			}
			if streamOnly {
				sendOne(200, [2]int{1, placeCount})
			} else {
				sendOne(200, [2]int{1, placeCount - 1})
			}
			close(release)
			if took := fixture.waitFor(time.Minute, func() bool { return places.takenForTest() == [2]int{} }); took < 0 {
				t.Errorf("stream only %t: %v places are still taken", streamOnly, places.takenForTest())
			}
		})
	}
}

// A connection that ends drops what it had taken, wherever that was.
func TestPlatformEndedConnectionHasNoPlacesTaken(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	assertMessagePoolOwnership(t)
	send := func(t *testing.T, routes *RouteManager) *sendPlaces {
		places := testSendPlaces(t, routes)
		for i := range 1 + cap(places.small) {
			byteCount := 3000
			if i == 0 {
				byteCount = 9000
			}
			if err := writeTestSendQueueMessage(routes, 1, byteCount); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if got := places.takenForTest(); got != [2]int{1, cap(places.small)} {
			t.Fatalf("the held connection has %v places taken, want all", got)
		}
		return places
	}
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(settings *PlatformTransportSettings) {
				settings.EnableH1Plus = h1Plus
			})
			// the peer stops reading behind the first message
			if err := writeTestSendQueueMessage(fixture.routes, 3, 64); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			places := send(t, fixture.routes)
			if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := places.takenForTest(); got != [2]int{} {
				t.Errorf("h1plus=%t: the ended connection has %v places taken", h1Plus, got)
			}
		})
	}
	for _, streamOnly := range []bool{true, false} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{streamOnly: streamOnly})
			release := make(chan struct{})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.beforeH3StreamWriteForTest = func() { <-release }
			})
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Fatal("the connection was not made")
			}
			places := send(t, fixture.routes)
			fixture.cancel()
			close(release)
			if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := places.takenForTest(); got != [2]int{} {
				t.Errorf("stream only %t: the ended connection has %v places taken", streamOnly, got)
			}
		})
	}
}

// With its connection's places taken, a message waits without having chosen that
// connection, and takes another one as soon as it has a place. Each connection delivers what
// it took in the order it was sent.
func TestPlatformMessagesWaitAheadOfTheChoiceOfAConnection(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		stalled := newH1LivenessFixtureWithBackpressure(t, true, time.Hour, func(*PlatformTransportSettings) {})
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
		if int(last) < cap(testSendPlaces(t, stalled.routes).small) {
			t.Fatalf("the stalled connection took %d messages", last)
		}

		waiting := last + 1
		accepted := make(chan error, 1)
		go func() { accepted <- writeTestSendQueueMessage(stalled.routes, waiting, 64) }()
		synctest.Wait()
		select {
		case err := <-accepted:
			t.Fatalf("the message did not wait for a connection with a place: %v", err)
		default:
		}

		// the first connection stays stalled: only another one can take it
		other := newH1LivenessFixtureWithRoutes(t, false, 0, stalled.routes, func(*PlatformTransportSettings) {})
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
				t.Fatalf("message %d found no place beside an idle connection", value)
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

// Packets sent without waiting and without an acknowledgement, as a call's are: once the
// connection's places are taken they wait in the client's own queue ahead of it, in order.
// Those that find that one full too are refused to the sender and counted, and none is lost
// in between.
func TestPlatformSendQueueKeepsPacketsSentWithoutWaiting(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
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
		fixture := newH1LivenessFixtureWithRoutes(t, true, time.Hour, client.RouteManager(), func(*PlatformTransportSettings) {})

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
}

// What a connection claims covers its places, beside the rest.
func TestPlatformClaimsCoverTheSendPlaces(t *testing.T) {
	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(32))
	ApplyMobilePlatformTransportMemoryPolicy(settings, mib(32))
	settings.H1AckPriorityBufferSize = 10
	places := settings.sendPlacesByteCount()
	message := MessagePoolGet(4096)
	defer MessagePoolReturn(message)
	if want := retainedMessageCapacity(16*1024) + testPhoneSmallSendPlaceCount*ByteCount(cap(message)); places != want {
		t.Errorf("the places count %d bytes, want %d", places, want)
	}
	owner := newPlatformH1RetainedBudget(settings)
	base := max(settings.H1BudgetByteCount, settings.h1RetainedScratchMinimum())
	if got, want := settings.H1MemoryReservationByteCount(), base+places+owner.datagrams.byteLimit+owner.receive.byteLimit+owner.control.byteLimit+owner.priority.byteLimit; got != want {
		t.Errorf("an H1 connection claims %d bytes, want %d", got, want)
	}
	if got := settings.h3Ledger().application; got <= places {
		t.Errorf("an H3 connection's queues claim %d bytes, no more than the places", got)
	}
}

// An H1 writer takes nothing from its routes while its socket has no room. The
// synthetic in-memory peer runs in virtual time, so the bounds are the default
// ones and exact.
package connect

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// Stands in for the room in the socket of a synthetic connection.
type testingH1SocketRoom struct {
	stateLock sync.Mutex
	// closed while the socket has room
	free chan struct{}
}

func newTestingH1SocketRoom() *testingH1SocketRoom {
	room := &testingH1SocketRoom{free: make(chan struct{})}
	close(room.free)
	return room
}

func (self *testingH1SocketRoom) state() chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.free
}

func (self *testingH1SocketRoom) use() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.free = make(chan struct{})
}

func (self *testingH1SocketRoom) giveBack() {
	close(self.state())
}

func (self *testingH1SocketRoom) wait(ctx context.Context, maxWait time.Duration) bool {
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-self.state():
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// An H1 connection with the default bounds whose socket has no more room since a
// first payload, which the peer read, and the time of that. A peer that stops
// reads nothing after it until peerReadResume.
func newH1WithoutSocketRoomFixture(t *testing.T, h1Plus bool, peerStops bool) (*h1LivenessFixture, *testingH1SocketRoom, time.Time) {
	t.Helper()
	room := newTestingH1SocketRoom()
	fixture := newH1LivenessFixtureWithBackpressure(t, peerStops, 0, withH1Plus(h1Plus), func(settings *PlatformTransportSettings) {
		defaults := DefaultPlatformTransportSettings()
		settings.ReadTimeout = defaults.ReadTimeout
		settings.WriteTimeout = defaults.WriteTimeout
		settings.PingTimeout = defaults.PingTimeout
		settings.TransportBufferSize = 4
		settings.H1AckPriorityBufferSize = 4
		settings.h1SocketRoomForTest = func(*TcpSocketRoom) func(context.Context, time.Duration) bool {
			return room.wait
		}
	})
	if err := fixture.peer.WriteMessage(websocket.BinaryMessage, nil); err != nil {
		t.Fatal(err)
	}
	// the writer has asked and waits for a message, and asks again after it
	room.use()
	fixture.sendMessage(t, h1PlusOwnedTestMessage(1, 64))
	synctest.Wait()
	if fixture.payloads.Load() != 1 {
		t.Fatal("the peer did not read the first payload")
	}
	return fixture, room, time.Now()
}

func h1CarrierName(h1Plus bool) string {
	if h1Plus {
		return "h1+"
	}
	return "websocket"
}

// Messages stay in their routes while the socket has no room, so an urgent one
// that comes last still goes before the ones that were already waiting.
func TestH1WriterTakesNoMessageWithoutSocketRoom(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture, room, _ := newH1WithoutSocketRoomFixture(t, h1Plus, false)
			priorityRoute, ok := h1AckPriorityRoute(fixture.send)
			if !ok {
				t.Fatal("the connection has no urgent route")
			}
			fixture.sendMessage(t, h1PlusOwnedTestMessage(2, 64))
			fixture.sendMessage(t, h1PlusOwnedTestMessage(3, 64))
			synctest.Wait()
			urgent := h1PlusOwnedTestMessage(4, 64)
			if accepted, _ := fixture.writer.(*MultiRouteSelector).tryWriteH1AckPriorityWithCarrierPreference(urgent, TransportTypeH1, 0); !accepted {
				t.Fatal("the urgent route refused a message")
			}
			// past a ping's time, which waits like every other write
			time.Sleep(2 * fixture.transport.settings.PingTimeout)
			synctest.Wait()
			if len(fixture.send) != 2 || len(priorityRoute) != 1 || fixture.payloads.Load() != 1 || fixture.heartbeats.Load() != 0 {
				t.Errorf("%s: without room %d messages and %d urgent ones wait, and the peer read %d payloads and %d pings, want 2, 1, 1 and 0",
					h1CarrierName(h1Plus), len(fixture.send), len(priorityRoute), fixture.payloads.Load(), fixture.heartbeats.Load())
			}

			room.giveBack()
			synctest.Wait()
			labels := []byte{}
			for _, message := range fixture.payloadMessagesSnapshot() {
				labels = append(labels, message[0])
			}
			if want := []byte{1, 4, 2, 3}; !slices.Equal(labels, want) {
				t.Errorf("%s: the messages arrived in the order %v, want %v", h1CarrierName(h1Plus), labels, want)
			}
			fixture.assertConnected(t)
		})
	}
}

// A line that stands still past the write timeout, as a phone's in a tunnel
// does, keeps its connection: no write is under way, so no write's deadline
// runs. Everything arrives once the line goes on.
func TestH1ConnectionOutlivesALineThatStandsStill(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, h1Plus := range []bool{true, false} {
		for _, standstill := range []time.Duration{12 * time.Second, 20 * time.Second} {
			synctest.Test(t, func(t *testing.T) {
				fixture, room, startTime := newH1WithoutSocketRoomFixture(t, h1Plus, true)
				if settings := fixture.transport.settings; standstill <= settings.WriteTimeout || settings.ReadTimeout <= standstill {
					t.Fatalf("a standstill of %s is not between the write and the read timeout", standstill)
				}
				fixture.sendMessage(t, h1PlusOwnedTestMessage(2, 64))
				time.Sleep(time.Until(startTime.Add(standstill)))
				synctest.Wait()
				if !fixture.transport.IsConnected() {
					t.Errorf("%s: the connection ended within a standstill of %s", h1CarrierName(h1Plus), standstill)
					return
				}

				close(fixture.peerReadResume)
				if err := fixture.peer.WriteMessage(websocket.BinaryMessage, nil); err != nil {
					t.Fatal(err)
				}
				room.giveBack()
				synctest.Wait()
				if payloads := fixture.payloads.Load(); payloads != 2 {
					t.Errorf("%s: %d of 2 payloads arrived after a standstill of %s", h1CarrierName(h1Plus), payloads, standstill)
				}
				fixture.assertConnected(t)
			})
		}
	}
}

// A line that gets no room again ends its connection after a read timeout: when
// the peer is silent, and also when it goes on sending and no longer reads.
func TestH1ConnectionEndsWithoutSocketRoomForAReadTimeout(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, h1Plus := range []bool{true, false} {
		for _, peerSends := range []bool{false, true} {
			var readTimeout, cutOff time.Duration
			synctest.Test(t, func(t *testing.T) {
				fixture, _, startTime := newH1WithoutSocketRoomFixture(t, h1Plus, true)
				readTimeout = fixture.transport.settings.ReadTimeout
				if peerSends {
					for range int(readTimeout/time.Second) - 1 {
						time.Sleep(time.Second)
						if err := fixture.peer.WriteMessage(websocket.BinaryMessage, nil); err != nil {
							break
						}
					}
				}
				cutOff = h1WithdrawnAfter(fixture, startTime, readTimeout)
				if cutOff == readTimeout {
					fixture.assertWithdrawn(t)
				}
			})
			if cutOff != readTimeout {
				t.Errorf("%s: a peer that sends: %t: ended %s after the last room, want exactly %s", h1CarrierName(h1Plus), peerSends, cutOff, readTimeout)
			}
		}
	}
}

// A transport that closes does not wait for its line.
func TestH1TransportClosesWithoutSocketRoom(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, h1Plus := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			fixture, _, startTime := newH1WithoutSocketRoomFixture(t, h1Plus, true)
			fixture.sendMessage(t, h1PlusOwnedTestMessage(2, 64))
			synctest.Wait()
			if err := fixture.transport.CloseAndWait(t.Context()); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(startTime); elapsed != 0 {
				t.Errorf("%s: the transport closed after %s", h1CarrierName(h1Plus), elapsed)
			}
			fixture.assertWithdrawn(t)
		})
	}
}

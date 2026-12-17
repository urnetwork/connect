// Auto's fallback from H1 to H3 and back, with both carriers on fakes: H1 over
// pipes a test opens and closes, H3 on the in-memory network of
// h3_failure_fixture_test.go, all on one virtual clock.
package connect

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// The platform's H1 side: a WebSocket peer of each pipe, while it is up. It
// writes the platform's heartbeat and reads what comes.
type h3FallbackH1 struct {
	t  *testing.T
	up atomic.Bool
	// dials of it, up or down
	dialCount atomic.Int64

	stateLock sync.Mutex
	conns     []net.Conn
}

func (self *h3FallbackH1) dial(ctx context.Context, _ string, _ string) (net.Conn, error) {
	self.dialCount.Add(1)
	if !self.up.Load() {
		return nil, errors.New("connection refused")
	}
	client, server := net.Pipe()
	self.stateLock.Lock()
	self.conns = append(self.conns, client, server)
	self.stateLock.Unlock()
	go self.serve(server)
	return client, nil
}

func (self *h3FallbackH1) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	upgrader := websocket.Upgrader{}
	ws, err := upgrader.Upgrade(&h1LivenessHijackWriter{header: http.Header{}, conn: conn, reader: reader}, request, nil)
	if err != nil {
		return
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(h3FakePeerHeartbeat):
			}
			if ws.WriteMessage(websocket.BinaryMessage, nil) != nil {
				return
			}
		}
	}()
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
	}
}

// Takes H1 down: its live connections end, and dials of it are refused.
func (self *h3FallbackH1) down() {
	self.up.Store(false)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, conn := range self.conns {
		conn.Close()
	}
	self.conns = nil
}

// While H1 can't be dialed Auto carries on H3, which starts its head start
// after H1; once H1 can, it is the carrier again and H3 drains and ends; and
// when H1 is lost, H3 is back, as often as that goes. H3 dials nothing while H1
// carries.
func TestAutoFallsBackToH3AndReturnsToH1(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{})
		h1 := &h3FallbackH1{t: t}
		fixture := newH3FailureFixtureWithMode(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, TransportModeAuto, h1.dial, func(settings *PlatformTransportSettings) {
			settings.EnableH1Plus = false
			settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
		})
		t.Cleanup(h1.down)
		mode := func() TransportMode {
			mode, _ := fixture.transport.activeMode()
			return mode
		}
		took := fixture.waitFor(time.Minute, func() bool { return mode() == TransportModeH3 })
		if took != fixture.settings.ModeInitialDelay+4*h3FailureLatency {
			t.Fatalf("on H3 after %s, want its head start and its dial, %s", took, fixture.settings.ModeInitialDelay+4*h3FailureLatency)
		}
		for round := range 3 {
			// H1 is retried under its own backoff while H3 carries
			time.Sleep(time.Minute)
			h1.up.Store(true)
			if took := fixture.waitFor(3*time.Minute, func() bool { return mode() == TransportModeH1 }); took < 0 || fixture.settings.ReconnectMaxTimeout+time.Second < took {
				t.Fatalf("round %d: back on H1 after %s", round, took)
			}
			if took := fixture.waitFor(3*time.Minute, func() bool {
				conn, _ := peer.last()
				return conn.Context().Err() != nil
			}); took < 0 || fixture.settings.InactiveDrainMaxTimeout+time.Second < took {
				t.Fatalf("round %d: the H3 carrier was left %s", round, took)
			}
			before, _ := network.clientSocketsMade()
			time.Sleep(10 * time.Minute)
			synctest.Wait()
			if after, _ := network.clientSocketsMade(); len(after) != len(before) || mode() != TransportModeH1 {
				t.Fatalf("round %d: %d H3 dials while H1 carried, mode %s", round, len(after)-len(before), mode())
			}
			h1.down()
			if took := fixture.waitFor(3*time.Minute, func() bool { return mode() == TransportModeH3 }); took < 0 || 10*time.Second < took {
				t.Fatalf("round %d: back on H3 after %s", round, took)
			}
		}
	})
}

// A dead UDP path costs an Auto transport on H1 nothing: H1 connects within its
// head start, H3 is never dialed, and the failures H3 meets while H1 is also
// down do not hold H1 back once it can be dialed.
func TestAutoWithADeadUdpPathStaysOnH1(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		newH3FakePeer(t, network, authority, h3FakePeerConfig{})
		network.setRule(func(h3FakePacket) bool { return false })
		h1 := &h3FallbackH1{t: t}
		h1.up.Store(true)
		fixture := newH3FailureFixtureWithMode(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, TransportModeAuto, h1.dial, func(settings *PlatformTransportSettings) {
			settings.EnableH1Plus = false
			settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
		})
		t.Cleanup(h1.down)
		if took := fixture.waitFor(time.Minute, func() bool { return fixture.transport.IsConnected() }); took != 0 {
			t.Fatalf("connected after %s", took)
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if sockets, _ := network.clientSocketsMade(); len(sockets) != 0 {
			t.Fatalf("H3 dials = %d while H1 carried", len(sockets))
		}
		h1.down()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		sockets, _ := network.clientSocketsMade()
		if len(sockets) == 0 || 12 < len(sockets) {
			t.Fatalf("H3 dials = %d in three minutes of a dead path", len(sockets))
		}
		h1.up.Store(true)
		if took := fixture.waitFor(3*time.Minute, func() bool { return fixture.transport.IsConnected() }); took < 0 || fixture.settings.ReconnectMaxTimeout+time.Second < took {
			t.Fatalf("back on H1 after %s, want at most the reconnect cap", took)
		}
	})
}

package connect

// transport_h1_upgrade_wait_test.go -- a platform transport's h1+ upgrade wait
// comes from its own settings (PlatformTransportSettings.H1Upgrade), which its
// dials carry in their context.
//
// A platform too loaded to answer the h1+ upgrade in time, as a test's
// platform on a loaded machine is: with the defaults the transport gives the
// answer up after the probe's wait, falls back to WebSocket and leaves the
// platform an h1+ socket it no longer reads, which a test that takes the
// platform's first socket then mistakes for the connection (the h1+ client
// limit tests under load, 2026-12-08). Without the probe it waits the answer
// out. One transport in a synctest bubble on an in-memory platform, so the
// waits are exact and no wall time passes.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// One dial of a transport on the in-memory platform.
type testingH1UpgradeWaitDial struct {
	// the Upgrade the request asked for
	upgrade     string
	requestTime time.Time
	// when the client closed the socket before the h1+ answer, zero if it did not
	abandonTime time.Time
	// when the platform answered, zero if it did not
	answerTime time.Time
}

// An in-memory platform that answers an h1+ upgrade answerDelay after it read
// the request, unless the client closes the socket first, and a WebSocket
// upgrade at once. Each dial gets a fresh pipe. stateLock guards dials.
type testingH1UpgradeWaitPlatform struct {
	answerDelay time.Duration
	done        chan struct{}
	handlers    sync.WaitGroup
	stateLock   sync.Mutex
	dials       []*testingH1UpgradeWaitDial
}

// Call inside the bubble; the platform's handlers end with the test.
func newTestingH1UpgradeWaitPlatform(t *testing.T, answerDelay time.Duration) *testingH1UpgradeWaitPlatform {
	t.Helper()
	platform := &testingH1UpgradeWaitPlatform{
		answerDelay: answerDelay,
		done:        make(chan struct{}),
	}
	t.Cleanup(func() {
		close(platform.done)
		platform.handlers.Wait()
	})
	return platform
}

// The strategy's dial: a fresh pipe, whose far end the platform serves.
func (self *testingH1UpgradeWaitPlatform) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	client, server := net.Pipe()
	self.handlers.Add(1)
	go func() {
		defer self.handlers.Done()
		defer server.Close()
		self.serve(server)
	}()
	return client, nil
}

// Reads one upgrade request and answers it, then drains the socket until the
// client closes it.
func (self *testingH1UpgradeWaitPlatform) serve(server net.Conn) {
	reader := bufio.NewReader(server)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	dial := &testingH1UpgradeWaitDial{
		upgrade:     request.Header.Get("Upgrade"),
		requestTime: time.Now(),
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.dials = append(self.dials, dial)
	}()
	switch dial.upgrade {
	case H1FramerProtocol:
		// the client writes nothing more before the answer, so the drain ends
		// before it only when the client closes the socket
		closed := make(chan struct{})
		self.handlers.Add(1)
		go func() {
			defer self.handlers.Done()
			defer close(closed)
			io.Copy(io.Discard, reader)
		}()
		select {
		case <-closed:
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				dial.abandonTime = time.Now()
			}()
			return
		case <-self.done:
			return
		case <-time.After(self.answerDelay):
		}
		if _, err := fmt.Fprintf(server, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", H1FramerProtocol); err != nil {
			return
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			dial.answerTime = time.Now()
		}()
		select {
		case <-closed:
		case <-self.done:
		}
	case "websocket":
		upgrader := websocket.Upgrader{}
		if _, err := upgrader.Upgrade(&h1LivenessHijackWriter{header: http.Header{}, conn: server, reader: reader}, request, nil); err != nil {
			return
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			dial.answerTime = time.Now()
		}()
		io.Copy(io.Discard, reader)
	}
}

// The dials so far, in order.
func (self *testingH1UpgradeWaitPlatform) snapshot() []testingH1UpgradeWaitDial {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	dials := make([]testingH1UpgradeWaitDial, 0, len(self.dials))
	for _, dial := range self.dials {
		dials = append(dials, *dial)
	}
	return dials
}

// An h1 transport with h1+ on the platform, with the strategy's defaults and
// the given h1+ upgrade settings. Call inside the bubble.
func newTestingH1UpgradeWaitTransport(t *testing.T, platform *testingH1UpgradeWaitPlatform, upgrade *H1UpgradeSettings) (*PlatformTransport, *H1PlusStats) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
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
	strategySettings.DialContextSettings = &DialContextSettings{
		DialContext: platform.dial,
	}
	strategy := NewClientStrategy(ctx, strategySettings)
	settings := testingDefaultPlatformTransportSettings()
	settings.Log = NewNoopLogger()
	settings.EnableH1Plus = true
	settings.V2H1Auth = true
	settings.H1Upgrade = upgrade
	stats := &H1PlusStats{}
	settings.H1PlusStats = stats
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		NewRouteManagerWithLogger(ctx, "h1-upgrade-wait", NewNoopLogger()),
		"ws://upgrade-wait.example/",
		&ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId()},
		TransportModeH1,
		settings,
	)
	t.Cleanup(func() {
		cancel()
		strategy.Close()
		if err := transport.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return transport, stats
}

// With the defaults the transport gives a slow h1+ answer up after exactly
// the probe's wait, 2.5 s with the strategy's defaults, closes that socket and
// connects over WebSocket: today's probe, and the mechanism of the flake.
func TestPlatformTransportH1UpgradeDefaultsGiveUpASlowAnswer(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const answerDelay = 10 * time.Second
		platform := newTestingH1UpgradeWaitPlatform(t, answerDelay)
		transport, stats := newTestingH1UpgradeWaitTransport(t, platform, DefaultH1UpgradeSettings())
		if !waitPlatformTransportConnected(transport, time.Minute) {
			t.Fatal("the transport did not connect")
		}
		// the platform's handlers have recorded the dials once the bubble is idle
		synctest.Wait()

		dials := platform.snapshot()
		if len(dials) != 2 || dials[0].upgrade != H1FramerProtocol || dials[1].upgrade != "websocket" {
			t.Fatalf("dials %+v, want h1+ then WebSocket", dials)
		}
		if wait := dials[0].abandonTime.Sub(dials[0].requestTime); dials[0].abandonTime.IsZero() || wait != 2500*time.Millisecond {
			t.Fatalf("h1+ socket closed after %s (abandoned %t), want 2.5s", wait, !dials[0].abandonTime.IsZero())
		}
		if !dials[0].answerTime.IsZero() || dials[1].answerTime.IsZero() {
			t.Fatalf("dials %+v, want the WebSocket answered and the h1+ socket closed before its answer", dials)
		}
		if snapshot := stats.Snapshot(); snapshot.Accepted != 0 || snapshot.Fallbacks != 1 || snapshot.FallbackIO != 1 || snapshot.WebSocketSelected != 1 {
			t.Fatalf("stats %+v, want one fallback to WebSocket for the unanswered h1+ upgrade", snapshot)
		}
	})
}

// Without the probe, the h1+ client limit tests' setting, the transport waits
// out the same slow answer and connects over h1+ with its one dial: no
// WebSocket, and no socket left on the platform that the client gave up on.
// The transport's own settings decide it, through its dial context.
func TestPlatformTransportH1UpgradeWithoutProbeWaitsOutASlowAnswer(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const answerDelay = 10 * time.Second
		platform := newTestingH1UpgradeWaitPlatform(t, answerDelay)
		transport, stats := newTestingH1UpgradeWaitTransport(t, platform, testingH1UpgradeWithoutProbe())
		if !waitPlatformTransportConnected(transport, time.Minute) {
			t.Fatal("the transport did not connect")
		}
		// the platform's handlers have recorded the dials once the bubble is idle
		synctest.Wait()

		dials := platform.snapshot()
		if len(dials) != 1 || dials[0].upgrade != H1FramerProtocol {
			t.Fatalf("dials %+v, want one h1+ dial", dials)
		}
		if !dials[0].abandonTime.IsZero() {
			t.Fatalf("the client closed its h1+ socket after %s, before the answer", dials[0].abandonTime.Sub(dials[0].requestTime))
		}
		if wait := dials[0].answerTime.Sub(dials[0].requestTime); wait != answerDelay {
			t.Fatalf("h1+ answered after %s, want %s", wait, answerDelay)
		}
		if snapshot := stats.Snapshot(); snapshot.Accepted != 1 || snapshot.Fallbacks != 0 || snapshot.WebSocketSelected != 0 {
			t.Fatalf("stats %+v, want one h1+ selection", snapshot)
		}
	})
}

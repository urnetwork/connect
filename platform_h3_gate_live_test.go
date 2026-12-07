package connect

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

// A socket that holds what it reads until released, so a dial over it waits
// in its handshake for as long as the test says.
type gateLiveTestHeldConn struct {
	net.PacketConn
	release   <-chan struct{}
	writeOnce sync.Once
	written   chan struct{}
	closeOnce sync.Once
	closed    chan struct{}
}

func (self *gateLiveTestHeldConn) WriteTo(b []byte, address net.Addr) (int, error) {
	self.writeOnce.Do(func() { close(self.written) })
	return self.PacketConn.WriteTo(b, address)
}

func (self *gateLiveTestHeldConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case <-self.release:
	case <-self.closed:
		return 0, nil, net.ErrClosed
	}
	return self.PacketConn.ReadFrom(b)
}

func (self *gateLiveTestHeldConn) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return self.PacketConn.Close()
}

// One h3 waiter's view of the gate: the active owner's mode, and whether it
// was still dialing.
type gateLiveTestView struct {
	activeMode TransportMode
	dialing    bool
}

// A running transport's h3dns dial keeps the gate from a better mode for its
// whole handshake and auth, and its connection until the better mode has
// connected: direct H3 waiting for the gate, as a retrying h3 runner does,
// leaves the dial alone while it is held in its handshake, dials beside the
// connection once runH3 reports it, and ends it only by connecting, with the
// gate its own once runH3 has closed it. The old gate ended the dial at once,
// and then the connection before direct H3's dial.
func TestPlatformH3GateKeepsARunningDnsDialAndConnection(t *testing.T) {
	testPlatformH3GateLive(t, false)
}

// Replays the first route publication between the live-state observation and
// its consumer while the original DNS carrier stays connected.
func TestPlatformH3GateSurvivesFirstDnsRoutePublication(t *testing.T) {
	testPlatformH3GateLive(t, true)
}

// Runs the real loopback handshake, gate and route registration, optionally
// holding first publication until the alongside lease has sampled its state.
func testPlatformH3GateLive(t *testing.T, forceFirstRegistration bool) {
	old := MemoryBudget()
	defer SetMemoryBudget(old)
	SetMemoryBudget(mib(32))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	port, serverErrors := newMobileMemoryQuicEcho(t, ctx, TransportModeH3Dns)
	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(20))
	settings.AltUrl = fmt.Sprintf("https://127.0.0.1:%d", port)
	settings.DnsPort, settings.H3Port = port, port
	settings.DnsTlds = [][]byte{[]byte("memory.example.")}
	settings.QuicTlsConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"memory-matrix"}} // loopback-only fixture
	settings.ModeInitialDelay = 0
	settings.PingTimeout = 30 * time.Second
	// keep the default preferences, where h3 is better than h3dns, rather
	// than an h3 target's h1 fallback ranking
	settings.H3BudgetFallbackTimeout = -1
	releaseReads := make(chan struct{})
	releaseReadsOnce := sync.OnceFunc(func() { close(releaseReads) })
	defer releaseReadsOnce()
	type opened struct {
		conn *gateLiveTestHeldConn
		ctx  context.Context
	}
	openedConns := make(chan opened, 8)
	settings.H3PacketConnFactory = func(dialCtx context.Context) (net.PacketConn, error) {
		raw, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		conn := &gateLiveTestHeldConn{
			PacketConn: raw,
			release:    releaseReads,
			written:    make(chan struct{}),
			closed:     make(chan struct{}),
		}
		select {
		case openedConns <- opened{conn: conn, ctx: dialCtx}:
		default:
		}
		return conn, nil
	}
	strategy := NewClientStrategyWithDefaults(ctx)
	defer strategy.Close()
	routeManager := NewRouteManager(ctx, "h3-gate-live")
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, routeManager, "https://127.0.0.1",
		&ClientAuth{ByJwt: "gate", InstanceId: NewId(), AppVersion: "test"}, TransportModeH3Dns, settings)
	if !transport.isBetterMode(TransportModeH3, TransportModeH3Dns) {
		t.Fatal("the transport does not rank h3 above h3dns")
	}
	defer func() {
		releaseReadsOnce()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if err := transport.CloseAndWait(cleanupCtx); err != nil {
			t.Error(err)
		}
	}()

	var dial opened
	select {
	case dial = <-openedConns:
	case err := <-serverErrors:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("the h3dns dial opened no socket")
	}
	select {
	case <-dial.conn.written:
	case <-ctx.Done():
		t.Fatal("the h3dns dial sent no ClientHello")
	}

	gate := transport.h3Gate
	views := make(chan gateLiveTestView, 64)
	func() {
		gate.mutex.Lock()
		defer gate.mutex.Unlock()
		gate.waitingForTest = func(mode TransportMode) {
			if mode != TransportModeH3 {
				return
			}
			gate.mutex.Lock()
			defer gate.mutex.Unlock()
			view := gateLiveTestView{activeMode: TransportModeNone}
			if gate.active != nil {
				view = gateLiveTestView{activeMode: gate.active.mode, dialing: gate.active.dialing}
			}
			select {
			case views <- view:
			default:
			}
		}
	}()
	directAcquired := acquirePlatformH3GateTest(ctx, gate, TransportModeH3)
	var view gateLiveTestView
	select {
	case view = <-views:
	case <-ctx.Done():
		t.Fatal("direct H3 never waited for the gate")
	}
	if view.activeMode != TransportModeH3Dns || !view.dialing {
		t.Fatalf("direct H3 waited on %+v, want the dialing h3dns owner", view)
	}
	if dial.ctx.Err() != nil {
		t.Fatal("a waiting better mode ended the h3dns dial in its handshake")
	}

	var direct *platformH3GateTestLease
	isConnected := transport.IsConnected
	observedFirstRegistration := false
	if forceFirstRegistration {
		// The gate grants the alongside lease before route publication takes
		// this lock. Hold it while the DNS handshake is still blocked so
		// the first read observes the real carrier before registration.
		routeManager.transportUpdateLock.Lock()
		releasePublication := sync.OnceFunc(routeManager.transportUpdateLock.Unlock)
		defer releasePublication()
		isConnected = func() bool {
			connected := transport.IsConnected()
			if observedFirstRegistration {
				return connected
			}
			if connected || transport.EverConnected() || dial.ctx.Err() != nil || direct.ctx.Err() != nil {
				t.Fatal("first DNS publication control did not start with a live unregistered carrier")
			}
			releasePublication()
			waitGateLiveTestRegistration(t, ctx, dial.ctx, transport, serverErrors, transport.IsConnected)
			if !transport.IsConnected() || !transport.EverConnected() || dial.ctx.Err() != nil || direct.ctx.Err() != nil {
				t.Fatal("first DNS publication control lost the original carrier or alongside lease")
			}
			observedFirstRegistration = true
			t.Log("H3 DNS first publication witnessed: live_before=false ever_before=false live_after=true ever_after=true same_dial_live=true")
			return connected
		}
	}

	// the handshake and the auth complete; runH3 reports the connection, and
	// direct H3 dials beside it, which leaves it alone
	releaseReadsOnce()
	select {
	case direct = <-directAcquired:
	case err := <-serverErrors:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("direct H3 never dialed beside the connected h3dns carrier")
	}
	defer direct.release()

	// The gate grants the waiting lease after handshake and auth, while
	// DNS route registration runs afterward. Observe that registration
	// before exercising the alongside lease or simulating its success.
	waitGateLiveTestRegistration(t, ctx, dial.ctx, transport, serverErrors, isConnected)
	if dial.ctx.Err() != nil {
		t.Fatal("direct H3 ended the connected h3dns carrier for its dial")
	}
	if !isConnected() {
		t.Fatal("the h3dns connection was lost beside direct H3's dial")
	}

	// direct H3 connects: the h3dns carrier closes, its runner releases the
	// gate, and direct H3 has it
	direct.connected()
	if dial.ctx.Err() == nil {
		t.Fatal("direct H3 took the gate from an h3dns carrier that was not ended")
	}
	func() {
		gate.mutex.Lock()
		defer gate.mutex.Unlock()
		if gate.active == nil || gate.active.mode != TransportModeH3 || gate.beside != nil {
			t.Errorf("the gate after the takeover: active=%+v beside=%+v", gate.active, gate.beside)
		}
	}()
	if forceFirstRegistration {
		if !observedFirstRegistration {
			t.Fatal("first DNS publication control did not observe registration")
		}
		t.Log("H3 DNS first publication control completed direct takeover")
	}
}

// Waits for the original DNS dial to register. Subscribe before sampling so
// a notification concurrent with the read cannot be missed.
func waitGateLiveTestRegistration(
	t *testing.T,
	ctx context.Context,
	dialCtx context.Context,
	transport *PlatformTransport,
	serverErrors <-chan error,
	isConnected func() bool,
) {
	t.Helper()
	for {
		connected := transport.ConnectedNotify()
		if isConnected() {
			return
		}
		select {
		case <-connected:
		case <-dialCtx.Done():
			t.Fatal("the h3dns carrier ended before registering its routes")
		case err := <-serverErrors:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("the h3dns carrier did not register its routes")
		}
	}
}

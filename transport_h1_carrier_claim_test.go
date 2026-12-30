package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go"
	"github.com/urnetwork/quic-go/http3"

	"github.com/urnetwork/connect/protocol"
)

// A platform on loopback that only a QUIC carrier extender on loopback reaches,
// and a phone's transports to it: the settings and the budget of a 32 MiB
// device.
type h1CarrierClaimFixture struct {
	settings       *PlatformTransportSettings
	clientStrategy *ClientStrategy
	platformUrl    string
	// a dial that uses no extender reaches the platform too
	directRoute atomic.Bool

	stateLock  sync.Mutex
	relayConns []net.Conn
	workers    sync.WaitGroup
}

// A strategy with direct dialers tries them too, which fail until directRoute.
func newH1CarrierClaimFixture(t *testing.T, direct bool) *h1CarrierClaimFixture {
	t.Helper()
	self := &h1CarrierClaimFixture{}

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	platform := newTestingLoopbackHttpServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}), true)
	platformAddr := platform.Listener.Addr().String()
	self.platformUrl = "wss://" + platformAddr

	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	extender := &http3.Server{
		TLSConfig: http3.ConfigureTLSConfig(&tls.Config{Certificates: []tls.Certificate{closingCarrierTestCertificate(t)}}),
		Handler:   http.HandlerFunc(self.relay),
	}
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		extender.Serve(packetConn)
	}()

	target := mib(32)
	self.settings = testingDefaultPlatformTransportSettingsWithMemoryTarget(target)
	ApplyMobilePlatformTransportMemoryPolicy(self.settings, target)
	self.settings.H1AckPriorityBufferSize = phoneTestAckPriorityBufferSize
	self.settings.PlatformTransportBudget = NewMobilePlatformTransportBudgetForMemoryTarget(target)
	self.settings.EnableH1Plus = false
	self.settings.Log = NewNoopLogger()

	strategySettings := DefaultClientStrategySettings()
	strategySettings.EnableNormal = direct
	strategySettings.EnableResilient = false
	strategySettings.ExtenderConfigs = []*ExtenderConfig{{
		Profile: ExtenderProfile{
			ConnectMode: ExtenderConnectModeQuic,
			Port:        packetConn.LocalAddr().(*net.UDPAddr).Port,
		},
		Ip: netip.MustParseAddr("127.0.0.1"),
	}}
	strategySettings.ConnectSettings.TlsConfig = &tls.Config{InsecureSkipVerify: true}
	strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			if addr == platformAddr && !self.directRoute.Load() {
				return nil, errors.New("the platform is not routable on this network")
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	self.clientStrategy = NewClientStrategy(ctx, strategySettings)

	t.Cleanup(func() {
		self.clientStrategy.Close()
		cancel()
		self.closeRelayConns()
		extender.Close()
		packetConn.Close()
		self.workers.Wait()
		platform.CloseClientConnections()
		platform.Close()
	})
	return self
}

// Serves one carrier's request, and relays the stream that follows it to the
// destination its header names.
func (self *h1CarrierClaimFixture) relay(w http.ResponseWriter, r *http.Request) {
	headerBytes := make([]byte, r.ContentLength)
	if _, err := io.ReadFull(r.Body, headerBytes); err != nil {
		return
	}
	header := &protocol.ExtenderHeader{}
	if err := ProtoUnmarshal(headerBytes, header); err != nil {
		return
	}
	destination, err := net.DialTimeout("tcp", net.JoinHostPort(header.DestinationHost, strconv.Itoa(int(header.DestinationPort))), 5*time.Second)
	if err != nil {
		return
	}
	defer destination.Close()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.relayConns = append(self.relayConns, destination)
	}()
	frameBytes, err := ExtenderResponseFrame(DefaultExtenderFormatSettings(), &protocol.ExtenderResponse{})
	if err != nil {
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write(frameBytes)
	stream := w.(http3.HTTPStreamer).HTTPStream()
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(destination, stream)
		destination.Close()
	}()
	io.Copy(stream, destination)
	stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
	stream.Close()
	<-done
}

// Breaks every relayed connection, and forgets them.
func (self *h1CarrierClaimFixture) closeRelayConns() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, conn := range self.relayConns {
		conn.Close()
	}
	self.relayConns = nil
}

func (self *h1CarrierClaimFixture) newTransport(t *testing.T, name string) *PlatformTransport {
	t.Helper()
	transport := NewPlatformTransportWithTargetMode(
		t.Context(),
		self.clientStrategy,
		NewRouteManager(t.Context(), name),
		self.platformUrl,
		&ClientAuth{ByJwt: "testing", InstanceId: NewId(), AppVersion: "testing"},
		TransportModeH1,
		self.settings,
	)
	t.Cleanup(transport.Close)
	return transport
}

func connectedTransportCount(transports []*PlatformTransport) (count int) {
	for _, transport := range transports {
		if transport.IsConnected() {
			count += 1
		}
	}
	return
}

// A phone behind a QUIC extender opens 12 transports, whose h1 claims alone fill
// its 8 MiB: as many connect as h1 and a carrier fit, which is 4. Before, no
// carrier fit beside the 12 claims, every dial was refused, and nothing
// connected.
func TestTransportsBehindAnExtenderGetTheMemoryOfTheirCarriers(t *testing.T) {
	fixture := newH1CarrierClaimFixture(t, false)
	transports := []*PlatformTransport{}
	for i := range 12 {
		transports = append(transports, fixture.newTransport(t, strconv.Itoa(i)))
	}
	if !waitForCondition(10*time.Second, func() bool {
		return 4 <= connectedTransportCount(transports)
	}) {
		t.Fatalf("%d of 12 transports connected, want 4: %+v", connectedTransportCount(transports), fixture.settings.PlatformTransportBudget.Stats())
	}
	if stats := fixture.settings.PlatformTransportBudget.Stats(); stats.TotalByteCount < stats.UsedByteCount {
		t.Fatalf("the budget is overdrawn: %+v", stats)
	}
}

// The connections of 4 transports that hold every place break at once, while a
// fifth waits: each of the 4 connects again, and the fifth takes no place in
// between.
func TestTransportsBehindAnExtenderKeepTheirPlacesAcrossABreak(t *testing.T) {
	fixture := newH1CarrierClaimFixture(t, false)
	connections := observeTestingTransportConnections(fixture.settings)
	transports := []*PlatformTransport{}
	for i := range 4 {
		transports = append(transports, fixture.newTransport(t, strconv.Itoa(i)))
	}
	if !waitForCondition(10*time.Second, func() bool {
		return connectedTransportCount(transports) == 4
	}) {
		t.Fatalf("%d of 4 transports connected: %+v", connectedTransportCount(transports), fixture.settings.PlatformTransportBudget.Stats())
	}
	waiter := fixture.newTransport(t, "waiter")
	if !waitForCondition(10*time.Second, waiter.IsWaitingForBudget) {
		t.Fatalf("the fifth transport does not wait: %+v", fixture.settings.PlatformTransportBudget.Stats())
	}

	fixture.closeRelayConns()
	if !waitForCondition(20*time.Second, func() bool {
		return 8 <= connections.Value().connected && connectedTransportCount(transports) == 4
	}) {
		t.Fatalf("%d of 4 transports connected again: %+v %+v", connectedTransportCount(transports), connections.Value(), fixture.settings.PlatformTransportBudget.Stats())
	}
	if waiter.IsConnected() || connections.Value().connected != 8 {
		t.Fatalf("the fifth transport took a place: %+v", connections.Value())
	}

	// and the place of a transport that closes is the fifth's
	transports[0].Close()
	if !waitForCondition(10*time.Second, waiter.IsConnected) {
		t.Fatalf("the fifth transport did not get the closed one's place: %+v", fixture.settings.PlatformTransportBudget.Stats())
	}
}

// Extenders are all that five transports may use, and there is memory for four. The
// four connections break at once, and the extender does not answer for a while, so
// each redial fails. For H1CarrierPlaceTimeout the four keep their memory all the
// same, and are connected again when the extender is back. When it stays away for
// longer, the fifth has a turn.
func TestATransportKeepsItsPlaceWhileItsRedialsFail(t *testing.T) {
	const count, placeCount = 5, 4
	for _, outage := range []struct {
		duration time.Duration
		keeps    bool
	}{
		{duration: 30 * time.Second, keeps: true},
		{duration: 5 * time.Minute},
	} {
		options := leaseTestDeviceOptions{transportCount: count, relayedCount: count, extenderOnlyCount: count, h1Only: true}
		options.start = func(device *leaseTestDevice) { device.extenderWorks.Store(true) }
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			allPlaces := func() bool { return device.extenderCarrierCount() == placeCount }
			device.wait(t, "the extender carries four", time.Minute, allPlaces)
			waiting := slices.IndexFunc(device.transports, func(transport *PlatformTransport) bool {
				return !transport.h1BudgetReservation.IsAcquired()
			})
			if waiting < 0 {
				t.Fatalf("no transport waits: %+v", device.budget.Stats())
			}

			device.extenderWorks.Store(false)
			dialCount := device.extenderDialCount.Load()
			device.h1Front.drop()
			hadTurn := false
			watch := func(until func() bool) {
				for !until() {
					hadTurn = hadTurn || device.transports[waiting].h1BudgetReservation.IsAcquired()
					time.Sleep(10 * time.Millisecond)
				}
			}
			endTime := time.Now().Add(outage.duration)
			watch(func() bool { return !time.Now().Before(endTime) })
			// each of the four dials again only after its first redial failed
			if redialCount := device.extenderDialCount.Load() - dialCount; redialCount < 2*placeCount {
				t.Fatalf("%d redials in %s, want at least %d", redialCount, outage.duration, 2*placeCount)
			}
			if outage.keeps {
				device.extenderWorks.Store(true)
				endTime = time.Now().Add(20 * time.Second)
				watch(func() bool { return allPlaces() || !time.Now().Before(endTime) })
				if !allPlaces() {
					t.Errorf("the extender carries %d transports again, want %d: %+v", device.extenderCarrierCount(), placeCount, device.budget.Stats())
				}
			}
			if hadTurn == outage.keeps {
				t.Errorf("the extender does not answer for %s, and the transport that waits had a turn: %t", outage.duration, hadTurn)
			}
		})
	}
}

// A transport that can also connect without an extender does not wait for its
// carrier's memory alone: it dials with h1 after a while, and connects once the
// direct route is there.
func TestATransportThatWaitsForACarrierStillDialsDirectly(t *testing.T) {
	fixture := newH1CarrierClaimFixture(t, true)
	fixture.settings.ReconnectTimeout = 100 * time.Millisecond
	budget := fixture.settings.PlatformTransportBudget
	h1ByteCount := fixture.settings.H1MemoryReservationByteCount()
	other := budget.register(platformTransportBudgetExtender, budget.Stats().TotalByteCount-h1ByteCount-1, false)
	if !other.TryAcquire() {
		t.Fatal("the budget is not free")
	}
	defer other.Release()
	transport := fixture.newTransport(t, "transport")
	if !waitForCondition(10*time.Second, transport.IsWaitingForBudget) {
		t.Fatalf("the transport does not wait for its carrier: %+v", budget.Stats())
	}
	fixture.directRoute.Store(true)
	if !waitForCondition(10*time.Second, transport.IsConnected) {
		t.Fatalf("the transport did not connect directly: %+v", budget.Stats())
	}
}

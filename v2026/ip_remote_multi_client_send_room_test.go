package connect

// ip_remote_multi_client_send_room_test.go -- a window's exit through packets
// that the system had no room for (transport_send_room.go), with both limits
// that meet there: the one that ends a connection whose every packet is refused,
// and the short send-ack lifetime that ends an exit while the platform's
// heartbeats show the device's link delivers.
//
// The connection used to end at the first refused packet, and with it the exit's
// clock. Since it goes on, an exit whose last acknowledgement was some seconds
// old when the queue filled ran out of its 12 s before the connection ended: the
// heartbeats go on arriving, so its silence read as its own. Its tcp flows were
// reset, an upload included, though its provider was there all along.
//
// The tests run a real multi client over an in-process provider (the rerace
// harness) through a device link at a 1.5 s round trip with heartbeats every
// 5 s, in synctest time. The refusals are injected. The connection's limit is
// DatagramRoomLimit's, whose datagramRoomLimit stands for quic-go's own
// sendNoRoomLimit: both are 5 s, and quic-go tests its own. Every id and address
// is synthetic.

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// What becomes of the packets a device writes to its platform connections.
type sendRoomTestQueue int

const (
	// they leave
	sendRoomTestQueueOpen sendRoomTestQueue = iota
	// the interface's queue takes them, and the link does not move
	sendRoomTestQueueStandsStill
	// the system refuses them: the queue is full
	sendRoomTestQueueFull
)

// The device's interface queue under the platform connections of a harness's
// window clients (reraceDeviceLink.uplinkWrite). A refused packet is lost and
// noted, and a connection refused every packet for datagramRoomLimit ends; its
// carrier connects again once there is room. Safe for concurrent use.
type sendRoomTestUplink struct {
	link *reraceDeviceLink

	stateLock sync.Mutex
	queue     sendRoomTestQueue
	// how many packets of an open queue are still to be refused
	refuseNext int
	limits     map[*reraceLinkCarrier]*DatagramRoomLimit
	refusedAt  []time.Time
	endedAt    []time.Time
}

func (self *sendRoomTestUplink) set(queue sendRoomTestQueue) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.queue = queue
}

func (self *sendRoomTestUplink) refuse(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refuseNext = count
}

// Whether a packet of carrier finds no room now, which its send room notes.
func (self *sendRoomTestUplink) refuses(carrier *reraceLinkCarrier) bool {
	refused := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.queue != sendRoomTestQueueFull {
			if self.refuseNext == 0 {
				return false
			}
			self.refuseNext -= 1
		}
		self.refusedAt = append(self.refusedAt, time.Now())
		return true
	}()
	if refused {
		self.sendRoom(carrier).noteRefused()
	}
	return refused
}

func (self *sendRoomTestUplink) sendRoom(carrier *reraceLinkCarrier) *carrierSendRoom {
	self.link.stateLock.Lock()
	defer self.link.stateLock.Unlock()
	return carrier.sendRoom
}

// The limit of carrier's current connection.
func (self *sendRoomTestUplink) limit(carrier *reraceLinkCarrier) *DatagramRoomLimit {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	limit := self.limits[carrier]
	if limit == nil {
		limit = NewDatagramRoomLimit(
			func([]byte, netip.AddrPort) error {
				if self.refuses(carrier) {
					return natWriteRoomTestNoRoom()
				}
				return nil
			},
			func(error) { self.end(carrier) },
		)
		self.limits[carrier] = limit
	}
	return limit
}

// Implements reraceDeviceLink.uplinkWrite.
func (self *sendRoomTestUplink) write(carrier *reraceLinkCarrier, frame []byte) bool {
	limit := self.limit(carrier)
	if self.refuses(carrier) {
		limit.Refused(natWriteRoomTestNoRoom(), frame, netip.AddrPort{})
		return true
	}
	limit.Passed()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.queue == sendRoomTestQueueStandsStill
}

// A small packet of each connection gets through the full queue, as an
// acknowledgement or a keepalive does.
func (self *sendRoomTestUplink) passOne() {
	limits := func() []*DatagramRoomLimit {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		limits := []*DatagramRoomLimit{}
		for _, limit := range self.limits {
			limits = append(limits, limit)
		}
		return limits
	}()
	for _, limit := range limits {
		limit.Passed()
	}
}

// Ends carrier's connection: its routes leave and its heartbeats stop. It is
// dialed again once there is room.
func (self *sendRoomTestUplink) end(carrier *reraceLinkCarrier) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.limits, carrier)
		self.endedAt = append(self.endedAt, time.Now())
	}()
	func() {
		self.link.stateLock.Lock()
		defer self.link.stateLock.Unlock()
		carrier.dead = true
		self.link.notifyWithLock()
	}()
	carrier.setUp(false)
	go func() {
		for self.full() {
			select {
			case <-carrier.ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		self.link.redial(carrier)
	}()
}

func (self *sendRoomTestUplink) full() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.queue == sendRoomTestQueueFull
}

// When packets were refused, and when connections ended.
func (self *sendRoomTestUplink) times() (refusedAt []time.Time, endedAt []time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Time{}, self.refusedAt...), append([]time.Time{}, self.endedAt...)
}

// One exit with the app's exit timers behind a device link with heartbeats and
// an interface queue, and a tcp flow that uploads through it.
type sendRoomTestUpload struct {
	t       *testing.T
	uplink  *sendRoomTestUplink
	harness *reraceHarness
	exit    *multiClientChannel
	tcp     *IpPath
	offset  uint32
	// the segments the tunnel took
	segments []string
	// when the exit last acknowledged, as the queue changes
	heardAt time.Time
}

// hold, when set, is the provider's.
func newSendRoomTestUpload(t *testing.T, hold *reraceProviderHold) *sendRoomTestUpload {
	t.Helper()
	link := newReraceDeviceLink(linkOutageTestRtt)
	link.heartbeatInterval = carrierHeartbeatTestInterval
	uplink := &sendRoomTestUplink{
		link:   link,
		limits: map[*reraceLinkCarrier]*DatagramRoomLimit{},
	}
	link.uplinkWrite = uplink.write
	harness := newReraceHarnessWithLink(t, []reraceExitSpec{
		{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts, providerHold: hold},
	}, exitStallWindowSettings(1, func(settings *MultiClientSettings) {
		settings.AckTimeout = linkOutageTestAckTimeout
		settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
	}), nil, link)
	upload := &sendRoomTestUpload{
		t:       t,
		uplink:  uplink,
		harness: harness,
		exit:    harness.channel("a"),
		tcp:     exitStallFlow(1, 47001, 443),
	}
	if _, _, ok := harness.connect(upload.tcp); !ok || harness.boundTo(upload.tcp) != upload.exit {
		t.Fatal("the tcp flow did not connect through the exit")
	}
	harness.sleep(3 * carrierHeartbeatTestInterval)
	first := "the first segment"
	upload.heardAt = linkOutageTestEcho(t, harness, upload.tcp, 0, []byte(first))
	upload.offset = uint32(len(first))
	return upload
}

// Uploads a segment every 500 ms until elapsed after the exit was last heard,
// the first at once. each, when set, runs before every segment.
func (self *sendRoomTestUpload) sendUntil(elapsed time.Duration, each func()) {
	self.t.Helper()
	for time.Since(self.heardAt) < elapsed {
		if each != nil {
			each()
		}
		segment := fmt.Sprintf("segment %d.", len(self.segments))
		next := time.Now().Add(500 * time.Millisecond)
		if self.harness.send(reraceSegment(self.tcp, self.offset, []byte(segment))) {
			self.segments = append(self.segments, segment)
			self.offset += uint32(len(segment))
		}
		self.harness.sleep(time.Until(next))
	}
}

func (self *sendRoomTestUpload) exitLeft() bool {
	return exitStallChannel(self.harness, "a") != self.exit || self.exit.IsDone()
}

// The exit is still there and has the flow, and its provider got every segment.
func (self *sendRoomTestUpload) expectSurvived(what string) {
	self.t.Helper()
	if self.exitLeft() {
		_, err := self.exit.WindowStats()
		self.t.Fatalf("%s: the exit left: %v", what, err)
	}
	if exitStallResetDelivered(self.harness, self.tcp) {
		self.t.Errorf("%s: the app got a reset for the upload", what)
	}
	if got := self.harness.boundTo(self.tcp); got != self.exit {
		self.t.Errorf("%s: the upload is on %s, want its exit", what, exitStallName(self.harness, got))
	}
	received := map[string]bool{}
	for _, packet := range self.harness.exit("a").received(self.tcp) {
		received[string(packet.payload)] = true
	}
	for _, segment := range self.segments {
		if !received[segment] {
			self.t.Errorf("%s: %q never reached the provider", what, segment)
		}
	}
}

// The exit, whose provider is gone, is there until the short margin before
// elapsed after it was last heard, and gone just after.
func (self *sendRoomTestUpload) expectLeavesAt(elapsed time.Duration, each func()) {
	self.t.Helper()
	self.sendUntil(elapsed-time.Second, each)
	if self.exitLeft() {
		_, err := self.exit.WindowStats()
		self.t.Fatalf("the exit left before %s, %s after it was last heard: %v", elapsed, time.Since(self.heardAt), err)
	}
	self.sendUntil(elapsed+exitStallTestSettle, each)
	if !self.exitLeft() {
		self.t.Fatalf("the exit was still there %s after it was last heard, want it gone at %s", time.Since(self.heardAt), elapsed)
	}
	if !exitStallResetDelivered(self.harness, self.tcp) {
		self.t.Error("the app got no reset for the flow of the gone exit")
	}
}

// The link stands still, then the queue fills, silence after the exit was last
// heard, and stays full. Every packet is refused from then while the heartbeats
// go on arriving. The connection must end first, at its own limit, and the exit
// outlive it: over the next connection the upload goes on where it stopped.
func sendRoomTestQueueStaysFull(t *testing.T, silence time.Duration) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		upload := newSendRoomTestUpload(t, nil)
		upload.uplink.set(sendRoomTestQueueStandsStill)
		upload.sendUntil(silence, nil)
		upload.uplink.set(sendRoomTestQueueFull)
		upload.sendUntil(silence+datagramRoomLimit+time.Second, nil)
		upload.uplink.set(sendRoomTestQueueOpen)
		upload.sendUntil(silence+30*time.Second, nil)
		upload.harness.sleep(2 * linkOutageTestRtt)

		what := fmt.Sprintf("last heard %s before the queue filled", silence)
		refusedAt, endedAt := upload.uplink.times()
		if len(refusedAt) == 0 || len(endedAt) != 1 {
			t.Fatalf("%s: %d packets refused and %d connections ended, want some and one", what, len(refusedAt), len(endedAt))
		}
		if elapsed := refusedAt[0].Sub(upload.heardAt); elapsed < silence || silence+500*time.Millisecond < elapsed {
			t.Fatalf("%s: the first packet was refused %s after the exit was heard", what, elapsed)
		}
		if elapsed := endedAt[0].Sub(refusedAt[0]); elapsed != datagramRoomLimit {
			t.Errorf("%s: the connection ended %s after the first refusal, want %s", what, elapsed, datagramRoomLimit)
		}
		upload.expectSurvived(what)
	})
}

// The connection's limit alone is short enough here: 3 s and the 5 s of the limit
// are inside the exit's 12 s. With a limit of 10 s the exit left first.
func TestWindowExitOutlivesAFullQueueLastHeard3sBefore(t *testing.T) {
	sendRoomTestQueueStaysFull(t, 3*time.Second)
}

// As above, closer: 6 s and 5 s.
func TestWindowExitOutlivesAFullQueueLastHeard6sBefore(t *testing.T) {
	sendRoomTestQueueStaysFull(t, 6*time.Second)
}

// Here the exit's 12 s pass before the connection can end. They count from the
// last refusal instead.
func TestWindowExitOutlivesAFullQueueLastHeard11sBefore(t *testing.T) {
	sendRoomTestQueueStaysFull(t, 11*time.Second)
}

// Small packets get through the full queue every 2 s, so the connection never
// ends, and none of the upload does. The exit was last heard 3 s before, and the
// queue has room again at 15 s: past the exit's 12 s, which count from the last
// refusal.
func TestWindowExitOutlivesAQueueThatPassesOnlySmallPackets(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		upload := newSendRoomTestUpload(t, nil)
		upload.uplink.set(sendRoomTestQueueStandsStill)
		upload.sendUntil(3*time.Second, nil)
		upload.uplink.set(sendRoomTestQueueFull)
		upload.sendUntil(15*time.Second, upload.passEvery(2*time.Second))
		upload.uplink.set(sendRoomTestQueueOpen)
		upload.sendUntil(40*time.Second, nil)
		upload.harness.sleep(2 * linkOutageTestRtt)
		if _, endedAt := upload.uplink.times(); len(endedAt) != 0 {
			t.Fatalf("%d connections ended, want none: a packet got through every 2 s", len(endedAt))
		}
		upload.expectSurvived("only small packets got through for 12 s")
	})
}

// Passes one small packet at most every interval, for sendUntil.
func (self *sendRoomTestUpload) passEvery(interval time.Duration) func() {
	var passedAt time.Time
	return func() {
		if interval <= time.Since(passedAt) {
			passedAt = time.Now()
			self.uplink.passOne()
		}
	}
}

// A provider that is gone, behind a device whose queue refuses every packet of
// the upload but passes small ones, leaves with its full 30 s: the refusals hold
// only its short bound.
func TestWindowDeadExitLeavesAtItsFullBoundThroughRefusals(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		t.Cleanup(func() { hold.set(false) })
		upload := newSendRoomTestUpload(t, hold)
		hold.set(true)
		upload.uplink.set(sendRoomTestQueueFull)
		upload.expectLeavesAt(linkOutageTestAckTimeout, upload.passEvery(2*time.Second))
		if _, endedAt := upload.uplink.times(); len(endedAt) != 0 {
			t.Fatalf("%d connections ended, want none", len(endedAt))
		}
	})
}

// A provider that is gone and one refused packet: the exit leaves 12 s after the
// refusal.
func TestWindowDeadExitLeavesAtItsShortBoundAfterOneRefusal(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		t.Cleanup(func() { hold.set(false) })
		upload := newSendRoomTestUpload(t, hold)
		hold.set(true)
		upload.sendUntil(5*time.Second, nil)
		upload.uplink.refuse(1)
		upload.sendUntil(6*time.Second, nil)
		refusedAt, _ := upload.uplink.times()
		if len(refusedAt) != 1 {
			t.Fatalf("%d packets were refused, want one", len(refusedAt))
		}
		upload.expectLeavesAt(refusedAt[0].Sub(upload.heardAt)+linkOutageTestWarmAckTimeout, nil)
	})
}

// A provider that is gone and no refused packet: the exit leaves at its short
// bound, as before the connection kept a send room.
func TestWindowDeadExitLeavesAtItsShortBoundWithoutARefusal(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		t.Cleanup(func() { hold.set(false) })
		upload := newSendRoomTestUpload(t, hold)
		hold.set(true)
		upload.expectLeavesAt(linkOutageTestWarmAckTimeout, nil)
	})
}

// An h1 connection beside the refused one, as for 30 to 60 s after h3 connects.
// It is never refused, and while it was registered the end of the h3 connection
// restarted no clock: the exit of a gone provider leaves at its short bound,
// however often the other connection is refused. Only the receive side of the h1
// connection is there, which makes it a carrier.
func TestWindowDeadExitLeavesAtItsShortBoundWithH1BesideRefusals(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		hold := newReraceProviderHold()
		t.Cleanup(func() { hold.set(false) })
		upload := newSendRoomTestUpload(t, hold)
		routeManager := upload.exit.client.RouteManager()
		routeManager.UpdateTransportWithProperties(
			NewReceiveGatewayTransport(),
			[]Route{make(chan []byte)},
			TransferCarrierProperties{sendRoom: newCarrierSendRoom(routeManager)},
		)
		hold.set(true)
		upload.uplink.set(sendRoomTestQueueFull)
		upload.expectLeavesAt(linkOutageTestWarmAckTimeout, upload.passEvery(2*time.Second))
	})
}

// A refusal counts once every registered carrier has been refused, and then from
// the oldest of their last refusals. A carrier that joins or leaves takes nothing
// back.
func TestCarriersRefusedAtNeedsEveryCarrierRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		routeManager := NewRouteManager(t.Context(), "send-room-test")
		register := func(transport Transport, sendRoom *carrierSendRoom) {
			routeManager.UpdateTransportWithProperties(
				transport,
				[]Route{make(chan []byte)},
				TransferCarrierProperties{sendRoom: sendRoom},
			)
		}
		expect := func(what string, want time.Time) {
			t.Helper()
			if got := routeManager.carriersRefusedAt(); !got.Equal(want) {
				t.Errorf("%s: refused at %s, want %s", what, got, want)
			}
		}
		refuse := func(sendRoom *carrierSendRoom) time.Time {
			time.Sleep(time.Second)
			sendRoom.noteRefused()
			return time.Now()
		}

		h3 := newCarrierSendRoom(routeManager)
		refuse(h3)
		expect("a dial that has no carrier yet", time.Time{})

		// both lanes of a connection are one carrier
		h3Send, h3Receive := NewSendGatewayTransport(), NewReceiveGatewayTransport()
		register(h3Send, h3)
		register(h3Receive, h3)
		alone := refuse(h3)
		expect("the only carrier", alone)

		h1 := newCarrierSendRoom(routeManager)
		h1Receive := NewReceiveGatewayTransport()
		register(h1Receive, h1)
		h3Last := refuse(h3)
		expect("a carrier beside one that has room", alone)

		refuse(h1)
		expect("both carriers", h3Last)

		lane := NewReceiveGatewayTransport()
		register(lane, nil)
		refuse(h3)
		expect("a carrier that does not say", h3Last)

		routeManager.RemoveTransport(lane)
		routeManager.RemoveTransport(h1Receive)
		expect("a carrier that left", h3Last)
		expect("alone again", refuse(h3))
	})
}

// A socket whose writes the system refuses while refusing is set.
type sendRoomTestPacketConn struct {
	net.PacketConn
	refusing *atomic.Bool
}

func (self *sendRoomTestPacketConn) WriteTo(packet []byte, addr net.Addr) (int, error) {
	if self.refusing.Load() {
		return 0, natWriteRoomTestNoRoom()
	}
	return self.PacketConn.WriteTo(packet, addr)
}

func newSendRoomTestPacketConn(refusing *atomic.Bool) (net.PacketConn, error) {
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	return &sendRoomTestPacketConn{PacketConn: packetConn, refusing: refusing}, nil
}

// A packet the system refuses a platform h3 connection reaches the client's
// clocks, and the connection goes on.
func TestPlatformTransportH3NotesARefusedPacket(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	platform := newTestingH3Platform(t, 4)
	settings := platform.transportSettings()
	// the connection's keepalives, which find the queue full
	settings.PingTimeout = time.Second
	settings.resolveH3AddrsForTest = func(context.Context, string, int) ([]*net.UDPAddr, error) {
		return []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: platform.port}}, nil
	}
	refusing := &atomic.Bool{}
	settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
		return newSendRoomTestPacketConn(refusing)
	}
	routeManager := NewRouteManager(ctx, "send-room-h3")
	strategy := NewClientStrategyWithDefaults(ctx)
	defer strategy.Close()
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		routeManager,
		"https://127.0.0.1",
		testingFamilyAuth(),
		TransportModeH3,
		settings,
	)
	defer transport.Close()
	if !waitForCondition(15*time.Second, routeManager.HasActiveTransport) {
		t.Fatal("the h3 connection never registered")
	}
	if refusedAt := routeManager.carriersRefusedAt(); !refusedAt.IsZero() {
		t.Fatalf("refused at %s before the queue was full", refusedAt)
	}
	upSince := routeManager.CarrierUpSince()
	refusing.Store(true)
	noted := waitForCondition(15*time.Second, func() bool { return !routeManager.carriersRefusedAt().IsZero() })
	refusing.Store(false)
	if !noted {
		t.Fatal("no refused packet reached the client's clocks")
	}
	if got := routeManager.CarrierUpSince(); !got.Equal(upSince) {
		t.Fatalf("the connection ended at the refusal: up since %s, was %s", got, upSince)
	}
}

// A platform connection that an extender carries leaves the device on the
// extender's QUIC connection. A packet refused there is noted for the platform
// connection's dial, over quic and over dns.
func TestExtenderQuicDialNotesARefusedPacket(t *testing.T) {
	for _, profile := range []ExtenderProfile{
		{ConnectMode: ExtenderConnectModeQuic, Port: 443},
		{ConnectMode: ExtenderConnectModeDns, Port: ExtenderDnsPort},
	} {
		refusing := &atomic.Bool{}
		refusing.Store(true)
		connectSettings := DefaultConnectSettings()
		connectSettings.DialContextSettings = &DialContextSettings{
			PacketConnFactory: func(context.Context) (net.PacketConn, error) {
				return newSendRoomTestPacketConn(refusing)
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		sendRoom := newCarrierSendRoom(NewRouteManager(ctx, "send-room-extender"))
		dialDone := make(chan struct{})
		go func() {
			defer close(dialDone)
			conn, _, err := dialExtenderQuic(withCarrierSendRoom(ctx, sendRoom), connectSettings, &ExtenderConfig{
				Ip:      netip.MustParseAddr("127.0.0.1"),
				Profile: profile,
			}, &tls.Config{InsecureSkipVerify: true}, nil, nil)
			if err == nil {
				conn.Close()
			}
		}()
		noted := waitForCondition(10*time.Second, func() bool { return sendRoom.refusedNanos.Load() != 0 })
		cancel()
		<-dialDone
		if !noted {
			t.Errorf("%s: no refused packet was noted", profile.ConnectMode)
		}
	}
}

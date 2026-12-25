package connect

// ip_remote_multi_client_link_outage_test.go -- an app window's exits through
// an outage of the device's own link at a cellular round trip
// (transfer_link_evidence.go).
//
// The app windows ran their exit timers on wall time: a 12 s send-ack
// lifetime and a 15 s receive gap timeout. On a phone with a 1.5 s round
// trip, a handover's re-dial takes 6-9 s and a fade black-holes a carrier that
// stays registered, and the lifetime ended the channel 12-22 s in: every tcp
// flow on the exit was reset and the window rebuilt. The tests run a real
// multi client over in-process providers (the rerace harness), every frame
// crossing one device link (reraceDeviceLink) with a 1.5 s round trip, in
// synctest time. Every id and address is synthetic.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The device's own access link under a rerace harness's window clients
// (reraceGenerator.link). Every frame between a window client and its
// provider crosses it, each way after delay and in order. A blackout drops
// every frame that enters the link or is still on it, both ways, and leaves
// every route registered, as a fade or a carrier NAT rebind the device never
// reports does. A route outage also takes every window client's transports out
// of its route set, as a handover's re-dial does, and puts them back after.
// Safe for concurrent use.
type reraceDeviceLink struct {
	delay time.Duration
	// The rate toward the device in bytes per second, zero for none: each
	// frame waits in one queue per window client until the frames ahead of it
	// have been serialized at this rate, as a slow downlink and the edge's
	// queues ahead of it hold a provider's download. Set before the first
	// client is built.
	downlinkByteRate int
	// Whether a frame from the device is lost as it enters the link, nil for
	// none, as bursty loss takes every copy of one send. Set before the first
	// client is built; called from the link's goroutines.
	uplinkLoss func(frame []byte) bool
	// The device's write of each frame to its carrier's connection, in place of
	// uplinkLoss, nil for none: whether the frame is lost there. With it each
	// carrier keeps a send room, a new one at each re-dial, as a platform
	// connection does (carrierSendRoom). Set before the first client is built;
	// called from the link's goroutines.
	uplinkWrite func(carrier *reraceLinkCarrier, frame []byte) bool
	// How often the platform's heartbeats reach each window client's carrier
	// while the link is lit and the carrier up, zero for none. With
	// heartbeats on, a carrier records every read, a heartbeat or a frame, as
	// the platform transport's readers do (RouteManager.noteCarrierReceive).
	// Set before the first client is built.
	heartbeatInterval time.Duration
	// Carries each window client's frames both ways in place of the link's
	// own relay, nil for none: a model of a real access link
	// (cellularFrameLink), which answers for their delay, rate and losses.
	// Set before the first client is built.
	frames func(ctx context.Context, stream string, up bool, in <-chan []byte, out chan<- []byte)

	stateLock  sync.Mutex
	blackout   bool
	routesDown bool
	// closes and is replaced at every change, so a relay waiting on a frame
	// re-reads the state
	changed  chan struct{}
	carriers map[*reraceLinkCarrier]bool
}

// One window client's carrier over the link: the transports and routes the
// generator registered, which a route outage takes out and puts back.
type reraceLinkCarrier struct {
	ctx          context.Context
	link         *reraceDeviceLink
	client       *Client
	sendRoute    Route
	receiveRoute Route

	// Guarded by the link's stateLock: the transports change at a re-dial,
	// and dead is set by a rebind the device never reports, which black-holes
	// the carrier both ways, heartbeats included, until it is re-dialed.
	sendTransport    Transport
	receiveTransport Transport
	sendRoom         *carrierSendRoom
	dead             bool
}

// A link whose round trip is rtt, lit, with every route up.
func newReraceDeviceLink(rtt time.Duration) *reraceDeviceLink {
	return &reraceDeviceLink{
		delay:    rtt / 2,
		changed:  make(chan struct{}),
		carriers: map[*reraceLinkCarrier]bool{},
	}
}

// Called with stateLock.
func (self *reraceDeviceLink) notifyWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

func (self *reraceDeviceLink) snapshot() (bool, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.blackout, self.changed
}

// Registers a window client's carrier, which a route outage in progress takes
// out at once.
func (self *reraceDeviceLink) addCarrier(
	ctx context.Context,
	client *Client,
	sendTransport Transport,
	sendRoute Route,
	receiveTransport Transport,
	receiveRoute Route,
) *reraceLinkCarrier {
	carrier := &reraceLinkCarrier{
		ctx:              ctx,
		link:             self,
		client:           client,
		sendTransport:    sendTransport,
		sendRoute:        sendRoute,
		receiveTransport: receiveTransport,
		receiveRoute:     receiveRoute,
	}
	if self.uplinkWrite != nil {
		carrier.sendRoom = newCarrierSendRoom(client.RouteManager())
		carrier.setUp(true)
	}
	down := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.carriers[carrier] = true
		return self.routesDown
	}()
	if down {
		carrier.setUp(false)
	}
	return carrier
}

// Whether carrier reads what the link carries: the link is lit, and the
// carrier's routes are up and no rebind has black-holed it.
func (self *reraceDeviceLink) carrierLit(carrier *reraceLinkCarrier) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return !self.blackout && !self.routesDown && self.carriers[carrier] && !carrier.dead
}

// Whether the link drops what carrier carries now, and a channel that closes
// at the next change. A nil carrier reads the link alone.
func (self *reraceDeviceLink) carrierBlack(carrier *reraceLinkCarrier) (bool, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.blackout || carrier != nil && carrier.dead, self.changed
}

// A carrier NAT rebind the device never reports: every carrier on the link
// is black-holed both ways, heartbeats included, and stays registered until
// it is re-dialed (redial). A carrier dialed after the rebind is lit.
func (self *reraceDeviceLink) rebind() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for carrier := range self.carriers {
		carrier.dead = true
	}
	self.notifyWithLock()
}

// Replaces carrier's connection, as a platform transport's re-dial does: its
// transports leave the route set at once, and new ones join as soon as the
// link is lit, on the mapping after any rebind.
func (self *reraceDeviceLink) redial(carrier *reraceLinkCarrier) {
	carrier.setUp(false)
	go func() {
		for {
			lit, changed := func() (bool, <-chan struct{}) {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				lit := !self.blackout && !self.routesDown
				if lit {
					carrier.dead = false
					carrier.sendTransport = NewSendGatewayTransport()
					carrier.receiveTransport = NewReceiveGatewayTransport()
					if carrier.sendRoom != nil {
						carrier.sendRoom = newCarrierSendRoom(carrier.client.RouteManager())
					}
					self.notifyWithLock()
				}
				return lit, self.changed
			}()
			if lit {
				carrier.setUp(true)
				return
			}
			select {
			case <-carrier.ctx.Done():
				return
			case <-changed:
			}
		}
	}()
}

// Delivers the platform's heartbeats to carrier every heartbeatInterval while
// it is lit, until ctx ends.
func (self *reraceDeviceLink) heartbeat(ctx context.Context, carrier *reraceLinkCarrier) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(self.heartbeatInterval):
		}
		if self.carrierLit(carrier) {
			carrier.client.RouteManager().noteCarrierReceive()
		}
	}
}

func (self *reraceDeviceLink) removeCarrier(carrier *reraceLinkCarrier) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.carriers, carrier)
}

// Drops every frame on the link while set, both ways; every route stays.
func (self *reraceDeviceLink) setBlackout(blackout bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.blackout = blackout
	self.notifyWithLock()
}

// Takes every window client's transports out of its route set, with the link
// black, or puts them back and lights it.
func (self *reraceDeviceLink) setRoutesDown(down bool) {
	carriers := func() []*reraceLinkCarrier {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.routesDown = down
		self.blackout = down
		self.notifyWithLock()
		carriers := []*reraceLinkCarrier{}
		for carrier := range self.carriers {
			carriers = append(carriers, carrier)
		}
		return carriers
	}()
	for _, carrier := range carriers {
		carrier.setUp(!down)
	}
}

func (self *reraceLinkCarrier) setUp(up bool) {
	sendTransport, receiveTransport, properties := func() (Transport, Transport, TransferCarrierProperties) {
		self.link.stateLock.Lock()
		defer self.link.stateLock.Unlock()
		return self.sendTransport, self.receiveTransport, TransferCarrierProperties{sendRoom: self.sendRoom}
	}()
	routeManager := self.client.RouteManager()
	if up {
		routeManager.UpdateTransportWithProperties(sendTransport, []Route{self.sendRoute}, properties)
		routeManager.UpdateTransportWithProperties(receiveTransport, []Route{self.receiveRoute}, properties)
	} else {
		routeManager.RemoveTransport(sendTransport)
		routeManager.RemoveTransport(receiveTransport)
	}
}

// One direction of a device link.
type reraceLinkDirection struct {
	// the window client's connection the frames cross on, a label stable
	// across runs, and whether they go up, from the client toward its
	// provider (reraceDeviceLink.frames)
	stream string
	up     bool
	// serializes the frames at this many bytes per second ahead of the delay,
	// zero for none
	byteRate int
	// counts the frames on the link, nil for none
	queued *atomic.Int64
	// whether a frame is lost as it enters the link, nil for none
	loss func(frame []byte) bool
	// records each frame delivered as a carrier's read, nil for none
	reads *RouteManager
	// the carrier whose frames these are, whose rebind drops them; nil for
	// the link alone
	carrier *reraceLinkCarrier
}

// Carries frames from in to out after the link's delay, in order, until ctx
// ends, owning each until out takes it. A frame that enters the link or is
// still on it while it is black, or that the direction loses, returns to the
// pool. A model of the link (frames) carries them in its place.
func (self *reraceDeviceLink) relay(ctx context.Context, in <-chan []byte, out chan<- []byte, direction reraceLinkDirection) {
	if self.frames != nil {
		self.frames(ctx, direction.stream, direction.up, in, out)
		return
	}
	byteRate, queued := direction.byteRate, direction.queued
	type delayedFrame struct {
		frame []byte
		due   time.Time
	}
	var pending []delayedFrame
	// when the last frame queued finishes serializing
	var serializedUntil time.Time
	drop := func() {
		for _, delayed := range pending {
			MessagePoolReturn(delayed.frame)
		}
		if queued != nil {
			queued.Add(-int64(len(pending)))
		}
		pending = nil
	}
	defer drop()
	for {
		blackout, changed := self.carrierBlack(direction.carrier)
		if blackout {
			drop()
		}
		var next []byte
		var send chan<- []byte
		var due <-chan time.Time
		if 0 < len(pending) {
			if wait := time.Until(pending[0].due); wait <= 0 {
				next, send = pending[0].frame, out
			} else {
				due = time.After(wait)
			}
		}
		select {
		case <-ctx.Done():
			return
		case frame := <-in:
			if blackout, _ := self.carrierBlack(direction.carrier); blackout || direction.loss != nil && direction.loss(frame) {
				MessagePoolReturn(frame)
				continue
			}
			sent := time.Now()
			if 0 < byteRate {
				if sent.Before(serializedUntil) {
					sent = serializedUntil
				}
				serializedUntil = sent.Add(time.Duration(len(frame)) * time.Second / time.Duration(byteRate))
				sent = serializedUntil
			}
			pending = append(pending, delayedFrame{frame: frame, due: sent.Add(self.delay)})
			if queued != nil {
				queued.Add(1)
			}
		case send <- next:
			pending = pending[1:]
			if queued != nil {
				queued.Add(-1)
			}
			direction.reads.noteCarrierReceive()
		case <-due:
		case <-changed:
		}
	}
}

// The cellular round trip of the field reports (cellular-1210 §2.3).
const linkOutageTestRtt = 1500 * time.Millisecond

// The exit timers the app windows run (sdk app_window_exit_timers.go): the
// full bounds are connect's, and the short bounds apply while the link
// delivers.
const (
	linkOutageTestAckTimeout     = 30 * time.Second
	linkOutageTestWarmAckTimeout = 12 * time.Second
	linkOutageTestGapTimeout     = 60 * time.Second
	linkOutageTestWarmGapTimeout = 15 * time.Second
)

// The app's receive gap timeouts on a window client.
func linkOutageTestAppGapTimeouts(settings *ClientSettings) {
	settings.ReceiveBufferSettings.GapTimeout = linkOutageTestGapTimeout
	settings.ReceiveBufferSettings.WarmGapTimeout = linkOutageTestWarmGapTimeout
}

// The app's window: three exits, a held size, and the app's send-ack
// lifetimes.
func linkOutageTestAppWindowSettings() func(*MultiClientSettings) {
	return exitStallWindowSettings(3, func(settings *MultiClientSettings) {
		settings.AckTimeout = linkOutageTestAckTimeout
		settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
	})
}

// Three exits over link: the flows land on "a", the best rank; "b" and "c"
// are idle siblings. clientSettings, when set, configures every window client.
func linkOutageTestHarness(
	t *testing.T,
	link *reraceDeviceLink,
	configure func(*MultiClientSettings),
	clientSettings func(*ClientSettings),
) *reraceHarness {
	t.Helper()
	specs := []reraceExitSpec{
		{name: "a", tier: 0, clientSettings: clientSettings},
		{name: "b", tier: 3, clientSettings: clientSettings},
		{name: "c", tier: 3, clientSettings: clientSettings},
	}
	return newReraceHarnessWithLink(t, specs, configure, nil, link)
}

// The window's live channels by exit name.
func linkOutageTestChannels(harness *reraceHarness) map[string]*multiClientChannel {
	channels := map[string]*multiClientChannel{}
	for _, name := range []string{"a", "b", "c"} {
		channels[name] = exitStallChannel(harness, name)
	}
	return channels
}

// Sends one data segment of the flow and waits for the provider's echo: the
// moment the echo lands is the moment the exit's head ack for the segment
// lands, since the provider answers both at once. Returns that moment.
func linkOutageTestEcho(t *testing.T, harness *reraceHarness, path *IpPath, offset uint32, payload []byte) time.Time {
	t.Helper()
	echoes := len(harness.delivered(path))
	harness.send(reraceSegment(path, offset, payload))
	deadline := time.Now().Add(2 * linkOutageTestRtt)
	for len(harness.delivered(path)) == echoes {
		if deadline.Before(time.Now()) {
			t.Fatalf("no echo of the segment within %s", 2*linkOutageTestRtt)
		}
		harness.sleep(10 * time.Millisecond)
	}
	return harness.delivered(path)[echoes].at
}

// Starts a flow on exit "a" and leaves one segment outstanding on it as the
// device's outage begins: the head last advanced at start, the outstanding
// segment went out 1.5 s later, and the outage begins 2.9 s after start, with
// the segment's ack and echo still on the link. A 9 s outage then ends 0.1 s
// before the former 12 s lifetime from start would. Returns the flow, its
// channel, and start.
func linkOutageTestFlowIntoOutage(t *testing.T, harness *reraceHarness, beginOutage func()) (*IpPath, *multiClientChannel, time.Time) {
	t.Helper()
	tcp := exitStallFlow(1, 44001, 443)
	if _, _, ok := harness.connect(tcp); !ok {
		t.Fatal("the tcp flow never connected")
	}
	a := harness.channel("a")
	if harness.boundTo(tcp) != a {
		t.Fatalf("the flow is on %s, want the best-ranked exit", exitStallName(harness, harness.boundTo(tcp)))
	}
	start := linkOutageTestEcho(t, harness, tcp, 0, []byte("first"))
	harness.sleep(time.Until(start.Add(1500 * time.Millisecond)))
	harness.send(reraceSegment(tcp, uint32(len("first")), []byte("second")))
	harness.sleep(time.Until(start.Add(2900 * time.Millisecond)))
	beginOutage()
	return tcp, a, start
}

// How many of the provider's echoes of the flow's data reached the app: its
// packets other than SYN-ACKs and resets.
func linkOutageTestEchoCount(harness *reraceHarness, path *IpPath) int {
	echoes := 0
	for _, packet := range harness.delivered(path) {
		if parsed, err := ParseIpPath(packet.packet); err == nil && !parsed.Syn && !parsed.Rst {
			echoes += 1
		}
	}
	return echoes
}

// After the outage: no channel of the window ended, the flow got no reset and
// is still on its exit, which a restart may restore, and the outstanding
// segment reached its provider, whose echo reached the app.
func linkOutageTestAssertSurvived(
	t *testing.T,
	harness *reraceHarness,
	before map[string]*multiClientChannel,
	tcp *IpPath,
	a *multiClientChannel,
	what string,
) {
	t.Helper()
	after := linkOutageTestChannels(harness)
	for _, name := range []string{"a", "b", "c"} {
		if after[name] != before[name] || before[name].IsDone() {
			_, err := before[name].WindowStats()
			t.Errorf("exit %s's channel ended in %s: %v", name, what, err)
		}
	}
	if exitStallResetDelivered(harness, tcp) {
		t.Errorf("the app got a reset for the flow in %s", what)
	}
	if got := harness.boundTo(tcp); got != a {
		t.Errorf("the flow is on %s after %s, want its exit", exitStallName(harness, got), what)
	}
	now := time.Now()
	if a.restoreUnsafe(now, harness.multiClient.windows[WindowTypeQuality].windowWarm(now)) {
		t.Errorf("a restart would not restore the flow's exit after %s", what)
	}
	if echoes := linkOutageTestEchoCount(harness, tcp); echoes < 2 {
		t.Errorf("%d echoes reached the app after %s, want the outstanding segment's too", echoes, what)
	}
}

// The root cause, a fade: the device's link drops every frame both ways for
// 9 s at a 1.5 s round trip, and every route stays registered, so no carrier,
// route or network change tells the client. The one outstanding segment's
// resends back off to 3 s and 6 s inside the blackout, and its third lands
// 6.6 s after the blackout ends, its ack 0.75 s later: 20 s after the head
// last advanced. The 12 s lifetime ended the channel at 13.5 s, with the reset
// of every tcp flow on the exit. Nothing returns traffic in the blackout, so
// nothing shows the link delivers: the window gives the exit its full 30 s,
// and the exit carries the flow on.
func TestAppWindowExitSurvivesOurTwoWayBlackoutAtCellularRtt(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		harness := linkOutageTestHarness(t, link, linkOutageTestAppWindowSettings(), linkOutageTestAppGapTimeouts)
		t.Cleanup(func() { link.setBlackout(false) })
		before := linkOutageTestChannels(harness)
		tcp, a, start := linkOutageTestFlowIntoOutage(t, harness, func() { link.setBlackout(true) })
		harness.sleep(9 * time.Second)
		link.setBlackout(false)
		harness.sleep(time.Until(start.Add(45 * time.Second)))
		linkOutageTestAssertSurvived(t, harness, before, tcp, a, "a 9 s blackout")
	})
}

// The root cause, a handover: every window client's route set is empty for
// 14 s at a 1.5 s round trip, while its carrier re-dials. The 12 s lifetime
// counted the outage against the exit and ended the channel 13.5 s after the
// head last advanced, before the carrier was back. The window does not count
// the time its own carrier is down, and the exit carries the flow on.
func TestAppWindowExitSurvivesOurNoRouteOutageAtCellularRtt(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		harness := linkOutageTestHarness(t, link, linkOutageTestAppWindowSettings(), linkOutageTestAppGapTimeouts)
		t.Cleanup(func() { link.setRoutesDown(false) })
		before := linkOutageTestChannels(harness)
		tcp, a, start := linkOutageTestFlowIntoOutage(t, harness, func() { link.setRoutesDown(true) })
		for _, channel := range before {
			if channel.hasActiveTransport() {
				t.Fatal("the outage left a window client a route")
			}
		}
		harness.sleep(14 * time.Second)
		link.setRoutesDown(false)
		harness.sleep(time.Until(start.Add(50 * time.Second)))
		linkOutageTestAssertSurvived(t, harness, before, tcp, a, "a 14 s outage with no route")
	})
}

// The fast drop is kept: a provider that is gone while the device's link
// delivers still leaves at the short 12 s lifetime at a 1.5 s round trip. The
// exit takes every packet from the hold on and acknowledges none, while a
// sibling returns the app's keepalives, so the tunnel receives throughout:
// the exit leaves 12 s after its first unacknowledged send, and its tcp flow
// gets the reset that lets the app reconnect elsewhere.
func TestAppWindowDeadProviderOnHealthyLinkLeavesAtTheShortLifetime(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		}, exitStallWindowSettings(2, func(settings *MultiClientSettings) {
			settings.AckTimeout = linkOutageTestAckTimeout
			settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
		}), nil, link)
		b := harness.channel("b")
		// the tunnel keeps receiving through the sibling
		keepalive := exitStallKeepalivePath()
		harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
		harness.sleep(2 * linkOutageTestRtt)
		if harness.boundTo(keepalive) != b || len(harness.delivered(keepalive)) == 0 {
			t.Fatal("the keepalive flow is not answered through the sibling")
		}

		hold := newReraceProviderHold()
		harness.addExit(reraceExitSpec{name: "a", tier: 0, providerHold: hold, clientSettings: linkOutageTestAppGapTimeouts})
		t.Cleanup(func() { hold.set(false) })
		harness.waitForExits(2)
		a := harness.channel("a")
		tcp := exitStallFlow(1, 45001, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the best-ranked exit")
		}

		// the exit takes every packet from here and acknowledges none
		hold.set(true)
		holdStart := time.Now()
		offset := uint32(0)
		for time.Since(holdStart) < 11*time.Second {
			harness.send(reraceSegment(tcp, offset, []byte("segment")))
			offset += uint32(len("segment"))
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(500 * time.Millisecond)
		}
		if exitStallChannel(harness, "a") != a {
			_, err := a.WindowStats()
			t.Fatalf("the exit left %s after it stopped acking, before the 12 s lifetime: %v", time.Since(holdStart), err)
		}
		for time.Since(holdStart) < linkOutageTestWarmAckTimeout+exitStallTestSettle {
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(100 * time.Millisecond)
		}
		if exitStallChannel(harness, "a") != nil {
			t.Fatalf("the exit was still in its window %s after it stopped acking, while the tunnel received", time.Since(holdStart))
		}
		if exitStallChannel(harness, "b") != b {
			t.Error("the healthy sibling left its window")
		}
		if !exitStallResetDelivered(harness, tcp) {
			t.Error("the app got no reset for the tcp flow of the gone exit")
		}
	})
}

// The guard alone, at connect's own 30 s lifetime: every window client's route
// set is empty for 40 s, past the lifetime and inside the transport-down hold
// (StatsWindowKeepUnhealthyDuration, 60 s). The lifetime counted the outage
// and ended the channel 31.5 s after the head last advanced. It does not count
// the time the client's own carrier is down, and restarts when the carrier is
// back.
func TestWindowExitTimersDoNotCountAnEmptyRouteSet(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		harness := linkOutageTestHarness(t, link, exitStallWindowSettings(3, nil), nil)
		t.Cleanup(func() { link.setRoutesDown(false) })
		before := linkOutageTestChannels(harness)
		tcp, a, start := linkOutageTestFlowIntoOutage(t, harness, func() { link.setRoutesDown(true) })
		harness.sleep(40 * time.Second)
		link.setRoutesDown(false)
		harness.sleep(time.Until(start.Add(80 * time.Second)))
		linkOutageTestAssertSurvived(t, harness, before, tcp, a, "a 40 s outage with no route")
	})
}

// A provider relay that drops every frame to its source client while set,
// acknowledgements included, and passes them in order otherwise: the frames of
// one exit lost on the path a network change left. Safe for concurrent use.
type linkOutageTestDropRelay struct {
	stateLock sync.Mutex
	dropping  bool
}

func (self *linkOutageTestDropRelay) set(dropping bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.dropping = dropping
}

func (self *linkOutageTestDropRelay) drops() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.dropping
}

// Implements reraceProviderRelay.
func (self *linkOutageTestDropRelay) relay(ctx context.Context, provider <-chan []byte, source chan<- []byte) {
	for {
		select {
		case <-ctx.Done():
			return
		case frame := <-provider:
			if self.drops() {
				MessagePoolReturn(frame)
				continue
			}
			select {
			case <-ctx.Done():
				MessagePoolReturn(frame)
				return
			case source <- frame:
			}
		}
	}
}

// A network change restarts the exit timers. An exit's answers are lost for
// 14 s as the device changes networks, while a sibling keeps returning the
// app's keepalives, so the tunnel stays warm. Judged from its send, the
// exit's outstanding segment would end it at the short 12 s lifetime, as a
// provider that is gone does
// (TestAppWindowDeadProviderOnHealthyLinkLeavesAtTheShortLifetime). The host's
// network change, 8 s in, says the loss was the device's: the lifetime counts
// from the change, the app's next segment after the loss is answered, and the
// exit carries the flow on.
func TestAppWindowExitTimersRestartAtANetworkChange(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		}, exitStallWindowSettings(2, func(settings *MultiClientSettings) {
			settings.AckTimeout = linkOutageTestAckTimeout
			settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
		}), nil, link)
		b := harness.channel("b")
		keepalive := exitStallKeepalivePath()
		harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
		harness.sleep(2 * linkOutageTestRtt)
		if harness.boundTo(keepalive) != b || len(harness.delivered(keepalive)) == 0 {
			t.Fatal("the keepalive flow is not answered through the sibling")
		}

		drop := &linkOutageTestDropRelay{}
		harness.addExit(reraceExitSpec{name: "a", tier: 0, providerRelay: drop, clientSettings: linkOutageTestAppGapTimeouts})
		harness.waitForExits(2)
		a := harness.channel("a")
		tcp := exitStallFlow(1, 46001, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the best-ranked exit")
		}
		harness.sleep(2 * linkOutageTestRtt)
		linkOutageTestEcho(t, harness, tcp, 0, []byte("first"))

		drop.set(true)
		start := time.Now()
		offset := uint32(len("first"))
		harness.send(reraceSegment(tcp, offset, []byte("second")))
		offset += uint32(len("second"))
		changed := false
		for time.Since(start) < 14*time.Second {
			if !changed && 8*time.Second <= time.Since(start) {
				harness.multiClient.NotifyNetworkChanged()
				changed = true
			}
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(500 * time.Millisecond)
		}
		drop.set(false)
		harness.send(reraceSegment(tcp, offset, []byte("third")))
		for time.Since(start) < 30*time.Second {
			harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
			harness.sleep(500 * time.Millisecond)
		}
		if exitStallChannel(harness, "a") != a {
			_, err := a.WindowStats()
			t.Fatalf("the exit left its window across the network change: %v", err)
		}
		if exitStallChannel(harness, "b") != b {
			t.Error("the sibling left its window")
		}
		if exitStallResetDelivered(harness, tcp) {
			t.Error("the app got a reset for the flow across the network change")
		}
		if got := harness.boundTo(tcp); got != a {
			t.Errorf("the flow is on %s after the network change, want its exit", exitStallName(harness, got))
		}
	})
}

// The receive gap timeout does not count an outage of ours either. A return
// Pack of a flow on "a" is lost just before every window client's route set
// empties for 11.5 s at a 1.5 s round trip, so a hole holds the flow's return
// stream through the outage. A sibling, "b", carries the app's keepalives,
// which come back as soon as the routes do, and the provider's retransmission
// fills the hole 4.9 s after that. The 15 s gap timeout counted the outage:
// it ran out 1.5 s after the keepalives came back, with the tunnel warm, and
// evicted "a" with the reset of its flow. The window counts the hole's age
// from the carrier's return and the tunnel's new run of traffic, and the
// retransmission fills it.
func TestAppWindowReceiveGapSurvivesOurNoRouteOutageAtCellularRtt(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		}, exitStallWindowSettings(2, func(settings *MultiClientSettings) {
			settings.AckTimeout = linkOutageTestAckTimeout
			settings.WarmAckTimeout = linkOutageTestWarmAckTimeout
		}), nil, link)
		t.Cleanup(func() { link.setRoutesDown(false) })
		b := harness.channel("b")
		keepalive := exitStallKeepalivePath()
		harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
		harness.sleep(2 * linkOutageTestRtt)
		if harness.boundTo(keepalive) != b || len(harness.delivered(keepalive)) == 0 {
			t.Fatal("the keepalive flow is not answered through the sibling")
		}
		gap := newExitStallGapRelay()
		harness.addExit(reraceExitSpec{name: "a", tier: 0, providerRelay: gap, clientSettings: linkOutageTestAppGapTimeouts})
		harness.waitForExits(2)
		a := harness.channel("a")
		tcp := exitStallFlow(1, 48001, 443)
		if _, _, ok := harness.connect(tcp); !ok || harness.boundTo(tcp) != a {
			t.Fatal("the tcp flow did not connect through the best-ranked exit")
		}
		harness.sleep(2 * linkOutageTestRtt)

		// the app's keepalives, every 250 ms until
		keepaliveUntil := func(until time.Time) {
			for time.Now().Before(until) {
				harness.send(ipOosUdpPacket(keepalive, []byte("keepalive")))
				harness.sleep(250 * time.Millisecond)
			}
		}
		// the first return item after this is lost, the next arrives past it
		gap.arm()
		start := time.Now()
		harness.send(reraceSegment(tcp, 0, []byte("first")))
		keepaliveUntil(start.Add(100 * time.Millisecond))
		harness.send(reraceSegment(tcp, uint32(len("first")), []byte("second")))
		keepaliveUntil(start.Add(2 * time.Second))
		if !gap.holeOpen() {
			t.Fatal("the provider's first return item was not dropped")
		}
		if got := linkOutageTestEchoCount(harness, tcp); got != 0 {
			t.Fatalf("%d echoes reached the app before the outage, want none past the hole", got)
		}
		link.setRoutesDown(true)
		// the next retransmission of the lost item passes the provider's
		// relay into the outage; the one after reaches the app
		gap.disarm()
		keepaliveUntil(start.Add(13500 * time.Millisecond))
		link.setRoutesDown(false)
		keepaliveUntil(start.Add(45 * time.Second))

		if exitStallChannel(harness, "a") != a {
			_, err := a.WindowStats()
			t.Errorf("the exit left its window after the outage: %v", err)
		}
		if exitStallChannel(harness, "b") != b {
			t.Error("the sibling left its window")
		}
		if exitStallResetDelivered(harness, tcp) {
			t.Error("the app got a reset for the flow after the outage")
		}
		if echoes := linkOutageTestEchoCount(harness, tcp); echoes != 2 {
			t.Errorf("%d of the 2 echoes reached the app after the outage, want both: the hole was never filled", echoes)
		}
	})
}

// An idle exit whose provider is gone, with nothing to show the device's link
// delivers (its sibling idle too, as a Fixed IP window's only exit is), leaves
// at the full send-ack lifetime of its idle ping. An unanswered ping convicts
// nothing by itself; its lifetime does, when it ends the ping's sequence. The
// ping's wait (CPingTimeout) must outlast the lifetime (AckTimeout) for that
// verdict to land: at 30 s each the two ran out together and the wait won,
// since the lifetime starts at the ping's write, after the wait began, and the
// exit was never convicted. With the short lifetime only where the link
// delivers, this is how a gone provider leaves a window that shows nothing.
func TestWindowIdleDeadExitLeavesAtItsPingsFullLifetime(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(linkOutageTestRtt)
		hold := newReraceProviderHold()
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "dead", tier: 0, providerHold: hold},
			{name: "idle", tier: 3},
		}, exitStallWindowSettings(2, nil), nil, link)
		t.Cleanup(func() { hold.set(false) })
		dead := harness.channel("dead")
		idle := harness.channel("idle")
		hold.set(true)
		holdStart := time.Now()
		defaults := DefaultMultiClientSettings()
		// the next idle ping goes out within a rest, and its full lifetime
		// ends it
		harness.sleep(defaults.CPingRestTimeout + defaults.AckTimeout + linkOutageTestRtt + exitStallTestSettle)
		if exitStallChannel(harness, "dead") != nil {
			_, err := dead.WindowStats()
			t.Fatalf("the idle exit whose provider is gone was still in its window %s after it stopped answering (%v)", time.Since(holdStart), err)
		}
		if exitStallChannel(harness, "idle") != idle {
			t.Error("the idle sibling left its window")
		}
	})
}

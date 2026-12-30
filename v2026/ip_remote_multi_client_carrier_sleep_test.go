package connect

// ip_remote_multi_client_carrier_sleep_test.go -- a page opened after a sleep of the
// host on a connection that was lost without a word
// (ip_remote_multi_client_carrier_sleep.go). Every id and address is synthetic.

import (
	"context"
	"maps"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
)

const carrierSleepTestRtt = 100 * time.Millisecond

// Counts the re-dials that the channels of a rerace harness ask for.
type carrierSleepTestGenerator struct {
	*reraceGenerator
	redials atomic.Int64
}

func (self *carrierSleepTestGenerator) RedialClientCarrier(client *Client) bool {
	self.redials.Add(1)
	return self.reraceGenerator.RedialClientCarrier(client)
}

// The host slept for d just now, for what a channel has noted. In a synctest bubble:
// what its carrier reads at this very moment is noted before the sleep.
func testingCarrierHostSleep(channel *multiClientChannel, d time.Duration) {
	synctest.Wait()
	routeManager := channel.client.RouteManager()
	testingSleepSince(d, &routeManager.carrierUpSinceTime, &routeManager.carrierRegisteredTime, &routeManager.carrierReceivedTime, &routeManager.appSentTime)
	if taken := channel.carrierSleepTakenTime.Load(); taken != nil {
		earlier := *taken
		earlier.wallNanos -= int64(d)
		channel.carrierSleepTakenTime.Store(&earlier)
	}
}

// The device of the harness slept for d just now, and its window has found that out, as
// its pause detector does within a second (notifySchedulerPause).
func carrierSleepTestSleep(harness *reraceHarness, d time.Duration) {
	for _, channel := range linkOutageTestChannels(harness) {
		testingCarrierHostSleep(channel, d)
	}
	if 0 < d {
		harness.multiClient.notifySchedulerPause(d)
	}
}

// Runs a device with three exits over a link with the platform's heartbeats, loads a
// page through it, and lets the host sleep for d. lost is whether the link has
// forgotten every connection by the wake, telling nobody.
func runCarrierSleepTest(t *testing.T, d time.Duration, lost bool, run func(t *testing.T, harness *reraceHarness, generator *carrierSleepTestGenerator)) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(carrierSleepTestRtt)
		link.heartbeatInterval = carrierHeartbeatTestInterval
		var generator *carrierSleepTestGenerator
		harness := newReraceHarnessWithLink(t, []reraceExitSpec{
			{name: "a", tier: 0, clientSettings: linkOutageTestAppGapTimeouts},
			{name: "b", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
			{name: "c", tier: 3, clientSettings: linkOutageTestAppGapTimeouts},
		}, linkOutageTestAppWindowSettings(), func(inner *reraceGenerator) MultiClientGenerator {
			generator = &carrierSleepTestGenerator{reraceGenerator: inner}
			return generator
		}, link)
		if _, _, ok := harness.connect(exitStallFlow(1, 47001, 443)); !ok {
			t.Fatal("the page before the sleep did not connect")
		}
		harness.sleep(3 * carrierHeartbeatTestInterval)
		if redials := generator.redials.Load(); redials != 0 {
			t.Fatalf("%d re-dials before the sleep, want none", redials)
		}
		carrierSleepTestSleep(harness, d)
		if lost {
			link.rebind()
		}
		run(t, harness, generator)
	})
}

// The root cause: the connection is gone and nobody told the phone, so the first page
// after a long sleep waited until the silence watch found out. The page's own first
// packet has the connection dialed again, once.
func TestPageAfterALongSleepOnALostConnectionStartsAtOnce(t *testing.T) {
	runCarrierSleepTest(t, 10*time.Minute, true, func(t *testing.T, harness *reraceHarness, generator *carrierSleepTestGenerator) {
		_, took, ok := harness.connect(exitStallFlow(2, 47002, 443))
		if !ok || time.Second <= took {
			t.Errorf("the page connected = %t after %s, want under 1s", ok, took)
		}
		redials := generator.redials.Load()
		if redials < 1 || 3 < redials {
			t.Errorf("%d re-dials, want one for each connection the page used", redials)
		}
		// the page goes on, and what it used is not dialed again
		for i := range 10 {
			harness.send(reraceSegment(exitStallFlow(2, 47002, 443), uint32(4*i), []byte("more")))
			harness.sleep(time.Second)
		}
		if got := generator.redials.Load(); got != redials {
			t.Errorf("%d re-dials more in the 10 s after, want none", got-redials)
		}
	})
}

// A connection that the platform still holds after a short sleep stays.
func TestPageAfterAShortSleepKeepsTheConnection(t *testing.T) {
	runCarrierSleepTest(t, 20*time.Second, false, func(t *testing.T, harness *reraceHarness, generator *carrierSleepTestGenerator) {
		_, took, ok := harness.connect(exitStallFlow(2, 47002, 443))
		if !ok || time.Second <= took {
			t.Errorf("the page connected = %t after %s, want under 1s", ok, took)
		}
		harness.sleep(10 * time.Second)
		if redials := generator.redials.Load(); redials != 0 {
			t.Errorf("%d re-dials, want none", redials)
		}
	})
}

// While no app sends, a phone that wakes for a moment dials nothing, whatever its own
// pings find.
func TestWakeWithoutAnAppDialsNothing(t *testing.T) {
	runCarrierSleepTest(t, 10*time.Minute, true, func(t *testing.T, harness *reraceHarness, generator *carrierSleepTestGenerator) {
		harness.sleep(12 * time.Second)
		if redials := generator.redials.Load(); redials != 0 {
			t.Errorf("%d re-dials, want none", redials)
		}
	})
}

// How often each payload reached the exit on the flow, and when the last of them first
// did.
func carrierSleepTestArrivals(exit *reraceExit, flow *IpPath, payloads ...string) (counts []int, last time.Time) {
	counts = make([]int, len(payloads))
	for _, packet := range exit.received(flow) {
		for i, payload := range payloads {
			if string(packet.payload) != payload {
				continue
			}
			if counts[i] == 0 && last.Before(packet.at) {
				last = packet.at
			}
			counts[i]++
		}
	}
	return
}

// A call or an upload that is open when the host falls asleep goes on after it: what
// was under way goes out again on the new connection, and each piece reaches the exit
// once. So it does when the host did not sleep and its clock was set forward, which
// reads as a sleep: the connection lives, and one new one takes its place.
func TestOpenConnectionGoesOnThroughALongSleep(t *testing.T) {
	for _, test := range []struct {
		name string
		lost bool
	}{
		{name: "the connection was lost in the sleep", lost: true},
		{name: "the clock was set forward", lost: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			runCarrierSleepTest(t, 0, false, func(t *testing.T, harness *reraceHarness, generator *carrierSleepTestGenerator) {
				flow := exitStallFlow(1, 47001, 443)
				channel, exit := harness.boundTo(flow), harness.exit("a")
				if channel != harness.channel("a") {
					t.Fatal("the flow is not on the best-ranked exit")
				}
				harness.send(reraceSegment(flow, 0, []byte("under way")))
				if counts, _ := carrierSleepTestArrivals(exit, flow, "under way"); counts[0] != 0 {
					t.Fatal("the first piece arrived before the sleep")
				}
				carrierSleepTestSleep(harness, time.Minute)
				if test.lost {
					generator.link.rebind()
				}

				wakeTime := time.Now()
				harness.send(reraceSegment(flow, uint32(len("under way")), []byte("after it")))
				harness.sleep(10 * time.Second)
				counts, last := carrierSleepTestArrivals(exit, flow, "under way", "after it")
				if counts[0] != 1 || counts[1] != 1 {
					t.Errorf("the pieces reached the exit %d and %d times, want once each", counts[0], counts[1])
				}
				if took := last.Sub(wakeTime); time.Second <= took {
					t.Errorf("the pieces were at the exit after %s, want under 1s", took)
				}
				if redials := generator.redials.Load(); redials != 1 {
					t.Errorf("%d re-dials, want one", redials)
				}
				if harness.boundTo(flow) != channel || channel.IsDone() || exitStallResetDelivered(harness, flow) {
					t.Error("the flow did not stay on its exit")
				}
			})
		})
	}
}

// Takes the channel's connections away when down is set, and registers a new one when
// up is: after that, or with overlap before it.
func carrierSleepTestConnections(channel *multiClientChannel, down bool, up bool, overlap bool) {
	routeManager := channel.client.RouteManager()
	register := func() {
		if up {
			routeManager.UpdateTransport(NewSendGatewayTransport(), []Route{make(chan []byte)})
		}
	}
	before := slices.Collect(maps.Keys(routeManager.writerMatchState.transportRoutes))
	if overlap {
		register()
	}
	if down {
		for _, transport := range before {
			routeManager.RemoveTransport(transport)
		}
	}
	if !overlap {
		register()
	}
}

// What a bare channel asks for after a sleep, packet by packet.
func TestCarrierSleepAsksOncePerSleep(t *testing.T) {
	type step struct {
		// the host sleeps, then is awake for a while
		sleep time.Duration
		// the end of the connection is noticed, and then a new one is up
		down bool
		up   bool
		// a new connection takes the place of the old one without a gap
		swap bool
		// the connection is told its routes again
		update bool
		awake  time.Duration
		// the carrier reads something
		read bool
		// an app sends so many packets
		sends int
		// the re-dials asked for by the end of the step
		redials int64
	}
	const long, short = 10 * time.Minute, 20 * time.Second
	for _, test := range []struct {
		name  string
		steps []step
	}{
		{name: "no sleep", steps: []step{
			{awake: 5 * time.Second, sends: 3},
			{awake: time.Hour, sends: 3},
		}},
		{name: "a long sleep", steps: []step{
			{sleep: long, sends: 3, redials: 1},
			{awake: 3 * time.Second, sends: 3, redials: 1},
		}},
		{name: "a long sleep and nobody sends", steps: []step{
			{sleep: long, awake: 3 * time.Second},
		}},
		{name: "two long sleeps", steps: []step{
			{sleep: long, sends: 1, redials: 1},
			{sleep: long, sends: 1, redials: 2},
		}},
		{name: "a short sleep", steps: []step{
			{sleep: short, sends: 3},
			{awake: 3 * time.Second, sends: 3},
		}},
		{name: "short sleeps that add up, with a read between them", steps: []step{
			{sleep: short, awake: time.Second, read: true},
			{sleep: short, sends: 3},
		}},
		{name: "a long sleep, and what the system still held is read", steps: []step{
			{sleep: long, read: true},
			{awake: 200 * time.Millisecond, sends: 3},
			{awake: 800 * time.Millisecond, sends: 3, redials: 1},
			{awake: time.Second, sends: 3, redials: 1},
		}},
		{name: "a long sleep, and the end of the connection was noticed", steps: []step{
			{sleep: long, down: true, sends: 3},
			{awake: 3 * time.Second, sends: 3},
			{up: true, sends: 3},
		}},
		{name: "a connection that came up after a long sleep, and read nothing yet", steps: []step{
			{sleep: long, down: true, up: true, sends: 3},
			{awake: 3 * time.Second, sends: 3},
		}},
		{name: "a connection that came up after a long sleep, and is quiet", steps: []step{
			{sleep: long, down: true, up: true, awake: 200 * time.Millisecond, read: true},
			{awake: 3 * time.Second, sends: 3},
		}},
		{name: "a connection that took the place of another after a long sleep", steps: []step{
			{sleep: long, swap: true, sends: 3},
			{awake: 200 * time.Millisecond, read: true, sends: 3},
			{awake: 3 * time.Second, sends: 3},
			{sleep: long, sends: 3, redials: 1},
		}},
		{name: "a connection that took the place of another between two short sleeps", steps: []step{
			{sleep: short, swap: true},
			{sleep: short, sends: 3},
		}},
		{name: "a long sleep, and the connection is told its routes again", steps: []step{
			{sleep: long, update: true, sends: 3, redials: 1},
		}},
		{name: "a clock set forward, and the carrier reads on", steps: []step{
			{sleep: long, read: true},
			{awake: 200 * time.Millisecond, read: true},
			{awake: 3 * time.Second, sends: 3},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				channel, redial := carrierSilenceTestChannel(t)
				channel.args = &multiClientChannelArgs{}
				// what happens after a sleep comes later than what the carrier last read
				time.Sleep(time.Millisecond)
				for i, step := range test.steps {
					if 0 < step.sleep {
						testingCarrierHostSleep(channel, step.sleep)
					}
					carrierSleepTestConnections(channel, step.down || step.swap, step.up || step.swap, step.swap)
					if step.update {
						for transport, routes := range maps.Clone(channel.client.routeManager.writerMatchState.transportRoutes) {
							channel.client.routeManager.UpdateTransport(transport, routes)
						}
					}
					time.Sleep(step.awake)
					if step.read {
						channel.client.routeManager.noteCarrierReceive()
					}
					for range step.sends {
						channel.noteAppSend(time.Now())
					}
					if redials := redial.redials.Load(); redials != step.redials {
						t.Fatalf("step %d: %d re-dials, want %d", i, redials, step.redials)
					}
				}
			})
		})
	}
}

// Two packets that apps send at the same moment after a sleep both find it not taken.
// One of them asks for the re-dial: a second one would end the first one's dial.
func TestCarrierSleepAsksOnceForPacketsAtTheSameMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, redial := carrierSilenceTestChannel(t)
		channel.args = &multiClientChannelArgs{}
		testingCarrierHostSleep(channel, time.Minute)
		first := time.Now()
		second := first.Add(time.Millisecond)
		arrived, released := make(chan struct{}), make(chan struct{})
		channel.carrierSleepTakeForTest = func(now time.Time) {
			if now.Equal(first) {
				close(arrived)
				<-released
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			channel.noteAppSend(first)
		}()
		select {
		case <-arrived:
		case <-done:
			t.Fatal("the first packet did not get to ask for a re-dial")
		}
		channel.noteAppSend(second)
		if redials := redial.redials.Load(); redials != 1 {
			t.Fatalf("%d re-dials with the packet that came through, want 1", redials)
		}
		close(released)
		<-done
		if redials := redial.redials.Load(); redials != 1 {
			t.Errorf("%d re-dials with both packets, want 1", redials)
		}
	})
}

// When the dial brings nothing, the silence watch goes on as without it.
func TestCarrierSleepLeavesTheSilenceWatchAsItIs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, redial := carrierSilenceTestChannel(t)
		channel.args = &multiClientChannelArgs{}
		time.Sleep(time.Second)
		testingCarrierHostSleep(channel, 10*time.Minute)
		channel.noteAppSend(time.Now())
		if redials := redial.redials.Load(); redials != 1 {
			t.Fatalf("%d re-dials with the first packet, want 1", redials)
		}
		took := carrierSilenceTestPasses(channel, redial, time.Now(), &carrierSilenceWatch{}, 30*time.Second)
		if timeout := channel.settings.CarrierSilenceTimeout; took < timeout || timeout+2*channel.settings.BlackholePollInterval < took {
			t.Fatalf("the silence watch re-dialed after %s, want at its %s", took, timeout)
		}
	})
}

// Every packet of an app passes here.
func TestCarrierSleepCheckAllocatesNothing(t *testing.T) {
	channel, _ := carrierSilenceTestChannel(t)
	if allocs := testing.AllocsPerRun(1000, func() { channel.noteAppSend(time.Now()) }); allocs != 0 {
		t.Fatalf("%.1f allocations a packet, want none", allocs)
	}
}

// Over HTTP/3 the phone may never be told that its connection ended. A page's first
// packet after the sleep brings the new one, with one dial.
func TestPageAfterASleepOnAForgottenHttp3Connection(t *testing.T) {
	// its workers live outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	certificate := newCarrierTestSpaceCertificate(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierSleepTestRtt / 2)
		front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{})
		defer front.close()
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeH3)
		transport.watch(20 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 {
			t.Fatalf("connected at %v and lost at %v before the sleep, want one connection", transport.connectedTimes, transport.disconnectedTimes)
		}

		channel, _ := carrierSilenceTestChannel(t)
		channel.args = &multiClientChannelArgs{}
		channel.client.routeManager = transport.transport.routeManager
		channel.carrierRedial = &ApiMultiClientGenerator{
			settings: DefaultApiMultiClientGeneratorSettings(),
			transports: map[*Client]*apiWindowClientTransport{
				channel.client: {current: transport.transport, settings: settings},
			},
		}

		// asleep: the platform forgets the connection
		openedCount, _ := network.socketCounts()
		network.setShape(func(packet *simnet.Packet) []time.Duration {
			for _, addr := range []net.Addr{packet.From, packet.To} {
				if client, ok := addr.(*net.UDPAddr); ok && client.IP.Equal(carrierTestClientIp) && client.Port <= 40000+openedCount {
					return nil
				}
			}
			return []time.Duration{carrierSleepTestRtt / 2}
		})
		testingCarrierHostSleep(channel, 10*time.Minute)

		wakeTime := time.Now()
		channel.noteAppSend(wakeTime)
		upSince := func() time.Time {
			return channel.client.routeManager.carrierUpSinceTime.Load().time()
		}
		for !upSince().After(wakeTime) && time.Since(wakeTime) < 30*time.Second {
			time.Sleep(10 * time.Millisecond)
			// the page's packets behind the first
			channel.noteAppSend(time.Now())
		}
		if took := time.Since(wakeTime); time.Second <= took {
			t.Errorf("the new connection was up after %s, want under 1s", took)
		}
		if opened, _ := network.socketCounts(); opened != openedCount+1 {
			t.Errorf("%d sockets opened after the wake, want 1", opened-openedCount)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

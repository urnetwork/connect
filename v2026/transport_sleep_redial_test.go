package connect

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The platform drops a connection it has not heard from for its read timeout, so
// after a longer sleep the phone finds its connection closed. Its re-dial waited
// out the same random spread as after a platform restart, up to
// ReconnectJitter (5 s), and the first page after waking waited with it.

// Which lost connection the host's sleep ended: one that the platform closed while
// the host slept, once for each sleep, and not one that is lost while the host is
// awake, as in a platform restart.
func TestRedialTellsAConnectionThatEndedInASleep(t *testing.T) {
	const maxJitter = 5 * time.Second
	readTimeout := DefaultPlatformTransportSettings().ReadTimeout

	type step struct {
		awake time.Duration
		sleep time.Duration
		// the carrier reads something after the moves
		read bool
		// the connection is lost after the moves, and whether the host's sleep
		// ended it
		lost     bool
		sleepEnd bool
	}
	for _, test := range []struct {
		name  string
		steps []step
	}{
		{
			name: "never slept",
			steps: []step{
				{awake: time.Second, lost: true, sleepEnd: false},
				{awake: time.Hour, lost: true, sleepEnd: false},
			},
		},
		{
			name: "slept less than the read timeout",
			steps: []step{
				{sleep: readTimeout - time.Second, lost: true, sleepEnd: false},
			},
		},
		{
			name: "slept past the read timeout",
			steps: []step{
				{sleep: readTimeout + time.Second, lost: true, sleepEnd: true},
			},
		},
		{
			name: "what the system still held is read before the end",
			steps: []step{
				{sleep: time.Hour, awake: 50 * time.Millisecond, read: true},
				{awake: time.Second, lost: true, sleepEnd: true},
			},
		},
		{
			name: "read on after the sleep, then lost in a restart",
			steps: []step{
				{sleep: time.Hour, read: true},
				{awake: readTimeout, read: true},
				{awake: time.Second, lost: true, sleepEnd: false},
			},
		},
		{
			name: "the connection after the sleep is lost too",
			steps: []step{
				{sleep: time.Hour, lost: true, sleepEnd: true},
				{awake: time.Second, lost: true, sleepEnd: false},
				{awake: time.Second, read: true},
				{awake: time.Second, lost: true, sleepEnd: false},
			},
		},
		{
			name: "a second sleep",
			steps: []step{
				{sleep: time.Hour, lost: true, sleepEnd: true},
				{awake: time.Second, read: true},
				{sleep: time.Hour, lost: true, sleepEnd: true},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			hostClock := newTestHostClock(t)
			transport, _ := newReconnectJitterTestTransport(t, 0, maxJitter, nil)
			transport.routeManager = NewRouteManager(transport.ctx, "test")
			transport.routeManager.noteCarrierReceiveAt(hostClock.Now())
			for i, step := range test.steps {
				hostClock.sleep(step.sleep)
				hostClock.awake(step.awake)
				if step.read {
					transport.routeManager.noteCarrierReceiveAt(hostClock.Now())
				}
				if step.lost {
					if sleepEnd := transport.takeSleepEndAt(hostClock.Now()); sleepEnd != step.sleepEnd {
						t.Fatalf("step %d: ended by the sleep = %t, want %t", i, sleepEnd, step.sleepEnd)
					}
				}
			}
		})
	}
}

// A transport whose carrier never read anything has no sleep to tell.
func TestRedialWithoutACarrierReadKeepsTheReconnectJitter(t *testing.T) {
	transport, _ := newReconnectJitterTestTransport(t, 0, 5*time.Second, nil)
	if transport.takeSleepEnd() {
		t.Fatal("a transport without a route manager told a sleep")
	}
	transport.routeManager = NewRouteManager(transport.ctx, "test")
	if transport.takeSleepEnd() {
		t.Fatal("a carrier that never read told a sleep")
	}
}

// Lets the host sleep: what a stamp recorded lies that much further back by the wall
// clock and not by the monotonic one. For the simulated clock, which has one of them.
func testingSleepSince(sleep time.Duration, stamps ...*atomicHostTime) {
	for _, stamp := range stamps {
		if value := stamp.Load(); !value.IsZero() {
			value.wallNanos -= int64(sleep)
			stamp.set(value)
		}
	}
}

// A platform transport on the simulated network, with the product's spread and a
// record of its dials.
type sleepRedialTest struct {
	front     *carrierTestH1Front
	transport *carrierTestTransport
	draws     *testingJitterDraws
	// whether the network refuses every dial
	down atomic.Bool

	stateLock sync.Mutex
	dials     []sleepRedialDial
}

// One dial that reached the network.
type sleepRedialDial struct {
	mode TransportMode
	at   time.Time
}

// Runs run with a transport of the mode. `configure` sets the network before its first
// dial, nil for one that works.
func testingSleepRedialMode(t *testing.T, mode TransportMode, draw time.Duration, configure func(test *sleepRedialTest), run func(test *sleepRedialTest)) {
	t.Helper()
	// its workers live outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	certificate := newCarrierTestSpaceCertificate(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		test := &sleepRedialTest{front: &carrierTestH1Front{}, draws: newTestingJitterDraws(draw)}
		network.setTcpFront(test.front)
		if configure != nil {
			configure(test)
		}
		// records the dial and reports whether the network takes it
		dialed := func(mode TransportMode) error {
			test.stateLock.Lock()
			defer test.stateLock.Unlock()
			test.dials = append(test.dials, sleepRedialDial{mode: mode, at: time.Now()})
			if test.down.Load() {
				return errors.New("synthetic network is not back")
			}
			return nil
		}
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
			configure: func(settings *ClientStrategySettings) {
				// the strategy's own short random wait before a dial is not under test
				settings.ReconnectFastPathMaxDelay = 0
				settings.ConnectSettings.DialContextSettings = &DialContextSettings{
					DialContext: func(ctx context.Context, networkName string, address string) (net.Conn, error) {
						if err := dialed(TransportModeH1); err != nil {
							return nil, err
						}
						return network.dialTcp(ctx, networkName, address)
					},
					PacketConnFactory: func(context.Context) (net.PacketConn, error) { return network.dial(), nil },
				}
			},
		})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		settings.ReconnectJitter = DefaultPlatformTransportSettings().ReconnectJitter
		settings.reconnectJitterForTest = test.draws.draw
		settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
		settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
			if err := dialed(TransportModeH3); err != nil {
				return nil, err
			}
			return network.dial(), nil
		}
		test.transport = newCarrierTestTransport(ctx, strategy, settings, mode)
		run(test)
		test.transport.close(t)
		carrierTestCancelAndWait(cancel)
		test.front.close()
	})
}

// Runs run with a transport that is connected and has slept for 10 minutes since the
// platform or an app last sent anything.
func testingSleepRedial(t *testing.T, draw time.Duration, run func(test *sleepRedialTest)) {
	t.Helper()
	testingSleepRedialMode(t, TransportModeH1, draw, nil, func(test *sleepRedialTest) {
		// longer than the wait between dials, so that only the spread is left
		test.transport.watch(20 * time.Second)
		if count := test.front.connectCount(); count != 1 {
			t.Fatalf("%d connections before the sleep, want 1", count)
		}
		// a ping of the platform comes at this very moment: its read is noted before the
		// sleep, and not while the sleep moves what is noted
		synctest.Wait()
		test.routeManager().noteAppSend(time.Now())
		testingSleepSince(10*time.Minute, &test.routeManager().carrierReceivedTime, &test.routeManager().appSentTime)
		run(test)
	})
}

func (self *sleepRedialTest) routeManager() *RouteManager {
	return self.transport.transport.routeManager
}

// The first dial of a mode since startTime, how long after it, negative for none.
func (self *sleepRedialTest) firstDialSince(startTime time.Time, mode TransportMode) time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, dial := range self.dials {
		if dial.mode == mode && !dial.at.Before(startTime) {
			return dial.at.Sub(startTime)
		}
	}
	return -1
}

// After a sleep that ended the connection an app that sends something is not kept
// waiting: the phone dials with the app's packet. A phone that nobody uses waits out
// the spread as it did, and so does one whose connection ends while it is awake.
func TestRedialAfterASleepComesWithAnAppsPacket(t *testing.T) {
	const spread = 4 * time.Second
	for _, test := range []struct {
		name string
		// what an app sends, from the platform's end on; negative before it
		appSend time.Duration
		hasApp  bool
		// the platform sent something after the sleep, the host is awake since
		awake bool
		want  time.Duration
	}{
		{name: "woken and nobody sends", want: spread},
		{name: "an app sends before the end is noticed", hasApp: true, appSend: -100 * time.Millisecond, want: 0},
		{name: "an app sends in the wait", hasApp: true, appSend: 700 * time.Millisecond, want: 700 * time.Millisecond},
		{name: "a restart of the platform while awake", hasApp: true, appSend: 700 * time.Millisecond, awake: true, want: spread},
	} {
		t.Run(test.name, func(t *testing.T) {
			testingSleepRedial(t, spread, func(redial *sleepRedialTest) {
				if test.awake {
					// the connection reads on after the sleep for longer than the platform's
					// patience
					redial.transport.watch(time.Minute)
				}
				if test.hasApp && test.appSend < 0 {
					redial.routeManager().noteAppSend(time.Now())
					redial.transport.watch(-test.appSend)
				}
				endTime := time.Now()
				redial.front.drop()
				if test.hasApp && 0 < test.appSend {
					redial.transport.watch(test.appSend)
					redial.routeManager().noteAppSend(time.Now())
				}
				redial.transport.watch(10 * time.Second)
				// a step of the watch, and the network's way back and forth
				const slack = 100 * time.Millisecond
				if dial := redial.firstDialSince(endTime, TransportModeH1); dial < test.want || test.want+slack < dial {
					t.Errorf("dialed %s after the end, want %s", dial, test.want)
				}
				if count := redial.front.connectCount(); count != 2 {
					t.Errorf("%d connections, want one more than before", count)
				}
			})
		})
	}
}

// A first dial that fails after the sleep, the network not back yet, is followed
// by the usual waits between dials and not by a row of dials, however much an app
// sends.
func TestFailedDialAfterASleepKeepsTheUsualWaits(t *testing.T) {
	testingSleepRedial(t, 4*time.Second, func(redial *sleepRedialTest) {
		redial.down.Store(true)
		redial.routeManager().noteAppSend(time.Now())
		redial.front.drop()
		for range 60 {
			redial.transport.watch(time.Second)
			redial.routeManager().noteAppSend(time.Now())
		}
		failures := testingDialFailureCount(redial.transport.transport.dialFailBackoff(TransportModeH1))
		t.Logf("%d dials failed in a minute", failures)
		if failures < 2 || 10 < failures {
			t.Errorf("%d dials failed in a minute, want the usual waits between them", failures)
		}
		requireDrawWindows(t, redial.draws, 0, 0)
		redial.down.Store(false)
		redial.transport.watch(time.Minute)
		if !redial.transport.transport.IsConnected() {
			t.Error("not connected again once the network was back")
		}
	})
}

// Dials that failed for a while are a minute apart. The first packet of an app after a
// sleep ends such a pause, on every carrier that waits, and none does while the phone
// stays awake or for a second time, nor while it only dozes for seconds. A pause that
// the platform asked for goes on.
func TestAppsPacketAfterASleepEndsThePauseOfFailedDials(t *testing.T) {
	h1, h3 := []TransportMode{TransportModeH1}, []TransportMode{TransportModeH3}
	down := func(test *sleepRedialTest) { test.down.Store(true) }
	asked := func(test *sleepRedialTest) {
		test.front.retryAfterSeconds.Store(120)
		test.front.rateLimited.Store(true)
	}
	for _, test := range []struct {
		name string
		mode TransportMode
		// the carriers that wait, the one with the longest dials first
		carriers  []TransportMode
		configure func(test *sleepRedialTest)
		sleep     bool
		// the phone sleeps for three seconds before each packet
		dozes bool
		sends bool
		// whether the carriers dial with the packet
		want bool
	}{
		{name: "h1", mode: TransportModeH1, carriers: h1, configure: down, sleep: true, sends: true, want: true},
		{name: "h1 and nobody sends", mode: TransportModeH1, carriers: h1, configure: down, sleep: true},
		{name: "h1 and dozing", mode: TransportModeH1, carriers: h1, configure: down, dozes: true, sends: true},
		{name: "h1 and awake", mode: TransportModeH1, carriers: h1, configure: down, sends: true},
		{name: "h1 and the platform asked for it", mode: TransportModeH1, carriers: h1, configure: asked, sleep: true, sends: true},
		{name: "h3", mode: TransportModeH3, carriers: h3, configure: down, sleep: true, sends: true, want: true},
		{name: "h3 and nobody sends", mode: TransportModeH3, carriers: h3, configure: down, sleep: true},
		{name: "h1 and h3 together", mode: TransportModeAuto, carriers: []TransportMode{TransportModeH1, TransportModeH3}, configure: down, sleep: true, sends: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			testingSleepRedialMode(t, test.mode, 0, test.configure, func(redial *sleepRedialTest) {
				failures := func(mode TransportMode) int {
					return testingDialFailureCount(redial.transport.transport.dialFailBackoff(mode))
				}
				// long enough for pauses of half a minute at least
				redial.transport.watch(10 * time.Minute)
				// one second into the pause of every carrier
				for tries := 0; ; tries++ {
					if 20 < tries {
						t.Fatal("the carriers were never in their pauses together")
					}
					before := failures(test.carriers[0])
					for i := 0; failures(test.carriers[0]) == before; i++ {
						if 3000 < i {
							t.Fatalf("no dial in 5 minutes after %d failed ones", before)
						}
						redial.transport.watch(100 * time.Millisecond)
					}
					pauseTime := time.Now()
					redial.transport.watch(time.Second)
					paused := true
					for _, mode := range test.carriers {
						paused = paused && redial.firstDialSince(pauseTime, mode) < 0
					}
					if paused {
						break
					}
				}
				before := map[TransportMode]int{}
				for _, mode := range test.carriers {
					before[mode] = failures(mode)
				}
				if test.sleep {
					testingSleepSince(10*time.Minute, &redial.routeManager().appSentTime)
				}
				wakeTime := time.Now()
				for range 10 {
					if test.dozes {
						testingSleepSince(3*time.Second, &redial.routeManager().appSentTime)
					}
					if test.sends {
						redial.routeManager().noteAppSend(time.Now())
					}
					redial.transport.watch(time.Second)
				}
				for _, mode := range test.carriers {
					dial := redial.firstDialSince(wakeTime, mode)
					t.Logf("%s dialed %s after the sleep", mode, dial)
					// the strategy's own pacing takes up to a second
					if dialed := 0 <= dial && dial < 2*time.Second; dialed != test.want || !test.want && 0 <= dial {
						t.Errorf("%s dialed %s after the sleep, want a dial at once = %t", mode, dial, test.want)
					}
				}
				if !test.want {
					return
				}
				// that dial fails too, and the next pause is the one that is due
				redial.transport.watch(15 * time.Second)
				for _, mode := range test.carriers {
					if failed := failures(mode); failed != before[mode]+1 {
						t.Errorf("%s has %d failed dials in a row, want one more than the %d before", mode, failed, before[mode])
					}
				}
			})
		})
	}
}

// The first packet of an app after each sleep is told, and no other.
func TestAppSendIsToldOncePerSleep(t *testing.T) {
	routeManager := NewRouteManager(t.Context(), "test")
	for i, step := range []struct {
		sleep bool
		want  bool
	}{
		{want: false},
		{sleep: true, want: true},
		{want: false},
		{sleep: true, want: true},
	} {
		if step.sleep {
			testingSleepSince(10*time.Minute, &routeManager.appSentTime)
			if routeManager.appSentAwake(time.Now()) {
				t.Fatalf("step %d: a packet from before the sleep counts after it", i)
			}
		}
		wait := routeManager.awaitAppSend()
		routeManager.noteAppSend(time.Now())
		told := false
		select {
		case <-wait.notify:
			told = true
		default:
		}
		if told != step.want {
			t.Fatalf("step %d: told = %t, want %t", i, told, step.want)
		}
		if told && wait.sleep.Round(time.Second) != 10*time.Minute {
			t.Fatalf("step %d: told a sleep of %s", i, wait.sleep)
		}
		if !routeManager.appSentAwake(time.Now()) {
			t.Fatalf("step %d: the packet does not count", i)
		}
	}
}

// Two apps send in the moment in which the host falls asleep, one just before it and one
// after it. Whichever of the two is stored last, the packet after the sleep counts, so
// no re-dial waits for a third one.
func TestAppsPacketAfterASleepCountsBesideOneFromBefore(t *testing.T) {
	newTimes := func(t *testing.T) (routeManager *RouteManager, before time.Time, after time.Time) {
		hostClock := newTestHostClock(t)
		routeManager = NewRouteManager(t.Context(), "test")
		routeManager.appSentTime.Store(hostClock.Now())
		hostClock.awake(5 * time.Second)
		before = hostClock.Now()
		hostClock.awake(time.Millisecond)
		hostClock.sleep(10 * time.Minute)
		return routeManager, before, hostClock.Now()
	}

	t.Run("the one from before is stored last", func(t *testing.T) {
		routeManager, before, after := newTimes(t)
		arrived, released := make(chan struct{}), make(chan struct{})
		routeManager.appSendStoreForTest = func(now time.Time) {
			if now.Equal(before) {
				close(arrived)
				<-released
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			routeManager.noteAppSend(before)
		}()
		<-arrived
		routeManager.noteAppSend(after)
		if !routeManager.appSentAwake(after) {
			t.Fatal("the packet after the sleep does not count while the other one waits")
		}
		close(released)
		<-done
		if !routeManager.appSentAwake(after) {
			t.Error("the packet after the sleep is forgotten")
		}
	})

	t.Run("the one from before is halfway stored", func(t *testing.T) {
		routeManager, before, after := newTimes(t)
		// what a store does, stopped after its first number
		stamp, value := &routeManager.appSentTime, hostTimeOf(before)
		version := stamp.version.Load()
		stamp.version.Store(version + 1)
		slot := &stamp.slots[(version/2+1)&1]
		slot.monotonic.Store(int64(value.monotonic))

		tries, again := 0, make(chan struct{})
		routeManager.appSendStoreForTest = func(now time.Time) {
			if tries++; tries == 2 {
				close(again)
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			routeManager.noteAppSend(after)
		}()
		// it found the other store under way, and tries again or left it at that
		select {
		case <-again:
		case <-done:
		}
		slot.wallNanos.Store(value.wallNanos)
		stamp.version.Store(version + 2)
		<-done
		if !routeManager.appSentAwake(after) {
			t.Error("the packet after the sleep is forgotten")
		}
	})
}

// What an exit's connection takes for an app's packet: what an app sends, and the
// tunnel's DNS connections while an app asks. Not what the device sends by itself.
func TestOnlyAnAppsPacketAsksForTheRedial(t *testing.T) {
	for _, test := range []struct {
		name  string
		marks groupMarks
		want  bool
	}{
		{name: "an app's packet", want: true},
		{name: "a question of an app", marks: groupMarkTunnel, want: true},
		{name: "a ping of an idle dns connection", marks: groupMarkTunnel | groupMarkUnasked},
		{name: "a control of the device", marks: groupMarkUnasked},
		{name: "a measurement", marks: groupMarkMeasurement},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			channel := newPacketTransferTestChannel()
			channel.ctx = ctx
			channel.client = &Client{routeManager: NewRouteManager(ctx, "test")}
			channel.sendTransferForTest = func(completed AckFunction) (bool, error) {
				completed(nil)
				return true, nil
			}
			testingSleepSince(10*time.Minute, &channel.client.routeManager.appSentTime)
			wait := channel.client.routeManager.awaitAppSend()
			packet := ipOosTcpPacketSequence(icmpTcpTestPath(4), tcpFlagAck, 100, []byte{1})
			path, err := ParseIpPath(packet)
			if err != nil {
				t.Fatal(err)
			}
			group := &parsedPacketGroup{
				packets:   []parsedPacket{{packet: MessagePoolCopy(packet), ipPath: path}},
				ipPath:    path,
				byteCount: ByteCount(len(packet)),
				marks:     test.marks,
			}
			if accepted, err := channel.SendGroupDetailedWithAck(group, 0, true); !accepted || err != nil {
				t.Fatalf("not sent: %v", err)
			}
			MessagePoolReturn(group.packets[0].packet)
			asked := false
			select {
			case <-wait.notify:
				asked = true
			default:
			}
			if asked != test.want || channel.client.routeManager.appSentAwake(time.Now()) != test.want {
				t.Fatalf("asked for the re-dial = %t, want %t", asked, test.want)
			}
		})
	}
}

// The tunnel's DNS connections send for an app from its question on until the host
// sleeps, over UDP and TCP. A name the device answers by itself needs no exit.
func TestDnsConnectionsSendForAnAppOnceItAsked(t *testing.T) {
	settings := DefaultUpgradeMuxSettings()
	settings.Dns.Fallback = nil
	for _, test := range []struct {
		name string
		ask  func(mux *UpgradeMux)
		want bool
	}{
		{name: "nobody asked", ask: func(mux *UpgradeMux) {}},
		{
			name: "a name over udp",
			ask: func(mux *UpgradeMux) {
				mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, "asked.example.", dnsmessage.TypeA, 1), 0)
			},
			want: true,
		},
		{
			name: "a name over tcp",
			ask: func(mux *UpgradeMux) {
				mux.resolveDnsTcpQuery(buildDnsQuery(t, "asked.example"))
			},
			want: true,
		},
		{
			name: "a name the device answers",
			ask: func(mux *UpgradeMux) {
				mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, "_dns.resolver.arpa.", dnsmessage.TypeSVCB, 1), 0)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			muxSettings := *settings
			dns := *settings.Dns
			dns.ResolveTimeout = 200 * time.Millisecond
			muxSettings.Dns = &dns
			mux, _ := newDotTestMux(t, &muxSettings)
			test.ask(mux)
			marks := mux.tunnelPacketMarks(time.Now())
			if marks&groupMarkTunnel == 0 {
				t.Fatal("a packet of the dns connections lost its mark")
			}
			if forApp := marks&groupMarkUnasked == 0; forApp != test.want {
				t.Fatalf("sends for an app = %t, want %t", forApp, test.want)
			}
			testingSleepSince(10*time.Minute, &mux.appAskedTime)
			if mux.tunnelPacketMarks(time.Now())&groupMarkUnasked == 0 {
				t.Fatal("a question from before the sleep counts after it")
			}
		})
	}
}

// Every packet of an app passes here.
func TestNoteAppSendAllocatesNothing(t *testing.T) {
	routeManager := NewRouteManager(t.Context(), "test")
	if allocs := testing.AllocsPerRun(1000, func() { routeManager.noteAppSend(time.Now()) }); allocs != 0 {
		t.Fatalf("%.1f allocations a packet, want none", allocs)
	}
}

func BenchmarkNoteAppSend(b *testing.B) {
	routeManager := NewRouteManager(b.Context(), "benchmark")
	b.ReportAllocs()
	for b.Loop() {
		routeManager.noteAppSend(time.Now())
	}
}

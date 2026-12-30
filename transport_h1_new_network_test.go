package connect

// A phone's transports after a network change: those that wait for their h1 claims,
// for an extender carrier's memory or behind an h3 dial when it comes.

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Waits until at least count transports wait for their h1 claims.
func (self *leaseTestDevice) awaitWaitingClaims(t *testing.T, count int) {
	t.Helper()
	waitingCount := func() (waitingCount int) {
		self.budget.root.mutex.Lock()
		defer self.budget.root.mutex.Unlock()
		for claim := range self.budget.reservations {
			if claim.class == platformTransportBudgetH1 && claim.waiting {
				waitingCount += 1
			}
		}
		return
	}
	for range 6000 {
		if count <= waitingCount() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%d transports wait for their claims, want %d: %+v", waitingCount(), count, self.budget.Stats())
}

// The network changes while transports wait for their claims. Their dials are
// paced as every re-dial that a network change asks for, within 250 ms. Each used
// to take a step of the pacing that new connections share, which is at its longest
// here, and three or more of them dialed after 10 s. The transport that keeps the
// room to dial through its extender may try that one first.
func TestTransportsThatWaitForTheirClaimsDialAtOnceAfterANetworkChange(t *testing.T) {
	const count = 9
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: count}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		time.Sleep(3 * time.Minute)
		device.awaitWaitingClaims(t, 3)
		device.tcpWorks.Store(true)
		for _, strategy := range device.strategies {
			for range 100 {
				strategy.NextConnectTime()
			}
		}
		device.changeNetwork()
		time.Sleep(time.Second)
		if h1Count := device.h1Count(); h1Count < count-1 {
			t.Errorf("%d of %d transports are connected a second later, want at least %d: %+v", h1Count, count, count-1, device.budget.Stats())
		}
	})
}

// Four of 12 transports are connected through their extender when the network
// changes. One of them keeps the room of its carrier for the next dial, and the
// other three leave theirs to the transports that wait. All four used to keep it,
// and a direct dial of the eight others had no memory until one of the four had
// proven tcp.
func TestOneTransportKeepsItsExtendersRoomAfterANetworkChange(t *testing.T) {
	const count = 12
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: count, relayedCount: count}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		time.Sleep(3 * time.Minute)
		if connectedCount, _ := device.connections(); connectedCount != 4 {
			t.Fatalf("%d transports are connected through the extender, want 4: %+v", connectedCount, device.budget.Stats())
		}
		device.changeNetwork()
		// before the first dial, which waits for its pacing
		synctest.Wait()
		roomCount := 0
		func() {
			device.budget.root.mutex.Lock()
			defer device.budget.root.mutex.Unlock()
			for claim := range device.budget.reservations {
				if claim.class == platformTransportBudgetH1 && claim.acquired && 0 < claim.carrierByteCount {
					roomCount += 1
				}
			}
		}()
		if roomCount != 1 {
			t.Errorf("%d transports keep the room of their extender's carrier, want 1: %+v", roomCount, device.budget.Stats())
		}
	})
}

// A transport without runners that waits for its h1 claim with an extender
// carrier's memory, which the claim of another transport leaves it all but 1 B of.
// The other one has the room of a carrier too, or h1 alone.
func newClaimWaitTestTransport(t *testing.T, otherHasRoom bool) (transport *PlatformTransport, wait *h1CarrierWait, other *platformTransportBudgetReservation) {
	t.Helper()
	strategy := NewClientStrategyWithDefaults(t.Context())
	t.Cleanup(strategy.Close)
	settings := DefaultPlatformTransportSettings()
	transport = &PlatformTransport{
		ctx:            t.Context(),
		log:            NewNoopLogger(),
		settings:       settings,
		clientStrategy: strategy,
		kickMonitor:    NewMonitor(),
		held:           NewMonitorValue(false),
		mode:           NewMonitorValue(TransportModeNone),
		failBackoff:    newDialFailureBackoff(settings.ReconnectTimeout, settings.ReconnectMaxTimeout),
	}
	otherByteCount := carrierRoomTestH1ByteCount
	if otherHasRoom {
		otherByteCount = leaseTestPlace
	}
	budget := NewPlatformTransportBudget(leaseTestPlace+otherByteCount-1, 0)
	other = budget.register(platformTransportBudgetH1, carrierRoomTestH1ByteCount, true)
	claim := budget.register(platformTransportBudgetH1, carrierRoomTestH1ByteCount, true)
	if !other.TryAcquire() || otherHasRoom && !(other.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) && other.TryAcquire()) {
		t.Fatalf("the other transport has no memory: %+v", budget.Stats())
	}
	if !claim.TryAcquire() {
		t.Fatalf("there is no memory for h1: %+v", budget.Stats())
	}
	claim.noteDial(true)
	if !claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
		t.Fatalf("the claim is not given back: %+v", budget.Stats())
	}
	other.noteDial(true)
	return transport, &h1CarrierWait{claim: claim, waitCount: 1}, other
}

// The network changes while a transport that has the memory for its extender's
// carrier waits for the pacing of its dial. It leaves the carrier's room to the
// others, as each that its extender had not connected, and dials without. It used
// to dial with the room.
func TestATransportInItsPacingLeavesTheExtendersRoomAfterANetworkChange(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 12}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		time.Sleep(3 * time.Minute)
		roomCount := func(paced bool) (count int) {
			device.budget.root.mutex.Lock()
			defer device.budget.root.mutex.Unlock()
			for _, transport := range device.transports {
				if claim := transport.h1BudgetReservation; claim.acquired && 0 < claim.carrierByteCount && !(paced && transport.h1Progress.Value().dialing) {
					count += 1
				}
			}
			return
		}
		device.wait(t, "a transport with the room waits for its pacing", 5*time.Minute, func() bool {
			for _, strategy := range device.strategies {
				for range 100 {
					strategy.NextConnectTime()
				}
			}
			synctest.Wait()
			return 0 < roomCount(true)
		})
		device.changeNetwork()
		synctest.Wait()
		if count := roomCount(false); 0 < count {
			t.Errorf("%d transports keep the room of an extender that connected none: %+v", count, device.budget.Stats())
		}
	})
}

// The network changes when a transport has just got the memory it waited for, and
// before it looks. Its dial is paced as every re-dial that a network change asks
// for, not as a new connection's, which waits for 10 s here.
func TestANetworkChangeAsAClaimIsAdmittedIsNotMissed(t *testing.T) {
	var device *leaseTestDevice
	changed := atomic.Bool{}
	// the memory and the place of every claim are withheld
	options := leaseTestDeviceOptions{transportCount: 1, noExtender: true, withheldCount: 16, h1Claimed: func() {
		if changed.CompareAndSwap(false, true) {
			device.changeNetwork()
		}
	}}
	runLeaseTestDevice(t, options, func(t *testing.T, testDevice *leaseTestDevice) {
		device = testDevice
		device.h3Blocked.Store(true)
		device.tcpWorks.Store(true)
		// a connection without memory for it ends, and its transport waits for that
		device.wait(t, "the claim is waited for", time.Minute, func() bool {
			claim := device.transports[0].h1BudgetReservation
			device.budget.root.mutex.Lock()
			defer device.budget.root.mutex.Unlock()
			return claim.waiting && !claim.deferred
		})
		for _, strategy := range device.strategies {
			for range 100 {
				strategy.NextConnectTime()
			}
		}
		if changed.Load() {
			t.Fatalf("the claim fits: %+v", device.budget.Stats())
		}
		device.budget.SetWithheld(0, 0)
		time.Sleep(time.Second)
		if h1Count := device.h1Count(); !changed.Load() || h1Count != 1 {
			t.Errorf("the network changed: %t, and %d transports are connected a second later, want 1: %+v", changed.Load(), h1Count, device.budget.Stats())
		}
	})
}

// The network changes while a transport pauses after a failed dial, before it
// waits for its extender's memory again. It dials with its h1 claim at once. It
// used to wait up to 5 s first, as on the old network.
func TestAClaimWaitAfterANetworkChangeDialsDirect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport, wait, _ := newClaimWaitTestTransport(t, false)
		transport.kickGeneration.Add(1)
		startTime := time.Now()
		result := transport.waitH1Claim(t.Context(), wait)
		if delay := time.Since(startTime); result != dialWaitElapsed || !wait.direct || 0 < delay {
			t.Errorf("the wait ended with %d after %s, for a dial without the extender: %t", result, delay, wait.direct)
		}
	})
}

// The network changes while a transport waits for its extender's memory, which another
// connection has for good. Its delay has grown to a minute, and there is memory for h1
// alone. It dials with that at once, without its extender.
func TestATransportThatWaitsDialsDirectlyWhenTheNetworkChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport, wait, other := newClaimWaitTestTransport(t, false)
		other.setConnected(false)
		wait.waitCount = 20
		const changeDelay = 10 * time.Second
		time.AfterFunc(changeDelay, func() {
			transport.kickGeneration.Add(1)
			transport.notifyKick()
		})
		startTime := time.Now()
		result := transport.waitH1Claim(t.Context(), wait)
		if delay := time.Since(startTime); result != dialWaitElapsed || !wait.direct || delay != changeDelay {
			t.Errorf("the network changes after %s. The wait ended with %d after %s, for a dial without the extender: %t", changeDelay, result, delay, wait.direct)
		}
	})
}

// A transport waits for its extender's memory for the 20th time, and may dial
// without the extender after a delay, which has grown to its longest, a minute. It
// is as short as the first one only while nothing connects the device and another
// transport dials its extender: then the direct dial is all the device has when
// tcp works again and nothing tells it. It used to be a minute then too. The next one
// for the memory waits longer, but not for ever when the dial that has the memory
// never ends, with an extender or without, and no longer when what has the memory
// does not dial.
func TestTheDelayOfADirectDialGrowsUnlessTheDeviceIsNotConnected(t *testing.T) {
	for _, other := range []struct {
		name               string
		hasRoom, connected bool
		parked             bool
		short, next        bool
	}{
		{name: "dials its extender", hasRoom: true, short: true},
		{name: "is connected by its extender", hasRoom: true, connected: true},
		{name: "is connected without one", connected: true},
		{name: "dials without an extender for ever", next: true},
		{name: "dials its extender for ever", hasRoom: true, short: true, next: true},
		{name: "has the memory for h1 and does not dial", parked: true},
	} {
		synctest.Test(t, func(t *testing.T) {
			transport, wait, claim := newClaimWaitTestTransport(t, other.hasRoom)
			if other.connected && other.hasRoom {
				(&carrierRoomTestTransport{name: "the other transport", claim: claim}).connect(t)
			} else if other.connected {
				claim.setConnected(false)
			}
			if other.parked {
				claim.park()
			}
			wait.waitCount = 20
			if !other.next && !other.parked {
				before := &carrierRoomTestTransport{name: "one that is before it", claim: claim.budget.register(platformTransportBudgetH1, carrierRoomTestH1ByteCount, true)}
				before.refuse(t)
				if before.ask() {
					t.Fatalf("there is memory for a carrier: %+v", claim.budget.Stats())
				}
				wait.claim.roomSequence = before.claim.roomSequence + 1
			}
			startTime := time.Now()
			if result := transport.waitH1Claim(t.Context(), wait); result != dialWaitElapsed || !wait.direct {
				t.Fatalf("the wait ended with %d, for a dial without the extender: %t", result, wait.direct)
			}
			delay, maxDelay := time.Since(startTime), transport.settings.H1CarrierRetryMaxDelay
			if other.next {
				delay -= 2 * transport.settings.WsHandshakeTimeout
			}
			if delay < 0 || other.short && transport.settings.ReconnectTimeout < delay || !other.short && delay != maxDelay {
				t.Errorf("another transport %s, and the direct dial comes after %s", other.name, time.Since(startTime))
			}
		})
	}
}

// A transport is to use h3, for which the budget has no memory, and h1 carries it
// instead. A network change reaches the claim of that h1 as every other: the stop of
// the moves was the old network's. The redial of the transport on the same network
// leaves the stop as it is.
func TestANetworkChangeReachesTheH1ThatCarriesInPlaceOfH3(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategySettings := DefaultClientStrategySettings()
		strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return nil, errLeaseTestRefused
			},
			PacketConnFactory: func(context.Context) (net.PacketConn, error) {
				return nil, errLeaseTestRefused
			},
		}
		strategy := NewClientStrategy(t.Context(), strategySettings)
		defer strategy.Close()
		settings := testingDefaultPlatformTransportSettings()
		settings.Log = NewNoopLogger()
		settings.h1RetainedByteAccounting = false
		settings.H1BudgetByteCount = carrierRoomTestH1ByteCount
		settings.H3BudgetByteCount = 5 * carrierRoomTestCarrierByteCount
		settings.PlatformTransportBudget = NewPlatformTransportBudget(3*carrierRoomTestCarrierByteCount, 0)
		transport := NewPlatformTransportWithTargetMode(t.Context(), strategy, NewRouteManager(t.Context(), "h3"), "ws://192.0.2.1:1",
			&ClientAuth{ByJwt: "testing", InstanceId: NewId()}, TransportModeH3, settings)
		defer transport.Close()
		time.Sleep(2 * settings.H3BudgetFallbackTimeout)
		claim, engaged := transport.h3BudgetFallback.h1ClaimIfEngaged()
		if !engaged {
			t.Fatalf("h1 does not carry in place of h3: %+v", settings.PlatformTransportBudget.Stats())
		}
		claim.stopMoves(time.Hour, time.Hour)
		transport.Kick()
		synctest.Wait()
		if !claim.areMovesStopped() {
			t.Error("the transport redials, and the stop is over")
		}
		transport.networkChanged()
		synctest.Wait()
		if claim.areMovesStopped() {
			t.Error("the network changed, and the stop of the old one goes on")
		}
	})
}

// A transport may only use extenders, since the user wants no other way or named
// extenders of his own, and waits for its extender's memory for the 20th time, which
// others have. Then the user takes that back, and the transport dials without an
// extender at once, though its delay has grown to a minute. It used to wait on for its
// extender's memory alone. When the user asks for it during a wait, the transport
// waits for that memory alone.
func TestATransportThatWaitsDialsDirectlyOnceItNeedNotUseExtenders(t *testing.T) {
	for _, setting := range []struct {
		name string
		set  func(strategy *ClientStrategy, extendersAlone bool)
	}{
		{name: "always use extenders", set: (*ClientStrategy).SetAlwaysUseExtenders},
		{name: "custom extenders", set: func(strategy *ClientStrategy, extendersAlone bool) {
			extenders := map[netip.Addr]string{}
			if extendersAlone {
				extenders[netip.MustParseAddr("198.51.100.40")] = ""
			}
			strategy.SetCustomExtenders(extenders)
		}},
	} {
		for _, extendersAlone := range []bool{true, false} {
			synctest.Test(t, func(t *testing.T) {
				transport, wait, other := newClaimWaitTestTransport(t, false)
				other.setConnected(false)
				wait.waitCount = 20
				setting.set(transport.clientStrategy, extendersAlone)
				const changeDelay = 10 * time.Second
				time.AfterFunc(changeDelay, func() { setting.set(transport.clientStrategy, !extendersAlone) })
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				startTime := time.Now()
				result := transport.waitH1Claim(ctx, wait)
				if delay := time.Since(startTime); delay != changeDelay {
					t.Errorf("%s is set: %t, and changes after %s. The wait goes on until %s", setting.name, extendersAlone, changeDelay, delay)
				}
				if want := map[bool]dialWait{true: dialWaitElapsed, false: dialWaitHeld}[extendersAlone]; result != want || wait.direct != extendersAlone {
					t.Errorf("%s is set until the change: %t. The wait ended with %d, want %d, for a dial without the extender: %t", setting.name, extendersAlone, result, want, wait.direct)
				}
			})
		}
	}
}

// The user turns "always use extenders" off while a transport is in its pause after a
// failed dial. The wait for its extender's memory that follows is its 20th, and the
// transport dials without the extender at once. It used to wait out its delay, since
// the change was over when the wait began.
func TestAClaimWaitAfterExtendersAreNotAllThatItMayUseDialsDirect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport, wait, other := newClaimWaitTestTransport(t, false)
		other.setConnected(false)
		wait.waitCount = 20
		transport.clientStrategy.SetAlwaysUseExtenders(true)
		wait.claim.noteDial(transport.dialsWithoutExtender())
		transport.clientStrategy.SetAlwaysUseExtenders(false)
		startTime := time.Now()
		result := transport.waitH1Claim(t.Context(), wait)
		if delay := time.Since(startTime); result != dialWaitElapsed || !wait.direct || 0 < delay {
			t.Errorf("the wait ended with %d after %s, for a dial without the extender: %t", result, delay, wait.direct)
		}
	})
}

// Whether the transport has its h1 claim, and whether the budget counts it as one
// that dials.
func (self *leaseTestDevice) h1ClaimState(i int) (acquired bool, dialing bool) {
	synctest.Wait()
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	claim := self.transports[i].h1BudgetReservation
	return claim.acquired, claim.dialing
}

// A transport is closed while it dials h1, and its client still has a message that
// came over an earlier connection. The transport keeps its claim until the client has
// let go of that, and the budget knows that it does not dial any more. It used to
// count as one that dials, and the next one for an extender's memory waited for it.
func TestATransportThatIsClosedKeepsItsClaimAndDoesNotDial(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 1}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		transport := device.transports[0]
		device.wait(t, "the transport dials", time.Minute, func() bool {
			acquired, dialing := device.h1ClaimState(0)
			return acquired && dialing
		})
		if transport.h1RetainedBudget == nil || !transport.h1RetainedBudget.receive.tryReserve(1) {
			t.Fatal("the transport does not count what its client has")
		}
		transport.Close()
		if acquired, dialing := device.h1ClaimState(0); !acquired || dialing {
			t.Errorf("the closed transport has its claim: %t, and dials: %t", acquired, dialing)
		}
		transport.h1RetainedBudget.receive.release(1)
		if acquired, _ := device.h1ClaimState(0); acquired {
			t.Error("the client has let go of the message, and the closed transport keeps its claim")
		}
	})
}

// A transport dials h1, and is then held by its owner, over the client limit, or
// with a refused credential. It keeps its claim meanwhile, and the budget knows that
// it does not dial, until it does again (platformTransportBudgetConnected).
func TestTheBudgetKnowsWhetherATransportDials(t *testing.T) {
	for _, hold := range []struct {
		name       string
		start, end func(transport *PlatformTransport)
	}{
		{
			name:  "held by its owner",
			start: func(transport *PlatformTransport) { transport.SetEnabled(false) },
			end:   func(transport *PlatformTransport) { transport.SetEnabled(true) },
		},
		{
			name: "over the client limit",
			start: func(transport *PlatformTransport) {
				transport.noteClientLimitClose(TransportModeH1, transport.authSnapshot().ProvideIntent, transport.clientLimitResetGeneration())
			},
		},
		{
			name: "with a refused credential",
			start: func(transport *PlatformTransport) {
				transport.noteCredentialRefusal(TransportModeH1, transport.authSnapshot().ByJwt, AuthorizationCloseRevoked)
			},
		},
	} {
		runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 1}, func(t *testing.T, device *leaseTestDevice) {
			device.h3Blocked.Store(true)
			transport := device.transports[0]
			device.wait(t, "the transport dials", time.Minute, func() bool {
				acquired, dialing := device.h1ClaimState(0)
				return acquired && dialing
			})
			hold.start(transport)
			// the longest that a dial which began before the hold can take
			time.Sleep(transport.settings.WsHandshakeTimeout)
			if acquired, dialing := device.h1ClaimState(0); !acquired || dialing {
				t.Errorf("%s: the transport has its claim: %t, and dials: %t", hold.name, acquired, dialing)
			}
			if hold.end != nil {
				hold.end(transport)
			}
			device.wait(t, "the transport dials again", time.Hour, func() bool {
				acquired, dialing := device.h1ClaimState(0)
				return acquired && dialing
			})
		})
	}
}

// A transport gets its first h1 claim and is held from its start: by its owner, or since
// the network has no address of its family. The budget takes a transport that has just got
// its claim for one that is about to dial. The runner tells it that this one does not,
// before it waits.
func TestATransportThatIsHeldFromItsStartDoesNotDialWithItsFirstClaim(t *testing.T) {
	restore := swapControlFamilyProbe(func(family int) bool { return family == 4 })
	t.Cleanup(restore)
	for _, hold := range []struct {
		name  string
		start func(settings *PlatformTransportSettings)
	}{
		{name: "held by its owner", start: func(settings *PlatformTransportSettings) {
			settings.StartDisabled, settings.AcquireH1ClaimWhileDisabled = true, true
		}},
		{name: "without an address of its family", start: func(settings *PlatformTransportSettings) { settings.IpFamily = 6 }},
	} {
		budget := NewPlatformTransportBudget(64*1024*1024, 4)
		settings := testingDefaultPlatformTransportSettings()
		settings.PlatformTransportBudget = budget
		parked := make(chan struct{}, 1)
		settings.heldParkForTest = func() {
			select {
			case parked <- struct{}{}:
			default:
			}
		}
		hold.start(settings)
		strategy := NewClientStrategyWithDefaults(t.Context())
		t.Cleanup(strategy.Close)
		transport := NewPlatformTransportWithTargetMode(t.Context(), strategy, NewRouteManager(t.Context(), hold.name),
			"wss://127.0.0.1:1", &ClientAuth{InstanceId: NewId()}, TransportModeH1, settings)
		t.Cleanup(transport.Close)
		select {
		case <-parked:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the runner does not wait: %s", hold.name, transport.State())
		}
		budget.root.mutex.Lock()
		acquired, dialing := transport.h1BudgetReservation.acquired, transport.h1BudgetReservation.dialing
		budget.root.mutex.Unlock()
		if !acquired || dialing {
			t.Errorf("%s: the transport has its claim: %t, and dials: %t", hold.name, acquired, dialing)
		}
	}
}

// A transport dials h1 and is then held by its owner. The memory for the extender of
// another one, which waits, is all but 1 B free beside it, so the next one for that
// memory waited for the dial to end and kept a third back, for whose h1 there is
// memory. Nobody knows when the hold ends, so the third is woken and has its turn. It
// may have no delay left that would make it ask again.
func TestATransportThatStopsDialingWakesThoseThatWait(t *testing.T) {
	budget := NewPlatformTransportBudget(leaseTestPlace+carrierRoomTestH1ByteCount-1, 0)
	holder, next, direct := newCarrierRoomTestTransport(budget, "holder", 0), newCarrierRoomTestTransport(budget, "next", 0), newCarrierRoomTestTransport(budget, "direct", 0)
	for _, transport := range []*carrierRoomTestTransport{next, direct} {
		if !transport.ask() || !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
			t.Fatalf("%s got no h1, or kept it: %+v", transport.name, budget.Stats())
		}
	}
	direct.claim.dropCarrierRoom()
	if !holder.ask() {
		t.Fatalf("no memory for h1: %+v", budget.Stats())
	}
	if next.ask() || !next.claim.isNextForRoom() {
		t.Fatalf("the next one has the memory, or does not wait for it: %+v", budget.Stats())
	}
	acquired, _, notify := direct.claim.TryAcquireOrPreempt(false)
	if acquired {
		t.Fatalf("the next one for the extender's memory keeps nobody back: %+v", budget.Stats())
	}

	holder.claim.park()
	select {
	case <-notify:
	default:
		t.Error("the transport stops dialing, and nobody that waits is woken")
	}
	if admitted := carrierRoomTestPasses([]*carrierRoomTestTransport{next, direct}); !slices.Equal(admitted, []string{"direct"}) {
		t.Errorf("admitted beside the transport that is held %v, want the one that needs no extender: %+v", admitted, budget.Stats())
	}
}

// A transport is the next one for its extender's memory, with which another
// dials. Its delay is over before that dial is, and it waits on all the same, for a
// dial through its extender. It used to dial without one then, and to be busy with
// that when the memory came free, turn after turn. When the other dial connects, the
// memory does not come free, and the transport dials without its extender.
func TestTheNextForAnExtendersMemoryWaitsForTheDialThatHasIt(t *testing.T) {
	const dialTimeout = 15 * time.Second
	for _, connects := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			transport, wait, other := newClaimWaitTestTransport(t, true)
			wait.waitCount = 2
			time.AfterFunc(dialTimeout, func() {
				if connects {
					(&carrierRoomTestTransport{name: "the other transport", claim: other}).connect(t)
				} else {
					other.giveBackForCarrier(carrierRoomTestCarrierByteCount, true)
				}
			})
			startTime := time.Now()
			result := transport.waitH1Claim(t.Context(), wait)
			if delay := time.Since(startTime); result != dialWaitElapsed || delay != dialTimeout || wait.direct != connects {
				t.Errorf("the other dial ends after %s and connects: %t. The wait ended with %d after %s, for a dial without the extender: %t", dialTimeout, connects, result, delay, wait.direct)
			}
		})
	}
}

// A transport is the next one for its extender's memory, and all that another holds
// of it is a dial without an extender. Its delay is over before that dial is, and it
// waits on all the same, for a dial through its extender. It used to dial without one
// then, and to go behind every other for it. When the other dial connects, the
// transport dials without its extender.
func TestTheNextForAnExtendersMemoryWaitsForADialWithoutOne(t *testing.T) {
	const dialTimeout = 15 * time.Second
	for _, connects := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			transport, wait, other := newClaimWaitTestTransport(t, false)
			wait.waitCount = 2
			time.AfterFunc(dialTimeout, func() {
				if connects {
					other.setConnected(false)
				} else {
					other.giveBackForCarrier(carrierRoomTestCarrierByteCount, true)
				}
			})
			startTime := time.Now()
			result := transport.waitH1Claim(t.Context(), wait)
			if delay := time.Since(startTime); result != dialWaitElapsed || delay != dialTimeout || wait.direct != connects {
				t.Errorf("the other dial ends after %s and connects: %t. The wait ended with %d after %s, for a dial without the extender: %t", dialTimeout, connects, result, delay, wait.direct)
			}
		})
	}
}

// The phone moves to a network on which tcp works and h3 does not. Every transport
// that has the memory dials without an extender at once, beside one dial that keeps
// the room for its extender's carrier and one of h3. Each used to wait for an
// extender's room, for the turn of an h3 dial, or for 3 s of a direct connection
// first: half of them were connected after 2 to 3 s, and the last after 4 to 6 s.
func TestTransportsDialAtOnceOnANewNetwork(t *testing.T) {
	for _, phone := range []struct{ count, relayedCount, want int }{
		// beside the room and one h3 dial, or a second one that had its memory just
		// then, there is memory for 8 claims. The one with the room may try its
		// silent extender first
		{count: 9, relayedCount: 0, want: 7},
		{count: 9, relayedCount: 9, want: 8},
		{count: 12, relayedCount: 0, want: 7},
		{count: 12, relayedCount: 12, want: 8},
	} {
		options := leaseTestDeviceOptions{transportCount: phone.count, relayedCount: phone.relayedCount}
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			device.h3Blocked.Store(true)
			device.extenderWorks.Store(true)
			device.directDialNanos.Store(int64(80 * time.Millisecond))
			time.Sleep(3 * time.Minute)
			device.tcpWorks.Store(true)
			device.changeNetwork()
			time.Sleep(time.Second)
			if h1Count := device.h1Count(); h1Count < phone.want {
				t.Errorf("%d of %d transports are connected a second later, want %d, with %d working extenders: %+v", h1Count, phone.count, phone.want, phone.relayedCount, device.budget.Stats())
			}
		})
	}
}

// The network changes while extenders carry transports. Those keep the room of
// their carriers for the next dial as far as every other transport has the memory
// for h1 alone beside them, and one of them in any case.
func TestExtendersKeepTheirRoomOnANewNetworkBesideTheOthersClaims(t *testing.T) {
	for _, keeps := range []struct{ extendedCount, waitingCount, want int }{
		{extendedCount: 4, waitingCount: 8, want: 1},
		{extendedCount: 4, waitingCount: 3, want: 2},
		{extendedCount: 4, waitingCount: 0, want: 4},
		{extendedCount: 1, waitingCount: 9, want: 1},
	} {
		self := newMoveTestBudget(t, keeps.extendedCount, 0, keeps.waitingCount)
		change := func() (count int) {
			for _, transport := range self.extended {
				transport.claim.startOnNewNetwork()
			}
			for _, transport := range self.extended {
				if transport.claim.keepsRoomOnNewNetwork() {
					count += 1
				}
			}
			return
		}
		if count := change(); count != keeps.want {
			t.Errorf("%d of %d transports keep their extenders' room beside %d that wait, want %d", count, keeps.extendedCount, keeps.waitingCount, keeps.want)
		}
		// the next change comes before any of them is connected again
		for _, transport := range self.extended {
			transport.leaveExtender()
		}
		if count := change(); count != keeps.want {
			t.Errorf("%d of %d transports keep their extenders' room after a second change, want %d", count, keeps.extendedCount, keeps.want)
		}
	}
}

// The network changes while h3 dials with the leases of three transports, and a
// fourth waits for h1. One of the dials keeps its turn, or none when h3 connected
// a transport until now, and the h1 claims may revoke the others at once. On a
// budget for all of it they may revoke none. Each used to keep its turn of 15 s.
func TestH3DialsLeaveTheirTurnsOnANewNetworkToTheH1Claims(t *testing.T) {
	claimByteCount := 4 * carrierRoomTestH1ByteCount
	for _, revocable := range []struct {
		totalByteCount ByteCount
		connected      bool
		want           int
	}{
		{totalByteCount: claimByteCount + 2*leaseTestH3ByteCount - 1, want: 2},
		{totalByteCount: claimByteCount + 2*leaseTestH3ByteCount, want: 1},
		{totalByteCount: claimByteCount + 3*leaseTestH3ByteCount, want: 0},
		{totalByteCount: claimByteCount + 2*leaseTestH3ByteCount - 1, connected: true, want: 2},
	} {
		budget := NewPlatformTransportBudget(revocable.totalByteCount, 0)
		transports := newLeaseTestTransports(t, budget, 4)
		waiting := transports[3]
		for _, transport := range transports {
			transport.refuseWithoutMemory(t)
		}
		for _, transport := range transports[:3] {
			transport.takeLease()
		}
		transports[0].setH3Connected(revocable.connected)
		count := func() (count int) {
			budget.root.mutex.Lock()
			defer budget.root.mutex.Unlock()
			for _, transport := range transports[:3] {
				if waiting.claim.canRevokeLeaseLocked(transport.lease) {
					count += 1
				}
			}
			return
		}
		if count := count(); 0 < count {
			t.Fatalf("an h1 claim that was given back may revoke %d leases in their turns", count)
		}
		for range 2 {
			for _, transport := range transports {
				transport.claim.startOnNewNetwork()
			}
			if count := count(); count != revocable.want {
				t.Errorf("h3 connected one: %t, total %d: an h1 claim may revoke %d of 3 leases on a new network, want %d", revocable.connected, revocable.totalByteCount, count, revocable.want)
			}
		}
	}
}

package connect

// A phone's transports after a network change: those that wait for their h1 claims,
// for an extender carrier's memory or behind an h3 dial when it comes.

import (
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
	if !claim.TryAcquire() || !claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
		t.Fatalf("the claim is not given back: %+v", budget.Stats())
	}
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
	options := leaseTestDeviceOptions{transportCount: 1, noExtender: true, withheldCount: 12, h1Claimed: func() {
		if changed.CompareAndSwap(false, true) {
			device.changeNetwork()
		}
	}}
	runLeaseTestDevice(t, options, func(t *testing.T, testDevice *leaseTestDevice) {
		device = testDevice
		device.h3Blocked.Store(true)
		device.tcpWorks.Store(true)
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

// A transport waits for its extender's memory for the 20th time, and may dial
// without the extender after a delay, which has grown to its longest, a minute. It
// is as short as the first one only while nothing connects the device and another
// transport dials its extender: then the direct dial is all the device has when
// tcp works again and nothing tells it. It used to be a minute then too. The next one
// for the memory waits longer, but not for ever when what has the memory never ends.
func TestTheDelayOfADirectDialGrowsUnlessTheDeviceIsNotConnected(t *testing.T) {
	for _, other := range []struct {
		name               string
		hasRoom, connected bool
		short, next        bool
	}{
		{name: "dials its extender", hasRoom: true, short: true},
		{name: "is connected by its extender", hasRoom: true, connected: true},
		{name: "is connected without one", connected: true},
		{name: "has the memory for h1 and does not dial", next: true},
	} {
		synctest.Test(t, func(t *testing.T) {
			transport, wait, claim := newClaimWaitTestTransport(t, other.hasRoom)
			if other.connected && other.hasRoom {
				(&carrierRoomTestTransport{name: "the other transport", claim: claim}).connect(t)
			} else if other.connected {
				claim.setConnected(false)
			}
			wait.waitCount = 20
			if !other.next {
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
				maxDelay += 2 * transport.settings.WsHandshakeTimeout
			}
			if other.short && transport.settings.ReconnectTimeout < delay || !other.short && delay != maxDelay {
				t.Errorf("another transport %s, and the direct dial comes after %s", other.name, delay)
			}
		})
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
				transport.claim.resumeMoves()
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
				transport.claim.resumeMoves()
			}
			if count := count(); count != revocable.want {
				t.Errorf("h3 connected one: %t, total %d: an h1 claim may revoke %d of 3 leases on a new network, want %d", revocable.connected, revocable.totalByteCount, count, revocable.want)
			}
		}
	}
}

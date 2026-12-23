package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// Whether an extender carries the h1 connection of the transport.
func (self *leaseTestDevice) hasExtenderCarrier(i int) bool {
	claim := self.transports[i].h1BudgetReservation
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	return claim.connected && 0 < claim.carrierUsedByteCount
}

func (self *leaseTestDevice) extenderCarrierCount() (count int) {
	for i := range self.transports {
		if self.hasExtenderCarrier(i) {
			count += 1
		}
	}
	return
}

// Fails unless every transport is connected within the duration, and is a minute
// later.
func (self *leaseTestDevice) checkAllConnect(t *testing.T, what string, duration time.Duration) {
	t.Helper()
	allConnected := func() bool {
		connectedCount, _ := self.connections()
		return connectedCount == len(self.transports)
	}
	self.wait(t, what, duration, allConnected)
	time.Sleep(time.Minute)
	if connectedCount, _ := self.connections(); !allConnected() {
		t.Errorf("%s: %d of %d transports are connected a minute later: %+v", what, connectedCount, len(self.transports), self.budget.Stats())
	}
}

// The networks that a phone is on before tcp works: with an extender that works,
// one that is silent, or none, and with h3 or without. It has 12 transports, or
// 9 while the memory of its two other provider carriers is withheld. The direct
// dial takes longer than the extender's, so an extender that works wins every
// race against it.
func runEachTestExtenderMoveNetwork(t *testing.T, test func(t *testing.T, what string, device *leaseTestDevice)) {
	for _, count := range []int{9, 12} {
		for _, extender := range []string{"a working extender", "a silent extender", "no extender"} {
			for _, h3Blocked := range []bool{false, true} {
				options := leaseTestDeviceOptions{transportCount: count, noExtender: extender == "no extender"}
				if extender == "a working extender" {
					options.relayedCount = count
				}
				if count == 9 {
					options.withheldCount = 2
				}
				what := map[bool]string{false: " and h3", true: " and no h3"}[h3Blocked]
				runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
					device.h3Blocked.Store(h3Blocked)
					device.extenderWorks.Store(true)
					device.directDialNanos.Store(int64(500 * time.Millisecond))
					time.Sleep(3 * time.Minute)
					test(t, map[int]string{9: "9 transports with ", 12: "12 transports with "}[count]+extender+what, device)
				})
			}
		}
	}
}

// The phone moves to a network on which tcp works, and every transport is
// connected within seconds, whatever carried it before. A working extender kept
// up to 4 transports, at more than twice the memory of a direct connection, and
// as many others had none.
func TestEveryTransportConnectsAfterANetworkChangeThatBringsTcp(t *testing.T) {
	runEachTestExtenderMoveNetwork(t, func(t *testing.T, what string, device *leaseTestDevice) {
		device.tcpWorks.Store(true)
		device.changeNetwork()
		device.checkAllConnect(t, what, 20*time.Second)
	})
}

// tcp works again and nothing tells the phone. A transport that waits tries tcp
// within a minute, and seconds later every one is connected. The carriers of a
// working extender for 4 of 9 transports leave less than an h1 claim, so that one
// has no memory to dial h1 without an extender. It opens a connection that carries
// nothing instead. Without that the 5 others had no connection until the network
// changed.
func TestEveryTransportConnectsOnceTcpWorksAgain(t *testing.T) {
	runEachTestExtenderMoveNetwork(t, func(t *testing.T, what string, device *leaseTestDevice) {
		device.tcpWorks.Store(true)
		device.checkAllConnect(t, what, 90*time.Second)
	})
}

// The network lets a direct connection open and cuts it 5 s later, for half an
// hour, and the extender works. Of 12 transports some dial without an extender,
// and of 9 none has the memory for that, and a connection that carries nothing
// shows the same. One transport leaves its extender for a direct
// connection, loses that, and is back with the extender. No other follows, and
// as many are connected through the extender as before. On the next network tcp
// works, and every transport connects.
func TestADirectConnectionThatIsCutEndsTheMovesOffTheExtender(t *testing.T) {
	runTestDirectConnectionThatIsCut(t, leaseTestDeviceOptions{transportCount: 12, relayedCount: 12})
	runTestDirectConnectionThatIsCut(t, leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2})
}

func runTestDirectConnectionThatIsCut(t *testing.T, options leaseTestDeviceOptions) {
	runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		device.directDialNanos.Store(int64(500 * time.Millisecond))
		time.Sleep(3 * time.Minute)
		extended := map[int]bool{}
		for i := range device.transports {
			if device.hasExtenderCarrier(i) {
				extended[i] = true
			}
		}
		if len(extended) != 4 {
			t.Fatalf("an extender carries %d transports, want 4: %+v", len(extended), device.budget.Stats())
		}
		_, startCounts := device.connections()

		device.directLifeNanos.Store(int64(5 * time.Second))
		device.tcpWorks.Store(true)
		time.Sleep(30 * time.Minute)
		_, lostCounts := device.connections()
		lostCount := 0
		for i := range extended {
			lostCount += lostCounts[i] - startCounts[i]
		}
		// its extender's connection, and the direct one it left it for
		if 2 < lostCount {
			t.Errorf("%d transports: those that an extender carried lost %d connections in half an hour, want at most 2", options.transportCount, lostCount)
		}
		if count := device.extenderCarrierCount(); count != 4 {
			t.Errorf("an extender carries %d transports, and carried 4: %+v", count, device.budget.Stats())
		}

		device.directLifeNanos.Store(0)
		device.changeNetwork()
		device.checkAllConnect(t, "tcp works on the next network", 20*time.Second)
	})
}

// The same network, with an extender that does not answer and without h3: direct
// connections of 5 s are all that it lets the transports have. Each that loses its
// connection dials again at once, and nearly all of them are connected all the
// time. Each used to leave its memory and to wait for its extender next, and half
// of them were connected.
func TestTransportsWithoutAnotherWayDialAgainWhenTheirConnectionsAreCut(t *testing.T) {
	for _, count := range []int{5, 12} {
		runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: count}, func(t *testing.T, device *leaseTestDevice) {
			device.h3Blocked.Store(true)
			time.Sleep(3 * time.Minute)
			device.directLifeNanos.Store(int64(5 * time.Second))
			device.tcpWorks.Store(true)
			device.changeNetwork()
			time.Sleep(time.Minute)
			sum, sampleCount := 0, 6000
			for range sampleCount {
				time.Sleep(100 * time.Millisecond)
				connectedCount, _ := device.connections()
				sum += connectedCount
			}
			if 10*sum < 9*count*sampleCount {
				t.Errorf("%.2f of %d transports are connected in the mean, want at least nine tenths: %+v", float64(sum)/float64(sampleCount), count, device.budget.Stats())
			}
		})
	}
}

// tcp works, but not for a transport that leaves its extender. When another's
// direct connection has proven tcp, one leaves, finds no direct connection, and is
// back with the extender in the room it kept. No other follows for half an hour.
func TestAMoveWhoseDirectDialFailsGoesBackToTheExtender(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 12, relayedCount: 12}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		time.Sleep(3 * time.Minute)
		_, startCounts := device.connections()
		extendedCount := device.extenderCarrierCount()
		device.movesFail.Store(true)
		device.tcpWorks.Store(true)
		device.wait(t, "a direct connection", 2*time.Minute, func() bool {
			return extendedCount < device.h1Count()
		})
		time.Sleep(time.Minute)
		check := func(when string) {
			_, lostCounts := device.connections()
			lostCount := 0
			for i := range lostCounts {
				lostCount += lostCounts[i] - startCounts[i]
			}
			if count := device.extenderCarrierCount(); lostCount != 1 || count != extendedCount {
				t.Errorf("%s: %d connections ended, want 1, and an extender carries %d transports, want %d: %+v", when, lostCount, count, extendedCount, device.budget.Stats())
			}
		}
		check("a minute later")
		time.Sleep(30 * time.Minute)
		check("half an hour later")
	})
}

// tcp stays blocked. The transports that an extender carries are the only ones
// connected, others wait for their memory, and none leaves its extender.
func TestTheOnlyConnectedTransportsStayWithTheirExtender(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 12, relayedCount: 1}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		// beside the h3 leases there may be one place, for 12 transports whose
		// dials of a silent extender take 15 s: 3 minutes for a round
		device.wait(t, "the extender carries one transport", 15*time.Minute, func() bool {
			return device.extenderCarrierCount() == 1
		})
		time.Sleep(30 * time.Minute)
		connectedCount, lostCounts := device.connections()
		if connectedCount != 1 || lostCounts[0] != 0 || !device.hasExtenderCarrier(0) {
			t.Errorf("%d transports are connected, and the one with the extender lost %d connections: %+v", connectedCount, lostCounts[0], device.budget.Stats())
		}
	})
}

// 3 of 12 transports may use nothing but their extender. The phone moves to a
// network on which tcp works, and for ten minutes the memory of their carriers
// is what others wait for. They stay with the extender.
func TestATransportThatMayOnlyUseExtendersNeverLeavesThem(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, extenderOnlyCount: 3}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		device.directDialNanos.Store(int64(500 * time.Millisecond))
		time.Sleep(3 * time.Minute)
		device.tcpWorks.Store(true)
		device.changeNetwork()
		time.Sleep(10 * time.Second)
		onlyExtenders := func() (count int) {
			for i := range 3 {
				if device.hasExtenderCarrier(i) {
					count += 1
				}
			}
			return
		}
		device.wait(t, "the three are connected through their extender", time.Minute, func() bool {
			return onlyExtenders() == 3
		})
		_, startCounts := device.connections()
		time.Sleep(10 * time.Minute)
		connectedCount, lostCounts := device.connections()
		for i := range 3 {
			if lostCounts[i] != startCounts[i] {
				t.Errorf("transport %d left its extender", i)
			}
		}
		// what the budget has beside three carriers
		if onlyExtenders() != 3 || connectedCount != 7 {
			t.Errorf("%d transports are connected, %d of them with their extender alone, want 7 and 3: %+v", connectedCount, onlyExtenders(), device.budget.Stats())
		}
	})
}

// Extenders carry 4 of 9 transports, no other has the memory to dial h1, and one
// probes tcp. A dial that needs all of the dial ledger gets it at once while the
// probe dials, and while the probe holds its connection. When the transports
// close, the probe holds nothing any more.
func TestNobodyWaitsForTheMemoryOfAProbe(t *testing.T) {
	options := leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2, dialLedgerByteCount: mib(1)}
	runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		time.Sleep(3 * time.Minute)
		if count := device.extenderCarrierCount(); count != 4 {
			t.Fatalf("an extender carries %d transports, want 4: %+v", count, device.budget.Stats())
		}
		takeLedger := func(what string) {
			t.Helper()
			reserved, waiter := device.dialLedger.tryReserveOrQueue(options.dialLedgerByteCount)
			if !reserved {
				synctest.Wait()
				select {
				case <-waiter.ready:
				default:
					t.Fatalf("a dial waits while a probe %s: %+v", what, device.dialLedger.Stats())
				}
			}
			device.dialLedger.Release(options.dialLedgerByteCount)
		}
		device.wait(t, "a probe dials", 2*time.Minute, func() bool { return 0 < device.dialLedger.UsedByteCount() })
		takeLedger("dials")
		device.tcpWorks.Store(true)
		device.wait(t, "a probe holds its connection", 2*time.Minute, func() bool { return 0 < device.dialLedger.CountedByteCount() })
		takeLedger("holds its connection")
		if device.dialLedger.CountedByteCount() == 0 {
			t.Error("the probe ended its connection for a dial, which does not need its memory")
		}
		for _, transport := range device.transports {
			transport.Close()
		}
		synctest.Wait()
		if heldByteCount := device.dialLedger.HeldByteCount(); 0 < heldByteCount {
			t.Errorf("the transports are closed, and the dial ledger holds %d bytes: %+v", heldByteCount, device.dialLedger.Stats())
		}
	})
}

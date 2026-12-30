package connect

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Runs the test on a phone of so many Auto transports that know no extender, on a
// network that answers no tcp dial and on one that refuses each at once.
func runWithoutTcp(t *testing.T, options leaseTestDeviceOptions, test func(t *testing.T, device *leaseTestDevice)) {
	options.noExtender = true
	for _, refused := range []bool{false, true} {
		name := "unanswered"
		if refused {
			name = "refused"
		}
		t.Run(name, func(t *testing.T) {
			options := options
			options.start = func(device *leaseTestDevice) { device.refused.Store(refused) }
			runLeaseTestDevice(t, options, test)
		})
	}
}

func (self *leaseTestDevice) waitConnected(t *testing.T, count int, duration time.Duration) {
	t.Helper()
	self.wait(t, "the connections", duration, func() bool {
		connectedCount, _ := self.connections()
		return connectedCount == count
	})
}

// The h1 dials that wait for tcp hold nothing of the memory for dials, so h3 connects
// long before the first of them ends (ConnectSettings.RequestTimeout).
func TestH3ConnectsWhileH1DialsWaitForTcp(t *testing.T) {
	runWithoutTcp(t, leaseTestDeviceOptions{transportCount: 6, withheldCount: 2, dialLedgerByteCount: mib(1)}, func(t *testing.T, device *leaseTestDevice) {
		device.wait(t, "the first connection", 10*time.Second, func() bool {
			connectedCount, _ := device.connections()
			return 0 < connectedCount
		})
	})
}

// A transport without a tcp connection holds nothing of the memory for connections, so
// h3 connects as many as that memory is enough for.
func TestH1WithoutTcpLeavesItsMemoryToH3(t *testing.T) {
	runWithoutTcp(t, leaseTestDeviceOptions{transportCount: 7, withheldCount: 2}, func(t *testing.T, device *leaseTestDevice) {
		device.waitConnected(t, 7, time.Minute)
		time.Sleep(5 * time.Minute)
		device.waitConnected(t, 7, 0)
		device.checkKept(t)
	})
}

// A transport that is made beside connected ones on such a network connects too, and
// ends no connection of theirs.
func TestANewTransportWithoutTcpKeepsTheOthersConnected(t *testing.T) {
	runWithoutTcp(t, leaseTestDeviceOptions{transportCount: 6, laterCount: 1}, func(t *testing.T, device *leaseTestDevice) {
		device.waitConnected(t, 5, time.Minute)
		device.addTransport()
		device.waitConnected(t, 6, time.Minute)
		device.checkKept(t)
	})
}

// The memory of an h1 connection goes to h3 when the device comes from a network where
// tcp works to one where it does not.
func TestH1LeavesItsMemoryToH3OnANetworkWithoutTcp(t *testing.T) {
	runWithoutTcp(t, leaseTestDeviceOptions{transportCount: 7, withheldCount: 2}, func(t *testing.T, device *leaseTestDevice) {
		device.tcpWorks.Store(true)
		device.wait(t, "h1 everywhere", 2*time.Minute, func() bool { return device.h1Count() == 7 })
		device.tcpWorks.Store(false)
		device.changeNetwork()
		device.wait(t, "h3 everywhere", time.Minute, func() bool {
			connectedCount, _ := device.connections()
			return connectedCount == 7 && device.h1Count() == 0
		})
	})
}

// When tcp works again every transport moves to h1, and none is without a connection
// meanwhile: an h1 connection takes the place of its own transport's h3 connection, and
// not that of another's. The memory of its dial is free again then, also when there was no
// room for the h1 connection beside the h3 one.
func TestH1TakesOnlyItsOwnTransportsPlace(t *testing.T) {
	for _, row := range []struct{ transports, withheld int }{{7, 2}, {1, 11}} {
		t.Run(fmt.Sprint(row.transports), func(t *testing.T) {
			runWithoutTcp(t, leaseTestDeviceOptions{transportCount: row.transports, withheldCount: row.withheld, dialLedgerByteCount: mib(1)}, func(t *testing.T, device *leaseTestDevice) {
				device.waitConnected(t, row.transports, time.Minute)
				device.tcpWorks.Store(true)
				since := make([]time.Time, row.transports)
				device.wait(t, "h1 everywhere", 3*time.Minute, func() bool {
					h1Count := device.h1Count()
					device.stateLock.Lock()
					defer device.stateLock.Unlock()
					for i, liveCount := range device.liveCounts {
						if 0 < liveCount {
							since[i] = time.Time{}
						} else if since[i].IsZero() {
							since[i] = time.Now()
						} else if time.Second < time.Since(since[i]) {
							t.Fatalf("transport %d is without a connection for more than 1s", i)
						}
					}
					return h1Count == row.transports
				})
				device.wait(t, "the memory of the dials", time.Minute, func() bool { return device.dialLedger.UsedByteCount() == 0 })
			})
		})
	}
}

func (self *leaseTestDevice) connectedTransports() (connected []int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i, liveCount := range self.liveCounts {
		if 0 < liveCount {
			connected = append(connected, i)
		}
	}
	return
}

// The failures that the transports' strategies have noted for their dialers.
func (self *leaseTestDevice) dialerErrorCount() (count int) {
	for _, strategy := range self.strategies {
		for dialer := range strategy.dialerWeights(true) {
			dialer.mutex.Lock()
			count += int(dialer.errorCount)
			dialer.mutex.Unlock()
		}
	}
	return
}

// A transport whose direct dials have no answer connects through an extender that the app
// found, which is dialed after every direct dialer, within its first dial.
func TestAnExtenderThatTheAppFoundHasItsTurn(t *testing.T) {
	options := leaseTestDeviceOptions{transportCount: 1, relayedCount: 1, withheldCount: 2, tcpExtender: true, foundExtender: true, dialLedgerByteCount: mib(1)}
	options.start = func(device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
	}
	runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
		device.waitConnected(t, 1, DefaultClientStrategySettings().RequestTimeout)
	})
}

// Transports that find no memory for their connection wait for it. They do not dial
// again meanwhile, the network is not blamed, and after a network change the transports
// that were connected are connected again.
func TestTransportsWithoutMemoryForTheirConnectionWait(t *testing.T) {
	for _, row := range []struct{ transports, withheld int }{{10, 6}, {16, 2}} {
		t.Run(fmt.Sprint(row.transports), func(t *testing.T) {
			options := leaseTestDeviceOptions{transportCount: row.transports, withheldCount: row.withheld, noExtender: true, dialLedgerByteCount: mib(1)}
			options.start = func(device *leaseTestDevice) {
				device.tcpWorks.Store(true)
				device.h3Blocked.Store(true)
			}
			runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
				time.Sleep(10 * time.Minute)
				before := device.connectedTransports()
				if len(before) == 0 || len(before) == row.transports {
					t.Fatalf("%d of %d transports are connected", len(before), row.transports)
				}
				// one dial for each, and one more for those that then waited
				if dialCount := int(device.tcpDialCount.Load()); 2*row.transports < dialCount {
					t.Errorf("%d tcp dials in 10 minutes", dialCount)
				}
				if errorCount := device.dialerErrorCount(); errorCount != 0 {
					t.Errorf("%d failures are noted on a network that works", errorCount)
				}
				device.changeNetwork()
				time.Sleep(time.Minute)
				if after := device.connectedTransports(); !slices.Equal(before, after) {
					t.Errorf("%v are connected before the network change, and %v after it", before, after)
				}
			})
		})
	}
}

// A transport that replaces a connected one connects beside it, in the memory of one,
// also when its first dial fails.
func TestAReplacementConnectsAfterAFailedDial(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("the first dial fails %t", fails), func(t *testing.T) {
			options := leaseTestDeviceOptions{transportCount: 2, laterCount: 1, withheldCount: 11, noExtender: true, dialLedgerByteCount: mib(1)}
			options.start = func(device *leaseTestDevice) {
				device.tcpWorks.Store(true)
				device.h3Blocked.Store(true)
			}
			runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
				device.wait(t, "the first transport", time.Minute, func() bool { return device.h1Count() == 1 })
				device.directRateLimited.Store(fails)
				device.addTransport()
				if !device.transports[1].CanMakeBeforeBreakFrom(device.transports[0]) {
					t.Fatal("the transport is no replacement of the first")
				}
				time.Sleep(2 * time.Second)
				device.directRateLimited.Store(false)
				device.wait(t, "the replacement", time.Minute, func() bool {
					mode, _ := device.transports[1].activeMode()
					return mode == TransportModeH1
				})
			})
		})
	}
}

// A claim that waits with Acquire goes before a lease whose owner asks for it again at
// once, also when it was registered as deferred.
func TestAWaitingClaimIsNotDeferred(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewPlatformTransportBudget(kib(100), 0)
		lease := budget.registerWithPriority(platformTransportBudgetH3Auto, kib(100), false, 0)
		stop, stopped := make(chan struct{}), make(chan struct{})
		var yieldCount atomic.Int64
		go func() {
			defer close(stopped)
			for yieldCount.Load() < 1000 && lease.Acquire(t.Context()) {
				select {
				case <-lease.PreemptNotify():
				case <-stop:
					return
				}
				time.Sleep(time.Millisecond)
				yieldCount.Add(1)
				lease.Yield()
			}
		}()
		synctest.Wait()
		claim := budget.registerWithPriorityDeferred(platformTransportBudgetH1, kib(60), true, 0, true)
		if !claim.Acquire(t.Context()) {
			t.Fatal("the claim is not admitted")
		}
		if count := yieldCount.Load(); 1 < count {
			t.Errorf("the lease is given back %d times before the claim is admitted", count)
		}
		claim.Release()
		close(stop)
		<-stopped
		lease.Release()
	})
}

// The claim of an h1 connection takes the memory of an h3 connection that its transport can
// do without, and not that of one that is its transport's only connection.
func TestAnH1ClaimLeavesTheOnlyConnectionOfAnother(t *testing.T) {
	for _, row := range []struct{ h3, h1, takes bool }{{false, false, true}, {true, false, false}, {true, true, true}} {
		t.Run(fmt.Sprintf("connected over h3 %t, over h1 %t", row.h3, row.h1), func(t *testing.T) {
			budget := NewPlatformTransportBudget(kib(100), 0)
			lease := budget.registerWithPriority(platformTransportBudgetH3Auto, kib(90), false, 0)
			defer lease.Release()
			ownClaim := budget.registerWithPriorityDeferred(platformTransportBudgetH1, kib(10), true, 0, true)
			defer ownClaim.Release()
			ownClaim.setTransportLease(lease)
			if !lease.TryAcquire() || !ownClaim.TryAcquire() {
				t.Fatal("the transport does not have its memory")
			}
			if row.h3 {
				lease.setModeConnected(true)
			}
			if row.h1 {
				ownClaim.setConnected(false)
			}
			claim := budget.registerWithPriorityDeferred(platformTransportBudgetH1, kib(60), true, 0, true)
			defer claim.Release()
			admitted, takes, _ := claim.TryAcquireOrPreempt(false)
			if admitted || takes != row.takes {
				t.Errorf("the claim is admitted %t and takes the lease %t, want %t", admitted, takes, row.takes)
			}
		})
	}
}

// A network on which tcp opens and h1 does not connect ends no h3 connection.
func TestH3StaysConnectedWhileH1DoesNotConnect(t *testing.T) {
	for _, limited := range []bool{false, true} {
		name := "no answer"
		if limited {
			name = "refused by the platform"
		}
		t.Run(name, func(t *testing.T) {
			runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 7, withheldCount: 2, noExtender: true, dialLedgerByteCount: mib(1)}, func(t *testing.T, device *leaseTestDevice) {
				device.waitConnected(t, 7, 2*time.Minute)
				device.directRateLimited.Store(limited)
				device.directUnanswered.Store(!limited)
				device.tcpWorks.Store(true)
				time.Sleep(10 * time.Minute)
				device.waitConnected(t, 7, 0)
				device.checkKept(t)
			})
		})
	}
}

// An h1 connection that is up waits for the memory of the h3 lease that its claim revoked. A
// change of the network meanwhile ends the wait and the connection, which is of the network
// before. h1 dials on the new one once there is memory.
func TestANetworkChangeEndsTheWaitForAConnectionsMemory(t *testing.T) {
	works := func(device *leaseTestDevice) { device.tcpWorks.Store(true) }
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 1, heldCount: 1, noExtender: true, start: works}, func(t *testing.T, device *leaseTestDevice) {
		stats := device.budget.Stats()
		lease := device.budget.registerWithPriority(platformTransportBudgetH3Auto, stats.TotalByteCount-stats.UsedByteCount, false, 0)
		defer lease.Release()
		if !lease.TryAcquire() {
			t.Fatalf("the lease does not have its memory: %+v", stats)
		}
		device.transports[0].SetEnabled(true)
		device.wait(t, "the connection that waits for memory", time.Minute, func() bool {
			return device.h1Front.openConnectCount() == 1 && device.budget.Stats().PreemptedH3Count != device.startPreemptedCount
		})
		time.Sleep(time.Minute)
		device.waitConnected(t, 0, 0)
		if openCount, dialCount := device.h1Front.openConnectCount(), device.h1Front.connectCount(); openCount != 1 || dialCount != 1 {
			t.Fatalf("%d connections, %d open, while the first waits for memory, want 1", dialCount, openCount)
		}

		device.changeNetwork()
		device.wait(t, "the end of the connection of the network before", time.Second, func() bool { return device.h1Front.openConnectCount() == 0 })
		lease.Yield()
		device.waitConnected(t, 1, time.Minute)
	})
}

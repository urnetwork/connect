package connect

import (
	"fmt"
	mathrand "math/rand/v2"
	"slices"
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
		for _, extender := range []string{"a working extender", "a working extender over tcp", "a silent extender", "no extender"} {
			for _, h3Blocked := range []bool{false, true} {
				options := leaseTestDeviceOptions{transportCount: count, noExtender: extender == "no extender"}
				if extender == "a working extender" || extender == "a working extender over tcp" {
					options.relayedCount = count
				}
				options.tcpExtender = extender == "a working extender over tcp"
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

// tcp works again, and the network cuts direct connections 5 s after they are made:
// the first one, as when the platform restarts, or every one for two minutes. Then
// tcp works for good, and nothing tells the phone. A cut stops the moves off the
// extender, and the stop ends by itself, so every transport is connected in the end.
// It used to last until the network changed: with a working extender for 4 of 9
// transports the 5 others had no connection for hours.
func TestEveryTransportConnectsAfterDirectConnectionsWereCut(t *testing.T) {
	for _, cut := range []struct {
		what     string
		duration time.Duration
		// until every transport is connected, from the last cut on
		want time.Duration
	}{
		{what: "the first one", want: 2 * time.Minute},
		{what: "every one for two minutes", duration: 2 * time.Minute, want: 5 * time.Minute},
	} {
		runEachTestExtenderMoveNetwork(t, func(t *testing.T, what string, device *leaseTestDevice) {
			proofCount := func() uint64 {
				device.budget.root.mutex.Lock()
				defer device.budget.root.mutex.Unlock()
				return device.budget.directProofCount
			}
			startCount := proofCount()
			device.directLifeNanos.Store(int64(5 * time.Second))
			device.tcpWorks.Store(true)
			if 0 < cut.duration {
				time.Sleep(cut.duration)
			} else {
				device.wait(t, what+": a direct connection proves tcp", 2*time.Minute, func() bool { return startCount < proofCount() })
			}
			device.directLifeNanos.Store(0)
			device.checkAllConnect(t, what+", and "+cut.what+" was cut", cut.want)
		})
	}
}

// The user wants extenders alone, which connect 4 of the transports, and then turns
// that off again. tcp works, and every transport is connected within seconds: those
// that wait dial without an extender at once, and those that an extender carries
// leave it. They used to wait on for their extenders' memory, since nothing told them,
// and had no connection for as long as the others kept theirs.
func TestEveryTransportConnectsOnceExtendersAreNotAllThatItMayUse(t *testing.T) {
	for _, h3Blocked := range []bool{true, false} {
		for _, count := range []int{9, 12} {
			options := leaseTestDeviceOptions{transportCount: count, relayedCount: count}
			if count == 9 {
				options.withheldCount = 2
			}
			setAlwaysUseExtenders := func(device *leaseTestDevice, alwaysUseExtenders bool) {
				for _, strategy := range device.strategies {
					strategy.SetAlwaysUseExtenders(alwaysUseExtenders)
				}
			}
			options.start = func(device *leaseTestDevice) {
				device.h3Blocked.Store(h3Blocked)
				device.extenderWorks.Store(true)
				device.tcpWorks.Store(true)
				device.directDialNanos.Store(int64(500 * time.Millisecond))
				setAlwaysUseExtenders(device, true)
			}
			runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
				time.Sleep(10 * time.Minute)
				if connectedCount, _ := device.connections(); connectedCount == 0 || connectedCount == count {
					t.Fatalf("extenders connect %d of %d transports, want some: %+v", connectedCount, count, device.budget.Stats())
				}
				setAlwaysUseExtenders(device, false)
				device.checkAllConnect(t, fmt.Sprintf("%d transports, h3 blocked: %t", count, h3Blocked), 40*time.Second)

				// and extenders alone again: none keeps a direct connection or
				// makes another, and the extender connects as many as before
				time.Sleep(time.Minute)
				setAlwaysUseExtenders(device, true)
				dialCount := device.tcpDialCount.Load()
				time.Sleep(10 * time.Minute)
				if extendedCount := device.extenderCarrierCount(); device.tcpDialCount.Load() != dialCount || extendedCount != 4 || device.h1Count() != 4 {
					t.Errorf("%d transports, h3 blocked: %t, extenders alone: %d direct dials, %d connected, %d of them by the extender, want 4", count, h3Blocked, device.tcpDialCount.Load()-dialCount, device.h1Count(), extendedCount)
				}
			})
		}
	}
}

// Every second transport has an extender over tcp, and the others one over quic, whose
// carrier takes four times the memory. Extenders of both kinds carry transports when tcp
// works again on the same network, and every transport connects as with one kind. None
// leaves its extender while one with a larger carrier could: that one alone may be
// enough. A transport that connected directly has no carrier any more, also not of a
// dial through its extender that was slower, or the others would wait for it to leave.
func TestEveryTransportConnectsBesideExtendersOfBothKinds(t *testing.T) {
	for _, count := range []int{9, 12} {
		for _, h3Blocked := range []bool{true, false} {
			options := leaseTestDeviceOptions{transportCount: count, relayedCount: count, mixedExtenders: true}
			if count == 9 {
				options.withheldCount = 2
			}
			runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
				what := fmt.Sprintf("%d transports, h3 blocked %t", count, h3Blocked)
				device.h3Blocked.Store(h3Blocked)
				device.extenderWorks.Store(true)
				device.directDialNanos.Store(int64(500 * time.Millisecond))
				time.Sleep(5 * time.Minute)
				// per transport, the memory of its extender's carrier, and whether it may leave
				carriers := func() (byteCounts []ByteCount, canMoves []bool) {
					device.budget.root.mutex.Lock()
					defer device.budget.root.mutex.Unlock()
					for i, transport := range device.transports {
						claim := transport.h1BudgetReservation
						if claim.connected && claim.move.provable && 0 < claim.carrierUsedByteCount {
							t.Errorf("%s: transport %d is connected directly, and has an extender's carrier of %d", what, i, claim.carrierUsedByteCount)
						}
						byteCounts, canMoves = append(byteCounts, claim.carrierUsedByteCount), append(canMoves, claim.canMoveLocked())
					}
					return
				}
				byteCounts, canMoves := carriers()
				largest := slices.Max(byteCounts)
				if !slices.ContainsFunc(byteCounts, func(byteCount ByteCount) bool { return 0 < byteCount && byteCount < largest }) {
					t.Fatalf("%s: the extenders of one kind carry none: %v", what, byteCounts)
				}
				device.tcpWorks.Store(true)
				for range 90 * time.Second / (100 * time.Millisecond) {
					time.Sleep(100 * time.Millisecond)
					lastByteCounts, lastCanMoves := byteCounts, canMoves
					byteCounts, canMoves = carriers()
					for i, lastByteCount := range lastByteCounts {
						if !lastCanMoves[i] || 0 < byteCounts[i] {
							continue
						}
						for j, other := range byteCounts {
							if lastCanMoves[j] && lastByteCount < other {
								t.Errorf("%s: transport %d left a carrier of %d, and transport %d has one of %d", what, i, lastByteCount, j, other)
							}
						}
					}
				}
				device.checkAllConnect(t, what+", tcp works again", time.Second)
			})
		}
	}
}

// What became of the last transport before the phone was quiet.
type lastTransportStart int

const (
	// it never started
	lastTransportIsNew lastTransportStart = iota
	// it was held when it had its first h1 claim, and keeps that
	lastTransportHasClaim
	// it was held while it waited for its claim
	lastTransportWaited
)

// tcp works, all transports but one are connected, some of them through their
// extenders, and nothing happens on the phone for hours. Then the last one may connect
// too.
func runLastTransportOnAQuietPhone(t *testing.T, start lastTransportStart, phones ...leaseTestDeviceOptions) {
	for _, options := range phones {
		if start == lastTransportIsNew {
			options.heldCount = 1
		}
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			what := fmt.Sprintf("%d transports, extender over tcp: %t", options.transportCount, options.tcpExtender)
			last := device.transports[options.transportCount-1]
			if start == lastTransportHasClaim {
				last.SetEnabled(false)
			}
			device.h3Blocked.Store(true)
			device.extenderWorks.Store(true)
			device.directDialNanos.Store(int64(500 * time.Millisecond))
			time.Sleep(5 * time.Minute)
			if start == lastTransportWaited {
				waitingIndex := -1
				device.wait(t, what+": one waits", 5*time.Minute, func() bool {
					waitingIndex = slices.IndexFunc(device.transports, func(transport *PlatformTransport) bool {
						return !transport.h1BudgetReservation.IsAcquired()
					})
					return 0 <= waitingIndex
				})
				last = device.transports[waitingIndex]
				last.SetEnabled(false)
			}
			device.tcpWorks.Store(true)
			time.Sleep(6 * time.Hour)
			connectedCount, _ := device.connections()
			stats := device.budget.Stats()
			if connectedCount != options.transportCount-1 || last.h1BudgetReservation.IsAcquired() != (start == lastTransportHasClaim) {
				t.Fatalf("%s: %d are connected, want all but one, and that one has its h1 claim or not as when it was held: %+v", what, connectedCount, stats)
			}
			if start != lastTransportHasClaim && last.settings.H1MemoryReservationByteCount() <= stats.TotalByteCount-stats.WithheldByteCount-stats.UsedByteCount {
				t.Fatalf("%s: there is memory for it as it is: %+v", what, stats)
			}
			last.SetEnabled(true)
			device.checkAllConnect(t, what, 30*time.Second)
		})
	}
}

// A new transport has the memory when others leave their extenders. They do, within the
// seconds that their direct connections take to prove tcp. They used to be asleep, and
// it had no connection until something else woke them.
func TestANewTransportConnectsOnAQuietPhone(t *testing.T) {
	runLastTransportOnAQuietPhone(t, lastTransportIsNew,
		leaseTestDeviceOptions{transportCount: 12, relayedCount: 12},
		leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, tcpExtender: true},
		leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2, tcpExtender: true},
	)
}

// The same for one that was held while it waited, and begins to wait again.
func TestATransportThatWasHeldWhileItWaitedConnectsOnAQuietPhone(t *testing.T) {
	runLastTransportOnAQuietPhone(t, lastTransportWaited,
		leaseTestDeviceOptions{transportCount: 12, relayedCount: 12},
		leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, tcpExtender: true},
		leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2, tcpExtender: true},
	)
}

// Before it the phone has as many transports as its extenders have room for, and all
// connected while tcp did not work. None is connected without an extender, and none
// waits, so nobody has seen that tcp works by now, and the new one cannot look for it.
// One that an extender carries does. The new one used to have no connection for as long
// as the others had theirs.
//
// What the others leave is less than a claim of 644,152 bytes. The phone has 8,388,608 less
// the withheld claims, and a transport that an extender carries has 1,741,880 over quic and
// 906,296 over tcp.
func TestANewTransportConnectsBesideThoseThatExtendersCarry(t *testing.T) {
	runLastTransportOnAQuietPhone(t, lastTransportIsNew,
		leaseTestDeviceOptions{transportCount: 5, relayedCount: 5, withheldCount: 2},
		leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 1, tcpExtender: true},
		leaseTestDeviceOptions{transportCount: 10, relayedCount: 10, tcpExtender: true},
	)
}

// The same phone, and the user has allowed no connection without an extender. Then the
// user allows them. The new transport cannot hear that, and nothing else changes on the
// phone. Those that the extenders carry hear it, and one looks for tcp and leaves.
func TestTheOthersHearForANewTransportThatItMayDialDirect(t *testing.T) {
	for _, options := range []leaseTestDeviceOptions{
		{transportCount: 5, relayedCount: 5, withheldCount: 2, heldCount: 1},
		{transportCount: 8, relayedCount: 8, withheldCount: 2, heldCount: 1, tcpExtender: true},
	} {
		allow := func(device *leaseTestDevice, allowed bool) {
			for _, strategy := range device.strategies {
				strategy.SetAlwaysUseExtenders(!allowed)
			}
		}
		options.start = func(device *leaseTestDevice) {
			device.h3Blocked.Store(true)
			device.extenderWorks.Store(true)
			device.tcpWorks.Store(true)
			allow(device, false)
		}
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			what := fmt.Sprintf("extender over tcp: %t", options.tcpExtender)
			device.wait(t, what+": the extenders carry all but the new one", 5*time.Minute, func() bool {
				return device.extenderCarrierCount() == options.transportCount-1
			})
			device.transports[options.transportCount-1].SetEnabled(true)
			time.Sleep(time.Hour)
			if count, dialCount := device.h1Count(), device.tcpDialCount.Load(); count != options.transportCount-1 || 0 < dialCount {
				t.Fatalf("%s: with extenders alone %d are connected, want all but one, and %d dials went without one", what, count, dialCount)
			}
			allow(device, true)
			device.checkAllConnect(t, what+", every connection is allowed", 30*time.Second)
		})
	}
}

// The same phone on a network on which tcp does not work. The others look for it, with
// growing pauses, and keep their connections. Once tcp works the new one connects after
// the longest pause at most.
func TestTransportsLookForTcpForANewOneWithPauses(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 5, relayedCount: 5, withheldCount: 2, heldCount: 1}, func(t *testing.T, device *leaseTestDevice) {
		last := device.transports[4]
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		device.wait(t, "the extender carries four transports", 5*time.Minute, func() bool {
			return device.extenderCarrierCount() == 4
		})
		time.Sleep(time.Minute)
		_, startCounts := device.connections()
		dialCount := device.tcpDialCount.Load()
		last.SetEnabled(true)
		time.Sleep(time.Hour)
		most := int64(0)
		for elapsed, delay := time.Duration(0), last.settings.ReconnectTimeout; elapsed < time.Hour; delay = min(2*delay, last.settings.H1CarrierRetryMaxDelay) {
			most, elapsed = most+1, elapsed+delay
		}
		if count := device.tcpDialCount.Load() - dialCount; count == 0 || most < count {
			t.Errorf("the phone looked for tcp %d times in an hour, want 1 to %d", count, most)
		}
		if connectedCount, lostCounts := device.connections(); connectedCount != 4 || !slices.Equal(lostCounts, startCounts) {
			t.Errorf("%d transports are connected, want 4, and lost connections %v, before %v", connectedCount, lostCounts, startCounts)
		}
		device.tcpWorks.Store(true)
		device.checkAllConnect(t, "tcp works", last.settings.H1CarrierRetryMaxDelay+30*time.Second)
	})
}

// A transport that is held has its h1 claim. The others used to wait for that one to
// show whether tcp works, which it does not for as long as it is held, and those
// without memory had no connection.
func TestATransportThatIsHeldKeepsNobodyFromConnecting(t *testing.T) {
	runLastTransportOnAQuietPhone(t, lastTransportHasClaim,
		leaseTestDeviceOptions{transportCount: 12, relayedCount: 12},
		leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, tcpExtender: true},
		leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2, tcpExtender: true},
	)
}

// How often the budget wakes those that watch it within the duration. When they wake
// each other without end the duration does not pass.
func (self *leaseTestDevice) wakes(t *testing.T, duration time.Duration) (wakeCount int) {
	t.Helper()
	for end := time.After(duration); ; wakeCount += 1 {
		if 10000 < wakeCount {
			t.Fatalf("the phone is woken without end: %+v", self.budget.Stats())
		}
		select {
		case <-self.budget.CapacityNotify():
		case <-end:
			return
		}
	}
}

// Extenders carry transports that may use nothing else, others are connected without
// one, and the rest waits: nobody can make room for them. tcp is proven, so one that
// begins to wait wakes the others. Those that wait are not admitted then either, and do
// not wake each other in turn. The phone sleeps for the hour, and one more that begins
// to wait wakes it a few times and no more: each wake costs it battery.
//
// Those that are connected leave less than a claim of 644,152 bytes: 2 without an extender
// and 4 with one over quic, at 1,741,880, or 3 without and 7 with one over tcp, at 906,296,
// of 8,388,608.
func TestAFullPhoneOnWhichTransportsWaitSleeps(t *testing.T) {
	for _, tcpExtender := range []bool{false, true} {
		directCount := map[bool]int{false: 2, true: 3}[tcpExtender]
		options := leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, extenderOnlyCount: 11 - directCount, heldCount: 1, tcpExtender: tcpExtender}
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			waits := func() (waitingCount int, proven bool) {
				device.budget.root.mutex.Lock()
				defer device.budget.root.mutex.Unlock()
				for claim := range device.budget.reservations {
					if claim.class == platformTransportBudgetH1 && claim.waiting {
						waitingCount += 1
					}
				}
				return waitingCount, device.budget.isDirectProvenLocked()
			}
			device.h3Blocked.Store(true)
			device.tcpWorks.Store(true)
			// before the extenders have room for no more than their own
			device.wait(t, "those that may dial without an extender connect", time.Minute, func() bool {
				return device.h1Count() == directCount
			})
			device.extenderWorks.Store(true)
			device.wakes(t, 20*time.Minute)
			waitingCount, proven := waits()
			if waitingCount == 0 || !proven {
				t.Fatalf("extender over tcp %t: %d transports wait, and tcp is proven %t: %+v", tcpExtender, waitingCount, proven, device.budget.Stats())
			}
			quietWakeCount := device.wakes(t, time.Hour)
			go device.transports[options.transportCount-1].SetEnabled(true)
			wakeCount := device.wakes(t, time.Hour)
			lastWaitingCount, _ := waits()
			t.Logf("extender over tcp %t: %d transports wait, and the phone is woken %d times in an hour, and %d times in the next one, with %d that wait", tcpExtender, waitingCount, quietWakeCount, wakeCount, lastWaitingCount)
			if lastWaitingCount != waitingCount+1 {
				t.Errorf("extender over tcp %t: %d transports wait after one more may connect, want %d: %+v", tcpExtender, lastWaitingCount, waitingCount+1, device.budget.Stats())
			}
			if 0 < quietWakeCount || 5 < wakeCount {
				t.Errorf("extender over tcp %t: a phone on which nobody can connect is woken %d times in an hour, want none, and %d times when one more begins to wait, want at most 5", tcpExtender, quietWakeCount, wakeCount)
			}
		})
	}
}

// How many stops of the moves begin within the duration, when each begins as soon as
// the last one is over.
func maxMoveStopCount(settings *PlatformTransportSettings, duration time.Duration) (count int) {
	for delay := settings.H1MoveStopTimeout; 0 < duration; delay = min(2*delay, settings.H1MoveStopMaxTimeout) {
		count += 1
		duration -= delay
	}
	return
}

// The network lets a direct connection open and cuts it 5 s later, for an hour, and
// the extender works. Of 12 transports some dial without an extender, and of 9 none
// has the memory for that, and a connection that carries nothing shows the same. One
// transport leaves its extender for a direct connection, loses that, and is back
// with the extender. A second one may follow before the first cut is seen: the
// connection that carried nothing ends as soon as a transport's own shows that tcp
// works, before the network cuts it. Then no other follows until a stop ends, and
// the stops grow, so this happens a few times in the hour. As many are connected
// through the extender as before. On the next network tcp works, and every transport
// connects.
func TestADirectConnectionThatIsCutStopsTheMovesOffTheExtender(t *testing.T) {
	runTestDirectConnectionThatIsCut(t, leaseTestDeviceOptions{transportCount: 12, relayedCount: 12}, 5*time.Second)
	runTestDirectConnectionThatIsCut(t, leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2}, 5*time.Second)
}

// The same with an extender over tcp and direct connections of 12 s. The memory of one
// carrier admits no other transport, so several leave before anyone gains, and before
// the first cut is seen. The memory for all of them to return is kept.
func TestDirectConnectionsThatAreCutStopTheMovesOffAnExtenderOverTcp(t *testing.T) {
	runTestDirectConnectionThatIsCut(t, leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, tcpExtender: true}, 12*time.Second)
}

func runTestDirectConnectionThatIsCut(t *testing.T, options leaseTestDeviceOptions, lifeDuration time.Duration) {
	runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		dialDuration := 500 * time.Millisecond
		device.directDialNanos.Store(int64(dialDuration))
		time.Sleep(3 * time.Minute)
		extendedCount := device.extenderCarrierCount()
		if extendedCount < 4 || !options.tcpExtender && extendedCount != 4 {
			t.Fatalf("an extender carries %d transports, want 4, or more over tcp: %+v", extendedCount, device.budget.Stats())
		}

		device.directLifeNanos.Store(int64(lifeDuration))
		device.tcpWorks.Store(true)
		extended := make([]bool, len(device.transports))
		leftTimes := []time.Duration{}
		for second := range 3600 {
			time.Sleep(time.Second)
			for i := range device.transports {
				before := extended[i]
				extended[i] = device.hasExtenderCarrier(i)
				if before && !extended[i] {
					leftTimes = append(leftTimes, time.Duration(second)*time.Second)
				}
			}
		}
		if len(leftTimes) == 0 {
			t.Errorf("%d transports: none left the extender in an hour", options.transportCount)
		}
		settings := device.transports[0].settings
		stopDelay := settings.H1MoveStopTimeout
		// before the first cut is seen each follows the last one once that has proven tcp
		firstCount := 1 + int(lifeDuration/(settings.H1DirectProofTimeout+dialDuration))
		for i := 1; i < len(leftTimes); i++ {
			// each was noted up to a second late
			delay := leftTimes[i] - leftTimes[i-1] + time.Second
			if i < firstCount && leftTimes[i]-leftTimes[0] <= lifeDuration+time.Second {
				continue
			}
			if delay < stopDelay {
				t.Errorf("%d transports: one left the extender %s after the last one, want a stop of %s between them: %v", options.transportCount, delay, stopDelay, leftTimes)
			}
			stopDelay = min(2*stopDelay, settings.H1MoveStopMaxTimeout)
		}
		if count := device.extenderCarrierCount(); count != extendedCount {
			t.Errorf("an extender carries %d transports, and carried %d: %+v", count, extendedCount, device.budget.Stats())
		}

		device.directLifeNanos.Store(0)
		device.changeNetwork()
		device.checkAllConnect(t, "tcp works on the next network", 20*time.Second)
	})
}

// The network cuts direct connections a while after they are made. Until the first cut
// is seen each new one shows that tcp works, and several transports leave their
// extender, one after the other. All of them return to it. Only the one for which the
// memory came free last used to, and the phone had fewer connections for as long as it
// was on the network. Connections of 40 s last with the default H1MoveTrialTimeout, and
// nobody has to return then. A longer one is set there, and more transports leave before
// the first cut than with the others.
func TestTransportsReturnToTheirExtenderWhenSeveralHaveLeftIt(t *testing.T) {
	for _, options := range []leaseTestDeviceOptions{
		{transportCount: 12, relayedCount: 12},
		{transportCount: 9, relayedCount: 9, withheldCount: 2},
		{transportCount: 12, relayedCount: 12, tcpExtender: true},
		{transportCount: 9, relayedCount: 9, withheldCount: 2, tcpExtender: true},
	} {
		for _, lifeDuration := range []time.Duration{8 * time.Second, 12 * time.Second, 20 * time.Second, 40 * time.Second} {
			if 30*time.Second <= lifeDuration {
				options.moveTrialTimeout = time.Minute
			}
			runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
				what := fmt.Sprintf("%d transports, extender over tcp: %t, direct connections of %s: ", options.transportCount, options.tcpExtender, lifeDuration)
				device.h3Blocked.Store(true)
				device.extenderWorks.Store(true)
				device.directDialNanos.Store(int64(500 * time.Millisecond))
				time.Sleep(3 * time.Minute)
				extendedCount := device.extenderCarrierCount()
				device.directLifeNanos.Store(int64(lifeDuration))
				device.tcpWorks.Store(true)
				device.wait(t, what+"several transports leave the extender", 2*time.Minute, func() bool {
					return device.extenderCarrierCount() <= extendedCount-2
				})
				device.wait(t, what+"the first cut", lifeDuration, func() bool {
					return device.transports[0].h1BudgetReservation.areMovesStopped()
				})
				device.wait(t, what+"the extender carries as many as before", 2*time.Minute, func() bool {
					return device.extenderCarrierCount() == extendedCount
				})
			})
		}
	}
}

// The network cuts every direct connection after 20 to 50 s, for an hour. That is more
// than the extender has room for: about as many transports are connected as where
// nothing is cut, and not only those that the extender carries. A direct connection had
// to last for a minute before the next transport left, and it never did.
func TestDirectConnectionsOfHalfAMinuteConnectMoreThanTheExtender(t *testing.T) {
	for _, tcpExtender := range []bool{false, true} {
		for _, options := range []leaseTestDeviceOptions{
			{transportCount: 12, relayedCount: 12, tcpExtender: tcpExtender},
			{transportCount: 9, relayedCount: 9, withheldCount: 2, tcpExtender: tcpExtender},
		} {
			runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
				device.h3Blocked.Store(true)
				device.extenderWorks.Store(true)
				device.directDialNanos.Store(int64(500 * time.Millisecond))
				time.Sleep(5 * time.Minute)
				device.tcpWorks.Store(true)
				random := mathrand.New(mathrand.NewPCG(1, 1))
				sum := 0
				for range 3600 {
					device.directLifeNanos.Store(int64(20*time.Second) + random.Int64N(int64(30*time.Second)))
					time.Sleep(time.Second)
					connectedCount, _ := device.connections()
					sum += connectedCount
				}
				// 10 of 12 and 8 of 9
				if wantCount := options.transportCount * 8 / 9; sum < wantCount*3600 {
					t.Errorf("%.2f of %d transports are connected in the mean of an hour, extender over tcp: %t, want %d: %+v",
						float64(sum)/3600, options.transportCount, tcpExtender, wantCount, device.budget.Stats())
				}
			})
		}
	}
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
// back with the extender in the room it kept. No other follows until the stop of the
// moves ends, a few times in half an hour.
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
		lostCount := func() (count int) {
			_, lostCounts := device.connections()
			for i := range lostCounts {
				count += lostCounts[i] - startCounts[i]
			}
			return
		}
		// before that connection has lasted
		time.Sleep(device.transports[0].settings.H1MoveTrialTimeout - 10*time.Second)
		if count := device.extenderCarrierCount(); lostCount() != 1 || count != extendedCount {
			t.Errorf("%d connections ended, want 1, and an extender carries %d transports, want %d: %+v", lostCount(), count, extendedCount, device.budget.Stats())
		}
		time.Sleep(30 * time.Minute)
		// and the stop that ended when a direct connection had lasted
		if count, most := lostCount(), 1+maxMoveStopCount(device.transports[0].settings, 32*time.Minute); most < count {
			t.Errorf("half an hour later %d connections have ended, want at most %d: %+v", count, most, device.budget.Stats())
		}
		device.wait(t, "the extender carries as many as before", 10*time.Second, func() bool {
			return device.extenderCarrierCount() == extendedCount
		})
	})
}

// The phone of a network on which tcp worked for a while: an extender carries 3 of 9
// transports, 2 left it or never had it and are connected without one, and the others
// wait for memory.
func runOldDirectConnectionsDevice(t *testing.T, test func(t *testing.T, device *leaseTestDevice, lostCount func() int)) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		time.Sleep(3 * time.Minute)
		device.tcpWorks.Store(true)
		device.wait(t, "two direct connections", 2*time.Minute, func() bool {
			return device.extenderCarrierCount() == 3 && device.h1Count() == 5
		})
		_, startCounts := device.connections()
		test(t, device, func() (count int) {
			_, lostCounts := device.connections()
			for i := range lostCounts {
				count += lostCounts[i] - startCounts[i]
			}
			return
		})
	})
}

// The network lets the direct connections live that it has, and blocks new ones. A
// transport leaves its extender for one that waits, finds no direct connection and is
// back. What the old connections proved counts no more then, so for the rest of the
// hour nobody leaves an extender. They used to go on leaving, each time the stop of the
// moves was over, for as long as the old connections lived. Then tcp works again, and
// nothing tells the phone. The transports that the extender carries look for that, and
// every one is connected within minutes. It used to be seen only when a stop was over,
// and those had grown to 10 minutes.
func TestTransportsStayWithTheirExtendersWhileOnlyOldDirectConnectionsLive(t *testing.T) {
	runOldDirectConnectionsDevice(t, func(t *testing.T, device *leaseTestDevice, lostCount func() int) {
		device.tcpWorks.Store(false)
		time.Sleep(time.Hour)
		if count := lostCount(); 1 < count {
			t.Errorf("%d connections ended in an hour, want at most 1: %+v", count, device.budget.Stats())
		}
		if count := device.h1Count(); count != 5 {
			t.Errorf("%d transports are connected after an hour, want 5: %+v", count, device.budget.Stats())
		}
		device.tcpWorks.Store(true)
		device.checkAllConnect(t, "tcp works again", 3*time.Minute)
	})
}

// The network lets a direct connection open, and h1 gets no answer on it. A connection
// that carries nothing proves tcp there each time, and each transport that leaves its
// extender by such a proof finds no direct connection. The stops of the moves grow all
// the same, so that happens a few times in an hour, with old direct connections and
// without. Then h1 gets its answers again, and every transport connects.
func TestTransportsRarelyLeaveTheirExtendersForConnectionsWithoutAnAnswer(t *testing.T) {
	check := func(t *testing.T, what string, device *leaseTestDevice, lostCount func() int) {
		time.Sleep(time.Hour)
		most := 1 + maxMoveStopCount(device.transports[0].settings, time.Hour)
		if count := lostCount(); count < 2 || most < count {
			t.Errorf("%s: %d connections ended in an hour, want 2 to %d: %+v", what, count, most, device.budget.Stats())
		}
		device.directUnanswered.Store(false)
		device.checkAllConnect(t, what+": h1 gets its answers again", device.transports[0].settings.H1MoveStopMaxTimeout+2*time.Minute)
	}
	runOldDirectConnectionsDevice(t, func(t *testing.T, device *leaseTestDevice, lostCount func() int) {
		device.directUnanswered.Store(true)
		check(t, "with old direct connections", device, lostCount)
	})
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		time.Sleep(3 * time.Minute)
		_, startCounts := device.connections()
		device.directUnanswered.Store(true)
		device.tcpWorks.Store(true)
		check(t, "without a direct connection", device, func() (count int) {
			_, lostCounts := device.connections()
			for i := range lostCounts {
				count += lostCounts[i] - startCounts[i]
			}
			return
		})
	})
}

// How many transports are connected within the duration, looked at every second: the
// fewest, and the seconds for which each of wantCount was not.
func (self *leaseTestDevice) connectedDuring(duration time.Duration, wantCount int) (fewestCount int, missing time.Duration) {
	fewestCount = len(self.transports)
	for elapsed := time.Duration(0); elapsed < duration; elapsed += time.Second {
		time.Sleep(time.Second)
		connectedCount, _ := self.connections()
		fewestCount = min(fewestCount, connectedCount)
		missing += time.Duration(max(0, wantCount-connectedCount)) * time.Second
	}
	return
}

// tcp works, and the platform takes no more direct connections, only those through an
// extender: it answers that it had too many. A transport that leaves its extender is
// without a connection until it is back. They used to go on doing that without end, each
// as soon as the last one was back. The answer stops them as a dial that fails does, for a
// time that grows, so a few leave in an hour. One at a time is without a connection, and
// for no longer than the platform asks it to wait and its next dial takes.
//
// Beside extenders over quic two transports have the memory to dial without one, and
// connect before the limit. When their connections have lasted, that ends a stop. And one
// may leave its extender before the limit already. In its room another one goes on dialing,
// which shows when the limit ends, so none leaves for as long as it lasts.
func TestAMoveThatThePlatformRefusesForNowStopsTheMoves(t *testing.T) {
	for _, phone := range []struct {
		options                    leaseTestDeviceOptions
		extendedCount, directCount int
		retryAfter                 time.Duration
	}{
		{options: leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, tcpExtender: true}, extendedCount: 9},
		{options: leaseTestDeviceOptions{transportCount: 12, relayedCount: 12}, extendedCount: 4, directCount: 2},
		{options: leaseTestDeviceOptions{transportCount: 12, relayedCount: 12}, extendedCount: 4, directCount: 2, retryAfter: 45 * time.Second},
	} {
		runLeaseTestDevice(t, phone.options, func(t *testing.T, device *leaseTestDevice) {
			what := fmt.Sprintf("extender over tcp %t, wait of %s", phone.options.tcpExtender, phone.retryAfter)
			device.limitedFront.retryAfterSeconds.Store(int64(phone.retryAfter / time.Second))
			device.h3Blocked.Store(true)
			device.extenderWorks.Store(true)
			device.wait(t, what+": the extenders carry as many as they have room for", 5*time.Minute, func() bool {
				return device.extenderCarrierCount() == phone.extendedCount && device.h1Count() == phone.extendedCount
			})
			beforeCount := phone.extendedCount + phone.directCount
			device.tcpWorks.Store(true)
			device.wait(t, what+": those with the memory connect without an extender", 2*time.Minute, func() bool {
				return device.h1Count() == beforeCount
			})
			device.directRateLimited.Store(true)
			_, startCounts := device.connections()
			fewestCount, missing := device.connectedDuring(time.Hour, beforeCount)
			lostCount := 0
			_, lostCounts := device.connections()
			for i := range lostCounts {
				lostCount += lostCounts[i] - startCounts[i]
			}
			most := 1 + phone.directCount + maxMoveStopCount(device.transports[0].settings, time.Hour)
			t.Logf("%s: %d transports left their extenders in an hour, at most %d may, %d of %d were connected all the time, and one was not for %s", what, lostCount, most, fewestCount, beforeCount, missing)
			if lostCount == 0 && phone.directCount == 0 || most < lostCount || fewestCount < beforeCount-1 || time.Duration(most)*(phone.retryAfter+30*time.Second) < missing {
				t.Errorf("%s: %d connections ended in an hour, at most %d may, %d of %d were connected all the time, and one was not for %s: %+v", what, lostCount, most, fewestCount, beforeCount, missing, device.budget.Stats())
			}
			device.directRateLimited.Store(false)
			device.checkAllConnect(t, what+": the platform takes direct connections again", device.transports[0].settings.H1MoveStopMaxTimeout+2*time.Minute)
		})
	}
}

// The platform answered the direct dial of a transport that had left its extender that it
// had too many. Its next dial leaves the direct route out, though no stop of the moves is
// on any more: the same answer to that route would end the race of both, and the extender
// would not get to answer. Once the platform has taken a connection both race again.
func TestATransportGoesBackToItsExtenderAfterThePlatformsWait(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 1, relayedCount: 1}, func(t *testing.T, device *leaseTestDevice) {
		transport := device.transports[0]
		claim := transport.h1BudgetReservation
		goesBack := func() bool {
			return transport.startH1ExtenderDial(&h1CarrierWait{claim: claim, returns: true}).extenderOnly
		}
		if goesBack() {
			t.Error("the next dial leaves the direct route out, and nothing speaks against it")
		}
		claim.noteRateLimited()
		if !goesBack() {
			t.Error("the platform takes no direct connection for now, and the next dial races one with the extender's")
		}
		claim.setConnected(true)
		if goesBack() {
			t.Error("the platform took a connection, and the next dial leaves the direct route out")
		}
	})
}

// The platform takes no connection at all for an hour, through an extender or not, and
// answers that it has too many. As many are connected as the phone has memory for, and
// a new one begins to wait. One leaves its extender for that, since tcp works, and is
// not back before the limit ends. No other follows it, though the stops of the moves
// end several times in the hour. After the limit all are connected.
//
// tcp comes back with the limit, and extenders carry all but the new one. Or tcp has
// worked for a while before, and some are connected without an extender.
func TestALimitOfThePlatformCostsOneConnectionAtMost(t *testing.T) {
	for _, phone := range []struct {
		options     leaseTestDeviceOptions
		tcpDuration time.Duration
	}{
		{options: leaseTestDeviceOptions{transportCount: 5, relayedCount: 5, withheldCount: 2}},
		{options: leaseTestDeviceOptions{transportCount: 8, relayedCount: 8, withheldCount: 2, tcpExtender: true}},
		{options: leaseTestDeviceOptions{transportCount: 12, relayedCount: 12}, tcpDuration: 20 * time.Minute},
		{options: leaseTestDeviceOptions{transportCount: 12, relayedCount: 12, tcpExtender: true}, tcpDuration: 20 * time.Minute},
		{options: leaseTestDeviceOptions{transportCount: 9, relayedCount: 9, withheldCount: 2, tcpExtender: true}, tcpDuration: 20 * time.Minute},
	} {
		options, beforeCount := phone.options, phone.options.transportCount-1
		options.heldCount = 1
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			what := fmt.Sprintf("%d transports, extender over tcp %t", options.transportCount, options.tcpExtender)
			device.h3Blocked.Store(true)
			device.extenderWorks.Store(true)
			time.Sleep(5 * time.Minute)
			device.tcpWorks.Store(true)
			time.Sleep(phone.tcpDuration)
			device.h1Front.rateLimited.Store(true)
			if connectedCount, _ := device.connections(); connectedCount != beforeCount {
				t.Fatalf("%s: %d are connected before the limit, want %d: %+v", what, connectedCount, beforeCount, device.budget.Stats())
			}
			device.transports[beforeCount].SetEnabled(true)
			fewestCount, _ := device.connectedDuring(time.Hour, beforeCount)
			t.Logf("%s: %d of %d are connected all through an hour in which the platform takes no connection", what, fewestCount, beforeCount)
			if fewestCount < beforeCount-1 {
				t.Errorf("%s: %d were connected at one time, want one less than %d at least", what, fewestCount, beforeCount)
			}
			device.h1Front.rateLimited.Store(false)
			device.checkAllConnect(t, what+": the platform takes connections again", device.transports[0].settings.H1MoveStopMaxTimeout+2*time.Minute)
		})
	}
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

// Phones with every kind of transport at once: some extenders work and some are
// silent, some transports may use nothing else, with and without h3 and tcp. No
// transport without a connection waits for longer than 5 minutes for a dial through
// its extender while the budget can have the memory for one beside the connections,
// or for a dial without it while there can be the memory for that. Some waited for as
// long as the phone was on the network: those that others passed at every turn, and
// all of them behind one for which there could be no memory.
func TestEveryTransportComesToDial(t *testing.T) {
	const count, step = 12, 100 * time.Millisecond
	const blocked, dead = 1, 2
	for _, phone := range []struct {
		// the extenders that work, and the transports that may use nothing else
		works, extenderOnly int
		tcp, h3             int
	}{
		{tcp: blocked, h3: dead},
		{works: 3, tcp: blocked, h3: dead},
		{works: 3, extenderOnly: 11, tcp: blocked, h3: dead},
		{works: 12, extenderOnly: 6, tcp: blocked, h3: dead},
		{works: 3, tcp: blocked},
		{works: 12, extenderOnly: 6, tcp: blocked},
		{works: 3, extenderOnly: 2, h3: dead},
		{works: 12, extenderOnly: 3},
	} {
		options := leaseTestDeviceOptions{transportCount: count, relayedCount: phone.works, extenderOnlyCount: phone.extenderOnly, extenderOnlyLast: true}
		options.start = func(device *leaseTestDevice) {
			device.h3Blocked.Store(phone.h3 == dead)
			device.tcpWorks.Store(phone.tcp != blocked)
			device.extenderWorks.Store(0 < phone.works)
			device.directDialNanos.Store(int64(100 * time.Millisecond))
		}
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			extenderWaits, waits := [count]time.Duration{}, [count]time.Duration{}
			for range 8 * time.Minute / step {
				time.Sleep(step)
				device.budget.root.mutex.Lock()
				for i, transport := range device.transports {
					claim := transport.h1BudgetReservation
					connected := claim.connected || claim.isCarriedByH3Locked()
					if connected || 0 < claim.carrierUsedByteCount {
						extenderWaits[i] = 0
					} else if device.fitsBesideConnectionsLocked(claim, true) {
						extenderWaits[i] += step
					}
					if connected || claim.acquired || count-phone.extenderOnly <= i {
						waits[i] = 0
					} else if device.fitsBesideConnectionsLocked(claim, false) {
						waits[i] += step
					}
				}
				device.budget.root.mutex.Unlock()
				for i := range count {
					if 5*time.Minute < max(extenderWaits[i], waits[i]) {
						t.Fatalf("%+v: transport %d waits for a dial through its extender for %s, and for any for %s: %+v", phone, i, extenderWaits[i], waits[i], device.budget.Stats())
					}
				}
			}
		})
	}
}

// Whether the budget has the memory for the h1 claim beside the transports that are
// connected, with the carrier of an extender or without, and with the h1 claim that
// it keeps for one that h3 carries.
func (self *leaseTestDevice) fitsBesideConnectionsLocked(claim *platformTransportBudgetReservation, extender bool) bool {
	const extenderByteCount = ByteCount(1097728)
	byteCount, takeoverByteCount := claim.byteCount, ByteCount(0)
	if extender {
		byteCount += extenderByteCount
	}
	for _, transport := range self.transports {
		h1, h3 := transport.h1BudgetReservation, transport.h3BudgetReservation
		if h1.connected {
			byteCount += h1.byteCount + max(h1.carrierByteCount, h1.returnRoomLocked())
		} else if h1.isCarriedByH3Locked() {
			byteCount += h3.byteCount
			takeoverByteCount = max(takeoverByteCount, h1.byteCount)
		}
	}
	return byteCount+takeoverByteCount <= self.budget.admissionByteCountLocked()
}

// Extenders carry 4 of 12 transports, and 3 of the 4 may use nothing else. The
// phone moves to a network on which tcp works, and for ten minutes the memory of
// their carriers is what others wait for. They stay with the extender.
func TestATransportThatMayOnlyUseExtendersNeverLeavesThem(t *testing.T) {
	// no other has an extender that works, so that it is these 4 in every order of
	// the turns
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 12, relayedCount: 4, extenderOnlyCount: 3}, func(t *testing.T, device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.extenderWorks.Store(true)
		device.directDialNanos.Store(int64(500 * time.Millisecond))
		device.wait(t, "extenders carry the 4 transports", 10*time.Minute, func() bool {
			return device.extenderCarrierCount() == 4
		})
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

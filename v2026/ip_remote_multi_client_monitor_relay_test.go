package connect

// A merged monitor's listener runs one callback worker, its own: each window
// relays its changes to it on the window's dispatching goroutine (the
// 2026-12-16 idle goroutine inventory: three relay workers per listener, one
// per window, beside the listener's own).

import (
	"sync"
	"testing"
	"testing/synctest"
)

const monitorCallbackWorkerFrame = "github.com/urnetwork/connect/v2026.(*monitorEventCallbackWorker).run"

// The deliveries of a merged listener.
type mergedMonitorDeliveries struct {
	stateLock sync.Mutex
	events    []monitorCallbackEvent
}

func (self *mergedMonitorDeliveries) callback(windowExpandEvent *WindowExpandEvent, providerEvents map[Id]*ProviderEvent, reset bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, monitorCallbackEvent{
		windowExpandEvent: cloneWindowExpandEvent(windowExpandEvent),
		providerEvents:    providerEvents,
		reset:             reset,
	})
}

func (self *mergedMonitorDeliveries) take() []monitorCallbackEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	events := self.events
	self.events = nil
	return events
}

// Two normal windows and a limited window, merged as the multi client merges
// them.
func newMergedMonitorRelayFixture() (quality *RemoteUserNatMultiClientMonitor, speed *RemoteUserNatMultiClientMonitor, limited *RemoteUserNatMultiClientMonitor, merged *MergedMultiClientMonitor) {
	quality = NewRemoteUserNatMultiClientMonitorWithDefaults()
	speed = NewRemoteUserNatMultiClientMonitorWithDefaults()
	limited = NewRemoteUserNatMultiClientMonitorWithDefaults()
	merged = newMergedMultiClientMonitorWithAvailability(
		[]MultiClientMonitor{quality, speed},
		[]MultiClientMonitor{limited},
	)
	return
}

// A merged listener runs one worker, whichever window changes, and the
// windows' changes still reach it: a normal window's provider events with the
// merged expand event, a limited window's expand event alone. Unsubscribing
// ends the worker and the relays.
func TestMergedMonitorListenerRunsOneWorker(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		quality, speed, limited, merged := newMergedMonitorRelayFixture()
		deliveries := &mergedMonitorDeliveries{}
		unsub := merged.AddMonitorEventCallback(deliveries.callback)
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn(monitorCallbackWorkerFrame); count != 1 {
			t.Errorf("%d callback workers for one merged listener over three windows, want one: %v", count, idleBubbleGoroutineWaitFrames())
		}

		qualityId := NewId()
		quality.AddProviderEvent(qualityId, ProviderStateAdded, qualityId, nil, IpFamilyLegacy)
		speed.AddWindowExpandEvent(true, 2, false)
		synctest.Wait()
		events := deliveries.take()
		if len(events) == 0 {
			t.Fatal("the windows' changes reached the listener not at all")
		}
		last := events[len(events)-1]
		if last.windowExpandEvent == nil || last.windowExpandEvent.TargetSize != 2 || !last.windowExpandEvent.MinSatisfied {
			t.Fatalf("the last delivery's expand event %+v is not the merged one", last.windowExpandEvent)
		}
		seen := false
		for _, event := range events {
			if providerEvent := event.providerEvents[qualityId]; providerEvent != nil && providerEvent.State == ProviderStateAdded {
				seen = true
			}
		}
		if !seen {
			t.Fatal("the quality window's provider event was not delivered")
		}

		limitedId := NewId()
		limited.AddProviderEvent(limitedId, ProviderStateAdded, limitedId, nil, IpFamilyLegacy)
		limited.AddWindowExpandEventWithAvailability(true, 1, true, true)
		synctest.Wait()
		events = deliveries.take()
		if len(events) == 0 {
			t.Fatal("the limited window's change reached the listener not at all")
		}
		for _, event := range events {
			if _, ok := event.providerEvents[limitedId]; ok {
				t.Fatal("a limited window's provider reached the listener")
			}
		}
		if last := events[len(events)-1]; last.windowExpandEvent == nil || !last.windowExpandEvent.Ipv6Available || !last.windowExpandEvent.UdpAvailable {
			t.Fatalf("the limited window's availability is not in the merged expand event: %+v", last.windowExpandEvent)
		}

		unsub()
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn(monitorCallbackWorkerFrame); count != 0 {
			t.Errorf("%d callback workers after unsubscribing, want none", count)
		}
		otherId := NewId()
		quality.AddProviderEvent(otherId, ProviderStateAdded, otherId, nil, IpFamilyLegacy)
		synctest.Wait()
		if events := deliveries.take(); len(events) != 0 {
			t.Fatalf("%d deliveries after unsubscribing, want none", len(events))
		}
	})
}

// A relay's panic stays with its delivery: the window that dispatched the
// change returns, and the listener keeps its later deliveries.
func TestMergedMonitorRelayPanicStaysWithItsDelivery(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		quality, _, _, merged := newMergedMonitorRelayFixture()
		panicId := NewId()
		merged.beforeDispatchForTest = func(providerEvents map[Id]*ProviderEvent) {
			if _, ok := providerEvents[panicId]; ok {
				panic("synthetic relay failure")
			}
		}
		deliveries := &mergedMonitorDeliveries{}
		unsub := merged.AddMonitorEventCallback(deliveries.callback)
		defer unsub()

		quality.AddProviderEvent(panicId, ProviderStateAdded, panicId, nil, IpFamilyLegacy)
		synctest.Wait()
		deliveries.take()
		laterId := NewId()
		quality.AddProviderEvent(laterId, ProviderStateAdded, laterId, nil, IpFamilyLegacy)
		synctest.Wait()
		seen := false
		for _, event := range deliveries.take() {
			if _, ok := event.providerEvents[laterId]; ok {
				seen = true
			}
		}
		if !seen {
			t.Fatal("a delivery after a relay's panic did not reach the listener")
		}
	})
}

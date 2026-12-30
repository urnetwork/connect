// What a route update shows to those who read the routes without a lock while
// it is under way: a send loop, and the selector's Read and Write.
package connect

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A transport that is asked for its type in the middle of each rebuild of the
// active routes and at no other time, which is where a test holds the rebuild
// or looks at what is published meanwhile.
type routeUpdateWaitTransport struct {
	Transport
	onRebuild func()
}

func (self *routeUpdateWaitTransport) TransportType() TransportType {
	self.onRebuild()
	return TransportTypeUnknown
}

// A send sequence with nothing to do stays parked while the routes to its
// destination are rebuilt, however long that takes, and looks at the new ones
// once they are published. Where one goroutine runs at a time, a loop that goes
// round until then would leave the rebuild no turn to finish.
func TestSendSequenceWaitsWhileRoutesAreRebuilt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mostPasses = 1000
		var rebuilding atomic.Bool
		var passCount atomic.Int64
		held, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		f := newSendIdleChurnFixture(t, func(settings *ClientSettings) {
			settings.SendBufferSettings.afterApplyAckSnapshotForTest = func(sendSequenceId) {
				// a loop that never parks would hold the bubble forever
				if count := passCount.Add(1); rebuilding.Load() && mostPasses <= count {
					releaseOnce()
				}
			}
		})
		f.requireAcked(f.sendOnDataLane("first"), "first", time.Second)
		// what the first message left to do is over, short of the idle timeout
		time.Sleep(5 * time.Second)
		synctest.Wait()

		hold := sync.OnceFunc(func() {
			passCount.Store(0)
			rebuilding.Store(true)
			close(held)
			<-release
			rebuilding.Store(false)
		})
		route := make(Route, 64)
		defer drainFlightGateRoute(route)
		updated := make(chan struct{})
		go func() {
			defer close(updated)
			f.sender.RouteManager().UpdateTransport(&routeUpdateWaitTransport{
				Transport: NewSendClientTransport(DestinationId(f.receiver.ClientId())),
				onRebuild: hold,
			}, []Route{route})
		}()
		<-held
		synctest.Wait()
		if count := passCount.Load(); count != 0 {
			t.Errorf("the send loop made %d passes while its routes were rebuilt, want 0", count)
		}
		passCount.Store(0)
		releaseOnce()
		<-updated
		synctest.Wait()
		if passCount.Load() == 0 {
			t.Error("the send loop did not look at the rebuilt routes")
		}
	})
}

// The notice of the published routes is open for as long as they are the
// published ones, so who waits on it and reads the routes again on a wake never
// meets the same routes twice. It closes with the update, and a route that is
// only marked closed wakes nobody.
func TestMultiRouteSelectorNotifiesOncePublished(t *testing.T) {
	selector := NewMultiRouteSelector(t.Context(), "", NewNoopLogger(), DestinationId(NewId()), false)
	defer selector.Close()
	closed := func(notify chan struct{}) bool {
		select {
		case <-notify:
			return true
		default:
			return false
		}
	}
	rebuildCount, closedCount := 0, 0
	transport := &routeUpdateWaitTransport{
		Transport: NewSendGatewayTransport(),
		onRebuild: func() {
			rebuildCount += 1
			if closed(selector.activeRoutesSnapshot.Load().notify) {
				closedCount += 1
			}
		},
	}
	route, sibling := make(Route, 1), make(Route, 1)
	for _, update := range []func(){
		func() { selector.updateTransport(transport, []Route{route}) },
		func() { selector.updateTransport(transport, []Route{route, sibling}) },
		func() { selector.updateTransport(transport, []Route{route}) },
	} {
		previous := selector.activeRoutesSnapshot.Load()
		update()
		if !closed(previous.notify) {
			t.Error("an update did not wake who waited on the previous routes")
		}
		if closed(selector.activeRoutesSnapshot.Load().notify) {
			t.Error("the notice of the published routes is closed after an update")
		}
	}
	if rebuildCount == 0 || closedCount != 0 {
		t.Errorf("the notice of the published routes was closed in %d of %d looks during a rebuild, want none", closedCount, rebuildCount)
	}

	previous := selector.activeRoutesSnapshot.Load()
	selector.setActive(route, false)
	if current := selector.activeRoutesSnapshot.Load(); current == previous || len(current.routes) != 0 || closed(previous.notify) {
		t.Error("marking a route closed did not publish the routes without a notice")
	}
	selector.updateTransport(transport, nil)
	if !closed(previous.notify) {
		t.Error("the update after a closed route did not wake who waited since before it")
	}
}

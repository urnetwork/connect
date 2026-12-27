// Memory bounds of a client's route state: the route manager's match states
// and the per-destination multi-route selectors (transfer_route_manager.go:
// MultiRouteSelector.updateActiveRoutesWithLock, readWithCarrier). A phone's
// carriers come and go with every network change and reconnect; what the
// client keeps for its routes must follow the live carriers, not their history.
package connect

import (
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Route state sizes of one client, read under the route manager's locks.
type memoryBoundRouteState struct {
	writerTransports, writerProperties, writerMatched, writerDestinations, writerAliases int
	readerTransports, readerProperties, readerMatched, readerDestinations                int
	pendingWriterSnapshots                                                               int
	selectorTransports, selectorRoutes, selectorRetired                                  int
}

func memoryBoundRouteStateOf(client *Client) memoryBoundRouteState {
	manager := client.RouteManager()
	var state memoryBoundRouteState
	var selectors []*MultiRouteSelector
	func() {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		writer, reader := manager.writerMatchState, manager.readerMatchState
		state.writerTransports = len(writer.transportRoutes)
		state.writerProperties = len(writer.transportProperties)
		state.writerMatched = len(writer.transportMatchedDestinations)
		state.writerDestinations = len(writer.destinationMultiRouteSelectors)
		state.writerAliases = len(writer.destinationAliases)
		state.readerTransports = len(reader.transportRoutes)
		state.readerProperties = len(reader.transportProperties)
		state.readerMatched = len(reader.transportMatchedDestinations)
		state.readerDestinations = len(reader.destinationMultiRouteSelectors)
		state.pendingWriterSnapshots = len(manager.pendingWriterSnapshots)
		for _, matchState := range []*MatchState{writer, reader} {
			for _, destinationSelectors := range matchState.destinationMultiRouteSelectors {
				for selector := range destinationSelectors {
					selectors = append(selectors, selector)
				}
			}
		}
	}()
	// One selector lock at a time, after the manager's lock is released.
	for _, selector := range selectors {
		selector.mutex.Lock()
		state.selectorTransports += len(selector.transportRoutes)
		state.selectorRoutes += max(len(selector.routeStats), len(selector.routeActive), len(selector.routeWeight))
		state.selectorRetired += len(selector.retiredWriterSnapshots)
		selector.mutex.Unlock()
	}
	return state
}

// A client talking to 4 live destinations has its send carrier replaced 16
// times, or 512 times, sending to every destination after each replacement.
// Its match states, writer snapshots and selectors keep entries for the one
// live carrier and the 4 destinations only, and the same number after 512
// replacements as after 16.
func TestMemoryBoundTransferRouteStateWithCarrierChurn(t *testing.T) {
	assertMessagePoolOwnership(t)
	const destinationCount = 4
	states := map[int]memoryBoundRouteState{}
	for _, churnCount := range []int{16, 512} {
		synctest.Test(t, func(t *testing.T) {
			// Every replaced carrier's route is returned once the client has
			// closed (this cleanup runs after the fixture's), so a write that
			// lands after its carrier was replaced is still returned.
			var routes []Route
			drain := func(route Route) {
				for len(route) != 0 {
					MessagePoolReturn(<-route)
				}
			}
			t.Cleanup(func() {
				for _, route := range routes {
					drain(route)
				}
			})
			fixture := newMemoryBoundSendFixture(t, nil)
			// the fixture's own send carrier is the first to be replaced
			var transport Transport
			var route Route
			func() {
				manager := fixture.client.RouteManager()
				manager.mutex.Lock()
				defer manager.mutex.Unlock()
				for candidate, routes := range manager.writerMatchState.transportRoutes {
					transport, route = candidate, routes[0]
				}
			}()
			destinations := make([]Id, destinationCount)
			for index := range destinations {
				destinations[index] = NewId()
				fixture.client.ContractManager().AddNoContractPeer(destinations[index])
			}
			sendAll := func(route Route) {
				for _, destination := range destinations {
					frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "memory bound"})
					if ok, err := fixture.client.SendWithTimeoutDetailed(frame, destination, func(error) {}, 0, NoAck()); !ok {
						MessagePoolReturn(frame.MessageBytes)
						t.Fatalf("send refused: %v", err)
					}
				}
				synctest.Wait()
				drain(route)
			}
			sendAll(route)
			for range churnCount {
				next := NewSendGatewayTransport()
				nextRoute := make(Route, 64)
				routes = append(routes, nextRoute)
				fixture.client.RouteManager().UpdateTransport(next, []Route{nextRoute})
				fixture.client.RouteManager().RemoveTransport(transport)
				synctest.Wait()
				drain(route)
				transport, route = next, nextRoute
				sendAll(route)
			}
			state := memoryBoundRouteStateOf(fixture.client)
			states[churnCount] = state
			t.Logf("[memory-bound-route-churn] churn=%d %+v", churnCount, state)

			if state.writerTransports != 1 || state.writerProperties != 1 || state.writerMatched > 1 {
				t.Fatalf("the writer match state keeps %d transports for one live carrier: %+v", state.writerTransports, state)
			}
			if state.writerDestinations != destinationCount {
				t.Fatalf("the writer match state keeps %d destinations for %d live ones: %+v", state.writerDestinations, destinationCount, state)
			}
			if state.pendingWriterSnapshots != 0 || state.selectorRetired != 0 {
				t.Fatalf("replaced carriers left writer snapshots at quiescence: %+v", state)
			}
			// each selector holds at most the one live carrier and its route
			if selectors := state.writerDestinations + state.readerDestinations; selectors < state.selectorTransports || selectors < state.selectorRoutes {
				t.Fatalf("%d selectors keep %d transports and %d routes for one live carrier: %+v",
					selectors, state.selectorTransports, state.selectorRoutes, state)
			}
		})
	}
	if states[16] != states[512] {
		t.Fatalf("route state grew with carrier churn: %+v after 16, %+v after 512", states[16], states[512])
	}
}

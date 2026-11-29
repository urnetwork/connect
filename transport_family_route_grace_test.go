package connect

// transport_family_route_grace_test.go -- a dial that meets no route right
// after a network change starts no no-route hold (pinnedRouteHold,
// PinnedNoRouteHoldGraceTimeout).
//
// The field case: a phone's network went away for 20 s and came back, the
// network change kicked every transport, and the ipv4 transport's first dial on
// the new path was refused with no route, as a path that has just come up is
// for a moment. The refusal started a five minute no-route hold, though the
// route was back within seconds ("[t]ipv4 transport connecting -> sleeping: no
// route for ipv4, next dial in 5m0s").

import (
	"context"
	"testing"
	"time"
)

// A refusal right after a network change keeps the pinned backoff: the
// transport paces its next dial instead of sleeping. Before, it slept for the
// whole hold, the same as for a refusal on a path with no route at all.
func TestFamilyPinnedTransportHoldsNothingForANoRouteRightAfterANetworkChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture := newPinnedRouteFixture(t, ctx, TransportModeH1, noRouteDialError, nil)

	// before any network change, a refusal holds the family as it always has
	fixture.requireSleep(t, false)

	changeDialCount := fixture.dialCount.Load()
	NetworkChanged()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case hold := <-fixture.holds:
			t.Fatalf("a dial that met no route right after a network change started a %s no-route hold", hold.hold)
		case <-fixture.pacings:
			if changeDialCount < fixture.dialCount.Load() {
				// a refused dial on the new path, then the next dial paced
				if state := fixture.transport.State(); state == PlatformTransportStateSleeping {
					t.Fatalf("state = %s after a refusal right after a network change", state)
				}
				return
			}
		case <-timeout:
			t.Fatalf("no dial paced after a refusal right after a network change: state %s, dials %d", fixture.transport.State(), fixture.dialCount.Load())
		}
	}
}

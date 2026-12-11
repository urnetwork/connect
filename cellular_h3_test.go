package connect

// cellular_h3_test.go -- the platform transport's h3 over a cellular link, a
// part of the cellular suite (cellular_test.go): when h1 cannot connect, an
// Auto transport connects over h3 within the link's budget, and no datagram of
// its handshake is larger than the link's MTU. The front is the suite's
// (cellular_transport_test.go), which starts its QUIC packets at the
// platform's size (newCarrierTestFront).

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// The budgets of an Auto transport's first connection, over h3, when h1 cannot
// connect and udp passes. Measured on 2026-12-11 in eight runs over
// cellularBudgetSeeds: poor LTE median 1.8-1.9 s with every upgrade refused
// and 2.78 s with tcp blocked, at most 4.19 s; very poor median 4.8-5.0 s
// refused and 4.0 s blocked, at most 10.22 s. Each median budget is about 1.5
// times the larger measure, and each limit is more than twice the worst seed.
func cellularH3ConnectBudgets() []cellularBudget {
	return []cellularBudget{
		{profile: cellularPoorLte(), median: 4500 * time.Millisecond, limit: 9 * time.Second},
		{profile: cellularVeryPoor(), median: 7500 * time.Millisecond, limit: 22 * time.Second},
	}
}

// A device on each link starts its platform transport, Auto as the apps run
// it, with udp passing and h1 failing one of two ways: the platform's
// admission limit refuses every upgrade from the device's carrier NAT address,
// each with 429 and the whole seconds left as its Retry-After
// (TestCellularRefusedDialWaitsItsRetryAfter), for longer than the case, or
// the carrier drops the device's tcp. The transport connects over h3 within
// the link's budgets, as the median of the seeds and on each seed, and keeps
// the connection through an idle minute. No datagram before the connection is
// larger than the link's MTU, the front's certificate flight included: the
// very poor link's MTU is 1280, the least a cell path has, and a front that
// started at quic-go's own size sent its flight in datagrams of 1308 bytes on
// the air, which never crossed, so h3 never connected there.
func TestCellularAutoConnectsOverH3WhenH1Fails(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	for _, budget := range cellularH3ConnectBudgets() {
		for _, refused := range []bool{true, false} {
			profile := budget.profile
			name := profile.name + ", every upgrade refused"
			if !refused {
				profile = profile.withTcp(cellularTcpBlocked)
				name = profile.name
			}
			connects := []time.Duration{}
			for _, seed := range cellularBudgetSeeds {
				resetBackendDegraded()
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					front := newCellularFront(t, ctx, profile, seed)
					if refused {
						// past the case's end, so h1 never connects in it
						front.refuseUntil(time.Now().Add(budget.limit + 2*time.Minute))
					}
					transport := front.newTransport(ctx, TransportModeAuto)
					connectedAt, ok := cellularFirstConnect(transport, budget.limit)
					oversizeBefore := transport.startTime.Add(connectedAt)
					if !ok {
						t.Errorf("%s, seed %d: not connected within %s", name, seed, budget.limit)
						oversizeBefore = time.Now()
					}
					for _, oversizeDatagram := range front.link.oversizeDatagramsBefore(oversizeBefore) {
						sender := "the device"
						if oversizeDatagram.direction == cellularDown {
							sender = "the front"
						}
						t.Errorf("%s, seed %d: a datagram of %d bytes on the air from %s, past the MTU of %d, dropped at %s", name, seed, oversizeDatagram.byteCount, sender, profile.mtu, oversizeDatagram.droppedAt.Sub(transport.startTime))
					}
					if ok {
						connects = append(connects, connectedAt)
						if activeMode, _ := transport.transport.activeMode(); activeMode != TransportModeH3 {
							t.Errorf("%s, seed %d: connected over %s at %s", name, seed, activeMode, connectedAt)
						}
						transport.watch(time.Minute)
						if len(transport.disconnectedTimes) != 0 {
							t.Errorf("%s, seed %d: the transport connected at %s lost its connection at %v", name, seed, connectedAt, transport.disconnectedTimes)
						}
					}
					front.close(t, transport, cancel)
				})
			}
			median := cellularMedian(connects)
			if budget.median < median {
				t.Errorf("%s: connected in a median %s, budget %s: %v", name, median, budget.median, connects)
			}
			t.Logf("%s: connected in a median %s, at most %s", name, median, slices.Max(connects))
		}
	}
	resetBackendDegraded()
}

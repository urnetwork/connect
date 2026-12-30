package connect

// The family group's run loop waits on its transports' connected
// notifications in one select (the 2026-12-16 idle goroutine inventory: one
// fan-in goroutine per transport, 3 per group, re-made on every wake).

import (
	"context"
	"testing"
	"testing/synctest"
)

const familyGroupRunFrame = "github.com/urnetwork/connect/v2026.(*FamilyPlatformTransportGroup).run"

// A family group over the in-memory platform, in the caller's bubble: the
// standby transport alone, which dials at once. A pinned transport cannot run
// in a bubble: it waits on the process's control family policy monitor, made
// outside any bubble. The group's run loop waits on every transport of the
// group alike. The cleanup joins it.
func newIdleFamilyGroup(t *testing.T, ctx context.Context, peers *memoryBoundPlatformPeers) *FamilyPlatformTransportGroup {
	t.Helper()
	strategy := newMemoryBoundPlatformStrategy(ctx, peers)
	group := NewFamilyPlatformTransportGroup(
		ctx,
		strategy.settings,
		strategy,
		NewRouteManagerWithLogger(ctx, "idle-family-group", NewNoopLogger()),
		transportIdlePlatformEndpoint,
		"",
		"",
		&ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId()},
		TransportModeH1,
		memoryBoundPlatformTransportSettings(),
		nil,
	)
	t.Cleanup(func() {
		if err := group.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		strategy.Close()
	})
	return group
}

// The group's run loop is its one goroutine in the group, connected or not,
// and it still follows a transport's connected state: the group disconnects
// when its last connected transport does, and connects again with it.
func TestFamilyGroupRunWaitsOnItsTransportsInOneSelect(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		group := newIdleFamilyGroup(t, ctx, &memoryBoundPlatformPeers{})
		if count := len(group.Transports()); count != 1 {
			t.Fatalf("%d transports in the group, want the standby", count)
		}
		memoryBoundPlatformSettle(t, "connect", group.IsConnected)
		if count := idleBubbleGoroutinesWaitingIn(familyGroupRunFrame); count != 1 {
			t.Errorf("%d goroutines waiting in the group's run loop, want the loop alone: %v", count, idleBubbleGoroutineWaitFrames())
		}

		connected := group.ConnectedNotify()
		for _, transport := range group.Transports() {
			transport.SetEnabled(false)
		}
		memoryBoundPlatformSettle(t, "hold", func() bool { return !group.IsConnected() })
		select {
		case <-connected:
		default:
			t.Fatal("the group disconnected without notifying")
		}
		if count := idleBubbleGoroutinesWaitingIn(familyGroupRunFrame); count != 1 {
			t.Errorf("%d goroutines waiting in the held group's run loop, want the loop alone: %v", count, idleBubbleGoroutineWaitFrames())
		}

		for _, transport := range group.Transports() {
			transport.SetEnabled(true)
		}
		memoryBoundPlatformSettle(t, "release", group.IsConnected)
	})
}

package connect

// An H3 group closes its done from its last runner (the 2026-12-16 idle
// goroutine inventory: a goroutine parked on the runners' wait group per
// group).

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

const transportIdleH3GroupFrame = "github.com/urnetwork/connect/v2026.(*PlatformTransport).startH3ModeGroup"

// An H3 transport whose runners run until their group ends, under the H3
// budget, in the caller's bubble. runner returns when release closes.
func newIdleH3GroupTransport(t *testing.T, ctx context.Context, release <-chan struct{}) *PlatformTransport {
	t.Helper()
	settings := memoryBoundPlatformTransportSettings()
	settings.PlatformTransportBudget = NewPlatformTransportBudget(4, 1)
	settings.H3BudgetByteCount = 4
	settings.H3BudgetFallbackTimeout = -1
	settings.runH3ModeForTest = func(runCtx context.Context, mode TransportMode, _ time.Duration) {
		select {
		case <-runCtx.Done():
		case <-release:
		}
	}
	strategy := newMemoryBoundPlatformStrategy(ctx, &memoryBoundPlatformPeers{})
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		NewRouteManagerWithLogger(ctx, "idle-goroutines-h3", NewNoopLogger()),
		transportIdlePlatformEndpoint,
		&ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId()},
		TransportModeH3,
		settings,
	)
	t.Cleanup(func() {
		if err := transport.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		strategy.Close()
	})
	return transport
}

// A running H3 group parks only its own runner beside its mode runners: no
// goroutine waits on the runners to close the group's done.
func TestIdleH3GroupParksNoWaiterOnItsRunners(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		newIdleH3GroupTransport(t, ctx, make(chan struct{}))
		time.Sleep(time.Second)
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn(transportIdleH3GroupFrame); count != 1 {
			t.Errorf("%d goroutines waiting in the H3 group, want its runner's one: %v", count, idleBubbleGoroutineWaitFrames())
		}
	})
}

// A runner that returns while its group lives still ends the group and fails
// the transport closed, and the group's goroutines all end.
func TestIdleH3GroupRunnerReturnEndsTheTransport(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		release := make(chan struct{})
		transport := newIdleH3GroupTransport(t, ctx, release)
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-transport.Done():
			t.Fatal("the transport ended before its runner returned")
		default:
		}
		close(release)
		synctest.Wait()
		select {
		case <-transport.Done():
		default:
			t.Fatal("a runner that returned while its group lived did not end the transport")
		}
		if count := idleBubbleGoroutinesWaitingIn(transportIdleH3GroupFrame); count != 0 {
			t.Errorf("%d goroutines still waiting in the ended H3 group: %v", count, idleBubbleGoroutineWaitFrames())
		}
	})
}

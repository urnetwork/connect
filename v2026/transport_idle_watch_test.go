package connect

// An H1 carrier's connection watch runs on its mode runner (the 2026-12-16
// idle goroutine inventory: a watch goroutine per H1 carrier beside a runner
// that only waited, 7 on the phone at idle).

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	transportIdleWatchFrame      = "github.com/urnetwork/connect/v2026.(*PlatformTransport).runConnectionWatch"
	transportIdleModeRunnerFrame = "github.com/urnetwork/connect/v2026.(*PlatformTransport).startModeRunner"
)

// The goroutines that wait in the connection watch on the mode runner's own
// goroutine, and those that wait in it on one of their own.
func transportIdleConnectionWatches() (onRunner int, separate int) {
	onRunner = idleBubbleGoroutinesMatching(func(waitFrame string, stack string) bool {
		return strings.HasPrefix(waitFrame, transportIdleWatchFrame) && strings.Contains(stack, transportIdleModeRunnerFrame)
	})
	separate = idleBubbleGoroutinesMatching(func(waitFrame string, stack string) bool {
		return strings.HasPrefix(waitFrame, transportIdleWatchFrame) && !strings.Contains(stack, transportIdleModeRunnerFrame)
	})
	return
}

// A connected H1 carrier's connection watch runs on the mode runner, which
// otherwise only waited for the connection to end.
func TestIdleH1CarrierWatchesOnItsRunner(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		newIdleH1Transport(t, ctx, &memoryBoundPlatformPeers{}, memoryBoundPlatformTransportSettings())
		synctest.Wait()
		if onRunner, separate := transportIdleConnectionWatches(); onRunner != 1 || separate != 0 {
			t.Errorf("connection watches: %d on the mode runner and %d on their own goroutine, want one on the runner: %v", onRunner, separate, idleBubbleGoroutineWaitFrames())
		}
	})
}

// The connection watch on the runner still closes the connection on a kick,
// and the transport re-dials and connects again; on a hold it closes the
// connection and dials nothing until the hold lifts.
func TestIdleH1CarrierWatchOnItsRunnerClosesOnKickAndHold(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		peers := &memoryBoundPlatformPeers{}
		transport := newIdleH1Transport(t, ctx, peers, memoryBoundPlatformTransportSettings())

		dialCount := peers.dialCount.Load()
		transport.Kick()
		memoryBoundPlatformSettle(t, "kick", func() bool {
			return dialCount < peers.dialCount.Load() && transport.IsConnected() && peers.liveCount.Load() == 1
		})

		transport.SetEnabled(false)
		memoryBoundPlatformSettle(t, "hold", func() bool {
			return !transport.IsConnected() && peers.liveCount.Load() == 0
		})
		heldDialCount := peers.dialCount.Load()
		time.Sleep(time.Minute)
		synctest.Wait()
		if count := peers.dialCount.Load(); count != heldDialCount {
			t.Fatalf("%d dials while held, want none", count-heldDialCount)
		}

		transport.SetEnabled(true)
		memoryBoundPlatformSettle(t, "release", func() bool {
			return transport.IsConnected() && peers.liveCount.Load() == 1
		})
		if onRunner, separate := transportIdleConnectionWatches(); onRunner != 1 || separate != 0 {
			t.Errorf("connection watches after the release: %d on the mode runner and %d on their own goroutine, want one on the runner", onRunner, separate)
		}
	})
}

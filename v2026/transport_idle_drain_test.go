package connect

// An H1 carrier of a mode that no mode is preferred over runs no inactive
// drain (the 2026-12-16 idle goroutine inventory: one per H1 carrier, 7 on the
// phone at idle).

import (
	"context"
	"testing"
	"testing/synctest"
)

const transportIdleDrainFrame = "github.com/urnetwork/connect/v2026.(*PlatformTransport).runInactiveDrain"

// A connected H1 carrier of the best mode runs no inactive drain.
func TestIdleH1CarrierOfTheBestModeRunsNoDrain(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		newIdleH1Transport(t, ctx, &memoryBoundPlatformPeers{}, memoryBoundPlatformTransportSettings())
		synctest.Wait()
		if drains := idleBubbleGoroutinesWaitingIn(transportIdleDrainFrame); drains != 0 {
			t.Errorf("%d inactive drains on a carrier of the best mode, want none: %v", drains, idleBubbleGoroutineWaitFrames())
		}
	})
}

// A carrier of a mode that a better one can supersede still runs its drain.
func TestIdleH1CarrierBelowABetterModeRunsItsDrain(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := memoryBoundPlatformTransportSettings()
		settings.ModePreferences = map[TransportMode]int{
			TransportModeH3: 1,
			TransportModeH1: 2,
		}
		newIdleH1Transport(t, ctx, &memoryBoundPlatformPeers{}, settings)
		synctest.Wait()
		if drains := idleBubbleGoroutinesWaitingIn(transportIdleDrainFrame); drains != 1 {
			t.Errorf("%d inactive drains on a carrier a better mode can supersede, want one: %v", drains, idleBubbleGoroutineWaitFrames())
		}
	})
}

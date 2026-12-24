package connect

// The limited window's outcome clock never arms (windowOutcomeArms), so it
// runs no outcome watchdog; every other window runs one.

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A window of the type over an empty generator, ended with ctx.
func newOutcomeTestWindow(ctx context.Context, cancel context.CancelFunc, windowType WindowType) *multiClientWindow {
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	return newMultiClientWindow(
		ctx,
		cancel,
		&testingEmptyMultiClientGenerator{},
		nil,
		nil,
		false,
		nil,
		DisableSecurityPolicy(),
		nil,
		nil,
		windowType,
		nil,
		settings,
		func() *ReliabilitySettings { return ReliabilitySettingsFrom(settings) },
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
	)
}

// The limited window runs no outcome watchdog, and its clock stays unarmed
// through its resize passes; a quality window, whose clock arms, runs one.
func TestLimitedWindowRunsNoOutcomeWatchdog(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		limitedCtx, limitedCancel := context.WithCancel(context.Background())
		defer limitedCancel()
		limited := newOutcomeTestWindow(limitedCtx, limitedCancel, WindowTypeLimited)
		qualityCtx, qualityCancel := context.WithCancel(context.Background())
		defer qualityCancel()
		quality := newOutcomeTestWindow(qualityCtx, qualityCancel, WindowTypeQuality)

		// past several resize passes and outcome polls
		time.Sleep(10 * time.Second)
		synctest.Wait()

		watchdogs := idleBubbleGoroutinesWaitingIn("github.com/urnetwork/connect/v2026.(*multiClientWindow).watchOutcome")
		if watchdogs != 1 {
			t.Errorf("%d outcome watchdogs for a limited and a quality window, want the quality window's one: %v", watchdogs, idleBubbleGoroutineWaitFrames())
		}
		func() {
			limited.outcomeLock.Lock()
			defer limited.outcomeLock.Unlock()
			if !limited.outcomeArmTime.IsZero() {
				t.Error("the limited window armed its outcome clock")
			}
		}()
		func() {
			quality.outcomeLock.Lock()
			defer quality.outcomeLock.Unlock()
			if quality.outcomeArmTime.IsZero() {
				t.Error("the quality window did not arm its outcome clock")
			}
		}()
		limitedCancel()
		qualityCancel()
		synctest.Wait()
	})
}

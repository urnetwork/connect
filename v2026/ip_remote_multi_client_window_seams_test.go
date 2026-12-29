// A window takes the parent's seams, clientMigrateFunc and userSentSinceFunc,
// in its constructor, before it starts its goroutines, so nothing the window
// runs can read one half-set. They used to be fields the parent wrote after
// each window's constructor returned, while the window's resize pass and
// enumerator were already running.
package connect

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// With an idle refill hold of a nanosecond, each discovery window's first
// resize pass and its enumerator ask whether the device was active, through
// userSentSinceFunc, as soon as the window runs. The host's record answers
// idle, and only the parent's seam reaches it. Under -race, the code that wrote
// the seams after the constructor fails here: the detector reports the parent's
// write against the windows' first reads.
func TestMultiClientWindowSeamsAreSetBeforeTheWindowRuns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// each parent is another chance for the first reads to meet a late write
	for range 8 {
		var askedOnce sync.Once
		asked := make(chan struct{})
		settings := DefaultMultiClientSettings()
		settings.Log = NewNoopLogger()
		settings.HeartbeatInterval = 0
		settings.ProviderProbe = false
		settings.IpAssocSettings = nil
		settings.SchedulerPauseTolerance = 0
		settings.IdleRefillHold = time.Nanosecond
		settings.UserActivitySince = func(time.Time) bool {
			askedOnce.Do(func() { close(asked) })
			return false
		}
		multiClient := NewRemoteUserNatMultiClient(ctx, &testingEmptyMultiClientGenerator{}, nil, protocol.ProvideMode_Network, settings)
		func() {
			defer multiClient.Close()
			for windowType, window := range multiClient.windows {
				name := windowStatsWindowOf(windowType).String()
				if window.clientMigrateFunc == nil {
					t.Errorf("the %s window has no migration seam: every drain is a deadline teardown", name)
				}
				if window.userSentSinceFunc == nil {
					t.Errorf("the %s window has no activity seam: its device always reads as sending", name)
				}
			}
			select {
			case <-asked:
			case <-time.After(30 * time.Second):
				t.Fatal("no window asked the host's record of activity")
			}
		}()
		waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
		err := multiClient.CloseAndWait(waitCtx)
		waitCancel()
		if err != nil {
			t.Fatalf("the multi client did not join its windows: %s", err)
		}
	}
}

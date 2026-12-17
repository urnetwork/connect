package connect

// The memory of "probe all exits now" (RemoteUserNatMultiClient.ProbeAllExits).
//
// The developer menu, and the sdk's device rpc for it, schedule one
// qualification pass at every exit in the windows: a dns lookup and a tcp
// handshake through the exit, each waiting up to ProbeTimeout. The phone's
// storm profile held five of its goroutines (ProbeAllExits.func1) in the probe
// phase, one per exit of a five-exit window.
//
// The bound is the prober's: at most ProberConcurrency passes in flight, and
// at most one scheduled pass per exit, however many times the action is
// called while earlier passes still wait on the network. The passes here are
// the test seam (probePassFunc), held at a barrier and released by the test,
// so the counts are exact and no clock is involved.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Repeated calls while the passes of earlier calls still wait must not add
// passes or goroutines: the in-flight passes stay at ProberConcurrency and the
// scheduled goroutines at one per exit, for 1, 4 and 16 calls alike.
//
// Before the shared schedule (probePassSchedule) each call made its own
// semaphore and scheduled every exit again, so n calls held
// n*ProberConcurrency passes and n goroutines per exit.
func TestMemoryBoundDialProbeAllExitsPassesAndWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		exitCount := 5
		window := &multiClientWindow{
			ctx:     ctx,
			clients: map[Id]*multiClientChannel{},
		}
		for i := range exitCount {
			window.clients[Id{byte(i + 1)}] = &multiClientChannel{ctx: ctx}
		}

		// each round's passes wait at the round's gate until the test closes it
		var gateLock sync.Mutex
		var gate chan struct{}
		var passCount atomic.Int32
		concurrency := DefaultMultiClientSettings().ProberConcurrency
		mc := &RemoteUserNatMultiClient{
			ctx:      ctx,
			cancel:   cancel,
			log:      NewNoopLogger(),
			settings: &MultiClientSettings{ProviderProbe: true, ProberConcurrency: concurrency},
			windows:  map[WindowType]*multiClientWindow{WindowTypeQuality: window},
			probePassFunc: func(client *multiClientChannel) {
				var passGate chan struct{}
				func() {
					gateLock.Lock()
					defer gateLock.Unlock()
					passGate = gate
				}()
				passCount.Add(1)
				defer passCount.Add(-1)
				select {
				case <-passGate:
				case <-ctx.Done():
				}
			},
		}

		goroutineSignature := "(*RemoteUserNatMultiClient).ProbeAllExits.func1"
		for _, callCount := range []int{1, 4, 16} {
			func() {
				gateLock.Lock()
				defer gateLock.Unlock()
				gate = make(chan struct{})
			}()
			// a call's return is what it scheduled; later calls schedule
			// nothing, every exit already having a pass waiting
			if scheduled := mc.ProbeAllExits(); scheduled != exitCount {
				t.Fatalf("%d calls: the first call scheduled %d exits, want %d", callCount, scheduled, exitCount)
			}
			for range callCount - 1 {
				if scheduled := mc.ProbeAllExits(); scheduled != 0 {
					t.Errorf("%d calls: a repeated call scheduled %d exits that already had a pass, want 0", callCount, scheduled)
				}
			}
			synctest.Wait()

			passes := int(passCount.Load())
			goroutines := memoryBoundBubbleGoroutines(goroutineSignature)
			if callCount == 1 {
				// the measures see the work: a single call holds the full bound
				if passes != min(concurrency, exitCount) || goroutines != exitCount {
					t.Fatalf("one call: %d passes in flight and %d scheduled goroutines, want %d and %d",
						passes, goroutines, min(concurrency, exitCount), exitCount)
				}
			}
			if concurrency < passes {
				t.Errorf("%d calls: %d passes in flight, want at most ProberConcurrency %d",
					callCount, passes, concurrency)
			}
			if exitCount < goroutines {
				t.Errorf("%d calls: %d scheduled pass goroutines, want at most one per exit (%d)",
					callCount, goroutines, exitCount)
			}

			// release the round's passes, queued ones included; every
			// scheduled goroutine ends
			func() {
				gateLock.Lock()
				defer gateLock.Unlock()
				close(gate)
			}()
			synctest.Wait()
			if goroutines := memoryBoundBubbleGoroutines(goroutineSignature); goroutines != 0 {
				t.Fatalf("%d calls: %d pass goroutines remain after their passes were released", callCount, goroutines)
			}
		}
	})
}

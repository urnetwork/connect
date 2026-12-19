package connect

// A dial in flight is canceled by its transport's next kick or closing hold
// through a registration the notify cancels (cancelOnKick, notifyKick), not
// by a goroutine of its own per dial attempt.

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"testing/synctest"
)

// Dials that never answer: each waits until its context ends and reports the
// end. Safe for concurrent use.
type kickWatchHeldDials struct {
	started chan struct{}
	ended   chan error
}

func (self *kickWatchHeldDials) dialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	self.started <- struct{}{}
	<-ctx.Done()
	self.ended <- ctx.Err()
	return nil, ctx.Err()
}

// A one-dialer strategy whose every dial goes to dials
// (newMemoryBoundPlatformStrategy's).
func newKickWatchTestStrategy(ctx context.Context, dials *kickWatchHeldDials) *ClientStrategy {
	strategySettings := DefaultClientStrategySettings()
	strategySettings.Log = NewNoopLogger()
	strategySettings.EnableNormal = true
	strategySettings.EnableResilient = false
	strategySettings.ParallelBlockSize = 1
	strategySettings.ExpandExtenderProfileCount = 0
	strategySettings.ExtenderConfigs = nil
	strategySettings.DnsTlds = nil
	strategySettings.InternalDohDomains = nil
	strategySettings.MinNextConnectDelay = 0
	strategySettings.MaxNextConnectDelay = 0
	strategySettings.ReconnectFastPathMaxDelay = 0
	strategySettings.DialContextSettings = &DialContextSettings{
		DialContext: dials.dialContext,
	}
	return NewClientStrategy(ctx, strategySettings)
}

// The goroutines a dial's kick watch started.
func kickWatchGoroutines() int {
	return idleBubbleGoroutinesMatching(func(waitFrame string, stack string) bool {
		return strings.Contains(stack, "created by github.com/urnetwork/connect.(*PlatformTransport).cancelOnKick")
	})
}

// An H1 transport's dials wait in flight. While one waits, its kick watch has
// no goroutine. A kick cancels it and the transport re-dials, and a hold
// (the owner's switch) cancels the re-dial and parks the runner.
func TestDialKickWatchStartsNoGoroutine(t *testing.T) {
	resetH1UpgradeTestState(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dials := &kickWatchHeldDials{started: make(chan struct{}, 8), ended: make(chan error, 8)}
		strategy := newKickWatchTestStrategy(ctx, dials)
		defer strategy.Close()
		transport := NewPlatformTransportWithTargetMode(
			ctx,
			strategy,
			NewRouteManagerWithLogger(ctx, "kick-watch", NewNoopLogger()),
			transportIdlePlatformEndpoint,
			&ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId()},
			TransportModeH1,
			memoryBoundPlatformTransportSettings(),
		)
		defer func() {
			if err := transport.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
		}()

		<-dials.started
		synctest.Wait()
		if n := kickWatchGoroutines(); n != 0 {
			t.Errorf("a dial in flight holds %d kick watch goroutines, want none\n%v", n, idleBubbleGoroutineWaitFrames())
		}
		transport.Kick()
		if err := <-dials.ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("a kick ended the dial in flight with %v, want it canceled", err)
		}

		// the re-dial on the new path
		<-dials.started
		synctest.Wait()
		if n := kickWatchGoroutines(); n != 0 {
			t.Errorf("the re-dial holds %d kick watch goroutines, want none\n%v", n, idleBubbleGoroutineWaitFrames())
		}
		transport.SetEnabled(false)
		if err := <-dials.ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("a hold ended the dial in flight with %v, want it canceled", err)
		}
		synctest.Wait()
		select {
		case <-dials.started:
			t.Error("a held transport dialed")
		default:
		}
		if n := kickWatchGoroutines(); n != 0 {
			t.Errorf("%d kick watch goroutines after the dials ended, want none", n)
		}
	})
}

// The kick watches of one transport, in registration order, each with the
// context its watch cancels.
func kickWatchTestWatches(transport *PlatformTransport, generation uint64, count int) ([]context.Context, []func()) {
	ctxs := []context.Context{}
	stops := []func(){}
	for range count {
		ctx, cancel := context.WithCancel(context.Background())
		ctxs = append(ctxs, ctx)
		stops = append(stops, transport.cancelOnKick(generation, cancel))
	}
	return ctxs, stops
}

// A watch cancels its dial for every notify after it is registered, and for a
// kick counted before it whose notify it missed; a stopped watch cancels
// nothing, and no watch outlives its notify or its stop.
func TestDialKickWatchCancelsForEachNotifyAfterIt(t *testing.T) {
	transport := &PlatformTransport{kickMonitor: NewMonitor()}
	kickWatchCount := func() int {
		transport.kickWatchLock.Lock()
		defer transport.kickWatchLock.Unlock()
		count := 0
		for watch := transport.kickWatchHead; watch != nil; watch = watch.next {
			count += 1
		}
		return count
	}

	// a kick counted and notified after the iteration read its generation,
	// before the watch was registered: Kick's order
	generation := transport.kickGeneration.Load()
	transport.kickGeneration.Add(1)
	transport.notifyKick()
	ctxs, stops := kickWatchTestWatches(transport, generation, 1)
	if ctxs[0].Err() == nil {
		t.Error("a watch registered after a kick it missed did not cancel at once")
	}
	stops[0]()

	// a notify with no kick, as a closing hold's: the watches registered
	// before it are canceled, except the one stopped first
	generation = transport.kickGeneration.Load()
	ctxs, stops = kickWatchTestWatches(transport, generation, 3)
	stops[1]()
	stops[1]()
	if count := kickWatchCount(); count != 2 {
		t.Errorf("%d watches registered after a stop, want 2", count)
	}
	transport.notifyKick()
	for i, ctx := range ctxs {
		if canceled := ctx.Err() != nil; canceled != (i != 1) {
			t.Errorf("watch %d canceled=%t by the notify, want %t", i, canceled, i != 1)
		}
	}
	if count := kickWatchCount(); count != 0 {
		t.Errorf("%d watches registered after the notify, want none", count)
	}
	// the stops after the notify end nothing more
	for _, stop := range stops {
		stop()
	}

	// a watch stopped before a notify is not canceled by it
	ctxs, stops = kickWatchTestWatches(transport, generation, 1)
	stops[0]()
	transport.notifyKick()
	if ctxs[0].Err() != nil {
		t.Error("a notify canceled a stopped watch")
	}
	if count := kickWatchCount(); count != 0 {
		t.Errorf("%d watches registered after every stop, want none", count)
	}
}

package connect

// The work that waits on a context's end runs as a context.AfterFunc callback
// instead of a goroutine parked on the context for its owner's life: the end
// of a client strategy's context (net_http.go) and of an admitted window
// client (ip_remote_multi_client.go, expand).

import (
	"context"
	"testing"
	"testing/synctest"
)

// Whether the strategy was closed.
func clientStrategyClosedForTest(strategy *ClientStrategy) bool {
	strategy.mutex.Lock()
	defer strategy.mutex.Unlock()
	return strategy.closed
}

// A live strategy parks no goroutine on its context.
func TestClientStrategyParksNoGoroutineOnItsContext(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newMemoryBoundPlatformStrategy(ctx, &memoryBoundPlatformPeers{})
		defer strategy.Close()
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn("github.com/urnetwork/connect/v2026.NewClientStrategy"); count != 0 {
			t.Errorf("%d goroutines parked on the strategy's context, want none: %v", count, idleBubbleGoroutineWaitFrames())
		}
	})
}

// The end of the strategy's context still closes it, and a Close before the
// end is not repeated by it.
func TestClientStrategyContextEndClosesIt(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		strategy := newMemoryBoundPlatformStrategy(ctx, &memoryBoundPlatformPeers{})
		synctest.Wait()
		if clientStrategyClosedForTest(strategy) {
			t.Fatal("the strategy closed before its context ended")
		}
		cancel()
		synctest.Wait()
		if !clientStrategyClosedForTest(strategy) {
			t.Fatal("the end of the strategy's context did not close it")
		}

		closedCtx, closedCancel := context.WithCancel(context.Background())
		closed := newMemoryBoundPlatformStrategy(closedCtx, &memoryBoundPlatformPeers{})
		closed.Close()
		if closed.ctx.Err() == nil {
			t.Fatal("Close did not end the strategy's context")
		}
		closedCancel()
		synctest.Wait()
		if !clientStrategyClosedForTest(closed) {
			t.Fatal("the closed strategy reads open")
		}
	})
}

// Expands the fixture's one candidate and returns the admitted client.
func expandOneAdmittedClientForTest(t *testing.T, fixture *multiClientExpandLifecycleFixture) *multiClientChannel {
	t.Helper()
	expandDone := fixture.start()
	fixture.wait(t, "ping result", fixture.pingResultEntered)
	fixture.releasePing()
	if admitted := fixture.result(t, expandDone); admitted != 1 {
		t.Fatalf("admitted %d candidates, want one", admitted)
	}
	clients := fixture.window.unorderedClients()
	if len(clients) != 1 {
		t.Fatalf("%d clients in the window, want the admitted one", len(clients))
	}
	return clients[0]
}

// An admitted client parks no goroutine on its end, and its end still wakes
// the window's resize loop.
func TestExpandAdmittedClientEndWakesResizeWithoutAGoroutine(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		fixture := newMultiClientExpandLifecycleFixture(t)
		client := expandOneAdmittedClientForTest(t, fixture)
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn("github.com/urnetwork/connect/v2026.(*multiClientWindow).expand"); count != 0 {
			t.Errorf("%d expand goroutines parked on the admitted client, want none: %v", count, idleBubbleGoroutineWaitFrames())
		}

		resize := fixture.window.resizeMonitor.NotifyChannel()
		synctest.Wait()
		select {
		case <-resize:
			t.Fatal("the resize loop woke before the client ended")
		default:
		}
		client.Cancel()
		synctest.Wait()
		select {
		case <-resize:
		default:
			t.Fatal("the end of an admitted client did not wake the resize loop")
		}
	})
}

// A window that ends ends its clients, and has no resize loop left to wake:
// the clients' ends leave the resize monitor alone.
func TestExpandAdmittedClientEndWithTheWindowWakesNothing(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		fixture := newMultiClientExpandLifecycleFixture(t)
		client := expandOneAdmittedClientForTest(t, fixture)
		synctest.Wait()
		resize := fixture.window.resizeMonitor.NotifyChannel()
		fixture.cancelWindow()
		synctest.Wait()
		if client.ctx.Err() == nil {
			t.Fatal("the window ended and its client did not")
		}
		select {
		case <-resize:
			t.Fatal("the end of a client of an ended window woke its resize loop")
		default:
		}
	})
}

package connect

// memory_bound_multi_client_exit_state_test.go -- the state a window keeps
// about the exits it lost stays bounded under provider churn across repeated
// network changes: the cool-off (ip_remote_multi_client_cooloff.go), whose
// entries for verdicts that span a change now outlive later changes, the
// recent-exit memory (ip_remote_multi_client_recent_exits.go), which network
// changes never clear, and the removal receive worker's teardown backlog.
// Every id and address is synthetic.

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// Fifty network changes, each with as many fresh providers as the cool-off
// holds convicted on the old path, as many lost to outages of ours, and as
// many more whose failures began on the old path and were evicted after the
// change with no receiving sibling, which later changes keep. The cool-off
// never holds more than EvaluationFailureCooloffMaxCount providers and the
// recent-exit memory
// never more than its cap; the window holds none of the removed exits, and
// keeps one network change time. Past the cool-off and the memory timeout
// everything expires. The teardown of every removal, with nothing draining
// the removal queue, retains at most the queue and the backlog.
func TestMemoryBoundMultiClientExitStateAcrossNetworkChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		receiving := 0
		lastIngress := time.Now()
		window, _ := exitReadmitTestWindow(&receiving, &lastIngress)
		windowSize := recentExitTestWindowSize()
		recentExitMaxCount := recentExitMemoryMaxCount(windowSize)
		cooloffMaxCount := window.cooloffMaxCount()
		verdicts := exitReadmitTestVerdicts()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		const queueSize = 4
		const backlogSize = 16
		const teardownFlowCount = 40
		settings := DefaultMultiClientSettings()
		settings.RemovalTeardownBacklogSize = backlogSize
		parent := &RemoteUserNatMultiClient{
			ctx:                 ctx,
			log:                 NewNoopLogger(),
			settings:            settings,
			removalReceiveQueue: make(chan receivePacket, queueSize),
			removalTeardownWake: make(chan struct{}, 1),
		}

		held := func() (cooloffCount int, recentExitCount int) {
			window.cooloff.stateLock.Lock()
			cooloffCount = len(window.cooloff.entries)
			window.cooloff.stateLock.Unlock()
			return cooloffCount, len(recentExitTestHeld(&window.recentExits))
		}
		const cycleCount = 50
		for cycle := range cycleCount {
			// failures that begin on this path
			evidenceSince := time.Now()
			time.Sleep(10 * time.Second)

			receiving = 1
			for i := range cooloffMaxCount {
				exitReadmitTestRemove(window, exitReadmitTestChannel(verdicts[i%len(verdicts)], evidenceSince))
			}
			for range cooloffMaxCount {
				exitReadmitTestRemove(window, stickyTestLostChannel(errTransportDownTimeout))
			}

			window.notifyNetworkChanged()
			time.Sleep(time.Second)
			lastIngress = time.Now()
			time.Sleep(time.Second)

			receiving = 0
			for i := range cooloffMaxCount {
				exitReadmitTestRemove(window, exitReadmitTestChannel(verdicts[i%len(verdicts)], evidenceSince))
			}

			client, _ := removalTeardownTestExit(ctx, parent, teardownFlowCount)
			parent.removeClient(client)

			cooloffCount, recentExitCount := held()
			if cooloffMaxCount < cooloffCount || recentExitMaxCount < recentExitCount {
				t.Fatalf("cycle %d: the cool-off holds %d (cap %d), the recent-exit memory %d (cap %d)", cycle, cooloffCount, cooloffMaxCount, recentExitCount, recentExitMaxCount)
			}
			if len(window.clients) != 0 {
				t.Fatalf("cycle %d: the window still holds %d removed exits", cycle, len(window.clients))
			}
			parent.removalTeardownLock.Lock()
			backlog := len(parent.removalTeardownBacklog)
			parent.removalTeardownLock.Unlock()
			if queueSize < len(parent.removalReceiveQueue) || backlogSize < backlog {
				t.Fatalf("cycle %d: the removal worker holds %d queued and %d in the backlog (caps %d and %d)", cycle, len(parent.removalReceiveQueue), backlog, queueSize, backlogSize)
			}
			if len(parent.clientUpdates) != 0 {
				t.Fatalf("cycle %d: the parent still holds the flows of %d removed exits", cycle, len(parent.clientUpdates))
			}
		}

		// the entries that span a change filled the cool-off and stayed there
		cooloffCount, recentExitCount := held()
		AssertEqual(t, cooloffCount, cooloffMaxCount)
		AssertEqual(t, recentExitCount, recentExitMaxCount)
		AssertEqual(t, parent.removalReceiveDropCount.Load(), uint64(cycleCount*teardownFlowCount-queueSize-backlogSize))

		// and everything expires
		time.Sleep(max(window.cooloffTimeout(), window.recentExitMemoryTimeout()))
		window.addCooloffExclusions(map[MultiHopId]bool{}, 1, true)
		taken, expired, _ := window.recentExits.Take(time.Now(), window.recentExitMemoryTimeout())
		AssertEqual(t, len(taken), 0)
		AssertEqual(t, len(expired), recentExitMaxCount)
		cooloffCount, recentExitCount = held()
		AssertEqual(t, cooloffCount, 0)
		AssertEqual(t, recentExitCount, 0)
	})
}

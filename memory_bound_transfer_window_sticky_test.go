// Memory bound of the sticky-flow trim (ip_remote_multi_client.go
// detachIdleFlows). MaxStickyFlowsPerExit is the steady-state bound for an exit
// that affinity grew past MaxFlowsPerExit: the shared flow reaper retires the
// oldest excess TCP flows once they have been quiet for StickyFlowIdleTimeout.
// The reaper selected them when it ran, but the next deadline it returned
// covered only each flow's own idle timeout (TcpSequenceIdleTimeout, 10 min)
// and affinity transitions, never the sticky threshold, so on a quiet window
// nothing woke it for the trim and the excess stayed until the flows retired on
// their own.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// 256 flows on two exits that then go quiet must be trimmed to
// MaxStickyFlowsPerExit an exit once StickyFlowIdleTimeout passes, well before
// their own TCP sequence idle timeout.
func TestMemoryBoundTransferWindowQuietStickyFlowsTrimmed(t *testing.T) {
	assertMessagePoolOwnership(t)
	const flowCount = 256
	synctest.Test(t, func(t *testing.T) {
		harness := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0},
			{name: "b", tier: 1},
		}, nil)
		perExit := func() (counts []int) {
			harness.multiClient.stateLock.Lock()
			defer harness.multiClient.stateLock.Unlock()
			for _, updates := range harness.multiClient.clientUpdates {
				counts = append(counts, len(updates))
			}
			return
		}
		synctest.Wait()
		baseline := harness.multiClient.MemoryOwnerCensus()
		for index := range flowCount {
			harness.syn(reraceFlow(4, index%8, 40000+index))
		}
		synctest.Wait()
		live := harness.multiClient.MemoryOwnerCensus()
		livePerExit := perExit()
		reliability := harness.multiClient.reliabilitySettings()
		for elapsed := time.Duration(0); elapsed < reliability.StickyFlowIdleTimeout+time.Minute; elapsed += 10 * time.Second {
			time.Sleep(10 * time.Second)
		}
		synctest.Wait()
		quiet := harness.multiClient.MemoryOwnerCensus()
		quietPerExit := perExit()
		t.Logf("[memory-bound-window-sticky] flows=%d live=%d live_per_exit=%v quiet=%d quiet_per_exit=%v max_sticky=%d sticky_idle=%s tcp_idle=%s",
			flowCount, live.Flows-baseline.Flows, livePerExit, quiet.Flows-baseline.Flows, quietPerExit,
			reliability.MaxStickyFlowsPerExit, reliability.StickyFlowIdleTimeout, reliability.TcpSequenceIdleTimeout)
		for _, count := range quietPerExit {
			if reliability.MaxStickyFlowsPerExit < count {
				t.Fatalf("an exit holds %d quiet flows %s after they went quiet, more than MaxStickyFlowsPerExit %d (per exit %v)",
					count, reliability.StickyFlowIdleTimeout+time.Minute, reliability.MaxStickyFlowsPerExit, quietPerExit)
			}
		}
	})
}

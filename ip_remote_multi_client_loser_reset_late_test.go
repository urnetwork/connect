// A losing exit's reset that is offered again waits for the exit's send queue,
// and the flow's 5-tuple can be raced onto the exit again meanwhile. The test
// runs a real multi client over in-process providers (newReraceHarness) in a
// synctest bubble.
package connect

import (
	"testing"
	"time"
)

// Root cause: the retry looked for a newer connection on the 5-tuple only
// before it offered the reset, so one that raced onto the exit while the offer
// waited was reset: the reset was written after its SYN. The exit's send source
// now looks again when it takes the reset, and withdraws it.
func TestLateLoserResetSparesANewerConnection(t *testing.T) {
	loserResetTest(t, func(t *testing.T) {
		f := newLoserResetFixture(t, func(settings *MultiClientSettings) {
			// the worker offers the reset once and leaves it to the test
			settings.LoserResetRetryInterval = time.Hour
		})
		flow := reraceFlow(4, 2, 44002)
		f.raceWithLoserFull(flow)
		f.sleep(time.Second)
		reset := func() *loserReset {
			f.multiClient.loserResets.stateLock.Lock()
			defer f.multiClient.loserResets.stateLock.Unlock()
			return f.multiClient.loserResets.held.first
		}()
		if reset == nil || f.multiClient.loserResetOver(reset, time.Now()) {
			t.Fatal("premise: the losing exit's refused reset is not held")
		}

		// the worker has looked and offers the reset; before the exit takes it,
		// the app closes the connection and opens another on the same 5-tuple,
		// which races onto both exits
		f.multiClient.retireCompletedTcpFlow(f.update(flow))
		f.uplink.set(false)
		f.answers.set(true)
		f.settle()
		newer := *flow
		newer.SequenceNumber += 7000
		f.syn(&newer)
		received := f.exit("loser").received(flow)
		if last := received[len(received)-1]; !last.path.Syn || last.path.SequenceNumber != newer.SequenceNumber {
			t.Fatal("premise: the newer connect did not race the losing exit")
		}
		if !f.multiClient.offerLoserReset(reset) {
			t.Fatal("premise: the exit did not take the reset")
		}
		f.sleep(5 * time.Second)
		if got := loserResetCount(f.exit("loser"), flow); got != 0 {
			t.Fatalf("LATE_LOSER_RESET: %d resets of the old connection reached the provider after the newer connection's SYN", got)
		}
		if f.channel("loser").IsDone() {
			t.Fatal("the withdrawn reset ended the exit")
		}
	})
}

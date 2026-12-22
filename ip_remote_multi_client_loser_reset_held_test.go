// What a held reset of a losing exit keeps alive. The tests run a real multi client over in-process providers (newReraceHarness) in
// a synctest bubble.
package connect

import (
	"runtime"
	"slices"
	"testing"
	"time"
	"weak"
)

// Collects garbage twice, for what the first pass only finalized, and returns
// the live heap.
func loserResetTestHeap() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// Whether the exit is still in memory. Not inlined: the caller's frame would
// keep the pointer this reads, and with it the exit.
//
//go:noinline
func loserResetTestAlive(exit weak.Pointer[multiClientChannel]) bool {
	return exit.Value() != nil
}

// Ends the exit and the flow it carries, and drops what the test keeps of its
// client, as a device's generator does.
func (self *loserResetFixture) endExit(name string, flow *IpPath) weak.Pointer[multiClientChannel] {
	self.t.Helper()
	channel := self.channel(name)
	self.multiClient.retireCompletedTcpFlow(self.update(flow))
	channel.Cancel()
	self.sleep(2 * time.Second)
	if err := channel.client.CloseAndWait(self.ctx); err != nil {
		self.t.Fatal(err)
	}
	self.generator.mutex.Lock()
	defer self.generator.mutex.Unlock()
	self.generator.clients = slices.DeleteFunc(self.generator.clients, func(client *Client) bool {
		return client == channel.client
	})
	return weak.Make(channel)
}

// Root cause: the lost opening held its race's winner by a strong pointer, so a
// reset held for up to LoserResetRetryTimeout kept the winner's whole exit alive
// after it had ended, and the ledger did not count it.
func TestHeldLoserResetDoesNotKeepTheWinnersExit(t *testing.T) {
	loserResetTest(t, func(t *testing.T) {
		f := newLoserResetFixture(t, func(settings *MultiClientSettings) {
			settings.LoserResetRetryInterval = time.Hour
			// the loser, whose uplink is held, outlives the wait below
			settings.BlackholeTimeout = time.Hour
		})
		f.native = true
		flow := reraceFlow(4, 2, 44002)
		f.raceWithLoserFull(flow)
		winner := f.endExit("winner", flow)
		// the window's pass in progress holds its candidates until it ends
		f.sleep(time.Minute)

		before := loserResetTestHeap()
		kept := loserResetTestAlive(winner)
		func() {
			f.multiClient.loserResets.stateLock.Lock()
			defer f.multiClient.loserResets.stateLock.Unlock()
			reset := f.multiClient.loserResets.held.first
			if reset == nil || reset.opening == nil {
				t.Fatal("premise: the losing exit's refused reset and its opening are not held")
			}
			// the losing exit's connect evidence keeps the opening too
			opening := reset.opening
			*opening = nativeRaceOpening{source: opening.source, offer: opening.offer}
		}()
		after := loserResetTestHeap()
		if loserResetTestAlive(winner) {
			t.Fatal("premise: something else keeps the winner's exit")
		}
		if kept {
			t.Fatalf("HELD_RESET_KEEPS_WINNER: the held reset's opening kept the ended winner's exit alive, %d bytes, uncounted", before-after)
		}
	})
}

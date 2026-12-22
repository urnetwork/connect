// What a held reset of a losing exit keeps alive, and which path offers it. The
// tests run a real multi client over in-process providers (newReraceHarness) in
// a synctest bubble.
package connect

import (
	"context"
	"runtime"
	"slices"
	"sync/atomic"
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

// A context that ends after it was asked a number of times.
type loserResetTestEndingContext struct {
	context.Context
	asks atomic.Int64
}

func (self *loserResetTestEndingContext) Err() error {
	if self.asks.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

// Root cause: the offer asked again whether the flow had ended, after the look
// that found the reset still due, so a flow that ended in between was offered on
// the path of a flow the look had not found. One look now decides both.
func TestLoserResetIsOfferedOnThePathItsLookFound(t *testing.T) {
	for _, test := range []struct {
		name string
		// ends the flow, or part of it, before the pass
		end func(f *loserResetFixture, update *multiClientChannelUpdate)
		// the looks at the flow before it ends
		looks int64
		// offered through its flow
		tracked bool
	}{
		{"live", func(*loserResetFixture, *multiClientChannelUpdate) {}, 1 << 20, true},
		{"ends after the look", func(*loserResetFixture, *multiClientChannelUpdate) {}, 1, true},
		{"ended", func(*loserResetFixture, *multiClientChannelUpdate) {}, 0, false},
		{"out of the flow table", func(f *loserResetFixture, update *multiClientChannelUpdate) {
			f.multiClient.stateLock.Lock()
			defer f.multiClient.stateLock.Unlock()
			f.multiClient.removeFlowUpdateWithLock(update)
			delete(f.multiClient.ip4PathUpdates, update.ipPath.ToIp4Path())
		}, 1 << 20, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			loserResetTest(t, func(t *testing.T) {
				f := newLoserResetFixture(t, func(settings *MultiClientSettings) {
					// the test makes the worker's next pass
					settings.LoserResetRetryInterval = time.Hour
				})
				f.native = true
				flow := reraceFlow(4, 2, 44002)
				f.raceWithLoserFull(flow)
				f.sleep(time.Second)
				update, loser := f.update(flow), f.channel("loser")
				var offered []*parsedPacketGroup
				loser.sendGroupForTest = func(group *parsedPacketGroup, _ time.Duration, _ bool) (bool, error) {
					offered = append(offered, group)
					return false, nil
				}
				test.end(f, update)
				parentCtx, ending := update.parentCtx, &loserResetTestEndingContext{Context: update.parentCtx}
				ending.asks.Store(test.looks)
				update.parentCtx = ending
				first := f.multiClient.loserResets.take()
				if first == nil || first.next != nil {
					t.Fatal("premise: not one reset is held")
				}
				f.multiClient.offerLoserResets(first)
				update.parentCtx = parentCtx
				loser.sendGroupForTest = nil

				if len(offered) != 1 {
					t.Fatalf("premise: the reset was offered %d times, want once", len(offered))
				}
				if got := offered[0].collapseAdmission.update != nil; got != test.tracked {
					t.Fatalf("LOSER_RESET_PATH: offered through its flow=%t, want %t", got, test.tracked)
				}
				if got := offered[0].nativeRaceReset != nil; got != test.tracked {
					t.Fatalf("offered with its opening=%t, want %t", got, test.tracked)
				}
			})
		})
	}
}

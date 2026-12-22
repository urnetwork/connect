// A losing exit's reset that is offered again waits for the exit's send queue,
// and stays in it once taken: the flow's 5-tuple can be raced onto the exit
// again meanwhile, and the reset is still memory. The tests run a real multi
// client over in-process providers (newReraceHarness) in a synctest bubble.
package connect

import (
	"context"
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
		if reset == nil {
			t.Fatal("premise: the losing exit's refused reset is not held")
		}

		// the app closes the connection, and the worker looks and offers the
		// reset; before the exit takes it, the app opens another connection on
		// the same 5-tuple, which races onto both exits
		f.multiClient.retireCompletedTcpFlow(f.update(flow))
		update, over := f.multiClient.loserResetOver(reset, time.Now())
		if over || update != nil {
			t.Fatal("premise: the look did not find the reset due and its flow gone")
		}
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
		if !f.multiClient.offerLoserReset(reset, update) {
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

// Root cause: a taken reset left the ledger when the exit took it, while the
// group in the exit's queue still held it and, through its link, the resets
// behind it. It is counted until the exit is done with the group, however that
// ends, and the ledger is then even.
func TestTakenLoserResetIsCountedUntilItsExitIsDoneWithIt(t *testing.T) {
	for _, end := range []string{"written", "withdrawn", "exit ended", "swallowed by a stall"} {
		t.Run(end, func(t *testing.T) {
			loserResetTest(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(4))
				f := newLoserResetFixture(t, func(settings *MultiClientSettings) {
					settings.FlowMemoryBudget = budget
					// the test makes the worker's next pass
					settings.LoserResetRetryInterval = time.Hour
					settings.LoserResetRetryTimeout = 5 * time.Second
				})
				defer f.sender.set(false)
				flows := []*IpPath{reraceFlow(4, 2, 44002), reraceFlow(4, 3, 44003)}
				f.raceWithLoserFull(flows...)
				f.sleep(time.Second)
				f.uplink.set(false)
				f.sleep(time.Second)
				loser := f.channel("loser")
				if end == "swallowed by a stall" {
					loser.stalled.Store(true)
				} else {
					// the exit's send source stops at the download's next packet,
					// and what the exit takes stays in its queue behind it
					f.sender.set(true)
					if !f.ackDownload() {
						t.Fatal("premise: the exit's send queue is still full")
					}
					f.settle()
				}

				charge := 2 * loserResetByteCount()
				counted := budget.CountedByteCount()
				first := f.multiClient.loserResets.take()
				f.multiClient.offerLoserResets(first)
				if got, want := f.multiClient.LoserResetCounts(), (LoserResetCounts{Refused: 2, Taken: 2}); got != want {
					t.Fatalf("premise: counts %+v, want %+v", got, want)
				}
				if first.next != nil {
					t.Error("TAKEN_RESET_LINKED: a taken reset keeps the one behind it")
				}
				queued := counted
				if end == "swallowed by a stall" {
					queued -= charge
				}
				if got := budget.CountedByteCount(); got != queued {
					t.Errorf("TAKEN_RESET_UNCOUNTED: the ledger counts %d bytes once the exit took two resets of %d, want %d", got, charge/2, queued)
				}

				switch end {
				case "written", "withdrawn":
					if end == "withdrawn" {
						f.sleep(4 * time.Second)
						queued = budget.CountedByteCount()
					}
					f.sender.set(false)
					f.sleep(100 * time.Millisecond)
					want := 1
					if end == "withdrawn" {
						want = 0
					}
					for _, flow := range flows {
						if got := loserResetCount(f.exit("loser"), flow); got != want {
							t.Fatalf("the losing provider got %d resets, want %d", got, want)
						}
					}
					if got := budget.CountedByteCount(); got != queued-charge {
						t.Errorf("the ledger counts %d bytes once the exit is done with the resets, want %d", got, queued-charge)
					}
				case "exit ended":
					loser.Cancel()
					f.sender.set(false)
					f.sleep(3 * time.Second)
				}

				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := f.multiClient.CloseAndWait(ctx); err != nil {
					t.Fatal(err)
				}
				if got := budget.HeldByteCount(); got != 0 {
					t.Fatalf("the closed multi client left %d bytes in the ledger", got)
				}
			})
		})
	}
}

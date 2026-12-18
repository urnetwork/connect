package connect

// Memory bounds of the platform transports' dial ledger across repeated kicks
// (transport_dial_memory.go, net_http_dial_attempt_memory.go). After a Wi-Fi
// or cellular switch every carrier of a device re-dials at once, and the
// phone's peak profile held 0.3-0.6 MiB of TLS, ML-KEM and HPKE handshake
// heap under the iOS dial ledger (then 1 MiB, now 2 MiB of 400-KiB dials).
// One burst is covered by
// TestDialMemoryLedgerHoldsDialsPastItsTotalInOrder,
// TestDialMemoryLedgerWaitWithdrawsAndBoundsTheLargeDial,
// TestKickBurstDialsWaitForTheDialLedger,
// TestEveryParallelAttemptOfADialHoldsItsMemoryInTheDialLedger,
// TestDialAttemptsOfDialsThatFillTheLedgerTakeTheirOwnReservation and
// TestTheLastResortAttemptOfADialHoldsItsMemoryInTheDialLedger. These tests
// repeat the burst, and show that what the ledger admits, what waits in its
// line and the attempts' goroutines stay within bounds set by the ledger's
// total, the per-dial reservation and the strategy's parallel block, whatever
// the number of kicks.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The dials and attempts waiting in the ledger's line now.
func memoryBoundDialLedgerLineLength(budget *TransferMemoryBudget) int {
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return len(root.reserveWaiters)
}

// The most one run of memoryBoundDialLedgerKicks held at a settled moment.
type memoryBoundDialLedgerPeak struct {
	dialingAttemptCount   int
	usedByteCount         ByteCount
	lineLength            int
	attemptGoroutineCount int
	dialCount             int
}

// Twelve carriers, as many as KickReconnectLimit lets re-dial after a kick,
// share the iOS dial ledger of five h1 dials (2 MiB), and the strategy races
// each dial over a parallel block of two dialers. Every dial is blackholed: it
// dials until the next kick cancels it, as a network change cancels the dials
// made on the path that changed, and its carrier re-dials at once on the new
// path. Over 4 kicks and over 64:
//   - the attempts dialing at once never pass the ledger's five, and fill it;
//   - the ledger never holds more than its total, nor more than the attempts
//     dialing: a waiting dial or attempt holds nothing;
//   - the ledger's line holds at most one waiter per carrier and per waiting
//     attempt, so withdrawn waiters do not pile up in it;
//   - the attempts' goroutines stay within the admitted dials' blocks.
//
// Once the carriers end, nothing is held, queued or running, and the
// ledger's reservations balance its releases.
func TestMemoryBoundDialLedgerAcrossRepeatedKicks(t *testing.T) {
	const transportCount = 12
	const ledgerDialCount = 5
	const blockSize = 2
	settings := DefaultPlatformTransportSettings()
	dialByteCount := settings.H1DialMemoryByteCount
	// at most one waiter per waiting carrier, or per waiting attempt of an
	// admitted dial
	lineBound := transportCount * max(1, blockSize-1)
	peaks := []memoryBoundDialLedgerPeak{}
	for _, kickCount := range []int{4, 64} {
		synctest.Test(t, func(t *testing.T) {
			peak := memoryBoundDialLedgerKicks(t, kickCount, transportCount, ledgerDialCount, blockSize)
			if peak.dialingAttemptCount != ledgerDialCount {
				t.Errorf("%d kicks: at most %d attempts dialed at once, want the ledger's %d", kickCount, peak.dialingAttemptCount, ledgerDialCount)
			}
			if want := ByteCount(ledgerDialCount) * dialByteCount; peak.usedByteCount != want {
				t.Errorf("%d kicks: the ledger held at most %d, want its total %d", kickCount, peak.usedByteCount, want)
			}
			if lineBound < peak.lineLength {
				t.Errorf("%d kicks: the ledger's line held %d waiters, want at most %d", kickCount, peak.lineLength, lineBound)
			}
			if ledgerDialCount*blockSize < peak.attemptGoroutineCount {
				t.Errorf("%d kicks: %d attempt goroutines at once, want at most %d", kickCount, peak.attemptGoroutineCount, ledgerDialCount*blockSize)
			}
			// every kick re-dials at least the ledger's worth of carriers
			if peak.dialCount < kickCount*ledgerDialCount {
				t.Errorf("%d kicks: %d dials were made, want at least %d", kickCount, peak.dialCount, kickCount*ledgerDialCount)
			}
			t.Logf("%d kicks: %+v", kickCount, peak)
			peaks = append(peaks, peak)
		})
	}
	if len(peaks) == 2 && (peaks[1].dialingAttemptCount != peaks[0].dialingAttemptCount || peaks[1].usedByteCount != peaks[0].usedByteCount) {
		t.Errorf("the peak grew with the kicks: %+v over 4 kicks, %+v over 64", peaks[0], peaks[1])
	}
}

// Runs transportCount carriers over kickCount kicks against a ledger of
// ledgerDialCount h1 dials, checking every settled moment, and returns the
// most it held. See TestMemoryBoundDialLedgerAcrossRepeatedKicks.
func memoryBoundDialLedgerKicks(t *testing.T, kickCount int, transportCount int, ledgerDialCount int, blockSize int) (peak memoryBoundDialLedgerPeak) {
	settings := DefaultPlatformTransportSettings()
	dialByteCount := settings.H1DialMemoryByteCount
	budget := NewTransferMemoryBudget(ByteCount(ledgerDialCount) * dialByteCount)
	settings.DialMemoryBudget = budget

	runnerCtx, runnerCancel := context.WithCancel(t.Context())
	defer runnerCancel()
	// The path the dials are made on. A kick puts the next path in place
	// before it cancels the dials of the old one, so a re-dial is made on the
	// new path, as a carrier's re-dial after a network change is.
	var stateLock sync.Mutex
	pathCtx, pathCancel := context.WithCancel(runnerCtx)
	currentPath := func() context.Context {
		stateLock.Lock()
		defer stateLock.Unlock()
		return pathCtx
	}
	kick := func() {
		cancelOld := func() context.CancelFunc {
			stateLock.Lock()
			defer stateLock.Unlock()
			cancelOld := pathCancel
			pathCtx, pathCancel = context.WithCancel(runnerCtx)
			return cancelOld
		}()
		cancelOld()
	}

	var dialingCount atomic.Int64
	var dialCount atomic.Int64
	// a blackholed attempt: it dials until its path is gone
	eval := func(ctx context.Context, dialer *clientDialer) *evalResult {
		dialingCount.Add(1)
		defer dialingCount.Add(-1)
		<-ctx.Done()
		return &evalResult{err: ctx.Err()}
	}
	var runners sync.WaitGroup
	for range transportCount {
		transport := dialMemoryTestTransport(settings)
		strategy := newDialAttemptMemoryTestStrategy(t, blockSize, "a", "b")
		runners.Add(1)
		go func() {
			defer runners.Done()
			// the carrier ends with its runner, as runH1's pacing does: a
			// reservation granted at once does not look at the context
			for runnerCtx.Err() == nil {
				// the runner's wait, as runH1's: a kick keeps its place
				memory, wait := transport.waitDialAttemptMemory(runnerCtx, TransportModeH1)
				if wait != dialWaitElapsed {
					return
				}
				dialPath := currentPath()
				dialCount.Add(1)
				strategy.parallelEval(withDialAttemptMemory(dialPath, memory), false, eval)
				memory.endDial()
				// one dial per path: the carrier re-dials once the path
				// changes
				<-dialPath.Done()
			}
		}()
	}

	attemptSite := "created by github.com/urnetwork/connect.(*ClientStrategy).parallelEval"
	check := func(phase string) {
		synctest.Wait()
		dialing := int(dialingCount.Load())
		used := budget.UsedByteCount()
		line := memoryBoundDialLedgerLineLength(budget)
		attemptGoroutines := memoryBoundBubbleGoroutines(attemptSite)
		if ledgerDialCount < dialing {
			t.Errorf("%s: %d attempts dial at once past a ledger of %d dials", phase, dialing, ledgerDialCount)
		}
		if budget.TotalByteCount() < used {
			t.Errorf("%s: the ledger holds %d past its total %d", phase, used, budget.TotalByteCount())
		}
		// each attempt dialing is an attempt goroutine: a stack scan that
		// finds fewer has lost the creation site it counts
		if attemptGoroutines < dialing {
			t.Errorf("%s: the stack scan found %d attempt goroutines for %d attempts dialing", phase, attemptGoroutines, dialing)
		}
		if want := ByteCount(dialing) * dialByteCount; used != want {
			t.Errorf("%s: the ledger holds %d with %d attempts dialing, want %d: a waiting dial or attempt holds memory", phase, used, dialing, want)
		}
		peak.dialingAttemptCount = max(peak.dialingAttemptCount, dialing)
		peak.usedByteCount = max(peak.usedByteCount, used)
		peak.lineLength = max(peak.lineLength, line)
		peak.attemptGoroutineCount = max(peak.attemptGoroutineCount, attemptGoroutines)
	}

	check("start")
	for i := range kickCount {
		kick()
		check(fmt.Sprintf("kick %d", i+1))
	}

	// the carriers end: waiting dials withdraw, dialing ones are canceled
	runnerCancel()
	runners.Wait()
	synctest.Wait()
	if used := budget.UsedByteCount(); used != 0 {
		t.Errorf("the ledger holds %d after every carrier ended", used)
	}
	if line := memoryBoundDialLedgerLineLength(budget); line != 0 {
		t.Errorf("%d waiters stay in the ledger's line after every carrier ended", line)
	}
	if reserved, released := budget.Counts(); reserved != released {
		t.Errorf("the ledger reserved %d and released %d over the kicks", reserved, released)
	}
	if attemptGoroutines := memoryBoundBubbleGoroutines(attemptSite); attemptGoroutines != 0 {
		t.Errorf("%d attempt goroutines stay after every carrier ended", attemptGoroutines)
	}
	peak.dialCount = int(dialCount.Load())
	return peak
}

// Six real platform transports share a ledger of two h1 dials, and the
// network changes eight times: each change kicks every carrier while the
// platform holds the upgrades. At each change at most two carriers' dials
// reach the platform, the rest wait holding nothing, the ledger never holds
// more than its total and its line holds at most one waiter per carrier; once
// the platform answers every carrier reconnects and the ledger is empty
// again. Nothing it holds grows with the number of changes.
// TestKickBurstDialsWaitForTheDialLedger is the one-change case.
func TestMemoryBoundDialLedgerAcrossRepeatedPlatformTransportKicks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const transportCount = 6
	const ledgerDialCount = 2
	const kickCount = 8

	platform := newDialMemoryTestPlatform(t)
	waiting := NewMonitorValue(0)
	base := testingPlatformTransportSettings()
	budget := NewTransferMemoryBudget(ledgerDialCount * base.H1DialMemoryByteCount)
	transports := []*PlatformTransport{}
	connections := []*MonitorValue[testingTransportConnectionCounts]{}
	for range transportCount {
		settings := testingPlatformTransportSettings()
		settings.ReconnectTimeout = 60 * time.Second
		settings.DialMemoryBudget = budget
		settings.dialMemoryWaitForTest = func() {
			waiting.Update(func(count int) int { return count + 1 })
		}
		connections = append(connections, observeTestingTransportConnections(settings))
		transports = append(transports, testingPlatformTransport(t, ctx, platform.url, settings))
	}
	// every transport is either parked at the platform or waiting for the
	// ledger: the count that waited advances past a phase's start
	waitAccounted := func(kick int, waitingBefore int) (parked int, waited int) {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			parkedCount, parkedNotify := platform.parkedCount.Get()
			waitingCount, waitingNotify := waiting.Get()
			if transportCount <= parkedCount+waitingCount-waitingBefore {
				return parkedCount, waitingCount - waitingBefore
			}
			select {
			case <-parkedNotify:
			case <-waitingNotify:
			case <-deadline:
				t.Fatalf("kick %d: %d transports parked at the platform and %d waiting for the ledger, want all %d accounted for",
					kick, parkedCount, waitingCount-waitingBefore, transportCount)
			}
		}
	}
	connectAll := func(kick int, want int) {
		t.Helper()
		for i, connection := range connections {
			if counts, ok := waitTestingTransportConnections(connection, 15*time.Second, func(counts testingTransportConnectionCounts) bool {
				return want <= counts.connected
			}); !ok {
				t.Fatalf("kick %d: transport %d connected %d times, want %d", kick, i, counts.connected, want)
			}
		}
	}

	// the transports' first dials, a tunnel start
	waitAccounted(0, 0)
	platform.releaseParked(false)
	connectAll(0, 1)

	mostParked := 0
	mostUsed := ByteCount(0)
	mostLine := 0
	for kick := 1; kick <= kickCount; kick += 1 {
		func() {
			platform.stateLock.Lock()
			defer platform.stateLock.Unlock()
			platform.holding = true
		}()
		waitingBefore, _ := waiting.Get()
		for _, transport := range transports {
			transport.Kick()
		}
		parked, waited := waitAccounted(kick, waitingBefore)
		used := budget.UsedByteCount()
		line := memoryBoundDialLedgerLineLength(budget)
		if ledgerDialCount < parked {
			t.Fatalf("kick %d: %d re-dials in flight at once past a ledger of %d", kick, parked, ledgerDialCount)
		}
		if waited < transportCount-ledgerDialCount {
			t.Fatalf("kick %d: %d re-dials waited for the ledger, want at least %d", kick, waited, transportCount-ledgerDialCount)
		}
		if budget.TotalByteCount() < used {
			t.Fatalf("kick %d: the ledger holds %d past its total %d", kick, used, budget.TotalByteCount())
		}
		// a parked dial holds at least its own reservation
		if used < ByteCount(parked)*base.H1DialMemoryByteCount {
			t.Fatalf("kick %d: the ledger holds %d for %d dials at the platform", kick, used, parked)
		}
		if transportCount < line {
			t.Fatalf("kick %d: the ledger's line holds %d waiters for %d carriers", kick, line, transportCount)
		}
		mostParked = max(mostParked, parked)
		mostUsed = max(mostUsed, used)
		mostLine = max(mostLine, line)

		platform.releaseParked(false)
		connectAll(kick, kick+1)
		if used := budget.UsedByteCount(); used != 0 {
			t.Fatalf("kick %d: the ledger holds %d once every carrier reconnected", kick, used)
		}
		if line := memoryBoundDialLedgerLineLength(budget); line != 0 {
			t.Fatalf("kick %d: %d waiters stay in the ledger's line once every carrier reconnected", kick, line)
		}
	}
	if mostParked == 0 || mostUsed == 0 {
		t.Fatalf("over %d kicks no dial reached the platform holding the ledger (%d dials, %d bytes)", kickCount, mostParked, mostUsed)
	}
	t.Logf("over %d kicks: at most %d dials in flight, %d of %d bytes held, %d waiters in line", kickCount, mostParked, mostUsed, budget.TotalByteCount(), mostLine)
}

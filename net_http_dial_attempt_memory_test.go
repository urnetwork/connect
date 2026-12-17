package connect

// The memory of a dial's parallel attempts (net_http_dial_attempt_memory.go;
// owner 2026-12-15).

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A bare strategy of the named dialers, none of which has delivered, so the
// strategy races them in one parallel block.
func newDialAttemptMemoryTestStrategy(t *testing.T, blockSize int, names ...string) *ClientStrategy {
	strategyCtx, strategyCancel := context.WithCancel(context.Background())
	t.Cleanup(strategyCancel)
	settings := DefaultClientStrategySettings()
	settings.RequestTimeout = 10 * time.Second
	settings.ParallelBlockSize = blockSize
	settings.ExpandExtenderProfileCount = 0
	dialers := map[*clientDialer]bool{}
	for i, name := range names {
		dialers[&clientDialer{description: name, minimumWeight: 1, priority: i, settings: settings}] = true
	}
	return &ClientStrategy{
		ctx:               strategyCtx,
		log:               loggerOrDefault(nil),
		settings:          settings,
		dialers:           dialers,
		extenderIpSecrets: map[netip.Addr]string{},
	}
}

// Attempts of a dial: how many are dialing at once, the most at once, and
// how many have started. Each dials until gate closes, and fails, but the
// one that starts as number winner, which connects.
type dialAttemptMemoryTestAttempts struct {
	gate    chan struct{}
	winner  int64
	dialing atomic.Int64
	most    atomic.Int64
	started atomic.Int64
}

func (self *dialAttemptMemoryTestAttempts) eval(ctx context.Context, dialer *clientDialer) *evalResult {
	number := self.started.Add(1)
	dialing := self.dialing.Add(1)
	for {
		most := self.most.Load()
		if dialing <= most || self.most.CompareAndSwap(most, dialing) {
			break
		}
	}
	defer self.dialing.Add(-1)
	select {
	case <-self.gate:
	case <-ctx.Done():
		return &evalResult{err: ctx.Err()}
	}
	if number == self.winner {
		return &evalResult{}
	}
	return &evalResult{err: errors.New("synthetic refusal")}
}

// Each attempt of a platform transport's dial holds one attempt's memory in
// the dial's ledger while it dials. Four dialers raced in one block against a
// ledger of two attempts, one of them the dial's own reservation: two dial at
// once and two wait, holding nothing; none is dropped, so the waiting ones dial
// once the first two fail, and the fourth connects. Before, every attempt of
// the block dialed at once beside the dial's one reservation.
func TestEveryParallelAttemptOfADialHoldsItsMemoryInTheDialLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const attemptByteCount = 256 * 1024
		budget := NewTransferMemoryBudget(2 * attemptByteCount)
		// the transport's reservation for the dial
		if !budget.TryReserve(attemptByteCount) {
			t.Fatal("the dial could not reserve")
		}
		memory := newDialAttemptMemory(budget, attemptByteCount)
		var waiting atomic.Int64
		if memory != nil {
			memory.waitForTest = func() { waiting.Add(1) }
		}
		strategy := newDialAttemptMemoryTestStrategy(t, 4, "a", "b", "c", "d")
		attempts := &dialAttemptMemoryTestAttempts{gate: make(chan struct{}), winner: 4}
		var gateOnce sync.Once
		openGate := func() { gateOnce.Do(func() { close(attempts.gate) }) }
		defer openGate()

		done := make(chan *evalResult, 1)
		go func() {
			done <- strategy.parallelEval(withDialAttemptMemory(t.Context(), memory), false, attempts.eval)
		}()
		synctest.Wait()
		if got := attempts.dialing.Load(); got != 2 {
			t.Fatalf("%d attempts of one dial are dialing at once against a ledger of 2, want 2", got)
		}
		if got := waiting.Load(); got != 2 {
			t.Fatalf("%d attempts wait for the ledger, want 2", got)
		}
		if got := budget.UsedByteCount(); got != 2*attemptByteCount {
			t.Fatalf("the ledger holds %d, want the two dialing attempts' %d", got, 2*attemptByteCount)
		}

		openGate()
		result := <-done
		if result == nil || result.err != nil {
			t.Fatalf("the dial ended with %v, want the fourth attempt's connection", result)
		}
		if got := attempts.started.Load(); got != 4 {
			t.Fatalf("%d attempts dialed, want all 4: a waiting attempt is never dropped", got)
		}
		if got := attempts.most.Load(); got != 2 {
			t.Fatalf("at most %d attempts dialed at once, want 2", got)
		}
		memory.endDial()
		if got := budget.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dial", got)
		}
	})
}

// Dials that each hold their own reservation in a full ledger never wait on
// themselves: each dial's second attempt waits for the ledger, and takes its
// dial's own reservation as soon as the first attempt fails, so both dials
// connect with no attempt dialing past the ledger.
func TestDialAttemptsOfDialsThatFillTheLedgerTakeTheirOwnReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const attemptByteCount = 256 * 1024
		const dialCount = 2
		budget := NewTransferMemoryBudget(dialCount * attemptByteCount)
		var waiting atomic.Int64
		memories := make([]*dialAttemptMemory, dialCount)
		attempts := make([]*dialAttemptMemoryTestAttempts, dialCount)
		gate := make(chan struct{})
		var gateOnce sync.Once
		openGate := func() { gateOnce.Do(func() { close(gate) }) }
		defer openGate()
		done := make(chan *evalResult, dialCount)
		// every dial's own reservation first: together they fill the ledger
		for i := range dialCount {
			if !budget.TryReserve(attemptByteCount) {
				t.Fatal("a dial could not reserve")
			}
			memories[i] = newDialAttemptMemory(budget, attemptByteCount)
			memories[i].waitForTest = func() { waiting.Add(1) }
			attempts[i] = &dialAttemptMemoryTestAttempts{gate: gate, winner: 2}
		}
		for i := range dialCount {
			strategy := newDialAttemptMemoryTestStrategy(t, 2, "a", "b")
			go func() {
				done <- strategy.parallelEval(withDialAttemptMemory(t.Context(), memories[i]), false, attempts[i].eval)
			}()
		}
		synctest.Wait()
		for i := range dialCount {
			if got := attempts[i].dialing.Load(); got != 1 {
				t.Fatalf("dial %d has %d attempts dialing in a full ledger, want its own 1", i, got)
			}
		}
		if got := waiting.Load(); got != dialCount {
			t.Fatalf("%d attempts wait, want each dial's second", got)
		}
		openGate()
		for range dialCount {
			if result := <-done; result == nil || result.err != nil {
				t.Fatalf("a dial ended with %v, want its second attempt's connection", result)
			}
		}
		for i := range dialCount {
			if got := attempts[i].most.Load(); got != 1 {
				t.Fatalf("dial %d had %d attempts dialing at once, want 1", i, got)
			}
			memories[i].endDial()
		}
		if got := budget.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dials", got)
		}
	})
}

// The last resort, which starts late beside the attempts still out, holds an
// attempt's memory too: in a ledger with room for the dial's own reservation
// alone it waits while the first attempt dials, and dials once that attempt
// fails. Before, it dialed beside the first attempt with no memory of its
// own.
func TestTheLastResortAttemptOfADialHoldsItsMemoryInTheDialLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const attemptByteCount = 256 * 1024
		budget := NewTransferMemoryBudget(attemptByteCount)
		if !budget.TryReserve(attemptByteCount) {
			t.Fatal("the dial could not reserve")
		}
		memory := newDialAttemptMemory(budget, attemptByteCount)
		var waiting atomic.Int64
		if memory != nil {
			memory.waitForTest = func() { waiting.Add(1) }
		}
		strategy, _, strategyCancel := newLastResortTestStrategy(4, "a")
		defer strategyCancel()
		gate := make(chan struct{})
		var gateOnce sync.Once
		openGate := func() { gateOnce.Do(func() { close(gate) }) }
		defer openGate()
		var dialing atomic.Int64
		var most atomic.Int64
		lastResortDialed := make(chan struct{})
		eval := func(ctx context.Context, dialer *clientDialer) *evalResult {
			now := dialing.Add(1)
			for {
				m := most.Load()
				if now <= m || most.CompareAndSwap(m, now) {
					break
				}
			}
			defer dialing.Add(-1)
			if dialer.lastResort {
				close(lastResortDialed)
				return &evalResult{}
			}
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return &evalResult{err: errors.New("synthetic refusal")}
		}
		done := make(chan *evalResult, 1)
		go func() {
			done <- strategy.parallelEval(withDialAttemptMemory(t.Context(), memory), false, eval)
		}()
		// past the last resort's late start, with the first attempt dialing
		time.Sleep(strategy.settings.AltWhodisLateStart + time.Second)
		synctest.Wait()
		select {
		case <-lastResortDialed:
			t.Fatal("the last resort dialed beside the first attempt in a ledger of one attempt")
		default:
		}
		if got := waiting.Load(); got != 1 {
			t.Fatalf("%d attempts wait for the ledger, want the last resort", got)
		}
		openGate()
		if result := <-done; result == nil || result.err != nil {
			t.Fatalf("the dial ended with %v, want the last resort's connection", result)
		}
		if got := most.Load(); got != 1 {
			t.Fatalf("at most %d attempts dialed at once, want 1", got)
		}
		memory.endDial()
		synctest.Wait()
		if got := budget.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dial", got)
		}
	})
}

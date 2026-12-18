package connect

// The memory of a dial's parallel attempts (net_http_dial_attempt_memory.go;
// owner 2026-12-15), and of an attempt's second handshake (owner 2026-12-17:
// "the budget can't work if it doesn't count the real memory usage").

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"slices"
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
		memory := newDialAttemptMemory(budget, attemptByteCount, 0)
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
			memories[i] = newDialAttemptMemory(budget, attemptByteCount, 0)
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
		memory := newDialAttemptMemory(budget, attemptByteCount, 0)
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

// A dial's attempt to an edge that rejects its stale ECH config reserves the
// second handshake's extra (H1DialRetryMemoryByteCount) before it dials again
// with the retry configs, and holds it until it ends: against a local edge
// with ECH keys, the first handshake dials on the dial's own reservation, the
// second with the extra beside it. Before, the second handshake dialed on the
// one reservation, which was sized for one.
func TestEchRetryOfADialAttemptReservesItsExtraBeforeTheSecondHandshake(t *testing.T) {
	settings := DefaultPlatformTransportSettings()
	dialByteCount := settings.H1DialMemoryByteCount
	retryByteCount := settings.H1DialRetryMemoryByteCount
	oldKey := newTestEchKey(t, 11)
	currentKey := newTestEchKey(t, 12)
	server := newTestEchServer(t, testEchHandler(), testEchEdge{
		keys:                  []tls.EncryptedClientHelloKey{currentKey.serverKey(true)},
		publicNameCertificate: true,
	})
	store := newTestEchStore(t, testEchConfigList(t, oldKey))
	budget := NewTransferMemoryBudget(4 * dialByteCount)
	// the transport's reservation for the dial
	if !budget.TryReserve(dialByteCount) {
		t.Fatal("the dial could not reserve")
	}
	memory := newDialAttemptMemory(budget, dialByteCount, retryByteCount)
	attemptCtx, release, ok := memory.acquire(withDialAttemptMemory(t.Context(), memory))
	if !ok {
		t.Fatal("the attempt took no memory")
	}
	usedAtDials := []ByteCount{}
	dial := func(ctx context.Context, echConfigList []byte, handshakeStarted *atomic.Bool) (net.Conn, error) {
		usedAtDials = append(usedAtDials, budget.UsedByteCount())
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", server.server.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		config := &tls.Config{
			ServerName: testTlsHelloServerName,
			RootCAs:    server.rootCertPool,
			NextProtos: []string{"http/1.1"},
		}
		handshakeStarted.Store(true)
		return echClientHandshake(ctx, conn, config, echConfigList)
	}
	conn, err := store.dialTls(attemptCtx, testTlsHelloServerName, dial)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if want := []ByteCount{dialByteCount, dialByteCount + retryByteCount}; !slices.Equal(usedAtDials, want) {
		t.Fatalf("the ledger held %v at the handshakes, want %v: the second with its extra", usedAtDials, want)
	}
	if got := budget.UsedByteCount(); got != dialByteCount+retryByteCount {
		t.Fatalf("the ledger holds %d while the attempt goes on, want %d", got, dialByteCount+retryByteCount)
	}
	release()
	memory.endDial()
	if got := budget.UsedByteCount(); got != 0 {
		t.Fatalf("the ledger holds %d after the dial", got)
	}
}

// A test edge's dial for dialTls: the first handshake of each of dialCount
// dials offers the stale config, waits for the others' and is rejected with
// the retry configs; a second one dials until gate closes and connects.
type dialAttemptMemoryTestRetries struct {
	retryConfigList []byte
	budget          *TransferMemoryBudget
	dialCount       int
	firstDialed     chan struct{}
	gate            chan struct{}
	stateLock       sync.Mutex
	firstDials      int
	secondDials     int
	mostUsed        ByteCount
}

func (self *dialAttemptMemoryTestRetries) dial(ctx context.Context, echConfigList []byte, handshakeStarted *atomic.Bool) (net.Conn, error) {
	if !slices.Equal(echConfigList, self.retryConfigList) {
		// every dial is rejected at once, each planned on the stale config
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.firstDials += 1
			if self.firstDials == self.dialCount {
				close(self.firstDialed)
			}
		}()
		select {
		case <-self.firstDialed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, &tls.ECHRejectionError{RetryConfigList: self.retryConfigList}
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.secondDials += 1
		self.mostUsed = max(self.mostUsed, self.budget.UsedByteCount())
	}()
	select {
	case <-self.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	conn, peer := net.Pipe()
	peer.Close()
	return conn, nil
}

// The second handshakes so far, and the most the ledger held at one.
func (self *dialAttemptMemoryTestRetries) counts() (secondDials int, mostUsed ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.secondDials, self.mostUsed
}

// Dials whose own reservations fill the ledger, each rejected at once, do not
// wait on each other for their second handshakes: one reserves its extra in
// the room the other gives back, and the other waits holding nothing until
// the first dial ends, then dials. Both connect, and the ledger never holds
// more than its total. An attempt that waited for its extra while holding its
// dial's reservation would wait on the other forever.
func TestEchRetriesOfDialsThatFillTheLedgerGoInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultPlatformTransportSettings()
		dialByteCount := settings.H1DialMemoryByteCount
		retryByteCount := settings.H1DialRetryMemoryByteCount
		const dialCount = 2
		budget := NewTransferMemoryBudget(dialCount * dialByteCount)
		store := newTestEchStore(t, testEchConfigList(t, newTestEchKey(t, 13)))
		retries := &dialAttemptMemoryTestRetries{
			retryConfigList: testEchConfigList(t, newTestEchKey(t, 14)),
			budget:          budget,
			dialCount:       dialCount,
			firstDialed:     make(chan struct{}),
			gate:            make(chan struct{}),
		}
		var gateOnce sync.Once
		openGate := func() { gateOnce.Do(func() { close(retries.gate) }) }
		defer openGate()
		var waiting atomic.Int64
		memories := make([]*dialAttemptMemory, dialCount)
		for i := range dialCount {
			if !budget.TryReserve(dialByteCount) {
				t.Fatal("a dial could not reserve")
			}
			memories[i] = newDialAttemptMemory(budget, dialByteCount, retryByteCount)
			memories[i].waitForTest = func() { waiting.Add(1) }
		}
		done := make(chan error, dialCount)
		for i := range dialCount {
			go func() {
				attemptCtx, release, ok := memories[i].acquire(withDialAttemptMemory(t.Context(), memories[i]))
				if !ok {
					done <- errors.New("the attempt took no memory")
					return
				}
				conn, err := store.dialTls(attemptCtx, testTlsHelloServerName, retries.dial)
				if err == nil {
					conn.Close()
				}
				release()
				memories[i].endDial()
				done <- err
			}()
		}
		synctest.Wait()
		if secondDials, _ := retries.counts(); secondDials != 1 || memoryBoundDialLedgerLineLength(budget) != 1 || waiting.Load() == 0 {
			t.Fatalf("%d second handshakes dial and %d wait in the ledger's line, want one each", secondDials, memoryBoundDialLedgerLineLength(budget))
		}
		if got := budget.UsedByteCount(); got != dialByteCount+retryByteCount {
			t.Fatalf("the ledger holds %d, want the dialing attempt's %d: the waiting one holds nothing", got, dialByteCount+retryByteCount)
		}
		openGate()
		for range dialCount {
			if err := <-done; err != nil {
				t.Fatalf("a dial ended with %v, want its retry's connection", err)
			}
		}
		secondDials, mostUsed := retries.counts()
		if secondDials != dialCount {
			t.Fatalf("%d second handshakes, want %d", secondDials, dialCount)
		}
		if total := budget.TotalByteCount(); total < mostUsed {
			t.Fatalf("the ledger held %d, past its total %d", mostUsed, total)
		}
		if got := budget.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dials", got)
		}
	})
}

// An edge with no ECH keys rejects the offer with no retry configs, and the
// dial goes on without ECH: that second handshake reserves the extra too. A
// request whose context carries no dial memory (an api request) reserves
// nothing for it.
func TestEchFallbackWithoutRetryConfigsReservesTheExtra(t *testing.T) {
	settings := DefaultPlatformTransportSettings()
	dialByteCount := settings.H1DialMemoryByteCount
	retryByteCount := settings.H1DialRetryMemoryByteCount
	for _, ledgered := range []bool{true, false} {
		store := newTestEchStore(t, testEchConfigList(t, newTestEchKey(t, 15)))
		budget := NewTransferMemoryBudget(4 * dialByteCount)
		ctx := t.Context()
		release := func() {}
		memory := (*dialAttemptMemory)(nil)
		if ledgered {
			if !budget.TryReserve(dialByteCount) {
				t.Fatal("the dial could not reserve")
			}
			memory = newDialAttemptMemory(budget, dialByteCount, retryByteCount)
			var ok bool
			ctx, release, ok = memory.acquire(withDialAttemptMemory(ctx, memory))
			if !ok {
				t.Fatal("the attempt took no memory")
			}
		}
		usedAtDials := []ByteCount{}
		dial := func(ctx context.Context, echConfigList []byte, handshakeStarted *atomic.Bool) (net.Conn, error) {
			usedAtDials = append(usedAtDials, budget.UsedByteCount())
			if echConfigList != nil {
				return nil, &tls.ECHRejectionError{}
			}
			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		}
		conn, err := store.dialTls(ctx, testTlsHelloServerName, dial)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		want := []ByteCount{0, 0}
		if ledgered {
			want = []ByteCount{dialByteCount, dialByteCount + retryByteCount}
		}
		if !slices.Equal(usedAtDials, want) {
			t.Fatalf("ledgered %t: the ledger held %v at the handshakes, want %v", ledgered, usedAtDials, want)
		}
		release()
		memory.endDial()
		if got := budget.UsedByteCount(); got != 0 {
			t.Fatalf("ledgered %t: the ledger holds %d after the dial", ledgered, got)
		}
	}
}

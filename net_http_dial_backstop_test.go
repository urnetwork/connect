package connect

// A dial's memory over its owner's memory backstop (memory_backstop.go,
// transport_dial_memory.go, net_http_dial_attempt_memory.go): over the line
// the dials go one at a time, and a dial's further attempts and its second
// handshake wait while another dial is in the ledger, as an API request's
// copies wait while another request is in flight (net_http_api_memory.go).
// The API share carved out of the ledger has a turn of its own and holds
// neither the dials' turn nor a waiting second handshake's place.

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Transports of one owner that dial against ledger over a backstop whose
// reading the test stores, with an h1 attempt of dialByteCount and a second
// handshake's extra of retryByteCount.
func newDialBackstopTestTransports(ledger *TransferMemoryBudget, backstop *MemoryBackstop, dialByteCount ByteCount, retryByteCount ByteCount, count int) []*PlatformTransport {
	transports := make([]*PlatformTransport, count)
	for i := range transports {
		settings := DefaultPlatformTransportSettings()
		settings.DialMemoryBudget = ledger
		settings.MemoryBackstop = backstop
		settings.H1DialMemoryByteCount = dialByteCount
		settings.H1DialRetryMemoryByteCount = retryByteCount
		transports[i] = &PlatformTransport{settings: settings}
	}
	return transports
}

// Two dials that started under the line are in the ledger when the process
// goes over it. Over the line a dial's second attempt waits while the other
// dial holds the ledger, its dial keeping the one attempt it has, and dials
// once the other dial ended: the only dial races its attempts as it would
// under the line, so one whose attempt went to a dark route is answered by
// another. Before, every attempt reserved straight from the ledger over the
// line, and two dials grew to all of it.
func TestDialAttemptsOverTheBackstopLineWaitWhileAnotherDialIsInTheLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const dialByteCount = 256 * 1024
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		ledger := NewTransferMemoryBudget(4 * dialByteCount)
		transports := newDialBackstopTestTransports(ledger, backstop, dialByteCount, 0, 2)
		ctx := t.Context()

		reading.byteCount.Store(int64(line))
		dials := make([]*dialAttemptMemory, len(transports))
		for i, transport := range transports {
			memory, wait := transport.waitDialAttemptMemory(ctx, TransportModeH1)
			if wait != dialWaitElapsed {
				t.Fatalf("under the line dial %d ended its wait with %v", i, wait)
			}
			dials[i] = memory
		}
		reading.byteCount.Store(int64(line + 1))

		strategy := newDialAttemptMemoryTestStrategy(t, 2, "a", "b")
		attempts := &dialAttemptMemoryTestAttempts{gate: make(chan struct{}), winner: 2}
		var gateOnce sync.Once
		openGate := func() { gateOnce.Do(func() { close(attempts.gate) }) }
		defer openGate()
		done := make(chan *evalResult, 1)
		go func() {
			done <- strategy.parallelEval(withDialAttemptMemory(ctx, dials[0]), false, attempts.eval)
		}()
		synctest.Wait()
		if got := attempts.dialing.Load(); got != 1 {
			t.Fatalf("over the line, beside another dial, %d attempts of one dial are dialing, want its one", got)
		}
		if got := ledger.UsedByteCount(); got != 2*dialByteCount {
			t.Fatalf("over the line the two dials hold %d, want one attempt each, %d", got, 2*dialByteCount)
		}

		// the other dial ends: the dial is the only one in the ledger
		dials[1].endDial()
		time.Sleep(backstop.waitInterval())
		synctest.Wait()
		if got := attempts.dialing.Load(); got != 2 {
			t.Fatalf("the only dial over the line dials with %d attempts, want its 2 at once", got)
		}

		openGate()
		if result := <-done; result == nil || result.err != nil {
			t.Fatalf("the dial ended with %v, want its second attempt's connection", result)
		}
		dials[0].endDial()
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dials", got)
		}
	})
}

// Over the line a dial's attempt whose ECH config was rejected reserves the
// extra of its second handshake only while its dial is the only one in the
// ledger; beside another dial it gives back what it holds and waits, holding
// nothing, until that dial ended. Before, it reserved the extra at once over
// the line.
func TestEchRetryOverTheBackstopLineWaitsWhileAnotherDialIsInTheLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const dialByteCount = 256 * 1024
		const retryByteCount = 128 * 1024
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		ledger := NewTransferMemoryBudget(4 * dialByteCount)
		transports := newDialBackstopTestTransports(ledger, backstop, dialByteCount, retryByteCount, 2)
		ctx := t.Context()

		reading.byteCount.Store(int64(line))
		dials := make([]*dialAttemptMemory, len(transports))
		for i, transport := range transports {
			memory, wait := transport.waitDialAttemptMemory(ctx, TransportModeH1)
			if wait != dialWaitElapsed {
				t.Fatalf("under the line dial %d ended its wait with %v", i, wait)
			}
			dials[i] = memory
		}
		attemptCtx, release, ok := dials[0].acquire(withDialAttemptMemory(ctx, dials[0]))
		if !ok {
			t.Fatal("the attempt took no memory")
		}
		reading.byteCount.Store(int64(line + 1))

		retried := make(chan bool, 1)
		go func() {
			retried <- dialAttemptHoldFrom(attemptCtx).acquireRetry(attemptCtx)
		}()
		synctest.Wait()
		select {
		case <-retried:
			t.Fatalf("over the line the second handshake reserved its extra beside another dial: the ledger holds %d", ledger.UsedByteCount())
		default:
		}
		if got := ledger.UsedByteCount(); got != dialByteCount {
			t.Fatalf("while the second handshake waits the ledger holds %d, want the other dial's %d alone", got, dialByteCount)
		}

		dials[1].endDial()
		time.Sleep(backstop.waitInterval())
		synctest.Wait()
		select {
		case ok := <-retried:
			if !ok {
				t.Fatal("the second handshake did not go on once its dial was the only one")
			}
		default:
			t.Fatal("the second handshake still waits though its dial is the only one in the ledger")
		}
		if got := ledger.UsedByteCount(); got != dialByteCount+retryByteCount {
			t.Fatalf("the ledger holds %d, want the attempt's memory and its extra %d", got, dialByteCount+retryByteCount)
		}
		release()
		dials[0].endDial()
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dials", got)
		}
	})
}

// Over the line a replacement's prepared socket is a dial like any other: one
// that could not go on beside a dial in the ledger is not made, and one that is
// alone is. Before, a preparation reserved over the line beside another dial.
func TestReplacementH1PreparationOverTheBackstopLineIsMadeOnlyAlone(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	strategy, _ := newDeliveryTestStrategy(t, &tls.Config{ServerName: "platform.example"})
	address := listener.Addr().String()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	line := ByteCount(1024)
	backstop, reading := newMemoryBackstopTest(line, 0)
	reading.byteCount.Store(int64(line + 1))
	settings := DefaultPlatformTransportSettings()
	settings.PlatformTransportBudget = NewPlatformTransportBudget(settings.H1MemoryReservationByteCount()*2, 2)
	ledger := NewTransferMemoryBudget(4 * settings.H1DialMemoryByteCount)
	settings.DialMemoryBudget = ledger
	settings.MemoryBackstop = backstop

	// another dial is in the ledger
	if !ledger.TryReserve(settings.H1DialMemoryByteCount) {
		t.Fatal("the other dial could not reserve")
	}
	if preparation := strategy.prepareReplacementH1(ctx, "wss://"+address, settings); preparation != nil {
		preparation.closeAndWait()
		t.Fatal("over the line a replacement's socket was prepared beside another dial")
	}
	ledger.Release(settings.H1DialMemoryByteCount)

	preparation := strategy.prepareReplacementH1(ctx, "wss://"+address, settings)
	if preparation == nil {
		t.Fatal("over the line the only dial, a replacement's, was not prepared")
	}
	if got := ledger.UsedByteCount(); got != settings.H1DialMemoryByteCount {
		t.Errorf("the preparation holds %d in the ledger, want %d", got, settings.H1DialMemoryByteCount)
	}
	preparation.closeAndWait()
	if got := ledger.UsedByteCount(); got != 0 {
		t.Fatalf("the ledger holds %d after the preparation", got)
	}
}

// A strategy whose API share is half of ledger, as a device's is
// (SetResponseBodyBudget), and its share.
func newDialBackstopTestApiShare(t *testing.T, ledger *TransferMemoryBudget) *TransferMemoryBudget {
	t.Helper()
	strategy := newBodyLedgerTestStrategy(t.Context(), func(request *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}
	})
	strategy.SetResponseBodyBudget(ledger)
	return strategy.responseBodyBudget.Load().share
}

// Over the line a carrier's dial goes on at once while the ledger holds no
// other dial: the API answers read into the ledger's share beside it take
// their own turns (net_http_api_memory.go), and the share leaves a dial room.
// Before, the dial waited until the ledger held nothing at all, so a long
// answer held it back, and answers that overlapped held it back for good: on
// each one's end the next had already reserved.
func TestDialOverTheBackstopLineDoesNotWaitForTheApiShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		line := ByteCount(1024)
		backstop, reading := newMemoryBackstopTest(line, 0)
		reading.byteCount.Store(int64(line + 1))
		// the iOS device's connect ledger and dials
		ledger := NewTransferMemoryBudget(1024 * kib)
		share := newDialBackstopTestApiShare(t, ledger)
		settings := DefaultPlatformTransportSettings()
		transport := newDialBackstopTestTransports(ledger, backstop, settings.H1DialMemoryByteCount, settings.H1DialRetryMemoryByteCount, 1)[0]

		const readByteCount = 64 * kib
		if !share.TryReserve(readByteCount) {
			t.Fatal("the first answer could not reserve")
		}
		dialed := make(chan *dialAttemptMemory, 1)
		go func() {
			memory, wait := transport.waitDialAttemptMemory(t.Context(), TransportModeH1)
			if wait != dialWaitElapsed {
				memory = nil
			}
			dialed <- memory
		}()
		synctest.Wait()
		// each answer starts before the one before it ends
		answerCount := 0
		for len(dialed) == 0 && answerCount < 100 {
			answerCount += 1
			if !share.TryReserve(readByteCount) {
				t.Fatal("an answer could not reserve")
			}
			share.Release(readByteCount)
			time.Sleep(backstop.waitInterval())
			synctest.Wait()
		}
		if len(dialed) == 0 {
			t.Fatalf("over the line the dial still waits after %d overlapping answers, with no other dial in the ledger", answerCount)
		}
		if answerCount != 0 {
			t.Errorf("the dial waited for %d answers, want none", answerCount)
		}
		memory := <-dialed
		if memory == nil {
			t.Fatal("the dial ended its wait without its memory")
		}
		memory.endDial()
		share.Release(readByteCount)
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dial and the answers", got)
		}
	})
}

// An attempt that waits in the ledger's line for its second handshake's
// memory, its own and the extra together, keeps its turn: a later
// reservation waits behind it, though the room that does not yet fit the
// attempt would fit it. Before, the answers the API share reads took the room
// each time one ended, and the attempt waited until its handshake timed out
// while they overlapped.
func TestEchRetryWaitingForTheLedgerIsNotPassedByLaterReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		ledger := NewTransferMemoryBudget(1024 * kib)
		share := newDialBackstopTestApiShare(t, ledger)
		settings := DefaultPlatformTransportSettings()
		dialByteCount, retryByteCount := settings.H1DialMemoryByteCount, settings.H1DialRetryMemoryByteCount
		if !ledger.TryReserve(dialByteCount) {
			t.Fatal("the dial could not reserve")
		}
		memory := newDialAttemptMemory(ledger, dialByteCount, retryByteCount)
		attemptCtx, release, ok := memory.acquire(withDialAttemptMemory(t.Context(), memory))
		if !ok {
			t.Fatal("the attempt took no memory")
		}
		const readByteCount = 64 * kib
		const readCount = 7
		for range readCount {
			if !share.TryReserve(readByteCount) {
				t.Fatal("an answer could not reserve")
			}
		}

		retried := make(chan bool, 1)
		go func() {
			retried <- dialAttemptHoldFrom(attemptCtx).acquireRetry(attemptCtx)
		}()
		synctest.Wait()
		// each answer starts before the one before it ends
		readsCtx, readsCancel := context.WithCancel(t.Context())
		defer readsCancel()
		var reads sync.WaitGroup
		var held atomic.Int64
		held.Store(readCount)
		granted := false
		answerCount := 0
		for !granted && answerCount < 100 {
			answerCount += 1
			reads.Add(1)
			go func() {
				defer reads.Done()
				if reserveTransferMemoryInOrder(readsCtx, share, readByteCount) {
					held.Add(1)
				}
			}()
			synctest.Wait()
			share.Release(readByteCount)
			held.Add(-1)
			synctest.Wait()
			select {
			case ok := <-retried:
				if !ok {
					t.Fatal("the second handshake's wait ended without its memory")
				}
				granted = true
			default:
			}
		}
		if !granted {
			t.Fatalf("the second handshake still waits after %d answers passed it", answerCount)
		}
		if got := ledger.UsedByteCount(); got < dialByteCount+retryByteCount {
			t.Fatalf("the ledger holds %d, less than the attempt's memory and its extra %d", got, dialByteCount+retryByteCount)
		}
		release()
		memory.endDial()
		readsCancel()
		reads.Wait()
		share.Release(ByteCount(held.Load()) * readByteCount)
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after the dial and the answers", got)
		}
	})
}

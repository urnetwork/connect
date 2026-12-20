package connect

// A dial's memory beside the API share of its ledger (net_http_body_ledger.go)
// and over its owner's memory backstop (memory_backstop.go,
// transport_dial_memory.go, net_http_dial_attempt_memory.go): the share has a
// turn of its own and holds neither the dials' turn over the line nor a waiting
// second handshake's place.

import (
	"context"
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

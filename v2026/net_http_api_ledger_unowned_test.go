// What bounds a strategy's answers once its ledger's owner left, as a device
// that closes leaves it, until the next owner comes
// (net_http_api_ledger_handover.go).
package connect

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Several answers in flight on a strategy as its ledger's owner leaves.
type apiUnownedTestAnswers struct {
	t        *testing.T
	strategy *ClientStrategy
	first    *TransferMemoryBudget
	second   *TransferMemoryBudget
	payload  []byte
	bodies   []*overflowTurnTestBody
	started  atomic.Int64
	ended    atomic.Int64
	reads    sync.WaitGroup
}

// readCount answers of bodyByteCount, read into the share of a 1-MiB ledger as
// a device lends its strategy, each held at its first read by start and at its
// end by end (overflowTurnTestBody).
func newApiUnownedTestAnswers(t *testing.T, readCount int, bodyByteCount int, hasLength bool, start <-chan struct{}, end <-chan struct{}) *apiUnownedTestAnswers {
	answers := &apiUnownedTestAnswers{
		t:        t,
		strategy: &ClientStrategy{settings: DefaultClientStrategySettings()},
		first:    NewTransferMemoryBudget(1024 * 1024),
		second:   NewTransferMemoryBudget(1024 * 1024),
		payload:  bytes.Repeat([]byte{0x51}, bodyByteCount),
	}
	answers.strategy.SetResponseBodyBudget(answers.first)
	contentLength := int64(-1)
	if hasLength {
		contentLength = int64(bodyByteCount)
	}
	for range readCount {
		body := &overflowTurnTestBody{
			data:    bytes.NewReader(answers.payload),
			start:   start,
			end:     end,
			started: &answers.started,
			ended:   &answers.ended,
		}
		answers.bodies = append(answers.bodies, body)
		ledger := answers.strategy.responseBodyLedger()
		answers.reads.Add(1)
		go func() {
			defer answers.reads.Done()
			response := &http.Response{ContentLength: contentLength, Body: io.NopCloser(body)}
			read, err := readHttpResponseBodyReserved(response, answers.strategy.settings.MaxHttpResponseBodyBytes, ledger)
			if err != nil || !bytes.Equal(read, answers.payload) {
				t.Errorf("an answer read %d bytes: %v", len(read), err)
			}
			body.heldByteCount.Store(0)
		}()
	}
	synctest.Wait()
	return answers
}

// The buffers of the answers in flight.
func (self *apiUnownedTestAnswers) heldByteCount() ByteCount {
	byteCount := ByteCount(0)
	for _, body := range self.bodies {
		byteCount += ByteCount(body.heldByteCount.Load())
	}
	return byteCount
}

// Every answer was read, and no ledger of an owner holds anything.
func (self *apiUnownedTestAnswers) join() {
	self.reads.Wait()
	if held := self.first.HeldByteCount() + self.second.HeldByteCount(); held != 0 {
		self.t.Errorf("after the answers the ledgers hold %d", held)
	}
}

// The answers waiting for their first bytes' room as their ledger's owner
// leaves go on waiting, until those that are read end, while the strategy has
// no owner and once it has the next: 24 answers of 256 KiB hold 512 KiB, the
// two that a 1-MiB ledger's share has room for.
//
// Root cause: between owners the strategy's share had no total. Every waiting
// answer was granted its room as the owner left, 6 MiB in all, and the next
// device's ledger took it over.
func TestApiAnswersWaitingAsTheirOwnerLeavesGoOnWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const readCount = 24
		const bodyByteCount = 256 * 1024
		start := make(chan struct{})
		answers := newApiUnownedTestAnswers(t, readCount, bodyByteCount, true, start, nil)
		check := func(when string, wantStarted int64) {
			t.Helper()
			synctest.Wait()
			if got := answers.started.Load(); got != wantStarted {
				t.Errorf("ANSWERS_UNBOUNDED_BETWEEN_OWNERS: %s: %d answers of %d were let begin and those in flight hold %d, want %d", when, got, readCount, answers.heldByteCount(), wantStarted)
			}
			if held := answers.heldByteCount(); 2*bodyByteCount < held {
				t.Errorf("ANSWERS_UNBOUNDED_BETWEEN_OWNERS: %s: the answers in flight hold %d, want at most the share's %d", when, held, 2*bodyByteCount)
			}
		}
		check("with the owner", 2)
		answers.strategy.ReleaseResponseBodyBudget(answers.first)
		check("after the owner left", 2)
		// one that is read makes room for one that waits
		start <- struct{}{}
		check("after one was read between owners", 3)
		answers.strategy.SetResponseBodyBudget(answers.second)
		check("with the next owner", 3)
		for i := int64(4); i <= readCount+2; i += 1 {
			start <- struct{}{}
			check("as they are read", min(i, readCount))
		}
		answers.join()
	})
}

// The answers without a Content-Length that grow after their ledger's owner
// left grow past the share one at a time, as they would with it: eight of
// 1,536 KiB hold the share and one answer past it.
//
// Root cause: between owners the strategy's share had no total. It granted
// every growth, so all eight grew to their whole size at once, 12 MiB, and the
// next device's ledger took it over.
func TestApiAnswersGrowingAfterTheirOwnerLeftGrowOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const readCount = 8
		start := make(chan struct{})
		end := make(chan struct{})
		answers := newApiUnownedTestAnswers(t, readCount, 1536*1024, false, start, end)
		// the share, and the body cap past it (net_http_body_ledger.go)
		maximumByteCount := ByteCount(512*1024) + ByteCount(answers.strategy.settings.MaxHttpResponseBodyBytes)
		check := func(when string, wantEnded int64) {
			t.Helper()
			synctest.Wait()
			if got := answers.ended.Load(); got != wantEnded {
				t.Errorf("ANSWERS_UNBOUNDED_BETWEEN_OWNERS: %s: %d answers of %d grew to their end and those in flight hold %d, want %d", when, got, readCount, answers.heldByteCount(), wantEnded)
			}
			if held := answers.heldByteCount(); maximumByteCount < held {
				t.Errorf("ANSWERS_UNBOUNDED_BETWEEN_OWNERS: %s: the answers in flight hold %d, want at most %d", when, held, maximumByteCount)
			}
		}
		if got := answers.started.Load(); got != readCount {
			t.Errorf("%d answers were let begin, want all %d", got, readCount)
		}
		answers.strategy.ReleaseResponseBodyBudget(answers.first)
		check("after the owner left", 0)
		close(start)
		check("as they grow between owners", 1)
		end <- struct{}{}
		check("after one was read between owners", 2)
		answers.strategy.SetResponseBodyBudget(answers.second)
		check("with the next owner", 2)
		for i := int64(3); i <= readCount+1; i += 1 {
			end <- struct{}{}
			check("as they are read", min(i, readCount))
		}
		answers.join()
	})
}
